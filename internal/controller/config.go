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
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	apiresource "k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
)

// HTTPGatewayProfile bundles one Gateway API Gateway with all cluster-level
// attributes needed to publish consistent HTTPRoute/GRPCRoute endpoints.
type HTTPGatewayProfile struct {
	Gateway           types.NamespacedName
	Section           string
	Domain            string
	Scheme            string
	PublicPort        int
	AllowedNamespaces []string
}

// SSHGatewayProfile bundles one sshgw SSHGateway with its backend trust anchor
// ConfigMap and optional public host override.
type SSHGatewayProfile struct {
	Gateway           types.NamespacedName
	TrustedKeys       types.NamespacedName
	Host              string
	AllowedNamespaces []string
}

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
	// DefaultRootDiskStorageClass is applied to newly created root disk claims
	// when DevBox.spec.rootDisk.storageClassName is omitted. Existing claims
	// always retain the storage class they were bound with.
	DefaultRootDiskStorageClass string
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

	// DefaultHTTPGatewayProfile names the profile in HTTPGatewayProfiles used
	// when a DevBox omits spec.access.http.profile.
	DefaultHTTPGatewayProfile string
	// HTTPGatewayProfiles maps logical profile names to cluster HTTP gateways.
	HTTPGatewayProfiles map[string]HTTPGatewayProfile
	// DefaultSSHGatewayProfile names the profile in SSHGatewayProfiles used
	// when a DevBox omits spec.access.ssh.profile.
	DefaultSSHGatewayProfile string
	// SSHGatewayProfiles maps logical profile names to cluster SSH gateways.
	SSHGatewayProfiles map[string]SSHGatewayProfile

	// Flat single-gateway fields kept for simple deployments and backwards
	// compatibility with single-gateway flags. When the profile maps above are
	// empty, these act as the implicit default profile.
	AccessHTTPGateway     types.NamespacedName
	AccessHTTPSection     string
	AccessDomain          string
	AccessScheme          string
	AccessPublicPort      int
	AccessSSHGateway      types.NamespacedName
	AccessSSHHost         string
	SSHGatewayTrustedKeys types.NamespacedName
}

// HasHTTPGateways reports whether at least one HTTP gateway (profile or flat)
// is configured.
func (c Config) HasHTTPGateways() bool {
	return len(c.HTTPGatewayProfiles) > 0 || c.AccessHTTPGateway.Name != ""
}

// HasSSHGateways reports whether at least one SSH gateway (profile or flat)
// is configured.
func (c Config) HasSSHGateways() bool {
	return len(c.SSHGatewayProfiles) > 0 || c.AccessSSHGateway.Name != ""
}

// NorthboundEnabled reports whether the operator owns any northbound route.
// When it does not, status.endpoints is left alone for whoever does.
func (c Config) NorthboundEnabled() bool {
	return c.HasHTTPGateways() || c.HasSSHGateways()
}

// ResolveHTTPGatewayProfile selects the effective HTTP gateway profile for a
// DevBox. configured=false means northbound HTTP routing is disabled for this
// DevBox (not an error); errReason!="" means the requested profile is invalid
// or forbidden for the namespace.
func (c Config) ResolveHTTPGatewayProfile(profileName, namespace string) (profile HTTPGatewayProfile, configured bool, errReason, errMsg string) {
	name := strings.TrimSpace(profileName)
	if len(c.HTTPGatewayProfiles) > 0 {
		if name == "" {
			name = strings.TrimSpace(c.DefaultHTTPGatewayProfile)
		}
		if name == "" {
			return HTTPGatewayProfile{}, false, "", ""
		}
		p, ok := c.HTTPGatewayProfiles[name]
		if !ok {
			return HTTPGatewayProfile{}, true, reasonGatewayProfileNotFound,
				fmt.Sprintf("HTTP gateway profile %q is not registered in the operator configuration", name)
		}
		if len(p.AllowedNamespaces) > 0 && !slices.Contains(p.AllowedNamespaces, namespace) {
			return HTTPGatewayProfile{}, true, reasonGatewayProfileNotAllowed,
				fmt.Sprintf("HTTP gateway profile %q is not allowed in namespace %q", name, namespace)
		}
		return p, true, "", ""
	}
	if name != "" {
		return HTTPGatewayProfile{}, true, reasonGatewayProfileNotFound,
			fmt.Sprintf("HTTP gateway profile %q is not registered in the operator configuration", name)
	}
	if c.AccessHTTPGateway.Name == "" {
		return HTTPGatewayProfile{}, false, "", ""
	}
	return HTTPGatewayProfile{
		Gateway:    c.AccessHTTPGateway,
		Section:    c.AccessHTTPSection,
		Domain:     c.AccessDomain,
		Scheme:     c.AccessScheme,
		PublicPort: c.AccessPublicPort,
	}, true, "", ""
}

// ResolveSSHGatewayProfile selects the effective SSH gateway profile for a
// DevBox.
func (c Config) ResolveSSHGatewayProfile(profileName, namespace string) (profile SSHGatewayProfile, configured bool, errReason, errMsg string) {
	name := strings.TrimSpace(profileName)
	if len(c.SSHGatewayProfiles) > 0 {
		if name == "" {
			name = strings.TrimSpace(c.DefaultSSHGatewayProfile)
		}
		if name == "" {
			return SSHGatewayProfile{}, false, "", ""
		}
		p, ok := c.SSHGatewayProfiles[name]
		if !ok {
			return SSHGatewayProfile{}, true, reasonGatewayProfileNotFound,
				fmt.Sprintf("SSH gateway profile %q is not registered in the operator configuration", name)
		}
		if len(p.AllowedNamespaces) > 0 && !slices.Contains(p.AllowedNamespaces, namespace) {
			return SSHGatewayProfile{}, true, reasonGatewayProfileNotAllowed,
				fmt.Sprintf("SSH gateway profile %q is not allowed in namespace %q", name, namespace)
		}
		return p, true, "", ""
	}
	if name != "" {
		return SSHGatewayProfile{}, true, reasonGatewayProfileNotFound,
			fmt.Sprintf("SSH gateway profile %q is not registered in the operator configuration", name)
	}
	if c.AccessSSHGateway.Name == "" {
		return SSHGatewayProfile{}, false, "", ""
	}
	return SSHGatewayProfile{
		Gateway:     c.AccessSSHGateway,
		TrustedKeys: c.SSHGatewayTrustedKeys,
		Host:        c.AccessSSHHost,
	}, true, "", ""
}

// ParseHTTPGatewayProfiles parses a JSON object mapping profile names to HTTP
// gateway profile definitions.
func ParseHTTPGatewayProfiles(raw string) (map[string]HTTPGatewayProfile, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "{}" {
		return nil, nil
	}
	var decoded map[string]struct {
		Gateway           string   `json:"gateway"`
		Section           string   `json:"section"`
		Domain            string   `json:"domain"`
		Scheme            string   `json:"scheme"`
		PublicPort        int      `json:"publicPort"`
		AllowedNamespaces []string `json:"allowedNamespaces"`
	}
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		return nil, fmt.Errorf("parse HTTP gateway profiles JSON: %w", err)
	}
	out := make(map[string]HTTPGatewayProfile, len(decoded))
	for name, entry := range decoded {
		name = strings.TrimSpace(name)
		if name == "" {
			return nil, errors.New("HTTP gateway profile name must not be empty")
		}
		gw, err := ParseObjectRef(entry.Gateway)
		if err != nil {
			return nil, fmt.Errorf("HTTP gateway profile %q: %w", name, err)
		}
		if gw.Name == "" {
			return nil, fmt.Errorf("HTTP gateway profile %q requires a gateway reference", name)
		}
		out[name] = HTTPGatewayProfile{
			Gateway:           gw,
			Section:           strings.TrimSpace(entry.Section),
			Domain:            strings.TrimSpace(entry.Domain),
			Scheme:            strings.TrimSpace(entry.Scheme),
			PublicPort:        entry.PublicPort,
			AllowedNamespaces: entry.AllowedNamespaces,
		}
	}
	return out, nil
}

// ParseSSHGatewayProfiles parses a JSON object mapping profile names to SSH
// gateway profile definitions.
func ParseSSHGatewayProfiles(raw string) (map[string]SSHGatewayProfile, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "{}" {
		return nil, nil
	}
	var decoded map[string]struct {
		Gateway           string   `json:"gateway"`
		TrustedKeys       string   `json:"trustedKeys"`
		Host              string   `json:"host"`
		AllowedNamespaces []string `json:"allowedNamespaces"`
	}
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		return nil, fmt.Errorf("parse SSH gateway profiles JSON: %w", err)
	}
	out := make(map[string]SSHGatewayProfile, len(decoded))
	for name, entry := range decoded {
		name = strings.TrimSpace(name)
		if name == "" {
			return nil, errors.New("SSH gateway profile name must not be empty")
		}
		gw, err := ParseObjectRef(entry.Gateway)
		if err != nil {
			return nil, fmt.Errorf("SSH gateway profile %q gateway: %w", name, err)
		}
		if gw.Name == "" {
			return nil, fmt.Errorf("SSH gateway profile %q requires a gateway reference", name)
		}
		keysRef, err := ParseObjectRef(entry.TrustedKeys)
		if err != nil {
			return nil, fmt.Errorf("SSH gateway profile %q trustedKeys: %w", name, err)
		}
		out[name] = SSHGatewayProfile{
			Gateway:           gw,
			TrustedKeys:       keysRef,
			Host:              strings.TrimSpace(entry.Host),
			AllowedNamespaces: entry.AllowedNamespaces,
		}
	}
	return out, nil
}

// ParseObjectRef parses a "<namespace>/<name>" reference. An empty string is
// the zero value, which disables whatever the reference configures.
func ParseObjectRef(raw string) (types.NamespacedName, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return types.NamespacedName{}, nil
	}
	namespace, name, ok := strings.Cut(raw, "/")
	if !ok || namespace == "" || name == "" || strings.Contains(name, "/") {
		return types.NamespacedName{}, fmt.Errorf("%q is not a <namespace>/<name> reference", raw)
	}
	return types.NamespacedName{Namespace: namespace, Name: name}, nil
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
	errs = append(errs, validateHTTPGatewayParams("access", c.AccessHTTPGateway, c.AccessDomain, c.AccessScheme, c.AccessPublicPort)...)
	if host := strings.TrimSpace(c.AccessSSHHost); host != "" && strings.Contains(host, "://") {
		errs = append(errs, fmt.Errorf("access SSH host %q must not carry a URL scheme", c.AccessSSHHost))
	}
	if def := strings.TrimSpace(c.DefaultHTTPGatewayProfile); def != "" {
		if _, ok := c.HTTPGatewayProfiles[def]; !ok {
			errs = append(errs, fmt.Errorf("default HTTP gateway profile %q is not defined in HTTP gateway profiles", def))
		}
	}
	for name, p := range c.HTTPGatewayProfiles {
		if p.Gateway.Name == "" || p.Gateway.Namespace == "" {
			errs = append(errs, fmt.Errorf("HTTP gateway profile %q requires a <namespace>/<name> gateway", name))
		}
		errs = append(errs, validateHTTPGatewayParams("HTTP gateway profile "+name, p.Gateway, p.Domain, p.Scheme, p.PublicPort)...)
	}
	if def := strings.TrimSpace(c.DefaultSSHGatewayProfile); def != "" {
		if _, ok := c.SSHGatewayProfiles[def]; !ok {
			errs = append(errs, fmt.Errorf("default SSH gateway profile %q is not defined in SSH gateway profiles", def))
		}
	}
	for name, p := range c.SSHGatewayProfiles {
		if p.Gateway.Name == "" || p.Gateway.Namespace == "" {
			errs = append(errs, fmt.Errorf("SSH gateway profile %q requires a <namespace>/<name> gateway", name))
		}
		if host := strings.TrimSpace(p.Host); host != "" && strings.Contains(host, "://") {
			errs = append(errs, fmt.Errorf("SSH gateway profile %q host %q must not carry a URL scheme", name, p.Host))
		}
	}
	return errors.Join(errs...)
}

func validateHTTPGatewayParams(label string, gateway types.NamespacedName, domain, scheme string, publicPort int) []error {
	var errs []error
	switch strings.ToLower(strings.TrimSpace(scheme)) {
	case "", accessSchemeHTTP, DefaultAccessScheme:
	default:
		errs = append(errs, fmt.Errorf("%s scheme %q must be http or https", label, scheme))
	}
	if publicPort < 0 || publicPort > 65535 {
		errs = append(errs, fmt.Errorf("%s public port %d must be between 0 and 65535", label, publicPort))
	}
	if d := strings.TrimSpace(domain); d != "" && strings.ContainsAny(d, "/: ") {
		errs = append(errs, fmt.Errorf("%s domain %q must be a bare DNS suffix", label, domain))
	}
	if gateway.Name != "" && strings.Trim(strings.TrimSpace(domain), ".") == "" {
		// Route hostnames are <port>-<devbox>-<namespace>.<domain>; without a
		// domain every route would claim the bare label and collide.
		errs = append(errs, fmt.Errorf("%s HTTP gateway requires a domain for route hostnames", label))
	}
	return errs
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
