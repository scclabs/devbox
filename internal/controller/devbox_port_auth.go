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
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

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
	maxPortAuthCacheEntries = 16_384
	portAuthCacheTTL        = 5 * time.Minute

	portAuthKeyUsername = "username"
	portAuthKeyPassword = "password"
	portAuthKeyHTPasswd = "htpasswd"
	portAuthKeyToken    = "token"
	portAuthKeyTokens   = "tokens"
)

type portAuthCacheEntry struct {
	managedSecrets map[string]string // secretName -> auth mode
	prunedEmpty    bool
	prunedVerified bool
	cachedAt       time.Time
}

func (r *DevBoxReconciler) portAuthSecretCache() *boundedLRU[types.UID, portAuthCacheEntry] {
	r.portAuthCacheOnce.Do(func() {
		r.portAuthCache = newBoundedLRU[types.UID, portAuthCacheEntry](maxPortAuthCacheEntries)
	})
	return r.portAuthCache
}

func (r *DevBoxReconciler) clearPortAuthSecretCache(box *devpilotv1alpha1.DevBox) {
	if r == nil || box == nil || box.UID == "" {
		return
	}
	r.portAuthSecretCache().Delete(box.UID)
}

// portAuthSecretName returns the deterministic Secret name for an operator-managed
// per-port gateway authentication Secret. When portName contains "-port-", starts
// with "port-", boxName ends with "-port", or the plain form exceeds Kubernetes'
// 253-character DNS subdomain limit, a 6-hex disambiguating hash is appended
// before "-auth" to prevent hyphen collisions.
func portAuthSecretName(boxName, portName string) string {
	candidate := fmt.Sprintf("%s-port-%s-auth", boxName, portName)
	if len(candidate) <= 253 &&
		!strings.Contains(portName, "-port-") &&
		!strings.HasPrefix(portName, "port-") &&
		!strings.HasSuffix(boxName, "-port") {
		return candidate
	}
	sum := sha256.Sum256([]byte(boxName + "\x00" + portName))
	suffix := "-" + hex.EncodeToString(sum[:3]) + "-auth"
	prefix := boxName + "-port-" + portName
	maxPrefix := 253 - len(suffix)
	if len(prefix) > maxPrefix {
		prefix = strings.TrimRight(prefix[:maxPrefix], "-.")
	}
	return prefix + suffix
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

// validatePortAuthSecretRef verifies that an explicit user-configured
// ports[].auth.secretRef does not point to an operator-managed Secret, the
// operator's RegistrySecret, or a non-Opaque Kubernetes Secret (such as a
// ServiceAccount token or TLS private key).
func (r *DevBoxReconciler) validatePortAuthSecretRef(
	ctx context.Context, box *devpilotv1alpha1.DevBox, secName string,
) error {
	if err := r.validateManagedSecretRef(ctx, box.Namespace, secName, "access.ports[].auth.secretRef", "spec.access.ports[].auth.secretRef"); err != nil {
		return err
	}
	if r.reader() == nil {
		return nil
	}
	sec := &corev1.Secret{}
	if err := r.reader().Get(ctx, types.NamespacedName{Namespace: box.Namespace, Name: secName}, sec); err == nil {
		if sec.Type != "" && sec.Type != corev1.SecretTypeOpaque {
			return fmt.Errorf("access.ports[].auth.secretRef %q has unsupported Secret type %q; only Opaque Secrets are allowed", secName, sec.Type)
		}
	} else if !isNotFound(err) {
		return fmt.Errorf("verify port auth secret %s/%s: %w", box.Namespace, secName, err)
	}
	return nil
}

// ensurePortAuthSecret resolves the Secret name for port.Auth. When secretRef
// is explicitly configured it validates and returns that name directly; otherwise
// it creates (or preserves) an operator-managed Secret owned by the DevBox.
func (r *DevBoxReconciler) ensurePortAuthSecret(
	ctx context.Context,
	box *devpilotv1alpha1.DevBox,
	port devpilotv1alpha1.DevBoxPort,
) (secretName string, managed bool, err error) {
	if port.Auth == nil || portAuthModeAnnotation(port.Auth) == "" {
		return "", false, nil
	}
	if port.Auth.SecretRef != nil && strings.TrimSpace(port.Auth.SecretRef.Name) != "" {
		secName := strings.TrimSpace(port.Auth.SecretRef.Name)
		if err := r.validatePortAuthSecretRef(ctx, box, secName); err != nil {
			return "", false, err
		}
		return secName, false, nil
	}

	name := portAuthSecretName(box.Name, port.Name)
	if box.UID != "" && box.Status.ObservedGeneration == box.Generation {
		if cached, ok := r.portAuthSecretCache().Get(box.UID); ok {
			if !cached.cachedAt.IsZero() && time.Since(cached.cachedAt) < portAuthCacheTTL &&
				cached.managedSecrets[name] == port.Auth.Mode {
				return name, true, nil
			}
		}
	}
	existing := &corev1.Secret{}
	err = r.Get(ctx, types.NamespacedName{Namespace: box.Namespace, Name: name}, existing)
	if err == nil {
		if !isOwnedByDevBox(existing, box) {
			return "", false, fmt.Errorf("secret %s/%s already exists and is not owned by devbox %s", box.Namespace, name, box.Name)
		}
		if secretHasPortAuthData(existing, port.Auth.Mode) &&
			existing.Labels[devpilotv1alpha1.LabelAuthCredentials] == annotationValueTrue {
			r.recordPortAuthSecretCache(box.UID, name, port.Auth.Mode)
			return name, true, nil
		}
		if !secretHasPortAuthData(existing, port.Auth.Mode) {
			data, genErr := generatePortAuthSecretData(port.Auth.Mode)
			if genErr != nil {
				return "", false, genErr
			}
			existing.Data = data
		}
		if existing.Labels == nil {
			existing.Labels = map[string]string{}
		}
		existing.Labels[LabelManagedBy] = ValueManagedBy
		existing.Labels[LabelDevBoxName] = box.Name
		existing.Labels[devpilotv1alpha1.LabelAuthManaged] = annotationValueTrue
		existing.Labels[devpilotv1alpha1.LabelAuthCredentials] = annotationValueTrue
		if err := r.Update(ctx, existing); err != nil {
			return "", false, fmt.Errorf("update port auth secret %s: %w", name, err)
		}
		r.recordPortAuthSecretCache(box.UID, name, port.Auth.Mode)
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
				LabelManagedBy:                        ValueManagedBy,
				LabelDevBoxName:                       box.Name,
				devpilotv1alpha1.LabelAuthManaged:     annotationValueTrue,
				devpilotv1alpha1.LabelAuthCredentials: annotationValueTrue,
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
	r.recordPortAuthSecretCache(box.UID, name, port.Auth.Mode)
	logf.FromContext(ctx).Info("Created managed port auth Secret", "secret", name, "port", port.Name, "mode", port.Auth.Mode)
	return name, true, nil
}

func (r *DevBoxReconciler) recordPortAuthSecretCache(uid types.UID, secretName, mode string) {
	if uid == "" {
		return
	}
	cache := r.portAuthSecretCache()
	entry, _ := cache.Get(uid)
	next := portAuthCacheEntry{
		managedSecrets: make(map[string]string, len(entry.managedSecrets)+1),
		prunedEmpty:    false,
		prunedVerified: entry.prunedVerified,
		cachedAt:       time.Now(),
	}
	maps.Copy(next.managedSecrets, entry.managedSecrets)
	next.managedSecrets[secretName] = mode
	cache.Set(uid, next)
}

// prunePortAuthSecrets deletes operator-managed port auth Secrets owned by box
// that are no longer referenced by any port. When the DevBox has already been
// verified to own zero managed port-auth Secrets (or its active set matches the
// previously verified cached set), the uncached SecretList API call is skipped.
func (r *DevBoxReconciler) prunePortAuthSecrets(ctx context.Context, box *devpilotv1alpha1.DevBox, keep []string) error {
	if box.UID != "" {
		if cached, ok := r.portAuthSecretCache().Get(box.UID); ok {
			if len(keep) == 0 && cached.prunedEmpty {
				return nil
			}
			if len(keep) > 0 && cached.prunedVerified && len(keep) == len(cached.managedSecrets) {
				allMatch := true
				for _, name := range keep {
					if _, exists := cached.managedSecrets[name]; !exists {
						allMatch = false
						break
					}
				}
				if allMatch {
					return nil
				}
			}
		}
	}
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
	if len(errs) == 0 && box.UID != "" {
		cache := r.portAuthSecretCache()
		entry, _ := cache.Get(box.UID)
		next := portAuthCacheEntry{
			managedSecrets: make(map[string]string, len(keep)),
			prunedEmpty:    len(keep) == 0,
			prunedVerified: true,
			cachedAt:       entry.cachedAt,
		}
		for _, name := range keep {
			if mode, ok := entry.managedSecrets[name]; ok {
				next.managedSecrets[name] = mode
			} else {
				next.managedSecrets[name] = ""
			}
		}
		cache.Set(box.UID, next)
	}
	return errors.Join(errs...)
}
