#!/usr/bin/env bash
# test-prometheus-rules.sh — render the operator chart's PrometheusRule, unit-test
# its alerts with promtool (test/alerts/), and check that the copy of the rules in
# docs/runbook.md ("Alerts worth having") matches what the chart ships.
set -euo pipefail

HELM="${HELM:-helm}"
PROMTOOL="${PROMTOOL:-promtool}"
OPERATOR_CHART="${OPERATOR_CHART:-charts/kube-headroom}"
RUNBOOK="${RUNBOOK:-docs/runbook.md}"
TESTS="${TESTS:-test/alerts/headroom-alerts_test.yaml}"

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

"$HELM" template kube-headroom "$OPERATOR_CHART" \
  --set prometheusRule.enable=true \
  --api-versions monitoring.coreos.com/v1/PrometheusRule \
  --show-only templates/prometheusrule.yaml >"$work/prometheusrule.yaml"

# A PrometheusRule's spec is a Prometheus rule file indented under `spec:`.
sed -n '/^spec:$/,$p' "$work/prometheusrule.yaml" | sed '1d; s/^  //' >"$work/headroom-alerts.yaml"
cp "$TESTS" "$work/"

"$PROMTOOL" check rules "$work/headroom-alerts.yaml"
"$PROMTOOL" test rules "$work/$(basename "$TESTS")"

# The runbook carries the rules as a yaml block after this marker line.
marker='<!-- alert-rules: checked against charts/kube-headroom/templates/prometheusrule.yaml -->'
awk -v marker="$marker" '
  $0 == marker { found = 1; next }
  found && !open && /^```yaml$/ { open = 1; next }
  open && /^```$/ { exit }
  open { print }
' "$RUNBOOK" >"$work/runbook-alerts.yaml"
if [ ! -s "$work/runbook-alerts.yaml" ]; then
  echo "no yaml block after the alert-rules marker in $RUNBOOK" >&2
  exit 1
fi
"$PROMTOOL" check rules "$work/runbook-alerts.yaml"

# Compare what decides when an alert fires: name, expression, duration, severity.
fields() {
  grep -E '^[[:space:]]*(- alert|expr|for|severity):' "$1" | sed -E 's/^[[:space:]]*(- )?//'
}
if ! diff -u --label chart --label runbook \
    <(fields "$work/headroom-alerts.yaml") <(fields "$work/runbook-alerts.yaml"); then
  echo "the alert rules in $RUNBOOK differ from the chart's PrometheusRule" >&2
  exit 1
fi
echo "prometheus rules: promtool tests pass and $RUNBOOK matches the chart"
