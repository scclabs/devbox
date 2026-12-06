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
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

const (
	// ProtocolHTTP and ProtocolGRPC mirror the DevBoxPort enum.
	ProtocolHTTP = "HTTP"
	ProtocolGRPC = "GRPC"

	// AppProtocol* are the standard appProtocol values advertised on the shared
	// access Service. A northbound gateway builds its routes from them instead
	// of re-deriving the wire protocol from the DevBox spec.
	AppProtocolSSH  = "ssh"
	AppProtocolHTTP = "http"
	AppProtocolGRPC = "grpc"
)

// accessServicePorts lists every port the access Service carries: SSH and the
// user's extra ports, in that order. The Service is shared so every northbound
// route (SSH, HTTP or gRPC) resolves the same name.
func accessServicePorts(box *devpilotv1alpha1.DevBox) []corev1.ServicePort {
	ports := make([]corev1.ServicePort, 0, 1+len(box.Spec.Access.Ports))
	if sshEnabled(box) {
		ports = append(ports, corev1.ServicePort{
			Name:        SSHServicePortName,
			Port:        SSHPort,
			TargetPort:  intstr.FromInt32(SSHPort),
			Protocol:    corev1.ProtocolTCP,
			AppProtocol: new(AppProtocolSSH),
		})
	}
	for _, extra := range box.Spec.Access.Ports {
		protocol := AppProtocolHTTP
		if extra.Protocol == ProtocolGRPC {
			protocol = AppProtocolGRPC
		}
		ports = append(ports, corev1.ServicePort{
			Name:        extra.Name,
			Port:        extra.Port,
			TargetPort:  intstr.FromInt32(extra.Port),
			Protocol:    corev1.ProtocolTCP,
			AppProtocol: new(protocol),
		})
	}
	return ports
}

// accessServiceSelector picks the workload pod only. Commit build and prepull
// pods share the devbox label, so the role label keeps traffic off them.
func accessServiceSelector(box *devpilotv1alpha1.DevBox) map[string]string {
	return map[string]string{LabelDevBoxName: box.Name, LabelPodRole: PodRoleWorkload}
}

// accessService is the Service that fronts every access path into the devbox.
func accessService(box *devpilotv1alpha1.DevBox) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      box.Name,
			Namespace: box.Namespace,
			Labels:    map[string]string{LabelManagedBy: ValueManagedBy, LabelDevBoxName: box.Name},
		},
		Spec: corev1.ServiceSpec{
			Selector: accessServiceSelector(box),
			Ports:    accessServicePorts(box),
		},
	}
}

// ensureAccessService keeps the shared access Service in step with the spec. It
// selects the pod by the DevBox label, so it follows the pod across
// replacements, and it outlives a stop so northbound routes bound to this name
// stay valid.
func (r *DevBoxReconciler) ensureAccessService(ctx context.Context, box *devpilotv1alpha1.DevBox) error {
	log := logf.FromContext(ctx)

	if len(accessServicePorts(box)) == 0 {
		return r.withdrawAccessService(ctx, box)
	}

	wanted := accessService(box)
	existing := &corev1.Service{}
	err := r.Get(ctx, client.ObjectKeyFromObject(wanted), existing)
	if isNotFound(err) {
		if ownerErr := ctrlSetOwner(wanted, box, r.Scheme); ownerErr != nil {
			return fmt.Errorf("set owner reference on service %s: %w", wanted.Name, ownerErr)
		}
		if createErr := r.Create(ctx, wanted); createErr != nil && !isAlreadyExists(createErr) {
			return fmt.Errorf("create service %s: %w", wanted.Name, createErr)
		}
		log.Info("Created access service", "service", wanted.Name, "ports", len(wanted.Spec.Ports))
		return nil
	}
	if err != nil {
		return fmt.Errorf("get service %s: %w", wanted.Name, err)
	}
	if existing.Labels[LabelManagedBy] != ValueManagedBy {
		// A Service the operator did not create is the user's: leaving it alone is
		// the only safe answer, and the gateway reports the missing host key on
		// the route if it does not match.
		return nil
	}
	if equality.Semantic.DeepEqual(existing.Spec.Selector, wanted.Spec.Selector) &&
		equality.Semantic.DeepEqual(existing.Spec.Ports, wanted.Spec.Ports) {
		return nil
	}
	existing.Spec.Selector = wanted.Spec.Selector
	existing.Spec.Ports = wanted.Spec.Ports
	if updateErr := r.Update(ctx, existing); updateErr != nil {
		return fmt.Errorf("update service %s: %w", wanted.Name, updateErr)
	}
	log.Info("Updated access service", "service", wanted.Name, "ports", len(wanted.Spec.Ports))
	return nil
}

// withdrawAccessService removes the operator's Service once no access path
// needs it any more.
func (r *DevBoxReconciler) withdrawAccessService(ctx context.Context, box *devpilotv1alpha1.DevBox) error {
	log := logf.FromContext(ctx)
	key := client.ObjectKey{Namespace: box.Namespace, Name: box.Name}

	svc := &corev1.Service{}
	switch err := r.Get(ctx, key, svc); {
	case err == nil:
		// Only the operator's own Service is removed: one the user created under
		// the same name is theirs, and deleting it would take their traffic.
		if svc.Labels[LabelManagedBy] != ValueManagedBy {
			return nil
		}
		if delErr := r.Delete(ctx, svc); delErr != nil && !isNotFound(delErr) {
			return fmt.Errorf("delete service %s: %w", svc.Name, delErr)
		}
		log.Info("Deleted access service", "service", svc.Name)
	case isNotFound(err):
	default:
		return fmt.Errorf("get service %s: %w", key.Name, err)
	}
	return nil
}

// ensureWorkloadRoleLabel labels a pod created before the access Service
// selected on the role, so an upgrade does not drop its endpoints until the
// next restart.
func (r *DevBoxReconciler) ensureWorkloadRoleLabel(ctx context.Context, box *devpilotv1alpha1.DevBox, pod *corev1.Pod) error {
	if pod == nil || pod.DeletionTimestamp != nil || pod.Labels[LabelPodRole] == PodRoleWorkload {
		return nil
	}
	if !isOwnedByDevBox(pod, box) {
		return nil
	}
	before := pod.DeepCopy()
	if pod.Labels == nil {
		pod.Labels = map[string]string{}
	}
	pod.Labels[LabelPodRole] = PodRoleWorkload
	if err := r.Patch(ctx, pod, client.MergeFrom(before)); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("label pod %s: %w", pod.Name, err)
	}
	logf.FromContext(ctx).Info("Labeled DevBox pod as workload", "pod", pod.Name)
	return nil
}
