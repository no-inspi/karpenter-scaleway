# Metrics reference

Contract version: **1.0**

The controller exposes Prometheus metrics on the `metrics` port (8080 by
default, `metrics.port`) at `/metrics`, in the Prometheus text format,
without authentication. The bundled `ServiceMonitor`, `PrometheusRule` and
Grafana dashboard are built on them, and external integrations (monitoring
agents, managed services) can scrape them directly.

The `karpenter_scaleway_*` metrics listed below are a **stable interface**.
`TestMetricsCatalog` (`pkg/metrics/catalog_test.go`) fails when the code, the
chart alerts or the dashboard disagree with the table, so this page cannot
drift from what the controller exports.

## Scraping

- **Scrape every replica, not the Service.** Find the pods through the
  Service endpoints (labels `app.kubernetes.io/name=karpenter-scaleway`,
  `app.kubernetes.io/instance=<release>`). The Service picks a random
  replica, so values would jump between replicas.
- **Only the leader's values are meaningful.** Karpenter's controllers, the
  Kapsule garbage collector and the pricing refresh run on the elected
  leader only. Standby replicas still export these metrics with their
  defaults: `0` for most gauges, `+Inf` for
  `karpenter_scaleway_pricing_last_update_seconds_ago`, and no series at all
  for labelled metrics. Keep the series of the replica whose
  `leader_election_master_status` is `1`, or aggregate across replicas the
  way the bundled alerts do (`max`, `sum`, or `unless` the standby replicas).
- **Keep raw values.** Counters (`_total`) and histogram series restart from
  zero when a pod restarts; compute `increase`/`rate` on the receiving side
  so restarts neither lose events nor create false spikes.
- Report a scrape failure explicitly (`up = 0`) rather than sending nothing,
  so a dead controller can be told apart from a dead scraper.

## Catalog

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `karpenter_scaleway_nodeclaim_provisioning_duration_seconds` | histogram | `backend`, `zone`, `outcome` | Duration of `Backend.Create` and its outcome: `success`, `fail`, `ice` (Scaleway capacity error), `rejected` (preflight refusal). |
| `karpenter_scaleway_create_circuit_open` | gauge | — | 1 while the Kapsule create circuit breaker is open: no pool is created until an operator resets it. |
| `karpenter_scaleway_create_circuit_trips_total` | counter | `reason` | Times the create circuit breaker opened, by reason. |
| `karpenter_scaleway_create_circuit_rejections_total` | counter | — | Creates rejected because the circuit breaker is open. |
| `karpenter_scaleway_kapsule_pools_total` | gauge | `origin` | Kapsule pools in the cluster, `karpenter` or `other`. The sum counts against the 150 pools/cluster Scaleway limit. |
| `karpenter_scaleway_kapsule_pool_quota_remaining` | gauge | — | Pool quota headroom (limit minus pools). Negative when the cluster is over the configured limit. |
| `karpenter_scaleway_kapsule_pool_quota_rejections_total` | counter | — | Creates rejected by the pool quota threshold. |
| `karpenter_scaleway_kapsule_pools_by_status` | gauge | `status` | Karpenter-managed pools by Scaleway status, refreshed by the garbage collector. |
| `karpenter_scaleway_kapsule_pool_deleting_oldest_seconds` | gauge | — | Time the oldest Karpenter-managed pool has spent in `deleting`, 0 when none. |
| `karpenter_scaleway_kapsule_gc_actions_total` | counter | `action`, `dry_run` | Garbage collector actions: `delete_orphan_pool`, `terminate_instance`. |
| `karpenter_scaleway_kapsule_gc_errors_total` | counter | — | Garbage collector errors (Scaleway or Kubernetes API failures). |
| `karpenter_scaleway_kapsule_gc_last_run_timestamp_seconds` | gauge | — | Unix time of the last garbage collector pass. |
| `karpenter_scaleway_kapsule_instances_terminated_total` | counter | `reason` | Instances terminated through the Instance API because deleting their pool was not enough. |
| `karpenter_scaleway_kapsule_pool_cleanups_total` | counter | `outcome` | Background pool cleanups: `pool_deleted`, `instance_terminated`, `stuck_no_instance`, `timed_out`. |
| `karpenter_scaleway_kapsule_cleanups_in_flight` | gauge | — | Background pool cleanups and Instance terminations running. |
| `karpenter_scaleway_pricing_last_update_seconds_ago` | gauge | — | Seconds since the last successful pricing refresh (every 12h); `+Inf` before the first one. |
| `karpenter_scaleway_pricing_refresh_total` | counter | `outcome` | Pricing refresh attempts by outcome. |

The bundled alerts also use these metrics from Karpenter and
controller-runtime, which this project does not define:
`up`, `leader_election_master_status` and
`operator_nodeclaim_status_condition_current_status_seconds`. The alerts
themselves are listed in the
[chart README](../../charts/karpenter-scaleway/README.md).

## Changing a metric

1. **Additive change** (new metric, new label value): add the row and bump
   the minor contract version (1.0 → 1.1).
2. **Breaking change** (rename, removal, label or type change): bump the
   major version (1.x → 2.0). Keep the old metric next to the new one for at
   least one minor release, and add a `BREAKING (metrics)` entry to the
   CHANGELOG.
3. A change to a default alert threshold in `values.yaml` is a minor change
   and is noted in the CHANGELOG.
