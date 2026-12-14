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
	"slices"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/scclabs/devbox/internal/policy"
)

// ParseRegistryMirrors parses a comma-separated list of "<host>=<mirror>"
// entries (for example "docker.io=cr.example.com/proxy/docker.io,nvcr.io=cr.example.com/proxy/nvcr.io").
// Keys are normalized so "docker.io", "index.docker.io", and "registry-1.docker.io"
// map uniformly to the canonical Docker Hub registry host.
func ParseRegistryMirrors(raw string) (map[string]string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	out := make(map[string]string)
	for entry := range strings.SplitSeq(trimmed, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		rawHost, rawMirror, ok := strings.Cut(entry, "=")
		if !ok {
			return nil, fmt.Errorf("invalid registry mirror entry %q: expected <host>=<mirror>", entry)
		}
		host, mirror, err := normalizeRegistryMirrorEntry(rawHost, rawMirror)
		if err != nil {
			return nil, err
		}
		out[host] = mirror
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func normalizeRegistryMirrorEntry(rawHost, rawMirror string) (host, mirror string, err error) {
	h := strings.TrimSpace(rawHost)
	if h == "" || strings.Contains(h, "://") || strings.Contains(h, "/") ||
		strings.Contains(h, "*") || policy.HasWhitespaceOrControl(h) {
		return "", "", fmt.Errorf("invalid registry mirror source host %q", rawHost)
	}
	normHost := normalizeRegistryHost(h)
	if normHost == "" {
		return "", "", fmt.Errorf("invalid registry mirror source host %q", rawHost)
	}

	m := strings.TrimSpace(rawMirror)
	if strings.HasPrefix(strings.ToLower(m), "http://") {
		return "", "", fmt.Errorf("invalid registry mirror target %q for %q: plain http:// mirrors are not allowed", rawMirror, rawHost)
	}
	if rest, ok := cutPrefixFold(m, "https://"); ok {
		m = rest
	}
	m = strings.TrimRight(m, "/")
	if m == "" || strings.Contains(m, "://") || strings.Contains(m, "..") ||
		strings.ContainsAny(m, "?#@*") || policy.HasWhitespaceOrControl(m) {
		return "", "", fmt.Errorf("invalid registry mirror target %q for %q", rawMirror, rawHost)
	}
	mirrorHost, _, _ := strings.Cut(m, "/")
	if mirrorHost == "" {
		return "", "", fmt.Errorf("invalid registry mirror target %q for %q: missing host", rawMirror, rawHost)
	}
	if _, err := name.NewRepository(m + "/probe"); err != nil {
		return "", "", fmt.Errorf("invalid registry mirror target %q for %q: %w", rawMirror, rawHost, err)
	}
	return normHost, m, nil
}

func cutPrefixFold(s, prefix string) (string, bool) {
	if len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix) {
		return s[len(prefix):], true
	}
	return s, false
}

// RegistryMirrorsMapping renders configured registry mirrors as a stable
// sorted "host=mirror,..." string for logging and cache keys.
func (c Config) RegistryMirrorsMapping() string {
	if len(c.RegistryMirrors) == 0 {
		return ""
	}
	keys := make([]string, 0, len(c.RegistryMirrors))
	for k := range c.RegistryMirrors {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+c.RegistryMirrors[k])
	}
	return strings.Join(parts, ",")
}

func (c Config) validateRegistryMirrors() error {
	for rawHost, rawMirror := range c.RegistryMirrors {
		if _, _, err := normalizeRegistryMirrorEntry(rawHost, rawMirror); err != nil {
			return err
		}
	}
	return nil
}

func (c Config) lookupRegistryMirror(upstreamHost string) (string, bool) {
	if len(c.RegistryMirrors) == 0 {
		return "", false
	}
	want := normalizeRegistryHost(upstreamHost)
	if want == "" {
		return "", false
	}
	if m, ok := c.RegistryMirrors[want]; ok {
		if _, normMirror, err := normalizeRegistryMirrorEntry(want, m); err == nil {
			return normMirror, true
		}
	}
	for rawHost, rawMirror := range c.RegistryMirrors {
		if normalizeRegistryHost(rawHost) == want {
			if _, normMirror, err := normalizeRegistryMirrorEntry(rawHost, rawMirror); err == nil {
				return normMirror, true
			}
		}
	}
	return "", false
}

// RewriteMirrorImage transparently rewrites an image reference whose upstream
// registry matches Config.RegistryMirrors to the configured mirror prefix
// (preserving tag or pinned digest and normalizing default Docker Hub library
// paths such as "ubuntu:22.04" -> "<mirror>/library/ubuntu:22.04").
//
// When hasUpstreamPullAuth is true, the reference is returned unchanged so
// tenant private images with explicit credentials on the upstream registry are
// never routed through a public pull mirror.
func (c Config) RewriteMirrorImage(rawImage string, hasUpstreamPullAuth bool) (rewritten string, mirrored bool) {
	trimmed := strings.TrimSpace(rawImage)
	if trimmed == "" || hasUpstreamPullAuth || len(c.RegistryMirrors) == 0 {
		return trimmed, false
	}
	ref, err := name.ParseReference(trimmed)
	if err != nil {
		return trimmed, false
	}
	mirrorBase, ok := c.lookupRegistryMirror(ref.Context().RegistryStr())
	if !ok {
		return trimmed, false
	}
	repoPath := strings.Trim(ref.Context().RepositoryStr(), "/")
	if repoPath == "" {
		return trimmed, false
	}
	base := mirrorBase + "/" + repoPath
	switch typed := ref.(type) {
	case name.Digest:
		return base + "@" + typed.DigestStr(), true
	case name.Tag:
		return base + ":" + typed.TagStr(), true
	default:
		return base + ":latest", true
	}
}

// imageRegistryHost extracts the normalized registry host of rawImage, or ""
// when rawImage cannot be parsed.
func imageRegistryHost(rawImage string) string {
	ref, err := name.ParseReference(strings.TrimSpace(rawImage))
	if err != nil {
		return ""
	}
	return normalizeRegistryHost(ref.Context().RegistryStr())
}

// secretsHaveAuthForRegistry reports whether any of the named docker config
// Secrets contains an explicit auth entry for upstreamHost. Callers use this
// to skip public pull-mirror rewriting for private upstream images.
func secretsHaveAuthForRegistry(
	ctx context.Context,
	reader client.Reader,
	refs []types.NamespacedName,
	upstreamHost string,
) bool {
	if reader == nil || len(refs) == 0 {
		return false
	}
	want := normalizeRegistryHost(upstreamHost)
	if want == "" {
		return false
	}
	seen := make(map[types.NamespacedName]struct{}, len(refs))
	for _, key := range refs {
		if key.Namespace == "" || key.Name == "" {
			continue
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		sec := &corev1.Secret{}
		if err := reader.Get(ctx, key, sec); err != nil {
			continue
		}
		for regKey, entry := range parseDockerConfigSecret(sec) {
			if normalizeRegistryHost(regKey) != want {
				continue
			}
			if _, ok := toAuthConfig(entry); ok {
				return true
			}
		}
	}
	return false
}
