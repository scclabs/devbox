/*
Copyright 2026 scclabs.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

const lastAppliedConfigurationAnnotation = "kubectl.kubernetes.io/last-applied-configuration"

// ManagerCacheOptions builds memory-hardened controller-runtime cache options:
//   - strips ManagedFields and kubectl last-applied-configuration across all cached types,
//   - strips unused heavy fields from Pods, Nodes, PVCs, Services, and PVs,
//   - filters cluster Jobs to DevBox-managed build Jobs only,
//   - disables DeepCopy on read-only Node objects to avoid O(N_nodes) copies per reconcile.
func ManagerCacheOptions() cache.Options {
	managedSelector := labels.SelectorFromSet(labels.Set{LabelManagedBy: ValueManagedBy})
	return cache.Options{
		DefaultTransform: StripObjectMetadata,
		ByObject: map[client.Object]cache.ByObject{
			&corev1.Pod{}: {
				Transform: TransformPod,
			},
			&corev1.Node{}: {
				Transform:             TransformNode,
				UnsafeDisableDeepCopy: new(true),
			},
			&corev1.PersistentVolumeClaim{}: {
				Transform: TransformPVC,
			},
			&corev1.Service{}: {
				Transform: TransformService,
			},
			&corev1.PersistentVolume{}: {
				Transform: TransformPV,
			},
			&batchv1.Job{}: {
				Label:     managedSelector,
				Transform: StripObjectMetadata,
			},
		},
	}
}

// ManagerCacheDisableObjects returns object types that must bypass the informer
// cache (Secrets, ConfigMaps, Events) so cluster-wide Secrets/ConfigMaps/Events
// are never held in controller memory.
func ManagerCacheDisableObjects() []client.Object {
	return []client.Object{
		&corev1.Secret{},
		&corev1.ConfigMap{},
		&corev1.Event{},
		&eventsv1.Event{},
	}
}

// StripObjectMetadata drops ManagedFields and kubectl last-applied-configuration
// from any cached Kubernetes object.
func StripObjectMetadata(obj any) (any, error) {
	if metaObj, ok := obj.(metav1.Object); ok {
		metaObj.SetManagedFields(nil)
		if anns := metaObj.GetAnnotations(); len(anns) > 0 {
			if _, exists := anns[lastAppliedConfigurationAnnotation]; exists {
				delete(anns, lastAppliedConfigurationAnnotation)
				if len(anns) == 0 {
					metaObj.SetAnnotations(nil)
				}
			}
		}
	}
	return obj, nil
}

// TransformPod strips unused Pod spec/status fields (Env, VolumeMounts,
// InitContainers, Volumes, Tolerations, Affinity, container IDs, etc.) while
// preserving every field read by the DevBox, DevBoxCommit, and ImagePrewarm
// controllers.
func TransformPod(obj any) (any, error) {
	if _, err := StripObjectMetadata(obj); err != nil {
		return nil, err
	}
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		return obj, nil
	}
	if len(pod.Annotations) > 0 {
		var kept map[string]string
		for _, k := range []string{
			AnnotationSpecHash,
			devpilotv1alpha1.AnnotationOverlayReset,
			devpilotv1alpha1.AnnotationOverlayMount,
			AnnotationPrewarmNode,
		} {
			if v, exists := pod.Annotations[k]; exists {
				if kept == nil {
					kept = make(map[string]string, 4)
				}
				kept[k] = v
			}
		}
		pod.Annotations = kept
	}
	pod.Finalizers = nil

	pod.Spec.InitContainers = nil
	pod.Spec.EphemeralContainers = nil
	pod.Spec.Volumes = nil
	pod.Spec.Tolerations = nil
	pod.Spec.Affinity = nil
	pod.Spec.ImagePullSecrets = nil
	pod.Spec.NodeSelector = nil
	pod.Spec.TopologySpreadConstraints = nil
	pod.Spec.SecurityContext = nil
	pod.Spec.DNSConfig = nil
	pod.Spec.HostAliases = nil
	pod.Spec.ReadinessGates = nil
	for i := range pod.Spec.Containers {
		c := &pod.Spec.Containers[i]
		pod.Spec.Containers[i] = corev1.Container{
			Name:      c.Name,
			Image:     c.Image,
			Command:   c.Command,
			Resources: c.Resources,
		}
	}

	pod.Status.PodIP = ""
	pod.Status.PodIPs = nil
	pod.Status.HostIP = ""
	pod.Status.HostIPs = nil
	pod.Status.NominatedNodeName = ""
	pod.Status.QOSClass = ""
	pod.Status.EphemeralContainerStatuses = nil
	pod.Status.ResourceClaimStatuses = nil
	pod.Status.InitContainerStatuses = trimContainerStatuses(pod.Status.InitContainerStatuses)
	pod.Status.ContainerStatuses = trimContainerStatuses(pod.Status.ContainerStatuses)
	return pod, nil
}

func trimContainerStatuses(in []corev1.ContainerStatus) []corev1.ContainerStatus {
	if len(in) == 0 {
		return nil
	}
	out := make([]corev1.ContainerStatus, len(in))
	for i := range in {
		s := &in[i]
		out[i] = corev1.ContainerStatus{
			Name:  s.Name,
			Ready: s.Ready,
		}
		if s.State.Waiting != nil {
			out[i].State.Waiting = &corev1.ContainerStateWaiting{
				Reason:  s.State.Waiting.Reason,
				Message: s.State.Waiting.Message,
			}
		}
		if s.State.Terminated != nil {
			out[i].State.Terminated = &corev1.ContainerStateTerminated{
				Message: s.State.Terminated.Message,
			}
		}
		if s.LastTerminationState.Terminated != nil {
			out[i].LastTerminationState.Terminated = &corev1.ContainerStateTerminated{
				Message: s.LastTerminationState.Terminated.Message,
			}
		}
	}
	return out
}

// TransformNode strips heavy unused Node fields (Allocatable, Capacity,
// Addresses, NodeInfo, VolumesInUse, Annotations, PodCIDRs, image SizeBytes)
// while keeping Labels, Taints, Unschedulable, NodeReady condition, and Image names.
func TransformNode(obj any) (any, error) {
	if _, err := StripObjectMetadata(obj); err != nil {
		return nil, err
	}
	node, ok := obj.(*corev1.Node)
	if !ok {
		return obj, nil
	}
	node.Annotations = nil
	node.Finalizers = nil

	node.Spec = corev1.NodeSpec{
		Unschedulable: node.Spec.Unschedulable,
		Taints:        node.Spec.Taints,
	}

	var readyCond []corev1.NodeCondition
	for i := range node.Status.Conditions {
		if node.Status.Conditions[i].Type == corev1.NodeReady {
			c := node.Status.Conditions[i]
			c.LastHeartbeatTime = metav1.Time{}
			readyCond = []corev1.NodeCondition{c}
			break
		}
	}
	imgs := node.Status.Images
	for i := range imgs {
		imgs[i].SizeBytes = 0
	}
	node.Status = corev1.NodeStatus{
		Conditions: readyCond,
		Images:     imgs,
	}
	return node, nil
}

// TransformPVC strips heavy unused PVC status subfields while preserving
// annotations (CSI/provisioner state) and Status.Capacity (checked by predicates).
func TransformPVC(obj any) (any, error) {
	if _, err := StripObjectMetadata(obj); err != nil {
		return nil, err
	}
	pvc, ok := obj.(*corev1.PersistentVolumeClaim)
	if !ok {
		return obj, nil
	}
	pvc.Status = corev1.PersistentVolumeClaimStatus{
		Phase:    pvc.Status.Phase,
		Capacity: pvc.Status.Capacity,
	}
	return pvc, nil
}

// TransformService strips heavy unused Service status while preserving
// annotations (e.g. cloud load-balancer / ingress annotations).
func TransformService(obj any) (any, error) {
	if _, err := StripObjectMetadata(obj); err != nil {
		return nil, err
	}
	svc, ok := obj.(*corev1.Service)
	if !ok {
		return obj, nil
	}
	svc.Status = corev1.ServiceStatus{}
	return svc, nil
}

// TransformPV strips unused PersistentVolume fields, preserving only Spec.CSI.
func TransformPV(obj any) (any, error) {
	if _, err := StripObjectMetadata(obj); err != nil {
		return nil, err
	}
	pv, ok := obj.(*corev1.PersistentVolume)
	if !ok {
		return obj, nil
	}
	pv.Annotations = nil
	pv.Finalizers = nil
	pv.Status = corev1.PersistentVolumeStatus{}
	pv.Spec = corev1.PersistentVolumeSpec{
		PersistentVolumeSource: corev1.PersistentVolumeSource{
			CSI: pv.Spec.CSI,
		},
	}
	return pv, nil
}
