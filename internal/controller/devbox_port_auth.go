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
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"

	"golang.org/x/crypto/bcrypt"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

const (
	portAuthDefaultUsername = "devbox"
	portAuthTokenBytes      = 24
	portAuthModeBasicLower  = "basic"
	portAuthModeBearerLower = "bearer"

	portAuthKeyUsername = "username"
	portAuthKeyPassword = "password"
	portAuthKeyHTPasswd = "htpasswd"
	portAuthKeyToken    = "token"
	portAuthKeyTokens   = "tokens"
)

// portAuthSecretName returns the deterministic Secret name for an operator-managed
// per-port gateway authentication Secret.
func portAuthSecretName(boxName, portName string) string {
	return fmt.Sprintf("%s-port-%s-auth", boxName, portName)
}

func portAuthModeAnnotation(auth *devpilotv1alpha1.DevBoxPortAuth) string {
	if auth == nil {
		return ""
	}
	switch auth.Mode {
	case devpilotv1alpha1.PortAuthModeBasic:
		return portAuthModeBasicLower
	case devpilotv1alpha1.PortAuthModeBearer:
		return portAuthModeBearerLower
	default:
		return ""
	}
}

func portAuthStripAuthorization(auth *devpilotv1alpha1.DevBoxPortAuth) bool {
	if auth == nil {
		return false
	}
	if auth.StripAuthorization != nil {
		return *auth.StripAuthorization
	}
	return auth.Mode == devpilotv1alpha1.PortAuthModeBearer
}

func generatePortAuthSecretData(mode string) (map[string][]byte, error) {
	raw := make([]byte, portAuthTokenBytes)
	if _, err := rand.Read(raw); err != nil {
		return nil, fmt.Errorf("generate random credential: %w", err)
	}
	cred := base64.RawURLEncoding.EncodeToString(raw)

	switch mode {
	case devpilotv1alpha1.PortAuthModeBasic:
		hash, err := bcrypt.GenerateFromPassword([]byte(cred), bcrypt.DefaultCost)
		if err != nil {
			return nil, fmt.Errorf("hash basic auth password: %w", err)
		}
		return map[string][]byte{
			portAuthKeyUsername: []byte(portAuthDefaultUsername),
			portAuthKeyPassword: []byte(cred),
			portAuthKeyHTPasswd: fmt.Appendf(nil, "%s:%s\n", portAuthDefaultUsername, string(hash)),
		}, nil
	case devpilotv1alpha1.PortAuthModeBearer:
		return map[string][]byte{
			portAuthKeyToken:  []byte(cred),
			portAuthKeyTokens: fmt.Appendf(nil, "default:%s\n", cred),
		}, nil
	default:
		return nil, fmt.Errorf("unsupported port auth mode %q", mode)
	}
}

func secretHasPortAuthData(sec *corev1.Secret, mode string) bool {
	if sec == nil || len(sec.Data) == 0 {
		return false
	}
	switch mode {
	case devpilotv1alpha1.PortAuthModeBasic:
		return len(sec.Data[portAuthKeyHTPasswd]) > 0 || (len(sec.Data[portAuthKeyUsername]) > 0 && len(sec.Data[portAuthKeyPassword]) > 0)
	case devpilotv1alpha1.PortAuthModeBearer:
		return len(sec.Data[portAuthKeyTokens]) > 0 || len(sec.Data[portAuthKeyToken]) > 0
	default:
		return false
	}
}

// ensurePortAuthSecret resolves the Secret name for port.Auth. When secretRef
// is explicitly configured it returns that name directly; otherwise it creates
// (or preserves) an operator-managed Secret owned by the DevBox.
func (r *DevBoxReconciler) ensurePortAuthSecret(
	ctx context.Context,
	box *devpilotv1alpha1.DevBox,
	port devpilotv1alpha1.DevBoxPort,
) (secretName string, managed bool, err error) {
	if port.Auth == nil || portAuthModeAnnotation(port.Auth) == "" {
		return "", false, nil
	}
	if port.Auth.SecretRef != nil && strings.TrimSpace(port.Auth.SecretRef.Name) != "" {
		return strings.TrimSpace(port.Auth.SecretRef.Name), false, nil
	}

	name := portAuthSecretName(box.Name, port.Name)
	existing := &corev1.Secret{}
	err = r.Get(ctx, types.NamespacedName{Namespace: box.Namespace, Name: name}, existing)
	if err == nil {
		if !isOwnedByDevBox(existing, box) {
			return "", false, fmt.Errorf("secret %s/%s already exists and is not owned by devbox %s", box.Namespace, name, box.Name)
		}
		if secretHasPortAuthData(existing, port.Auth.Mode) {
			return name, true, nil
		}
		data, genErr := generatePortAuthSecretData(port.Auth.Mode)
		if genErr != nil {
			return "", false, genErr
		}
		existing.Data = data
		if existing.Labels == nil {
			existing.Labels = map[string]string{}
		}
		existing.Labels[LabelManagedBy] = ValueManagedBy
		existing.Labels[LabelDevBoxName] = box.Name
		existing.Labels[devpilotv1alpha1.LabelAuthManaged] = annotationValueTrue
		if err := r.Update(ctx, existing); err != nil {
			return "", false, fmt.Errorf("update port auth secret %s: %w", name, err)
		}
		logf.FromContext(ctx).Info("Updated managed port auth Secret", "secret", name, "port", port.Name, "mode", port.Auth.Mode)
		return name, true, nil
	}
	if !isNotFound(err) {
		return "", false, fmt.Errorf("get port auth secret %s: %w", name, err)
	}

	data, genErr := generatePortAuthSecretData(port.Auth.Mode)
	if genErr != nil {
		return "", false, genErr
	}
	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: box.Namespace,
			Labels: map[string]string{
				LabelManagedBy:                    ValueManagedBy,
				LabelDevBoxName:                   box.Name,
				devpilotv1alpha1.LabelAuthManaged: annotationValueTrue,
			},
		},
		Type: corev1.SecretTypeOpaque,
		Data: data,
	}
	if err := controllerutil.SetControllerReference(box, sec, r.Scheme); err != nil {
		return "", false, fmt.Errorf("set owner reference on port auth secret %s: %w", name, err)
	}
	if err := r.Create(ctx, sec); err != nil {
		return "", false, fmt.Errorf("create port auth secret %s: %w", name, err)
	}
	logf.FromContext(ctx).Info("Created managed port auth Secret", "secret", name, "port", port.Name, "mode", port.Auth.Mode)
	return name, true, nil
}

// prunePortAuthSecrets deletes operator-managed port auth Secrets owned by box
// that are no longer referenced by any port.
func (r *DevBoxReconciler) prunePortAuthSecrets(ctx context.Context, box *devpilotv1alpha1.DevBox, keep []string) error {
	var list corev1.SecretList
	if err := r.List(ctx, &list,
		client.InNamespace(box.Namespace),
		client.MatchingLabels{
			LabelManagedBy:                    ValueManagedBy,
			LabelDevBoxName:                   box.Name,
			devpilotv1alpha1.LabelAuthManaged: annotationValueTrue,
		},
	); err != nil {
		return fmt.Errorf("list managed port auth secrets: %w", err)
	}
	var errs []error
	for i := range list.Items {
		sec := &list.Items[i]
		if !isOwnedByDevBox(sec, box) || slices.Contains(keep, sec.Name) {
			continue
		}
		if err := r.Delete(ctx, sec); err != nil && !isNotFound(err) {
			errs = append(errs, fmt.Errorf("delete stale port auth secret %s: %w", sec.Name, err))
			continue
		}
		logf.FromContext(ctx).Info("Deleted stale port auth Secret", "secret", sec.Name)
	}
	return errors.Join(errs...)
}
