#!/usr/bin/env bash
# preflight-namespaces.sh — check namespaces about to be enrolled against the
# quota, LimitRange and VPA rules in docs/runbook.md#preflight.
#
#   scripts/preflight-namespaces.sh [--strict] [NAMESPACE...]
#
# With no NAMESPACE, checks every namespace labeled kube-headroom.dev/mode=managed.
#
#   ERROR  a ResourceQuota with a limits.cpu hard limit: Headroom's raises
#          consume it, and an over-budget raise fails admission with a 403.
#   WARN   a LimitRange CPU max, maxLimitRequestRatio or default: each changes
#          what Headroom can set, but none produces 403s on its own.
#   WARN   a VerticalPodAutoscaler that can write CPU limits: Headroom leaves its
#          pods unmanaged. Containers are not read, so a VPA with no "*" policy
#          is reported even if it names every container. Also warns when you may
#          not list VPAs in a namespace, whose VPA check is then skipped.
#
# Exit status: 0 clean (or warnings only), 1 at least one ERROR (or any WARN
# under --strict), 2 the check could not run (bad usage, kubectl failure).
# Needs kubectl and jq. Uses the current kubectl context; set KUBECONFIG/--context via the environment.
set -euo pipefail

for tool in kubectl jq; do
  command -v "${tool}" >/dev/null || { echo "${tool} not found on PATH" >&2; exit 2; }
done

strict=0
namespaces=()
for arg in "$@"; do
  case "${arg}" in
    --strict) strict=1 ;;
    -h|--help) sed -n '2,20p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'; exit 0 ;;
    -*) echo "unknown flag: ${arg}" >&2; exit 2 ;;
    *) namespaces+=("${arg}") ;;
  esac
done

if [[ ${#namespaces[@]} -eq 0 ]]; then
  ns_json="$(kubectl get namespaces -l kube-headroom.dev/mode=managed -o json)" || exit 2
  names="$(jq -r '.items[].metadata.name' <<<"${ns_json}")" || exit 2
  while IFS= read -r ns; do
    [[ -n "${ns}" ]] && namespaces+=("${ns}")
  done <<<"${names}"
  if [[ ${#namespaces[@]} -eq 0 ]]; then
    echo "no namespaces labeled kube-headroom.dev/mode=managed; pass namespaces to check" >&2
    exit 2
  fi
fi

# VPA is an optional CRD, and listing a kind the apiserver does not serve fails.
vpa_resources="$(kubectl api-resources --api-group=autoscaling.k8s.io -o name)" || exit 2
vpa_served=0
if grep -qx 'verticalpodautoscalers.autoscaling.k8s.io' <<<"${vpa_resources}"; then vpa_served=1; fi

errors=0
warnings=0

for ns in "${namespaces[@]}"; do
  # A list in a missing namespace is empty, which would read as a clean one.
  kubectl get namespace "${ns}" >/dev/null || exit 2
  quotas="$(kubectl get resourcequota -n "${ns}" -o json)" || exit 2
  ranges="$(kubectl get limitrange -n "${ns}" -o json)" || exit 2

  quota_errs="$(jq -r '.items[] | select(.spec.hard["limits.cpu"]) |
    "ResourceQuota \(.metadata.name) sets limits.cpu=\(.spec.hard["limits.cpu"]); drop it and quota requests.cpu instead (runbook#preflight)"' <<<"${quotas}")" || exit 2
  while IFS= read -r line; do
    [[ -n "${line}" ]] || continue
    echo "ERROR ${ns}: ${line}"
    errors=$((errors + 1))
  done <<<"${quota_errs}"

  range_warns="$(jq -r '.items[] | .metadata.name as $n | .spec.limits[]? | .type as $t |
    (if .max.cpu then "LimitRange \($n) (\($t)) caps CPU limits at max=\(.max.cpu); raises stop there (runbook#preflight)" else empty end),
    (if .maxLimitRequestRatio.cpu then "LimitRange \($n) (\($t)) caps limit/request at \(.maxLimitRequestRatio.cpu); raises stop there (runbook#preflight)" else empty end),
    (if .default.cpu then "LimitRange \($n) (\($t)) sets default.cpu=\(.default.cpu); it also fills defaultRequest and replaces the webhook birth limit (runbook#limitrange-default)" else empty end)' <<<"${ranges}")" || exit 2
  while IFS= read -r line; do
    [[ -n "${line}" ]] || continue
    echo "WARN  ${ns}: ${line}"
    warnings=$((warnings + 1))
  done <<<"${range_warns}"

  [[ ${vpa_served} -eq 1 ]] || continue
  # can-i prints "no" and exits 1 on a denial; any other failure surfaces below.
  can_list="$(kubectl auth can-i list verticalpodautoscalers.autoscaling.k8s.io -n "${ns}" 2>/dev/null)" || true
  if [[ "${can_list}" == no* ]]; then
    echo "WARN  ${ns}: not allowed to list VerticalPodAutoscalers, so they were not checked (runbook#preflight)"
    warnings=$((warnings + 1))
    continue
  fi
  vpas="$(kubectl get verticalpodautoscalers.autoscaling.k8s.io -n "${ns}" -o json)" || exit 2
  # The same defaulting as internal/eligibility/vpa.go.
  vpa_warns="$(jq -r 'def writes: .mode != "Off" and .controlledValues != "RequestsOnly"
      and (.controlledResources == null or (.controlledResources | index("cpu") != null));
    .items[] | select(.spec.updatePolicy.updateMode != "Off") |
    (.spec.resourcePolicy.containerPolicies // []) as $policies |
    select((any($policies[]; .containerName == "*") | not) or any($policies[]; writes)) |
    "VerticalPodAutoscaler \(.metadata.name) (\(.spec.targetRef.kind)/\(.spec.targetRef.name)) can write CPU limits, so Headroom leaves its pods unmanaged; set controlledValues: RequestsOnly (runbook#preflight)"' <<<"${vpas}")" || exit 2
  while IFS= read -r line; do
    [[ -n "${line}" ]] || continue
    echo "WARN  ${ns}: ${line}"
    warnings=$((warnings + 1))
  done <<<"${vpa_warns}"
done

echo "checked ${#namespaces[@]} namespace(s): ${errors} error(s), ${warnings} warning(s)"
if [[ ${errors} -gt 0 ]] || { [[ ${strict} -eq 1 ]] && [[ ${warnings} -gt 0 ]]; }; then
  exit 1
fi
