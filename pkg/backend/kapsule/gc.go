package kapsule

// Garbage collector for karpenter-managed Kapsule pools.
//
// The reaper only knows about the pools this process tried to clean up; a
// restart, a leader change or a cleanup that timed out loses them. The GC
// re-derives everything from Scaleway on every pass (leader only):
//
//   - a pool whose NodeClaim no longer exists, older than OrphanGrace, is
//     handed to the reaper (wait for stable state, DeletePool, terminate the
//     Instance if needed);
//   - an Instance of the cluster (Kapsule tags kapsule=<cluster>,
//     pool=<pool>) whose pool has been in "deleting" for longer than
//     DeletingGrace, or no longer exists, is terminated.
//
// It also exports pool status gauges, including the age of the oldest pool
// in "deleting", which drives the stuck-deleting alert.

import (
	"context"
	"errors"
	"os"
	"strconv"
	"time"

	"github.com/no-inspi/karpenter-scaleway/pkg/scaleway"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	k8s "github.com/scaleway/scaleway-sdk-go/api/k8s/v1"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
)

const (
	defaultGCInterval      = 2 * time.Minute
	defaultGCOrphanGrace   = 10 * time.Minute
	defaultGCDeletingGrace = 10 * time.Minute

	envGCEnabled       = "KAPSULE_GC_ENABLED"
	envGCDryRun        = "KAPSULE_GC_DRY_RUN"
	envGCInterval      = "KAPSULE_GC_INTERVAL"
	envGCOrphanGrace   = "KAPSULE_GC_ORPHAN_GRACE"
	envGCDeletingGrace = "KAPSULE_GC_DELETING_GRACE"
)

// GCConfig configures the pool garbage collector.
type GCConfig struct {
	// Disabled turns the GC off (it is on by default).
	Disabled bool
	// DryRun logs and counts the actions without performing them.
	DryRun bool
	// Interval between two passes.
	Interval time.Duration
	// OrphanGrace is the minimum age of a pool without NodeClaim before it
	// is deleted. A NodeClaim always exists before its pool, so this only
	// absorbs informer cache lag and clock skew.
	OrphanGrace time.Duration
	// DeletingGrace is how long a pool may stay in "deleting" before its
	// Instance is terminated directly.
	DeletingGrace time.Duration
}

func (c GCConfig) withDefaults() GCConfig {
	if c.Interval <= 0 {
		c.Interval = defaultGCInterval
	}
	if c.OrphanGrace <= 0 {
		c.OrphanGrace = defaultGCOrphanGrace
	}
	if c.DeletingGrace <= 0 {
		c.DeletingGrace = defaultGCDeletingGrace
	}
	return c
}

// LoadGCConfig reads the KAPSULE_GC_* env vars.
func LoadGCConfig(log logr.Logger) GCConfig {
	c := GCConfig{
		Interval:      readDuration(log, envGCInterval),
		OrphanGrace:   readDuration(log, envGCOrphanGrace),
		DeletingGrace: readDuration(log, envGCDeletingGrace),
	}
	if v, ok := readBool(log, envGCEnabled); ok {
		c.Disabled = !v
	}
	if v, ok := readBool(log, envGCDryRun); ok {
		c.DryRun = v
	}
	return c.withDefaults()
}

func readBool(log logr.Logger, env string) (bool, bool) {
	raw := os.Getenv(env)
	if raw == "" {
		return false, false
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		log.Info("ignoring invalid boolean env var", "env", env, "value", raw)
		return false, false
	}
	return v, true
}

// Start runs the GC until ctx is done. It makes *Kapsule a
// manager.Runnable; the manager only starts it on the elected leader.
func (k *Kapsule) Start(ctx context.Context) error {
	if err := k.breaker.Sync(ctx); err != nil {
		k.log.Error(err, "loading create circuit breaker state")
	}
	if k.gc.Disabled {
		k.log.Info("kapsule pool garbage collector disabled")
		return nil
	}
	k.log.Info("kapsule pool garbage collector started", "interval", k.gc.Interval, "dryRun", k.gc.DryRun,
		"orphanGrace", k.gc.OrphanGrace, "deletingGrace", k.gc.DeletingGrace)
	ticker := time.NewTicker(k.gc.Interval)
	defer ticker.Stop()
	for {
		k.RunGC(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// NeedLeaderElection keeps the GC on the leader only.
func (k *Kapsule) NeedLeaderElection() bool { return true }

// RunGC performs one garbage collection pass.
func (k *Kapsule) RunGC(ctx context.Context) {
	log := k.log.WithName("gc")
	if err := k.breaker.Sync(ctx); err != nil {
		gcErrors.Inc()
		log.Error(err, "gc: syncing create circuit breaker state")
	}
	pools, err := k.kapsule.ListPools(ctx)
	if err != nil {
		gcErrors.Inc()
		log.Error(err, "gc: list pools failed")
		return
	}
	ncs := &karpv1.NodeClaimList{}
	if err := k.kubeClient.List(ctx, ncs); err != nil {
		gcErrors.Inc()
		log.Error(err, "gc: list NodeClaims failed")
		return
	}
	existing := make(map[string]struct{}, len(ncs.Items))
	for i := range ncs.Items {
		existing[ncs.Items[i].Name] = struct{}{}
	}

	now := time.Now()
	observePoolStatuses(pools, now)
	gcLastRun.Set(float64(now.Unix()))

	for _, p := range pools {
		if k.reaper.busy(poolKey(p.ID)) {
			continue
		}
		_, hasNodeClaim := existing[p.NodeClaim]
		switch {
		case p.Status == k8s.PoolStatusDeleting:
			// Its Instances are handled by the instance sweep below.
		case !hasNodeClaim && poolAge(p, now) > k.gc.OrphanGrace:
			k.gcAction(log, "delete_orphan_pool", p, "", func() {
				k.reaper.cleanupPool(p.ID, p.NodeClaim, "gc_orphan")
			})
		}
	}
	k.sweepInstances(ctx, log, pools, now)
}

// sweepInstances looks at the cluster's karpenter Instances (Kapsule tags
// them kapsule=<cluster>, pool=<pool>) and terminates those whose pool has
// been stuck in "deleting" for longer than DeletingGrace, or is gone. It
// catches Instances the pool side cannot see: a pool that disappeared while
// its Instance survived, or a deleting pool whose node lists no providerID.
func (k *Kapsule) sweepInstances(ctx context.Context, log logr.Logger, pools []*scaleway.KapsulePool, now time.Time) {
	if k.clusterID == "" {
		return
	}
	servers, err := k.servers.ListServers(ctx, scaleway.KapsuleClusterTagPrefix+k.clusterID, scaleway.TagKarpenterManaged)
	if err != nil {
		gcErrors.Inc()
		log.Error(err, "gc: list instances failed")
		return
	}
	byID := make(map[string]*scaleway.KapsulePool, len(pools))
	for _, p := range pools {
		byID[p.ID] = p
	}
	for _, srv := range servers {
		poolID := srv.Tag(scaleway.KapsulePoolTagPrefix)
		if poolID == "" || k.reaper.busy(serverKey(srv.ID)) || k.reaper.busy(poolKey(poolID)) {
			continue
		}
		if p, ok := byID[poolID]; ok {
			if p.Status == k8s.PoolStatusDeleting && p.Since(now) > k.gc.DeletingGrace {
				k.gcTerminate(log, "gc_stuck_deleting", p, srv, now)
			}
			continue
		}
		// Not in the listing: confirm the pool is really gone (it may have
		// been created after ListPools) and that the Instance is not brand
		// new before terminating it.
		if !srv.CreatedAt.IsZero() && now.Sub(srv.CreatedAt) < k.gc.OrphanGrace {
			continue
		}
		_, err := k.kapsule.GetPool(ctx, poolID)
		if !errors.Is(err, scaleway.ErrPoolNotFound) {
			if err != nil {
				gcErrors.Inc()
				log.Error(err, "gc: get pool of instance failed", "pool", poolID, "server", srv.ID)
			}
			continue
		}
		k.gcTerminate(log, "gc_pool_gone", &scaleway.KapsulePool{ID: poolID, NodeClaim: srv.Tag("nodeclaim="), Status: "gone"}, srv, now)
	}
}

func (k *Kapsule) gcTerminate(log logr.Logger, reason string, p *scaleway.KapsulePool, srv *scaleway.Server, now time.Time) {
	providerID := srv.ProviderID()
	k.gcAction(log, "terminate_instance", p, providerID, func() {
		k.reaper.terminateServerAsync(providerID, p.ID, reason)
	})
	log.Info("gc: live instance of a pool that is stuck in deleting or gone", "reason", reason, "pool", p.ID,
		"poolStatus", p.Status, "server", srv.ID, "serverState", srv.State, "deletingFor", p.Since(now).Round(time.Second))
}

func (k *Kapsule) gcAction(log logr.Logger, action string, p *scaleway.KapsulePool, providerID string, do func()) {
	dry := strconv.FormatBool(k.gc.DryRun)
	gcActions.WithLabelValues(action, dry).Inc()
	log.Info("gc: action", "action", action, "dryRun", k.gc.DryRun, "pool", p.ID, "nodeclaim", p.NodeClaim,
		"status", p.Status, "providerID", providerID)
	if !k.gc.DryRun {
		do()
	}
}

// poolAge is the time since the pool was created (since its last update
// when Scaleway did not report a creation date).
func poolAge(p *scaleway.KapsulePool, now time.Time) time.Duration {
	if !p.CreatedAt.IsZero() {
		return now.Sub(p.CreatedAt)
	}
	return p.Since(now)
}

// observePoolStatuses refreshes the per-status pool gauges and the age of
// the oldest pool in "deleting".
func observePoolStatuses(pools []*scaleway.KapsulePool, now time.Time) {
	poolsByStatus.Reset()
	var oldestDeleting time.Duration
	for _, p := range pools {
		poolsByStatus.WithLabelValues(string(p.Status)).Inc()
		if p.Status == k8s.PoolStatusDeleting {
			if d := p.Since(now); d > oldestDeleting {
				oldestDeleting = d
			}
		}
	}
	poolDeletingOldest.Set(oldestDeleting.Seconds())
}

// --- metrics ---

var (
	poolsByStatus = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "karpenter_scaleway_kapsule_pools_by_status",
		Help: "Karpenter-managed Kapsule pools by Scaleway status, refreshed by the garbage collector (leader only).",
	}, []string{"status"})
	poolDeletingOldest = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "karpenter_scaleway_kapsule_pool_deleting_oldest_seconds",
		Help: "Time the oldest karpenter-managed Kapsule pool has spent in the deleting status, 0 when none (leader only).",
	})
	gcActions = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "karpenter_scaleway_kapsule_gc_actions_total",
		Help: "Garbage collector actions on Kapsule pools, by action (delete_orphan_pool, terminate_instance) and dry_run.",
	}, []string{"action", "dry_run"})
	gcErrors = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "karpenter_scaleway_kapsule_gc_errors_total",
		Help: "Garbage collector errors (Scaleway or Kubernetes API failures).",
	})
	gcLastRun = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "karpenter_scaleway_kapsule_gc_last_run_timestamp_seconds",
		Help: "Unix time of the last garbage collector pass that listed the pools.",
	})
)

func init() {
	ctrlmetrics.Registry.MustRegister(poolsByStatus, poolDeletingOldest, gcActions, gcErrors, gcLastRun)
}
