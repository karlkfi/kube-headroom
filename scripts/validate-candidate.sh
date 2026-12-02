#!/usr/bin/env bash
# Upgrade the published PREVIOUS release to a published candidate on a fresh
# kind cluster, check the upgrade, and write the readings to a file.
#
# Usage: validate-candidate.sh <version> <previous>
#   e.g. validate-candidate.sh v0.3.0-rc.1 v0.2.0
#
# Everything comes from ghcr: the charts from CHART_REGISTRY and the image the
# operator chart defaults to. Nothing is built locally. The cluster gets its own
# kubeconfig, so the current kubecontext is never read or changed, and it is
# deleted on exit unless KEEP_CLUSTER=true.
#
# Exits 0 only when every check passed. The readings file lists each check as
# PASS or FAIL beside the values it read.
set -euo pipefail

version=${1:?usage: validate-candidate.sh <version> <previous>}
previous=${2:?usage: validate-candidate.sh <version> <previous>}

KIND=${KIND:-kind}
KUBECTL=${KUBECTL:-kubectl}
HELM=${HELM:-helm}
KIND_CLUSTER=${KIND_CLUSTER:-kube-headroom-validate-candidate}
KIND_NODE_IMAGE=${KIND_NODE_IMAGE:?KIND_NODE_IMAGE must name a kindest/node image}
KIND_CONFIG=${KIND_CONFIG:-test/e2e/kind-config.yaml}
# Same version the e2e suite installs (test/utils/utils.go).
CERT_MANAGER_VERSION=${CERT_MANAGER_VERSION:-v1.20.2}
CHART_REGISTRY=${CHART_REGISTRY:-oci://ghcr.io/karlkfi/charts}
OPERATOR_NAMESPACE=${OPERATOR_NAMESPACE:-kube-headroom-system}
OUT=${OUT:-tmp/validate-candidate-${version}.txt}
KEEP_CLUSTER=${KEEP_CLUSTER:-false}

semver='^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?$'
for tag in "$version" "$previous"; do
  if [[ ! $tag =~ $semver ]]; then
    echo "validate-candidate: $tag is not vX.Y.Z or a pre-release of one." >&2
    exit 2
  fi
done

crds_chart=$CHART_REGISTRY/kube-headroom-crds
operator_chart=$CHART_REGISTRY/kube-headroom
deploy=kube-headroom-controller-manager
workload_ns=headroom-validate
lease=605152a6.dev
failures=0

mkdir -p "$(dirname "$OUT")"
: >"$OUT"

log() { echo "validate-candidate: $*" >&2; }
reading() { echo "$*" | tee -a "$OUT"; }
check() {
  local name=$1 ok=$2 detail=${3:-}
  if [[ $ok == true ]]; then
    reading "PASS  $name${detail:+  ($detail)}"
  else
    reading "FAIL  $name${detail:+  ($detail)}"
    failures=$((failures + 1))
  fi
}
die() {
  check "$1" false "${2:-}"
  reading "RESULT  FAIL ($failures check(s) failed; stopped at: $1)"
  exit 1
}

# Fail before creating anything when a chart version is not published.
for tag in "$previous" "$version"; do
  for chart in "$crds_chart" "$operator_chart"; do
    if ! "$HELM" show chart "$chart" --version "${tag#v}" >/dev/null 2>&1; then
      die "chart published: ${chart##*/} ${tag#v}" "helm show chart failed"
    fi
  done
done

if "$KIND" get clusters 2>/dev/null | grep -qx "$KIND_CLUSTER"; then
  log "kind cluster $KIND_CLUSTER already exists; delete it or set KIND_CLUSTER."
  exit 2
fi

workdir=$(mktemp -d)
export KUBECONFIG=$workdir/kubeconfig
cleanup() {
  local rc=$?
  # errexit can stop the script inside a function, where an ERR trap does not
  # run, so the EXIT trap is what records that the run did not finish.
  if [[ $rc -ne 0 ]] && ! grep -q '^RESULT' "$OUT"; then
    reading "RESULT  FAIL (exit $rc before every check ran; see the log above)"
  fi
  if [[ $KEEP_CLUSTER == true ]]; then
    log "keeping cluster $KIND_CLUSTER; kubeconfig at $KUBECONFIG"
    return
  fi
  "$KIND" delete cluster --name "$KIND_CLUSTER" --kubeconfig "$KUBECONFIG" >/dev/null 2>&1 || true
  rm -rf "$workdir"
}
trap cleanup EXIT

reading "kube-headroom candidate validation: $previous -> $version"
reading "date        $(date -u +%Y-%m-%dT%H:%M:%SZ)"
reading "node image  $KIND_NODE_IMAGE"
reading "kind        $("$KIND" version)"
reading "helm        $("$HELM" version --short)"
reading "cert-mgr    $CERT_MANAGER_VERSION"
reading "cluster     $KIND_CLUSTER"

log "creating kind cluster $KIND_CLUSTER"
"$KIND" create cluster --name "$KIND_CLUSTER" --image "$KIND_NODE_IMAGE" \
  --config "$KIND_CONFIG" --kubeconfig "$KUBECONFIG" --wait 120s >&2
reading "server      $("$KUBECTL" version -o json | jq -r .serverVersion.gitVersion)"

log "installing cert-manager $CERT_MANAGER_VERSION"
"$KUBECTL" apply -f "https://github.com/cert-manager/cert-manager/releases/download/$CERT_MANAGER_VERSION/cert-manager.yaml" >/dev/null
"$KUBECTL" -n cert-manager wait deployment --all --for=condition=Available --timeout=5m >&2

# install_charts <tag>: the CRD chart, then the operator chart, at <tag>.
# Callers test its status, which turns errexit off inside it, hence the &&.
install_charts() {
  local v=${1#v}
  "$HELM" upgrade --install kube-headroom-crds "$crds_chart" --version "$v" \
    --namespace default --wait >&2 &&
    "$HELM" upgrade --install kube-headroom "$operator_chart" --version "$v" \
      --namespace "$OPERATOR_NAMESPACE" --create-namespace --wait --timeout 5m >&2
}

# crd_versions: the stored version, then status.storedVersions.
crd_versions() {
  "$KUBECTL" get crd headroomconfigs.kube-headroom.dev \
    -o jsonpath='{.spec.versions[?(@.storage==true)].name} {.status.storedVersions}'
}

# manager_rolled_out <tag> <label>: the deployment finished rolling out, and
# every manager pod runs <tag>'s image.
manager_rolled_out() {
  local want=ghcr.io/karlkfi/kube-headroom:${1#v} label=$2 pods images ids
  if ! "$KUBECTL" -n "$OPERATOR_NAMESPACE" rollout status "deploy/$deploy" --timeout=5m >&2; then
    check "$label: manager rolled out" false "rollout status timed out"
    return
  fi
  pods=$("$KUBECTL" -n "$OPERATOR_NAMESPACE" get pods -l control-plane=controller-manager -o json |
    jq '[.items[] | select(.metadata.deletionTimestamp == null)]')
  images=$(jq -r '.[].spec.containers[] | select(.name == "manager") | .image' <<<"$pods" | sort -u)
  ids=$(jq -r '.[].status.containerStatuses[] | select(.name == "manager") | .imageID' <<<"$pods" | sort -u)
  check "$label: manager rolled out on $want" "$([[ $images == "$want" ]] && echo true || echo false)" \
    "images: $(tr '\n' ' ' <<<"$images"); imageID: $(tr '\n' ' ' <<<"$ids")"
}

# leader_log_errors <label>: the leader's log has no "Reconciler error" lines.
leader_log_errors() {
  local label=$1 holder pod logs n
  holder=$("$KUBECTL" -n "$OPERATOR_NAMESPACE" get lease "$lease" -o jsonpath='{.spec.holderIdentity}' 2>/dev/null || true)
  pod=${holder%%_*}
  if [[ -z $pod ]] || ! logs=$("$KUBECTL" -n "$OPERATOR_NAMESPACE" logs "$pod" -c manager 2>&1); then
    check "$label: no Reconciler error in leader log" false "cannot read the log of lease holder '$holder'"
    return
  fi
  n=$(grep -c 'Reconciler error' <<<"$logs" || true)
  check "$label: no Reconciler error in leader log" "$([[ $n == 0 ]] && echo true || echo false)" \
    "leader $pod, $n line(s)"
}

# config_intact <label>: HeadroomConfig "cluster" is the object created before
# the upgrade, with the spec fields this script set.
config_intact() {
  local label=$1 got
  got=$("$KUBECTL" get headroomconfigs.kube-headroom.dev cluster \
    -o jsonpath='{.metadata.uid} {.spec.policy} {.spec.dryRun} {.spec.namespaceSelector.matchLabels}' 2>&1 || true)
  check "$label: HeadroomConfig intact" "$([[ $got == "$config_before" ]] && echo true || echo false)" "$got"
}

# limits_set <label>: recreate the workload pods so the running manager handles
# them from birth, then wait for every one to carry a CPU limit and the
# controller's status annotation.
limits_set() {
  local label=$1 deadline pods ready
  "$KUBECTL" -n "$workload_ns" rollout restart deploy/workload >&2
  "$KUBECTL" -n "$workload_ns" rollout status deploy/workload --timeout=3m >&2
  deadline=$((SECONDS + 120))
  while :; do
    # Pods of the old ReplicaSet can still be terminating, carrying limits the
    # previous manager set, so count only pods not being deleted.
    pods=$("$KUBECTL" -n "$workload_ns" get pods -l app=workload -o json | jq -r '
      .items[] | select(.metadata.deletionTimestamp == null and .status.phase == "Running")
      | "\(.metadata.name)=\(.spec.containers[0].resources.limits.cpu // "")"
        + " \(.metadata.annotations["kube-headroom.dev/status"] // "" | length > 0)"')
    ready=$(awk '$1 !~ /=$/ && $2 == "true" {n++} END {print n+0}' <<<"$pods")
    if [[ $ready -ge 3 ]] || [[ $SECONDS -ge $deadline ]]; then break; fi
    sleep 5
  done
  check "$label: limits set on workload pods" "$([[ $ready -ge 3 ]] && echo true || echo false)" \
    "$ready of 3 with a CPU limit and a status annotation; $(cut -d' ' -f1 <<<"$pods" | tr '\n' ' ')"
}

log "installing $previous"
install_charts "$previous" || die "install $previous" "helm install failed"
manager_rolled_out "$previous" "$previous installed"
crds=$(crd_versions) || die "$previous CRD installed" "cannot read the HeadroomConfig CRD"
reading "crds        $previous stores, storedVersions: $crds"

# Write the config in the version the PREVIOUS CRD stores, as an install of it would.
stored=${crds%% *}
"$KUBECTL" apply -f - >&2 <<EOF
apiVersion: kube-headroom.dev/$stored
kind: HeadroomConfig
metadata:
  name: cluster
spec:
  policy: Proportional
  dryRun: false
  namespaceSelector:
    matchLabels:
      kube-headroom.dev/mode: managed
  webhook:
    enabled: true
---
apiVersion: v1
kind: Namespace
metadata:
  name: $workload_ns
  labels:
    kube-headroom.dev/mode: managed
EOF
"$KUBECTL" -n "$workload_ns" apply -f - >&2 <<'EOF'
apiVersion: apps/v1
kind: Deployment
metadata:
  name: workload
spec:
  replicas: 3
  selector:
    matchLabels:
      app: workload
  template:
    metadata:
      labels:
        app: workload
    spec:
      containers:
        - name: pause
          image: registry.k8s.io/pause:3.10
          resources:
            requests:
              cpu: 100m
              memory: 16Mi
EOF
config_before=$("$KUBECTL" get headroomconfigs.kube-headroom.dev cluster \
  -o jsonpath='{.metadata.uid} {.spec.policy} {.spec.dryRun} {.spec.namespaceSelector.matchLabels}')
limits_set "$previous"

log "upgrading to $version"
if install_charts "$version"; then
  check "helm upgrade to $version" true
else
  die "helm upgrade to $version" "helm upgrade failed"
fi
crds=$(crd_versions) || die "$version CRD installed" "cannot read the HeadroomConfig CRD"
reading "crds        $version stores, storedVersions: $crds"
manager_rolled_out "$version" "$version"
config_intact "$version"
limits_set "$version"
sleep 30
leader_log_errors "$version"

# Roll back the operator only. Once the candidate's CRD changes the storage
# version, status.storedVersions lists the new one, and the apiserver refuses an
# older CRD that omits a listed version.
log "rolling back the operator to $previous"
if "$HELM" rollback kube-headroom --namespace "$OPERATOR_NAMESPACE" --wait --timeout 5m >&2; then
  check "helm rollback operator to $previous" true
else
  check "helm rollback operator to $previous" false "helm rollback failed"
fi
manager_rolled_out "$previous" "rollback"
config_intact "rollback"

log "upgrading to $version again"
if "$HELM" upgrade kube-headroom "$operator_chart" --version "${version#v}" \
  --namespace "$OPERATOR_NAMESPACE" --wait --timeout 5m >&2; then
  check "second helm upgrade to $version" true
else
  check "second helm upgrade to $version" false "helm upgrade failed"
fi
manager_rolled_out "$version" "second upgrade"
config_intact "second upgrade"
limits_set "second upgrade"
sleep 30
leader_log_errors "second upgrade"

if [[ $failures -eq 0 ]]; then
  reading "RESULT  PASS"
else
  reading "RESULT  FAIL ($failures check(s) failed)"
  exit 1
fi
