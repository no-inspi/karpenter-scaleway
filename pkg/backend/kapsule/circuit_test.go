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
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
)

func newTestBreaker(cfg CircuitConfig, store CircuitStore) (*Breaker, *time.Time) {
	b := NewBreaker(cfg, store, logr.Discard())
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	b.now = func() time.Time { return now }
	return b, &now
}

func TestBreaker_CreationRateTripsAtCap(t *testing.T) {
	b, now := newTestBreaker(CircuitConfig{MaxPoolCreations: 3, Window: time.Hour}, nil)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if err := b.Acquire(ctx, nil); err != nil {
			t.Fatalf("creation %d: %v", i, err)
		}
		*now = now.Add(time.Minute)
	}
	err := b.Acquire(ctx, nil)
	var ce *ErrCircuitOpen
	if !errors.As(err, &ce) || ce.Reason != TripCreationRate {
		t.Fatalf("4th creation must trip the rate cap, got %v", err)
	}
	// Latched: even once the window has slid, the breaker stays open.
	*now = now.Add(2 * time.Hour)
	if err := b.Acquire(ctx, nil); !IsCircuitOpen(err) {
		t.Fatalf("breaker must stay open until reset, got %v", err)
	}
}

func TestBreaker_CreationsOutsideWindowDoNotCount(t *testing.T) {
	b, now := newTestBreaker(CircuitConfig{MaxPoolCreations: 2, Window: time.Hour}, nil)
	ctx := context.Background()
	for i := 0; i < 6; i++ {
		if err := b.Acquire(ctx, nil); err != nil {
			t.Fatalf("creation %d spaced by 40m must be allowed: %v", i, err)
		}
		*now = now.Add(40 * time.Minute)
	}
}

func TestBreaker_UnhealthyPoolsTrip(t *testing.T) {
	b, _ := newTestBreaker(CircuitConfig{MaxUnhealthyPools: 3}, nil)
	ctx := context.Background()
	if err := b.Acquire(ctx, []string{"p1", "p2"}); err != nil {
		t.Fatalf("2 unhealthy pools are below the threshold: %v", err)
	}
	err := b.Acquire(ctx, []string{"p1", "p2", "p3"})
	var ce *ErrCircuitOpen
	if !errors.As(err, &ce) || ce.Reason != TripUnhealthyPools {
		t.Fatalf("3 unhealthy pools must trip, got %v", err)
	}
	if err := b.Acquire(ctx, nil); !IsCircuitOpen(err) {
		t.Fatal("breaker must stay open once the pools recover")
	}
}

func TestBreaker_TwoConsecutiveCapacityErrorsTrip(t *testing.T) {
	b, _ := newTestBreaker(CircuitConfig{}, nil)
	ctx := context.Background()
	b.RecordCapacityError(ctx, "PRO2-S/fr-par-1")
	if b.IsOpen() {
		t.Fatal("one creation_error must not trip: Karpenter falls back to another offering")
	}
	b.RecordCapacityError(ctx, "PRO2-XXS/fr-par-1")
	if !b.IsOpen() {
		t.Fatal("two creation_error in a row must trip")
	}
}

func TestBreaker_SuccessResetsCapacityStreak(t *testing.T) {
	b, _ := newTestBreaker(CircuitConfig{}, nil)
	ctx := context.Background()
	b.RecordCapacityError(ctx, "PRO2-S/fr-par-1")
	b.RecordSuccess(ctx)
	b.RecordCapacityError(ctx, "PRO2-XXS/fr-par-1")
	if b.IsOpen() {
		t.Fatal("a success between two creation_error must reset the streak")
	}
}

func TestBreaker_RecordFailureTripsImmediately(t *testing.T) {
	b, _ := newTestBreaker(CircuitConfig{}, nil)
	b.RecordFailure(context.Background(), TripCreateFailed, "boom")
	err := b.Acquire(context.Background(), nil)
	var ce *ErrCircuitOpen
	if !errors.As(err, &ce) || ce.Reason != TripCreateFailed {
		t.Fatalf("expected open breaker with reason create_failed, got %v", err)
	}
}

type failingStore struct{ err error }

func (f failingStore) Load(context.Context) (CircuitState, bool, error) {
	return CircuitState{}, false, f.err
}
func (f failingStore) Save(context.Context, CircuitState, bool) error { return f.err }

func TestBreaker_UnreadableStateRejects(t *testing.T) {
	b, _ := newTestBreaker(CircuitConfig{}, failingStore{err: errors.New("apiserver down")})
	err := b.Acquire(context.Background(), nil)
	var ce *ErrCircuitOpen
	if !errors.As(err, &ce) || ce.Reason != TripStateUnknown {
		t.Fatalf("an unreadable state must reject the creation, got %v", err)
	}
}

// --- ConfigMap persistence ---

const testNS = "karpenter"

func newConfigMapStore(t *testing.T) *ConfigMapCircuitStore {
	t.Helper()
	kc := fake.NewClientBuilder().WithScheme(newScheme(t)).Build()
	return NewConfigMapCircuitStore(kc, kc, testNS, DefaultCircuitConfigMapName)
}

func getCM(t *testing.T, s *ConfigMapCircuitStore) *corev1.ConfigMap {
	t.Helper()
	cm := &corev1.ConfigMap{}
	if err := s.reader.Get(context.Background(), types.NamespacedName{Namespace: testNS, Name: DefaultCircuitConfigMapName}, cm); err != nil {
		t.Fatalf("get configmap: %v", err)
	}
	return cm
}

func TestBreaker_OpenStateSurvivesRestart(t *testing.T) {
	store := newConfigMapStore(t)
	b1, _ := newTestBreaker(CircuitConfig{}, store)
	b1.RecordFailure(context.Background(), TripCreateFailed, "pool p-1 never became ready")

	cm := getCM(t, store)
	if cm.Data["status"] != "open" || cm.Data["reason"] != TripCreateFailed || cm.Data["howToReset"] == "" {
		t.Fatalf("configmap must describe the open breaker, got %v", cm.Data)
	}

	// A new controller process (restart, new leader) reads the same store.
	b2, _ := newTestBreaker(CircuitConfig{}, store)
	if err := b2.Acquire(context.Background(), nil); !IsCircuitOpen(err) {
		t.Fatalf("breaker must still be open after a restart, got %v", err)
	}
}

func TestBreaker_ResetAnnotationCloses(t *testing.T) {
	store := newConfigMapStore(t)
	b, _ := newTestBreaker(CircuitConfig{MaxPoolCreations: 2}, store)
	ctx := context.Background()
	_ = b.Acquire(ctx, nil)
	_ = b.Acquire(ctx, nil)
	if err := b.Acquire(ctx, nil); !IsCircuitOpen(err) {
		t.Fatalf("precondition: rate cap must trip, got %v", err)
	}

	cm := getCM(t, store)
	cm.Annotations = map[string]string{ResetAnnotationKey: "true"}
	if err := store.writer.Update(ctx, cm); err != nil {
		t.Fatalf("annotate: %v", err)
	}

	if err := b.Acquire(ctx, nil); err != nil {
		t.Fatalf("reset must close the breaker and clear the creation history, got %v", err)
	}
	cm = getCM(t, store)
	if _, still := cm.Annotations[ResetAnnotationKey]; still {
		t.Fatal("reset annotation must be consumed")
	}
	if cm.Data["status"] != "closed" {
		t.Fatalf("configmap must report closed, got %v", cm.Data)
	}
}

func TestBreaker_ResetIgnoredWhenFalse(t *testing.T) {
	store := newConfigMapStore(t)
	b, _ := newTestBreaker(CircuitConfig{}, store)
	ctx := context.Background()
	b.RecordFailure(ctx, TripCreateFailed, "x")
	cm := getCM(t, store)
	cm.Annotations = map[string]string{ResetAnnotationKey: "false"}
	_ = store.writer.Update(ctx, cm)
	if err := b.Acquire(ctx, nil); !IsCircuitOpen(err) {
		t.Fatalf("reset=false must not close the breaker, got %v", err)
	}
}

// --- unhealthy pool detection ---

func TestUnhealthyPools(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	pools := []*scaleway.KapsulePool{
		{ID: "ready-old", Status: k8s.PoolStatusReady, UpdatedAt: ago(48 * time.Hour)},
		{ID: "scaling-young", Status: k8s.PoolStatusScaling, UpdatedAt: ago(2 * time.Minute)},
		{ID: "scaling-old", Status: k8s.PoolStatusScaling, UpdatedAt: ago(20 * time.Minute)},
		{ID: "deleting-young", Status: k8s.PoolStatusDeleting, UpdatedAt: ago(time.Minute)},
		{ID: "deleting-old", Status: k8s.PoolStatusDeleting, UpdatedAt: ago(3 * time.Hour)},
		{ID: "warning-created-old", Status: k8s.PoolStatusWarning, CreatedAt: ago(time.Hour)},
	}
	got := unhealthyPools(pools, nil, now, 15*time.Minute)
	want := []string{"scaling-old(scaling)", "deleting-old(deleting)", "warning-created-old(warning)"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("unhealthyPools = %v, want %v", got, want)
	}
}

// Pools stuck in deleting whose Instances are gone cost nothing and must
// not block every reset; upgrading pools are not leaks.
func TestUnhealthyPools_IgnoresDeadDeletingAndUpgrading(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	old := now.Add(-3 * time.Hour)
	pools := []*scaleway.KapsulePool{
		{ID: "deleting-dead", Status: k8s.PoolStatusDeleting, UpdatedAt: old},
		{ID: "deleting-live", Status: k8s.PoolStatusDeleting, UpdatedAt: old},
		{ID: "upgrading", Status: k8s.PoolStatusUpgrading, UpdatedAt: old},
		{ID: "scaling-no-instance", Status: k8s.PoolStatusScaling, UpdatedAt: old},
	}
	got := unhealthyPools(pools, map[string]bool{"deleting-live": true}, now, 15*time.Minute)
	want := []string{"deleting-live(deleting)", "scaling-no-instance(scaling)"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("unhealthyPools = %v, want %v", got, want)
	}
}

func TestCreate_DeadStuckPoolsDoNotBlockCreation(t *testing.T) {
	old := time.Now().Add(-time.Hour)
	api := creationErrorAPI()
	api.listResp = []*scaleway.KapsulePool{
		{ID: "p1", NodeClaim: "a", Status: k8s.PoolStatusDeleting, UpdatedAt: old},
		{ID: "p2", NodeClaim: "b", Status: k8s.PoolStatusDeleting, UpdatedAt: old},
		{ID: "p3", NodeClaim: "c", Status: k8s.PoolStatusDeleting, UpdatedAt: old},
	}
	bk := newKapsuleWithQuota(t, api, QuotaConfig{}, mkNodeClass(ceZone))
	bk.servers = newFakeServers() // every instance already terminated
	bk.clusterID = "cluster-1"
	_, _ = bk.Create(context.Background(), mkNCForCreate("nc-1", ceType, ceZone))
	if api.createPoolCalls != 1 {
		t.Fatalf("stuck pools without instances must not block creation, got %d CreatePool calls", api.createPoolCalls)
	}
}

// --- integration with Create / Delete ---

func TestCreate_CreatePoolErrorTripsBreaker(t *testing.T) {
	api := &fakeKapsule{
		countTotal: 1,
		createPoolFn: func(context.Context, scaleway.CreatePoolParams) (*scaleway.KapsulePool, error) {
			return nil, errors.New("503 service unavailable")
		},
	}
	bk := newKapsuleWithQuota(t, api, QuotaConfig{}, mkNodeClass(ceZone))
	if _, err := bk.Create(context.Background(), mkNCForCreate("nc-1", ceType, ceZone)); err == nil {
		t.Fatal("expected Create to fail")
	}
	_, err := bk.Create(context.Background(), mkNCForCreate("nc-2", ceType, ceZone))
	if !IsCircuitOpen(err) {
		t.Fatalf("second Create must be refused by the breaker, got %v", err)
	}
	if api.createPoolCalls != 1 {
		t.Fatalf("no pool may be created once the breaker is open, got %d CreatePool calls", api.createPoolCalls)
	}
}

func TestCreate_WaitTimeoutTripsBreaker(t *testing.T) {
	api := creationErrorAPI()
	api.waitForNodeFn = func(context.Context, string, time.Duration) (*scaleway.KapsuleNode, error) {
		return nil, context.DeadlineExceeded
	}
	bk := newKapsuleWithQuota(t, api, QuotaConfig{}, mkNodeClass(ceZone))
	_, _ = bk.Create(context.Background(), mkNCForCreate("nc-1", ceType, ceZone))
	if _, err := bk.Create(context.Background(), mkNCForCreate("nc-2", ceType, ceZone)); !IsCircuitOpen(err) {
		t.Fatalf("a timed-out Create must trip the breaker, got %v", err)
	}
	if api.createPoolCalls != 1 {
		t.Fatalf("expected a single CreatePool, got %d", api.createPoolCalls)
	}
}

func TestCreate_TwoCreationErrorsOnDifferentOfferingsTrip(t *testing.T) {
	api := creationErrorAPI()
	bk := newKapsuleWithQuota(t, api, QuotaConfig{}, mkNodeClass(ceZone, "fr-par-2"))
	ctx := context.Background()

	_, err := bk.Create(ctx, mkNCForCreate("nc-1", ceType, ceZone))
	if IsCircuitOpen(err) {
		t.Fatalf("first creation_error must surface as ICE, got %v", err)
	}
	if bk.breaker.IsOpen() {
		t.Fatal("one creation_error must not open the breaker")
	}
	_, _ = bk.Create(ctx, mkNCForCreate("nc-2", ceType, "fr-par-2"))
	if !bk.breaker.IsOpen() {
		t.Fatal("second creation_error in a row must open the breaker")
	}
	if _, err := bk.Create(ctx, mkNCForCreate("nc-3", "GP1-S", ceZone)); !IsCircuitOpen(err) {
		t.Fatalf("third Create must be refused, got %v", err)
	}
	if api.createPoolCalls != 2 {
		t.Fatalf("expected 2 CreatePool calls, got %d", api.createPoolCalls)
	}
}

func TestCreate_UnhealthyPoolsBlockCreation(t *testing.T) {
	old := time.Now().Add(-time.Hour)
	api := creationErrorAPI()
	api.listResp = []*scaleway.KapsulePool{
		{ID: "p1", NodeClaim: "a", Status: k8s.PoolStatusDeleting, UpdatedAt: old},
		{ID: "p2", NodeClaim: "b", Status: k8s.PoolStatusDeleting, UpdatedAt: old},
		{ID: "p3", NodeClaim: "c", Status: k8s.PoolStatusScaling, UpdatedAt: old},
	}
	bk := newKapsuleWithQuota(t, api, QuotaConfig{}, mkNodeClass(ceZone))
	_, err := bk.Create(context.Background(), mkNCForCreate("nc-1", ceType, ceZone))
	if !IsCircuitOpen(err) {
		t.Fatalf("3 stuck pools must block creation, got %v", err)
	}
	if api.createPoolCalls != 0 {
		t.Fatalf("no CreatePool expected, got %d", api.createPoolCalls)
	}
}

func TestCreate_ListPoolsFailureRefusesCreation(t *testing.T) {
	api := creationErrorAPI()
	api.listErr = errors.New("503")
	bk := newKapsuleWithQuota(t, api, QuotaConfig{}, mkNodeClass(ceZone))
	if _, err := bk.Create(context.Background(), mkNCForCreate("nc-1", ceType, ceZone)); err == nil {
		t.Fatal("Create must fail closed when pool states are unknown")
	}
	if api.createPoolCalls != 0 {
		t.Fatalf("no CreatePool expected, got %d", api.createPoolCalls)
	}
}

func TestDelete_UnregisteredLaunchedNodeClaimTripsBreaker(t *testing.T) {
	api := &fakeKapsule{}
	bk := newKapsule(t, api, fake.NewClientBuilder().WithScheme(newScheme(t)).Build())
	nc := &karpv1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Name: "nc-1",
		Annotations: map[string]string{PoolIDAnnotationKey: "pool-1"}}}
	nc.Status.ProviderID = "scaleway://instance/fr-par-1/11111111-1111-1111-1111-111111111111"
	_ = bk.Delete(context.Background(), nc)
	if !bk.breaker.IsOpen() {
		t.Fatal("deleting a launched but never registered NodeClaim must open the breaker")
	}
}

func TestDelete_RegisteredNodeClaimDoesNotTrip(t *testing.T) {
	api := &fakeKapsule{}
	bk := newKapsule(t, api, fake.NewClientBuilder().WithScheme(newScheme(t)).Build())
	nc := &karpv1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Name: "nc-1",
		Annotations: map[string]string{PoolIDAnnotationKey: "pool-1"}}}
	nc.Status.ProviderID = "scaleway://instance/fr-par-1/11111111-1111-1111-1111-111111111111"
	nc.StatusConditions().SetTrue(karpv1.ConditionTypeRegistered)
	_ = bk.Delete(context.Background(), nc)
	if bk.breaker.IsOpen() {
		t.Fatal("normal deletion of a registered NodeClaim must not trip")
	}
}

// After a restart, the leader exposes an open breaker without waiting for a
// Create, so the alert does not resolve while creation is still stopped.
func TestBreaker_SyncExposesPersistedOpenState(t *testing.T) {
	store := newConfigMapStore(t)
	b1, _ := newTestBreaker(CircuitConfig{}, store)
	b1.RecordFailure(context.Background(), TripCreateFailed, "x")
	setCircuitGauge(false) // new process: gauge starts at 0

	b2, _ := newTestBreaker(CircuitConfig{}, store)
	if err := b2.Sync(context.Background()); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if !b2.IsOpen() || testutil.ToFloat64(circuitOpen) != 1 {
		t.Fatalf("Sync must load the open state and set the gauge, open=%v gauge=%v", b2.IsOpen(), testutil.ToFloat64(circuitOpen))
	}
}

// flakyStore fails every Save while broken is true.
type flakyStore struct {
	inner  CircuitStore
	broken bool
}

func (f *flakyStore) Load(ctx context.Context) (CircuitState, bool, error) { return f.inner.Load(ctx) }
func (f *flakyStore) Save(ctx context.Context, s CircuitState, consumeReset bool) error {
	if f.broken {
		return errors.New("apiserver unavailable")
	}
	return f.inner.Save(ctx, s, consumeReset)
}

// A trip whose ConfigMap write fails must not be lost: it keeps blocking,
// is retried, and once persisted survives a restart.
func TestBreaker_TripPersistedAfterSaveFailure(t *testing.T) {
	cm := newConfigMapStore(t)
	store := &flakyStore{inner: cm}
	b, _ := newTestBreaker(CircuitConfig{}, store)
	ctx := context.Background()
	if err := b.Acquire(ctx, nil); err != nil {
		t.Fatalf("precondition: %v", err)
	}

	store.broken = true
	b.RecordFailure(ctx, TripCreateFailed, "pool p-1 never became ready")
	if err := b.Acquire(ctx, nil); !IsCircuitOpen(err) {
		t.Fatalf("an unpersisted trip must still block, got %v", err)
	}

	store.broken = false
	if err := b.Sync(ctx); err != nil {
		t.Fatalf("Sync must persist the pending trip: %v", err)
	}
	restarted, _ := newTestBreaker(CircuitConfig{}, cm)
	if err := restarted.Acquire(ctx, nil); !IsCircuitOpen(err) {
		t.Fatalf("the trip must survive a restart once persisted, got %v", err)
	}
}

// Review finding: a replica whose closed view is stale (new leader loaded
// before the old leader persisted a trip) must not erase the trip.
func TestBreaker_StaleClosedReplicaCannotEraseTrip(t *testing.T) {
	store := newConfigMapStore(t)
	ctx := context.Background()
	newLeader, _ := newTestBreaker(CircuitConfig{}, store)
	if err := newLeader.Sync(ctx); err != nil || newLeader.IsOpen() {
		t.Fatalf("precondition: closed, err=%v", err)
	}
	oldLeader, _ := newTestBreaker(CircuitConfig{}, store)
	oldLeader.RecordFailure(ctx, TripCreateFailed, "in-flight Create cancelled at shutdown")

	if err := newLeader.Acquire(ctx, nil); !IsCircuitOpen(err) {
		t.Fatalf("the new leader must see the persisted trip, got %v", err)
	}
	if st, _, _ := store.Load(ctx); !st.Open {
		t.Fatal("the trip must still be persisted")
	}
	// Direct stale write attempt is refused by the store too.
	if err := store.Save(ctx, CircuitState{}, false); !errors.Is(err, ErrStoredOpen) {
		t.Fatalf("a closed save over an open state must be refused, got %v", err)
	}
}

// Review finding: a save that does not apply the reset (creation_error
// streak, success) must keep the operator's reset request.
func TestBreaker_ResetRequestSurvivesOtherSaves(t *testing.T) {
	store := newConfigMapStore(t)
	ctx := context.Background()
	b, _ := newTestBreaker(CircuitConfig{MaxConsecutiveCapacityErrors: 5}, store)
	b.RecordFailure(ctx, TripCreateFailed, "x")

	cm := getCM(t, store)
	cm.Annotations = map[string]string{ResetAnnotationKey: "true"}
	if err := store.writer.Update(ctx, cm); err != nil {
		t.Fatalf("annotate: %v", err)
	}
	b.RecordCapacityError(ctx, "PRO2-S/fr-par-1") // in-flight Create finishing
	if _, still := getCM(t, store).Annotations[ResetAnnotationKey]; !still {
		t.Fatal("the reset request must not be dropped by an unrelated save")
	}
	if err := b.Acquire(ctx, nil); err != nil {
		t.Fatalf("the reset must still apply, got %v", err)
	}
}

// Review finding: deleting a NodeClaim on purpose while its node is still
// booting (kubectl delete, NodePool removed) is not a provisioning failure.
func TestDelete_EarlyUnregisteredDeletionDoesNotTrip(t *testing.T) {
	bk := newKapsule(t, &fakeKapsule{}, fake.NewClientBuilder().WithScheme(newScheme(t)).Build())
	nc := &karpv1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Name: "nc-young",
		CreationTimestamp: metav1.NewTime(time.Now().Add(-3 * time.Minute)),
		Annotations:       map[string]string{PoolIDAnnotationKey: "pool-1"}}}
	nc.Status.ProviderID = "scaleway://instance/fr-par-1/11111111-1111-1111-1111-111111111111"
	_ = bk.Delete(context.Background(), nc)
	if bk.breaker.IsOpen() {
		t.Fatal("a NodeClaim deleted 3 minutes after launch must not trip the breaker")
	}
}

func TestDelete_RegistrationTimeoutTripsBreaker(t *testing.T) {
	bk := newKapsule(t, &fakeKapsule{}, fake.NewClientBuilder().WithScheme(newScheme(t)).Build())
	nc := &karpv1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Name: "nc-timeout",
		CreationTimestamp: metav1.NewTime(time.Now().Add(-16 * time.Minute)),
		Annotations:       map[string]string{PoolIDAnnotationKey: "pool-1"}}}
	nc.Status.ProviderID = "scaleway://instance/fr-par-1/11111111-1111-1111-1111-111111111111"
	_ = bk.Delete(context.Background(), nc)
	if !bk.breaker.IsOpen() {
		t.Fatal("an unregistered NodeClaim deleted after the registration timeout must trip the breaker")
	}
}
