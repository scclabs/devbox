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
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	apiresource "k8s.io/apimachinery/pkg/api/resource"
)

// Config carries the operator-wide knobs that are not derived from a DevBox.
// It is populated from manager flags so the same binary can serve clusters
// with different storage backends and image registries.
type Config struct {
	// InitImage is the fully qualified reference of the devbox-init helper
	// binary image, injected as an init container into every DevBox pod.
	InitImage string
	// CommitImage is the fully qualified reference of the devbox-commit image
	// that DevBoxCommit build Jobs run. Empty disables commits.
	CommitImage string
	// RegistrySecret names a docker config secret in the commit namespace. When
	// set, a build Job mounts it and pushes with those credentials.
	RegistrySecret string
	// DefaultSnapshotClasses maps a root disk StorageClass to the
	// VolumeSnapshotClass used for online commits.
	DefaultSnapshotClasses map[string]string
	// RetentionReclaim says what happens to a root disk whose DevBox sat out
	// its retention window: ReclaimTrash labels it for the voltrash
	// recycler so the data can be recovered for the buffer period, and
	// ReclaimDelete deletes it at once. Empty means ReclaimTrash.
	RetentionReclaim string
	// BuildNamespaceSuffix turns on credential isolation: the push credential
	// is copied into <project><suffix> and the build Job mounts it from there,
	// so project members cannot read a token that pushes to the registry.
	// Empty keeps the credential in the project namespace.
	BuildNamespaceSuffix string
	// PrewarmNamespace is the namespace where cluster-scoped ImagePrewarm
	// resources create their zero-GPU pre-warm and sentinel Pods. When empty,
	// DEVBOX_NAMESPACE or DefaultPrewarmNamespace is used.
	PrewarmNamespace string
	// PrepullThresholdBytes is the minimum base image size (sum of manifest
	// layer sizes) that triggers automatic two-phase GPU-free pre-pulling when
	// DevBox.spec.scheduling.prepull is Auto. Zero disables Auto pre-pulling.
	PrepullThresholdBytes int64
	// CommitFreezeTimeout bounds how long an online commit keeps the root disk
	// frozen while it waits for the CSI driver to cut the snapshot. Zero means
	// DefaultCommitFreezeTimeout.
	CommitFreezeTimeout time.Duration

	// AccessDomain is the public DNS suffix used to publish HTTP/gRPC
	// endpoints in status.endpoints, for example "dev.example.com". Empty
	// leaves port URLs unpublished.
	AccessDomain string
	// AccessScheme is the URL scheme for published HTTP endpoints: https
	// (default) or http, which also switches gRPC endpoints to grpc.
	AccessScheme string
	// AccessPublicPort is the external port used in published URLs. Zero omits
	// the port for the scheme default.
	AccessPublicPort int
	// AccessSSHHost is the public SSH target host (and optional port) used to
	// publish status.endpoints.ssh, for example "gw.example.com:2222". Empty
	// leaves the SSH endpoint unpublished.
	AccessSSHHost string
}

// DefaultCommitFreezeTimeout is the freeze window when the operator does not
// choose one: long enough for a COW snapshot, short enough that the DevBox's
// writers notice no more than a pause.
const DefaultCommitFreezeTimeout = 30 * time.Second

// CommitFreezeWindow returns the effective freeze window.
func (c Config) CommitFreezeWindow() time.Duration {
	if c.CommitFreezeTimeout <= 0 {
		return DefaultCommitFreezeTimeout
	}
	return c.CommitFreezeTimeout
}

// The two ways an expired root disk is reclaimed.
const (
	// ReclaimTrash hands the claim to the voltrash recycler.
	ReclaimTrash = "trash"
	// ReclaimDelete deletes the claim together with the DevBox.
	ReclaimDelete = "delete"
)

// DefaultPrewarmNamespace is the fallback namespace for ImagePrewarm pods when
// neither --prewarm-namespace nor DEVBOX_NAMESPACE is set.
const DefaultPrewarmNamespace = "devbox-system"

// DefaultPrepullThreshold is the default CLI threshold for automatic two-phase
// GPU-free pre-pulling.
const DefaultPrepullThreshold = "20Gi"

// RetentionReclaimMode returns the reclaim behaviour for expired root disks,
// defaulting to the recycler.
func (c Config) RetentionReclaimMode() string {
	if strings.TrimSpace(c.RetentionReclaim) == "" {
		return ReclaimTrash
	}
	return c.RetentionReclaim
}

// BuildNamespaceSuffixMode returns the suffix of the per-project build
// namespace, or empty when the operator leaves credentials in the project
// namespace. The default isolates them.
func (c Config) BuildNamespaceSuffixMode() string {
	if strings.TrimSpace(c.BuildNamespaceSuffix) == "" {
		return ""
	}
	return c.BuildNamespaceSuffix
}

// PrewarmNamespaceOrDefault resolves the namespace for ImagePrewarm pods.
func (c Config) PrewarmNamespaceOrDefault() string {
	if ns := strings.TrimSpace(c.PrewarmNamespace); ns != "" {
		return ns
	}
	if ns := strings.TrimSpace(os.Getenv("DEVBOX_NAMESPACE")); ns != "" {
		return ns
	}
	return DefaultPrewarmNamespace
}

// ParseSnapshotClassMapping parses "storageClass=snapshotClass,..." into a map.
// An empty input yields an empty, non-nil map so callers never have to nil-check.
func ParseSnapshotClassMapping(raw string) (map[string]string, error) {
	out := map[string]string{}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return out, nil
	}
	for pair := range strings.SplitSeq(raw, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		key, value, found := strings.Cut(pair, "=")
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		if !found || key == "" || value == "" {
			return nil, fmt.Errorf("invalid snapshot class mapping %q: want <storageClass>=<snapshotClass>", pair)
		}
		if existing, ok := out[key]; ok && existing != value {
			return nil, fmt.Errorf("conflicting snapshot class mappings for storage class %q: %q and %q", key, existing, value)
		}
		out[key] = value
	}
	return out, nil
}

// SnapshotClass returns the VolumeSnapshotClass configured for storageClass.
func (c Config) SnapshotClass(storageClass string) (string, error) {
	if storageClass == "" {
		return "", errors.New("storage class is empty")
	}
	class, ok := c.DefaultSnapshotClasses[storageClass]
	if !ok {
		return "", fmt.Errorf("no snapshot class configured for storage class %q", storageClass)
	}
	return class, nil
}

// SnapshotClassMapping renders the map back into the canonical flag format,
// sorted by storage class so the output is stable across restarts.
func (c Config) SnapshotClassMapping() string {
	keys := make([]string, 0, len(c.DefaultSnapshotClasses))
	for k := range c.DefaultSnapshotClasses {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	pairs := make([]string, 0, len(keys))
	for _, k := range keys {
		pairs = append(pairs, k+"="+c.DefaultSnapshotClasses[k])
	}
	return strings.Join(pairs, ",")
}

// Validate reports configuration problems the manager must not start with.
func (c Config) Validate() error {
	var errs []error
	if strings.TrimSpace(c.InitImage) == "" {
		errs = append(errs, errors.New("devpilot init image must be set"))
	}
	if mode := c.RetentionReclaimMode(); mode != ReclaimTrash && mode != ReclaimDelete {
		errs = append(errs, fmt.Errorf("retention reclaim %q must be %q or %q", c.RetentionReclaim, ReclaimTrash, ReclaimDelete))
	}
	if suffix := c.BuildNamespaceSuffix; suffix != "" && !validBuildNamespaceSuffix(suffix) {
		errs = append(errs, fmt.Errorf("build namespace suffix %q must be a bare DNS suffix such as -build", suffix))
	}
	if c.PrepullThresholdBytes < 0 {
		errs = append(errs, fmt.Errorf("prepull threshold %d must be non-negative", c.PrepullThresholdBytes))
	}
	if c.CommitFreezeTimeout < 0 {
		errs = append(errs, fmt.Errorf("commit freeze timeout %s must not be negative", c.CommitFreezeTimeout))
	}
	switch strings.ToLower(strings.TrimSpace(c.AccessScheme)) {
	case "", accessSchemeHTTP, DefaultAccessScheme:
	default:
		errs = append(errs, fmt.Errorf("access scheme %q must be http or https", c.AccessScheme))
	}
	if c.AccessPublicPort < 0 || c.AccessPublicPort > 65535 {
		errs = append(errs, fmt.Errorf("access public port %d must be between 0 and 65535", c.AccessPublicPort))
	}
	if domain := strings.TrimSpace(c.AccessDomain); domain != "" && strings.ContainsAny(domain, "/: ") {
		errs = append(errs, fmt.Errorf("access domain %q must be a bare DNS suffix", c.AccessDomain))
	}
	if host := strings.TrimSpace(c.AccessSSHHost); host != "" && strings.Contains(host, "://") {
		errs = append(errs, fmt.Errorf("access SSH host %q must not carry a URL scheme", c.AccessSSHHost))
	}
	return errors.Join(errs...)
}

// ParsePrepullThreshold parses a Kubernetes byte quantity string (e.g. "20Gi"
// or "0") into bytes.
func ParsePrepullThreshold(raw string) (int64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "0" {
		return 0, nil
	}
	q, err := apiresource.ParseQuantity(raw)
	if err != nil {
		return 0, fmt.Errorf("parse prepull threshold %q: %w", raw, err)
	}
	if q.Sign() < 0 {
		return 0, fmt.Errorf("prepull threshold %q must be non-negative", raw)
	}
	return q.Value(), nil
}
