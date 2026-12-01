package kapsule

// Regression tests for the 2026-11 pprod incident: Create timed out, the
// failed pool was deleted while Scaleway was still provisioning it, the
// pool and node stayed in "deleting" forever and the Instance kept running
// outside the cluster.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/no-inspi/karpenter-scaleway/pkg/instancetype"
	"github.com/no-inspi/karpenter-scaleway/pkg/scaleway"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	k8s "github.com/scaleway/scaleway-sdk-go/api/k8s/v1"
	"github.com/scaleway/scaleway-sdk-go/scw"
	corev1 "k8s.io/api/core/v1"
	karpcp "sigs.k8s.io/karpenter/pkg/cloudprovider"
)

const (
	testInstanceID = "11111111-2222-3333-4444-555555555555"
	testProviderID = "scaleway://instance/fr-par-1/" + testInstanceID
)

// capturedLogs collects formatted log lines so tests can assert that a
// failed cleanup is visible rather than silently swallowed.
type capturedLogs struct {
	mu    sync.Mutex
	lines []string
}

func (c *capturedLogs) logger() logr.Logger {
	return funcr.New(func(prefix, args string) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.lines = append(c.lines, prefix+" "+args)
	}, funcr.Options{Verbosity: 1})
}

func (c *capturedLogs) contains(sub string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, l := range c.lines {
		if strings.Contains(l, sub) {
			return true
		}
	}
	return false
}

// timeoutAPI is a Create whose node never becomes Ready in time: the pool is
// left "scaling" with a node still "creating" that already has an Instance.
func timeoutAPI() *fakeKapsule {
	api := creationErrorAPI()
	api.createPoolFn = func(_ context.Context, p scaleway.CreatePoolParams) (*scaleway.KapsulePool, error) {
		return &scaleway.KapsulePool{ID: "pool-slow", NodeClaim: p.Name, NodeType: p.InstanceType, Zone: p.Zone, Size: 1,
			Status: k8s.PoolStatusScaling}, nil
	}
	api.waitForNodeFn = func(context.Context, string, time.Duration) (*scaleway.KapsuleNode, error) {
		return nil, context.DeadlineExceeded
	}
	api.setNodes("pool-slow", &scaleway.KapsuleNode{ID: "n-1", PoolID: "pool-slow", ProviderID: testProviderID, Status: k8s.NodeStatusCreating})
	return api
}

func newCleanupBackend(t *testing.T, api *fakeKapsule, servers *fakeServers) (*Kapsule, *capturedLogs) {
	t.Helper()
	bk := newKapsuleWithQuota(t, api, QuotaConfig{}, mkNodeClass(ceZone))
	logs := &capturedLogs{}
	bk.log = logs.logger()
	bk.servers = servers
	return bk, logs
}

// The pool is still scaling when Create gives up: DeletePool must wait for
// it to settle instead of racing the provisioning.
func TestCleanup_WaitsForScalingPoolBeforeDeleting(t *testing.T) {
	api := timeoutAPI()
	servers := newFakeServers(testInstanceID)
	bk, _ := newCleanupBackend(t, api, servers)
	bk.reaper.cfg.stableTimeout = time.Minute // never reached in this test
	api.onPoolDeleted = func(string) { servers.kill(testInstanceID) }

	start := time.Now()
	if _, err := bk.Create(context.Background(), mkNCForCreate("nc-slow", ceType, ceZone)); err == nil {
		t.Fatal("expected Create to fail")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Create must not block on the cleanup, took %s", elapsed)
	}

	time.Sleep(30 * time.Millisecond)
	if calls := api.deleteCalls(); len(calls) != 0 {
		t.Fatalf("DeletePool must not be called while the pool is scaling, got %v", calls)
	}

	// Scaleway finishes provisioning: pool ready, node ready.
	api.setPool(&scaleway.KapsulePool{ID: "pool-slow", NodeType: ceType, Zone: ceZone, Status: k8s.PoolStatusReady})
	api.setNodes("pool-slow", &scaleway.KapsuleNode{ID: "n-1", PoolID: "pool-slow", ProviderID: testProviderID, Status: k8s.NodeStatusReady})
	bk.reaper.wait()

	if calls := api.deleteCalls(); len(calls) != 1 || calls[0] != "pool-slow" {
		t.Fatalf("expected one DeletePool once the pool settled, got %v", calls)
	}
	if len(servers.calls()) != 0 {
		t.Fatalf("a normal pool deletion must not terminate the instance directly, got %v", servers.calls())
	}
}

// The pool never leaves "scaling": after stableTimeout the Instance is
// terminated first, then the pool is deleted.
func TestCleanup_PoolNeverSettlesTerminatesInstanceFirst(t *testing.T) {
	api := timeoutAPI()
	servers := newFakeServers(testInstanceID)
	bk, _ := newCleanupBackend(t, api, servers)

	_, _ = bk.Create(context.Background(), mkNCForCreate("nc-slow", ceType, ceZone))
	bk.reaper.wait()

	if got := servers.calls(); len(got) != 1 || got[0] != "fr-par-1/"+testInstanceID {
		t.Fatalf("expected the instance to be terminated, got %v", got)
	}
	if servers.isAlive(testInstanceID) {
		t.Fatal("instance must be gone")
	}
	if len(api.deleteCalls()) == 0 {
		t.Fatal("the pool must still be deleted after the instance")
	}
}

// DeletePool is rejected with transient_state a few times, then accepted.
func TestCleanup_DeletePoolTransientStateIsRetried(t *testing.T) {
	api := creationErrorAPI()
	api.deletePoolErrs = []error{errPoolScaling, errPoolScaling}
	servers := newFakeServers()
	bk, logs := newCleanupBackend(t, api, servers)

	_, err := bk.Create(context.Background(), mkNCForCreate("nc-ce", ceType, ceZone))
	if !karpcp.IsInsufficientCapacityError(err) {
		t.Fatalf("expected InsufficientCapacityError, got %v", err)
	}
	bk.reaper.wait()
	if calls := api.deleteCalls(); len(calls) != 3 {
		t.Fatalf("expected 3 DeletePool attempts (2 transient + 1 success), got %v", calls)
	}
	if !logs.contains("DeletePool rejected, retrying") {
		t.Fatalf("transient delete failures must be logged, got %v", logs.lines)
	}
	if !logs.contains("kapsule pool cleaned up") {
		t.Fatalf("successful cleanup must be logged, got %v", logs.lines)
	}
}

// The incident itself: DeletePool is accepted but the pool stays in
// "deleting" while its Instance keeps running.
func TestCleanup_PoolStuckDeletingTerminatesLiveInstance(t *testing.T) {
	api := creationErrorAPI()
	api.stuckDeleting = map[string]bool{"pool-failed": true}
	api.setNodes("pool-failed", &scaleway.KapsuleNode{ID: "n-1", PoolID: "pool-failed", ProviderID: testProviderID, Status: k8s.NodeStatusCreationError})
	servers := newFakeServers(testInstanceID)
	bk, logs := newCleanupBackend(t, api, servers)

	_, _ = bk.Create(context.Background(), mkNCForCreate("nc-ce", ceType, ceZone))
	bk.reaper.wait()

	if got := servers.calls(); len(got) != 1 || got[0] != "fr-par-1/"+testInstanceID {
		t.Fatalf("instance behind the stuck pool must be terminated, got %v", got)
	}
	if !logs.contains("pool left to Scaleway") {
		t.Fatalf("stuck pool must be logged, got %v", logs.lines)
	}
}

// Same situation, but the Instance is already gone: nothing to terminate.
func TestCleanup_PoolStuckDeletingWithDeadInstanceDoesNotTerminate(t *testing.T) {
	api := creationErrorAPI()
	api.stuckDeleting = map[string]bool{"pool-failed": true}
	api.setNodes("pool-failed", &scaleway.KapsuleNode{ID: "n-1", PoolID: "pool-failed", ProviderID: testProviderID, Status: k8s.NodeStatusDeleting})
	servers := newFakeServers() // instance already terminated
	bk, _ := newCleanupBackend(t, api, servers)

	_, _ = bk.Create(context.Background(), mkNCForCreate("nc-ce", ceType, ceZone))
	bk.reaper.wait()

	if got := servers.calls(); len(got) != 0 {
		t.Fatalf("no TerminateServer expected for a dead instance, got %v", got)
	}
}

// A ctx cancelled while Create waits (Karpenter giving up, leader loss) must
// not abort the cleanup.
func TestCleanup_SurvivesCancelledCreateContext(t *testing.T) {
	api := creationErrorAPI()
	ctx, cancel := context.WithCancel(context.Background())
	api.waitForNodeFn = func(context.Context, string, time.Duration) (*scaleway.KapsuleNode, error) {
		cancel()
		return nil, context.Canceled
	}
	bk, _ := newCleanupBackend(t, api, newFakeServers())

	if _, err := bk.Create(ctx, mkNCForCreate("nc-cancel", ceType, ceZone)); err == nil {
		t.Fatal("expected Create to fail")
	}
	bk.reaper.wait()
	if _, err := api.GetPool(context.Background(), "pool-failed"); err == nil {
		t.Fatal("the pool must be deleted even though the Create context was cancelled")
	}
}

// A permanent DeletePool failure is logged with the pool id and the cleanup
// gives up at its deadline (the GC takes over).
func TestCleanup_PermanentDeleteFailureIsBoundedAndLogged(t *testing.T) {
	api := creationErrorAPI()
	api.deletePoolErr = fmt.Errorf("delete pool pool-failed: %w", &scw.ResponseError{StatusCode: 403, Message: "forbidden"})
	bk, logs := newCleanupBackend(t, api, newFakeServers())
	bk.reaper.cfg.cleanupTimeout = 100 * time.Millisecond

	start := time.Now()
	_, err := bk.Create(context.Background(), mkNCForCreate("nc-ce", ceType, ceZone))
	if !karpcp.IsInsufficientCapacityError(err) {
		t.Fatalf("cleanup failure must not mask the ICE, got %v", err)
	}
	bk.reaper.wait()
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("cleanup not bounded: took %s", elapsed)
	}
	if !logs.contains("may be leaked") || !logs.contains("pool-failed") {
		t.Fatalf("give-up must be logged with the pool id, got %v", logs.lines)
	}
}

// Only one cleanup runs per pool.
func TestReaper_DeduplicatesPerPool(t *testing.T) {
	api := timeoutAPI()
	bk, _ := newCleanupBackend(t, api, newFakeServers(testInstanceID))
	bk.reaper.cfg.stableTimeout = time.Minute
	// The pool exists and is still scaling, so the first cleanup keeps
	// running until the test lets it finish.
	api.setPool(&scaleway.KapsulePool{ID: "pool-slow", Status: k8s.PoolStatusScaling})
	if !bk.reaper.cleanupPool("pool-slow", "nc", "test") {
		t.Fatal("first cleanup must start")
	}
	if bk.reaper.cleanupPool("pool-slow", "nc", "test") {
		t.Fatal("second cleanup of the same pool must be refused while the first runs")
	}
	api.setPool(&scaleway.KapsulePool{ID: "pool-slow", Status: k8s.PoolStatusReady})
	api.setNodes("pool-slow")
	bk.reaper.wait()
}

func TestPoolStable(t *testing.T) {
	node := func(s k8s.NodeStatus) *scaleway.KapsuleNode { return &scaleway.KapsuleNode{Status: s} }
	pool := func(s k8s.PoolStatus) *scaleway.KapsulePool { return &scaleway.KapsulePool{Status: s} }
	cases := []struct {
		name  string
		pool  *scaleway.KapsulePool
		nodes []*scaleway.KapsuleNode
		want  bool
	}{
		{"ready pool, ready node", pool(k8s.PoolStatusReady), []*scaleway.KapsuleNode{node(k8s.NodeStatusReady)}, true},
		{"ready pool, not_ready node", pool(k8s.PoolStatusReady), []*scaleway.KapsuleNode{node(k8s.NodeStatusNotReady)}, true},
		{"ready pool, no node", pool(k8s.PoolStatusReady), nil, true},
		{"scaling pool, creation_error node", pool(k8s.PoolStatusScaling), []*scaleway.KapsuleNode{node(k8s.NodeStatusCreationError)}, true},
		{"scaling pool, creating node", pool(k8s.PoolStatusScaling), []*scaleway.KapsuleNode{node(k8s.NodeStatusCreating)}, false},
		{"ready pool, starting node", pool(k8s.PoolStatusReady), []*scaleway.KapsuleNode{node(k8s.NodeStatusStarting)}, false},
		{"scaling pool, ready node", pool(k8s.PoolStatusScaling), []*scaleway.KapsuleNode{node(k8s.NodeStatusReady)}, false},
		{"upgrading pool", pool(k8s.PoolStatusUpgrading), nil, false},
	}
	for _, c := range cases {
		if got := poolStable(c.pool, c.nodes); got != c.want {
			t.Errorf("%s: poolStable = %v, want %v", c.name, got, c.want)
		}
	}
}

var errPoolScaling = fmt.Errorf("delete pool pool-failed: %w",
	&scw.TransientStateError{Resource: "pool", ResourceID: "pool-failed", CurrentState: "scaling"})

// Karpenter retrying Create for the same NodeClaim gets back (name conflict)
// the pool of the previous attempt, now in "deleting": it must not wait on
// it, and its live Instance must still be terminated.
func TestCreate_RefusesToAdoptDeletingPool(t *testing.T) {
	api := creationErrorAPI()
	api.createPoolFn = func(_ context.Context, p scaleway.CreatePoolParams) (*scaleway.KapsulePool, error) {
		return &scaleway.KapsulePool{ID: "pool-old", NodeClaim: p.Name, NodeType: p.InstanceType, Zone: p.Zone, Size: 1,
			Status: k8s.PoolStatusDeleting, UpdatedAt: time.Now().Add(-time.Hour)}, nil
	}
	waited := false
	api.waitForNodeFn = func(context.Context, string, time.Duration) (*scaleway.KapsuleNode, error) {
		waited = true
		return nil, context.DeadlineExceeded
	}
	api.stuckDeleting = map[string]bool{"pool-old": true}
	api.setNodes("pool-old", &scaleway.KapsuleNode{ID: "n-1", PoolID: "pool-old", ProviderID: testProviderID, Status: k8s.NodeStatusDeleting})
	servers := newFakeServers(testInstanceID)
	bk, _ := newCleanupBackend(t, api, servers)

	_, err := bk.Create(context.Background(), mkNCForCreate("nc-retry", ceType, ceZone))
	if err == nil || !strings.Contains(err.Error(), "being deleted") {
		t.Fatalf("expected a refusal to adopt the deleting pool, got %v", err)
	}
	if waited {
		t.Fatal("Create must not wait on a deleting pool")
	}
	bk.reaper.wait()
	if servers.isAlive(testInstanceID) {
		t.Fatal("the instance behind the stuck pool must be terminated")
	}
}

// I1: the pool never settles and Scaleway exposes no providerID and no
// tagged Instance: deleting it now could leak an Instance created later, so
// the reaper must not DeletePool (nothing is billed meanwhile).
func TestCleanup_TransientPoolWithoutInstanceIsNotDeleted(t *testing.T) {
	api := timeoutAPI()
	api.setNodes("pool-slow", &scaleway.KapsuleNode{ID: "n-1", PoolID: "pool-slow", Status: k8s.NodeStatusCreating})
	bk, _ := newCleanupBackend(t, api, newFakeServers())
	bk.reaper.cfg.cleanupTimeout = 150 * time.Millisecond

	_, _ = bk.Create(context.Background(), mkNCForCreate("nc-slow", ceType, ceZone))
	bk.reaper.wait()
	if calls := api.deleteCalls(); len(calls) != 0 {
		t.Fatalf("a transient pool with no known instance must not be deleted, got %v", calls)
	}
}

// I1: no providerID on the node yet, but the Instance exists and carries
// the Kapsule pool tag: it is found, terminated, then the pool is deleted.
func TestCleanup_FindsInstanceByPoolTag(t *testing.T) {
	api := timeoutAPI()
	api.setNodes("pool-slow", &scaleway.KapsuleNode{ID: "n-1", PoolID: "pool-slow", Status: k8s.NodeStatusCreating})
	servers := newFakeServers()
	servers.addTagged(testInstanceID, time.Now(), "kapsule=cluster-1", "pool=pool-slow", "karpenter-managed")
	bk, _ := newCleanupBackend(t, api, servers)

	_, _ = bk.Create(context.Background(), mkNCForCreate("nc-slow", ceType, ceZone))
	bk.reaper.wait()
	if servers.isAlive(testInstanceID) {
		t.Fatal("the instance found by tag must be terminated")
	}
	if len(api.deleteCalls()) == 0 {
		t.Fatal("the pool must be deleted once its instance is terminated")
	}
}

// I2: the pool is gone but its Instance survives and cannot be terminated
// right away (starting): the reaper keeps retrying instead of giving up.
func TestCleanup_PoolGoneRetriesInstanceTermination(t *testing.T) {
	api := creationErrorAPI()
	api.setNodes("pool-failed", &scaleway.KapsuleNode{ID: "n-1", PoolID: "pool-failed", ProviderID: testProviderID, Status: k8s.NodeStatusCreationError})
	servers := newFakeServers(testInstanceID)
	transient := &scw.TransientStateError{Resource: "instance_server", ResourceID: testInstanceID, CurrentState: "starting"}
	servers.terminateErrs = []error{transient, transient}
	bk, _ := newCleanupBackend(t, api, servers)

	_, _ = bk.Create(context.Background(), mkNCForCreate("nc-ce", ceType, ceZone))
	bk.reaper.wait()
	if servers.isAlive(testInstanceID) {
		t.Fatalf("the surviving instance must eventually be terminated, calls=%v", servers.calls())
	}
	if n := len(servers.calls()); n != 3 {
		t.Fatalf("expected 3 termination attempts (2 transient + 1 success), got %d", n)
	}
}

// I3: every Instance of the pool is tracked, not only the first one.
func TestCleanup_StuckPoolTerminatesEveryInstance(t *testing.T) {
	const other = "99999999-8888-7777-6666-555555555555"
	api := creationErrorAPI()
	api.stuckDeleting = map[string]bool{"pool-failed": true}
	api.setNodes("pool-failed",
		&scaleway.KapsuleNode{ID: "n-1", PoolID: "pool-failed", ProviderID: testProviderID, Status: k8s.NodeStatusCreationError},
		&scaleway.KapsuleNode{ID: "n-2", PoolID: "pool-failed", ProviderID: "scaleway://instance/fr-par-1/" + other, Status: k8s.NodeStatusCreating})
	servers := newFakeServers(testInstanceID, other)
	bk, _ := newCleanupBackend(t, api, servers)

	_, _ = bk.Create(context.Background(), mkNCForCreate("nc-ce", ceType, ceZone))
	bk.reaper.wait()
	if servers.isAlive(testInstanceID) || servers.isAlive(other) {
		t.Fatalf("both instances must be terminated, calls=%v", servers.calls())
	}
}

func TestLoadCreateTimeout(t *testing.T) {
	cases := []struct {
		env  string
		want time.Duration
	}{
		{"", defaultCreateTimeout},
		{"2m30s", 150 * time.Second},
		{"10m", maxCreateTimeout},
		{"garbage", defaultCreateTimeout},
		{"-1m", defaultCreateTimeout},
	}
	for _, c := range cases {
		t.Setenv(envCreateTimeout, c.env)
		if got := LoadCreateTimeout(logr.Discard()); got != c.want {
			t.Errorf("KAPSULE_CREATE_TIMEOUT=%q: got %s, want %s", c.env, got, c.want)
		}
	}
}

// Create waits for the Instance (providerID), bounded by the configured
// createTimeout, and hands the NodeClaim back without waiting for Ready.
func TestCreate_ReturnsOnceInstanceExists(t *testing.T) {
	api := creationErrorAPI()
	var gotTimeout time.Duration
	api.waitForNodeFn = func(_ context.Context, poolID string, timeout time.Duration) (*scaleway.KapsuleNode, error) {
		gotTimeout = timeout
		return &scaleway.KapsuleNode{ID: "n-1", PoolID: poolID, ProviderID: testProviderID, Status: k8s.NodeStatusStarting}, nil
	}
	bk, _ := newCleanupBackend(t, api, newFakeServers(testInstanceID))
	bk.createTimeout = 90 * time.Second

	out, err := bk.Create(context.Background(), mkNCForCreate("nc-ok", ceType, ceZone))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if out.Status.ProviderID != testProviderID {
		t.Fatalf("providerID = %q, want %q", out.Status.ProviderID, testProviderID)
	}
	if gotTimeout != 90*time.Second {
		t.Fatalf("wait timeout = %s, want the configured 90s", gotTimeout)
	}
	bk.reaper.wait()
	if calls := api.deleteCalls(); len(calls) != 0 {
		t.Fatalf("a launched NodeClaim's pool must not be deleted, got %v", calls)
	}
	if bk.breaker.IsOpen() {
		t.Fatal("a successful Create must not trip the breaker")
	}
}

// Create returns before the Node exists, so the NodeClaim must carry the
// instance type's capacity: with an empty Allocatable, Karpenter sees the
// in-flight node as full and launches more NodeClaims for the same pods.
func TestCreate_SetsCapacityAndAllocatable(t *testing.T) {
	api := creationErrorAPI()
	api.waitForNodeFn = func(_ context.Context, poolID string, _ time.Duration) (*scaleway.KapsuleNode, error) {
		return &scaleway.KapsuleNode{ID: "n-1", PoolID: poolID, ProviderID: testProviderID, Status: k8s.NodeStatusCreating}, nil
	}
	bk, _ := newCleanupBackend(t, api, newFakeServers(testInstanceID))

	out, err := bk.Create(context.Background(), mkNCForCreate("nc-cap", ceType, ceZone))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	want := instancetype.Lookup(ceType)
	if want == nil {
		t.Fatalf("precondition: %s must be in the catalog", ceType)
	}
	for _, res := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory, corev1.ResourcePods, corev1.ResourceEphemeralStorage} {
		if q := out.Status.Allocatable[res]; q.IsZero() {
			t.Errorf("Allocatable[%s] is empty: %v", res, out.Status.Allocatable)
		}
		if q := out.Status.Capacity[res]; q.IsZero() {
			t.Errorf("Capacity[%s] is empty: %v", res, out.Status.Capacity)
		}
	}
	if a, c := out.Status.Allocatable[corev1.ResourceMemory], out.Status.Capacity[corev1.ResourceMemory]; a.Cmp(c) >= 0 {
		t.Errorf("allocatable memory %s must be below capacity %s (overhead)", a.String(), c.String())
	}
}

// Review finding: a failed Instance listing must not be read as "this pool
// has no Instance" (the cleanup would report success while it runs).
func TestCleanup_ListServersFailureIsNotNoInstance(t *testing.T) {
	api := creationErrorAPI() // pool ready, deleted at once, node without providerID
	servers := newFakeServers()
	servers.addTagged(testInstanceID, time.Now(), "kapsule=cluster-1", "pool=pool-failed", "karpenter-managed")
	servers.listErr = errors.New("503 service unavailable")
	bk, logs := newCleanupBackend(t, api, servers)
	bk.reaper.cfg.cleanupTimeout = 100 * time.Millisecond

	_, _ = bk.Create(context.Background(), mkNCForCreate("nc-ce", ceType, ceZone))
	bk.reaper.wait()
	if logs.contains("kapsule pool cleaned up") {
		t.Fatal("cleanup must not report success while the instance listing fails")
	}
	if !logs.contains("may be leaked") {
		t.Fatalf("the give-up must be logged for the GC to take over, got %v", logs.lines)
	}

	// Once the API answers again, the instance is found and terminated.
	servers.mu.Lock()
	servers.listErr = nil
	servers.mu.Unlock()
	bk.reaper.cfg.cleanupTimeout = 2 * time.Second
	bk.reaper.cleanupPool("pool-failed", "nc-ce", "retry")
	bk.reaper.wait()
	if servers.isAlive(testInstanceID) {
		t.Fatal("instance must be terminated once it can be listed")
	}
}
