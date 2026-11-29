// Package eligibility holds the pure, side-effect-free rules that decide which
// pods Headroom may manage and how their CPU request/limit is enumerated (design
// doc §6.3, §9.1). It holds no client or cache state, so both the node reconciler
// (internal/controller) and the birth-limit mutating webhook (internal/webhook)
// share one definition of "manageable" instead of reimplementing the gates.
package eligibility

import (
	"math"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	resourcehelper "k8s.io/component-helpers/resource"

	kubeheadroomv1alpha1 "github.com/karlkfi/kube-headroom/api/v1alpha1"
)

// osWindows is the node OperatingSystem value for Windows nodes, which cannot
// perform in-place CPU resize (§8.4) and are therefore excluded structurally.
const osWindows = "windows"

// ResizableContainer is one container Headroom may resize on a pod: an app
// container or a restartable-init (sidecar) container. Regular init containers
// are excluded — they have run to completion by the time a pod is manageable,
// and the resize subresource does not touch them.
type ResizableContainer struct {
	Name            string
	RequestMilli    int64
	LimitMilli      int64 // 0 = no CPU limit set
	RestartOnResize bool  // resizePolicy for CPU is RestartContainer (§9.4.2 — never resize)
}

// ResizableContainers returns the app + sidecar containers of a pod together
// with their CPU request, current CPU limit, and resize policy. It is the single
// place that defines which containers Headroom's per-container math ranges over.
func ResizableContainers(pod *corev1.Pod) []ResizableContainer {
	out := make([]ResizableContainer, 0, len(pod.Spec.Containers)+len(pod.Spec.InitContainers))
	add := func(c *corev1.Container) {
		out = append(out, ResizableContainer{
			Name:            c.Name,
			RequestMilli:    c.Resources.Requests.Cpu().MilliValue(),
			LimitMilli:      c.Resources.Limits.Cpu().MilliValue(),
			RestartOnResize: cpuRestartOnResize(c),
		})
	}
	for i := range pod.Spec.Containers {
		add(&pod.Spec.Containers[i])
	}
	// Restartable-init (native sidecar) containers run for the pod's lifetime and
	// carry a CPU request/limit like app containers, so they participate.
	for i := range pod.Spec.InitContainers {
		c := &pod.Spec.InitContainers[i]
		if c.RestartPolicy != nil && *c.RestartPolicy == corev1.ContainerRestartPolicyAlways {
			add(c)
		}
	}
	return out
}

// cpuRestartOnResize reports whether the container's resizePolicy for CPU is
// RestartContainer. Such a container must never be resized (§9.4.2): a limit
// change would restart the workload. Absent policy defaults to NotRequired.
func cpuRestartOnResize(c *corev1.Container) bool {
	for _, p := range c.ResizePolicy {
		if p.ResourceName == corev1.ResourceCPU {
			return p.RestartPolicy == corev1.RestartContainer
		}
	}
	return false
}

// PodTerminal reports whether the pod has reached a terminal phase and therefore
// no longer consumes node CPU for slack accounting.
func PodTerminal(pod *corev1.Pod) bool {
	return pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed
}

// PodCPURequestMilli is the pod's aggregate CPU request over the containers
// Headroom ranges over (§5.4 distribution basis for managed pods). Slack books
// a pod at PodBookedCPUMilli instead.
func PodCPURequestMilli(rcs []ResizableContainer) int64 {
	var sum int64
	for _, c := range rcs {
		sum += c.RequestMilli
	}
	return sum
}

// PodCurrentLimitMilli is the pod's aggregate enforced CPU limit, or 0 when the
// pod is not fully bounded. A pod is treated as "unset" (0) unless *every*
// managed container already carries a CPU limit — a partially-limited pod is
// effectively unbounded and must have a limit set (§6.2, policy CurrentLimit=0).
//
// Request-less containers are skipped: Headroom never sets a limit on them (§5.4,
// SplitLimit omits them), so their perpetually-unset limit must not drag the
// aggregate to 0 — that would make an otherwise-bounded pod look unlimited every
// reconcile and re-patch it forever, breaking the §7 zero-churn guarantee (Q24).
func PodCurrentLimitMilli(rcs []ResizableContainer) int64 {
	var sum int64
	for _, c := range rcs {
		if c.RequestMilli <= 0 {
			continue // not managed (no burst basis); its limit does not bound the pod
		}
		if c.LimitMilli <= 0 {
			return 0
		}
		sum += c.LimitMilli
	}
	return sum
}

// SplitLimit distributes a pod-level target CPU limit across its resizable
// containers pro-rata by CPU request, in whole milli-cores, so the per-container
// limits sum exactly to the pod target and each stays at or above its own
// request. Containers are returned in input order; the largest fractional
// remainders receive the leftover milli-cores.
//
// A container with zero CPU request is omitted from the result entirely: it
// receives no computed burst and its limit is left untouched (§5.4), matching
// the birth-limit webhook. Assigning it a limit of 0 would write limits.cpu:"0",
// which reads back as "unset" and makes the pod look unbounded forever — a
// re-patch every debounce cycle that breaks the §7 zero-churn guarantee (Q24).
func SplitLimit(targetMilli int64, rcs []ResizableContainer) map[string]int64 {
	out := make(map[string]int64, len(rcs))
	totalReq := PodCPURequestMilli(rcs)
	if totalReq <= 0 || len(rcs) == 0 {
		return out
	}

	type rem struct {
		name string
		frac float64
		idx  int
	}
	var assigned int64
	rems := make([]rem, 0, len(rcs))
	for i, c := range rcs {
		if c.RequestMilli <= 0 {
			continue // §5.4: request-less container gets no burst; leave its limit untouched
		}
		exact := float64(targetMilli) * float64(c.RequestMilli) / float64(totalReq)
		base := max(int64(exact), c.RequestMilli) // floor, never below own request
		out[c.Name] = base
		assigned += base
		rems = append(rems, rem{name: c.Name, frac: exact - float64(int64(exact)), idx: i})
	}

	// Distribute any leftover (from flooring) to the largest fractional parts.
	leftover := targetMilli - assigned
	if leftover <= 0 {
		return out
	}
	slices.SortStableFunc(rems, func(a, b rem) int {
		if a.frac != b.frac {
			if a.frac > b.frac {
				return -1
			}
			return 1
		}
		return a.idx - b.idx
	})
	for i := range int(leftover) {
		out[rems[i%len(rems)].name]++
	}
	return out
}

// OptedOut reports whether the pod explicitly opts out of management with the
// kube-headroom.dev/mode: unmanaged label, overriding its namespace enrollment
// (§6.3). Shared by the reconciler's Eligible gate and the webhook.
func OptedOut(pod *corev1.Pod) bool {
	return pod.Labels[kubeheadroomv1alpha1.LabelMode] == kubeheadroomv1alpha1.ModeUnmanaged
}

// Eligible applies the pod-local eligibility gates Headroom needs before it may
// manage a pod (§6.3): non-terminal, not opted out, no pod-level resources,
// Burstable QoS, a positive CPU request, and no container that would restart on
// resize (§9.4.2). The remaining §6.3 gates need cluster context and live in the reconciler:
// namespace opt-in (NamespaceManaged), owner exclusion (OwnerExcluded), node
// exclusion (NodeManageable), and VPAs that write limits (LimitManagingVPA). A LimitRange caps a pod rather than excluding it
// (LimitRangeCapMilli).
//
// This gate keys off pod.Status.QOSClass, which the apiserver populates after
// admission — so it is the controller's post-bind gate. The webhook, which runs
// before QoS is set, applies its own create-time gates (internal/webhook).
func Eligible(pod *corev1.Pod, rcs []ResizableContainer) bool {
	if PodTerminal(pod) {
		return false
	}
	// Explicit per-pod opt-out overrides namespace enrollment (§6.3).
	if OptedOut(pod) {
		return false
	}
	if HasPodLevelResources(pod) {
		return false
	}
	// Only Burstable pods can gain a floating CPU limit without changing QoS:
	// Guaranteed requires limit==request, BestEffort has no request to burst from
	// and cannot have a limit added via resize (spike Q2b).
	if pod.Status.QOSClass != corev1.PodQOSBurstable {
		return false
	}
	if PodCPURequestMilli(rcs) <= 0 {
		return false
	}
	// A container that would restart on resize disqualifies the whole pod.
	return !HasRestartOnResize(rcs)
}

// HasPodLevelResources reports whether spec.resources sets anything, which
// disqualifies the pod (§6.3): the resize is forbidden while its feature gate is
// off, and with the gate on no container limit may exceed the pod-level limit.
func HasPodLevelResources(pod *corev1.Pod) bool {
	r := pod.Spec.Resources
	return r != nil && (len(r.Requests) > 0 || len(r.Limits) > 0)
}

// HasRestartOnResize reports whether any resizable container would restart on a
// CPU resize (§9.4.2), which disqualifies the whole pod from management.
func HasRestartOnResize(rcs []ResizableContainer) bool {
	for _, c := range rcs {
		if c.RestartOnResize {
			return true
		}
	}
	return false
}

// NamespaceManaged resolves namespace-level opt-in (§6.3): excluded namespaces
// are never managed; otherwise the configured NamespaceSelector decides, and
// when unset the default is the label kube-headroom.dev/mode=managed.
func NamespaceManaged(ns *corev1.Namespace, spec *kubeheadroomv1alpha1.HeadroomConfigSpec) bool {
	if slices.Contains(spec.ExcludedNamespaces, ns.Name) {
		return false
	}
	if spec.NamespaceSelector != nil {
		sel, err := metav1.LabelSelectorAsSelector(spec.NamespaceSelector)
		if err != nil {
			return false
		}
		return sel.Matches(labels.Set(ns.Labels))
	}
	return ns.Labels[kubeheadroomv1alpha1.LabelMode] == kubeheadroomv1alpha1.ModeManaged
}

// OwnerExcluded reports whether the pod is owned by anything in the operator's
// exclusion list (§6.3). A pod matches when one of its ownerReferences shares an
// entry's Kind and — when the entry constrains them — its APIGroup and Name. The
// owner's APIVersion (e.g. "apps/v1") is reduced to its group ("apps") for the
// APIGroup comparison; core-group owners carry an empty group.
func OwnerExcluded(pod *corev1.Pod, excluded []kubeheadroomv1alpha1.ExcludedOwner) bool {
	for _, ref := range pod.OwnerReferences {
		group, _, _ := strings.Cut(ref.APIVersion, "/") // "apps/v1" -> "apps"; "v1" -> ""
		for _, e := range excluded {
			if e.Kind != ref.Kind {
				continue
			}
			if e.APIGroup != "" && e.APIGroup != group {
				continue
			}
			if e.Name != "" && e.Name != ref.Name {
				continue
			}
			return true
		}
	}
	return false
}

// NodeManageable reports whether Headroom may manage pods bound to the node
// (§6.3). Windows nodes cannot do in-place CPU resize and are excluded
// structurally; static CPU/Memory Manager and NUMA-pinned nodes, where resize is
// prohibited, are opt-out via the operator's ExcludedNodeSelector (with the §6.4
// Infeasible back-off as the defensive fallback when a node is not pre-labeled).
func NodeManageable(node *corev1.Node, spec *kubeheadroomv1alpha1.HeadroomConfigSpec) bool {
	if node.Status.NodeInfo.OperatingSystem == osWindows || node.Labels[corev1.LabelOSStable] == osWindows {
		return false
	}
	if spec.ExcludedNodeSelector != nil {
		sel, err := metav1.LabelSelectorAsSelector(spec.ExcludedNodeSelector)
		if err != nil {
			return false // a malformed selector is fail-closed: manage nothing on any node
		}
		if sel.Matches(labels.Set(node.Labels)) {
			return false
		}
	}
	return true
}

// UserCapMilli reads the optional per-pod ceiling annotation (§5.3); 0 = none.
func UserCapMilli(pod *corev1.Pod) int64 {
	v, ok := pod.Annotations[kubeheadroomv1alpha1.AnnotationMaxCPU]
	if !ok {
		return 0
	}
	q, err := resource.ParseQuantity(v)
	if err != nil || q.MilliValue() <= 0 {
		return 0
	}
	return q.MilliValue()
}

// PodBookedCPUMilli is the CPU the scheduler books against the node for this pod
// (§5.4 slack basis): overhead plus the pod-level request where set, else plus the
// larger of the running containers and the init peak, following any resize in
// flight. Options mirror framework.PodInfo.CalculateResource's default feature gates.
func PodBookedCPUMilli(pod *corev1.Pod) int64 {
	reqs := resourcehelper.PodRequests(pod, resourcehelper.PodResourcesOptions{
		UseStatusResources: true,
		InPlacePodLevelResourcesVerticalScalingEnabled: true,
	})
	return reqs.Cpu().MilliValue()
}

// LimitRangeCapMilli is the pod target a raise stops at under the given LimitRanges
// (§8.3), or 0 when none of them bounds CPU. It restates each rule the apiserver checks on
// a resize as a pod total. The target splits pro-rata by request (SplitLimit), so a
// per-container max binds through the largest request and a per-container ratio
// through whichever request leaves the least room, and each is lifted from there for as
// long as the rounded split of every target up to it fits. A per-pod rule also counts
// the limits of request-less containers, which Headroom leaves alone. The result can
// sit below the pod's request when a LimitRange postdates the pod; no resize can
// satisfy that one.
func LimitRangeCapMilli(pod *corev1.Pod, rcs []ResizableContainer, limitRanges []corev1.LimitRange) int64 {
	var total, largest, untouched float64
	for _, c := range rcs {
		total += float64(c.RequestMilli)
		largest = max(largest, float64(c.RequestMilli))
		if c.RequestMilli <= 0 {
			untouched += float64(c.LimitMilli)
		}
	}
	if total <= 0 || len(limitRanges) == 0 {
		return 0
	}
	podRequests := resourcehelper.PodRequests(pod, resourcehelper.PodResourcesOptions{ExcludeOverhead: true})
	podRequest := podRequests.Cpu().MilliValue()

	limit, podLimit := math.Inf(1), math.Inf(1)
	bounds := make([]int64, len(rcs)) // the largest limit each container's rules admit; 0 = none
	bound := func(i int, v int64) {
		if bounds[i] == 0 || v < bounds[i] {
			bounds[i] = v
		}
	}
	for i := range limitRanges {
		for _, item := range limitRanges[i].Spec.Limits {
			maxCPU, hasMax := item.Max[corev1.ResourceCPU]
			ratioCPU, hasRatio := item.MaxLimitRequestRatio[corev1.ResourceCPU]
			maxMilli, ratioMilli := float64(maxCPU.MilliValue()), ratioCPU.MilliValue()
			switch item.Type {
			case corev1.LimitTypeContainer:
				if hasMax {
					limit = min(limit, maxMilli*total/largest)
				}
				if hasRatio {
					limit = min(limit, containerRatioCapMilli(rcs, ratioMilli, total))
				}
				for j, c := range rcs {
					if hasMax {
						bound(j, maxCPU.MilliValue())
					}
					if hasRatio && c.RequestMilli > 0 {
						bound(j, ratioLimitMilli(ratioMilli, c.RequestMilli))
					}
				}
			case corev1.LimitTypePod:
				if hasMax {
					podLimit = min(podLimit, maxMilli-untouched)
				}
				if hasRatio {
					podLimit = min(podLimit, float64(ratioLimitMilli(ratioMilli, podRequest))-untouched)
				}
			}
		}
	}
	limit = min(limit, podLimit)
	if limit >= math.MaxInt64 {
		return 0
	}
	capMilli := int64(limit)
	if capMilli >= int64(total) && podLimit > limit {
		capMilli = raiseWhileSplitFits(capMilli, podLimit, rcs, bounds)
	}
	return max(capMilli, 1) // 0 means no cap, and a rule leaving no room is still a cap
}

// maxCapWalk bounds raiseWhileSplitFits. The walk ends within about total ÷ smallest
// request milli-cores of its start, so it binds only for a request far below its
// neighbours, where stopping early leaves the cap short rather than unsafe.
const maxCapWalk = 1000

// raiseWhileSplitFits lifts a cap that splits inside every per-container rule one
// milli-core at a time, for as long as SplitLimit keeps each share within its bound.
// It stops at the first target that does not fit, rather than at the highest one that
// does, because the policy may pick any target up to the cap and splits are not
// monotone: a target can fit while one below it rounds a share past its limit.
func raiseWhileSplitFits(capMilli int64, ceiling float64, rcs []ResizableContainer, bounds []int64) int64 {
	for range maxCapWalk {
		next := capMilli + 1
		if float64(next) > ceiling {
			break
		}
		split := SplitLimit(next, rcs)
		for i, c := range rcs {
			if bounds[i] > 0 && c.RequestMilli > 0 && split[c.Name] > bounds[i] {
				return capMilli
			}
		}
		capMilli = next
	}
	return capMilli
}

// containerRatioCapMilli is a pod target that keeps every container's share within
// its own ratio limit however the remainders fall. SplitLimit rounds a share up to
// the next milli-core, so a share at or below a whole limit stays there, where
// ratio×total can round one past it. A very small request can hold this near the
// pod's total request, which raiseWhileSplitFits then lifts.
func containerRatioCapMilli(rcs []ResizableContainer, ratioMilli int64, total float64) float64 {
	limit := math.Inf(1)
	for _, c := range rcs {
		if c.RequestMilli > 0 {
			limit = min(limit, float64(ratioLimitMilli(ratioMilli, c.RequestMilli))*total/float64(c.RequestMilli))
		}
	}
	return limit
}

// ratioLimitMilli is the largest limit a maxLimitRequestRatio admits for a request.
// It repeats LimitRanger's float comparison, which refuses some limits exactly at
// the ratio: 161m over a 20m request reads as past a ratio of 8.05.
func ratioLimitMilli(ratioMilli, requestMilli int64) int64 {
	if float64(ratioMilli)*float64(requestMilli) >= math.MaxInt64 {
		return math.MaxInt64 // past int64, and no limit comes near it
	}
	limit := ratioMilli * requestMilli / 1000
	if float64(limit)/float64(requestMilli)*1000 > float64(ratioMilli) {
		limit--
	}
	return limit
}
