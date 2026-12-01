package kapsule

// Regression tests — Kapsule node stuck in creation_error.
//
// Scenario: under Scaleway capacity pressure the instance backing a freshly
// created pool lands in the terminal "creation_error" status. Before the fix
// the backend waited the whole createTimeout, then returned a generic error,
// and Karpenter retried the exact same (instance type, zone) offering.
//
// Expected: Create deletes the failed pool, returns an
// InsufficientCapacityError, and GetInstanceTypes reports the offering as
// unavailable for a while so Karpenter's next attempt picks another type or
// zone.

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/no-inspi/karpenter-scaleway/pkg/scaleway"

	corev1 "k8s.io/api/core/v1"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	karpcp "sigs.k8s.io/karpenter/pkg/cloudprovider"
)

const (
	ceType = "GP1-XS"
	ceZone = "fr-par-1"
)

func creationErrorAPI() *fakeKapsule {
	return &fakeKapsule{
		countTotal: 10,
		countKarp:  10,
		createPoolFn: func(_ context.Context, p scaleway.CreatePoolParams) (*scaleway.KapsulePool, error) {
			return &scaleway.KapsulePool{ID: "pool-failed", NodeClaim: p.Name, NodeType: p.InstanceType, Zone: p.Zone, Size: 1}, nil
		},
		waitForNodeFn: func(_ context.Context, poolID string, _ time.Duration) (*scaleway.KapsuleNode, error) {
			return nil, fmt.Errorf("node n-1 in pool %s: %w", poolID, scaleway.ErrNodeCreationError)
		},
	}
}

func TestCreate_CreationErrorReturnsInsufficientCapacityAndDeletesPool(t *testing.T) {
	api := creationErrorAPI()
	bk := newKapsuleWithQuota(t, api, QuotaConfig{}, mkNodeClass(ceZone))

	out, err := bk.Create(context.Background(), mkNCForCreate("nc-ce", ceType, ceZone))
	if out != nil {
		t.Fatalf("expected nil NodeClaim, got %+v", out)
	}
	if !karpcp.IsInsufficientCapacityError(err) {
		t.Fatalf("expected InsufficientCapacityError, got %T: %v", err, err)
	}
	bk.reaper.wait()
	if len(api.deletePoolCalls) != 1 || api.deletePoolCalls[0] != "pool-failed" {
		t.Fatalf("expected failed pool to be deleted once, got %v", api.deletePoolCalls)
	}
}

func TestCreate_CreationErrorMarksOfferingUnavailable(t *testing.T) {
	api := creationErrorAPI()
	bk := newKapsuleWithQuota(t, api, QuotaConfig{}, mkNodeClass(ceZone, "fr-par-2"))
	now := time.Date(2026, 11, 10, 10, 0, 0, 0, time.UTC)
	bk.unavailable.now = func() time.Time { return now }

	if avail := offeringAvailable(t, bk, ceType, ceZone); !avail {
		t.Fatalf("precondition: %s/%s should be available before the failure", ceType, ceZone)
	}

	if _, err := bk.Create(context.Background(), mkNCForCreate("nc-ce", ceType, ceZone)); err == nil {
		t.Fatal("expected Create to fail")
	}

	if offeringAvailable(t, bk, ceType, ceZone) {
		t.Fatalf("%s/%s must be unavailable right after creation_error", ceType, ceZone)
	}
	if !offeringAvailable(t, bk, ceType, "fr-par-2") {
		t.Fatalf("%s/fr-par-2 must stay available (only the failed zone is marked)", ceType)
	}

	now = now.Add(unavailableOfferingTTL + time.Second)
	if !offeringAvailable(t, bk, ceType, ceZone) {
		t.Fatalf("%s/%s must be available again after the TTL", ceType, ceZone)
	}
}

// Non-capacity failures (timeout, API error) keep the previous behaviour:
// plain error, pool cleaned up, offering left untouched.
func TestCreate_WaitTimeoutIsNotInsufficientCapacity(t *testing.T) {
	api := creationErrorAPI()
	api.waitForNodeFn = func(context.Context, string, time.Duration) (*scaleway.KapsuleNode, error) {
		return nil, context.DeadlineExceeded
	}
	bk := newKapsuleWithQuota(t, api, QuotaConfig{}, mkNodeClass(ceZone))

	_, err := bk.Create(context.Background(), mkNCForCreate("nc-to", ceType, ceZone))
	if err == nil || karpcp.IsInsufficientCapacityError(err) {
		t.Fatalf("expected a plain error, got %v", err)
	}
	bk.reaper.wait()
	if len(api.deletePoolCalls) != 1 {
		t.Fatalf("expected pool cleanup, got %v", api.deletePoolCalls)
	}
	if !offeringAvailable(t, bk, ceType, ceZone) {
		t.Fatal("timeout must not mark the offering unavailable")
	}
}

func offeringAvailable(t *testing.T, bk *Kapsule, instanceType, zone string) bool {
	t.Helper()
	np := &karpv1.NodePool{}
	np.Spec.Template.Spec.NodeClassRef = &karpv1.NodeClassReference{Name: "default"}
	its, err := bk.GetInstanceTypes(context.Background(), np)
	if err != nil {
		t.Fatalf("GetInstanceTypes: %v", err)
	}
	for _, it := range its {
		if it.Name != instanceType {
			continue
		}
		for _, o := range it.Offerings {
			if r := o.Requirements.Get(corev1.LabelTopologyZone); r != nil && r.Has(zone) {
				return o.Available
			}
		}
	}
	t.Fatalf("offering %s/%s not found in catalog", instanceType, zone)
	return false
}
