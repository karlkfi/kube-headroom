package controller

import (
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	kubeheadroomv1beta1 "github.com/karlkfi/kube-headroom/api/v1beta1"
	"github.com/karlkfi/kube-headroom/internal/eligibility"
)

const volData = "data"

func cpuMem(cpu, mem string) corev1.ResourceList {
	return corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse(cpu),
		corev1.ResourceMemory: resource.MustParse(mem),
	}
}

// cacheFixtureContainer carries every field StripPod drops, so a test that passes
// has stripped real data rather than empty fields.
func cacheFixtureContainer(name, req, limit string) corev1.Container {
	probe := &corev1.Probe{HTTPGet: &corev1.HTTPGetAction{Path: "/healthz"}}
	return corev1.Container{
		Name:            name,
		Image:           imgBusybox,
		Command:         []string{"/bin/app"},
		Args:            []string{"--serve"},
		Env:             []corev1.EnvVar{{Name: "LOG_LEVEL", Value: "info"}},
		EnvFrom:         []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{Name: "cfg"}}},
		VolumeMounts:    []corev1.VolumeMount{{Name: volData, MountPath: "/data"}},
		Ports:           []corev1.ContainerPort{{ContainerPort: 8080}},
		LivenessProbe:   probe,
		ReadinessProbe:  probe,
		StartupProbe:    probe,
		Lifecycle:       &corev1.Lifecycle{PreStop: &corev1.LifecycleHandler{Sleep: &corev1.SleepAction{Seconds: 5}}},
		SecurityContext: &corev1.SecurityContext{RunAsNonRoot: new(true)},
		Resources:       corev1.ResourceRequirements{Requests: cpuMem(req, "64Mi"), Limits: cpuMem(limit, "64Mi")},
		ResizePolicy: []corev1.ContainerResizePolicy{
			{ResourceName: corev1.ResourceCPU, RestartPolicy: corev1.NotRequired},
		},
	}
}

func cacheFixtureStatus(name, allocated, actual string) corev1.ContainerStatus {
	cs := corev1.ContainerStatus{
		Name:                 name,
		Image:                imgBusybox,
		State:                corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
		LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "OOMKilled"}},
		VolumeMounts:         []corev1.VolumeMountStatus{{Name: volData, MountPath: "/data"}},
	}
	if allocated != "" {
		cs.AllocatedResources = cpuMem(allocated, "64Mi")
	}
	if actual != "" {
		cs.Resources = &corev1.ResourceRequirements{Requests: cpuMem(actual, "64Mi"), Limits: cpuMem(actual, "64Mi")}
	}
	return cs
}

func cacheFixturePod(mutate func(*corev1.Pod)) *corev1.Pod {
	pod := &corev1.Pod{
		Name: "p", Namespace: nsA, UID: "u-1",
		Labels: map[string]string{"tier": "web"},
		Annotations: map[string]string{
			kubeheadroomv1beta1.AnnotationMaxCPU: "3",
			corev1.LastAppliedConfigAnnotation:   `{"kind":"Pod"}`,
		},
		OwnerReferences: []metav1.OwnerReference{{APIVersion: groupApps + "/v1", Kind: kindDaemonSet, Name: "ds"}},
		ManagedFields:   []metav1.ManagedFieldsEntry{{Manager: "kubectl", Operation: metav1.ManagedFieldsOperationApply}},
		Spec: corev1.PodSpec{
			NodeName:                  "n1",
			Containers:                []corev1.Container{cacheFixtureContainer(cApp, "500m", "1")},
			Volumes:                   []corev1.Volume{{Name: volData}},
			Affinity:                  &corev1.Affinity{},
			Tolerations:               []corev1.Toleration{{Key: "k", Operator: corev1.TolerationOpExists}},
			TopologySpreadConstraints: []corev1.TopologySpreadConstraint{{MaxSkew: 1}},
			NodeSelector:              map[string]string{"pool": "a"},
			ImagePullSecrets:          []corev1.LocalObjectReference{{Name: "pull"}},
			SecurityContext:           &corev1.PodSecurityContext{},
		},
		Status: corev1.PodStatus{
			Phase:             corev1.PodRunning,
			QOSClass:          corev1.PodQOSBurstable,
			ContainerStatuses: []corev1.ContainerStatus{cacheFixtureStatus(cApp, "500m", "500m")},
		},
	}
	if mutate != nil {
		mutate(pod)
	}
	return pod
}

// podCacheView is everything the node reconciler derives from a cached pod.
type podCacheView struct {
	Booked       int64
	Input        any
	Containers   []eligibility.ResizableContainer
	Eligible     bool
	OptedOut     bool
	Terminal     bool
	OwnerExcl    bool
	PodLevel     bool
	LimitRange   int64
	Infeasible   bool
	Deferred     bool
	NodeName     string
	StatusAnnote bool
}

func viewOf(pod *corev1.Pod) podCacheView {
	rcs := eligibility.ResizableContainers(pod)
	lr := []corev1.LimitRange{{Spec: corev1.LimitRangeSpec{Limits: []corev1.LimitRangeItem{{
		Type: corev1.LimitTypeContainer, Max: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")},
	}}}}}
	_, annotated := pod.Annotations[kubeheadroomv1beta1.AnnotationStatus]
	return podCacheView{
		Booked:     eligibility.PodBookedCPUMilli(pod),
		Input:      buildPodInput(pod, rcs, true),
		Containers: rcs,
		Eligible:   eligibility.Eligible(pod, rcs),
		OptedOut:   eligibility.OptedOut(pod),
		Terminal:   eligibility.PodTerminal(pod),
		OwnerExcl: eligibility.OwnerExcluded(pod, []kubeheadroomv1beta1.ExcludedOwner{
			{Kind: kindDaemonSet, APIGroup: groupApps},
		}),
		PodLevel:     eligibility.HasPodLevelResources(pod),
		LimitRange:   eligibility.LimitRangeCapMilli(pod, rcs, lr),
		Infeasible:   podResizeInfeasible(pod),
		Deferred:     podResizeDeferred(pod),
		NodeName:     pod.Spec.NodeName,
		StatusAnnote: annotated,
	}
}

// TestStripPodKeepsBooking is the control for the cache transform: a stripped
// pod must book the same CPU and reach every reconciler decision the original
// does, across each shape resourcehelper.PodRequests reads status for.
func TestStripPodKeepsBooking(t *testing.T) {
	sidecar := corev1.ContainerRestartPolicyAlways
	resizing := corev1.PodCondition{Type: corev1.PodResizeInProgress, Status: corev1.ConditionTrue}
	cases := []struct {
		name       string
		mutate     func(*corev1.Pod)
		wantBooked int64
	}{
		{name: "plain", wantBooked: 500},
		{name: "init peak above the app containers", wantBooked: 2000, mutate: func(p *corev1.Pod) {
			p.Spec.InitContainers = []corev1.Container{cacheFixtureContainer("migrate", "2", "2")}
			p.Status.InitContainerStatuses = []corev1.ContainerStatus{cacheFixtureStatus("migrate", "2", "")}
		}},
		{name: "native sidecar with its own resize in flight", wantBooked: 1500, mutate: func(p *corev1.Pod) {
			c := cacheFixtureContainer("proxy", "250m", "500m")
			c.RestartPolicy = &sidecar
			p.Spec.InitContainers = []corev1.Container{c}
			p.Status.InitContainerStatuses = []corev1.ContainerStatus{cacheFixtureStatus("proxy", "1", "1")}
			p.Status.Conditions = []corev1.PodCondition{resizing}
		}},
		{name: "overhead", wantBooked: 750, mutate: func(p *corev1.Pod) {
			p.Spec.Overhead = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("250m")}
		}},
		{name: "pod-level resources", wantBooked: 2000, mutate: func(p *corev1.Pod) {
			p.Spec.Resources = &corev1.ResourceRequirements{Requests: cpuMem("2", "128Mi")}
		}},
		{name: "pod-level shrink in flight", wantBooked: 3000, mutate: func(p *corev1.Pod) {
			p.Spec.Resources = &corev1.ResourceRequirements{Requests: cpuMem("2", "128Mi")}
			p.Status.AllocatedResources = cpuMem("3", "128Mi")
			p.Status.Resources = &corev1.ResourceRequirements{Requests: cpuMem("3", "128Mi")}
			p.Status.Conditions = []corev1.PodCondition{resizing}
		}},
		{name: "pod-level infeasible grow", wantBooked: 2000, mutate: func(p *corev1.Pod) {
			p.Spec.Resources = &corev1.ResourceRequirements{Requests: cpuMem("4", "128Mi")}
			p.Status.AllocatedResources = cpuMem("2", "128Mi")
			p.Status.Resources = &corev1.ResourceRequirements{Requests: cpuMem("1500m", "128Mi")}
			p.Status.Conditions = []corev1.PodCondition{{
				Type: corev1.PodResizePending, Status: corev1.ConditionTrue, Reason: corev1.PodReasonInfeasible,
			}}
		}},
		{name: "cpu resize restarts the container", wantBooked: 500, mutate: func(p *corev1.Pod) {
			p.Spec.Containers[0].ResizePolicy[0].RestartPolicy = corev1.RestartContainer
		}},
		{name: "container shrink in flight", wantBooked: 1000, mutate: func(p *corev1.Pod) {
			p.Status.ContainerStatuses = []corev1.ContainerStatus{cacheFixtureStatus(cApp, "1", "1")}
			p.Status.Conditions = []corev1.PodCondition{resizing}
		}},
		{name: "infeasible grow", wantBooked: 500, mutate: func(p *corev1.Pod) {
			p.Spec.Containers[0].Resources.Requests = cpuMem("4", "64Mi")
			p.Spec.Containers[0].Resources.Limits = cpuMem("4", "64Mi")
			p.Status.Conditions = []corev1.PodCondition{{
				Type: corev1.PodResizePending, Status: corev1.ConditionTrue, Reason: corev1.PodReasonInfeasible,
			}}
		}},
		{name: "deferred grow", wantBooked: 1500, mutate: func(p *corev1.Pod) {
			p.Spec.Containers[0].Resources.Requests = cpuMem("1500m", "64Mi")
			p.Spec.Containers[0].Resources.Limits = cpuMem("2", "64Mi")
			p.Status.Conditions = []corev1.PodCondition{{
				Type: corev1.PodResizePending, Status: corev1.ConditionTrue, Reason: corev1.PodReasonDeferred,
			}}
		}},
		{name: "terminal with the status annotation", wantBooked: 500, mutate: func(p *corev1.Pod) {
			p.Status.Phase = corev1.PodSucceeded
			p.Annotations[kubeheadroomv1beta1.AnnotationStatus] = "{}"
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			original := cacheFixturePod(tc.mutate)
			want := viewOf(original)
			if want.Booked != tc.wantBooked {
				t.Fatalf("fixture books %dm, want %dm: the case no longer exercises its shape", want.Booked, tc.wantBooked)
			}

			obj, err := StripPod(original.DeepCopy())
			if err != nil {
				t.Fatalf("StripPod: %v", err)
			}
			stripped := obj.(*corev1.Pod)
			if got := viewOf(stripped); !reflect.DeepEqual(got, want) {
				t.Errorf("stripped pod diverges from the original:\n got %+v\nwant %+v", got, want)
			}

			again, _ := StripPod(stripped.DeepCopy())
			if !reflect.DeepEqual(again, stripped) {
				t.Error("StripPod is not idempotent")
			}
			c := stripped.Spec.Containers[0]
			if stripped.ManagedFields != nil || stripped.Spec.Volumes != nil || c.Env != nil || c.LivenessProbe != nil ||
				stripped.Status.ContainerStatuses[0].State.Running != nil {
				t.Error("StripPod left a field it should drop")
			}
		})
	}
}

func TestStripPodPassesNonPods(t *testing.T) {
	node := &corev1.Node{Name: "n1"}
	got, err := StripPod(node)
	if err != nil || got != node {
		t.Errorf("StripPod(node) = %v, %v; want the node unchanged", got, err)
	}
}
