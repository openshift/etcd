package discover_etcd_initial_cluster

import (
	"context"
	"crypto/x509"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"go.etcd.io/etcd/api/v3/etcdserverpb"
	"go.etcd.io/etcd/client/pkg/v3/transport"
)

// Test_Run_startsAsMemberWhenEndpointUnreachableWithDataDir reproduces the
// single-node (SNO) upgrade hang from openshift/etcd#438: when the only
// endpoint is a not-yet-started local etcd and a data dir already exists, the
// helper must treat the unreachable endpoint as "I'm the only member, start
// etcd" and return promptly. Before the fix, clientv3.New no longer connects
// eagerly, so getClient() succeeded and the member-list loop blocked forever on
// an unreachable endpoint. Run() must return (nil) within the short readiness
// budget.
func Test_Run_startsAsMemberWhenEndpointUnreachableWithDataDir(t *testing.T) {
	// A closed port: listen to reserve it, then release so nothing answers.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserving a port: %v", err)
	}
	deadEndpoint := "https://" + l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatalf("closing listener: %v", err)
	}

	// Self-signed cert usable as client cert, key and CA bundle.
	certDir := t.TempDir()
	tlsInfo, err := transport.SelfCert(zap.NewNop(), certDir, []string{"127.0.0.1"}, 1, x509.ExtKeyUsageClientAuth)
	if err != nil {
		t.Fatalf("generating test certs: %v", err)
	}

	// A data dir that looks like an initialized member: member/snap exists and
	// revision.json carries a cluster id, so execution would otherwise reach
	// the member-list loop that hangs.
	dataDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dataDir, "member", "snap"), 0o700); err != nil {
		t.Fatalf("creating data dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "revision.json"), []byte(`{"clusterId":123}`), 0o600); err != nil {
		t.Fatalf("writing revision.json: %v", err)
	}

	o := &DiscoverEtcdInitialClusterOptions{
		TargetPeerURLScheme: "https",
		TargetPeerURLPort:   "2380",
		TargetPeerURLHost:   "127.0.0.1",
		TargetName:          "etcd-0",
		CABundleFile:        tlsInfo.CertFile,
		ClientCertFile:      tlsInfo.CertFile,
		ClientKeyFile:       tlsInfo.KeyFile,
		Endpoints:           []string{deadEndpoint},
		DataDir:             dataDir,
	}

	done := make(chan error, 1)
	go func() { done <- o.Run() }()

	// The SNO path must fail the short readiness probe (~connectTimeout, 2s) and
	// fall back immediately -- it must never wait on the overall discovery budget.
	// The bound is a fixed absolute value, deliberately NOT derived from
	// connectTimeout: it stays put so any inflation of the readiness wait toward
	// ~10s trips it, whether the cause is a longer connectTimeout, extra waiting in
	// the readiness logic, or the original deadline-less hang. It still leaves
	// generous slack over the real ~2s to avoid flakes. This is an upper-bound
	// watchdog, not an exact-timing assertion.
	const readinessWatchdog = 6 * time.Second
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run() returned an error, want nil (start as member): %v", err)
		}
	case <-time.After(readinessWatchdog):
		t.Fatalf("Run() did not return within %s: the SNO readiness budget is not being honored (hang or inflated readiness wait)", readinessWatchdog)
	}
}

// fakeClusterServer implements the etcd Cluster gRPC service for tests. Only
// MemberList is exercised by discovery; everything else inherits the
// Unimplemented stubs. The memberList field lets each test decide how the peer
// responds (return a membership, or block until the call is cancelled).
type fakeClusterServer struct {
	etcdserverpb.UnimplementedClusterServer
	memberList func(ctx context.Context, req *etcdserverpb.MemberListRequest) (*etcdserverpb.MemberListResponse, error)
}

func (s *fakeClusterServer) MemberList(ctx context.Context, req *etcdserverpb.MemberListRequest) (*etcdserverpb.MemberListResponse, error) {
	return s.memberList(ctx, req)
}

// testTLSInfo generates a self-signed cert usable as server cert, client cert
// and CA bundle. The host carries a port so SelfCert records a 127.0.0.1 IP SAN,
// which the client (which does verify the server, unlike SelfCert's own
// in-process clients) needs for the TLS handshake to succeed.
func testTLSInfo(t *testing.T) transport.TLSInfo {
	t.Helper()
	tlsInfo, err := transport.SelfCert(zap.NewNop(), t.TempDir(), []string{"127.0.0.1:0"}, 1, x509.ExtKeyUsageClientAuth)
	if err != nil {
		t.Fatalf("generating test certs: %v", err)
	}
	return tlsInfo
}

// startTestEtcdServer starts a TLS gRPC server serving the Cluster service on a
// loopback port and returns its https endpoint. The server is stopped on
// cleanup.
func startTestEtcdServer(t *testing.T, tlsInfo transport.TLSInfo, handler *fakeClusterServer) string {
	t.Helper()
	serverTLS, err := tlsInfo.ServerConfig()
	if err != nil {
		t.Fatalf("building server TLS config: %v", err)
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening: %v", err)
	}
	srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(serverTLS)))
	etcdserverpb.RegisterClusterServer(srv, handler)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return "https://" + lis.Addr().String()
}

// deadEndpoint reserves a loopback port and immediately releases it, yielding an
// https endpoint that nothing is listening on.
func deadEndpoint(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserving a port: %v", err)
	}
	addr := l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatalf("closing listener: %v", err)
	}
	return "https://" + addr
}

// captureStdout redirects os.Stdout while fn runs and returns what fn printed.
// Discovery writes only the (short) initial-cluster line to stdout -- all
// logging goes to stderr -- so the pipe buffer never fills.
func captureStdout(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	orig := os.Stdout
	os.Stdout = w
	runErr := fn()
	_ = w.Close()
	os.Stdout = orig
	out, readErr := io.ReadAll(r)
	if readErr != nil {
		t.Fatalf("reading captured stdout: %v", readErr)
	}
	return string(out), runErr
}

// Test_run_usesHealthyRemotePeerWhenLocalEndpointDown exercises the real client
// path: the local endpoint is dead but a healthy remote peer is in the endpoint
// set. Discovery must reach the remote peer, and the computed initial cluster
// must reflect the membership that peer returned -- not merely return nil.
func Test_run_usesHealthyRemotePeerWhenLocalEndpointDown(t *testing.T) {
	tlsInfo := testTLSInfo(t)

	const startedPeerEntry = "etcd-peer=https://192.168.1.2:2380"
	handlerCalled := make(chan struct{}, 1)
	handler := &fakeClusterServer{
		memberList: func(_ context.Context, _ *etcdserverpb.MemberListRequest) (*etcdserverpb.MemberListResponse, error) {
			select {
			case handlerCalled <- struct{}{}:
			default:
			}
			return &etcdserverpb.MemberListResponse{
				Header: &etcdserverpb.ResponseHeader{ClusterId: 123},
				Members: []*etcdserverpb.Member{
					{Name: "etcd-peer", PeerURLs: []string{"https://192.168.1.2:2380"}},
					// This member (the local target) is still unstarted.
					{Name: "", PeerURLs: []string{"https://127.0.0.1:2380"}},
				},
			}, nil
		},
	}
	remoteEndpoint := startTestEtcdServer(t, tlsInfo, handler)
	localEndpoint := deadEndpoint(t)

	// A revision.json at the data dir root lets findLocalClusterIdentifier
	// succeed, but no member/snap means dataDirExists is false, so an unstarted
	// target yields a real initial-cluster string we can assert on.
	dataDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dataDir, "revision.json"), []byte(`{"clusterId":123}`), 0o600); err != nil {
		t.Fatalf("writing revision.json: %v", err)
	}

	o := &DiscoverEtcdInitialClusterOptions{
		TargetPeerURLScheme: "https",
		TargetPeerURLPort:   "2380",
		TargetPeerURLHost:   "127.0.0.1",
		TargetName:          "etcd-local",
		CABundleFile:        tlsInfo.CertFile,
		ClientCertFile:      tlsInfo.CertFile,
		ClientKeyFile:       tlsInfo.KeyFile,
		Endpoints:           []string{localEndpoint, remoteEndpoint},
		DataDir:             dataDir,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	out, err := captureStdout(t, func() error { return o.run(ctx) })
	if err != nil {
		t.Fatalf("run() returned an error, want nil: %v", err)
	}

	select {
	case <-handlerCalled:
	default:
		t.Fatal("the remote peer's MemberList was never called: discovery did not use the healthy endpoint")
	}

	if !strings.Contains(out, startedPeerEntry) {
		t.Fatalf("initial cluster %q does not include the remote peer's membership %q; discovery did not use the peer's returned member list", strings.TrimSpace(out), startedPeerEntry)
	}
}

// Test_run_overallDeadlineEndsDiscoveryWhenMemberListNeverReplies covers the
// case where the connection is ready and the server receives MemberList but
// never answers. The one overall discovery deadline -- not a per-call timeout --
// must end discovery with an error (never a silent fallback to nil).
//
// The guard against regression is structural: the injected budget is short, but
// the watchdog is set far below 135*memberListTimeout. A loop that only bounded
// individual member-list calls (the pre-fix shape: a fixed iteration count with
// per-call deadlines and no overall context) would keep retrying for minutes and
// trip the watchdog, failing this test.
func Test_run_overallDeadlineEndsDiscoveryWhenMemberListNeverReplies(t *testing.T) {
	tlsInfo := testTLSInfo(t)

	handlerEntered := make(chan struct{}, 1)
	handler := &fakeClusterServer{
		memberList: func(ctx context.Context, _ *etcdserverpb.MemberListRequest) (*etcdserverpb.MemberListResponse, error) {
			select {
			case handlerEntered <- struct{}{}:
			default:
			}
			// Never reply: wait for the per-call context to be cancelled.
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}
	endpoint := startTestEtcdServer(t, tlsInfo, handler)

	// An initialized data dir: member/snap present and a cluster id on disk, so
	// without an enforced overall deadline discovery would loop on the member
	// list forever rather than ever returning.
	dataDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dataDir, "member", "snap"), 0o700); err != nil {
		t.Fatalf("creating data dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "revision.json"), []byte(`{"clusterId":123}`), 0o600); err != nil {
		t.Fatalf("writing revision.json: %v", err)
	}

	o := &DiscoverEtcdInitialClusterOptions{
		TargetPeerURLScheme: "https",
		TargetPeerURLPort:   "2380",
		TargetPeerURLHost:   "127.0.0.1",
		TargetName:          "etcd-0",
		CABundleFile:        tlsInfo.CertFile,
		ClientCertFile:      tlsInfo.CertFile,
		ClientKeyFile:       tlsInfo.KeyFile,
		Endpoints:           []string{endpoint},
		DataDir:             dataDir,
	}

	// Short injected budget via the context-accepting helper -- no CLI flag or
	// package global is touched.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- o.run(ctx) }()

	// The connection becomes ready and the server receives the member-list call.
	const watchdog = 30 * time.Second
	select {
	case <-handlerEntered:
	case <-time.After(watchdog):
		t.Fatalf("server never received a MemberList call within %s", watchdog)
	}

	// The overall deadline must end discovery with an error. If run() only
	// bounded individual calls, it would keep retrying well past the watchdog.
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("run() returned nil; the overall deadline must end discovery with an error, not a fallback")
		}
	case <-time.After(watchdog):
		t.Fatalf("run() did not return within %s after the budget expired: the overall discovery deadline is not enforced (a loop that only times out individual calls hangs like this)", watchdog)
	}
}

// Test_run_retriesIndividualMemberListTimeoutThenSucceeds shows that a single
// MemberList call hitting its per-call deadline is retried rather than being
// fatal: the first attempt stalls until its per-call context is cancelled, and a
// later attempt (still within the overall budget) supplies the membership and
// lets discovery succeed.
func Test_run_retriesIndividualMemberListTimeoutThenSucceeds(t *testing.T) {
	tlsInfo := testTLSInfo(t)

	const startedPeerEntry = "etcd-peer=https://192.168.1.2:2380"
	var calls atomic.Int32
	handler := &fakeClusterServer{
		memberList: func(ctx context.Context, _ *etcdserverpb.MemberListRequest) (*etcdserverpb.MemberListResponse, error) {
			if calls.Add(1) == 1 {
				// First attempt: stall until the per-call deadline fires so the
				// individual MemberList times out while the overall budget remains.
				<-ctx.Done()
				return nil, ctx.Err()
			}
			// A later attempt answers.
			return &etcdserverpb.MemberListResponse{
				Header: &etcdserverpb.ResponseHeader{ClusterId: 123},
				Members: []*etcdserverpb.Member{
					{Name: "etcd-peer", PeerURLs: []string{"https://192.168.1.2:2380"}},
					{Name: "", PeerURLs: []string{"https://127.0.0.1:2380"}},
				},
			}, nil
		},
	}
	endpoint := startTestEtcdServer(t, tlsInfo, handler)

	// revision.json without member/snap: an unstarted target yields a real
	// initial-cluster string we can assert on.
	dataDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dataDir, "revision.json"), []byte(`{"clusterId":123}`), 0o600); err != nil {
		t.Fatalf("writing revision.json: %v", err)
	}

	o := &DiscoverEtcdInitialClusterOptions{
		TargetPeerURLScheme: "https",
		TargetPeerURLPort:   "2380",
		TargetPeerURLHost:   "127.0.0.1",
		TargetName:          "etcd-local",
		CABundleFile:        tlsInfo.CertFile,
		ClientCertFile:      tlsInfo.CertFile,
		ClientKeyFile:       tlsInfo.KeyFile,
		Endpoints:           []string{endpoint},
		DataDir:             dataDir,
	}

	// A budget that comfortably covers one per-call timeout plus a retry sleep and
	// the successful retry -- still far shorter than the production 135s.
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	type result struct {
		out string
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := captureStdout(t, func() error { return o.run(ctx) })
		done <- result{out: out, err: err}
	}()

	const watchdog = 30 * time.Second
	select {
	case res := <-done:
		if res.err != nil {
			t.Fatalf("run() returned an error, want nil after a retried member list: %v", res.err)
		}
		if !strings.Contains(res.out, startedPeerEntry) {
			t.Fatalf("initial cluster %q does not include %q after the retry", strings.TrimSpace(res.out), startedPeerEntry)
		}
	case <-time.After(watchdog):
		t.Fatalf("run() did not return within %s", watchdog)
	}

	if got := calls.Load(); got < 2 {
		t.Fatalf("expected the member list to be retried (>=2 calls), got %d", got)
	}
}

// Test_sleepWithContext_interruptedByCancellation proves the retry sleep honors
// cancellation: when the context deadline fires mid-sleep, the wait returns
// promptly with the context error instead of blocking for the full duration.
// This is the regression guard for the "cancellation must interrupt the wait"
// requirement on the retry-sleep path -- a blind time.Sleep would block the full
// 10s and trip the watchdog below.
func Test_sleepWithContext_interruptedByCancellation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	start := time.Now()
	err := sleepWithContext(ctx, 10*time.Second)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("sleepWithContext returned nil; want the context error when the deadline fires during the sleep")
	}
	// Watchdog, not an exact-duration assertion.
	if elapsed > 5*time.Second {
		t.Fatalf("sleepWithContext did not honor cancellation: blocked %s of a 10s sleep", elapsed)
	}
}

// Test_sleepWithContext_completesWhenNotCancelled documents the happy path: a
// sleep shorter than the deadline returns nil after sleeping.
func Test_sleepWithContext_completesWhenNotCancelled(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := sleepWithContext(ctx, 10*time.Millisecond); err != nil {
		t.Fatalf("sleepWithContext returned %v; want nil for a sleep shorter than the deadline", err)
	}
}

var (
	emptyInitialCluster = ""
	startedEtcdMember   = &etcdserverpb.Member{Name: "etcd-0", PeerURLs: []string{"https://etcd-0:2380"}}
	unstartedEtcdMember = &etcdserverpb.Member{Name: "", PeerURLs: []string{"https://etcd-0:2380"}}
	notFoundEtcdMember  = &etcdserverpb.Member{Name: "not-found", PeerURLs: []string{"https://not-found:2380"}}
)

func Test_ensureValidMember(t *testing.T) {
	tests := map[string]struct {
		member               *etcdserverpb.Member
		dataDirExists        bool
		wantMemberFound      bool
		mismatchingClusterId bool
		wantInitialCluster   string
		wantErr              bool
		wantErrString        string
	}{
		"started member found no dataDir": {
			member:             startedEtcdMember,
			wantMemberFound:    true,
			dataDirExists:      false,
			wantInitialCluster: emptyInitialCluster,
			wantErr:            true,
			wantErrString:      "dataDir has been destroyed and must be removed from the cluster",
		},
		"started member found with dataDir": {
			member:             startedEtcdMember,
			wantMemberFound:    true,
			dataDirExists:      true,
			wantInitialCluster: emptyInitialCluster,
			wantErr:            false,
		},
		"member not found with dataDir": {
			member:             notFoundEtcdMember,
			wantMemberFound:    false,
			dataDirExists:      true,
			wantInitialCluster: emptyInitialCluster,
			wantErr:            true,
			wantErrString:      "check operator logs for possible scaling problems",
		},
		"member not found with dataDir and mismatching clusterid": {
			member:               notFoundEtcdMember,
			wantMemberFound:      true,
			mismatchingClusterId: true,
			dataDirExists:        true,
			wantInitialCluster:   "",
			wantErr:              false,
		},
		"member not found no dataDir": {
			member:             notFoundEtcdMember,
			wantMemberFound:    false,
			dataDirExists:      false,
			wantInitialCluster: emptyInitialCluster,
			wantErr:            true,
			wantErrString:      "check operator logs for possible scaling problems",
		},
		"unstarted member found with dataDir": {
			member:             unstartedEtcdMember,
			wantMemberFound:    true,
			dataDirExists:      true,
			wantInitialCluster: emptyInitialCluster,
			wantErr:            true,
			wantErrString:      "previous members dataDir exists: archiving",
		},
		"unstarted member found no dataDir": {
			member:             unstartedEtcdMember,
			wantMemberFound:    true,
			dataDirExists:      false,
			wantInitialCluster: "etcd-0=https://etcd-0:2380",
			wantErr:            false,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			o := DiscoverEtcdInitialClusterOptions{
				TargetPeerURLHost:   "etcd-0",
				TargetPeerURLScheme: "https",
				TargetPeerURLPort:   "2380",
				TargetName:          "etcd-0",
				DataDir:             "/tmp",
			}
			gotInitialCluster, gotMemberFound, err := o.getInitialCluster([]*etcdserverpb.Member{test.member}, test.dataDirExists, test.mismatchingClusterId)
			if gotInitialCluster != test.wantInitialCluster {
				t.Fatalf("initialCluster: want: %q, got: %q", test.wantInitialCluster, gotInitialCluster)
			}
			if err != nil && !test.wantErr {
				t.Fatalf("unexpected error: %v", err)
			}
			if err == nil && test.wantErr {
				t.Fatal("expected error got nil")
			}
			if gotMemberFound != test.wantMemberFound {
				t.Fatalf("memberFound: want %v, got %v", gotMemberFound, test.wantMemberFound)
			}
			if test.wantErrString != "" {
				regex := regexp.MustCompile(test.wantErrString)
				if len(regex.FindAll([]byte(err.Error()), -1)) != 1 {
					t.Fatalf("unexpected error wanted %q in %q", test.wantErrString, err.Error())
				}
			}
		})
	}

}
