#!/usr/bin/env bash
# Checks that the chart renders the same with the values.yaml of the last
# release tag as with its own. `helm upgrade --reuse-values` replaces the
# new chart's defaults with the previous release's, so a template that
# reads a value added since then without a `default` renders it empty (and
# may be rejected by an admission webhook, e.g. a PrometheusRule threshold).
#
# Usage: hack/check-chart-reuse-values.sh [<base-ref>]   (default: last v* tag)
set -euo pipefail

CHART=charts/karpenter-scaleway
BASE="${1:-$(git describe --tags --abbrev=0 --match 'v*' HEAD^ 2>/dev/null || git describe --tags --abbrev=0 --match 'v*')}"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

cp -r "$CHART" "$tmp/chart"
git show "$BASE:$CHART/values.yaml" > "$tmp/chart/values.yaml"
# The schema describes the new values and may require keys the old file lacks.
rm -f "$tmp/chart/values.schema.json"

# Turn on every optional template so all of them are rendered.
args=(
  --namespace karpenter
  --set scaleway.accessKey=check,scaleway.secretKey=check
  --set serviceMonitor.enabled=true,prometheusRule.enabled=true,grafanaDashboard.enabled=true
)
helm template karpenter-scaleway "$CHART" "${args[@]}" > "$tmp/current.yaml"
helm template karpenter-scaleway "$tmp/chart" "${args[@]}" > "$tmp/reused.yaml"

if ! diff -u "$tmp/current.yaml" "$tmp/reused.yaml"; then
  echo >&2
  echo "The chart renders differently with the values.yaml of $BASE (helm upgrade --reuse-values)." >&2
  echo "Give the values added since $BASE a default in the templates." >&2
  exit 1
fi
echo "OK: same render with the values.yaml of $BASE"
