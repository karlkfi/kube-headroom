#!/usr/bin/env bash
# helm-render-matrix.sh — render the operator chart across the values toggle
# matrix so CI exercises more than just default values.
#
# The kustomize→Helm migration acceptance criterion requires every feature
# toggle to render a valid, installable manifest set independently — webhook
# off, prometheus off, network-policy off, and cert-manager off. The last one
# (Q30) is the trap this guards: with cert-manager off but the webhook on, the
# manager must mount a bring-your-own cert Secret and the
# MutatingWebhookConfiguration must carry a caBundle, or the Pod blocks forever
# on a never-created Secret. This script renders each combination (piping to
# kubeconform when present) and asserts the no-BYO-cert case fails fast rather
# than shipping an unstartable Deployment.
set -euo pipefail

HELM="${HELM:-helm}"
OPERATOR_CHART="${OPERATOR_CHART:-charts/kube-headroom}"
OPERATOR_RELEASE="${OPERATOR_RELEASE:-kube-headroom}"
HELM_NAMESPACE="${HELM_NAMESPACE:-kube-headroom-system}"

if command -v kubeconform >/dev/null 2>&1; then
  validate() { kubeconform -strict -ignore-missing-schemas -summary; }
else
  echo "kubeconform not installed; rendering only (CI validates with kubeconform)."
  validate() { cat >/dev/null; }
fi

FAIL=0

# render "<label>" [--set ...] — must render and validate cleanly.
render() {
  local label="$1"
  shift
  printf '  render: %s\n' "$label"
  if ! "$HELM" template "$OPERATOR_RELEASE" "$OPERATOR_CHART" -n "$HELM_NAMESPACE" "$@" | validate; then
    echo "  FAILED: $label" >&2
    FAIL=1
  fi
}

render "defaults (all toggles on)"
render "webhook off" --set webhook.enable=false
render "cert-manager off + webhook BYO cert" \
  --set certmanager.enable=false \
  --set webhook.certSecretName=byo-webhook-tls \
  --set webhook.caBundle=TEVTVCBDQQ==
render "cert-manager off + webhook off" \
  --set certmanager.enable=false --set webhook.enable=false
render "prometheus on" --set prometheus.enable=true
render "network-policy off" --set networkPolicy.enable=false
render "metrics cert-manager TLS" --set metrics.certManagerTLS=true
# The operator chart never renders the CRD (it ships as the standalone
# kube-headroom-crds chart). headroomConfig.create renders the singleton CR as a
# normal resource, against that already-registered CRD.
render "headroomConfig on (CRD pre-installed)" --set headroomConfig.create=true

render "prometheusRule on (API present)" --set prometheusRule.enable=true \
  --api-versions monitoring.coreos.com/v1/PrometheusRule

# prometheus_rules "<label>" <count> [--set ...] — the PrometheusRule renders only
# when enabled and the cluster serves monitoring.coreos.com/v1 PrometheusRule.
prometheus_rules() {
  local label="$1" want="$2" rendered got
  shift 2
  printf '  PrometheusRule count (%s): %s\n' "$want" "$label"
  if ! rendered="$("$HELM" template "$OPERATOR_RELEASE" "$OPERATOR_CHART" -n "$HELM_NAMESPACE" "$@")"; then
    echo "  FAILED: $label did not render" >&2
    FAIL=1
    return
  fi
  got="$(grep -c '^kind: PrometheusRule$' <<<"$rendered" || true)"
  if [ "$got" != "$want" ]; then
    echo "  FAILED: $label rendered $got PrometheusRule, want $want" >&2
    FAIL=1
  fi
}

prometheus_rules "defaults" 0
prometheus_rules "defaults, API present" 0 --api-versions monitoring.coreos.com/v1/PrometheusRule
prometheus_rules "enabled, API absent" 0 --set prometheusRule.enable=true
prometheus_rules "enabled, API present" 1 --set prometheusRule.enable=true \
  --api-versions monitoring.coreos.com/v1/PrometheusRule

# reconcileP99Seconds from --set: helm keeps a decimal as a string, which the
# schema accepts and the rule renders as a number; a non-positive or non-numeric
# value must fail to render.
for value in 2.5 0.5 5; do
  printf '  PrometheusRule threshold: --set reconcileP99Seconds=%s\n' "$value"
  if ! grep -qF "_bucket[5m]))) > $value" <<<"$("$HELM" template "$OPERATOR_RELEASE" "$OPERATOR_CHART" \
      -n "$HELM_NAMESPACE" --set prometheusRule.enable=true --set "prometheusRule.reconcileP99Seconds=$value" \
      --api-versions monitoring.coreos.com/v1/PrometheusRule 2>/dev/null)"; then
    echo "  FAILED: --set reconcileP99Seconds=$value did not render the threshold" >&2
    FAIL=1
  fi
done
for value in 0 0.0 -1 abc 1s; do
  printf '  render (expect failure): --set reconcileP99Seconds=%s\n' "$value"
  if "$HELM" template "$OPERATOR_RELEASE" "$OPERATOR_CHART" -n "$HELM_NAMESPACE" \
      --set prometheusRule.enable=true --set "prometheusRule.reconcileP99Seconds=$value" >/dev/null 2>&1; then
    echo "  FAILED: expected a schema error for reconcileP99Seconds=$value, but rendering succeeded" >&2
    FAIL=1
  fi
done

# Negative case: cert-manager off + webhook on with NO BYO cert must FAIL to
# render — the guard (kube-headroom.webhookCertSecretName) that stops the chart
# from shipping a Deployment that can never start.
printf '  render (expect failure): cert-manager off + webhook on, no BYO cert\n'
if "$HELM" template "$OPERATOR_RELEASE" "$OPERATOR_CHART" -n "$HELM_NAMESPACE" \
    --set certmanager.enable=false >/dev/null 2>&1; then
  echo "  FAILED: expected a render error for cert-manager off + webhook on without a BYO cert, but rendering succeeded" >&2
  FAIL=1
fi

# webhook_switch "<label>" on|off [--set ...] — the manager reads ENABLE_WEBHOOKS,
# not the chart's values. Rendered "on", webhook.enable=false starts a webhook
# server with no cert and crash-loops; rendered "off", webhook.enable=true leaves
# the MutatingWebhookConfiguration pointing at a server that never starts.
webhook_switch() {
  local label="$1" want="$2" rendered got=on
  shift 2
  printf '  webhook switch (%s): %s\n' "$want" "$label"
  if ! rendered="$("$HELM" template "$OPERATOR_RELEASE" "$OPERATOR_CHART" -n "$HELM_NAMESPACE" "$@")"; then
    echo "  FAILED: $label did not render" >&2
    FAIL=1
    return
  fi
  case "$(grep -A1 'name: ENABLE_WEBHOOKS' <<<"$rendered" || true)" in
    *'value: "false"'*) got=off ;;
  esac
  if [ "$got" != "$want" ]; then
    echo "  FAILED: $label rendered the webhook switch $got, want $want" >&2
    FAIL=1
  fi
  # A repeated env name fails helm's server-side apply outright.
  if [ "$(grep -c 'name: ENABLE_WEBHOOKS' <<<"$rendered" || true)" -gt 1 ]; then
    echo "  FAILED: $label rendered ENABLE_WEBHOOKS more than once" >&2
    FAIL=1
  fi
}

webhook_switch "defaults" on
webhook_switch "cert-manager off + webhook BYO cert" on \
  --set certmanager.enable=false \
  --set webhook.certSecretName=byo-webhook-tls \
  --set webhook.caBundle=TEVTVCBDQQ==
webhook_switch "webhook off" off --set webhook.enable=false
webhook_switch "cert-manager off + webhook off" off \
  --set certmanager.enable=false --set webhook.enable=false
webhook_switch "webhook off + extraEnv" off --set webhook.enable=false \
  --set 'extraEnv[0].name=FOO' --set 'extraEnv[0].value=bar'
webhook_switch "webhook off + ENABLE_WEBHOOKS already in extraEnv" off --set webhook.enable=false \
  --set 'extraEnv[0].name=ENABLE_WEBHOOKS' --set-string 'extraEnv[0].value=false'
webhook_switch "webhook off + blank extraEnv" off --set webhook.enable=false --set extraEnv=null

# Other extraEnv entries stay beside the switch.
printf '  webhook switch keeps extraEnv: webhook off + extraEnv\n'
if ! grep -q 'name: FOO' <<<"$("$HELM" template "$OPERATOR_RELEASE" "$OPERATOR_CHART" -n "$HELM_NAMESPACE" \
    --set webhook.enable=false --set 'extraEnv[0].name=FOO' --set 'extraEnv[0].value=bar')"; then
  echo "  FAILED: webhook off + extraEnv dropped the extraEnv entry" >&2
  FAIL=1
fi

# Negative case: with the webhook off, an extraEnv value that turns it back on
# must FAIL to render rather than ship a Deployment that crash-loops.
for value in true False 0 ""; do
  printf '  render (expect failure): webhook off + ENABLE_WEBHOOKS=%s\n' "$value"
  if "$HELM" template "$OPERATOR_RELEASE" "$OPERATOR_CHART" -n "$HELM_NAMESPACE" --set webhook.enable=false \
      --set 'extraEnv[0].name=ENABLE_WEBHOOKS' --set-string "extraEnv[0].value=$value" >/dev/null 2>&1; then
    echo "  FAILED: expected a render error for webhook off + ENABLE_WEBHOOKS=$value, but rendering succeeded" >&2
    FAIL=1
  fi
done

if [ "$FAIL" -ne 0 ]; then
  echo "helm render matrix: one or more cases failed" >&2
  exit 1
fi
echo "helm render matrix: all cases OK"
