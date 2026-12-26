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
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
	"slices"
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
	"github.com/scclabs/devbox/internal/commitauth"
	"github.com/scclabs/devbox/internal/netutil"
	"github.com/scclabs/devbox/internal/policy"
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

// DevBoxPlatform is the default platform the operator resolves image configs for.
// Operators can override the target architecture globally via --target-arch or
// per-DevBox via spec.nodeSelector["kubernetes.io/arch"].
var DevBoxPlatform = v1.Platform{OS: "linux", Architecture: runtime.GOARCH}

// ImageInfo is everything the pod template needs from the base image.
type ImageInfo struct {
	// ImageRef is the reference the user asked for, recorded in status.activeImage
	// and the root disk metadata so a later rebase can tell what upper/ was built from.
	ImageRef string
	// PullImageRef is the optional mirror-rewritten reference used to pull the
	// image from a cluster-local mirror (e.g. Harbor Proxy Cache). Empty means
	// pull ImageRef directly.
	PullImageRef string
	// Digest is the platform specific manifest digest.
	Digest string
	// TotalSizeBytes is the sum of compressed layer sizes plus config blob size
	// reported by the image manifest. Zero means unknown.
	TotalSizeBytes int64
	// Entrypoint and Cmd reproduce the image's own start command.
	Entrypoint []string
	Cmd        []string
}

// EffectivePullImageRef returns PullImageRef when mirror rewriting is active,
// otherwise ImageRef.
func (i ImageInfo) EffectivePullImageRef() string {
	if s := strings.TrimSpace(i.PullImageRef); s != "" {
		return s
	}
	return i.ImageRef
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
	// Platform selects the OCI manifest platform to resolve. Zero defaults to
	// DevBoxPlatform (linux/runtime.GOARCH).
	Platform v1.Platform
	// AllowedInternalHosts lists operator-configured registry hosts allowed to
	// resolve to RFC1918/private/cluster-internal endpoints when Transport is nil.
	AllowedInternalHosts []string
	// CAFile optionally points to a PEM CA certificate bundle appended to the
	// system root pool when verifying private registries and pull-through mirrors.
	CAFile string
	// EmptyBodyRetryDelays optionally overrides the backoff schedule used when a
	// pull-through cache (e.g. Harbor Proxy Cache) returns a transient 0-byte
	// HTTP 200 response on a cold manifest or config blob fetch.
	EmptyBodyRetryDelays []time.Duration
}

const emptyOCISHA256Digest = "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

var defaultEmptyBodyRetryDelays = []time.Duration{
	300 * time.Millisecond,
	700 * time.Millisecond,
	1500 * time.Millisecond,
}

type ociPullEmptyRetryTransport struct {
	base   http.RoundTripper
	delays []time.Duration
}

func newOCIPullEmptyRetryTransport(base http.RoundTripper, delays []time.Duration) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	if len(delays) == 0 {
		delays = defaultEmptyBodyRetryDelays
	}
	return &ociPullEmptyRetryTransport{base: base, delays: delays}
}

func isNonEmptyOCIPullGet(req *http.Request) bool {
	if req == nil || req.Method != http.MethodGet || req.URL == nil {
		return false
	}
	if rng := strings.TrimSpace(req.Header.Get("Range")); rng != "" && !strings.HasPrefix(strings.ToLower(rng), "bytes=0-") {
		return false
	}
	p := req.URL.Path
	if !strings.HasPrefix(p, "/v2/") {
		return false
	}
	if idx := strings.LastIndex(p, "/manifests/"); idx > len("/v2") {
		ref := p[idx+len("/manifests/"):]
		return ref != "" && !strings.Contains(ref, "/")
	}
	if idx := strings.LastIndex(p, "/blobs/"); idx > len("/v2") {
		ref := p[idx+len("/blobs/"):]
		return ref != "" && !strings.Contains(ref, "/") && !strings.EqualFold(ref, emptyOCISHA256Digest)
	}
	return false
}

type prependedReadCloser struct {
	first   byte
	hasByte bool
	body    io.ReadCloser
}

func (p *prependedReadCloser) Read(buf []byte) (int, error) {
	if len(buf) == 0 {
		return 0, nil
	}
	if p.hasByte {
		buf[0] = p.first
		p.hasByte = false
		return 1, nil
	}
	return p.body.Read(buf)
}

func (p *prependedReadCloser) Close() error {
	return p.body.Close()
}

func (t *ociPullEmptyRetryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if !isNonEmptyOCIPullGet(req) {
		return t.base.RoundTrip(req)
	}
	ctx := req.Context()
	for attempt := 0; attempt <= len(t.delays); attempt++ {
		attemptReq := req
		if attempt > 0 {
			attemptReq = req.Clone(ctx)
		}
		resp, err := t.base.RoundTrip(attemptReq)
		if err != nil || resp == nil || resp.Body == nil || resp.StatusCode != http.StatusOK {
			return resp, err
		}
		emptyBody := false
		if resp.ContentLength == 0 || strings.TrimSpace(resp.Header.Get("Content-Length")) == "0" {
			emptyBody = true
		} else if resp.ContentLength < 0 {
			var probe [1]byte
			for {
				n, rErr := resp.Body.Read(probe[:])
				if n > 0 {
					resp.Body = &prependedReadCloser{first: probe[0], hasByte: true, body: resp.Body}
					return resp, nil
				}
				if rErr == io.EOF {
					emptyBody = true
					break
				}
				if rErr != nil {
					_ = resp.Body.Close()
					return nil, rErr
				}
			}
		}
		if !emptyBody || attempt == len(t.delays) {
			return resp, nil
		}
		_ = resp.Body.Close()
		timer := time.NewTimer(t.delays[attempt])
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
	return t.base.RoundTrip(req)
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
		tr, err = safeRegistryTransportFor(r.AllowedInternalHosts, r.CAFile)
		if err != nil {
			return ImageInfo{}, fmt.Errorf("configure registry transport for %q: %w", image, err)
		}
	}
	platform := r.Platform
	if platform.OS == "" {
		platform.OS = DevBoxPlatform.OS
	}
	if platform.Architecture == "" {
		platform.Architecture = DevBoxPlatform.Architecture
	}
	img, err := remote.Image(ref,
		remote.WithContext(ctx),
		remote.WithAuthFromKeychain(keychain),
		remote.WithPlatform(platform),
		remote.WithTransport(newOCIPullEmptyRetryTransport(
			netutil.NewCappedTransport(tr, maxRegistryResponseBytes),
			r.EmptyBodyRetryDelays,
		)),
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
		if policy.IsForbiddenImageConfigEnvName(key) {
			return fmt.Errorf("image %q defines forbidden environment variable %q", image, key)
		}
	}
	return nil
}

var (
	sharedRegistryTransportMu sync.Mutex
	sharedRegistryTransports  = map[string]http.RoundTripper{}
)

// safeRegistryTransportFor returns a cached SSRF-hardened HTTP transport whose
// internal-host allowlist is scoped strictly to operator-configured registries
// and whose TLS pool optionally trusts an operator-supplied CA bundle file.
func safeRegistryTransportFor(allowedInternalHosts []string, caFile string) (http.RoundTripper, error) {
	normalized := make([]string, 0, len(allowedInternalHosts))
	for _, h := range allowedInternalHosts {
		if trimmed := strings.ToLower(strings.TrimSpace(h)); trimmed != "" && !slices.Contains(normalized, trimmed) {
			normalized = append(normalized, trimmed)
		}
	}
	slices.Sort(normalized)

	cleanCA := strings.TrimSpace(caFile)
	caKey := ""
	if cleanCA != "" {
		st, err := os.Stat(cleanCA)
		if err != nil {
			return nil, fmt.Errorf("stat registry CA file %q: %w", cleanCA, err)
		}
		caKey = fmt.Sprintf("|ca=%s@%d:%d", cleanCA, st.Size(), st.ModTime().UnixNano())
	}
	cacheKey := strings.Join(normalized, ",") + caKey

	sharedRegistryTransportMu.Lock()
	if tr, ok := sharedRegistryTransports[cacheKey]; ok {
		sharedRegistryTransportMu.Unlock()
		return tr, nil
	}
	sharedRegistryTransportMu.Unlock()

	var tlsCfg *tls.Config
	if cleanCA != "" {
		pemData, err := commitauth.LoadCAPEM(cleanCA)
		if err != nil {
			return nil, err
		}
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		pool.AppendCertsFromPEM(pemData)
		tlsCfg = &tls.Config{
			MinVersion: tls.VersionTLS12,
			RootCAs:    pool,
		}
	}

	tr := netutil.NewSafeRoundTripper(netutil.SafeTransportOptions{
		AllowedInternalHosts:  normalized,
		TLSClientConfig:       tlsCfg,
		ResponseHeaderTimeout: 20 * time.Second,
	})

	sharedRegistryTransportMu.Lock()
	if existing, ok := sharedRegistryTransports[cacheKey]; ok {
		sharedRegistryTransportMu.Unlock()
		return existing, nil
	}
	if len(sharedRegistryTransports) >= 32 {
		clear(sharedRegistryTransports)
	}
	sharedRegistryTransports[cacheKey] = tr
	sharedRegistryTransportMu.Unlock()
	return tr, nil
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
	if h, p, err := net.SplitHostPort(host); err == nil {
		host = net.JoinHostPort(strings.TrimRight(h, "."), p)
	} else {
		host = strings.TrimRight(host, ".")
	}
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

type keychainCandidate struct {
	key     secretRefKey
	userRef bool
}

func (r *DevBoxReconciler) allowOperatorRegistrySecretForImage(namespace, targetImage string) bool {
	if len(r.Config.CommitAllowedRepositories) == 0 {
		return true
	}
	imgRepo := imageRepoFromRef(targetImage)
	return imgRepo != "" && r.Config.RepositoryAllowed(namespace, imgRepo)
}

// AllowOperatorCommitPullSecretForImage reports whether the operator's
// --commit-pull-secret in namespace may be used to resolve or pull targetImage.
// When CommitAllowedRepositories is configured, targetImage must belong either
// to namespace's allowed repository pattern or to an explicit
// CommitTokenExchangePublicPrefixes entry so a shared pull robot cannot be used
// to inspect or warm-node-boot another tenant's private repository.
func (c Config) AllowOperatorCommitPullSecretForImage(namespace, targetImage string) bool {
	if len(c.CommitAllowedRepositories) == 0 {
		return true
	}
	ref, err := name.ParseReference(strings.TrimSpace(targetImage), name.WeakValidation)
	if err != nil {
		return false
	}
	repoFull := ref.Context().Name()
	if repoFull != "" && c.RepositoryAllowed(namespace, repoFull) {
		return true
	}
	return c.TokenExchangePublicPrefixAllowed(ref.Context().RegistryStr(), ref.Context().RepositoryStr())
}

func (r *DevBoxReconciler) imageKeychain(ctx context.Context, box *devpilotv1alpha1.DevBox) authn.Keychain {
	if box == nil {
		return authn.DefaultKeychain
	}
	return r.imageKeychainForImage(ctx, box, box.Spec.Image)
}

func (r *DevBoxReconciler) imageKeychainForImage(ctx context.Context, box *devpilotv1alpha1.DevBox, targetImage string) authn.Keychain {
	if box == nil || r.reader() == nil {
		return authn.DefaultKeychain
	}
	if strings.TrimSpace(targetImage) == "" {
		targetImage = box.Spec.Image
	}
	candidates := make([]keychainCandidate, 0, len(box.Spec.ImagePullSecrets)+2)
	seen := make(map[secretRefKey]struct{}, len(box.Spec.ImagePullSecrets)+2)
	addCandidate := func(ns, secretName string, userRef bool) {
		secretName = strings.TrimSpace(secretName)
		if ns == "" || secretName == "" {
			return
		}
		if userRef && (policy.IsManagedSecretName(secretName) ||
			(r.Config.RegistrySecret != "" && secretName == r.Config.RegistrySecret) ||
			(strings.TrimSpace(r.Config.CommitPullSecret) != "" && secretName == strings.TrimSpace(r.Config.CommitPullSecret))) {
			return
		}
		k := secretRefKey{namespace: ns, secret: secretName}
		if _, dup := seen[k]; dup {
			return
		}
		seen[k] = struct{}{}
		candidates = append(candidates, keychainCandidate{key: k, userRef: userRef})
	}
	for _, ref := range box.Spec.ImagePullSecrets {
		addCandidate(box.Namespace, ref.Name, true)
	}
	// Only include the operator's RegistrySecret when the requested target image
	// belongs to this namespace's authorized commit repository namespace (or when
	// no commit repository restriction is configured and the secret lives in the
	// DevBox's own namespace). Never use a shared operator registry credential
	// to resolve another tenant's private repository.
	if r.Config.RegistrySecret != "" && r.allowOperatorRegistrySecretForImage(box.Namespace, targetImage) {
		addCandidate(box.Namespace, r.Config.RegistrySecret, false)
	}
	if pullSecret := strings.TrimSpace(r.Config.CommitPullSecret); pullSecret != "" &&
		!policy.IsManagedSecretName(pullSecret) &&
		r.Config.AllowOperatorCommitPullSecretForImage(box.Namespace, targetImage) {
		addCandidate(box.Namespace, pullSecret, false)
	}
	if len(candidates) == 0 {
		return authn.DefaultKeychain
	}
	secrets := make([]*corev1.Secret, 0, len(candidates))
	for _, c := range candidates {
		sec := &corev1.Secret{}
		if err := r.reader().Get(ctx, types.NamespacedName{Namespace: c.key.namespace, Name: c.key.secret}, sec); err == nil {
			if isManagedDevBoxSecret(sec) {
				continue
			}
			secrets = append(secrets, sec)
		}
	}
	return dockerConfigKeychain(secrets...)
}

func imageRepoFromRef(raw string) string {
	ref, err := name.ParseReference(strings.TrimSpace(raw), name.WeakValidation)
	if err != nil {
		return ""
	}
	return ref.Context().Name()
}

func resolveWithKeychain(ctx context.Context, resolver ImageResolver, image string, keychainFn func() authn.Keychain) (ImageInfo, error) {
	return resolveWithOptions(ctx, resolver, image, "", nil, "", keychainFn)
}

func resolveWithOptions(
	ctx context.Context,
	resolver ImageResolver,
	image, targetArch string,
	allowedInternalHosts []string,
	caFile string,
	keychainFn func() authn.Keychain,
) (ImageInfo, error) {
	configure := func(rr RegistryResolver) RegistryResolver {
		if rr.Keychain == nil && keychainFn != nil {
			rr.Keychain = keychainFn()
		}
		if rr.Platform.Architecture == "" && strings.TrimSpace(targetArch) != "" {
			rr.Platform = v1.Platform{OS: DevBoxPlatform.OS, Architecture: strings.TrimSpace(targetArch)}
		}
		if len(rr.AllowedInternalHosts) == 0 && len(allowedInternalHosts) > 0 {
			rr.AllowedInternalHosts = allowedInternalHosts
		}
		if strings.TrimSpace(rr.CAFile) == "" && strings.TrimSpace(caFile) != "" {
			rr.CAFile = strings.TrimSpace(caFile)
		}
		return rr
	}
	switch res := resolver.(type) {
	case RegistryResolver:
		return configure(res).Resolve(ctx, image)
	case *RegistryResolver:
		if res == nil {
			return configure(RegistryResolver{}).Resolve(ctx, image)
		}
		return configure(*res).Resolve(ctx, image)
	default:
		return resolver.Resolve(ctx, image)
	}
}

// targetArchForSelector returns the architecture constrained by nodeSelector
// ("kubernetes.io/arch") or falls back to cfg.EffectiveArch().
func targetArchForSelector(cfg Config, nodeSelector map[string]string) string {
	if arch := strings.TrimSpace(nodeSelector[corev1.LabelArchStable]); arch != "" {
		return arch
	}
	return cfg.EffectiveArch()
}

// errImageRegistryForbidden is returned when a DevBox or Rebase target image
// is outside Config.AllowedImageRegistries.
var errImageRegistryForbidden = policy.ErrImageRegistryForbidden

// validateImageAllowed verifies image against Config.AllowedImageRegistries and
// returns a clear error wrapping errImageRegistryForbidden when disallowed.
func validateImageAllowed(cfg Config, image string) error {
	trimmed := strings.TrimSpace(image)
	if trimmed == "" || len(cfg.AllowedImageRegistries) == 0 {
		return nil
	}
	return policy.ValidateImageAllowed(trimmed, cfg.AllowedImageRegistries)
}

// validatePinnedImageAllowed verifies that imageRef—and the pinned repo@digest
// reference when digest is non-empty—is syntactically valid and permitted by
// Config.AllowedImageRegistries.
func validatePinnedImageAllowed(cfg Config, imageRef, digest string) error {
	trimmed := strings.TrimSpace(imageRef)
	if trimmed == "" {
		return nil
	}
	return policy.ValidatePinnedImageAllowed(trimmed, strings.TrimSpace(digest), cfg.AllowedImageRegistries)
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
	wantDigest := policy.NormalizeDigest(snapDigest)
	if wantDigest == "" {
		wantDigest = snapDigest
		if _, after, ok := strings.Cut(snapDigest, "@"); ok && after != "" {
			wantDigest = after
		}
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
