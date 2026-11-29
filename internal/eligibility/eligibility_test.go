package eligibility

import (
	"fmt"
	"math/rand/v2"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	kubeheadroomv1alpha1 "github.com/karlkfi/kube-headroom/api/v1alpha1"
)

const (
	nsA  = "team-a"
	cApp = "app"

	// Exclusion-gate fixtures shared across the specs in this package.
	kindDaemonSet     = "DaemonSet"
	groupApps         = "apps"
	nodeExcludedLabel = "headroom-excluded"
	labelTrue         = "true"
)

// container is a compact fixture builder for a resizable app container.
func container(name string, reqMilli, limMilli int64) corev1.Container {
	c := corev1.Container{Name: name, Resources: corev1.ResourceRequirements{
		Requests: corev1.ResourceList{},
		Limits:   corev1.ResourceList{},
	}}
	if reqMilli > 0 {
		c.Resources.Requests[corev1.ResourceCPU] = *resource.NewMilliQuantity(reqMilli, resource.DecimalSI)
	}
	if limMilli > 0 {
		c.Resources.Limits[corev1.ResourceCPU] = *resource.NewMilliQuantity(limMilli, resource.DecimalSI)
	}
	return c
}

func burstablePod(name string, cs ...corev1.Container) *corev1.Pod {
	return &corev1.Pod{
		Name: name, Namespace: nsA,
		Spec:   corev1.PodSpec{Containers: cs},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, QOSClass: corev1.PodQOSBurstable},
	}
}

func TestEligible(t *testing.T) {
	restartCPU := corev1.Container{
		Name: cApp,
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: *resource.NewMilliQuantity(100, resource.DecimalSI)},
		},
		ResizePolicy: []corev1.ContainerResizePolicy{{ResourceName: corev1.ResourceCPU, RestartPolicy: corev1.RestartContainer}},
	}

	tests := []struct {
		name string
		pod  *corev1.Pod
		want bool
	}{
		{
			name: "burstable with cpu request is eligible",
			pod:  burstablePod("ok", container(cApp, 100, 0)),
			want: true,
		},
		{
			name: "opted out via pod label",
			pod: func() *corev1.Pod {
				p := burstablePod("opt-out", container(cApp, 100, 0))
				p.Labels = map[string]string{kubeheadroomv1alpha1.LabelMode: kubeheadroomv1alpha1.ModeUnmanaged}
				return p
			}(),
			want: false,
		},
		{
			name: "guaranteed is excluded",
			pod: func() *corev1.Pod {
				p := burstablePod("guar", container(cApp, 100, 100))
				p.Status.QOSClass = corev1.PodQOSGuaranteed
				return p
			}(),
			want: false,
		},
		{
			name: "no cpu request is excluded",
			pod: func() *corev1.Pod {
				p := burstablePod("besteffort", corev1.Container{Name: cApp})
				return p
			}(),
			want: false,
		},
		{
			name: "terminal pod is excluded",
			pod: func() *corev1.Pod {
				p := burstablePod("done", container(cApp, 100, 0))
				p.Status.Phase = corev1.PodSucceeded
				return p
			}(),
			want: false,
		},
		{
			name: "pod-level resources are excluded",
			pod: func() *corev1.Pod {
				p := burstablePod("level", container(cApp, 100, 0))
				p.Spec.Resources = &corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")}}
				return p
			}(),
			want: false,
		},
		{
			name: "pod-level requests alone are excluded",
			pod: func() *corev1.Pod {
				p := burstablePod("level-req", container(cApp, 100, 0))
				p.Spec.Resources = &corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("64Mi")}}
				return p
			}(),
			want: false,
		},
		{
			name: "empty pod-level resources are eligible",
			pod: func() *corev1.Pod {
				p := burstablePod("empty", container(cApp, 100, 0))
				p.Spec.Resources = &corev1.ResourceRequirements{}
				return p
			}(),
			want: true,
		},
		{
			name: "cpu resizePolicy RestartContainer is excluded",
			pod:  burstablePod("restart", restartCPU),
			want: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := Eligible(tc.pod, ResizableContainers(tc.pod)); got != tc.want {
				t.Errorf("Eligible = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSidecarCountsAsResizable(t *testing.T) {
	always := corev1.ContainerRestartPolicyAlways
	pod := burstablePod("with-sidecar", container(cApp, 200, 0))
	pod.Spec.InitContainers = []corev1.Container{
		{Name: "boot", Resources: corev1.ResourceRequirements{ // plain init: excluded
			Requests: corev1.ResourceList{corev1.ResourceCPU: *resource.NewMilliQuantity(500, resource.DecimalSI)},
		}},
		func() corev1.Container { // native sidecar: included
			c := container("proxy", 100, 0)
			c.RestartPolicy = &always
			return c
		}(),
	}
	rcs := ResizableContainers(pod)
	if len(rcs) != 2 {
		t.Fatalf("expected app + sidecar, got %d containers: %+v", len(rcs), rcs)
	}
	if got := PodCPURequestMilli(rcs); got != 300 {
		t.Errorf("pod request = %d, want 300 (app 200 + sidecar 100, init excluded)", got)
	}
}

func TestPodCurrentLimitMilli(t *testing.T) {
	// Fully limited pod aggregates.
	full := ResizableContainers(burstablePod("full", container("a", 100, 300), container("b", 100, 200)))
	if got := PodCurrentLimitMilli(full); got != 500 {
		t.Errorf("fully-limited pod = %d, want 500", got)
	}
	// Partially limited pod is treated as unset (0) so a limit is set.
	partial := ResizableContainers(burstablePod("partial", container("a", 100, 300), container("b", 100, 0)))
	if got := PodCurrentLimitMilli(partial); got != 0 {
		t.Errorf("partially-limited pod = %d, want 0", got)
	}
	// A request-less sidecar carries no managed limit (§5.4), so its perpetually
	// unset limit must not drag the aggregate to 0 — the app container's limit
	// alone bounds the pod (Q24 steady-state guarantee).
	withSidecar := ResizableContainers(burstablePod("sidecar", container("app", 100, 800), container("agent", 0, 0)))
	if got := PodCurrentLimitMilli(withSidecar); got != 800 {
		t.Errorf("app+request-less-sidecar pod = %d, want 800", got)
	}
}

func TestNamespaceManaged(t *testing.T) {
	managedNS := &corev1.Namespace{
		Name:   nsA,
		Labels: map[string]string{kubeheadroomv1alpha1.LabelMode: kubeheadroomv1alpha1.ModeManaged}}
	plainNS := &corev1.Namespace{Name: "team-b"}

	defaultSpec := kubeheadroomv1alpha1.HeadroomConfigSpec{ExcludedNamespaces: []string{"kube-system"}}
	if !NamespaceManaged(managedNS, &defaultSpec) {
		t.Error("labeled namespace should be managed under default selector")
	}
	if NamespaceManaged(plainNS, &defaultSpec) {
		t.Error("unlabeled namespace should not be managed")
	}

	// Excluded namespace is never managed even when labeled.
	excludedSpec := kubeheadroomv1alpha1.HeadroomConfigSpec{ExcludedNamespaces: []string{nsA}}
	if NamespaceManaged(managedNS, &excludedSpec) {
		t.Error("excluded namespace must not be managed")
	}

	// Explicit selector overrides the default label convention.
	selSpec := kubeheadroomv1alpha1.HeadroomConfigSpec{
		NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"tier": "prod"}},
	}
	prodNS := &corev1.Namespace{Name: "p", Labels: map[string]string{"tier": "prod"}}
	if !NamespaceManaged(prodNS, &selSpec) {
		t.Error("namespace matching explicit selector should be managed")
	}
	if NamespaceManaged(managedNS, &selSpec) {
		t.Error("mode label should not satisfy an explicit selector")
	}
}

func TestOwnerExcluded(t *testing.T) {
	ownedBy := func(kind, apiVersion, name string) *corev1.Pod {
		p := burstablePod("owned", container(cApp, 100, 0))
		p.OwnerReferences = []metav1.OwnerReference{{Kind: kind, APIVersion: apiVersion, Name: name}}
		return p
	}

	tests := []struct {
		name     string
		pod      *corev1.Pod
		excluded []kubeheadroomv1alpha1.ExcludedOwner
		want     bool
	}{
		{
			name: "no owners, no exclusions",
			pod:  burstablePod("plain", container(cApp, 100, 0)),
			want: false,
		},
		{
			name:     "kind-only match",
			pod:      ownedBy(kindDaemonSet, "apps/v1", "fluentd"),
			excluded: []kubeheadroomv1alpha1.ExcludedOwner{{Kind: kindDaemonSet}},
			want:     true,
		},
		{
			name:     "kind matches but apiGroup does not",
			pod:      ownedBy(kindDaemonSet, "apps/v1", "fluentd"),
			excluded: []kubeheadroomv1alpha1.ExcludedOwner{{Kind: kindDaemonSet, APIGroup: "batch"}},
			want:     false,
		},
		{
			name:     "kind + apiGroup match",
			pod:      ownedBy(kindStatefulSet, "apps/v1", "db"),
			excluded: []kubeheadroomv1alpha1.ExcludedOwner{{Kind: kindStatefulSet, APIGroup: groupApps}},
			want:     true,
		},
		{
			name:     "name narrows the match",
			pod:      ownedBy(kindStatefulSet, "apps/v1", "db"),
			excluded: []kubeheadroomv1alpha1.ExcludedOwner{{Kind: kindStatefulSet, Name: "other"}},
			want:     false,
		},
		{
			name:     "core-group owner has empty group",
			pod:      ownedBy("Node", "v1", "node-1"),
			excluded: []kubeheadroomv1alpha1.ExcludedOwner{{Kind: "Node", APIGroup: ""}},
			want:     true,
		},
		{
			name:     "core-group owner does not match a grouped exclusion",
			pod:      ownedBy("Node", "v1", "node-1"),
			excluded: []kubeheadroomv1alpha1.ExcludedOwner{{Kind: "Node", APIGroup: "apps"}},
			want:     false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := OwnerExcluded(tc.pod, tc.excluded); got != tc.want {
				t.Errorf("OwnerExcluded = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestNodeManageable(t *testing.T) {
	linux := &corev1.Node{Name: "linux-1"}
	linux.Status.NodeInfo.OperatingSystem = "linux"

	windowsByInfo := &corev1.Node{Name: "win-1"}
	windowsByInfo.Status.NodeInfo.OperatingSystem = osWindows

	windowsByLabel := &corev1.Node{
		Name:   "win-2",
		Labels: map[string]string{corev1.LabelOSStable: osWindows}}

	staticCPU := &corev1.Node{
		Name:   "numa-1",
		Labels: map[string]string{nodeExcludedLabel: labelTrue}}

	empty := &kubeheadroomv1alpha1.HeadroomConfigSpec{}
	withSelector := &kubeheadroomv1alpha1.HeadroomConfigSpec{
		ExcludedNodeSelector: &metav1.LabelSelector{MatchLabels: map[string]string{nodeExcludedLabel: labelTrue}},
	}

	if !NodeManageable(linux, empty) {
		t.Error("a plain linux node should be manageable")
	}
	if NodeManageable(windowsByInfo, empty) {
		t.Error("a windows node (NodeInfo) must be excluded")
	}
	if NodeManageable(windowsByLabel, empty) {
		t.Error("a windows node (os label) must be excluded")
	}
	if !NodeManageable(staticCPU, empty) {
		t.Error("without a selector the labeled node is manageable")
	}
	if NodeManageable(staticCPU, withSelector) {
		t.Error("a node matching ExcludedNodeSelector must be excluded")
	}
	if !NodeManageable(linux, withSelector) {
		t.Error("a node not matching the selector stays manageable")
	}
}

func TestUserCapMilli(t *testing.T) {
	pod := burstablePod("capped", container(cApp, 100, 0))
	pod.Annotations = map[string]string{kubeheadroomv1alpha1.AnnotationMaxCPU: "2500m"}
	if got := UserCapMilli(pod); got != 2500 {
		t.Errorf("UserCapMilli = %d, want 2500", got)
	}
	// Unparseable annotation is ignored (0 = no cap).
	pod.Annotations[kubeheadroomv1alpha1.AnnotationMaxCPU] = "not-a-quantity"
	if got := UserCapMilli(pod); got != 0 {
		t.Errorf("UserCapMilli = %d, want 0 for bad value", got)
	}
}

func TestSplitLimit(t *testing.T) {
	tests := []struct {
		name   string
		target int64
		rcs    []ResizableContainer
		want   map[string]int64
	}{
		{
			name:   "single container gets the whole target",
			target: 1500,
			rcs:    []ResizableContainer{{Name: cApp, RequestMilli: 200}},
			want:   map[string]int64{cApp: 1500},
		},
		{
			name:   "even split of equal requests",
			target: 1000,
			rcs:    []ResizableContainer{{Name: "a", RequestMilli: 100}, {Name: "b", RequestMilli: 100}},
			want:   map[string]int64{"a": 500, "b": 500},
		},
		{
			name:   "pro-rata by request",
			target: 900,
			rcs:    []ResizableContainer{{Name: "big", RequestMilli: 200}, {Name: "small", RequestMilli: 100}},
			want:   map[string]int64{"big": 600, "small": 300},
		},
		{
			name:   "remainder goes to the larger fractional part",
			target: 1000,
			rcs:    []ResizableContainer{{Name: "a", RequestMilli: 100}, {Name: "b", RequestMilli: 200}},
			// exact: a=333.33 b=666.66 -> floors 333/666 leftover 1 -> b (bigger frac)
			want: map[string]int64{"a": 333, "b": 667},
		},
		{
			// App plus a request-less sidecar/agent (Q24): the sidecar is omitted
			// entirely so applyResize never writes limits.cpu:"0" on it (§5.4). The
			// app absorbs the whole target — the split among request-bearing
			// containers is unchanged.
			name:   "request-less sidecar is omitted, app gets the whole target",
			target: 8000,
			rcs:    []ResizableContainer{{Name: cApp, RequestMilli: 1000}, {Name: "agent", RequestMilli: 0}},
			want:   map[string]int64{cApp: 8000},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := SplitLimit(tc.target, tc.rcs)
			if len(got) != len(tc.want) {
				t.Fatalf("got %v want %v", got, tc.want)
			}
			var sum int64
			for k, v := range got {
				if v != tc.want[k] {
					t.Errorf("container %s: got %d want %d", k, v, tc.want[k])
				}
				sum += v
			}
			if sum != tc.target {
				t.Errorf("split does not sum to target: got %d want %d", sum, tc.target)
			}
		})
	}
}

// TestSplitLimitInvariants asserts the two safety properties over a range of
// splits: the per-container limits sum to the target and none dips below its
// own request.
func TestSplitLimitInvariants(t *testing.T) {
	rcs := []ResizableContainer{
		{Name: "a", RequestMilli: 150},
		{Name: "b", RequestMilli: 350},
		{Name: "c", RequestMilli: 500},
	}
	total := PodCPURequestMilli(rcs) // 1000
	for target := total; target <= 10*total; target += 137 {
		got := SplitLimit(target, rcs)
		var sum int64
		for _, c := range rcs {
			if got[c.Name] < c.RequestMilli {
				t.Fatalf("target %d: container %s limit %d below request %d", target, c.Name, got[c.Name], c.RequestMilli)
			}
			sum += got[c.Name]
		}
		if sum != target {
			t.Fatalf("target %d: sum %d != target", target, sum)
		}
	}
}

// The envtest table in internal/controller proves each rule's arithmetic against a
// real apiserver; these are the answers that resize cannot reach.
func TestLimitRangeCapMilli_NoRule(t *testing.T) {
	pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{container(cApp, 100, 200)}}}
	rcs := ResizableContainers(pod)
	memoryOnly := corev1.LimitRange{Spec: corev1.LimitRangeSpec{Limits: []corev1.LimitRangeItem{{
		Type: corev1.LimitTypeContainer,
		Max:  corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
	}}}}
	for name, lrs := range map[string][]corev1.LimitRange{"none": nil, "memory only": {memoryOnly}} {
		if got := LimitRangeCapMilli(pod, rcs, lrs); got != 0 {
			t.Errorf("%s: cap = %d, want 0", name, got)
		}
	}
}

func TestLimitRangeCapMilli_RatioPastInt64IsNoCap(t *testing.T) {
	pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{container(cApp, 1000, 2000)}}}
	for name, typ := range map[string]corev1.LimitType{"container": corev1.LimitTypeContainer, "pod": corev1.LimitTypePod} {
		huge := corev1.LimitRange{Spec: corev1.LimitRangeSpec{Limits: []corev1.LimitRangeItem{{
			Type:                 typ,
			MaxLimitRequestRatio: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10000000000000")},
		}}}}
		if got := LimitRangeCapMilli(pod, ResizableContainers(pod), []corev1.LimitRange{huge}); got != 0 {
			t.Errorf("%s: cap = %d, want 0", name, got)
		}
	}
}

func TestLimitRangeCapMilli_RuleLeavingNoRoomIsStillACap(t *testing.T) {
	pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{container(cApp, 100, 200), container("agent", 0, 500)}}}
	tight := corev1.LimitRange{Spec: corev1.LimitRangeSpec{Limits: []corev1.LimitRangeItem{{
		Type: corev1.LimitTypePod,
		Max:  corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("300m")},
	}}}}
	if got := LimitRangeCapMilli(pod, ResizableContainers(pod), []corev1.LimitRange{tight}); got != 1 {
		t.Errorf("cap = %d, want 1", got)
	}
}

// limitRangerAdmits restates LimitRanger's CPU checks over the limits a split writes:
// a per-container max and ratio on each container Headroom resizes, and a per-pod max
// and ratio over every container, request-less ones keeping their own limit.
func limitRangerAdmits(rcs []ResizableContainer, split map[string]int64, item corev1.LimitRangeItem) bool {
	maxCPU, hasMax := item.Max[corev1.ResourceCPU]
	ratioCPU, hasRatio := item.MaxLimitRequestRatio[corev1.ResourceCPU]
	refusedByRatio := func(limit, request int64) bool {
		return float64(limit)/float64(request)*1000 > float64(ratioCPU.MilliValue())
	}
	var podLimit, podRequest int64
	for _, c := range rcs {
		limit := c.LimitMilli
		if c.RequestMilli > 0 {
			limit = split[c.Name]
		}
		podLimit += limit
		podRequest += c.RequestMilli
		if item.Type == corev1.LimitTypeContainer && c.RequestMilli > 0 {
			if (hasMax && limit > maxCPU.MilliValue()) || (hasRatio && refusedByRatio(limit, c.RequestMilli)) {
				return false
			}
		}
	}
	if item.Type == corev1.LimitTypePod {
		if (hasMax && podLimit > maxCPU.MilliValue()) || (hasRatio && refusedByRatio(podLimit, podRequest)) {
			return false
		}
	}
	return true
}

func admitsAll(rcs []ResizableContainer, target int64, lrs []corev1.LimitRange) bool {
	split := SplitLimit(target, rcs)
	for _, lr := range lrs {
		for _, item := range lr.Spec.Limits {
			if !limitRangerAdmits(rcs, split, item) {
				return false
			}
		}
	}
	return true
}

// A fractional ratio over a very small request reaches the largest target
// LimitRanger admits rather than stopping at the pod's total request.
func TestLimitRangeCapMilli_FractionalRatioOverASmallRequest(t *testing.T) {
	ratio := []corev1.LimitRange{{Spec: corev1.LimitRangeSpec{Limits: []corev1.LimitRangeItem{{
		Type:                 corev1.LimitTypeContainer,
		MaxLimitRequestRatio: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1.05")},
	}}}}}
	for _, tc := range []struct {
		big, small, want int64
	}{{100, 10, 115}, {1000, 10, 1060}} {
		pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{container(cApp, tc.big, 0), container("small", tc.small, 0)}}}
		if got := LimitRangeCapMilli(pod, ResizableContainers(pod), ratio); got != tc.want {
			t.Errorf("%dm + %dm: cap = %d, want %d", tc.big, tc.small, got, tc.want)
		}
	}
}

// The policy may pick any target from the pod's request up to the cap, so every one of
// them has to split inside every rule, and the next milli-core must not: splits are not
// monotone, so checking the cap alone would pass a cap with refused targets beneath it.
// Requests reach down to 1m beside large ones, where remainders fall hardest, and stay
// inside maxCapWalk's reach so the cap is tight wherever no pod rule binds it.
func TestLimitRangeCapMilli_EveryTargetUpToTheCapFits(t *testing.T) {
	rng := rand.New(rand.NewPCG(70, 1))
	milli := func(v int64) resource.Quantity { return *resource.NewMilliQuantity(v, resource.DecimalSI) }
	for range 3000 {
		var cs []corev1.Container
		for i := range 1 + rng.IntN(4) {
			req := 1 + rng.Int64N(400)
			if rng.IntN(3) == 0 {
				req = 1 + rng.Int64N(20)
			}
			cs = append(cs, container(fmt.Sprintf("c%d", i), req, 0))
		}
		if rng.IntN(4) == 0 {
			cs = append(cs, container("agent", 0, 50+rng.Int64N(200)))
		}
		pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: cs}}
		rcs := ResizableContainers(pod)
		total := PodCPURequestMilli(rcs)

		var items []corev1.LimitRangeItem
		items = append(items, corev1.LimitRangeItem{
			Type:                 corev1.LimitTypeContainer,
			MaxLimitRequestRatio: corev1.ResourceList{corev1.ResourceCPU: milli(1001 + rng.Int64N(2000))},
		})
		if rng.IntN(3) == 0 {
			items = append(items, corev1.LimitRangeItem{Type: corev1.LimitTypeContainer, Max: corev1.ResourceList{corev1.ResourceCPU: milli(400 + rng.Int64N(800))}})
		}
		if rng.IntN(3) == 0 {
			items = append(items, corev1.LimitRangeItem{Type: corev1.LimitTypePod, Max: corev1.ResourceList{corev1.ResourceCPU: milli(total + 300 + rng.Int64N(1500))}})
		}
		lrs := []corev1.LimitRange{{Spec: corev1.LimitRangeSpec{Limits: items}}}

		got := LimitRangeCapMilli(pod, rcs, lrs)
		if got < total {
			continue // a rule leaving no room; nothing above the request can fit
		}
		for target := total; target <= got; target++ {
			if !admitsAll(rcs, target, lrs) {
				t.Fatalf("requests %v, rules %v: cap %d, but target %d is refused", rcs, items, got, target)
			}
		}
		if admitsAll(rcs, got+1, lrs) {
			t.Fatalf("requests %v, rules %v: cap %d, but %d is admitted too", rcs, items, got, got+1)
		}
	}
}
