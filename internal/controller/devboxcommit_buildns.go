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
	namespace := r.buildNamespace(commit)
	if namespace == "" {
		// Isolation is explicitly off: mount the project-namespace secret directly.
		return r.Config.RegistrySecret, nil
	}

	source, err := r.readRegistryCredential(ctx, commit.Namespace, namespace)
	if err != nil {
		return "", err
	}
	if err := r.ensureBuildNamespace(ctx, namespace, commit.Namespace); err != nil {
		return "", err
	}
	// If the authoritative secret already lives in the build namespace, mount
	// it in place without rewriting its metadata. Otherwise mirror the legacy
	// project-namespace secret into the build namespace.
	if source.Namespace != namespace {
		durable := credentialCopy(namespace, source.Name, source, map[string]string{
			LabelManagedBy:  ValueManagedBy,
			LabelProjectNS:  commit.Namespace,
			LabelCredential: source.Name,
		}, nil)
		if err := r.upsertCredential(ctx, durable, false); err != nil {
			return "", err
		}
	}
	return source.Name, nil
}

// readRegistryCredential finds the push credential, preferring the isolated
// build namespace and falling back to the project namespace for backwards
// compatibility with clusters that have not yet moved the source secret.
func (r *DevBoxCommitReconciler) readRegistryCredential(
	ctx context.Context, projectNamespace, buildNamespace string,
) (*corev1.Secret, error) {
	source := &corev1.Secret{}
	// Check project namespace first only if the legacy secret exists there so
	// rotations of a project-side source still refresh the durable copy;
	// otherwise read straight from the build namespace.
	key := types.NamespacedName{Namespace: projectNamespace, Name: r.Config.RegistrySecret}
	err := r.Get(ctx, key, source)
	if err == nil {
		return source, nil
	}
	if !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("read registry secret %s: %w", key, err)
	}
	key.Namespace = buildNamespace
	if err := r.Get(ctx, key, source); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("registry secret %s does not exist in %s or %s",
				r.Config.RegistrySecret, projectNamespace, buildNamespace)
		}
		return nil, fmt.Errorf("read registry secret %s: %w", key, err)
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

// ensureBuildNamespace creates the build namespace on first use, labelled with
// the project it belongs to so the platform can find them.
func (r *DevBoxCommitReconciler) ensureBuildNamespace(ctx context.Context, name, projectNamespace string) error {
	ns := &corev1.Namespace{}
	err := r.Get(ctx, types.NamespacedName{Name: name}, ns)
	if err == nil {
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return fmt.Errorf("get build namespace %s: %w", name, err)
	}
	created := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Labels: map[string]string{
				LabelManagedBy: ValueManagedBy,
				LabelProjectNS: projectNamespace,
			},
		},
	}
	if err := r.Create(ctx, created); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create build namespace %s: %w", name, err)
	}
	logf.FromContext(ctx).Info("Created build namespace", "namespace", name, "project", projectNamespace)
	return nil
}

// upsertCredential writes the copy, replacing an existing one whose payload or
// type drifted from the source. Immutability is cleared because a rotated
// docker config has to land in place.
// upsertCredential writes a credential copy. requireOwned guards the
// per-commit copy that lives in a tenant-writable namespace: if a tenant
// squatted the name, devbox must fail rather than hand them the real
// credential by overwriting it.
func (r *DevBoxCommitReconciler) upsertCredential(ctx context.Context, desired *corev1.Secret, requireOwned bool) error {
	existing := &corev1.Secret{}
	err := r.Get(ctx, client.ObjectKeyFromObject(desired), existing)
	switch {
	case apierrors.IsNotFound(err):
		if err := r.Create(ctx, desired); err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("create credential copy %s/%s: %w", desired.Namespace, desired.Name, err)
		}
		return nil
	case err != nil:
		return fmt.Errorf("get credential copy %s/%s: %w", desired.Namespace, desired.Name, err)
	}

	if requireOwned && existing.Labels[LabelManagedBy] != ValueManagedBy {
		// Overwriting would hand the real push credential to whoever squatted
		// the name; the copy is only ever refreshed when devbox created it.
		return fmt.Errorf("secret %s/%s already exists and is not managed by devbox; delete or rename it and retry the commit",
			desired.Namespace, desired.Name)
	}

	if existing.Type == desired.Type && sameSecretData(existing.Data, desired.Data) &&
		len(existing.OwnerReferences) == len(desired.OwnerReferences) {
		return nil
	}
	existing.Immutable = nil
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
	err := r.Get(ctx, client.ObjectKeyFromObject(secret), existing)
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

// validBuildNamespaceSuffix rejects a suffix that would fold into the project
// namespace or produce an illegal name.
func validBuildNamespaceSuffix(suffix string) bool {
	return !strings.ContainsAny(suffix, " /:")
}
