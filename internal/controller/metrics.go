package controller

import (
	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

// Prometheus surface for the node reconciler (design §8.1, and
// docs/development/kubernetes-conventions.md). The guiding rule from the
// conventions doc: anyone reading an event, an annotation, and a metric for the
// same fact should see one vocabulary, not three. So the resize counter's
// `result` labels mirror the §6.4 outcome table and, where one exists, the
// event Reason for the same fact.
//
// Everything registers on controller-runtime's own registry so it is exposed on
// the manager's /metrics endpoint next to the built-in controller metrics; no
// separate HTTP server.

// metricNamespace prefixes every Headroom metric.
const metricNamespace = "headroom"

// nodeLabel is the shared label key for the node-scoped gauges.
const nodeLabel = "node"

// podLimitCores is labelled by namespace + pod so it joins directly against
// cAdvisor's container_cpu_cfs_throttled_periods_total (which carries
// {namespace, pod, container}) — the join the §8.1 "money graph" is built on.
const (
	podNamespaceLabel = "namespace"
	podNameLabel      = "pod"
)

// resize result label values on resizesTotal, one per §6.4 outcome.
const (
	resultApplied          = "applied"           // resize patch accepted (event: CPULimitAdjusted)
	resultDryRun           = "dry-run"           // would apply; no patch issued (dry-run mode, §9.3)
	resultInfeasible       = "infeasible"        // kubelet marked the resize Infeasible (event: ResizeInfeasible)
	resultQuotaDenied      = "quota-denied"      // ResourceQuota 403 (event: ResizeForbidden)
	resultLimitRangeDenied = "limitrange-denied" // LimitRange 403 the clamp could not prevent (event: ResizeLimitRangeDenied)
	resultForbidden        = "forbidden"         // any other 403, e.g. RBAC or an admission webhook (event: ResizeForbidden)
	resultConflict         = "conflict"          // stale generation; recompute next reconcile
	resultError            = "error"             // unexpected patch error
)

var (
	// nodeFactor is the proportional-policy factor F = 1 + slack/managedRequests
	// (design §5.1) — the single number that explains every managed limit on the
	// node. It is a raw policy input, exposed for debugging per the conventions.
	nodeFactor = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: metricNamespace,
		Name:      "node_factor",
		Help:      "Proportional-policy factor F = 1 + slack/managedRequests for the node.",
	}, []string{nodeLabel})

	// nodeSlackCores is the node's CPU slack in cores (allocatable minus what the
	// scheduler books for all pods, floored at 0) — the other raw policy input (§5.4).
	nodeSlackCores = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: metricNamespace,
		Name:      "node_slack_cores",
		Help:      "Node CPU slack in cores (allocatable minus what the scheduler books for all pods), floored at 0.",
	}, []string{nodeLabel})

	// nodeManagedPods is the count of pods Headroom set a target for in the node's
	// last reconcile: N in the policy, less any holding a share from backoff then.
	// A pod retried in that reconcile counts even if the retry is refused (§6.4).
	nodeManagedPods = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: metricNamespace,
		Name:      "node_managed_pods",
		Help:      "Number of Headroom-managed pods bound to the node.",
	}, []string{nodeLabel})

	// nodeResizesDeferred is the count of managed pods on the node whose kubelet
	// reports the CPU-limit resize as Deferred (PodResizePending, §6.4). A count
	// that stays above zero means the node has stopped converging.
	nodeResizesDeferred = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: metricNamespace,
		Name:      "node_resizes_deferred",
		Help:      "Number of Headroom-managed pods on the node whose kubelet has deferred a CPU-limit resize.",
	}, []string{nodeLabel})

	// nodeVPASkippedPods counts the pods on the node that only a VPA keeps Headroom
	// off (§6.3). It reads 0 whenever the controller sees no VPA, including while it
	// cannot list them, which headroom_vpa_api_state tells apart.
	nodeVPASkippedPods = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: metricNamespace,
		Name:      "node_vpa_skipped_pods",
		Help:      "Number of pods on the node left unmanaged because a VerticalPodAutoscaler can write their CPU limit.",
	}, []string{nodeLabel})

	// resizesTotal counts CPU-limit resize decisions by outcome. The applied and
	// dry-run series are the money counters (rate of writes / would-be writes);
	// the rest mirror the §6.4 refusal paths for alerting.
	resizesTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: metricNamespace,
		Name:      "resizes_total",
		Help:      "CPU-limit resize decisions by outcome (applied, dry-run, infeasible, quota-denied, limitrange-denied, forbidden, conflict, error).",
	}, []string{"result"})

	// reconcileDuration is the wall-clock latency of a single node reconcile.
	reconcileDuration = prometheus.NewHistogram(prometheus.HistogramOpts{
		Namespace: metricNamespace,
		Name:      "reconcile_duration_seconds",
		Help:      "Wall-clock duration of a node reconcile.",
		Buckets:   prometheus.DefBuckets,
	})

	// podLimitCores is the CPU-limit ceiling (in cores) Headroom targets for each
	// managed pod — the §8.1 "money graph" series. Correlated against
	// container_cpu_cfs_throttled_periods_total in dashboards/headroom.json to
	// answer "you were throttled because the node was 94% booked; here's who
	// booked it." The series is per-pod, so it needs lifecycle cleanup on pod
	// removal/ineligibility (see NodeReconciler.syncPodMetrics / forgetNode) or it
	// would leak a series per pod forever.
	podLimitCores = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: metricNamespace,
		Name:      "pod_limit_cores",
		Help:      "Headroom's target CPU-limit ceiling in cores for a managed pod.",
	}, []string{podNamespaceLabel, podNameLabel})

	// podsManaged is the cluster-wide count of Headroom-managed pods, aggregated
	// across every node (§8.1). node_managed_pods{node} is the per-node breakdown;
	// this is its sum, maintained centrally so a single scrape answers "how many
	// pods does Headroom manage right now."
	podsManaged = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: metricNamespace,
		Name:      "pods_managed",
		Help:      "Total number of Headroom-managed pods across all nodes.",
	})
)

func init() {
	metrics.Registry.MustRegister(nodeFactor, nodeSlackCores, nodeManagedPods, nodeResizesDeferred, nodeVPASkippedPods, resizesTotal, reconcileDuration, podLimitCores, podsManaged)
	// Pre-create the counter series so each exports 0 from process start, making
	// rate()-based alerts well-defined before the first resize ever happens.
	for _, r := range []string{resultApplied, resultDryRun, resultInfeasible, resultQuotaDenied, resultLimitRangeDenied, resultForbidden, resultConflict, resultError} {
		resizesTotal.WithLabelValues(r)
	}
}
