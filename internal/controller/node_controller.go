package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	kubeheadroomv1alpha1 "github.com/karlkfi/kube-headroom/api/v1alpha1"
	"github.com/karlkfi/kube-headroom/internal/eligibility"
	"github.com/karlkfi/kube-headroom/internal/policy"
	"github.com/karlkfi/kube-headroom/internal/vpa"
)

const (
	// podNodeNameIndex is the field-index key the reconciler lists pods by so it
	// can find every pod bound to a node without a full-cache scan.
	podNodeNameIndex = "spec.nodeName"

	// defaultFieldManager is the stable SSA field owner for the CPU-limit leaf
	// (§6.2, §9.4.1). Force=true wrests limits.cpu from the pod's creator once and
	// then holds it without churn (spike Q2d).
	defaultFieldManager = "headroom"

	// defaultDebouncePeriod collapses a burst of scheduling events on one node
	// into a single recompute (§6.2). Used when HeadroomConfig is absent.
	defaultDebouncePeriod = 2 * time.Second

	// DefaultBackoffPeriod is how long a pod is skipped after a resize is refused
	// (admission 403 or kubelet Infeasible) before Headroom retries it (§6.4).
	DefaultBackoffPeriod = 60 * time.Second
)

// NodeReconciler recomputes and applies managed CPU limits for every pod bound
// to a node, the node being the unit of reconciliation (§6.2). It is the wiring
// around the pure policy core in internal/policy.
type NodeReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// Recorder emits CPULimitAdjusted / ResizeInfeasible / ResizeForbidden /
	// ResizeLimitRangeDenied events on managed pods (§8.1) via the events/v1 API.
	// A nil Recorder is tolerated (events are skipped).
	Recorder events.EventRecorder

	// FieldManager is the SSA owner for limits.cpu (defaults to "headroom").
	FieldManager string
	// DebouncePeriod, when set, forces the enqueue debounce and overrides the
	// spec.debouncePeriod resolved from the live config. Left zero in production
	// (the config drives the debounce); tests set it for deterministic timing.
	DebouncePeriod time.Duration
	// BackoffPeriod is the ineligibility window after a refused resize, set by the
	// manager's --backoff-period flag. Zero means DefaultBackoffPeriod.
	BackoffPeriod time.Duration
	// VPAs lists the VerticalPodAutoscalers that can disqualify a pod (§6.3). A nil
	// Poller sees none.
	VPAs *vpa.Poller

	// dynamicDebounce caches spec.debouncePeriod (nanoseconds) as of the last
	// reconcile so the event handler — which runs outside Reconcile and has no
	// config in hand — enqueues node keys with the configured delay (§6.2).
	dynamicDebounce atomic.Int64

	mu       sync.Mutex
	limiters map[string]*rate.Limiter // node name -> per-node patch token bucket
	backoff  sync.Map                 // pod key (ns/name) -> time.Time expiry

	// vpaSkipped remembers which pods have had their VPAManagesLimit event, so a
	// skipped pod warns once rather than on every reconcile. pod UID -> VPA name.
	vpaSkipped sync.Map

	// podSeries tracks, per node, the managed pods currently exporting a
	// podLimitCores series, so a pod that leaves a node or becomes ineligible has
	// its series deleted (the pod-labelled analogue of forgetNode's node-series
	// cleanup). Its per-node sizes also feed the cluster-wide podsManaged gauge.
	// Guarded by mu. node name -> pod key (ns/name) -> label values.
	podSeries map[string]map[string]podSeriesRef

	// now is overridable in tests; defaults to time.Now.
	now func() time.Time

	// randFloat draws the enqueue jitter in [0,1); overridable in tests for
	// deterministic timing. Defaults to math/rand/v2.Float64 (auto-seeded,
	// concurrency-safe).
	randFloat func() float64
}

// resolvedConfig is HeadroomConfig reduced to what a reconcile needs: the pure
// policy knobs plus the operational toggles the reconciler itself acts on.
type resolvedConfig struct {
	policy         policy.Config
	spec           kubeheadroomv1alpha1.HeadroomConfigSpec
	dryRun         bool
	perNodePPS     float64
	debouncePeriod time.Duration
}

// podSeriesRef holds the label values of a podLimitCores series so it can be
// deleted without re-fetching the pod (which may be gone by cleanup time).
type podSeriesRef struct {
	namespace string
	name      string
}

// The RBAC this reconciler needs (pods, pods/resize, nodes, namespaces, limitranges, VPAs) is
// declared once on HeadroomConfigReconciler; see headroomconfig_controller.go.

// Reconcile recomputes every managed pod's CPU limit for one node and applies
// the decisions the policy says to apply (§6.2 step 4). The request name is a
// node name; the request namespace is always empty.
func (r *NodeReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	// Measure wall-clock reconcile latency (§8.1). Real time, not the injectable
	// clock (which tests freeze for backoff/timestamp determinism).
	start := time.Now()
	defer func() { reconcileDuration.Observe(time.Since(start).Seconds()) }()

	// Before the first VPA list has finished, a pod under a limit-managing VPA looks
	// like any other.
	if !r.VPAs.Synced() {
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}

	cfg, err := r.loadConfig(ctx)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("load config: %w", err)
	}
	// Publish the resolved debounce so subsequent watch events enqueue with the
	// configured delay rather than the hardcoded default (§6.2).
	r.setDebounce(cfg.debouncePeriod)

	var node corev1.Node
	if err := r.Get(ctx, types.NamespacedName{Name: req.Name}, &node); err != nil {
		if apierrors.IsNotFound(err) {
			r.forgetNode(req.Name) // node gone: drop its limiter state (§6.2 step 2)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("get node %s: %w", req.Name, err)
	}
	allocatableMilli := node.Status.Allocatable.Cpu().MilliValue()

	// Windows / static-CPU-manager / NUMA-pinned nodes forbid in-place resize
	// (§6.3): recompute slack for observability but manage none of their pods.
	nodeManaged := eligibility.NodeManageable(&node, &cfg.spec)
	if !nodeManaged {
		log.V(1).Info("node excluded from management; pods contribute slack only", "node", req.Name)
	}

	var podList corev1.PodList
	if err := r.List(ctx, &podList, client.MatchingFields{podNodeNameIndex: req.Name}); err != nil {
		return ctrl.Result{}, fmt.Errorf("list pods on node %s: %w", req.Name, err)
	}

	judgedAt := r.clock() // before any pod's backoff verdict, so a window ending mid-pass still requeues
	inputs, byKey, vpaSkips, err := r.buildInputs(ctx, cfg, podList.Items, nodeManaged)
	if err != nil {
		return ctrl.Result{}, err
	}

	stats, decisions := policy.Compute(allocatableMilli, inputs, cfg.policy)
	log.V(1).Info("computed node targets", "node", req.Name,
		"allocatableMilli", stats.AllocatableMilli, "slackMilli", stats.SlackMilli,
		"factor", stats.Factor, "managedPods", stats.ManagedPods, "decisions", len(decisions))

	// Node-level policy inputs as gauges — computed even for an unmanaged node,
	// so slack/factor are observable everywhere (§8.1).
	nodeFactor.WithLabelValues(req.Name).Set(stats.Factor)
	nodeSlackCores.WithLabelValues(req.Name).Set(float64(stats.SlackMilli) / 1000.0)
	nodeManagedPods.WithLabelValues(req.Name).Set(float64(len(decisions)))
	nodeResizesDeferred.WithLabelValues(req.Name).Set(float64(countDeferred(inputs, byKey)))
	nodeVPASkippedPods.WithLabelValues(req.Name).Set(float64(vpaSkips))
	r.clearUnmanagedStatus(ctx, inputs, byKey)

	// Per-pod target-limit gauges — the §8.1 money-graph series. Set for every
	// managed pod's computed target (the ceiling Headroom would/does enforce),
	// independent of whether this pass applies it: the value is meaningful in
	// dry-run and even when a later rate-limit break skips the actual patch.
	// syncPodMetrics then deletes series for pods no longer managed on this node.
	current := make(map[string]podSeriesRef, len(decisions))
	for _, d := range decisions {
		pod := byKey[d.Key]
		if pod == nil {
			continue
		}
		podLimitCores.WithLabelValues(pod.Namespace, pod.Name).Set(float64(d.TargetLimitMilli) / 1000.0)
		current[d.Key] = podSeriesRef{namespace: pod.Namespace, name: pod.Name}
	}
	r.syncPodMetrics(req.Name, current)

	nodePods := len(inputs)
	limiter := r.limiterFor(req.Name, cfg.perNodePPS)
	rateLimited := false
	var resizeErrs []error
	for _, d := range decisions {
		pod := byKey[d.Key]
		if pod == nil {
			continue
		}

		// Every managed pod carries a status annotation explaining its current
		// ceiling, refreshed on change in dry-run and live alike (§8.1, §9.3).
		// Metadata only — not a resize — so it is exempt from the dry-run patch ban.
		status := buildPodStatus(stats, nodePods, d.TargetLimitMilli, cfg.dryRun)
		if err := r.writePodStatus(ctx, pod, status); err != nil {
			log.V(1).Info("status annotation write failed", "pod", d.Key, "err", err.Error())
		}

		if !d.Apply {
			continue
		}

		currentMilli := eligibility.PodCurrentLimitMilli(eligibility.ResizableContainers(pod))
		if cfg.dryRun {
			// Dry-run meters and annotates what would change but issues no patch
			// (§9.3): the default, safe adoption path.
			resizesTotal.WithLabelValues(resultDryRun).Inc()
			log.Info("dry-run: would resize", "pod", d.Key,
				"currentMilli", currentMilli, "targetMilli", d.TargetLimitMilli, "reason", d.Reason)
			r.recordEvent(pod, corev1.EventTypeNormal, reasonCPULimitAdjusted,
				adjustMessage(currentMilli, d.TargetLimitMilli, stats, true))
			continue
		}
		// Per-node token bucket bounds write pressure (§6.2 step 4c, §7). When the
		// bucket is empty, apply the rest on a follow-up reconcile rather than block.
		if !limiter.Allow() {
			rateLimited = true
			break
		}
		if err := r.applyResize(ctx, pod, d.TargetLimitMilli); err != nil {
			if res, handled := r.classifyResizeError(ctx, pod, d.Key, err); handled {
				rateLimited = rateLimited || res
				continue
			}
			// One pod's failure must not strand the rest of the node; returning the
			// errors after the loop still requeues the node with backoff.
			resizesTotal.WithLabelValues(resultError).Inc()
			resizeErrs = append(resizeErrs, fmt.Errorf("resize %s: %w", d.Key, err))
			continue
		}
		resizesTotal.WithLabelValues(resultApplied).Inc()
		r.recordEvent(pod, corev1.EventTypeNormal, reasonCPULimitAdjusted,
			adjustMessage(currentMilli, d.TargetLimitMilli, stats, false))
	}

	if err := errors.Join(resizeErrs...); err != nil {
		return ctrl.Result{}, err
	}
	if rateLimited {
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	return ctrl.Result{RequeueAfter: r.backoffRequeue(byKey, judgedAt)}, nil
}

// buildInputs turns the pods on a node into policy inputs. Every non-terminal
// pod contributes to slack (§5.4); only eligible, namespace-enrolled, non-backed
// -off pods are marked Managed and thus receive a limit. A backed-off pod holds
// its share instead, so its neighbors' targets do not depend on which windows are
// open (§6.4). It returns the inputs, a key→pod map so decisions can be applied
// without re-fetching, and how many pods only a VPA kept out.
func (r *NodeReconciler) buildInputs(ctx context.Context, cfg *resolvedConfig, pods []corev1.Pod, nodeManaged bool) ([]policy.PodInput, map[string]*corev1.Pod, int, error) {
	nsManaged := map[string]bool{}
	nsLimitRanges := map[string][]corev1.LimitRange{}
	inputs := make([]policy.PodInput, 0, len(pods))
	byKey := make(map[string]*corev1.Pod, len(pods))
	vpaSkips := 0

	for i := range pods {
		pod := &pods[i]
		if eligibility.PodTerminal(pod) {
			continue // terminal pods hold no CPU; they neither book slack nor get managed
		}
		rcs := eligibility.ResizableContainers(pod)

		managed, holdsShare := false, false
		if nodeManaged && eligibility.Eligible(pod, rcs) && !eligibility.OwnerExcluded(pod, cfg.spec.ExcludedOwners) {
			backedOff := r.inBackoff(pod)
			ok, cached := nsManaged[pod.Namespace]
			if !cached {
				var ns corev1.Namespace
				if err := r.Get(ctx, types.NamespacedName{Name: pod.Namespace}, &ns); err != nil {
					if !apierrors.IsNotFound(err) {
						return nil, nil, 0, fmt.Errorf("get namespace %s: %w", pod.Namespace, err)
					}
					ok = false
				} else {
					ok = eligibility.NamespaceManaged(&ns, &cfg.spec)
				}
				nsManaged[pod.Namespace] = ok
			}
			if ok {
				// Decided here so a pod Headroom would otherwise leave alone gets no
				// warning. It leaves the distribution basis but still books slack, and
				// keeps whatever limit it has (§6.3).
				vpaName := eligibility.LimitManagingVPA(pod, rcs, r.VPAs.ForNamespace(pod.Namespace))
				r.noteVPASkip(pod, vpaName)
				if vpaName != "" {
					vpaSkips++
					ok = false
				}
			}
			managed, holdsShare = ok && !backedOff, ok && backedOff
		}

		// A managed pod whose kubelet already refused the last resize should back
		// off rather than be re-patched (§6.4). Detecting the Infeasible condition
		// from the pod's own status — not from a synchronous patch failure — arms
		// the window on a steady reconcile and, crucially, reconstructs backoff
		// after a restart/rollout/leader-failover that lost the in-memory map
		// (Q37): on the pod's first reconcile post-startup it re-enters backoff
		// from its observable status instead of being retried immediately.
		// Excluding it from this pass (managed = false, holding its share)
		// means no duplicate failing patch — and no spurious CPULimitAdjusted event
		// or result=applied count — is issued before the window takes hold. The
		// branch is reached only when the pod is not already backed off, so the
		// warning event and result=infeasible counter fire once per window, not per
		// reconcile — a sustained count is the alerting signal (§6.4). The
		// admission 403 refusals are not re-derivable from pod status, so after a
		// restart they re-fail once before backing off (classifyResizeError); that
		// residual is accepted.
		if managed && podResizeInfeasible(pod) {
			resizesTotal.WithLabelValues(resultInfeasible).Inc()
			r.recordEvent(pod, corev1.EventTypeWarning, reasonResizeInfeasible,
				fmt.Sprintf("kubelet reports the CPU-limit resize is infeasible; backing off %s", r.backoffPeriod()))
			r.setBackoff(pod)
			managed, holdsShare = false, true
		}

		input := buildPodInput(pod, rcs, managed)
		input.HoldsShare = holdsShare
		if managed {
			lrs, cached := nsLimitRanges[pod.Namespace]
			if !cached {
				var list corev1.LimitRangeList
				if err := r.List(ctx, &list, client.InNamespace(pod.Namespace)); err != nil {
					return nil, nil, 0, fmt.Errorf("list limitranges in %s: %w", pod.Namespace, err)
				}
				lrs = list.Items
				nsLimitRanges[pod.Namespace] = lrs
			}
			input.LimitRangeCap = eligibility.LimitRangeCapMilli(pod, rcs, lrs)
		}
		inputs = append(inputs, input)
		byKey[pod.Namespace+"/"+pod.Name] = pod
	}
	return inputs, byKey, vpaSkips, nil
}

// noteVPASkip warns once per pod and VPA that a VPA keeps Headroom off the pod, and
// forgets a pod it no longer applies to, so a later VPA warns afresh.
func (r *NodeReconciler) noteVPASkip(pod *corev1.Pod, vpaName string) {
	if vpaName == "" {
		r.vpaSkipped.Delete(pod.UID)
		return
	}
	if previous, seen := r.vpaSkipped.Swap(pod.UID, vpaName); seen && previous == vpaName {
		return
	}
	r.recordEvent(pod, corev1.EventTypeWarning, reasonVPAManagesLimit, fmt.Sprintf(
		"VerticalPodAutoscaler %s can write this pod's CPU limit, so Headroom will not manage the pod; "+
			"set controlledValues: RequestsOnly on it to use both", vpaName))
}

// applyResize patches only limits.cpu of the pod's resizable containers via the
// resize subresource with server-side apply (§9.4.1). The pod target is split
// pro-rata across containers so their limits sum to the target.
func (r *NodeReconciler) applyResize(ctx context.Context, pod *corev1.Pod, targetMilli int64) error {
	rcs := eligibility.ResizableContainers(pod)
	perContainer := eligibility.SplitLimit(targetMilli, rcs)
	if len(perContainer) == 0 {
		return nil
	}

	// A native sidecar lives under initContainers; the apiserver reads one listed
	// under containers as an added container and refuses the patch.
	spec := map[string]any{}
	for _, c := range rcs {
		m, ok := perContainer[c.Name]
		if !ok {
			continue
		}
		field := "containers"
		if slices.ContainsFunc(pod.Spec.InitContainers, func(i corev1.Container) bool { return i.Name == c.Name }) {
			field = "initContainers"
		}
		list, _ := spec[field].([]any)
		spec[field] = append(list, map[string]any{
			"name": c.Name,
			"resources": map[string]any{
				"limits": map[string]any{
					"cpu": resource.NewMilliQuantity(m, resource.DecimalSI).String(),
				},
			},
		})
	}

	obj := map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]any{
			"name":      pod.Name,
			"namespace": pod.Namespace,
		},
		"spec": spec,
	}
	data, err := json.Marshal(obj)
	if err != nil {
		return fmt.Errorf("marshal apply body: %w", err)
	}

	u := &unstructured.Unstructured{Object: obj}
	return r.SubResource("resize").Patch(ctx, u, client.RawPatch(types.ApplyPatchType, data),
		client.FieldOwner(r.fieldManager()), client.ForceOwnership)
}

// classifyResizeError maps a resize patch error to the §6.4 outcome table,
// metering each outcome and emitting a warning event for the refusals an
// operator should see. It returns (rateLimited, handled): handled=false means
// the error should bubble up and requeue the node with backoff.
func (r *NodeReconciler) classifyResizeError(ctx context.Context, pod *corev1.Pod, key string, err error) (bool, bool) {
	log := logf.FromContext(ctx)
	switch {
	case apierrors.IsNotFound(err):
		return false, true // pod vanished mid-reconcile; nothing to do
	case apierrors.IsConflict(err):
		// Stale generation: the next reconcile recomputes from current state.
		resizesTotal.WithLabelValues(resultConflict).Inc()
		log.V(1).Info("resize conflict, will requeue", "pod", key)
		return true, true
	case apierrors.IsForbidden(err):
		// Treat any 403 like Infeasible — back off (spike Q2c) — but name who refused.
		result, reason, refusedBy := forbiddenOutcome(err.Error())
		resizesTotal.WithLabelValues(result).Inc()
		log.Info("resize refused; backing off", "pod", key, "refusedBy", refusedBy, "err", err.Error())
		r.recordEvent(pod, corev1.EventTypeWarning, reason,
			fmt.Sprintf("CPU-limit resize refused by %s; backing off %s: %s", refusedBy, r.backoffPeriod(), err.Error()))
		r.setBackoffKey(key)
		return false, true
	default:
		return false, false
	}
}

// forbiddenOutcome names who refused a resize. A 403 carries that only in its
// message, so this reads the wording of the apiserver's LimitRanger and
// ResourceQuota plugins, which envtest pins (node_controller_limitrange_test.go).
// LimitRanger runs first, so a pod breaking both rules reads as a LimitRange refusal.
func forbiddenOutcome(msg string) (result, reason, refusedBy string) {
	has := func(wording ...string) bool {
		return slices.ContainsFunc(wording, func(w string) bool { return strings.Contains(msg, w) })
	}
	switch {
	case has(" usage per ", " max limit to request ratio per ", "error enforcing limit ranges"):
		return resultLimitRangeDenied, reasonResizeLimitRange, "a LimitRange"
	case has("exceeded quota", "failed quota", "status unknown for quota", "insufficient quota", "quota usage is negative"):
		return resultQuotaDenied, reasonResizeForbidden, "a ResourceQuota"
	default:
		return resultForbidden, reasonResizeForbidden, "the apiserver"
	}
}

// loadConfig reads the HeadroomConfig singleton and reduces it to a
// resolvedConfig. When the config is absent, Headroom runs with documented
// defaults in dry-run (safe, observable) mode (§9.3).
func (r *NodeReconciler) loadConfig(ctx context.Context) (*resolvedConfig, error) {
	var hc kubeheadroomv1alpha1.HeadroomConfig
	err := r.Get(ctx, types.NamespacedName{Name: kubeheadroomv1alpha1.SingletonName}, &hc)
	if apierrors.IsNotFound(err) {
		return &resolvedConfig{
			policy:         policy.DefaultConfig(),
			dryRun:         true,
			perNodePPS:     10,
			debouncePeriod: r.debouncePeriod(),
		}, nil
	}
	if err != nil {
		return nil, err
	}
	return resolveConfig(&hc, r.debouncePeriod()), nil
}

// resolveConfig converts a HeadroomConfig into a resolvedConfig. CRD defaults are
// applied by the apiserver, so zero values here mean "explicitly set to zero".
func resolveConfig(hc *kubeheadroomv1alpha1.HeadroomConfig, fallbackDebounce time.Duration) *resolvedConfig {
	s := hc.Spec
	cfg := policy.Config{
		MinBurstFloorMilli: s.MinBurstFloor.MilliValue(),
		MaxMultiplier:      s.MaxMultiplier.AsApproximateFloat64(),
		DeadbandGrow:       float64(s.Deadband.GrowPercent) / 100.0,
		DeadbandShrink:     float64(s.Deadband.ShrinkPercent) / 100.0,
		QuantumMilli:       s.Quantum.MilliValue(),
	}
	dryRun := true
	if s.DryRun != nil {
		dryRun = *s.DryRun
	}
	perNodePPS := float64(s.RateLimits.PerNodePatchesPerSecond)
	if perNodePPS <= 0 {
		perNodePPS = 10
	}
	debounce := s.DebouncePeriod.Duration
	if debounce <= 0 {
		debounce = fallbackDebounce
	}
	return &resolvedConfig{policy: cfg, spec: s, dryRun: dryRun, perNodePPS: perNodePPS, debouncePeriod: debounce}
}

// --- per-node rate limiting -------------------------------------------------

func (r *NodeReconciler) limiterFor(node string, pps float64) *rate.Limiter {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.limiters == nil {
		r.limiters = map[string]*rate.Limiter{}
	}
	lim, ok := r.limiters[node]
	if !ok {
		// Burst == steady rate: absorb a rollout wave up to one second of budget.
		lim = rate.NewLimiter(rate.Limit(pps), int(pps))
		r.limiters[node] = lim
	} else if lim.Limit() != rate.Limit(pps) {
		lim.SetLimit(rate.Limit(pps))
		lim.SetBurst(int(pps))
	}
	return lim
}

func (r *NodeReconciler) forgetNode(node string) {
	r.mu.Lock()
	delete(r.limiters, node)
	// Drop every per-pod series this node was exporting, then refresh the
	// cluster-wide count from what remains — otherwise a deleted node leaks a
	// series per pod it hosted.
	for _, s := range r.podSeries[node] {
		podLimitCores.DeleteLabelValues(s.namespace, s.name)
	}
	delete(r.podSeries, node)
	r.refreshPodsManagedLocked()
	r.mu.Unlock()
	// Drop the node's gauge series so a deleted node doesn't linger in /metrics.
	nodeFactor.DeleteLabelValues(node)
	nodeSlackCores.DeleteLabelValues(node)
	nodeManagedPods.DeleteLabelValues(node)
	nodeResizesDeferred.DeleteLabelValues(node)
	nodeVPASkippedPods.DeleteLabelValues(node)
}

// syncPodMetrics records the pods currently exporting a podLimitCores series for
// one node and deletes the series for any pod managed on this node last
// reconcile but no longer in `current` (rebound, deleted, or newly ineligible) —
// the pod-labelled analogue of forgetNode. It then refreshes the cluster-wide
// podsManaged gauge from the live series counts.
func (r *NodeReconciler) syncPodMetrics(node string, current map[string]podSeriesRef) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.podSeries == nil {
		r.podSeries = map[string]map[string]podSeriesRef{}
	}
	for key, s := range r.podSeries[node] {
		if _, ok := current[key]; !ok {
			podLimitCores.DeleteLabelValues(s.namespace, s.name)
		}
	}
	if len(current) == 0 {
		delete(r.podSeries, node)
	} else {
		r.podSeries[node] = current
	}
	r.refreshPodsManagedLocked()
}

// refreshPodsManagedLocked sets podsManaged to the total number of managed pods
// across all nodes (the sum of node_managed_pods). Caller must hold mu.
func (r *NodeReconciler) refreshPodsManagedLocked() {
	total := 0
	for _, s := range r.podSeries {
		total += len(s)
	}
	podsManaged.Set(float64(total))
}

// ManagedCounts reports the number of managed pods and the number of nodes with
// at least one managed pod, read from the same per-node series that back the
// podsManaged / nodeManagedPods gauges (§8.1). The HeadroomConfigReconciler
// writes these into status, so the advertised status.managedPods and the
// headroom_pods_managed metric agree by construction (Q26). syncPodMetrics prunes
// a node's entry once it has no managed pods, so len(podSeries) is exactly the
// managed-node count.
func (r *NodeReconciler) ManagedCounts() (pods, nodes int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, s := range r.podSeries {
		if len(s) == 0 {
			continue
		}
		nodes++
		pods += len(s)
	}
	return pods, nodes
}

// --- backoff state ----------------------------------------------------------

func (r *NodeReconciler) inBackoff(pod *corev1.Pod) bool {
	v, ok := r.backoff.Load(pod.Namespace + "/" + pod.Name)
	if !ok {
		return false
	}
	until := v.(time.Time)
	if r.clock().After(until) {
		r.backoff.Delete(pod.Namespace + "/" + pod.Name)
		return false
	}
	return true
}

func (r *NodeReconciler) setBackoff(pod *corev1.Pod) { r.setBackoffKey(pod.Namespace + "/" + pod.Name) }

func (r *NodeReconciler) setBackoffKey(key string) {
	r.backoff.Store(key, r.clock().Add(r.backoffPeriod()))
}

// backoffRequeue is how long until the first backoff on these pods ends, plus a
// debounce, or 0 when none is running: nothing else reconciles a quiet node when
// the window closes (§6.2 step 6). A pod that stopped being eligible mid-window
// costs one extra reconcile.
func (r *NodeReconciler) backoffRequeue(pods map[string]*corev1.Pod, now time.Time) time.Duration {
	var next time.Time
	for key := range pods {
		v, ok := r.backoff.Load(key)
		if !ok {
			continue
		}
		until := v.(time.Time)
		if !now.After(until) && (next.IsZero() || until.Before(next)) {
			next = until
		}
	}
	if next.IsZero() {
		return 0
	}
	return next.Sub(now) + r.enqueueDelay()
}

// --- small accessors with defaults ------------------------------------------

func (r *NodeReconciler) fieldManager() string {
	if r.FieldManager != "" {
		return r.FieldManager
	}
	return defaultFieldManager
}

// debouncePeriod is the static fallback used when resolving a config that does
// not set spec.debouncePeriod: an explicit struct override, else the default.
func (r *NodeReconciler) debouncePeriod() time.Duration {
	if r.DebouncePeriod > 0 {
		return r.DebouncePeriod
	}
	return defaultDebouncePeriod
}

// setDebounce records the debounce resolved from the live config so the event
// handler picks it up on the next enqueue. A zero/negative value is ignored so
// a transient bad read never collapses the debounce.
func (r *NodeReconciler) setDebounce(d time.Duration) {
	if d > 0 {
		r.dynamicDebounce.Store(int64(d))
	}
}

// baseEnqueueDelay is the un-jittered debounce for a node key. The explicit
// struct override wins (test determinism); otherwise it reflects
// spec.debouncePeriod as of the last reconcile, falling back to the default
// until the first reconcile has published a value. Always positive.
func (r *NodeReconciler) baseEnqueueDelay() time.Duration {
	if r.DebouncePeriod > 0 {
		return r.DebouncePeriod
	}
	if d := r.dynamicDebounce.Load(); d > 0 {
		return time.Duration(d)
	}
	return defaultDebouncePeriod
}

// enqueueDelay is the debounce the event handler applies to a node key, splayed
// by up to ±50% so the reconcile wave desynchronizes (§8.6 "jittered initial
// sync", §9.4.4 "all timing knobs jittered"). On a manager restart or leader
// acquisition the informer LIST replays a Create for every existing pod, which
// would otherwise enqueue every node at the same instant with the same fixed
// debounce — a synchronized thundering herd. Jitter spreads it while preserving
// the debounce's mean, so steady-state semantics are unchanged: a burst on one
// node still collapses to a single recompute (the workqueue keeps the earliest
// AddAfter per key).
func (r *NodeReconciler) enqueueDelay() time.Duration {
	base := r.baseEnqueueDelay()
	// factor ∈ [-0.5, 0.5) → delay ∈ [base/2, 1.5*base).
	return base + time.Duration((r.rand()-0.5)*float64(base))
}

// rand draws a jitter fraction in [0,1), from the injectable source in tests or
// the auto-seeded math/rand/v2 global otherwise.
func (r *NodeReconciler) rand() float64 {
	if r.randFloat != nil {
		return r.randFloat()
	}
	return rand.Float64()
}

func (r *NodeReconciler) backoffPeriod() time.Duration {
	if r.BackoffPeriod > 0 {
		return r.BackoffPeriod
	}
	return DefaultBackoffPeriod
}

func (r *NodeReconciler) clock() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

// podResizeInfeasible reports whether the kubelet has marked a pending resize
// Infeasible (§6.4) via the PodResizePending condition.
func podResizeInfeasible(pod *corev1.Pod) bool {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodResizePending && c.Reason == corev1.PodReasonInfeasible {
			return true
		}
	}
	return false
}

// podResizeDeferred reports whether the kubelet is holding a pending resize as
// Deferred (§6.4) via the PodResizePending condition.
func podResizeDeferred(pod *corev1.Pod) bool {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodResizePending && c.Reason == corev1.PodReasonDeferred {
			return true
		}
	}
	return false
}

// countDeferred counts the managed pods whose resize the kubelet has deferred.
func countDeferred(inputs []policy.PodInput, byKey map[string]*corev1.Pod) int {
	n := 0
	for _, in := range inputs {
		if pod := byKey[in.Key]; in.Managed && pod != nil && podResizeDeferred(pod) {
			n++
		}
	}
	return n
}

// SetupWithManager registers the node field index and the watches that feed node
// keys into the reconciler, debounced per §6.2: pods and nodes, plus the settings
// a reconcile reads, which fan out to the nodes they can affect.
func (r *NodeReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &corev1.Pod{}, podNodeNameIndex,
		func(o client.Object) []string {
			nodeName := o.(*corev1.Pod).Spec.NodeName
			if nodeName == "" {
				return nil
			}
			return []string{nodeName}
		}); err != nil {
		return fmt.Errorf("index pods by %s: %w", podNodeNameIndex, err)
	}

	b := ctrl.NewControllerManagedBy(mgr).
		Named("node").
		Watches(&corev1.Pod{}, r.podEventHandler(),
			builder.WithPredicates(predicate.Funcs{UpdateFunc: podUpdateRelevant})).
		Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(nodeToRequests),
			builder.WithPredicates(predicate.Funcs{UpdateFunc: nodeUpdateRelevant})).
		// Generation-filtered, or every status write would reconcile every node.
		Watches(&kubeheadroomv1alpha1.HeadroomConfig{}, r.nodesEventHandler(r.allNodes),
			builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&corev1.Namespace{}, r.nodesEventHandler(func(ctx context.Context, o client.Object) []string {
			return r.nodesHoldingPodsIn(ctx, o.GetName())
		}), builder.WithPredicates(predicate.LabelChangedPredicate{})).
		// A LimitRange has no generation; this drops only the informer's resyncs.
		Watches(&corev1.LimitRange{}, r.nodesEventHandler(func(ctx context.Context, o client.Object) []string {
			return r.nodesHoldingPodsIn(ctx, o.GetNamespace())
		}), builder.WithPredicates(predicate.ResourceVersionChangedPredicate{}))
	if r.VPAs != nil {
		// A channel rather than a watch: VPA is an optional CRD (internal/vpa).
		b = b.WatchesRawSource(source.Channel(r.VPAs.Changes(), r.nodesEventHandler(func(ctx context.Context, o client.Object) []string {
			return r.nodesHoldingPodsIn(ctx, o.GetName())
		})))
	}
	return b.Complete(r)
}

// nodesEventHandler enqueues the nodes a settings object affects, each with its
// own jittered debounce so a change reaching many nodes does not reconcile them in
// step (§7).
func (r *NodeReconciler) nodesEventHandler(nodes func(context.Context, client.Object) []string) handler.EventHandler {
	enqueue := func(ctx context.Context, o client.Object, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
		for _, name := range nodes(ctx, o) {
			q.AddAfter(reconcile.Request{Name: name}, r.enqueueDelay())
		}
	}
	return handler.Funcs{
		CreateFunc: func(ctx context.Context, e event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			enqueue(ctx, e.Object, q)
		},
		UpdateFunc: func(ctx context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			enqueue(ctx, e.ObjectNew, q)
		},
		DeleteFunc: func(ctx context.Context, e event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			enqueue(ctx, e.Object, q)
		},
		GenericFunc: func(ctx context.Context, e event.GenericEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			enqueue(ctx, e.Object, q)
		},
	}
}

func (r *NodeReconciler) allNodes(ctx context.Context, _ client.Object) []string {
	var nodes corev1.NodeList
	if err := r.List(ctx, &nodes); err != nil {
		logf.FromContext(ctx).Error(err, "list nodes for a config change")
		return nil
	}
	names := make([]string, 0, len(nodes.Items))
	for i := range nodes.Items {
		names = append(names, nodes.Items[i].Name)
	}
	return names
}

func (r *NodeReconciler) nodesHoldingPodsIn(ctx context.Context, namespace string) []string {
	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.InNamespace(namespace)); err != nil {
		logf.FromContext(ctx).Error(err, "list pods for a namespace change", "namespace", namespace)
		return nil
	}
	names := map[string]struct{}{}
	for i := range pods.Items {
		if name := pods.Items[i].Spec.NodeName; name != "" {
			names[name] = struct{}{}
		}
	}
	return slices.Collect(maps.Keys(names))
}

// podEventHandler enqueues the node a pod is (or was) bound to, delayed by the
// debounce period so a burst of pods landing on one node collapses to a single
// recompute (§6.2 step 3).
func (r *NodeReconciler) podEventHandler() handler.EventHandler {
	enqueue := func(q workqueue.TypedRateLimitingInterface[reconcile.Request], nodeName string) {
		if nodeName == "" {
			return
		}
		q.AddAfter(reconcile.Request{Name: nodeName}, r.enqueueDelay())
	}
	return handler.Funcs{
		CreateFunc: func(_ context.Context, e event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			enqueue(q, e.Object.(*corev1.Pod).Spec.NodeName)
		},
		UpdateFunc: func(_ context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			enqueue(q, e.ObjectNew.(*corev1.Pod).Spec.NodeName)
			if old := e.ObjectOld.(*corev1.Pod).Spec.NodeName; old != "" && old != e.ObjectNew.(*corev1.Pod).Spec.NodeName {
				enqueue(q, old) // rare rebind: recompute the node it left, too
			}
		},
		DeleteFunc: func(_ context.Context, e event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			r.vpaSkipped.Delete(e.Object.GetUID())
			enqueue(q, e.Object.(*corev1.Pod).Spec.NodeName)
		},
	}
}

// podUpdateRelevant filters pod updates down to the ones that can change a
// node's slack or a managed limit (§6.2 step 1): binding, terminal transition,
// a CPU-request change (e.g. VPA resizing an unmanaged pod), the kubelet starting
// or ending a Deferred or Infeasible resize (§6.4), or a pod setting a reconcile
// reads. It compares those settings alone so that the status annotation, which
// Reconcile writes, can never bring the node back.
func podUpdateRelevant(e event.UpdateEvent) bool {
	oldPod, ok1 := e.ObjectOld.(*corev1.Pod)
	newPod, ok2 := e.ObjectNew.(*corev1.Pod)
	if !ok1 || !ok2 {
		return false
	}
	if oldPod.Spec.NodeName != newPod.Spec.NodeName {
		return true
	}
	// A resize being actuated moves the booking through status alone.
	if eligibility.PodBookedCPUMilli(oldPod) != eligibility.PodBookedCPUMilli(newPod) {
		return true
	}
	if eligibility.PodTerminal(oldPod) != eligibility.PodTerminal(newPod) {
		return true
	}
	if podResizeDeferred(oldPod) != podResizeDeferred(newPod) {
		return true // the deferred-resize gauge is set only in Reconcile
	}
	if podResizeInfeasible(oldPod) != podResizeInfeasible(newPod) {
		return true // the warning event and backoff are armed only in Reconcile
	}
	if eligibility.OptedOut(oldPod) != eligibility.OptedOut(newPod) ||
		eligibility.UserCapMilli(oldPod) != eligibility.UserCapMilli(newPod) ||
		!apiequality.Semantic.DeepEqual(oldPod.OwnerReferences, newPod.OwnerReferences) {
		return true
	}
	return eligibility.PodCPURequestMilli(eligibility.ResizableContainers(oldPod)) != eligibility.PodCPURequestMilli(eligibility.ResizableContainers(newPod))
}

func nodeToRequests(_ context.Context, o client.Object) []reconcile.Request {
	return []reconcile.Request{{Name: o.GetName()}}
}

// nodeUpdateRelevant passes only node updates that move allocatable CPU or the
// labels excludedNodeSelector reads; heartbeat/status churn (which fires
// constantly) is dropped (§6.2 step 2).
func nodeUpdateRelevant(e event.UpdateEvent) bool {
	oldNode, ok1 := e.ObjectOld.(*corev1.Node)
	newNode, ok2 := e.ObjectNew.(*corev1.Node)
	if !ok1 || !ok2 {
		return false
	}
	return oldNode.Status.Allocatable.Cpu().MilliValue() != newNode.Status.Allocatable.Cpu().MilliValue() ||
		!maps.Equal(oldNode.Labels, newNode.Labels)
}
