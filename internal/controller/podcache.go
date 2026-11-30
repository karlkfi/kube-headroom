package controller

import (
	corev1 "k8s.io/api/core/v1"
)

// StripPod is the pod informer's cache transform (§9.4.3). It drops the fields
// nothing in Headroom reads and keeps everything else, so a new read of a kept
// field needs no change here. It names what to drop rather than what to keep
// because PodBookedCPUMilli reads, through resourcehelper.PodRequests, overhead,
// pod-level resources, init containers and the container and pod resize status;
// a field missing from a keep list would move the booking with no error.
// Objects that are not pods pass through untouched. Idempotent, as client-go
// requires of a transform.
func StripPod(obj any) (any, error) {
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		return obj, nil
	}
	pod.ManagedFields = nil
	delete(pod.Annotations, corev1.LastAppliedConfigAnnotation)

	s := &pod.Spec
	s.Volumes = nil
	s.EphemeralContainers = nil
	s.Affinity = nil
	s.Tolerations = nil
	s.TopologySpreadConstraints = nil
	s.NodeSelector = nil
	s.ImagePullSecrets = nil
	s.SecurityContext = nil
	s.HostAliases = nil
	s.DNSConfig = nil
	s.ReadinessGates = nil
	for i := range s.Containers {
		stripContainer(&s.Containers[i])
	}
	for i := range s.InitContainers {
		stripContainer(&s.InitContainers[i])
	}

	st := &pod.Status
	for i := range st.ContainerStatuses {
		stripContainerStatus(&st.ContainerStatuses[i])
	}
	for i := range st.InitContainerStatuses {
		stripContainerStatus(&st.InitContainerStatuses[i])
	}
	st.EphemeralContainerStatuses = nil
	return pod, nil
}

func stripContainer(c *corev1.Container) {
	c.Command = nil
	c.Args = nil
	c.Env = nil
	c.EnvFrom = nil
	c.VolumeMounts = nil
	c.VolumeDevices = nil
	c.Ports = nil
	c.LivenessProbe = nil
	c.ReadinessProbe = nil
	c.StartupProbe = nil
	c.Lifecycle = nil
	c.SecurityContext = nil
}

func stripContainerStatus(cs *corev1.ContainerStatus) {
	cs.State = corev1.ContainerState{}
	cs.LastTerminationState = corev1.ContainerState{}
	cs.VolumeMounts = nil
	cs.User = nil
	cs.AllocatedResourcesStatus = nil
}
