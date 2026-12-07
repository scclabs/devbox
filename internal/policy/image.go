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

// Package policy centralizes admission, controller, commit, and CLI security
// validation rules so every component enforces the exact same invariants.
package policy

import (
	"errors"
	"fmt"
	"net"
	"strings"

	ociref "github.com/google/go-containerregistry/pkg/name"
)

// CanonicalDockerHub is the canonical registry host name used to normalize all
// Docker Hub aliases ("", "docker.io", "index.docker.io", "registry-1.docker.io").
const CanonicalDockerHub = "docker.io"

// ErrImageRegistryForbidden is returned by ValidateImageAllowed when an image
// reference is invalid or outside the configured registry allowlist.
var ErrImageRegistryForbidden = errors.New("image registry is not allowed")

// NormalizeRegistry canonicalizes a registry host or URL by stripping any URL
// scheme and path, lowercasing, removing any trailing FQDN dot, and mapping all
// Docker Hub aliases ("docker.io", "index.docker.io", "registry-1.docker.io")
// to "docker.io". Empty or hostless inputs (such as "" or "https:///") return "".
func NormalizeRegistry(raw string) string {
	host := stripSchemeAndPath(raw)
	switch host {
	case "":
		return ""
	case CanonicalDockerHub, "index.docker.io", "registry-1.docker.io":
		return CanonicalDockerHub
	default:
		return host
	}
}

func stripSchemeAndPath(raw string) string {
	host := strings.TrimSpace(raw)
	if _, after, ok := strings.Cut(host, "://"); ok {
		host = after
	}
	if before, _, ok := strings.Cut(host, "/"); ok {
		host = before
	}
	host = strings.ToLower(strings.TrimSpace(host))
	if h, p, err := net.SplitHostPort(host); err == nil {
		h = strings.TrimRight(h, ".")
		if h == "" {
			return ""
		}
		return net.JoinHostPort(h, p)
	}
	return strings.TrimRight(host, ".")
}

func parseValidImageRef(imageRef string) (ociref.Reference, error) {
	if HasControlChar(imageRef) {
		return nil, fmt.Errorf("image reference %q contains control characters", imageRef)
	}
	if strings.TrimSpace(imageRef) == "" {
		return nil, errors.New("image reference is empty")
	}
	if HasWhitespaceOrControl(imageRef) {
		return nil, fmt.Errorf("image reference %q contains whitespace or control characters", imageRef)
	}
	ref, err := ociref.ParseReference(imageRef)
	if err != nil {
		return nil, fmt.Errorf("parse image reference %q: %w", imageRef, err)
	}
	return ref, nil
}

// ImageRegistry parses an OCI image reference (tagged, untagged, or digest-pinned)
// and returns its canonical registry host via NormalizeRegistry.
func ImageRegistry(imageRef string) (string, error) {
	ref, err := parseValidImageRef(imageRef)
	if err != nil {
		return "", err
	}
	return NormalizeRegistry(ref.Context().RegistryStr()), nil
}

// MatchRegistry reports whether registry matches pattern. Both exact matches
// (with Docker Hub alias normalization) and wildcard host prefixes such as
// "*.example.com" or "*.example.com:5000" are supported. An empty registry or
// empty pattern never matches.
func MatchRegistry(registry, pattern string) bool {
	pat := stripSchemeAndPath(pattern)
	if pat == "" {
		return false
	}
	reg := NormalizeRegistry(registry)
	if reg == "" {
		return false
	}
	patHost, patPort := splitHostPortLoose(pat)
	if strings.HasPrefix(patHost, "*.") {
		suffix := patHost[1:] // ".example.com"
		if len(suffix) <= 1 || strings.Contains(suffix, "*") || strings.HasPrefix(suffix, "..") {
			return false
		}
		regHost, regPort := splitHostPortLoose(reg)
		if regPort != patPort {
			return false
		}
		return len(regHost) > len(suffix) && strings.HasSuffix(regHost, suffix)
	}
	return reg == NormalizeRegistry(pat)
}

func splitHostPortLoose(hostport string) (host, port string) {
	if h, p, err := net.SplitHostPort(hostport); err == nil {
		return h, p
	}
	return hostport, ""
}

// ValidateImageAllowed verifies that imageRef is a valid OCI image reference
// (including digest-pinned references such as repo@sha256:...) without
// whitespace or control characters, and matches at least one entry in allowed
// when allowed is non-empty. Each entry in allowed may be a registry host
// ("nvcr.io"), a wildcard host ("*.example.com"), a URL ("https://ghcr.io/org/"),
// or a host/repository prefix ("docker.io/library", "cr.local:5000/team-a").
//
// An empty allowed slice permits any syntactically valid image reference.
func ValidateImageAllowed(imageRef string, allowed []string) error {
	ref, err := parseValidImageRef(imageRef)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrImageRegistryForbidden, err)
	}
	if len(allowed) == 0 {
		return nil
	}
	reg := NormalizeRegistry(ref.Context().RegistryStr())
	repo := strings.ToLower(ref.Context().RepositoryStr())

	for _, rawPattern := range allowed {
		if matchImagePattern(reg, repo, rawPattern) {
			return nil
		}
	}
	return fmt.Errorf("%w: image %q is not permitted by allowed image registries (%s)",
		ErrImageRegistryForbidden, imageRef, strings.Join(allowed, ", "))
}

func matchImagePattern(reg, repo, rawPattern string) bool {
	pat := strings.TrimSpace(rawPattern)
	if _, after, ok := strings.Cut(pat, "://"); ok {
		pat = after
	}
	pat = strings.TrimRight(strings.ToLower(strings.TrimSpace(pat)), "/")
	if pat == "" {
		return false
	}
	patHost, patPath, hasPath := strings.Cut(pat, "/")
	if !MatchRegistry(reg, patHost) {
		return false
	}
	if !hasPath {
		return true
	}
	if repo == patPath || strings.HasPrefix(repo, patPath+"/") {
		return true
	}
	// Docker Hub shorthand: allowing "docker.io/ubuntu" also permits canonical "library/ubuntu".
	if !strings.HasPrefix(patHost, "*.") &&
		NormalizeRegistry(patHost) == CanonicalDockerHub &&
		!strings.Contains(patPath, "/") &&
		repo == "library/"+patPath {
		return true
	}
	return false
}

// NormalizeDigest extracts and validates an OCI sha256 digest ("sha256:<64 hex>")
// from raw. When raw contains '@' (such as "registry/repo@sha256:..."), only
// the digest after the last '@' is extracted and validated so untrusted status
// or annotation inputs can never swap the target registry or repository.
// Returns "" when raw does not contain a valid digest.
func NormalizeDigest(raw string) string {
	if HasControlChar(raw) {
		return ""
	}
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if idx := strings.LastIndex(s, "@"); idx >= 0 {
		s = s[idx+1:]
	}
	if HasWhitespaceOrControl(s) {
		return ""
	}
	d, err := ociref.NewDigest("example.com/repo@" + s)
	if err != nil {
		return ""
	}
	return d.DigestStr()
}

// PinImageDigest resolves imageRef to an immutable repo@digest reference when
// digest contains a valid sha256 digest so P2P/Spegel peers, kubelet cache
// keys, and cloned DevBoxes align exactly without losing registry ports or
// allowing digest to swap the registry/repository.
func PinImageDigest(imageRef, digest string) string {
	base := strings.TrimSpace(imageRef)
	d := NormalizeDigest(digest)
	if d == "" {
		return base
	}
	if base == "" {
		return d
	}
	if HasWhitespaceOrControl(base) {
		return base
	}
	ref, err := ociref.ParseReference(base)
	if err != nil {
		return base
	}
	return ref.Context().Digest(d).String()
}

// ValidatePinnedImageAllowed verifies that imageRef—and the resulting pinned
// reference when digest is non-empty—is syntactically valid and permitted by
// allowed. When digest is non-empty it must contain a valid sha256 digest; if
// digest carries an explicit repository prefix before '@', that reference must
// also be syntactically valid and permitted by allowed.
func ValidatePinnedImageAllowed(imageRef, digest string, allowed []string) error {
	if err := ValidateImageAllowed(imageRef, allowed); err != nil {
		return err
	}
	if digest == "" {
		return nil
	}
	if HasWhitespaceOrControl(digest) {
		return fmt.Errorf("%w: image digest %q contains whitespace or control characters", ErrImageRegistryForbidden, digest)
	}
	d := NormalizeDigest(digest)
	if d == "" {
		return fmt.Errorf("%w: invalid image digest %q", ErrImageRegistryForbidden, digest)
	}
	if strings.Contains(digest, "@") {
		if err := ValidateImageAllowed(digest, allowed); err != nil {
			return err
		}
	}
	pinned := PinImageDigest(imageRef, d)
	return ValidateImageAllowed(pinned, allowed)
}
