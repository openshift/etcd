package discover_etcd_initial_cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go.uber.org/zap"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"

	"go.etcd.io/etcd/api/v3/etcdserverpb"
	"go.etcd.io/etcd/client/pkg/v3/transport"
	"go.etcd.io/etcd/client/v3"
)

const (
	// connectTimeout bounds how long getClient waits for the client's gRPC
	// connection to become ready. Keeping this short means an unreachable etcd
	// (for example the local member on a single-node restart) surfaces promptly
	// as "no endpoint became ready" instead of consuming the whole discovery
	// budget.
	connectTimeout = 2 * time.Second
	// memberListTimeout bounds each member-list request in the discovery loop so
	// that a loss of connectivity can never block the helper -- and therefore
	// etcd startup -- indefinitely.
	memberListTimeout = 2 * time.Second
	// retryInterval is how long discovery waits between member-list attempts when
	// the target member is not yet present (or a request failed).
	retryInterval = 1 * time.Second
	// discoveryBudget is the overall time discovery is allowed to run. The
	// startupProbe waits for 180s, so we give 135s to this process and leave 45s
	// for the etcd that runs after us. A single overall deadline -- rather than a
	// per-attempt count -- bounds the whole flow, including connection readiness,
	// member-list calls, and the sleeps between retries.
	discoveryBudget = 135 * time.Second
)

type DiscoverEtcdInitialClusterOptions struct {
	// TargetPeerURLHost is the host portion of the peer URL.  It is used to match on. (either IP or hostname)
	TargetPeerURLHost string
	// TargetPeerURLScheme is the host scheme of the peer URL.
	TargetPeerURLScheme string
	// TargetPeerURLPort is the host port of the peer URL.
	TargetPeerURLPort string
	// TargetName is the name to assign to this peer if we create it.
	TargetName string

	// CABundleFile is the file to use to trust the etcd server
	CABundleFile string
	// ClientCertFile is the client cert to use to authenticate this binary to etcd
	ClientCertFile string
	// ClientKeyFile is the client key to use to authenticate this binary to etcd
	ClientKeyFile string
	// Endpoints is a list of all the endpoints to use to try to contact etcd
	Endpoints []string

	// DataDir is the directory created when etcd starts the first time
	DataDir string
}

type revisionStruct struct {
	ClusterId uint64 `json:"clusterId,omitempty"`
}

func NewDiscoverEtcdInitialCluster() *DiscoverEtcdInitialClusterOptions {
	return &DiscoverEtcdInitialClusterOptions{
		TargetPeerURLScheme: "https",
		TargetPeerURLPort:   "2380",
	}
}

func NewDiscoverEtcdInitialClusterCommand() *cobra.Command {
	o := NewDiscoverEtcdInitialCluster()

	cmd := &cobra.Command{
		Use:   "discover-etcd-initial-cluster",
		Short: "output the value for ETCD_INITIAL_CLUSTER in openshift etcd static pod",
		Long: `output the value for ETCD_INITIAL_CLUSTER in openshift etcd static pod

Please see docs for more details:
https://github.com/openshift/cluster-etcd-operator/tree/master/docs/discover-etcd-initial-cluster.md
`,
		Run: func(cmd *cobra.Command, args []string) {
			if err := o.Validate(); err != nil {
				fmt.Fprint(os.Stderr, err)
				os.Exit(1)
			}

			if err := o.Run(); err != nil {
				fmt.Fprint(os.Stderr, err)
				os.Exit(1)
			}
		},
	}
	o.BindFlags(cmd.Flags())

	return cmd
}

func (o *DiscoverEtcdInitialClusterOptions) BindFlags(flags *pflag.FlagSet) {
	flags.StringVar(&o.CABundleFile, "cacert", o.CABundleFile, "file to use to verify the identity of the etcd server")
	flags.StringVar(&o.ClientCertFile, "cert", o.ClientCertFile, "client cert to use to authenticate this binary to etcd")
	flags.StringVar(&o.ClientKeyFile, "key", o.ClientKeyFile, "client key to use to authenticate this binary to etcd")
	flags.StringSliceVar(&o.Endpoints, "endpoints", o.Endpoints, "list of all the endpoints to use to try to contact etcd")
	flags.StringVar(&o.DataDir, "data-dir", o.DataDir, "dir to stat for existence of the member directory")
	flags.StringVar(&o.TargetPeerURLHost, "target-peer-url-host", o.TargetPeerURLHost, "host portion of the peer URL.  It is used to match on. (either IP or hostname)")
	flags.StringVar(&o.TargetName, "target-name", o.TargetName, "name to assign to this peer if we create it")
}

func (o *DiscoverEtcdInitialClusterOptions) Validate() error {
	if len(o.CABundleFile) == 0 {
		return fmt.Errorf("missing --cacert")
	}
	if len(o.ClientCertFile) == 0 {
		return fmt.Errorf("missing --cert")
	}
	if len(o.ClientKeyFile) == 0 {
		return fmt.Errorf("missing --key")
	}
	if len(o.Endpoints) == 0 {
		return fmt.Errorf("missing --endpoints")
	}
	if len(o.DataDir) == 0 {
		return fmt.Errorf("missing --data-dir")
	}
	if len(o.TargetPeerURLHost) == 0 {
		return fmt.Errorf("missing --target-peer-url-host")
	}
	if len(o.TargetName) == 0 {
		return fmt.Errorf("missing --target-name")
	}
	if len(o.TargetPeerURLPort) == 0 {
		return fmt.Errorf("missing TargetPeerURLPort")
	}
	if len(o.TargetPeerURLScheme) == 0 {
		return fmt.Errorf("missing TargetPeerURLScheme")
	}
	return nil
}

func (o *DiscoverEtcdInitialClusterOptions) Run() error {
	// A single overall context bounds the entire discovery flow -- connection
	// readiness, member-list calls, and the sleeps between retries. It is created
	// once, before endpoint readiness, so no later step can extend the budget.
	ctx, cancel := context.WithTimeout(context.Background(), discoveryBudget)
	defer cancel()
	return o.run(ctx)
}

// run performs discovery under the supplied context. It is unexported and
// context-accepting so tests can inject a short deadline without changing CLI
// flags or package-level timeouts.
func (o *DiscoverEtcdInitialClusterOptions) run(ctx context.Context) error {
	var dataDirExists bool
	// check if dataDir structure exists
	_, err := os.Stat(filepath.Join(o.DataDir, "member/snap"))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err == nil {
		fmt.Fprintf(os.Stderr, "dataDir is present on %s\n", o.TargetName)
		dataDirExists = true
	}

	client, err := o.getClient(ctx)

	// Condition: no endpoint became ready with dataDir
	// Possible reasons for this condition.
	// 1.) single node etcd cluster
	// 2.) transient networking problem
	// 3.) on and off flow
	// Result: start etcd with empty initial config.
	// This fallback is deliberately limited to the "no endpoint became ready"
	// case: once a connection is ready, a failed or timed-out member list is not
	// treated as a successful start -- discovery runs until it succeeds or the
	// overall deadline is reached.
	if err != nil && dataDirExists {
		fmt.Fprintf(os.Stderr, "no etcd endpoint became ready, but the server is already initialized as member %q before, starting as etcd member: %v", o.TargetName, err.Error())
		return nil
	}
	// Condition: no endpoint became ready, no dataDir
	// Possible reasons for the condition include transient network partition.
	// Result: return error and restart container
	if err != nil {
		return fmt.Errorf("failed to create etcd client: %v", err)
	}
	defer client.Close()

	localClusterIdentifier, err := o.findLocalClusterIdentifier()
	if err != nil {
		return fmt.Errorf("could not find local cluster id: %w", err)
	}

	attempt := 0
	for {
		// Honor the overall deadline before each attempt so the loop can never
		// outlive the discovery budget, regardless of per-call timeouts.
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("timed out during discovery: %w", err)
		}
		fmt.Fprintf(os.Stderr, "#### attempt %d\n", attempt)
		attempt++

		// Check member list on each iteration for changes.
		// Bound every request with a per-call deadline derived from the overall
		// context: the etcd client defaults to grpc.WaitForReady(true), so a
		// request made against an endpoint that has become unreachable would
		// otherwise block forever and prevent etcd from ever starting.
		listCtx, listCancel := context.WithTimeout(ctx, memberListTimeout)
		cluster, err := client.Cluster.(clientv3.NonLinearizeableMemberLister).NonLinearizeableMemberList(listCtx)
		listCancel()
		if err != nil {
			fmt.Fprintf(os.Stderr, "member list request failed: %v\n", err)
			if sleepErr := sleepWithContext(ctx, retryInterval); sleepErr != nil {
				return fmt.Errorf("timed out during discovery: %w", sleepErr)
			}
			continue
		}
		fmt.Fprintf(os.Stderr, "Live Cluster ID: [%s], local: [%s] \n",
			strconv.FormatUint(cluster.Header.ClusterId, 16),
			strconv.FormatUint(localClusterIdentifier, 16))
		logCurrentMembership(cluster.Members)

		mismatchingClusterId := localClusterIdentifier != 0 && cluster.Header.ClusterId != localClusterIdentifier

		initialCluster, memberFound, err := o.getInitialCluster(
			cluster.Members,
			dataDirExists,
			mismatchingClusterId)
		if err != nil && memberFound {
			return err
		}
		// If member is not yet part of the cluster print to stderr and retry.
		if err != nil && !memberFound {
			fmt.Fprintf(os.Stderr, "      %s\n#### sleeping...\n", err.Error())
			if sleepErr := sleepWithContext(ctx, retryInterval); sleepErr != nil {
				return fmt.Errorf("timed out during discovery: %w", sleepErr)
			}
			continue
		}
		// Empty string value for initialCluster is valid.
		// this is important to go as the only resulting string to stdout, as it is creating an env var in the pod yaml
		fmt.Println(initialCluster)

		return nil
	}
}

// sleepWithContext sleeps for d or until ctx is cancelled, whichever comes
// first, returning ctx.Err() if the context ended first. It lets retry sleeps
// honor the overall discovery deadline instead of blindly blocking.
func sleepWithContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (o *DiscoverEtcdInitialClusterOptions) getInitialCluster(members []*etcdserverpb.Member, dataDirExists, mismatchingClusterId bool) (string, bool, error) {
	target := url.URL{
		Scheme: o.TargetPeerURLScheme,
		Host:   fmt.Sprintf("%s:%s", o.TargetPeerURLHost, o.TargetPeerURLPort),
	}

	targetMember, memberFound := checkTargetMember(target, members)

	// Condition: unstarted member found, no dataDir
	// This member is part of the cluster but has not yet started. We know this because the name is populated at
	// runtime which this member does not have.
	// Result: populate initial cluster so etcd can communicate with peers during startup
	if memberFound && targetMember.Name == "" && !dataDirExists {
		return formatInitialCluster(o.TargetName, targetMember, members), memberFound, nil
	}

	// Condition: unstarted member found with dataDir
	// This member is part of the cluster but has not yet started, yet has a dataDir.
	// Result: archive old dataDir and return error which will restart container
	if memberFound && targetMember.Name == "" && dataDirExists {
		archivedDir, err := archiveDataDir(o.DataDir)
		if err != nil {
			return "", memberFound, err
		}
		return "", memberFound, fmt.Errorf("member %q is unstarted but previous members dataDir exists: archiving to %q", target.String(), archivedDir)
	}

	// Condition: started member found with dataDir
	// Result: start etcd with empty initial config
	if memberFound && dataDirExists {
		return "", memberFound, nil
	}

	// Condition: started member found, no dataDir
	// A member is not actually gone forever unless it is removed from cluster with MemberRemove or the dataDir is destroyed. Since
	// this is the latter. Do not let etcd start and report the condition as an error.
	// Result: return error and restart container
	if memberFound && !dataDirExists {
		return "", memberFound, fmt.Errorf("member %q dataDir has been destroyed and must be removed from the cluster", target.String())
	}

	// Condition: member not found with dataDir
	// The member has been removed from the cluster, likely from a restore operation.
	// Result: if the cluster ID does not match anymore, we're archiving the data dir and returning a signal to start etcd.
	// If it matches, there is a scaling problem and the datadir must be removed manually.
	if !memberFound && dataDirExists {
		if mismatchingClusterId {
			_, err := archiveDataDir(o.DataDir)
			if err != nil {
				return "", memberFound, err
			}

			return "", true, nil
		}

		return "", memberFound, fmt.Errorf("member %q not found in member list but dataDir exists, check operator logs for possible scaling problems\n", target.String())
	}

	// Condition: member not found, no dataDir
	// The member list does not reflect the target member as it is waiting to be scaled up.
	// Result: retry
	if !memberFound && !dataDirExists {
		return "", memberFound, fmt.Errorf("member %q not found in member list, check operator logs for possible scaling problems", target.String())
	}

	return "", memberFound, nil
}

func (o *DiscoverEtcdInitialClusterOptions) findLocalClusterIdentifier() (uint64, error) {
	// we favor the revision.json as its fastest to parse, if we error here we can still rely on the WAL parsing (slow)
	fromRevisionFile, revErr := o.findLocalClusterIdFromRevFile()
	// zero can also be returned when the revision file does not contain the ClusterId attribute
	if revErr != nil || fromRevisionFile == 0 {
		fmt.Fprintf(os.Stderr, "could not parse revision.json, falling back to WAL parsing. Err=%v", revErr)
		fromWal, walErr := o.findLocalClusterIdFromWal()
		if walErr != nil {
			return 0, fmt.Errorf("couldn't find cluster id in WAL or revision: %v", errors.Join(walErr, revErr))
		}
		return fromWal, nil
	}

	return fromRevisionFile, nil
}

func (o *DiscoverEtcdInitialClusterOptions) findLocalClusterIdFromRevFile() (uint64, error) {
	content, err := os.ReadFile(path.Join(o.DataDir, "revision.json"))
	if err != nil {
		return 0, err
	}

	result := revisionStruct{}
	err = json.Unmarshal(content, &result)
	if err != nil {
		return 0, err
	}

	return result.ClusterId, nil
}

func (o *DiscoverEtcdInitialClusterOptions) findLocalClusterIdFromWal() (uint64, error) {
	x, err := readClusterIdFromWAL(zap.NewNop(), o.DataDir)
	return uint64(x), err
}

func (o *DiscoverEtcdInitialClusterOptions) getClient(ctx context.Context) (*clientv3.Client, error) {
	tlsInfo := transport.TLSInfo{
		CertFile:      o.ClientCertFile,
		KeyFile:       o.ClientKeyFile,
		TrustedCAFile: o.CABundleFile,
	}
	tlsConfig, err := tlsInfo.ClientConfig()
	if err != nil {
		return nil, err
	}

	cfg := &clientv3.Config{
		Endpoints:   o.Endpoints,
		DialTimeout: connectTimeout,
		TLS:         tlsConfig,
	}

	client, err := clientv3.New(*cfg)
	if err != nil {
		return nil, err
	}

	// As of etcd 3.7, clientv3.New no longer establishes a connection eagerly:
	// it returns immediately and dials lazily on the first RPC (grpc.NewClient
	// ignores grpc.WithBlock, and DialTimeout no longer gates connection).
	// Callers of getClient rely on a connection failure to detect "etcd is not
	// reachable yet" -- most importantly a single-node member that is itself
	// restarting, where the only endpoint is the local etcd that has not come
	// up. Wait for the client's shared connection to become ready so an
	// unreachable etcd surfaces as an error here, instead of silently succeeding
	// and then blocking forever inside a member-list request later on. The
	// connection is load balanced over the whole endpoint set, so it becomes
	// ready as soon as any endpoint answers -- a healthy peer still lets us
	// proceed when the local etcd is down. The readiness wait is bounded by
	// connectTimeout but still honors the overall discovery deadline via ctx.
	readyCtx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	if err := waitForConnectionReady(readyCtx, client.ActiveConnection()); err != nil {
		client.Close()
		return nil, err
	}

	return client, nil
}

// waitForConnectionReady blocks until the gRPC connection reports Ready or ctx
// is cancelled. It mirrors the readiness wait the cluster-etcd-operator performs
// on its etcd client's active connection: because grpc.NewClient dials lazily,
// an idle connection is nudged with Connect() and we then wait for state
// transitions until it is ready or the deadline fires.
func waitForConnectionReady(ctx context.Context, conn *grpc.ClientConn) error {
	if conn == nil {
		return fmt.Errorf("no grpc connection")
	}
	for {
		state := conn.GetState()
		switch state {
		case connectivity.Ready:
			return nil
		case connectivity.Idle:
			conn.Connect()
		}
		if !conn.WaitForStateChange(ctx, state) {
			return fmt.Errorf("no etcd endpoint became ready (last connection state %s): %w", state, ctx.Err())
		}
	}
}

func archiveDataDir(dataDir string) (string, error) {
	// for testing
	if strings.HasPrefix(dataDir, "/tmp") {
		return "/tmp-removed-archive", nil
	}
	sourceDir := filepath.Join(dataDir, "member")
	targetDir := filepath.Join(sourceDir + "-removed-archive-" + time.Now().Format("2006-01-02-030405"))

	fmt.Fprintf(os.Stderr, "attempting to archive %s to %s", sourceDir, targetDir)
	if err := os.Rename(sourceDir, targetDir); err != nil {
		return "", err
	}
	fmt.Fprintf(os.Stdout, "moved datadir successfully to %s\n", targetDir)
	return targetDir, nil
}

func stringifyMember(member *etcdserverpb.Member) string {
	return fmt.Sprintf("{name=%q, peerURLs=[%s}, clientURLs=[%s]", member.Name, strings.Join(member.PeerURLs, ","), strings.Join(member.ClientURLs, ","))
}

// checkTargetMember populates the target member if it is part of the member list and print member details into etcd log.
func checkTargetMember(target url.URL, members []*etcdserverpb.Member) (*etcdserverpb.Member, bool) {
	for _, member := range members {
		for _, peerURL := range member.PeerURLs {
			if peerURL == target.String() {
				fmt.Fprintf(os.Stderr, "      target=%s\n", stringifyMember(member))
				return member, true
			}
		}
	}
	return nil, false
}

// logCurrentMembership prints the current etcd membership to the etcd logs.
func logCurrentMembership(members []*etcdserverpb.Member) {
	for _, member := range members {
		fmt.Fprintf(os.Stderr, "      member=%s\n", stringifyMember(member))
	}
	return
}

// formatInitialCluster populates the initial cluster comma delimited string in the format <peerName>=<peerUrl>.
func formatInitialCluster(targetName string, target *etcdserverpb.Member, members []*etcdserverpb.Member) string {
	var initialCluster []string
	for _, member := range members {
		if member.Name == "" { // this is the signal for whether or not a given peer is started
			continue
		}
		for _, peerURL := range member.PeerURLs {
			initialCluster = append(initialCluster, fmt.Sprintf("%s=%s", member.Name, peerURL))
		}
	}
	if target.Name == "" {
		// Adding unstarted member to the end of list
		initialCluster = append(initialCluster, fmt.Sprintf("%s=%s", targetName, target.PeerURLs[0]))
	}

	return strings.Join(initialCluster, ",")
}
