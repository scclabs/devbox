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
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

const (
	// BuildNamespaceSuffixDefault is appended to a project namespace to name the
	// namespace that holds the durable copy of its push credential and runs
	// isolated DevBoxCommit build Jobs.
	BuildNamespaceSuffixDefault = "-build"

	// CommitRegistrySuffix was previously appended to the commit name for a
	// short-lived credential copy in the project namespace. Retained only to
	// clean up any pre-upgrade copies.
	CommitRegistrySuffix = "-registry"

	// LabelProjectNS records the project namespace a durable copy or isolated
	// build resource belongs to.
	LabelProjectNS = "devbox.scclabs.dev/project-namespace"
	// LabelCredential records the credential a copy was made from.
	LabelCredential = "devbox.scclabs.dev/credential"
	// AnnotationCredentialSource records where the durable copy lives.
	AnnotationCredentialSource = "devbox.scclabs.dev/credential-source"
)

// buildNamespace is the project's build namespace, or empty when credential
// isolation is off.
func (r *DevBoxCommitReconciler) buildNamespace(commit *devpilotv1alpha1.DevBoxCommit) string {
	suffix := r.Config.BuildNamespaceSuffixMode()
	if suffix == "" {
		return ""
	}
	return commit.Namespace + suffix
}

// useIsolatedBuildNamespace reports whether this commit must execute in the
// isolated <project><suffix> build namespace so the push credential never
// enters the tenant namespace.
func (r *DevBoxCommitReconciler) useIsolatedBuildNamespace(commit *devpilotv1alpha1.DevBoxCommit) bool {
	return r.Config.RegistrySecret != "" && r.buildNamespace(commit) != ""
}

// jobNamespace returns the namespace where this commit's build Job runs.
func (r *DevBoxCommitReconciler) jobNamespace(commit *devpilotv1alpha1.DevBoxCommit) string {
	if r.useIsolatedBuildNamespace(commit) {
		return r.buildNamespace(commit)
	}
	return commit.Namespace
}

// buildSnapshotContentName returns a globally unique, RFC 1123-valid cluster
// name for the static VolumeSnapshotContent bridging a commit's source
// snapshot into the isolated build namespace.
func buildSnapshotContentName(commit *devpilotv1alpha1.DevBoxCommit) string {
	sum := sha256.Sum256([]byte(commit.Namespace + "\x00" + commit.Name))
	suffix := "-" + hex.EncodeToString(sum[:6])
	prefix := "devbox-snap-" + publishedDNSBase(commit.Namespace+"-"+commit.Name)
	const maxLen = 63
	if maxPrefix := maxLen - len(suffix); len(prefix) > maxPrefix {
		prefix = strings.TrimRight(prefix[:maxPrefix], "-")
	}
	return prefix + suffix
}

// syncRegistryCredential ensures the push credential is available in the build
// Job's namespace and returns its Secret name, or empty when the operator
// pushes without one.
//
// A project member holds get, list and watch on secrets in their own
// namespace, so when credential isolation is enabled (--build-namespace-suffix
// non-empty), the durable push secret is kept strictly in <project><suffix>
// and the build Job runs there over a cross-namespace VolumeSnapshotContent
// clone. No push credential is ever created in the project namespace.
func (r *DevBoxCommitReconciler) syncRegistryCredential(
	ctx context.Context, commit *devpilotv1alpha1.DevBoxCommit,
) (string, error) {
	if r.Config.RegistrySecret == "" {
		return "", nil
	}
	suffix := r.Config.BuildNamespaceSuffixMode()
	if suffix == "" {
		// Isolation is explicitly off: mount the project-namespace secret directly.
		return r.Config.RegistrySecret, nil
	}
	namespace, err := validateBuildNamespaceName(commit.Namespace, suffix)
	if err != nil {
		return "", err
	}

	if err := r.ensureBuildNamespace(ctx, namespace, commit.Namespace); err != nil {
		return "", err
	}
	source, err := r.readRegistryCredential(ctx, commit.Namespace, namespace)
	if err != nil {
		return "", err
	}
	// If the authoritative secret already lives in the build namespace, mount
	// it in place without rewriting its metadata. Otherwise (when
	// --commit-allow-legacy-project-secret is explicitly enabled) mirror the
	// project-namespace dockerconfig secret into the build namespace.
	if source.Namespace != namespace {
		durable := credentialCopy(namespace, source.Name, source, map[string]string{
			LabelManagedBy:  ValueManagedBy,
			LabelProjectNS:  commit.Namespace,
			LabelCredential: source.Name,
		}, nil)
		if err := r.upsertCredential(ctx, durable); err != nil {
			return "", err
		}
	}
	return source.Name, nil
}

// readRegistryCredential finds the push credential, strictly preferring the
// isolated build namespace so a tenant cannot shadow the authoritative push
// secret from their own namespace. Fallback to the project namespace is enabled
// only when --commit-allow-legacy-project-secret is explicitly true.
func (r *DevBoxCommitReconciler) readRegistryCredential(
	ctx context.Context, projectNamespace, buildNamespace string,
) (*corev1.Secret, error) {
	source := &corev1.Secret{}
	buildKey := types.NamespacedName{Namespace: buildNamespace, Name: r.Config.RegistrySecret}
	err := r.reader().Get(ctx, buildKey, source)
	if err == nil {
		return source, nil
	}
	if !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("read registry secret %s: %w", buildKey, err)
	}
	if !r.Config.CommitAllowLegacyProjectSecret {
		return nil, fmt.Errorf("%w: registry secret %s does not exist in isolated build namespace %s "+
			"(provision it in %s or enable --commit-allow-legacy-project-secret)",
			errRegistryCredentialPermanent, r.Config.RegistrySecret, buildNamespace, buildNamespace)
	}
	projectKey := types.NamespacedName{Namespace: projectNamespace, Name: r.Config.RegistrySecret}
	if err := r.reader().Get(ctx, projectKey, source); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("%w: registry secret %s does not exist in %s or %s",
				errRegistryCredentialPermanent, r.Config.RegistrySecret, buildNamespace, projectNamespace)
		}
		return nil, fmt.Errorf("read registry secret %s: %w", projectKey, err)
	}
	if source.Type != corev1.SecretTypeDockerConfigJson {
		return nil, fmt.Errorf("%w: legacy project registry secret %s has unsupported type %q; expected %s",
			errRegistryCredentialPermanent, projectKey, source.Type, corev1.SecretTypeDockerConfigJson)
	}
	return source, nil
}

// credentialCopy renders a secret carrying the source payload. Only the payload
// travels: annotations on the source can name the helm release that installed
// it, and a copy wearing that release's metadata would be adopted by a later
// upgrade of the source release.
func credentialCopy(
	namespace, name string, source *corev1.Secret, labels, annotations map[string]string,
) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:   namespace,
			Name:        name,
			Labels:      labels,
			Annotations: annotations,
		},
		Type: source.Type,
		Data: source.Data,
	}
}

// ensureBuildNamespace creates the build namespace on first use and strictly
// verifies ownership labels so an unrelated pre-existing namespace can never
// be used as an isolated commit target.
func (r *DevBoxCommitReconciler) ensureBuildNamespace(ctx context.Context, name, projectNamespace string) error {
	if len(name) > 63 || len(validation.IsDNS1123Label(name)) > 0 {
		return fmt.Errorf("%w: invalid build namespace name %q", errRegistryCredentialPermanent, name)
	}
	ns := &corev1.Namespace{}
	err := r.reader().Get(ctx, types.NamespacedName{Name: name}, ns)
	if apierrors.IsNotFound(err) {
		created := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: name,
				Labels: map[string]string{
					LabelManagedBy: ValueManagedBy,
					LabelProjectNS: projectNamespace,
				},
			},
		}
		if createErr := r.Create(ctx, created); createErr != nil {
			if apierrors.IsAlreadyExists(createErr) {
				if getErr := r.reader().Get(ctx, types.NamespacedName{Name: name}, ns); getErr != nil {
					return fmt.Errorf("get build namespace %s: %w", name, getErr)
				}
			} else {
				return fmt.Errorf("create build namespace %s: %w", name, createErr)
			}
		} else {
			ns = created
			logf.FromContext(ctx).Info("Created build namespace", "namespace", name, "project", projectNamespace)
		}
	} else if err != nil {
		return fmt.Errorf("get build namespace %s: %w", name, err)
	}

	if !ns.DeletionTimestamp.IsZero() {
		return fmt.Errorf("build namespace %s is terminating", name)
	}
	if ns.Labels[LabelManagedBy] != ValueManagedBy || ns.Labels[LabelProjectNS] != projectNamespace {
		return fmt.Errorf("%w: build namespace %s is not labeled as managed by devbox for project %s",
			errResourceNotOwned, name, projectNamespace)
	}
	return ensureBuildNamespaceNetworkPolicy(ctx, r.Client, r.reader(), name, r.Config)
}

// upsertCredential writes a credential copy, replacing an existing one whose
// payload or type drifted from the source. Immutable secrets are replaced via
// Delete + Create.
func (r *DevBoxCommitReconciler) upsertCredential(ctx context.Context, desired *corev1.Secret) error {
	existing := &corev1.Secret{}
	err := r.reader().Get(ctx, client.ObjectKeyFromObject(desired), existing)
	switch {
	case apierrors.IsNotFound(err):
		if createErr := r.Create(ctx, desired); createErr != nil && !apierrors.IsAlreadyExists(createErr) {
			return fmt.Errorf("create credential copy %s/%s: %w", desired.Namespace, desired.Name, createErr)
		}
		return nil
	case err != nil:
		return fmt.Errorf("get credential copy %s/%s: %w", desired.Namespace, desired.Name, err)
	}

	if existing.Labels[LabelManagedBy] != ValueManagedBy {
		// Never overwrite an unmanaged secret.
		return fmt.Errorf("%w: secret %s/%s already exists and is not managed by devbox; delete or rename it and retry the commit",
			errResourceNotOwned, desired.Namespace, desired.Name)
	}

	if existing.Type == desired.Type && sameSecretData(existing.Data, desired.Data) &&
		len(existing.OwnerReferences) == len(desired.OwnerReferences) {
		return nil
	}
	if existing.Immutable != nil && *existing.Immutable {
		if delErr := r.Delete(ctx, existing); delErr != nil && !apierrors.IsNotFound(delErr) {
			return fmt.Errorf("delete immutable credential copy %s/%s: %w", desired.Namespace, desired.Name, delErr)
		}
		if createErr := r.Create(ctx, desired); createErr != nil {
			return fmt.Errorf("recreate immutable credential copy %s/%s: %w", desired.Namespace, desired.Name, createErr)
		}
		logf.FromContext(ctx).Info("Recreated immutable credential copy", "namespace", desired.Namespace, "name", desired.Name)
		return nil
	}
	existing.Type = desired.Type
	existing.Data = desired.Data
	existing.OwnerReferences = desired.OwnerReferences
	if existing.Labels == nil {
		existing.Labels = map[string]string{}
	}
	maps.Copy(existing.Labels, desired.Labels)
	if err := r.Update(ctx, existing); err != nil {
		return fmt.Errorf("refresh credential copy %s/%s: %w", desired.Namespace, desired.Name, err)
	}
	logf.FromContext(ctx).Info("Refreshed credential copy", "namespace", desired.Namespace, "name", desired.Name)
	return nil
}

// releaseRegistryCredential removes the per-commit copy once its build is over.
func (r *DevBoxCommitReconciler) releaseRegistryCredential(ctx context.Context, commit *devpilotv1alpha1.DevBoxCommit) error {
	if r.Config.RegistrySecret == "" || r.buildNamespace(commit) == "" {
		return nil
	}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Namespace: commit.Namespace,
		Name:      commit.Name + CommitRegistrySuffix,
	}}
	existing := &corev1.Secret{}
	err := r.reader().Get(ctx, client.ObjectKeyFromObject(secret), existing)
	switch {
	case apierrors.IsNotFound(err):
		return nil
	case err != nil:
		return fmt.Errorf("get credential copy %s/%s: %w", secret.Namespace, secret.Name, err)
	}
	if existing.Labels[LabelManagedBy] != ValueManagedBy {
		// A squatting secret that made the commit fail is the tenant's to keep.
		return nil
	}
	if err := r.Delete(ctx, existing); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete credential copy %s/%s: %w", secret.Namespace, secret.Name, err)
	}
	return nil
}

// sameSecretData reports whether two secret payloads are identical.
func sameSecretData(a, b map[string][]byte) bool {
	if len(a) != len(b) {
		return false
	}
	for key, value := range a {
		other, ok := b[key]
		if !ok || string(other) != string(value) {
			return false
		}
	}
	return true
}

// validBuildNamespaceSuffix rejects a suffix that is empty, too long, or could
// produce an illegal DNS-1123 label when appended to a project namespace.
func validBuildNamespaceSuffix(suffix string) bool {
	if suffix == "" || len(suffix) >= 63 {
		return false
	}
	return len(validation.IsDNS1123Label("a"+suffix)) == 0
}

func validateBuildNamespaceName(projectNS, suffix string) (string, error) {
	ns := projectNS + suffix
	if len(ns) > 63 || len(validation.IsDNS1123Label(ns)) > 0 {
		return "", fmt.Errorf("%w: isolated build namespace %q exceeds RFC 1123 label rules (max 63 chars)", errRegistryCredentialPermanent, ns)
	}
	return ns, nil
}
