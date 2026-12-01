package kapsule

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/no-inspi/karpenter-scaleway/pkg/scaleway"

	k8s "github.com/scaleway/scaleway-sdk-go/api/k8s/v1"
	corev1 "k8s.io/api/core/v1"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	karpcp "sigs.k8s.io/karpenter/pkg/cloudprovider"
)

// Delete removes the Kapsule pool backing the NodeClaim and makes sure its
// Instance is gone. Per the Karpenter contract it returns
// NodeClaimNotFoundError only once that is verified; any other return makes
// Karpenter call Delete again 5 s later.
//
// NodeClaimNotFound is returned when the Instance is gone (or none was ever
// known) and the pool is either gone or in "deleting". A pool Scaleway
// leaves stuck in "deleting" once its Instance has been terminated costs
// nothing; keeping the NodeClaim for it would block its finalizer and count
// it against the NodePool limits forever. Such pools are tracked by the
// garbage collector and the stuck-deleting alert.
//
// The actual work (waiting for a stable pool, DeletePool, terminating a
// stuck pool's Instance) runs in the background reaper, so a reconcile never
// blocks on Scaleway.
func (k *Kapsule) Delete(ctx context.Context, nc *karpv1.NodeClaim) error {
	poolID, err := k.poolIDFor(ctx, nc)
	if err != nil {
		return err
	}

	var pool *scaleway.KapsulePool
	var nodes []*scaleway.KapsuleNode
	if poolID != "" {
		p, err := k.kapsule.GetPool(ctx, poolID)
		switch {
		case errors.Is(err, scaleway.ErrPoolNotFound):
		case err != nil:
			return fmt.Errorf("get kapsule pool %s: %w", poolID, err)
		default:
			pool = p
			if nodes, err = k.kapsule.ListNodesForPool(ctx, poolID); err != nil {
				return fmt.Errorf("list nodes of kapsule pool %s: %w", poolID, err)
			}
		}
	}

	providerID := nc.Status.ProviderID
	if providerID == "" {
		for _, n := range nodes {
			if n.ProviderID != "" {
				providerID = n.ProviderID
			}
		}
	}

	k.recordUnregisteredDeletion(ctx, nc, nodes)

	instanceGone, err := k.instanceGone(ctx, providerID)
	if err != nil {
		return fmt.Errorf("delete NodeClaim %s: %w", nc.Name, err)
	}

	if instanceGone && (pool == nil || pool.Status == k8s.PoolStatusDeleting) {
		k.forgetDeletion(nc)
		k.log.Info("delete: pool and instance gone", "nodeclaim", nc.Name, "pool", poolID,
			"poolStatus", poolStatus(pool), "providerID", providerID)
		return karpcp.NewNodeClaimNotFoundError(fmt.Errorf("NodeClaim %s: pool %s (%s) and instance %q gone",
			nc.Name, poolID, poolStatus(pool), providerID))
	}

	if pool != nil {
		if k.reaper.cleanupPool(pool.ID, nc.Name, "nodeclaim_deleted") {
			k.log.Info("delete: cleaning up pool", "nodeclaim", nc.Name, "pool", pool.ID,
				"poolStatus", pool.Status, "providerID", providerID)
		}
		return fmt.Errorf("deleting NodeClaim %s: pool %s is %s, instance %q still present", nc.Name, pool.ID, pool.Status, providerID)
	}
	// The pool is gone but its Instance survived: terminate it directly.
	if k.reaper.terminateServerAsync(providerID, poolID, "pool_gone_instance_alive") {
		k.log.Info("delete: pool gone but instance still running, terminating it",
			"nodeclaim", nc.Name, "pool", poolID, "providerID", providerID)
	}
	return fmt.Errorf("deleting NodeClaim %s: pool %s gone but instance %s still running", nc.Name, poolID, providerID)
}

// poolIDFor returns the pool recorded on the NodeClaim, falling back to a
// scan of the pools' nodeclaim=<name> tag. Empty when no pool is found.
func (k *Kapsule) poolIDFor(ctx context.Context, nc *karpv1.NodeClaim) (string, error) {
	if id := nc.Annotations[PoolIDAnnotationKey]; id != "" {
		return id, nil
	}
	pools, err := k.kapsule.ListPools(ctx)
	if err != nil {
		return "", fmt.Errorf("list kapsule pools: %w", err)
	}
	for _, p := range pools {
		if p.NodeClaim == nc.Name {
			return p.ID, nil
		}
	}
	return "", nil
}

// instanceGone reports whether the Instance behind providerID no longer
// exists. No providerID means no Instance was ever known.
func (k *Kapsule) instanceGone(ctx context.Context, providerID string) (bool, error) {
	if providerID == "" {
		return true, nil
	}
	zone, id, err := scaleway.ParseProviderID(providerID)
	if err != nil {
		return false, err
	}
	_, err = k.servers.GetServer(ctx, zone, id)
	switch {
	case errors.Is(err, scaleway.ErrServerNotFound):
		return true, nil
	case err != nil:
		return false, fmt.Errorf("check instance %s: %w", providerID, err)
	default:
		return false, nil
	}
}

func poolStatus(p *scaleway.KapsulePool) string {
	if p == nil {
		return "gone"
	}
	return string(p.Status)
}

// recordUnregisteredDeletion reports to the breaker a NodeClaim that was
// launched (it has a providerID, so an Instance was billed) and is deleted
// without ever registering: in practice Karpenter's registration timeout,
// a node that booted but never joined the cluster. A node in creation_error
// counts as a capacity error (and masks the offering); anything else trips
// the breaker. Karpenter calls Delete repeatedly, so each NodeClaim is
// reported once.
func (k *Kapsule) recordUnregisteredDeletion(ctx context.Context, nc *karpv1.NodeClaim, nodes []*scaleway.KapsuleNode) {
	if nc.Status.ProviderID == "" || nc.StatusConditions().Get(karpv1.ConditionTypeRegistered).IsTrue() {
		return
	}
	if !k.markDeletionRecorded(nc) {
		return
	}
	for _, n := range nodes {
		if n.Status == k8s.NodeStatusCreationError {
			instanceType, zone := nc.Labels[corev1.LabelInstanceTypeStable], nc.Labels[corev1.LabelTopologyZone]
			k.unavailable.MarkUnavailable(instanceType, zone)
			k.breaker.RecordCapacityError(ctx, instanceType+"/"+zone)
			return
		}
	}
	// A NodeClaim deleted before Karpenter's registration timeout was
	// deleted on purpose (kubectl delete, NodePool or NodeClass removed),
	// not because its node failed to join: that is not a provisioning
	// failure.
	if age := time.Since(nc.CreationTimestamp.Time); !nc.CreationTimestamp.IsZero() && age < notRegisteredMinAge {
		k.log.Info("unregistered NodeClaim deleted before the registration timeout, not counted as a failure",
			"nodeclaim", nc.Name, "age", age.Round(time.Second))
		return
	}
	k.breaker.RecordFailure(ctx, TripNotRegistered, fmt.Sprintf("NodeClaim %s (providerID %s) deleted without ever registering",
		nc.Name, nc.Status.ProviderID))
}

// notRegisteredMinAge is the NodeClaim age from which an unregistered
// deletion is attributed to Karpenter's registration timeout (15 min,
// lifecycle/liveness.go), with a minute of margin.
const notRegisteredMinAge = 14 * time.Minute

func deletionKey(nc *karpv1.NodeClaim) string { return string(nc.UID) + "/" + nc.Name }

func (k *Kapsule) markDeletionRecorded(nc *karpv1.NodeClaim) bool {
	k.recordedMu.Lock()
	defer k.recordedMu.Unlock()
	if _, done := k.recorded[deletionKey(nc)]; done {
		return false
	}
	k.recorded[deletionKey(nc)] = struct{}{}
	return true
}

func (k *Kapsule) forgetDeletion(nc *karpv1.NodeClaim) {
	k.recordedMu.Lock()
	defer k.recordedMu.Unlock()
	delete(k.recorded, deletionKey(nc))
}
