# karpenter-scaleway

Helm chart for the Karpenter cloudprovider for Scaleway-managed Kubernetes
(Kapsule and Kosmos). Auto-detects the cluster type at boot via
`k8s.GetCluster`; can be overridden with `--set forceBackend=kapsule|kosmos`.

## Install

```sh
helm install karpenter-scaleway ./charts/karpenter-scaleway \
  --namespace karpenter --create-namespace \
  --set scaleway.accessKey=$SCW_ACCESS_KEY \
  --set scaleway.secretKey=$SCW_SECRET_KEY \
  --set scaleway.organizationID=$SCW_DEFAULT_PROJECT_ID \
  --set scaleway.clusterID=$SCW_CLUSTER_ID \
  --set scaleway.region=fr-par
```

### Install from the OCI registry

Released charts are published to the Scaleway Container Registry:

```sh
helm install karpenter-scaleway \
  oci://rg.fr-par.scw.cloud/karpenter-scaleway/charts/karpenter-scaleway \
  --version 0.4.11 \
  --namespace karpenter --create-namespace \
  --set scaleway.accessKey=$SCW_ACCESS_KEY \
  --set scaleway.secretKey=$SCW_SECRET_KEY \
  --set scaleway.organizationID=$SCW_DEFAULT_PROJECT_ID \
  --set scaleway.clusterID=$SCW_CLUSTER_ID \
  --set scaleway.region=fr-par
```

Since v0.2.0 the controller is zone-agnostic — the zone is picked per
NodeClaim from the Karpenter scheduler. Restrict the allowed zones via
`ScalewayNodeClass.spec.zones`; empty means "all 9 Scaleway zones".

For a Kosmos cluster, additionally pass:

```sh
  --set scaleway.kosmos.poolID=$SCW_KOSMOS_POOL_ID \
  --set scaleway.kosmos.apiKey=$SCW_KOSMOS_API_KEY
```

### Upgrading

Keep your values with `--reset-then-reuse-values` (Helm 3.14+), not
`--reuse-values`:

```sh
helm upgrade karpenter-scaleway \
  oci://rg.fr-par.scw.cloud/karpenter-scaleway/charts/karpenter-scaleway \
  --version <new version> -n karpenter --reset-then-reuse-values
```

`--reuse-values` also keeps the defaults of the chart version you upgrade
from, so the values added since then are missing. The chart falls back to
defaults in its templates for that case (checked in CI), but
`--reset-then-reuse-values` gives you the new defaults themselves.

## Values reference

| Key | Default | Description |
|---|---|---|
| `replicaCount` | `2` | Number of controller replicas (HA via leader election). |
| `image.repository` | `rg.fr-par.scw.cloud/karpenter-scaleway/karpenter-provider-scaleway` | OCI image. |
| `image.tag` | `""` | Tag (defaults to `appVersion`). |
| `image.pullPolicy` | `IfNotPresent` | |
| `imagePullSecrets` | `[]` | |
| `scaleway.accessKey` | `""` | IAM access key. Required if `existingSecret` is empty. |
| `scaleway.secretKey` | `""` | IAM secret key. Required if `existingSecret` is empty. |
| `scaleway.organizationID` | `""` | Organization ID. Fallback for `projectID` when the latter is empty. |
| `scaleway.projectID` | `""` | Project the controller creates resources in. **Required when the cluster is not in the organization's default project**; must be one the IAM key is authorized for. Defaults to `organizationID`. |
| `scaleway.clusterID` | `""` | Scaleway-managed cluster UUID. |
| `scaleway.region` | `""` | e.g. `fr-par`. |
| `scaleway.existingSecret` | `""` | Pre-provisioned Secret with `SCW_ACCESS_KEY`/`SCW_SECRET_KEY`. |
| `scaleway.kosmos.poolID` | `""` | Kosmos seed pool ID. Required for Kosmos. |
| `scaleway.kosmos.apiKey` | `""` | Kosmos seed IAM key. Required for Kosmos. |
| `scaleway.kosmos.agentURL` | `""` | Override the k8s-agent download URL. |
| `forceBackend` | `""` | `""` = auto, `"kapsule"`, `"kosmos"`. |
| `logLevel` | `info` | |
| `kapsule.poolQuota` | `""` (150) | Scaleway pools-per-cluster limit (`KAPSULE_POOL_QUOTA`). |
| `kapsule.poolQuotaThreshold` | `""` (140) | Create is refused at this many pools in the cluster (`KAPSULE_POOL_QUOTA_THRESHOLD`). |
| `kapsule.createTimeout` | `""` (3m) | Max wait in Create for the node's Instance to exist; capped at 4m (Karpenter's launch timeout is 5m). |
| `kapsule.circuitBreaker.maxUnhealthyPools` | `""` (3) | Open the create circuit breaker when this many Karpenter pools stay out of `ready` longer than `unhealthyAfter`. |
| `kapsule.circuitBreaker.maxPoolCreations` / `window` | `""` (10 / 4h) | Open the breaker when more pools are created within the window. |
| `kapsule.circuitBreaker.unhealthyAfter` | `""` (15m) | How long a pool may stay `scaling`/`deleting` before it counts as unhealthy. |
| `kapsule.gc.enabled` | `true` | Garbage collector for orphan pools and pools stuck in `deleting`. |
| `kapsule.gc.dryRun` | `false` | Log and count GC actions without performing them. |
| `kapsule.gc.interval` / `orphanGracePeriod` / `deletingGracePeriod` | `""` (2m / 10m / 10m) | GC pass interval, minimum age of an orphan pool, time in `deleting` before the Instance is terminated directly. |
| `extraEnv` | `[]` | Extra `EnvVar`s for the controller container. |
| `leaderElection.enabled` | `true` | |
| `metrics.port` | `8080` | |
| `probes.port` | `8081` | |
| `resources.requests` | 100m / 128Mi | |
| `resources.limits` | 500m / 512Mi | |
| `serviceMonitor.enabled` | `false` | Render a Prometheus Operator `ServiceMonitor` for the metrics port. |
| `serviceMonitor.labels` | `{}` | Extra labels (match your Prometheus `serviceMonitorSelector`). |
| `serviceMonitor.namespace` | `""` | Defaults to the release namespace. |
| `serviceMonitor.interval` / `scrapeTimeout` | `30s` / `10s` | |
| `serviceMonitor.relabelings` / `metricRelabelings` | `[]` | Passed through to the endpoint. |
| `prometheusRule.enabled` | `false` | Render a `PrometheusRule` with the alerts below. |
| `prometheusRule.labels` | `{}` | Extra labels (match your Prometheus `ruleSelector`). |
| `prometheusRule.namespace` | `""` | Defaults to the release namespace. |
| `prometheusRule.additionalAlertLabels` | `{}` | Labels merged into every alert. |
| `prometheusRule.disabled` | `[]` | Alert names to skip. |
| `prometheusRule.thresholds.*` | see `values.yaml` | Alert thresholds. |
| `prometheusRule.additionalRules` | `[]` | Extra raw rules appended to the group. |
| `grafanaDashboard.enabled` | `false` | Ship `dashboards/karpenter-scaleway.json` as a ConfigMap for the Grafana sidecar. |
| `grafanaDashboard.labels` | `grafana_dashboard: "1"` | Sidecar discovery label. |
| `grafanaDashboard.namespace` | `""` | Defaults to the release namespace. |

## Monitoring

The controller serves Prometheus metrics on `metrics.port` (`/metrics`,
plain HTTP), exposed by the chart's Service under the `metrics` port name.
The `ServiceMonitor` and `PrometheusRule` need the Prometheus Operator CRDs
(`monitoring.coreos.com/v1`, e.g. kube-prometheus-stack):

```sh
helm upgrade karpenter-scaleway ./charts/karpenter-scaleway --reset-then-reuse-values \
  --set serviceMonitor.enabled=true \
  --set serviceMonitor.labels.release=kube-prometheus-stack \
  --set prometheusRule.enabled=true \
  --set prometheusRule.labels.release=kube-prometheus-stack \
  --set grafanaDashboard.enabled=true
```

The alerts select series on `job="<release fullname>"` and
`namespace="<release namespace>"`, which is what the bundled `ServiceMonitor`
produces. If you scrape the controller some other way, keep these two labels
(or don't relabel `job`), otherwise those alerts silently match nothing.
`KarpenterScalewayControllerDown` is an `absent(up{...})` alert, so it is only
rendered when `serviceMonitor.enabled=true`; without the bundled scrape it
would fire permanently.

| Alert | Severity | Fires when |
|---|---|---|
| `KarpenterScalewayControllerDown` | critical | No replica scraped with `up == 1` for 5m (only rendered with `serviceMonitor.enabled`). |
| `KarpenterScalewayNoLeader` | critical | Replicas are up but none holds the leader lease for 10m (only rendered with `leaderElection.enabled`). |
| `KarpenterScalewayNodeClaimCreationErrors` | warning | ≥ `thresholds.creationErrors` creations with `outcome=fail\|rejected` over `thresholds.creationErrorsWindow` (`karpenter_scaleway_nodeclaim_provisioning_duration_seconds`). `rejected` = any preflight refusal (NodeClass not found, zone not allowed, Kapsule quota threshold); `fail` = Scaleway call or wait-for-Ready failed. |
| `KarpenterScalewayPoolQuotaNearLimit` | warning | `karpenter_scaleway_kapsule_pool_quota_remaining` below `thresholds.poolQuotaRemaining` (Kapsule only). |
| `KarpenterScalewayPoolQuotaRejections` | warning | `karpenter_scaleway_kapsule_pool_quota_rejections_total` increased in the last 15m (held 5m): Creates are being refused by the quota threshold. |
| `KarpenterScalewayCreateCircuitOpen` | critical | `karpenter_scaleway_create_circuit_open` is 1 for 1m: Kapsule pool creation is stopped until an operator resets the breaker (see below). |
| `KarpenterScalewayPoolsStuckDeleting` | warning | `karpenter_scaleway_kapsule_pool_deleting_oldest_seconds` above `thresholds.poolDeletingSeconds` (900) for 5m: Scaleway left a pool in `deleting`. Its Instance is terminated by the controller, but the pool still counts against the quota. |
| `KarpenterScalewayInstancesTerminatedDirectly` | warning | `karpenter_scaleway_kapsule_instances_terminated_total` increased in the last hour: an Instance survived its pool and had to be terminated through the Instance API. |
| `KarpenterScalewayNodeClaimNotReady` | warning | A NodeClaim has had `Ready != True` for more than `thresholds.nodeClaimNotReadySeconds` (`operator_nodeclaim_status_condition_current_status_seconds`). |
| `KarpenterScalewayPricingStale` | warning | `karpenter_scaleway_pricing_last_update_seconds_ago` on the leader above `thresholds.pricingStaleSeconds`. |

Most gauges are only kept up to date by the leader: standby replicas export
`pricing_last_update_seconds_ago = +Inf` and `kapsule_pool_quota_remaining = 0`.
The rules account for this (leader filter / `kapsule_pools_total` presence),
so take the same care in any custom query.

The dashboard (`dashboards/karpenter-scaleway.json`, also importable by hand
in Grafana) shows Karpenter-managed nodes per nodepool and instance type, the
estimated hourly cost (`karpenter_nodepools_cost_total`, EUR/h from Scaleway
list prices, not a billing source), disruption events and decisions,
Create outcomes and latency, Kapsule pool usage and pricing freshness.

### Create circuit breaker (Kapsule)

Each Kapsule NodeClaim is a billed pool. To stop a failing provisioning
loop from piling up pools and Instances, the controller stops creating
pools as soon as one of these happens:

- a Create fails after (or while) calling Scaleway, whatever the reason,
  except a single node `creation_error`;
- 2 node `creation_error` in a row (a successful Create resets the count);
- `kapsule.circuitBreaker.maxUnhealthyPools` Karpenter pools stay out of
  `ready` longer than `unhealthyAfter` (`upgrading` pools, and `deleting`
  pools whose Instances are already gone, do not count);
- more than `maxPoolCreations` pools are created within `window`;
- a launched NodeClaim is deleted without ever registering, once it is
  old enough for Karpenter's 15 min registration timeout (deleting a
  booting NodeClaim on purpose does not count).

While it is open, Create is refused before any Scaleway call and pods stay
Pending. The state lives in the `<release>-create-circuit` ConfigMap
(created by the controller, kept across restarts and upgrades). To resume
after checking the pools and Instances:

```sh
kubectl -n <namespace> get configmap <release>-create-circuit -o yaml   # reason, detail, openedAt
kubectl -n <namespace> annotate configmap <release>-create-circuit karpenter.scaleway.com/reset=true
```

Pools stuck in `deleting` that still have a live Instance reopen it
immediately; the garbage collector terminates those Instances after
`kapsule.gc.deletingGracePeriod`.

## RBAC

The chart creates a `ClusterRole` (nodes, pods, NodeClaim/NodePool/ScalewayNodeClass)
and a namespace-scoped `Role` (leases, secrets, configmaps in the release
namespace, plus create/update of the circuit breaker ConfigMap). No wildcards — see [templates/rbac.yaml](templates/rbac.yaml).

## CRDs

`crds/karpenter.scaleway.com_scalewaynodeclasses.yaml` ships with the chart
and is installed by Helm 3 on first `helm install`. Helm does **not** upgrade
CRDs on `helm upgrade`. **v0.1.0 → v0.2.0 upgrade**: `spec.zone` (string,
required) is replaced by `spec.zones` (`[]string`, optional). Apply the new
CRD before running `helm upgrade`:

```sh
kubectl apply -f charts/karpenter-scaleway/crds/karpenter.scaleway.com_scalewaynodeclasses.yaml
# Migrate every existing NodeClass:  spec.zone: "X"  →  spec.zones: ["X"]
```
