package kapsule

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/no-inspi/karpenter-scaleway/pkg/scaleway"

	k8s "github.com/scaleway/scaleway-sdk-go/api/k8s/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	karpcp "sigs.k8s.io/karpenter/pkg/cloudprovider"
)

func newDeleteBackend(t *testing.T, api *fakeKapsule, servers *fakeServers) *Kapsule {
	t.Helper()
	bk := newKapsule(t, api, fake.NewClientBuilder().WithScheme(newScheme(t)).Build())
	bk.servers = servers
	return bk
}

// registeredNC is a NodeClaim that joined the cluster normally.
func registeredNC(name, poolID string) *karpv1.NodeClaim {
	nc := &karpv1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("uid-" + name)}}
	if poolID != "" {
		nc.Annotations = map[string]string{PoolIDAnnotationKey: poolID}
	}
	nc.Status.ProviderID = testProviderID
	nc.StatusConditions().SetTrue(karpv1.ConditionTypeRegistered)
	return nc
}

func livePool(api *fakeKapsule, id string, status k8s.PoolStatus, nodeStatus k8s.NodeStatus) {
	api.setPool(&scaleway.KapsulePool{ID: id, NodeClaim: "nc-1", Status: status, UpdatedAt: time.Now()})
	api.setNodes(id, &scaleway.KapsuleNode{ID: "n-1", PoolID: id, ProviderID: testProviderID, Status: nodeStatus})
}

// Karpenter calls Delete until it gets NodeClaimNotFound: the first call
// starts the deletion and must not claim success, a later one confirms it.
func TestDelete_CalledTwice(t *testing.T) {
	api := &fakeKapsule{}
	livePool(api, "pool-1", k8s.PoolStatusReady, k8s.NodeStatusReady)
	servers := newFakeServers(testInstanceID)
	api.onPoolDeleted = func(string) { servers.kill(testInstanceID) }
	bk := newDeleteBackend(t, api, servers)
	nc := registeredNC("nc-1", "pool-1")

	err := bk.Delete(context.Background(), nc)
	if err == nil || karpcp.IsNodeClaimNotFoundError(err) {
		t.Fatalf("first Delete must report the deletion in progress, got %v", err)
	}
	bk.reaper.wait()
	if calls := api.deleteCalls(); len(calls) != 1 || calls[0] != "pool-1" {
		t.Fatalf("expected DeletePool(pool-1), got %v", calls)
	}

	if err := bk.Delete(context.Background(), nc); !karpcp.IsNodeClaimNotFoundError(err) {
		t.Fatalf("second Delete must confirm the deletion, got %v", err)
	}
	if err := bk.Delete(context.Background(), nc); !karpcp.IsNodeClaimNotFoundError(err) {
		t.Fatalf("Delete must stay idempotent, got %v", err)
	}
	if len(api.deleteCalls()) != 1 {
		t.Fatalf("no extra DeletePool expected, got %v", api.deleteCalls())
	}
	if len(servers.calls()) != 0 {
		t.Fatalf("a normal deletion must not terminate the instance directly, got %v", servers.calls())
	}
}

// The incident: the pool is accepted for deletion but stays in "deleting"
// while the Instance runs. Delete must not report success until the
// Instance is terminated.
func TestDelete_PoolStuckDeletingWithLiveInstance(t *testing.T) {
	api := &fakeKapsule{}
	api.setPool(&scaleway.KapsulePool{ID: "pool-1", NodeClaim: "nc-1", Status: k8s.PoolStatusDeleting, UpdatedAt: time.Now().Add(-time.Hour)})
	api.setNodes("pool-1", &scaleway.KapsuleNode{ID: "n-1", PoolID: "pool-1", ProviderID: testProviderID, Status: k8s.NodeStatusDeleting})
	api.stuckDeleting = map[string]bool{"pool-1": true}
	servers := newFakeServers(testInstanceID)
	bk := newDeleteBackend(t, api, servers)
	nc := registeredNC("nc-1", "pool-1")

	err := bk.Delete(context.Background(), nc)
	if err == nil || karpcp.IsNodeClaimNotFoundError(err) {
		t.Fatalf("Delete must not succeed while the instance runs, got %v", err)
	}
	bk.reaper.wait()
	if got := servers.calls(); len(got) != 1 || got[0] != "fr-par-1/"+testInstanceID {
		t.Fatalf("instance must be terminated directly, got %v", got)
	}
	if err := bk.Delete(context.Background(), nc); !karpcp.IsNodeClaimNotFoundError(err) {
		t.Fatalf("pool stuck in deleting + instance gone must release the NodeClaim, got %v", err)
	}
}

// Recently deleting pool: wait, do not terminate yet.
func TestDelete_PoolRecentlyDeletingWaits(t *testing.T) {
	api := &fakeKapsule{}
	api.setPool(&scaleway.KapsulePool{ID: "pool-1", NodeClaim: "nc-1", Status: k8s.PoolStatusDeleting, UpdatedAt: time.Now()})
	api.setNodes("pool-1", &scaleway.KapsuleNode{ID: "n-1", PoolID: "pool-1", ProviderID: testProviderID, Status: k8s.NodeStatusDeleting})
	servers := newFakeServers(testInstanceID)
	bk := newDeleteBackend(t, api, servers)
	bk.reaper.cfg.deletingGrace = time.Hour
	bk.reaper.cfg.cleanupTimeout = 50 * time.Millisecond

	if err := bk.Delete(context.Background(), registeredNC("nc-1", "pool-1")); karpcp.IsNodeClaimNotFoundError(err) {
		t.Fatal("a pool still deleting with its instance alive is not gone")
	}
	bk.reaper.wait()
	if len(servers.calls()) != 0 {
		t.Fatalf("no direct termination within the deleting grace period, got %v", servers.calls())
	}
}

// Pool already gone but the Instance survived.
func TestDelete_PoolGoneInstanceAliveTerminatesIt(t *testing.T) {
	api := &fakeKapsule{}
	servers := newFakeServers(testInstanceID)
	bk := newDeleteBackend(t, api, servers)
	nc := registeredNC("nc-1", "pool-gone")

	if err := bk.Delete(context.Background(), nc); err == nil || karpcp.IsNodeClaimNotFoundError(err) {
		t.Fatalf("Delete must not succeed while the instance runs, got %v", err)
	}
	bk.reaper.wait()
	if servers.isAlive(testInstanceID) {
		t.Fatal("instance must be terminated")
	}
	if err := bk.Delete(context.Background(), nc); !karpcp.IsNodeClaimNotFoundError(err) {
		t.Fatalf("expected NodeClaimNotFound once the instance is gone, got %v", err)
	}
}

func TestDelete_NothingLeftReturnsNotFound(t *testing.T) {
	bk := newDeleteBackend(t, &fakeKapsule{}, newFakeServers())
	if err := bk.Delete(context.Background(), registeredNC("nc-1", "pool-gone")); !karpcp.IsNodeClaimNotFoundError(err) {
		t.Fatalf("expected NodeClaimNotFound, got %v", err)
	}
}

// Without the annotation, the pool is found through its nodeclaim= tag.
func TestDelete_FallsBackToPoolTagLookup(t *testing.T) {
	api := &fakeKapsule{listResp: []*scaleway.KapsulePool{
		{ID: "pool-other", NodeClaim: "other-nc", Status: k8s.PoolStatusReady},
		{ID: "pool-target", NodeClaim: "nc-2", Status: k8s.PoolStatusReady},
	}}
	api.setNodes("pool-target", &scaleway.KapsuleNode{ID: "n-1", PoolID: "pool-target", ProviderID: testProviderID, Status: k8s.NodeStatusReady})
	bk := newDeleteBackend(t, api, newFakeServers(testInstanceID))

	_ = bk.Delete(context.Background(), registeredNC("nc-2", ""))
	bk.reaper.wait()
	if calls := api.deleteCalls(); len(calls) != 1 || calls[0] != "pool-target" {
		t.Fatalf("expected DeletePool(pool-target), got %v", calls)
	}
}

// If the Instance state cannot be read, Delete must not claim success.
func TestDelete_InstanceCheckErrorIsNotNotFound(t *testing.T) {
	servers := newFakeServers(testInstanceID)
	servers.getErr = errors.New("503")
	bk := newDeleteBackend(t, &fakeKapsule{}, servers)
	err := bk.Delete(context.Background(), registeredNC("nc-1", "pool-gone"))
	if err == nil || karpcp.IsNodeClaimNotFoundError(err) {
		t.Fatalf("expected a retryable error, got %v", err)
	}
}

// A pool still provisioning is not deleted until it settles.
func TestDelete_ScalingPoolNotDeletedYet(t *testing.T) {
	api := &fakeKapsule{}
	livePool(api, "pool-1", k8s.PoolStatusScaling, k8s.NodeStatusCreating)
	bk := newDeleteBackend(t, api, newFakeServers(testInstanceID))
	bk.reaper.cfg.stableTimeout = time.Hour
	bk.reaper.cfg.cleanupTimeout = 50 * time.Millisecond

	_ = bk.Delete(context.Background(), registeredNC("nc-1", "pool-1"))
	bk.reaper.wait()
	if calls := api.deleteCalls(); len(calls) != 0 {
		t.Fatalf("DeletePool must wait for the pool to settle, got %v", calls)
	}
}

// A launched NodeClaim whose node is in creation_error counts as a capacity
// error, once, however many times Karpenter calls Delete.
func TestDelete_UnregisteredCreationErrorCountsOnce(t *testing.T) {
	api := &fakeKapsule{}
	livePool(api, "pool-1", k8s.PoolStatusScaling, k8s.NodeStatusCreationError)
	bk := newDeleteBackend(t, api, newFakeServers(testInstanceID))
	nc := &karpv1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Name: "nc-1", UID: "uid-1",
		Annotations: map[string]string{PoolIDAnnotationKey: "pool-1"},
		Labels:      map[string]string{corev1.LabelInstanceTypeStable: ceType, corev1.LabelTopologyZone: ceZone}}}
	nc.Status.ProviderID = testProviderID

	for i := 0; i < 3; i++ {
		_ = bk.Delete(context.Background(), nc)
	}
	if bk.breaker.IsOpen() {
		t.Fatal("one creation_error, even seen by 3 Delete calls, must not trip the breaker")
	}
	if !bk.unavailable.IsUnavailable(ceType, ceZone) {
		t.Fatal("the offering must be masked")
	}
}
