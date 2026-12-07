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
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

const (
	// MaxImageConfigSize caps OCI image config blobs fetched into controller
	// memory so a malicious registry cannot OOM devbox-controller-manager.
	MaxImageConfigSize int64 = 4 << 20
	// maxRegistryResponseBytes caps any single HTTP response read during
	// manifest/config resolution (layers are never downloaded by the controller).
	maxRegistryResponseBytes int64 = MaxImageConfigSize + (1 << 20)
	// defaultImageResolveTimeout bounds registry manifest/config resolution.
	defaultImageResolveTimeout = 30 * time.Second
)

// DevBoxPlatform is the platform the operator resolves image configs for. The
// cluster nodes are amd64, and a config resolved for another architecture
// would hand the wrong ENTRYPOINT to devbox-init.
var DevBoxPlatform = v1.Platform{OS: "linux", Architecture: "amd64"}

// ImageInfo is everything the pod template needs from the base image.
type ImageInfo struct {
	// ImageRef is the reference the user asked for, recorded in the root disk
	// metadata so a later rebase can tell what upper/ was built from.
	ImageRef string
	// Digest is the platform specific manifest digest.
	Digest string
	// TotalSizeBytes is the sum of compressed layer sizes plus config blob size
	// reported by the image manifest. Zero means unknown.
	TotalSizeBytes int64
	// Entrypoint and Cmd reproduce the image's own start command.
	Entrypoint []string
	Cmd        []string
}

// ImageResolver resolves an image reference to its digest and config.
type ImageResolver interface {
	Resolve(ctx context.Context, image string) (ImageInfo, error)
}

// RegistryResolver resolves images by asking the registry directly. It only
// fetches the manifest and the config blob, never the layers.
type RegistryResolver struct {
	// Keychain authenticates manifest/config reads against private registries.
	// When nil, authn.DefaultKeychain is used.
	Keychain authn.Keychain
	// Transport overrides the HTTP round-tripper used for registry calls.
	// Nil uses the SSRF-hardened, response-bounded default transport.
	Transport http.RoundTripper
}

// Resolve implements ImageResolver.
func (r RegistryResolver) Resolve(ctx context.Context, image string) (ImageInfo, error) {
	ref, err := name.ParseReference(image)
	if err != nil {
		return ImageInfo{}, fmt.Errorf("parse image reference %q: %w", image, err)
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultImageResolveTimeout)
		defer cancel()
	}
	keychain := r.Keychain
	if keychain == nil {
		keychain = authn.DefaultKeychain
	}
	tr := r.Transport
	if tr == nil {
		tr = safeRegistryTransport()
	}
	img, err := remote.Image(ref,
		remote.WithContext(ctx),
		remote.WithAuthFromKeychain(keychain),
		remote.WithPlatform(DevBoxPlatform),
		remote.WithTransport(&cappedResponseTransport{base: tr, limit: maxRegistryResponseBytes}),
	)
	if err != nil {
		return ImageInfo{}, fmt.Errorf("fetch image %q: %w", image, err)
	}
	digest, err := img.Digest()
	if err != nil {
		return ImageInfo{}, fmt.Errorf("digest of %q: %w", image, err)
	}
	manifest, err := img.Manifest()
	if err != nil {
		return ImageInfo{}, fmt.Errorf("manifest of %q: %w", image, err)
	}
	if manifest.Config.Size < 0 || manifest.Config.Size > MaxImageConfigSize {
		return ImageInfo{}, fmt.Errorf("image %q config blob size %d exceeds maximum allowed %d bytes",
			image, manifest.Config.Size, MaxImageConfigSize)
	}
	var totalSize int64
	for _, layer := range manifest.Layers {
		totalSize += layer.Size
	}
	totalSize += manifest.Config.Size
	config, err := img.ConfigFile()
	if err != nil {
		return ImageInfo{}, fmt.Errorf("config of %q: %w", image, err)
	}
	if err := validateImageConfigEnv(image, config.Config.Env); err != nil {
		return ImageInfo{}, err
	}
	return ImageInfo{
		ImageRef:       image,
		Digest:         digest.String(),
		TotalSizeBytes: totalSize,
		Entrypoint:     append([]string{}, config.Config.Entrypoint...),
		Cmd:            append([]string{}, config.Config.Cmd...),
	}, nil
}

// validateImageConfigEnv rejects base images whose OCI config injects reserved
// operator variables or dynamic linker preload hooks. Standard runtime env vars
// such as NVIDIA_* and LD_LIBRARY_PATH are allowed because official GPU images
// (e.g. nvcr.io/nvidia/pytorch) ship them; CPU-only DevBoxes neutralize
// NVIDIA_VISIBLE_DEVICES at pod build time instead.
func validateImageConfigEnv(image string, env []string) error {
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		key = strings.TrimSpace(key)
		switch {
		case strings.HasPrefix(key, "DEVBOX_"):
			return fmt.Errorf("image %q defines forbidden reserved environment variable %q", image, key)
		case key == "LD_PRELOAD", key == "LD_AUDIT":
			return fmt.Errorf("image %q defines forbidden dynamic loader environment variable %q", image, key)
		}
	}
	return nil
}

var (
	sharedSafeRegistryTransportOnce sync.Once
	sharedSafeRegistryTransport     http.RoundTripper
)

// safeRegistryTransport returns the shared HTTP transport that blocks SSRF
// against loopback, link-local / cloud metadata endpoints, cluster-internal
// Kubernetes service DNS, and the Kubernetes API server IP while allowing
// corporate LAN registries (such as private Harbor instances).
func safeRegistryTransport() http.RoundTripper {
	sharedSafeRegistryTransportOnce.Do(func() {
		sharedSafeRegistryTransport = newSafeRegistryTransport()
	})
	return sharedSafeRegistryTransport
}

func newSafeRegistryTransport() http.RoundTripper {
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.TLSHandshakeTimeout = 10 * time.Second
	base.ResponseHeaderTimeout = 20 * time.Second
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	k8sHostIP := net.ParseIP(strings.TrimSpace(os.Getenv("KUBERNETES_SERVICE_HOST")))
	base.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("invalid registry address %q: %w", addr, err)
		}
		if err := validateRegistryHost(host); err != nil {
			return nil, err
		}
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, err
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("no IP addresses resolved for registry host %q", host)
		}
		for _, ipAddr := range ips {
			if err := validateRegistryIP(ipAddr.IP, k8sHostIP); err != nil {
				return nil, fmt.Errorf("registry host %q resolved to forbidden address: %w", host, err)
			}
		}
		// Dial the already-validated IP directly to prevent DNS rebinding TOCTOU.
		var lastErr error
		for _, ipAddr := range ips {
			conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ipAddr.IP.String(), port))
			if dialErr == nil {
				return conn, nil
			}
			lastErr = dialErr
		}
		return nil, lastErr
	}
	return base
}

var (
	awsIPv6IMDS     = net.ParseIP("fd00:ec2::254")
	alibabaIPv4IMDS = net.ParseIP("100.100.100.200")
)

func validateRegistryHost(host string) error {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "" {
		return fmt.Errorf("empty registry host")
	}
	if h == "localhost" || strings.HasSuffix(h, ".localhost") || h == "localhost.localdomain" {
		return fmt.Errorf("registry host %q targets loopback", host)
	}
	if h == "metadata" || h == "metadata.google.internal" ||
		h == "kubernetes" || h == "kubernetes.default" ||
		strings.HasSuffix(h, ".svc") ||
		strings.HasSuffix(h, ".svc.cluster.local") ||
		strings.HasSuffix(h, ".cluster.local") {
		return fmt.Errorf("registry host %q targets cluster-internal or metadata service", host)
	}
	return nil
}

func validateRegistryIP(ip, k8sAPI net.IP) error {
	if ip == nil {
		return fmt.Errorf("nil IP")
	}
	if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsUnspecified() || ip.IsMulticast() {
		return fmt.Errorf("IP %s is loopback, link-local, multicast, or unspecified", ip.String())
	}
	if ip.Equal(awsIPv6IMDS) || ip.Equal(alibabaIPv4IMDS) {
		return fmt.Errorf("IP %s targets a cloud metadata endpoint", ip.String())
	}
	if k8sAPI != nil && ip.Equal(k8sAPI) {
		return fmt.Errorf("IP %s targets the Kubernetes API server", ip.String())
	}
	return nil
}

type cappedResponseTransport struct {
	base  http.RoundTripper
	limit int64
}

func (t *cappedResponseTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp == nil || resp.Body == nil {
		return resp, err
	}
	if resp.ContentLength > t.limit {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("registry response size %d exceeds maximum allowed %d bytes", resp.ContentLength, t.limit)
	}
	resp.Body = &limitedReadCloser{
		ReadCloser: resp.Body,
		remaining:  t.limit,
		limit:      t.limit,
	}
	return resp, nil
}

type limitedReadCloser struct {
	io.ReadCloser
	remaining int64
	limit     int64
}

func (l *limitedReadCloser) Read(p []byte) (int, error) {
	if l.remaining <= 0 {
		var extra [1]byte
		n, err := l.ReadCloser.Read(extra[:])
		if n > 0 {
			return 0, fmt.Errorf("registry response body exceeds maximum allowed %d bytes", l.limit)
		}
		return 0, err
	}
	if int64(len(p)) > l.remaining {
		p = p[:l.remaining]
	}
	n, err := l.ReadCloser.Read(p)
	l.remaining -= int64(n)
	return n, err
}

type dockerAuthEntry struct {
	Username      string `json:"username,omitempty"`
	Password      string `json:"password,omitempty"`
	Auth          string `json:"auth,omitempty"`
	IdentityToken string `json:"identitytoken,omitempty"`
	RegistryToken string `json:"registrytoken,omitempty"`
}

type dockerConfigPayload struct {
	Auths map[string]dockerAuthEntry `json:"auths"`
}

type secretKeychain struct {
	auths map[string]authn.AuthConfig
}

func (k *secretKeychain) Resolve(target authn.Resource) (authn.Authenticator, error) {
	if k == nil || len(k.auths) == 0 {
		return authn.Anonymous, nil
	}
	if cfg, ok := k.auths[normalizeRegistryHost(target.RegistryStr())]; ok {
		return authn.FromConfig(cfg), nil
	}
	return authn.Anonymous, nil
}

// dockerConfigKeychain builds an authn.Keychain from one or more Kubernetes
// image-pull Secrets (.dockerconfigjson or .dockercfg), falling back to
// authn.DefaultKeychain when no secret matches the target registry.
func dockerConfigKeychain(secrets ...*corev1.Secret) authn.Keychain {
	auths := make(map[string]authn.AuthConfig)
	for _, sec := range secrets {
		if sec == nil {
			continue
		}
		for regKey, entry := range parseDockerConfigSecret(sec) {
			host := normalizeRegistryHost(regKey)
			if host == "" {
				continue
			}
			if _, exists := auths[host]; exists {
				continue
			}
			if cfg, ok := toAuthConfig(entry); ok {
				auths[host] = cfg
			}
		}
	}
	if len(auths) == 0 {
		return authn.DefaultKeychain
	}
	return authn.NewMultiKeychain(&secretKeychain{auths: auths}, authn.DefaultKeychain)
}

func parseDockerConfigSecret(sec *corev1.Secret) map[string]dockerAuthEntry {
	if raw := sec.Data[corev1.DockerConfigJsonKey]; len(raw) > 0 {
		var payload dockerConfigPayload
		if json.Unmarshal(raw, &payload) == nil && len(payload.Auths) > 0 {
			return payload.Auths
		}
	}
	if raw := sec.Data[corev1.DockerConfigKey]; len(raw) > 0 {
		var legacy map[string]dockerAuthEntry
		if json.Unmarshal(raw, &legacy) == nil && len(legacy) > 0 {
			return legacy
		}
	}
	return nil
}

func normalizeRegistryHost(raw string) string {
	host := strings.TrimSpace(raw)
	if _, after, ok := strings.Cut(host, "://"); ok {
		host = after
	}
	if before, _, ok := strings.Cut(host, "/"); ok {
		host = before
	}
	host = strings.ToLower(strings.TrimSpace(host))
	switch host {
	case "docker.io", "registry-1.docker.io":
		return name.DefaultRegistry
	default:
		return host
	}
}

func toAuthConfig(entry dockerAuthEntry) (authn.AuthConfig, bool) {
	cfg := authn.AuthConfig{
		Username:      entry.Username,
		Password:      entry.Password,
		IdentityToken: entry.IdentityToken,
		RegistryToken: entry.RegistryToken,
	}
	if cfg.Username == "" && cfg.Password == "" && entry.Auth != "" {
		if decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(entry.Auth)); err == nil {
			if user, pass, ok := strings.Cut(string(decoded), ":"); ok {
				cfg.Username = user
				cfg.Password = pass
			}
		}
	}
	if cfg.Username == "" && cfg.Password == "" && cfg.IdentityToken == "" && cfg.RegistryToken == "" {
		return authn.AuthConfig{}, false
	}
	return cfg, true
}

type secretRefKey struct {
	namespace string
	secret    string
}

func (r *DevBoxReconciler) imageKeychain(ctx context.Context, box *devpilotv1alpha1.DevBox) authn.Keychain {
	if box == nil || r.reader() == nil {
		return authn.DefaultKeychain
	}
	candidates := make([]secretRefKey, 0, len(box.Spec.ImagePullSecrets)+2)
	seen := make(map[secretRefKey]struct{}, len(box.Spec.ImagePullSecrets)+2)
	addCandidate := func(ns, secretName string) {
		if ns == "" || secretName == "" {
			return
		}
		k := secretRefKey{namespace: ns, secret: secretName}
		if _, dup := seen[k]; dup {
			return
		}
		seen[k] = struct{}{}
		candidates = append(candidates, k)
	}
	for _, ref := range box.Spec.ImagePullSecrets {
		addCandidate(box.Namespace, ref.Name)
	}
	if r.Config.RegistrySecret != "" {
		addCandidate(box.Namespace, r.Config.RegistrySecret)
		if suffix := r.Config.BuildNamespaceSuffixMode(); suffix != "" {
			addCandidate(box.Namespace+suffix, r.Config.RegistrySecret)
		}
	}
	if len(candidates) == 0 {
		return authn.DefaultKeychain
	}
	secrets := make([]*corev1.Secret, 0, len(candidates))
	for _, c := range candidates {
		sec := &corev1.Secret{}
		if err := r.reader().Get(ctx, types.NamespacedName{Namespace: c.namespace, Name: c.secret}, sec); err == nil {
			secrets = append(secrets, sec)
		}
	}
	return dockerConfigKeychain(secrets...)
}

func resolveWithKeychain(ctx context.Context, resolver ImageResolver, image string, keychainFn func() authn.Keychain) (ImageInfo, error) {
	switch res := resolver.(type) {
	case RegistryResolver:
		if res.Keychain == nil {
			res.Keychain = keychainFn()
		}
		return res.Resolve(ctx, image)
	case *RegistryResolver:
		if res == nil {
			return (RegistryResolver{Keychain: keychainFn()}).Resolve(ctx, image)
		}
		if res.Keychain != nil {
			return res.Resolve(ctx, image)
		}
		copied := *res
		copied.Keychain = keychainFn()
		return copied.Resolve(ctx, image)
	default:
		return resolver.Resolve(ctx, image)
	}
}

// errImageRegistryForbidden is returned when a DevBox or Rebase target image
// is outside Config.AllowedImageRegistries.
var errImageRegistryForbidden = errors.New("image registry is not allowed")

// validateImageAllowed verifies image against Config.AllowedImageRegistries and
// returns a clear error wrapping errImageRegistryForbidden when disallowed.
func validateImageAllowed(cfg Config, image string) error {
	trimmed := strings.TrimSpace(image)
	if trimmed == "" || len(cfg.AllowedImageRegistries) == 0 {
		return nil
	}
	if !cfg.ImageRegistryAllowed(trimmed) {
		return fmt.Errorf("%w: image %q is not permitted by allowed image registries (%s)",
			errImageRegistryForbidden, trimmed, strings.Join(cfg.AllowedImageRegistries, ", "))
	}
	return nil
}

// resolveSnapshotPinnedImage pins the base image reference on the first boot of
// a DevBox cloned from spec.rootDisk.fromSnapshot when the VolumeSnapshot
// records devbox.scclabs.dev/base-digest. That keeps an unpinned tag from
// drifting to a newer digest than .meta/base-image.json on the cloned root disk,
// while failing loudly if spec.image explicitly names a conflicting digest or
// repository.
func resolveSnapshotPinnedImage(
	ctx context.Context, reader client.Reader, box *devpilotv1alpha1.DevBox,
) (string, error) {
	if box == nil {
		return "", nil
	}
	specImage := strings.TrimSpace(box.Spec.Image)
	fromSnap := strings.TrimSpace(box.Spec.RootDisk.FromSnapshot)
	if fromSnap == "" || box.Status.ActiveImageDigest != "" || reader == nil {
		return specImage, nil
	}

	snap := &snapshotv1.VolumeSnapshot{}
	if err := reader.Get(ctx, types.NamespacedName{Namespace: box.Namespace, Name: fromSnap}, snap); err != nil {
		if isNotFound(err) {
			return specImage, nil
		}
		return "", fmt.Errorf("get volume snapshot %s/%s: %w", box.Namespace, fromSnap, err)
	}

	snapDigest := strings.TrimSpace(snap.Annotations[devpilotv1alpha1.AnnotationSnapshotBaseDigest])
	if snapDigest == "" {
		return specImage, nil
	}
	wantDigest := snapDigest
	if _, after, ok := strings.Cut(snapDigest, "@"); ok && after != "" {
		wantDigest = after
	}
	snapBaseImage := strings.TrimSpace(snap.Annotations[devpilotv1alpha1.AnnotationSnapshotBaseImage])

	if specImage == "" {
		if snapBaseImage != "" {
			return pinnedImageRef(snapBaseImage, wantDigest), nil
		}
		if strings.Contains(snapDigest, "@") {
			return snapDigest, nil
		}
		return "", nil
	}

	specRef, err := name.ParseReference(specImage)
	if err != nil {
		return "", fmt.Errorf("parse spec.image %q: %w", specImage, err)
	}
	if d, isDigest := specRef.(name.Digest); isDigest {
		if d.DigestStr() != wantDigest {
			return "", fmt.Errorf("%w: spec.image %q specifies digest %s, but rootDisk.fromSnapshot %q was created from base image digest %s; "+
				"use the snapshot's base image digest or remove rootDisk.fromSnapshot",
				errImageDigestMismatch, specImage, d.DigestStr(), fromSnap, wantDigest)
		}
		return specImage, nil
	}

	if snapBaseImage != "" {
		if snapRef, snapErr := name.ParseReference(snapBaseImage); snapErr == nil {
			if specRef.Context().Name() != snapRef.Context().Name() {
				return "", fmt.Errorf("%w: spec.image %q does not match rootDisk.fromSnapshot %q base image %q (%s); "+
					"use the snapshot's base image repository or specify a matching digest",
					errImageDigestMismatch, specImage, fromSnap, snapBaseImage, wantDigest)
			}
		}
	}
	return pinnedImageRef(specImage, wantDigest), nil
}
