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
	"fmt"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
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
}

// Resolve implements ImageResolver.
func (r RegistryResolver) Resolve(ctx context.Context, image string) (ImageInfo, error) {
	ref, err := name.ParseReference(image)
	if err != nil {
		return ImageInfo{}, fmt.Errorf("parse image reference %q: %w", image, err)
	}
	keychain := r.Keychain
	if keychain == nil {
		keychain = authn.DefaultKeychain
	}
	img, err := remote.Image(ref,
		remote.WithContext(ctx),
		remote.WithAuthFromKeychain(keychain),
		remote.WithPlatform(DevBoxPlatform),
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
	var totalSize int64
	for _, layer := range manifest.Layers {
		totalSize += layer.Size
	}
	totalSize += manifest.Config.Size
	config, err := img.ConfigFile()
	if err != nil {
		return ImageInfo{}, fmt.Errorf("config of %q: %w", image, err)
	}
	return ImageInfo{
		ImageRef:       image,
		Digest:         digest.String(),
		TotalSizeBytes: totalSize,
		Entrypoint:     append([]string{}, config.Config.Entrypoint...),
		Cmd:            append([]string{}, config.Config.Cmd...),
	}, nil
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
