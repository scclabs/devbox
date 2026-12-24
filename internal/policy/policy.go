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

package policy

import (
	"bytes"
	"crypto/rsa"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"unicode"

	"golang.org/x/crypto/ssh"
)

const (
	reservedEnvPrefixDevBox = "DEVBOX_"
	reservedEnvPrefixNVIDIA = "NVIDIA_"
	reservedEnvPrefixLoader = "LD_"
	envLDPreload            = "LD_PRELOAD"
	envLDAudit              = "LD_AUDIT"
	envLDLibraryPath        = "LD_LIBRARY_PATH"

	managedHostKeySecretSuffix    = "-hostkey"
	managedRegistrySecretSuffix   = "-registry"
	managedAuthSecretSuffix       = "-auth"
	managedCommitAuthSecretPrefix = "devbox-commit-"
	managedRootDiskPVCSuffix      = "-rootdisk"
	managedDockerPVCSuffix        = "-docker"

	maxAuthorizedKeyLength = 16384
	minSSHRSABits          = 2048
	maxSSHRSABits          = 8192
)

var (
	forbiddenEnvNames = map[string]struct{}{
		envLDPreload:        {},
		envLDAudit:          {},
		envLDLibraryPath:    {},
		"LD_ORIGIN_PATH":    {},
		"LD_DEBUG_OUTPUT":   {},
		"LD_PROFILE":        {},
		"LD_PROFILE_OUTPUT": {},
		"GLIBC_TUNABLES":    {},
		"GCONV_PATH":        {},
		"HOSTALIASES":       {},
		"NLSPATH":           {},
	}

	forbiddenTolerationKeys = map[string]struct{}{
		"node-role.kubernetes.io/control-plane": {},
		"node-role.kubernetes.io/master":        {},
	}

	reservedVolumeNames = []string{
		"devbox-init",
		"devbox-state",
		"rootdisk",
		"docker-data",
		"shm",
		"ssh-hostkey",
		"kube-api-access",
	}

	operatorOwnedMountPaths = []string{
		"/mnt/.devbox-rootdisk",
		"/mnt/.devbox-docker",
		"/run/devbox",
		"/run/devbox-ssh",
		"/run/devbox-docker",
		"/run/devbox-state",
		"/dev/shm",
		"/var/lib/devbox",
		"/etc/profile.d",
		"/var/run/secrets/kubernetes.io",
	}

	kernelPseudoMountPaths = []string{
		"/proc",
		"/sys",
		"/dev",
	}
)

// IsCleanAbsPath reports whether p is a clean, normalized absolute path
// (including "/"), without trailing slashes (except "/"), empty segments ("//"),
// "." or ".." segments, or control characters.
func IsCleanAbsPath(p string) bool {
	if !strings.HasPrefix(p, "/") || HasControlChar(p) {
		return false
	}
	if p == "/" {
		return true
	}
	return !strings.HasSuffix(p, "/") && !strings.Contains(p, "//") && !hasDotSegment(p)
}

// IsCleanNonRootAbsPath reports whether p is a clean, normalized absolute path
// other than "/".
func IsCleanNonRootAbsPath(p string) bool {
	return p != "/" && IsCleanAbsPath(p)
}

// IsCleanRelativePath reports whether p is a non-empty clean relative path
// without leading or trailing slashes, "//", "." or ".." segments, or control
// characters.
func IsCleanRelativePath(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") ||
		strings.Contains(p, "//") || hasDotSegment(p) || HasControlChar(p) {
		return false
	}
	return true
}

func hasDotSegment(p string) bool {
	for seg := range strings.SplitSeq(p, "/") {
		if seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

// HasControlChar reports whether s contains any Unicode control character
// (including NUL, CR, LF, ESC, and TAB).
func HasControlChar(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

// HasWhitespaceOrControl reports whether s contains any Unicode whitespace or
// control character.
func HasWhitespaceOrControl(s string) bool {
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return true
		}
	}
	return false
}

// IsForbiddenEnvName reports whether name is forbidden in DevBox spec.env
// (reserved DEVBOX_* / NVIDIA_* prefixes or dynamic loader / glibc override
// variables). Normalized by trimming whitespace and uppercasing.
func IsForbiddenEnvName(name string) bool {
	upper := strings.ToUpper(strings.TrimSpace(name))
	if strings.HasPrefix(upper, reservedEnvPrefixDevBox) || strings.HasPrefix(upper, reservedEnvPrefixNVIDIA) {
		return true
	}
	_, blocked := forbiddenEnvNames[upper]
	return blocked
}

// IsForbiddenEnvFromPrefix reports whether prefix is forbidden in
// DevBox spec.envFrom[].prefix (reserved DEVBOX_, NVIDIA_, or LD_ prefixes).
func IsForbiddenEnvFromPrefix(prefix string) bool {
	upper := strings.ToUpper(strings.TrimSpace(prefix))
	return strings.HasPrefix(upper, reservedEnvPrefixDevBox) ||
		strings.HasPrefix(upper, reservedEnvPrefixNVIDIA) ||
		strings.HasPrefix(upper, reservedEnvPrefixLoader)
}

// IsForbiddenImageConfigEnvName reports whether name is forbidden when defined
// inside a base OCI image's config.Env. Standard GPU runtime variables such as
// NVIDIA_* and LD_LIBRARY_PATH are allowed because official GPU images ship
// them; DEVBOX_*, LD_PRELOAD, LD_AUDIT, LD_ORIGIN_PATH, GLIBC_TUNABLES, and
// GCONV_PATH are rejected.
func IsForbiddenImageConfigEnvName(name string) bool {
	upper := strings.ToUpper(strings.TrimSpace(name))
	if strings.HasPrefix(upper, reservedEnvPrefixDevBox) {
		return true
	}
	switch upper {
	case envLDPreload, envLDAudit, "LD_ORIGIN_PATH", "LD_DEBUG_OUTPUT", "GLIBC_TUNABLES", "GCONV_PATH":
		return true
	}
	return false
}

// IsReservedCommitEnvKey reports whether name is forbidden in DevBoxCommit
// config overlay env entries (case-insensitive and whitespace-trimmed).
func IsReservedCommitEnvKey(name string) bool {
	upper := strings.ToUpper(strings.TrimSpace(name))
	if strings.HasPrefix(upper, reservedEnvPrefixDevBox) || strings.HasPrefix(upper, reservedEnvPrefixNVIDIA) {
		return true
	}
	_, blocked := forbiddenEnvNames[upper]
	return blocked
}

// IsForbiddenTolerationKey reports whether key targets a forbidden node taint
// (such as Kubernetes control-plane/master taints).
func IsForbiddenTolerationKey(key string) bool {
	_, blocked := forbiddenTolerationKeys[strings.TrimSpace(key)]
	return blocked
}

// IsForbiddenToleration reports whether a Kubernetes toleration with the given
// key and operator is forbidden (empty/whitespace key, including wildcard
// Exists tolerations, or control-plane/master taint keys).
func IsForbiddenToleration(key, _ string) bool {
	trimmed := strings.TrimSpace(key)
	if trimmed == "" {
		return true
	}
	return IsForbiddenTolerationKey(trimmed)
}

// IsManagedSecretName reports whether name matches a managed DevBox Secret
// naming convention (devbox-commit-*, *-hostkey, *-registry, or *-auth).
func IsManagedSecretName(name string) bool {
	trimmed := strings.TrimSpace(name)
	return strings.HasPrefix(trimmed, managedCommitAuthSecretPrefix) ||
		strings.HasSuffix(trimmed, managedHostKeySecretSuffix) ||
		strings.HasSuffix(trimmed, managedRegistrySecretSuffix) ||
		strings.HasSuffix(trimmed, managedAuthSecretSuffix)
}

// IsManagedPVCName reports whether name matches a managed DevBox PVC naming
// suffix (*-rootdisk or *-docker).
func IsManagedPVCName(name string) bool {
	trimmed := strings.TrimSpace(name)
	return strings.HasSuffix(trimmed, managedRootDiskPVCSuffix) ||
		strings.HasSuffix(trimmed, managedDockerPVCSuffix)
}

// ReservedVolumeNames returns a copy of the Pod volume names reserved for
// operator-managed mounts.
func ReservedVolumeNames() []string {
	return slices.Clone(reservedVolumeNames)
}

// IsReservedVolumeName reports whether name collides with an operator-managed
// Pod volume name.
func IsReservedVolumeName(name string) bool {
	return slices.Contains(reservedVolumeNames, name)
}

// OperatorOwnedMountPaths returns a copy of the container mount paths reserved
// for the devbox operator and init runtime.
func OperatorOwnedMountPaths() []string {
	return slices.Clone(operatorOwnedMountPaths)
}

// KernelPseudoMountPaths returns a copy of the kernel pseudo-filesystem mount
// paths (/proc, /sys, /dev) that user volumes may not shadow or mount inside.
func KernelPseudoMountPaths() []string {
	return slices.Clone(kernelPseudoMountPaths)
}

// IsOperatorOwnedMountPath reports whether p equals, mounts inside, or shadows
// (is an ancestor of) any operator-owned mount path.
func IsOperatorOwnedMountPath(p string) bool {
	return matchingOperatorOwnedMountPath(p) != ""
}

func matchingOperatorOwnedMountPath(p string) string {
	if p == "" {
		return ""
	}
	p = path.Clean(p)
	if p == "/" {
		return operatorOwnedMountPaths[0]
	}
	for _, owned := range operatorOwnedMountPaths {
		if p == owned || strings.HasPrefix(p, owned+"/") || strings.HasPrefix(owned, p+"/") {
			return owned
		}
	}
	return ""
}

// IsKernelPseudoMountPath reports whether p equals or mounts inside a kernel
// pseudo-filesystem path (/proc, /sys, /dev).
func IsKernelPseudoMountPath(p string) bool {
	return matchingKernelPseudoMountPath(p) != ""
}

func matchingKernelPseudoMountPath(p string) string {
	if p == "" {
		return ""
	}
	p = path.Clean(p)
	for _, sys := range kernelPseudoMountPaths {
		if p == sys || strings.HasPrefix(p, sys+"/") {
			return sys
		}
	}
	return ""
}

// ForbiddenVolumeMountTarget returns the operator-owned or kernel
// pseudo-filesystem path that p conflicts with, or "" when p is permitted.
func ForbiddenVolumeMountTarget(p string) string {
	if owned := matchingOperatorOwnedMountPath(p); owned != "" {
		return owned
	}
	return matchingKernelPseudoMountPath(p)
}

// ValidateProbeHost enforces that Kubernetes probe host fields (httpGet.host,
// tcpSocket.host) are empty. Kubelet defaults an empty host to the Pod IP; any
// non-empty host—including 127.0.0.1 or localhost—causes kubelet to probe the
// node's own network namespace (kubelet host-loopback SSRF).
func ValidateProbeHost(host string) error {
	if host != "" {
		return fmt.Errorf("probe host %q must be empty; non-empty host is rejected to prevent kubelet host-loopback SSRF", host)
	}
	return nil
}

// ValidateKubernetesAccess validates spec.kubernetesAccess fields against
// operator policy (feature toggle, forbidden "default" SA, allowlist, token TTL,
// and audience hygiene).
func ValidateKubernetesAccess(
	saName string,
	expirationSeconds *int64,
	audience string,
	enabled bool,
	allowedSAs []string,
) error {
	if !enabled {
		return errors.New("spec.kubernetesAccess is disabled on this operator (--enable-kubernetes-access)")
	}
	sa := strings.TrimSpace(saName)
	if sa == "" {
		return errors.New("spec.kubernetesAccess.serviceAccountName is required")
	}
	if sa == "default" {
		return errors.New("spec.kubernetesAccess.serviceAccountName must not be 'default'")
	}
	if HasWhitespaceOrControl(sa) {
		return fmt.Errorf("spec.kubernetesAccess.serviceAccountName %q contains invalid characters", saName)
	}
	if len(allowedSAs) > 0 && !slices.Contains(allowedSAs, sa) {
		return fmt.Errorf("spec.kubernetesAccess.serviceAccountName %q is not in --allowed-kubernetes-service-accounts", sa)
	}
	if expirationSeconds != nil && (*expirationSeconds < 600 || *expirationSeconds > 3600) {
		return fmt.Errorf("spec.kubernetesAccess.expirationSeconds %d must be between 600 and 3600", *expirationSeconds)
	}
	if audience != "" && HasWhitespaceOrControl(audience) {
		return errors.New("spec.kubernetesAccess.audience must not contain whitespace or control characters")
	}
	return nil
}

// ValidateSSHAuthorizedKey validates a single OpenSSH authorized_keys line.
// It rejects empty lines, control characters (including newlines/CR/NUL),
// OpenSSH authorized_keys options (such as command= or restrict), trailing
// content after the key, and syntactically invalid public keys.
func ValidateSSHAuthorizedKey(line string) error {
	if HasControlChar(line) {
		return errors.New("SSH authorized key must not contain control characters or newlines")
	}
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return errors.New("SSH authorized key must not be empty")
	}
	if len(trimmed) > maxAuthorizedKeyLength {
		return fmt.Errorf("SSH authorized key exceeds maximum length of %d bytes", maxAuthorizedKeyLength)
	}
	pub, _, options, rest, err := ssh.ParseAuthorizedKey([]byte(trimmed))
	if err != nil {
		return fmt.Errorf("invalid SSH authorized key: %w", err)
	}
	if pub == nil {
		return errors.New("invalid SSH authorized key: empty public key")
	}
	if len(options) > 0 {
		return errors.New("OpenSSH authorized_keys options (such as command= or restrict) are not supported")
	}
	if len(bytes.TrimSpace(rest)) > 0 {
		return errors.New("SSH authorized key must contain a single key entry")
	}
	if _, isCert := pub.(*ssh.Certificate); isCert {
		return errors.New("SSH certificates are not supported")
	}
	switch pub.Type() {
	case ssh.KeyAlgoED25519,
		ssh.KeyAlgoRSA,
		ssh.KeyAlgoECDSA256,
		ssh.KeyAlgoECDSA384,
		ssh.KeyAlgoECDSA521,
		ssh.KeyAlgoSKED25519,
		ssh.KeyAlgoSKECDSA256:
	case "ssh-dss":
		return errors.New("DSA SSH keys are not supported")
	default:
		return fmt.Errorf("unsupported SSH key type %q", pub.Type())
	}
	if ck, ok := pub.(ssh.CryptoPublicKey); ok {
		if rk, ok := ck.CryptoPublicKey().(*rsa.PublicKey); ok {
			bits := rk.N.BitLen()
			if bits < minSSHRSABits || bits > maxSSHRSABits {
				return fmt.Errorf("RSA SSH keys must be between %d and %d bits (got %d)", minSSHRSABits, maxSSHRSABits, bits)
			}
		}
	}
	return nil
}
