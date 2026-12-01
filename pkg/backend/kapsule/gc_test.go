package kapsule

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/no-inspi/karpenter-scaleway/pkg/scaleway"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus/testutil"
	k8s "github.com/scaleway/scaleway-sdk-go/api/k8s/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
)

func newGCBackend(t *testing.T, api *fakeKapsule, servers *fakeServers, nodeClaims ...string) *Kapsule {
	t.Helper()
	objs := make([]client.Object, 0, len(nodeClaims))
	for _, name := range nodeClaims {
		objs = append(objs, &karpv1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Name: name}})
	}
	kc := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(objs...).Build()
	bk := newKapsule(t, api, kc)
	bk.servers = servers
	bk.gc = GCConfig{OrphanGrace: 10 * time.Minute, DeletingGrace: 10 * time.Minute}.withDefaults()
	bk.clusterID = "cluster-1"
	return bk
}

func ago(d time.Duration) time.Time { return time.Now().Add(-d) }

// kapsuleTags are the tags Kapsule puts on a node Instance of pool poolID.
func kapsuleTags(poolID string) []string {
	return []string{"kapsule=cluster-1", "pool=" + poolID, "karpenter-managed", "nodeclaim=nc-gone"}
}

func TestGC_DeletesOldOrphanPool(t *testing.T) {
	api := &fakeKapsule{listResp: []*scaleway.KapsulePool{
		{ID: "pool-orphan", NodeClaim: "nc-gone", Status: k8s.PoolStatusReady, CreatedAt: ago(time.Hour), UpdatedAt: ago(time.Hour)},
	}}
	bk := newGCBackend(t, api, newFakeServers())

	bk.RunGC(context.Background())
	bk.reaper.wait()
	if calls := api.deleteCalls(); len(calls) != 1 || calls[0] != "pool-orphan" {
		t.Fatalf("orphan pool must be deleted, got %v", calls)
	}
}

func TestGC_LeavesYoungOrphanAndOwnedPools(t *testing.T) {
	api := &fakeKapsule{listResp: []*scaleway.KapsulePool{
		{ID: "pool-young", NodeClaim: "nc-gone", Status: k8s.PoolStatusScaling, CreatedAt: ago(time.Minute)},
		{ID: "pool-owned", NodeClaim: "nc-live", Status: k8s.PoolStatusReady, CreatedAt: ago(48 * time.Hour)},
	}}
	bk := newGCBackend(t, api, newFakeServers(), "nc-live")

	bk.RunGC(context.Background())
	bk.reaper.wait()
	if calls := api.deleteCalls(); len(calls) != 0 {
		t.Fatalf("young orphans and pools with a NodeClaim must be left alone, got %v", calls)
	}
}

// The incident: pools stuck in "deleting" with their Instance still running.
func TestGC_TerminatesLiveInstanceOfStuckDeletingPool(t *testing.T) {
	api := &fakeKapsule{listResp: []*scaleway.KapsulePool{
		{ID: "pool-stuck", NodeClaim: "nc-gone", Status: k8s.PoolStatusDeleting, CreatedAt: ago(50 * time.Hour), UpdatedAt: ago(48 * time.Hour)},
	}}
	servers := newFakeServers()
	servers.addTagged(testInstanceID, ago(50*time.Hour), kapsuleTags("pool-stuck")...)
	bk := newGCBackend(t, api, servers)
	before := testutil.ToFloat64(gcActions.WithLabelValues("terminate_instance", "false"))

	bk.RunGC(context.Background())
	bk.reaper.wait()

	if got := servers.calls(); len(got) != 1 || got[0] != "fr-par-1/"+testInstanceID {
		t.Fatalf("instance must be terminated, got %v", got)
	}
	if len(api.deleteCalls()) != 0 {
		t.Fatalf("a pool already deleting must not get another DeletePool, got %v", api.deleteCalls())
	}
	if d := testutil.ToFloat64(gcActions.WithLabelValues("terminate_instance", "false")) - before; d != 1 {
		t.Fatalf("gc_actions_total{terminate_instance} delta = %v, want 1", d)
	}
	if v := testutil.ToFloat64(poolDeletingOldest); v < (48 * time.Hour).Seconds() {
		t.Fatalf("pool_deleting_oldest_seconds = %v, want >= 48h", v)
	}
}

func TestGC_StuckDeletingWithDeadInstanceDoesNothing(t *testing.T) {
	api := &fakeKapsule{listResp: []*scaleway.KapsulePool{
		{ID: "pool-stuck", NodeClaim: "nc-gone", Status: k8s.PoolStatusDeleting, UpdatedAt: ago(48 * time.Hour)},
	}}
	servers := newFakeServers() // already terminated by hand
	bk := newGCBackend(t, api, servers)
	errsBefore := testutil.ToFloat64(gcErrors)

	bk.RunGC(context.Background())
	bk.reaper.wait()
	if len(servers.calls()) != 0 || len(api.deleteCalls()) != 0 {
		t.Fatalf("nothing to do, got terminate=%v delete=%v", servers.calls(), api.deleteCalls())
	}
	if d := testutil.ToFloat64(gcErrors) - errsBefore; d != 0 {
		t.Fatalf("unexpected GC errors: %v", d)
	}
}

// The pool is gone but its Instance survived (no NodeClaim, so Karpenter
// will never call Delete for it).
func TestGC_TerminatesInstanceOfGonePool(t *testing.T) {
	api := &fakeKapsule{}
	servers := newFakeServers()
	servers.addTagged(testInstanceID, ago(time.Hour), kapsuleTags("pool-gone")...)
	bk := newGCBackend(t, api, servers)

	bk.RunGC(context.Background())
	bk.reaper.wait()
	if servers.isAlive(testInstanceID) {
		t.Fatal("instance of a gone pool must be terminated")
	}
}

// A brand new Instance whose pool is not in the listing yet must be left
// alone (the pool may have been created after ListPools).
func TestGC_LeavesYoungInstanceAndRacingPoolAlone(t *testing.T) {
	const racing = "99999999-8888-7777-6666-555555555555"
	api := &fakeKapsule{}
	api.getPoolFn = func(id string) (*scaleway.KapsulePool, error) {
		if id == "pool-new" {
			return &scaleway.KapsulePool{ID: id, Status: k8s.PoolStatusScaling}, nil
		}
		return nil, fmt.Errorf("pool %s: %w", id, scaleway.ErrPoolNotFound)
	}
	servers := newFakeServers()
	servers.addTagged(testInstanceID, ago(time.Minute), kapsuleTags("pool-gone")...)
	servers.addTagged(racing, ago(time.Hour), kapsuleTags("pool-new")...)
	bk := newGCBackend(t, api, servers)

	bk.RunGC(context.Background())
	bk.reaper.wait()
	if len(servers.calls()) != 0 {
		t.Fatalf("young instances and instances of a live pool must be left alone, got %v", servers.calls())
	}
}

// Instances of other clusters or not managed by Karpenter are never listed.
func TestGC_IgnoresInstancesOfOtherClusters(t *testing.T) {
	api := &fakeKapsule{}
	servers := newFakeServers()
	servers.addTagged(testInstanceID, ago(time.Hour), "kapsule=other-cluster", "pool=pool-x", "karpenter-managed")
	bk := newGCBackend(t, api, servers)

	bk.RunGC(context.Background())
	bk.reaper.wait()
	if len(servers.calls()) != 0 {
		t.Fatalf("other clusters' instances must be untouched, got %v", servers.calls())
	}
}

func TestGC_RecentlyDeletingPoolIsLeftAlone(t *testing.T) {
	api := &fakeKapsule{listResp: []*scaleway.KapsulePool{
		{ID: "pool-del", NodeClaim: "nc-gone", Status: k8s.PoolStatusDeleting, UpdatedAt: ago(time.Minute)},
	}}
	servers := newFakeServers()
	servers.addTagged(testInstanceID, ago(time.Hour), kapsuleTags("pool-del")...)
	bk := newGCBackend(t, api, servers)

	bk.RunGC(context.Background())
	bk.reaper.wait()
	if len(servers.calls()) != 0 || len(api.deleteCalls()) != 0 {
		t.Fatalf("a pool deleting for 1m is normal churn, got terminate=%v delete=%v", servers.calls(), api.deleteCalls())
	}
}

func TestGC_DryRunDoesNothing(t *testing.T) {
	api := &fakeKapsule{listResp: []*scaleway.KapsulePool{
		{ID: "pool-orphan", NodeClaim: "nc-gone", Status: k8s.PoolStatusReady, CreatedAt: ago(time.Hour)},
		{ID: "pool-stuck", NodeClaim: "nc-gone-2", Status: k8s.PoolStatusDeleting, UpdatedAt: ago(48 * time.Hour)},
	}}
	servers := newFakeServers()
	servers.addTagged(testInstanceID, ago(50*time.Hour), kapsuleTags("pool-stuck")...)
	bk := newGCBackend(t, api, servers)
	bk.gc.DryRun = true
	before := testutil.ToFloat64(gcActions.WithLabelValues("delete_orphan_pool", "true"))

	bk.RunGC(context.Background())
	bk.reaper.wait()
	if len(servers.calls()) != 0 || len(api.deleteCalls()) != 0 {
		t.Fatalf("dry run must not act, got terminate=%v delete=%v", servers.calls(), api.deleteCalls())
	}
	if d := testutil.ToFloat64(gcActions.WithLabelValues("delete_orphan_pool", "true")) - before; d != 1 {
		t.Fatalf("dry-run actions must still be counted, delta = %v", d)
	}
}

func TestGC_ListPoolsErrorCountsAndStops(t *testing.T) {
	api := &fakeKapsule{listErr: errors.New("503")}
	bk := newGCBackend(t, api, newFakeServers())
	before := testutil.ToFloat64(gcErrors)
	bk.RunGC(context.Background())
	if d := testutil.ToFloat64(gcErrors) - before; d != 1 {
		t.Fatalf("gc_errors_total delta = %v, want 1", d)
	}
}

func TestGC_StartStopsWithContext(t *testing.T) {
	bk := newGCBackend(t, &fakeKapsule{}, newFakeServers())
	bk.gc.Interval = time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- bk.Start(ctx) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Start must return when ctx is done")
	}
}

func TestLoadGCConfig(t *testing.T) {
	t.Setenv(envGCEnabled, "false")
	t.Setenv(envGCDryRun, "true")
	t.Setenv(envGCInterval, "30s")
	t.Setenv(envGCDeletingGrace, "15m")
	c := LoadGCConfig(logr.Discard())
	if !c.Disabled || !c.DryRun || c.Interval != 30*time.Second || c.DeletingGrace != 15*time.Minute || c.OrphanGrace != defaultGCOrphanGrace {
		t.Fatalf("unexpected config %+v", c)
	}
}
