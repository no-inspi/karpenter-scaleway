package kapsule

// Safe pool cleanup.
//
// Deleting a Kapsule pool while Scaleway is still provisioning its node can
// leave the pool and node stuck in "deleting" forever while the Instance
// finishes booting, stays outside the cluster and keeps billing (2026-11
// incident). The reaper therefore:
//
//  1. waits for the pool and its node to leave their transient states
//     (ready, not_ready or creation_error node) before calling DeletePool;
//  2. if they never do (stableTimeout), terminates the Instance first, then
//     deletes the pool;
//  3. if the pool stays in "deleting" longer than deletingGrace, terminates
//     the Instance directly (providerID scaleway://instance/<zone>/<id>),
//     with its Block Storage volumes and flexible IPs.
//
// Cleanups run in the background on a detached context, so Create returns
// immediately and a cancelled reconcile cannot abort them. A controller
// restart does lose them: the garbage collector picks those pools up.

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/no-inspi/karpenter-scaleway/pkg/scaleway"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	k8s "github.com/scaleway/scaleway-sdk-go/api/k8s/v1"
	"github.com/scaleway/scaleway-sdk-go/scw"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

const (
	defaultCleanupPollInterval = 10 * time.Second
	// defaultStableTimeout bounds the wait for a failed pool to leave
	// "scaling" before its Instance is terminated directly.
	defaultStableTimeout = 10 * time.Minute
	// defaultDeletingGrace is how long a pool may stay in "deleting" before
	// its Instance is terminated directly. A healthy pool deletion takes
	// one to two minutes.
	defaultDeletingGrace = 5 * time.Minute
	// defaultCleanupTimeout bounds one background cleanup.
	defaultCleanupTimeout = 30 * time.Minute
)

// cleanupConfig holds the reaper timings (fields so tests can shrink them).
type cleanupConfig struct {
	pollInterval   time.Duration
	stableTimeout  time.Duration
	deletingGrace  time.Duration
	cleanupTimeout time.Duration
}

func defaultCleanupConfig() cleanupConfig {
	return cleanupConfig{
		pollInterval:   defaultCleanupPollInterval,
		stableTimeout:  defaultStableTimeout,
		deletingGrace:  defaultDeletingGrace,
		cleanupTimeout: defaultCleanupTimeout,
	}
}

// reaper runs pool cleanups and Instance terminations in the background,
// at most one per pool / Instance at a time.
type reaper struct {
	k   *Kapsule
	cfg cleanupConfig

	mu       sync.Mutex
	inflight map[string]struct{}
	wg       sync.WaitGroup
}

func newReaper(k *Kapsule) *reaper {
	return &reaper{k: k, cfg: defaultCleanupConfig(), inflight: map[string]struct{}{}}
}

// busy reports whether a cleanup of key ("pool/<id>" or "server/<id>") is
// running.
func (r *reaper) busy(key string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.inflight[key]
	return ok
}

// start runs fn in the background unless a job with the same key is already
// running. It reports whether fn was started.
func (r *reaper) start(key string, fn func(ctx context.Context)) bool {
	r.mu.Lock()
	if _, ok := r.inflight[key]; ok {
		r.mu.Unlock()
		return false
	}
	r.inflight[key] = struct{}{}
	r.mu.Unlock()
	cleanupsInFlight.Inc()

	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		defer func() {
			r.mu.Lock()
			delete(r.inflight, key)
			r.mu.Unlock()
			cleanupsInFlight.Dec()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), r.cfg.cleanupTimeout)
		defer cancel()
		fn(ctx)
	}()
	return true
}

// wait blocks until every background job has returned (tests).
func (r *reaper) wait() { r.wg.Wait() }

func poolKey(id string) string   { return "pool/" + id }
func serverKey(id string) string { return "server/" + id }

// cleanupPool removes a pool that must not survive (failed Create, orphan
// found by the garbage collector) without ever leaving its Instance behind.
func (r *reaper) cleanupPool(poolID, ncName, reason string) bool {
	return r.start(poolKey(poolID), func(ctx context.Context) {
		r.runPoolCleanup(ctx, poolID, ncName, reason)
	})
}

// terminateServerAsync terminates the Instance behind providerID in the
// background.
func (r *reaper) terminateServerAsync(providerID, poolID, reason string) bool {
	_, id, err := scaleway.ParseProviderID(providerID)
	if err != nil {
		r.k.log.Error(err, "cannot terminate instance: invalid providerID", "pool", poolID)
		return false
	}
	return r.start(serverKey(id), func(ctx context.Context) {
		_ = r.terminateServer(ctx, providerID, poolID, reason)
	})
}

func (r *reaper) runPoolCleanup(ctx context.Context, poolID, ncName, reason string) {
	log := r.k.log.WithValues("pool", poolID, "nodeclaim", ncName, "reason", reason)
	log.Info("cleaning up kapsule pool")
	start := time.Now()
	inst := newPoolInstances()

	for {
		pool, err := r.k.kapsule.GetPool(ctx, poolID)
		switch {
		case errors.Is(err, scaleway.ErrPoolNotFound):
			// The pool is gone; make sure no Instance survived it. Retry
			// until they are all gone: nobody else will (Karpenter never
			// calls Delete for a NodeClaim that failed to launch).
			if r.discoverByTag(ctx, log, poolID, inst) && r.terminateAll(ctx, poolID, reason, inst) {
				log.Info("kapsule pool cleaned up", "elapsed", time.Since(start).Round(time.Second))
				cleanupOutcomes.WithLabelValues("pool_deleted").Inc()
				return
			}
		case err != nil:
			log.Info("get pool failed during cleanup, retrying", "err", err.Error())
		default:
			nodes, lerr := r.k.kapsule.ListNodesForPool(ctx, poolID)
			if lerr != nil {
				log.Info("list nodes failed during cleanup, retrying", "err", lerr.Error())
			}
			for _, n := range nodes {
				inst.add(n.ProviderID)
			}

			switch {
			case pool.Status == k8s.PoolStatusDeleting:
				if pool.Since(time.Now()) < r.cfg.deletingGrace {
					break
				}
				if !r.discoverByTag(ctx, log, poolID, inst) {
					break // Instance API unreadable: do not conclude "no instance"
				}
				if inst.empty() {
					log.Error(errors.New("pool stuck in deleting"), "kapsule pool stuck in deleting and no instance found for it; left to the garbage collector",
						"deletingFor", pool.Since(time.Now()).Round(time.Second))
					cleanupOutcomes.WithLabelValues("stuck_no_instance").Inc()
					return
				}
				if r.terminateAll(ctx, poolID, reason, inst) {
					log.Info("kapsule pool stuck in deleting: instance terminated directly, pool left to Scaleway",
						"providerIDs", inst.ids(), "deletingFor", pool.Since(time.Now()).Round(time.Second))
					cleanupOutcomes.WithLabelValues("instance_terminated").Inc()
					return
				}
			case poolStable(pool, nodes):
				r.deletePool(ctx, log, poolID)
			case time.Since(start) > r.cfg.stableTimeout:
				// Scaleway never finished provisioning. Deleting a pool in
				// that state is what leaked Instances in the 2026-11
				// incident, so only do it once its Instance is known and
				// terminated. With no Instance at all nothing is billed:
				// keep waiting (the breaker counts the pool as unhealthy).
				if !r.discoverByTag(ctx, log, poolID, inst) {
					break
				}
				if inst.empty() {
					log.Info("kapsule pool still transient and no instance found yet, not deleting it",
						"status", pool.Status, "nodes", nodeStatuses(nodes))
					break
				}
				log.Info("kapsule pool still transient after stable timeout, terminating its instance first",
					"status", pool.Status, "providerIDs", inst.ids(), "timeout", r.cfg.stableTimeout)
				if r.terminateAll(ctx, poolID, reason, inst) {
					r.deletePool(ctx, log, poolID)
				}
			default:
				log.V(1).Info("waiting for kapsule pool to settle before deleting it", "status", pool.Status, "nodes", nodeStatuses(nodes))
			}
		}

		select {
		case <-ctx.Done():
			log.Error(ctx.Err(), "kapsule pool cleanup timed out (pool or instance may be leaked; the garbage collector will retry)",
				"providerIDs", inst.ids(), "instancesTerminated", inst.allTerminated())
			cleanupOutcomes.WithLabelValues("timed_out").Inc()
			return
		case <-time.After(r.cfg.pollInterval):
		}
	}
}

// poolInstances tracks the Instances seen for a pool and whether each one
// has been confirmed terminated. Kapsule may replace a node, so a pool can
// have several over its life.
type poolInstances struct {
	terminated map[string]bool // providerID -> confirmed gone
}

func newPoolInstances() *poolInstances {
	return &poolInstances{terminated: map[string]bool{}}
}

func (p *poolInstances) add(providerID string) {
	if providerID == "" {
		return
	}
	if _, ok := p.terminated[providerID]; !ok {
		p.terminated[providerID] = false
	}
}

func (p *poolInstances) empty() bool { return len(p.terminated) == 0 }

func (p *poolInstances) ids() []string {
	out := make([]string, 0, len(p.terminated))
	for id := range p.terminated {
		out = append(out, id)
	}
	return out
}

func (p *poolInstances) allTerminated() bool {
	for _, done := range p.terminated {
		if !done {
			return false
		}
	}
	return true
}

// discoverByTag finds the pool's Instances through the Instance API (Kapsule
// tags them pool=<id>), for when the node does not expose a providerID yet
// or the pool is gone. It reports false when the listing failed: callers
// must then not conclude that the pool has no Instance.
func (r *reaper) discoverByTag(ctx context.Context, log logr.Logger, poolID string, inst *poolInstances) bool {
	srvs, err := r.k.servers.ListServers(ctx, scaleway.KapsulePoolTagPrefix+poolID)
	if err != nil {
		log.Info("listing instances by pool tag failed, retrying", "err", err.Error())
		return false
	}
	for _, s := range srvs {
		inst.add(s.ProviderID())
	}
	return true
}

// terminateAll terminates every Instance not yet confirmed gone and reports
// whether they all are.
func (r *reaper) terminateAll(ctx context.Context, poolID, reason string, inst *poolInstances) bool {
	for id, done := range inst.terminated {
		if done {
			continue
		}
		if err := r.terminateServer(ctx, id, poolID, reason); err == nil {
			inst.terminated[id] = true
		}
	}
	return inst.allTerminated()
}

func (r *reaper) deletePool(ctx context.Context, log logr.Logger, poolID string) {
	err := r.k.kapsule.DeletePool(ctx, poolID)
	switch {
	case err == nil:
		log.Info("DeletePool accepted")
	case scaleway.IsRetryable(err):
		log.Info("DeletePool rejected, retrying", "err", err.Error())
	default:
		r.k.log.Error(err, "DeletePool failed (retrying until the cleanup times out)", "pool", poolID)
	}
}

// terminateServer terminates the Instance behind providerID, unless it is
// already gone.
func (r *reaper) terminateServer(ctx context.Context, providerID, poolID, reason string) error {
	zone, id, err := scaleway.ParseProviderID(providerID)
	if err != nil {
		r.k.log.Error(err, "cannot terminate instance: invalid providerID", "pool", poolID)
		return err
	}
	srv, err := r.k.servers.GetServer(ctx, zone, id)
	if errors.Is(err, scaleway.ErrServerNotFound) {
		// Gone, but a previous attempt may have left its root volume or
		// IPs to delete: TerminateServer finishes that (no-op otherwise).
		return r.k.servers.TerminateServer(ctx, zone, id)
	}
	if err != nil {
		r.k.log.Info("get instance failed, will retry", "pool", poolID, "providerID", providerID, "err", err.Error())
		return err
	}
	r.k.log.Info("terminating instance directly", "pool", poolID, "providerID", providerID, "state", srv.State, "reason", reason)
	if err := r.k.servers.TerminateServer(ctx, zone, id); err != nil {
		r.k.log.Error(err, "failed to terminate instance (will retry)", "pool", poolID, "providerID", providerID)
		return err
	}
	instancesTerminated.WithLabelValues(reason).Inc()
	return nil
}

// poolStable reports whether DeletePool can be called without racing
// Scaleway's provisioning: the pool is not in a transient status and its
// node (if any) has left creating/starting/registering, or the node reached
// the terminal creation_error.
func poolStable(pool *scaleway.KapsulePool, nodes []*scaleway.KapsuleNode) bool {
	for _, n := range nodes {
		if n.Status == k8s.NodeStatusCreationError {
			return true
		}
	}
	if pool.Status != k8s.PoolStatusReady && pool.Status != k8s.PoolStatusWarning {
		return false
	}
	for _, n := range nodes {
		switch n.Status {
		case k8s.NodeStatusReady, k8s.NodeStatusNotReady:
		default:
			return false
		}
	}
	return true
}

func nodeStatuses(nodes []*scaleway.KapsuleNode) []string {
	out := make([]string, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, string(n.Status))
	}
	return out
}

// noServerAPI is used when no ServerAPI was wired: every termination fails
// loudly instead of silently leaving an Instance behind.
type noServerAPI struct{}

func (noServerAPI) GetServer(context.Context, scw.Zone, string) (*scaleway.Server, error) {
	return nil, fmt.Errorf("kapsule: no ServerAPI configured, cannot inspect instances")
}
func (noServerAPI) ListServers(context.Context, ...string) ([]*scaleway.Server, error) {
	return nil, fmt.Errorf("kapsule: no ServerAPI configured, cannot list instances")
}
func (noServerAPI) TerminateServer(context.Context, scw.Zone, string) error {
	return fmt.Errorf("kapsule: no ServerAPI configured, cannot terminate instances")
}

// --- metrics ---

var (
	instancesTerminated = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "karpenter_scaleway_kapsule_instances_terminated_total",
		Help: "Instances terminated directly through the Instance API because deleting their Kapsule pool was not enough, by reason.",
	}, []string{"reason"})
	cleanupOutcomes = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "karpenter_scaleway_kapsule_pool_cleanups_total",
		Help: "Background Kapsule pool cleanups, by outcome (pool_deleted, instance_terminated, stuck_no_instance, timed_out).",
	}, []string{"outcome"})
	cleanupsInFlight = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "karpenter_scaleway_kapsule_cleanups_in_flight",
		Help: "Background Kapsule pool cleanups and Instance terminations currently running.",
	})
)

func init() {
	ctrlmetrics.Registry.MustRegister(instancesTerminated, cleanupOutcomes, cleanupsInFlight)
}
