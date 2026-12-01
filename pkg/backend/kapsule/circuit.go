package kapsule

// Create circuit breaker.
//
// Every Kapsule pool the controller creates is billed. When pools cannot be
// created properly (instance never boots, capacity shortage on every
// offering, Scaleway stuck in a transient state, ...) Karpenter keeps
// retrying with fresh NodeClaims, and each retry creates a new pool. During
// the 2026-11 incident that loop produced 131 stuck pools and 117 orphan
// instances before the quota threshold stopped it.
//
// The breaker stops pool creation at the first sign of such a loop and only
// a human can resume it. It trips when:
//
//   - a Create fails after CreatePool was called, whatever the reason
//     (timeout, API error, cancelled context, unusable existing pool), except
//     a capacity shortage (node creation_error), which Karpenter is expected
//     to work around by picking another offering;
//   - MaxConsecutiveCapacityErrors creation_error happen in a row (a
//     successful Create resets the streak);
//   - MaxUnhealthyPools karpenter-managed pools have been out of the "ready"
//     status for longer than UnhealthyAfter (read live from Scaleway, so it
//     holds across controller restarts);
//   - more than MaxPoolCreations pools were created within Window;
//   - a launched NodeClaim is deleted without ever registering (the node was
//     billed but never joined the cluster).
//
// When open, Create is rejected before any Scaleway call. The state lives in
// a ConfigMap so restarts, crash loops and leader changes do not close it.
// Closing it is manual: annotate the ConfigMap with ResetAnnotationKey=true.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

const (
	// ResetAnnotationKey on the breaker ConfigMap closes the breaker:
	//   kubectl -n <ns> annotate configmap <name> karpenter.scaleway.com/reset=true
	ResetAnnotationKey = "karpenter.scaleway.com/reset"

	// DefaultCircuitConfigMapName is the ConfigMap holding the breaker state
	// when CIRCUIT_CONFIGMAP_NAME is unset.
	DefaultCircuitConfigMapName = "karpenter-scaleway-create-circuit"

	defaultMaxUnhealthyPools            = 3
	defaultMaxPoolCreations             = 10
	defaultCreationWindow               = 4 * time.Hour
	defaultUnhealthyAfter               = 15 * time.Minute
	defaultMaxConsecutiveCapacityErrors = 2

	envMaxUnhealthyPools = "KAPSULE_CIRCUIT_MAX_UNHEALTHY_POOLS"
	envMaxPoolCreations  = "KAPSULE_CIRCUIT_MAX_POOL_CREATIONS"
	envCreationWindow    = "KAPSULE_CIRCUIT_WINDOW"
	envUnhealthyAfter    = "KAPSULE_CIRCUIT_UNHEALTHY_AFTER"
	envCircuitConfigMap  = "CIRCUIT_CONFIGMAP_NAME"
	envPodNamespace      = "POD_NAMESPACE"
)

// Trip reasons, also used as the "reason" metric label.
const (
	TripCreateFailed   = "create_failed"
	TripCapacityErrors = "capacity_errors"
	TripUnhealthyPools = "unhealthy_pools"
	TripCreationRate   = "creation_rate"
	TripNotRegistered  = "not_registered"
	TripStateUnknown   = "state_unavailable"
)

// CircuitConfig holds the breaker thresholds.
type CircuitConfig struct {
	// MaxUnhealthyPools trips the breaker when that many karpenter-managed
	// pools have been out of "ready" for longer than UnhealthyAfter.
	MaxUnhealthyPools int
	// MaxPoolCreations / Window cap how many pools may be created in a
	// sliding window. Reaching the cap trips the breaker.
	MaxPoolCreations int
	Window           time.Duration
	// UnhealthyAfter is how long a pool may stay out of "ready" (scaling
	// while it boots, deleting while Scaleway tears it down) before it
	// counts as unhealthy.
	UnhealthyAfter time.Duration
	// MaxConsecutiveCapacityErrors is how many node creation_error in a row
	// trip the breaker.
	MaxConsecutiveCapacityErrors int
}

func (c CircuitConfig) withDefaults() CircuitConfig {
	if c.MaxUnhealthyPools <= 0 {
		c.MaxUnhealthyPools = defaultMaxUnhealthyPools
	}
	if c.MaxPoolCreations <= 0 {
		c.MaxPoolCreations = defaultMaxPoolCreations
	}
	if c.Window <= 0 {
		c.Window = defaultCreationWindow
	}
	if c.UnhealthyAfter <= 0 {
		c.UnhealthyAfter = defaultUnhealthyAfter
	}
	if c.MaxConsecutiveCapacityErrors <= 0 {
		c.MaxConsecutiveCapacityErrors = defaultMaxConsecutiveCapacityErrors
	}
	return c
}

// LoadCircuitConfig reads the KAPSULE_CIRCUIT_* env vars. Invalid values
// are logged and replaced by the defaults.
func LoadCircuitConfig(log logr.Logger) CircuitConfig {
	var c CircuitConfig
	if v, ok := readPositiveInt(envMaxUnhealthyPools); ok {
		c.MaxUnhealthyPools = v
	}
	if v, ok := readPositiveInt(envMaxPoolCreations); ok {
		c.MaxPoolCreations = v
	}
	c.Window = readDuration(log, envCreationWindow)
	c.UnhealthyAfter = readDuration(log, envUnhealthyAfter)
	return c.withDefaults()
}

// readDuration parses a Go duration env var; 0 when unset or invalid.
func readDuration(log logr.Logger, env string) time.Duration {
	raw := os.Getenv(env)
	if raw == "" {
		return 0
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		log.Info("ignoring invalid duration env var, using default", "env", env, "value", raw)
		return 0
	}
	return d
}

// CircuitState is the persisted breaker state.
type CircuitState struct {
	Open     bool      `json:"open"`
	Reason   string    `json:"reason,omitempty"`
	Detail   string    `json:"detail,omitempty"`
	OpenedAt time.Time `json:"openedAt,omitempty"`
	// Creations are the pool creation timestamps within the window.
	Creations []time.Time `json:"creations,omitempty"`
	// CapacityErrors are the offerings ("type/zone") of the current streak
	// of node creation_error.
	CapacityErrors []string `json:"capacityErrors,omitempty"`
}

// CircuitStore persists the breaker state. Load reports reset=true when an
// operator asked to close the breaker.
//
// Save must never turn a stored open state into a closed one unless
// consumeReset is true (the caller applied the operator's reset): it then
// returns ErrStoredOpen instead, so a replica with a stale closed view (old
// leader, restart race) can never erase a trip. Only a Save with
// consumeReset clears the reset request.
type CircuitStore interface {
	Load(ctx context.Context) (state CircuitState, reset bool, err error)
	Save(ctx context.Context, state CircuitState, consumeReset bool) error
}

// ErrStoredOpen is returned by CircuitStore.Save when the stored state is
// open and the caller tried to persist a closed one without a reset.
var ErrStoredOpen = errors.New("stored create circuit state is open")

// ErrCircuitOpen is returned by Create while the breaker is open.
type ErrCircuitOpen struct {
	Reason string
	Detail string
	Since  time.Time
}

func (e *ErrCircuitOpen) Error() string {
	return fmt.Sprintf("kapsule pool creation stopped by circuit breaker (reason=%s, since %s): %s; "+
		"inspect the pools, then annotate the breaker ConfigMap with %s=true to resume",
		e.Reason, e.Since.Format(time.RFC3339), e.Detail, ResetAnnotationKey)
}

// IsCircuitOpen reports whether err comes from an open breaker.
func IsCircuitOpen(err error) bool {
	var ce *ErrCircuitOpen
	return errors.As(err, &ce)
}

// Breaker is the create circuit breaker. Safe for concurrent use.
type Breaker struct {
	cfg   CircuitConfig
	store CircuitStore
	log   logr.Logger
	now   func() time.Time

	mu     sync.Mutex
	loaded bool
	state  CircuitState
	// dirty is set while the in-memory state could not be persisted. It is
	// retried before anything else, and never overwritten by a reload, so a
	// trip is not lost if the controller restarts before the ConfigMap
	// write succeeds.
	dirty bool
}

// NewBreaker returns a breaker backed by store. A nil store keeps the state
// in memory only (tests, or when no namespace is known).
func NewBreaker(cfg CircuitConfig, store CircuitStore, log logr.Logger) *Breaker {
	if store == nil {
		store = &memoryCircuitStore{}
	}
	return &Breaker{cfg: cfg.withDefaults(), store: store, log: log, now: time.Now}
}

// Acquire is called before creating a pool. It refreshes the state from the
// store (picking up a manual reset), applies the unhealthy-pool and creation
// rate rules, and on success records the creation. unhealthy lists the IDs of
// pools out of "ready" for longer than UnhealthyAfter.
//
// Any failure to read or write the state rejects the creation: without a
// trustworthy state, not creating a pool is the cheap side.
func (b *Breaker) Acquire(ctx context.Context, unhealthy []string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.refreshLocked(ctx); err != nil {
		circuitRejections.Inc()
		return &ErrCircuitOpen{Reason: TripStateUnknown, Detail: err.Error(), Since: b.now()}
	}
	if b.state.Open {
		circuitRejections.Inc()
		return b.openErrLocked()
	}
	if len(unhealthy) >= b.cfg.MaxUnhealthyPools {
		b.tripLocked(ctx, TripUnhealthyPools, fmt.Sprintf("%d karpenter pools out of ready for more than %s (max %d): %v",
			len(unhealthy), b.cfg.UnhealthyAfter, b.cfg.MaxUnhealthyPools, firstN(unhealthy, 10)))
		circuitRejections.Inc()
		return b.openErrLocked()
	}
	now := b.now()
	b.state.Creations = pruneBefore(b.state.Creations, now.Add(-b.cfg.Window))
	if len(b.state.Creations) >= b.cfg.MaxPoolCreations {
		b.tripLocked(ctx, TripCreationRate, fmt.Sprintf("%d pools created in the last %s (max %d)",
			len(b.state.Creations), b.cfg.Window, b.cfg.MaxPoolCreations))
		circuitRejections.Inc()
		return b.openErrLocked()
	}
	b.state.Creations = append(b.state.Creations, now)
	if err := b.store.Save(ctx, b.state, false); err != nil {
		// Roll back: the creation is not recorded, so it must not happen.
		b.state.Creations = b.state.Creations[:len(b.state.Creations)-1]
		circuitRejections.Inc()
		if errors.Is(err, ErrStoredOpen) {
			// Another replica tripped it since our load: adopt its state.
			if lerr := b.loadLocked(ctx); lerr == nil && b.state.Open {
				return b.openErrLocked()
			}
		}
		return &ErrCircuitOpen{Reason: TripStateUnknown, Detail: "save state: " + err.Error(), Since: now}
	}
	return nil
}

// RecordSuccess ends the current creation_error streak.
func (b *Breaker) RecordSuccess(ctx context.Context) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.state.CapacityErrors) == 0 {
		return
	}
	b.state.CapacityErrors = nil
	b.saveLocked(ctx)
}

// RecordCapacityError records a node creation_error on offering
// ("type/zone") and trips the breaker once the streak reaches
// MaxConsecutiveCapacityErrors.
func (b *Breaker) RecordCapacityError(ctx context.Context, offering string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.state.CapacityErrors = append(b.state.CapacityErrors, offering)
	if len(b.state.CapacityErrors) >= b.cfg.MaxConsecutiveCapacityErrors {
		b.tripLocked(ctx, TripCapacityErrors, fmt.Sprintf("%d node creation_error in a row on %v",
			len(b.state.CapacityErrors), b.state.CapacityErrors))
		return
	}
	b.saveLocked(ctx)
}

// RecordFailure trips the breaker immediately.
func (b *Breaker) RecordFailure(ctx context.Context, reason, detail string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.tripLocked(ctx, reason, detail)
}

// Sync loads the persisted state (picking up a manual reset) and refreshes
// the circuit_open gauge without waiting for a Create. The leader calls it
// on every garbage collector pass, so after a restart or leader change the
// alert reflects an open breaker even when no pod is pending.
func (b *Breaker) Sync(ctx context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.refreshLocked(ctx)
}

// IsOpen reports the in-memory state (no store round-trip).
func (b *Breaker) IsOpen() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state.Open
}

// refreshLocked first persists a pending (dirty) state, then always re-reads
// the store: the persisted state is the source of truth, so a trip written
// by another replica (an old leader finishing an in-flight Create) or an
// operator reset is picked up before every decision.
func (b *Breaker) refreshLocked(ctx context.Context) error {
	if b.dirty {
		err := b.store.Save(ctx, b.state, false)
		switch {
		case err == nil, errors.Is(err, ErrStoredOpen):
			// ErrStoredOpen: the store is already open, which is at least
			// as restrictive; it is loaded below.
			b.dirty = false
			b.log.Info("create circuit state persisted after earlier failure", "open", b.state.Open)
		default:
			return fmt.Errorf("persist circuit state (still pending): %w", err)
		}
	}
	return b.loadLocked(ctx)
}

func (b *Breaker) loadLocked(ctx context.Context) error {
	st, reset, err := b.store.Load(ctx)
	if err != nil {
		return fmt.Errorf("load circuit state: %w", err)
	}
	if reset {
		b.log.Info("create circuit breaker reset by operator",
			"previousReason", st.Reason, "openedAt", st.OpenedAt)
		st = CircuitState{}
		if err := b.store.Save(ctx, st, true); err != nil {
			return fmt.Errorf("save circuit state after reset: %w", err)
		}
	}
	b.state = st
	b.loaded = true
	setCircuitGauge(st.Open)
	return nil
}

func (b *Breaker) tripLocked(ctx context.Context, reason, detail string) {
	if b.state.Open {
		return
	}
	b.state.Open = true
	b.state.Reason = reason
	b.state.Detail = detail
	b.state.OpenedAt = b.now()
	setCircuitGauge(true)
	circuitTrips.WithLabelValues(reason).Inc()
	b.log.Error(errors.New(detail), "create circuit breaker OPEN: no Kapsule pool will be created until an operator resets it",
		"reason", reason, "resetAnnotation", ResetAnnotationKey)
	b.saveLocked(ctx)
}

func (b *Breaker) saveLocked(ctx context.Context) {
	// The caller's ctx may already be cancelled (that is sometimes why the
	// Create failed); persisting a trip must not depend on it.
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	err := b.store.Save(saveCtx, b.state, false)
	switch {
	case err == nil:
		b.dirty = false
	case errors.Is(err, ErrStoredOpen):
		// Our closed view is stale: the store is open. Adopt it.
		b.dirty = false
		if lerr := b.loadLocked(saveCtx); lerr != nil {
			b.log.Error(lerr, "failed to reload create circuit state")
		}
	default:
		// The in-memory state still blocks creations on this replica, and
		// the next Acquire or Sync retries the write before anything else.
		b.dirty = true
		b.log.Error(err, "failed to persist create circuit state, will retry", "open", b.state.Open)
	}
}

func (b *Breaker) openErrLocked() error {
	return &ErrCircuitOpen{Reason: b.state.Reason, Detail: b.state.Detail, Since: b.state.OpenedAt}
}

func pruneBefore(ts []time.Time, cutoff time.Time) []time.Time {
	out := ts[:0]
	for _, t := range ts {
		if t.After(cutoff) {
			out = append(out, t)
		}
	}
	return out
}

func firstN(s []string, n int) []string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// --- stores ---

type memoryCircuitStore struct {
	mu    sync.Mutex
	state CircuitState
	reset bool
}

func (m *memoryCircuitStore) Load(context.Context) (CircuitState, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state, m.reset, nil
}

func (m *memoryCircuitStore) Save(_ context.Context, s CircuitState, consumeReset bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.state.Open && !s.Open && !consumeReset {
		return ErrStoredOpen
	}
	m.state = s
	if consumeReset {
		m.reset = false
	}
	return nil
}

// ConfigMapCircuitStore persists the breaker state in a ConfigMap the
// controller creates on first save. Reads go through reader (use the
// manager's uncached API reader: a cached read would start a cluster-wide
// ConfigMap informer).
type ConfigMapCircuitStore struct {
	reader    client.Reader
	writer    client.Client
	namespace string
	name      string
}

// NewConfigMapCircuitStore returns a store for <namespace>/<name>.
func NewConfigMapCircuitStore(reader client.Reader, writer client.Client, namespace, name string) *ConfigMapCircuitStore {
	return &ConfigMapCircuitStore{reader: reader, writer: writer, namespace: namespace, name: name}
}

// CircuitStoreFromEnv builds the ConfigMap store from POD_NAMESPACE and
// CIRCUIT_CONFIGMAP_NAME. Without a namespace it returns nil (in-memory).
func CircuitStoreFromEnv(reader client.Reader, writer client.Client) CircuitStore {
	ns := os.Getenv(envPodNamespace)
	if ns == "" || reader == nil || writer == nil {
		return nil
	}
	name := os.Getenv(envCircuitConfigMap)
	if name == "" {
		name = DefaultCircuitConfigMapName
	}
	return NewConfigMapCircuitStore(reader, writer, ns, name)
}

const circuitStateKey = "state"

func (s *ConfigMapCircuitStore) Load(ctx context.Context) (CircuitState, bool, error) {
	cm := &corev1.ConfigMap{}
	err := s.reader.Get(ctx, types.NamespacedName{Namespace: s.namespace, Name: s.name}, cm)
	if apierrors.IsNotFound(err) {
		return CircuitState{}, false, nil
	}
	if err != nil {
		return CircuitState{}, false, err
	}
	var st CircuitState
	if raw := cm.Data[circuitStateKey]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &st); err != nil {
			return CircuitState{}, false, fmt.Errorf("decode %s/%s: %w", s.namespace, s.name, err)
		}
	}
	reset, _ := strconv.ParseBool(cm.Annotations[ResetAnnotationKey])
	return st, reset, nil
}

func (s *ConfigMapCircuitStore) Save(ctx context.Context, st CircuitState, consumeReset bool) error {
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	data := map[string]string{
		circuitStateKey: string(raw),
		"status":        "closed",
	}
	if st.Open {
		data["status"] = "open"
		data["reason"] = st.Reason
		data["detail"] = st.Detail
		data["openedAt"] = st.OpenedAt.UTC().Format(time.RFC3339)
		data["howToReset"] = fmt.Sprintf("kubectl -n %s annotate configmap %s %s=true", s.namespace, s.name, ResetAnnotationKey)
	}
	cm := &corev1.ConfigMap{}
	err = s.reader.Get(ctx, types.NamespacedName{Namespace: s.namespace, Name: s.name}, cm)
	if apierrors.IsNotFound(err) {
		cm = &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: s.namespace, Name: s.name,
				Labels: map[string]string{"app.kubernetes.io/managed-by": "karpenter-scaleway"}},
			Data: data,
		}
		return s.writer.Create(ctx, cm)
	}
	if err != nil {
		return err
	}
	if !st.Open && !consumeReset {
		var stored CircuitState
		if raw := cm.Data[circuitStateKey]; raw != "" && json.Unmarshal([]byte(raw), &stored) == nil && stored.Open {
			return ErrStoredOpen
		}
	}
	cm.Data = data
	if consumeReset {
		delete(cm.Annotations, ResetAnnotationKey)
	}
	// Update carries the resourceVersion read above: a concurrent write
	// fails with a conflict instead of being overwritten.
	return s.writer.Update(ctx, cm)
}

// --- metrics ---

var (
	circuitOpen = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "karpenter_scaleway_create_circuit_open",
		Help: "1 while the create circuit breaker is open (no Kapsule pool is created until an operator resets it), 0 otherwise.",
	})
	circuitTrips = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "karpenter_scaleway_create_circuit_trips_total",
		Help: "Times the create circuit breaker opened, by reason.",
	}, []string{"reason"})
	circuitRejections = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "karpenter_scaleway_create_circuit_rejections_total",
		Help: "NodeClaim Create attempts rejected because the create circuit breaker is open.",
	})
)

func init() {
	ctrlmetrics.Registry.MustRegister(circuitOpen, circuitTrips, circuitRejections)
}

func setCircuitGauge(open bool) {
	if open {
		circuitOpen.Set(1)
		return
	}
	circuitOpen.Set(0)
}
