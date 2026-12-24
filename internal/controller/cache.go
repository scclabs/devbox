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
	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

const lastAppliedConfigurationAnnotation = "kubectl.kubernetes.io/last-applied-configuration"

// ManagerCacheOptions builds memory-hardened controller-runtime cache options:
//   - strips ManagedFields and kubectl last-applied-configuration across all cached types,
//   - scopes Pod, PVC, Service, NetworkPolicy, and Job informers to DevBox-managed resources,
//   - strips unused heavy fields from Pods, Nodes, PVCs, Services, and NetworkPolicies,
//   - disables DeepCopy on read-only Node objects to avoid O(N_nodes) copies per reconcile.
//
// Optional CRD types (VolumeSnapshot and Gateway/SSH routes) are added dynamically by
// NewManagerCache via AddOptionalCacheObjects when their CRDs exist in the cluster.
func ManagerCacheOptions() cache.Options {
	managedSelector := labels.SelectorFromSet(labels.Set{LabelManagedBy: ValueManagedBy})
	return cache.Options{
		DefaultTransform: StripObjectMetadata,
		ByObject: map[client.Object]cache.ByObject{
			&corev1.Pod{}: {
				Label:     managedSelector,
				Transform: TransformPod,
			},
			&corev1.Node{}: {
				Transform:             TransformNode,
				UnsafeDisableDeepCopy: new(true),
			},
			&corev1.PersistentVolumeClaim{}: {
				Label:     managedSelector,
				Transform: TransformPVC,
			},
			&corev1.Service{}: {
				Label:     managedSelector,
				Transform: TransformService,
			},
			&networkingv1.NetworkPolicy{}: {
				Label:     managedSelector,
				Transform: TransformNetworkPolicy,
			},
			&batchv1.Job{}: {
				Label:     managedSelector,
				Transform: StripObjectMetadata,
			},
		},
	}
}

// NewManagerCache wraps cache.New to register label-scoped, transformed ByObject
// entries for optional CRDs (VolumeSnapshot and Gateway/SSH routes) only when
// those CRDs are installed in the cluster RESTMapper.
func NewManagerCache(config *rest.Config, opts cache.Options) (cache.Cache, error) {
	AddOptionalCacheObjects(opts.Mapper, &opts)
	return cache.New(config, opts)
}

// AddOptionalCacheObjects registers ByObject scoping and transforms for optional
// CRD types present in mapper so clusters without Gateway API or VolumeSnapshot
// CRDs never fail manager startup while clusters with them keep informers
// strictly scoped to DevBox-managed resources.
func AddOptionalCacheObjects(mapper meta.RESTMapper, opts *cache.Options) {
	if mapper == nil || opts == nil {
		return
	}
	if opts.ByObject == nil {
		opts.ByObject = map[client.Object]cache.ByObject{}
	}
	managedSelector := labels.SelectorFromSet(labels.Set{LabelManagedBy: ValueManagedBy})
	if snapshotAPIAvailable(mapper) {
		opts.ByObject[&snapshotv1.VolumeSnapshot{}] = cache.ByObject{
			Label:     managedSelector,
			Transform: StripObjectMetadata,
		}
	}
	for _, gvk := range []schema.GroupVersionKind{httpRouteGVK, grpcRouteGVK, tcpRouteGVK, sshRouteGVK} {
		if !gvkAvailable(mapper, gvk) {
			continue
		}
		tmpl := &unstructured.Unstructured{}
		tmpl.SetGroupVersionKind(gvk)
		opts.ByObject[tmpl] = cache.ByObject{
			Label:     managedSelector,
			Transform: TransformRoute,
		}
	}
}

// ManagerCacheDisableObjects returns object types that must bypass the informer
// cache (Secrets, ConfigMaps, Events, PVs) so cluster-wide non-managed objects
// are never held in controller memory.
func ManagerCacheDisableObjects() []client.Object {
	return []client.Object{
		&corev1.Secret{},
		&corev1.ConfigMap{},
		&corev1.ServiceAccount{},
		&corev1.Event{},
		&eventsv1.Event{},
		&corev1.PersistentVolume{},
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
				} else {
					metaObj.SetAnnotations(anns)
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
	for i := range pod.Status.Conditions {
		pod.Status.Conditions[i].LastProbeTime = metav1.Time{}
	}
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
		if s.State.Running != nil {
			out[i].State.Running = &corev1.ContainerStateRunning{
				StartedAt: s.State.Running.StartedAt,
			}
		}
		if s.State.Waiting != nil {
			out[i].State.Waiting = &corev1.ContainerStateWaiting{
				Reason:  s.State.Waiting.Reason,
				Message: s.State.Waiting.Message,
			}
		}
		if s.State.Terminated != nil {
			out[i].State.Terminated = &corev1.ContainerStateTerminated{
				Reason:   s.State.Terminated.Reason,
				ExitCode: s.State.Terminated.ExitCode,
				Message:  s.State.Terminated.Message,
			}
		}
		if s.LastTerminationState.Terminated != nil {
			out[i].LastTerminationState.Terminated = &corev1.ContainerStateTerminated{
				Reason:   s.LastTerminationState.Terminated.Reason,
				ExitCode: s.LastTerminationState.Terminated.ExitCode,
				Message:  s.LastTerminationState.Terminated.Message,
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

// TransformNetworkPolicy strips ManagedFields and last-applied-configuration
// from cached NetworkPolicy objects.
func TransformNetworkPolicy(obj any) (any, error) {
	return StripObjectMetadata(obj)
}

// TransformRoute strips ManagedFields, last-applied-configuration, and unused
// status subfields from cached unstructured Gateway/SSH route objects while
// keeping apiVersion, kind, metadata, spec, and status.parents.
func TransformRoute(obj any) (any, error) {
	if _, err := StripObjectMetadata(obj); err != nil {
		return nil, err
	}
	u, ok := obj.(*unstructured.Unstructured)
	if !ok || u.Object == nil {
		return obj, nil
	}
	if statusRaw, exists := u.Object["status"]; exists {
		if statusMap, ok := statusRaw.(map[string]any); ok {
			if parents, hasParents := statusMap["parents"]; hasParents {
				u.Object["status"] = map[string]any{"parents": parents}
			} else {
				delete(u.Object, "status")
			}
		}
	}
	return u, nil
}
