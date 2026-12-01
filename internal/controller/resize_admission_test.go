package controller

import (
	"encoding/json"
	"fmt"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// resizeProbeNS holds the throwaway pods awaitResizeAdmission binds to new nodes.
const resizeProbeNS = "resize-admission-probe"

// createNode creates node with its status, which node create keeps, and returns
// once resize admission sees its allocatable.
func createNode(node *corev1.Node) {
	Expect(k8sClient.Create(ctx, node)).To(Succeed())
	awaitResizeAdmission(node.Name, node.Status.Allocatable)
}

// awaitResizeAdmission returns once a resize up to allocatable on the named node
// is admitted. The apiserver's PodResizeValidator reads nodes from its own
// informer, which can lag the write that created them, and until it catches up
// every resize there is refused with "node didn't have enough allocatable
// resources". A GET cannot see that lag, so a dry-run resize asks the validator.
func awaitResizeAdmission(node string, allocatable corev1.ResourceList) {
	probe := createResizeProbe(node, allocatable)
	defer func() {
		Expect(k8sClient.Delete(ctx, probe, client.GracePeriodSeconds(0))).To(Succeed())
	}()
	Eventually(func() error {
		err := dryRunResize(probe, allocatable)
		if err != nil && !apierrors.IsForbidden(err) {
			return StopTrying("probe resize failed outside admission").Wrap(err)
		}
		return err
	}).WithTimeout(30 * time.Second).WithPolling(20 * time.Millisecond).Should(Succeed())
}

// createResizeProbe binds a Burstable pod requesting a sliver of each resizable
// resource in allocatable to node.
func createResizeProbe(node string, allocatable corev1.ResourceList) *corev1.Pod {
	err := k8sClient.Create(ctx, &corev1.Namespace{Name: resizeProbeNS})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		Expect(err).NotTo(HaveOccurred())
	}
	requests := corev1.ResourceList{}
	if _, ok := allocatable[corev1.ResourceCPU]; ok {
		requests[corev1.ResourceCPU] = resource.MustParse("1m")
	}
	if _, ok := allocatable[corev1.ResourceMemory]; ok {
		requests[corev1.ResourceMemory] = resource.MustParse("1Mi")
	}
	pod := &corev1.Pod{
		Name:      "probe-" + node,
		Namespace: resizeProbeNS,
		Spec: corev1.PodSpec{
			NodeName: node,
			Containers: []corev1.Container{{
				Name: cApp, Image: imgBusybox,
				Resources: corev1.ResourceRequirements{Requests: requests},
			}},
		},
	}
	Expect(k8sClient.Create(ctx, pod)).To(Succeed())
	return pod
}

// dryRunResize asks the resize subresource to admit requests on the probe's
// container without storing them.
func dryRunResize(probe *corev1.Pod, requests corev1.ResourceList) error {
	reqs, err := json.Marshal(requests)
	if err != nil {
		return err
	}
	data := fmt.Sprintf(`{"spec":{"containers":[{"name":%q,"resources":{"requests":%s}}]}}`,
		probe.Spec.Containers[0].Name, reqs)
	return k8sClient.SubResource("resize").Patch(ctx, probe.DeepCopy(),
		client.RawPatch(types.StrategicMergePatchType, []byte(data)), client.DryRunAll)
}

var _ = Describe("awaitResizeAdmission", func() {
	It("returns only once the validator sees the node's allocatable", func() {
		name := nextNode()
		Expect(k8sClient.Create(ctx, &corev1.Node{Name: name})).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, &corev1.Node{Name: name})).To(Succeed()) })
		cpu := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}

		By("a resize ahead of the allocatable write is refused")
		probe := createResizeProbe(name, cpu)
		err := dryRunResize(probe, cpu)
		Expect(apierrors.IsForbidden(err)).To(BeTrue(), "got: %v", err)
		Expect(err.Error()).To(ContainSubstring("node didn't have enough allocatable resources"))
		Expect(k8sClient.Delete(ctx, probe, client.GracePeriodSeconds(0))).To(Succeed())

		By("the wait outlasts an allocatable write that lands later")
		var writing atomic.Bool
		go func() {
			defer GinkgoRecover()
			time.Sleep(500 * time.Millisecond)
			var node corev1.Node
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, &node)).To(Succeed())
			node.Status.Allocatable = cpu
			writing.Store(true)
			Expect(k8sClient.Status().Update(ctx, &node)).To(Succeed())
		}()
		awaitResizeAdmission(name, cpu)
		Expect(writing.Load()).To(BeTrue(), "returned before allocatable was written")
	})
})
