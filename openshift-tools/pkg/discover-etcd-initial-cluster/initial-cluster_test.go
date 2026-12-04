package discover_etcd_initial_cluster

import (
	"crypto/x509"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"go.uber.org/zap"

	"go.etcd.io/etcd/api/v3/etcdserverpb"
	"go.etcd.io/etcd/client/pkg/v3/transport"
)

// Test_Run_startsAsMemberWhenEndpointUnreachableWithDataDir reproduces the
// single-node (SNO) upgrade hang from openshift/etcd#438: when the only
// endpoint is a not-yet-started local etcd and a data dir already exists, the
// helper must treat the unreachable endpoint as "I'm the only member, start
// etcd" and return promptly. Before the fix, clientv3.New no longer connects
// eagerly, so getClient() succeeded and the member-list loop blocked forever on
// an unreachable endpoint. Run() must return (nil) well within the deadline.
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

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run() returned an error, want nil (start as member): %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Run() did not return within 30s: the SNO hang is still present")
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
