package controller

import (
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	kubeheadroomv1alpha1 "github.com/karlkfi/kube-headroom/api/v1alpha1"
)

// Shared test constants (kept here so the envtest specs in node_controller_test.go
// and the pure specs in this file reuse them; satisfies goconst).
const (
	nsA  = "team-a"
	cApp = "app"

	// imgBusybox is the placeholder image for envtest pod fixtures (no kubelet
	// pulls it; the apiserver only records the spec).
	imgBusybox = "busybox:1.36"

	// osWindows mirrors the eligibility package's node OS sentinel for the
	// envtest node fixtures (the production constant is unexported there).
	osWindows = "windows"

	// Exclusion-gate fixtures shared across the pure and envtest specs.
	kindDaemonSet     = "DaemonSet"
	groupApps         = "apps"
	nodeExcludedLabel = "headroom-excluded"
	labelTrue         = "true"
)

// TestBaseEnqueueDelay pins the un-jittered debounce resolution (fallback →
// dynamic → guard → override). enqueueDelay splays this base by ±50% (see
// node_controller_jitter_test.go), so the resolution contract is asserted on
// baseEnqueueDelay where it stays deterministic.
func TestBaseEnqueueDelay(t *testing.T) {
	// Before any reconcile, with no override, the event handler falls back to the
	// default debounce.
	r := &NodeReconciler{}
	if got := r.baseEnqueueDelay(); got != defaultDebouncePeriod {
		t.Errorf("initial baseEnqueueDelay = %v, want default %v", got, defaultDebouncePeriod)
	}

	// A reconcile publishing spec.debouncePeriod makes the event handler honor it.
	r.setDebounce(1 * time.Second)
	if got := r.baseEnqueueDelay(); got != 1*time.Second {
		t.Errorf("after setDebounce(1s), baseEnqueueDelay = %v, want 1s", got)
	}

	// A non-positive resolved value never collapses the last good debounce.
	r.setDebounce(0)
	if got := r.baseEnqueueDelay(); got != 1*time.Second {
		t.Errorf("after setDebounce(0), baseEnqueueDelay = %v, want 1s (unchanged)", got)
	}

	// An explicit struct override wins over the resolved config (test determinism).
	r.DebouncePeriod = 50 * time.Millisecond
	if got := r.baseEnqueueDelay(); got != 50*time.Millisecond {
		t.Errorf("with override, baseEnqueueDelay = %v, want 50ms", got)
	}
}

func TestResolveConfig(t *testing.T) {
	tru := true
	hc := &kubeheadroomv1alpha1.HeadroomConfig{Spec: kubeheadroomv1alpha1.HeadroomConfigSpec{
		MinBurstFloor:  resource.MustParse("2"),
		MaxMultiplier:  resource.MustParse("8"),
		Quantum:        resource.MustParse("25m"),
		Deadband:       kubeheadroomv1alpha1.Deadband{GrowPercent: 15, ShrinkPercent: 5},
		DryRun:         &tru,
		DebouncePeriod: metav1.Duration{Duration: 3 * time.Second},
		RateLimits:     kubeheadroomv1alpha1.RateLimits{PerNodePatchesPerSecond: 20},
	}}
	got := resolveConfig(hc, defaultDebouncePeriod)
	if got.policy.MinBurstFloorMilli != 2000 {
		t.Errorf("MinBurstFloorMilli = %d, want 2000", got.policy.MinBurstFloorMilli)
	}
	if got.policy.MaxMultiplier != 8 {
		t.Errorf("MaxMultiplier = %v, want 8", got.policy.MaxMultiplier)
	}
	if got.policy.QuantumMilli != 25 {
		t.Errorf("QuantumMilli = %d, want 25", got.policy.QuantumMilli)
	}
	if got.policy.DeadbandGrow != 0.15 || got.policy.DeadbandShrink != 0.05 {
		t.Errorf("deadband = %v/%v, want 0.15/0.05", got.policy.DeadbandGrow, got.policy.DeadbandShrink)
	}
	if !got.dryRun {
		t.Error("dryRun should be true")
	}
	if got.perNodePPS != 20 {
		t.Errorf("perNodePPS = %v, want 20", got.perNodePPS)
	}
	if got.debouncePeriod != 3*time.Second {
		t.Errorf("debounce = %v, want 3s", got.debouncePeriod)
	}
}
