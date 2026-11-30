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
	"crypto/rand"
	"encoding/hex"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

const (
	// JupyterServicePortName is the Service port that fronts the hosted
	// JupyterLab.
	JupyterServicePortName = "jupyter"
	// DefaultJupyterPort is JupyterLab's own default port.
	DefaultJupyterPort int32 = 8888
	// JupyterSecretSuffix is appended to the DevBox name for the token secret
	// the operator generates when spec.access.jupyter.tokenSecretRef is empty.
	JupyterSecretSuffix = "-jupyter"
	// JupyterTokenKey is the data key inside that secret.
	JupyterTokenKey = "token"
	// JupyterVolumeName is the pod volume that exposes the token.
	JupyterVolumeName = "jupyter-token"
	// JupyterTokenFile is the file name inside that volume. The path must match
	// initroot.JupyterDir, which sits outside /run/devbox so the submount
	// migration carries it into the pivoted root.
	JupyterMountPath = "/run/devbox-jupyter"
	// JupyterTokenFile is the file devbox-init reads the token from.
	JupyterTokenFile = "token"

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

// jupyterEnabled reports whether the pod should host JupyterLab.
func jupyterEnabled(box *devpilotv1alpha1.DevBox) bool {
	return box.Spec.Access.Jupyter != nil && box.Spec.Access.Jupyter.Enabled
}

// jupyterPort is the port JupyterLab listens on, defaulted.
func jupyterPort(box *devpilotv1alpha1.DevBox) int32 {
	if jupyterEnabled(box) && box.Spec.Access.Jupyter.Port != 0 {
		return box.Spec.Access.Jupyter.Port
	}
	return DefaultJupyterPort
}

// jupyterTokenRef resolves where the token comes from: the user's own secret
// when spec.access.jupyter.tokenSecretRef names one, the generated secret
// otherwise. The second result says which of the two it was.
func jupyterTokenRef(box *devpilotv1alpha1.DevBox) (corev1.SecretKeySelector, bool) {
	if jupyterEnabled(box) && box.Spec.Access.Jupyter.TokenSecretRef != nil {
		return *box.Spec.Access.Jupyter.TokenSecretRef, false
	}
	return corev1.SecretKeySelector{
		LocalObjectReference: corev1.LocalObjectReference{Name: box.Name + JupyterSecretSuffix},
		Key:                  JupyterTokenKey,
	}, true
}

// ensureJupyterSecret materializes the token the hosted JupyterLab authenticates
// with. A user supplied secret is only checked, never rewritten: the token is
// theirs.
func (r *DevBoxReconciler) ensureJupyterSecret(ctx context.Context, box *devpilotv1alpha1.DevBox) error {
	if !jupyterEnabled(box) {
		return nil
	}
	log := logf.FromContext(ctx)
	ref, managed := jupyterTokenRef(box)

	if !managed {
		secret := &corev1.Secret{}
		key := client.ObjectKey{Namespace: box.Namespace, Name: ref.Name}
		if err := r.Get(ctx, key, secret); err != nil {
			return fmt.Errorf("get jupyter token secret %s: %w", key.Name, err)
		}
		if _, ok := secret.Data[ref.Key]; !ok {
			// The pod would sit in ContainerCreating with no useful message, so
			// this fails the reconcile instead, where the user can see it.
			return fmt.Errorf("jupyter token secret %s has no key %q", key.Name, ref.Key)
		}
		return nil
	}

	secret := &corev1.Secret{}
	key := client.ObjectKey{Namespace: box.Namespace, Name: ref.Name}
	err := r.Get(ctx, key, secret)
	if isNotFound(err) {
		token := make([]byte, 32)
		if _, err := rand.Read(token); err != nil {
			return fmt.Errorf("generate jupyter token: %w", err)
		}
		secret = &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      key.Name,
				Namespace: key.Namespace,
				Labels:    map[string]string{LabelManagedBy: ValueManagedBy, LabelDevBoxName: box.Name},
			},
			Type: corev1.SecretTypeOpaque,
			Data: map[string][]byte{JupyterTokenKey: []byte(hex.EncodeToString(token))},
		}
		if ownerErr := ctrlSetOwner(secret, box, r.Scheme); ownerErr != nil {
			return fmt.Errorf("set owner reference on secret %s: %w", key.Name, ownerErr)
		}
		if createErr := r.Create(ctx, secret); createErr != nil && !isAlreadyExists(createErr) {
			return fmt.Errorf("create jupyter token secret %s: %w", key.Name, createErr)
		}
		log.Info("Created Jupyter token", "secret", key.Name)
		return nil
	}
	if err != nil {
		return fmt.Errorf("get jupyter token secret %s: %w", key.Name, err)
	}
	if _, ok := secret.Data[JupyterTokenKey]; !ok {
		// Rotating would lock out a browser tab the user already has open, and
		// deleting the secret is the deliberate way to rotate.
		return fmt.Errorf("secret %s has no %s; delete it to issue a new token", key.Name, JupyterTokenKey)
	}
	return nil
}

// jupyterVolume exposes the token to the main container, read-only.
func jupyterVolume(box *devpilotv1alpha1.DevBox) corev1.Volume {
	ref, _ := jupyterTokenRef(box)
	return corev1.Volume{
		Name: JupyterVolumeName,
		VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{
				SecretName:  ref.Name,
				DefaultMode: new(int32(0o400)),
				Items:       []corev1.KeyToPath{{Key: ref.Key, Path: JupyterTokenFile}},
			},
		},
	}
}

// jupyterCommandFlags tell devbox-init to host JupyterLab behind the token.
func jupyterCommandFlags(box *devpilotv1alpha1.DevBox) []string {
	return []string{
		fmt.Sprintf("--jupyter-port=%d", jupyterPort(box)),
		"--jupyter-token-file=" + JupyterMountPath + "/" + JupyterTokenFile,
	}
}

// accessServicePorts lists every port the access Service carries: SSH, the
// hosted JupyterLab and the user's extra ports, in that order. The Service is
// shared so every northbound route (SSH, HTTP or gRPC) resolves the same name.
func accessServicePorts(box *devpilotv1alpha1.DevBox) []corev1.ServicePort {
	ports := make([]corev1.ServicePort, 0, 2+len(box.Spec.Access.Ports))
	if sshEnabled(box) {
		ports = append(ports, corev1.ServicePort{
			Name:        SSHServicePortName,
			Port:        SSHPort,
			TargetPort:  intstr.FromInt32(SSHPort),
			Protocol:    corev1.ProtocolTCP,
			AppProtocol: new(AppProtocolSSH),
		})
	}
	if jupyterEnabled(box) {
		port := jupyterPort(box)
		ports = append(ports, corev1.ServicePort{
			Name:        JupyterServicePortName,
			Port:        port,
			TargetPort:  intstr.FromInt32(port),
			Protocol:    corev1.ProtocolTCP,
			AppProtocol: new(AppProtocolHTTP),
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

// accessService is the Service that fronts every access path into the devbox.
func accessService(box *devpilotv1alpha1.DevBox) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      box.Name,
			Namespace: box.Namespace,
			Labels:    map[string]string{LabelManagedBy: ValueManagedBy, LabelDevBoxName: box.Name},
		},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{LabelDevBoxName: box.Name},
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
