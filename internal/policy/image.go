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

// ErrInvalidImageRef is returned by ValidateImageRef and ValidatePinnedImageRef
// when an image reference or digest fails OCI syntax or control-character
// validation.
var ErrInvalidImageRef = errors.New("invalid image reference")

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

// ValidateImageRef verifies that imageRef is a syntactically valid OCI image
// reference (tagged, untagged, or digest-pinned such as repo@sha256:...)
// without whitespace or control characters.
func ValidateImageRef(imageRef string) error {
	if _, err := parseValidImageRef(imageRef); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidImageRef, err)
	}
	return nil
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

// ValidatePinnedImageRef verifies that imageRef—and the resulting pinned
// reference when digest is non-empty—is syntactically valid. When digest is
// non-empty it must contain a valid sha256 digest; if digest carries an
// explicit repository prefix before '@', that reference must also be
// syntactically valid.
func ValidatePinnedImageRef(imageRef, digest string) error {
	if err := ValidateImageRef(imageRef); err != nil {
		return err
	}
	if digest == "" {
		return nil
	}
	if HasWhitespaceOrControl(digest) {
		return fmt.Errorf("%w: image digest %q contains whitespace or control characters", ErrInvalidImageRef, digest)
	}
	d := NormalizeDigest(digest)
	if d == "" {
		return fmt.Errorf("%w: invalid image digest %q", ErrInvalidImageRef, digest)
	}
	if strings.Contains(digest, "@") {
		if err := ValidateImageRef(digest); err != nil {
			return err
		}
	}
	pinned := PinImageDigest(imageRef, d)
	return ValidateImageRef(pinned)
}
