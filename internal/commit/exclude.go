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

package commit

import (
	"fmt"
	"path"
	"strings"
)

// defaultExcludeRules carry runtime state and platform injected secrets that
// must never be frozen into an image (see README.md).
//
// The paths are relative to the layer root, which is the container root after
// pivot_root, so "etc/hosts" is /etc/hosts inside the devbox.
var defaultExcludeRules = []string{
	// runtime and pseudo file systems
	"tmp/**", "var/tmp/**", "run/**", "var/run/**", "proc/**", "sys/**", "dev/**",

	// files the kubelet and the container runtime inject per pod. A 0 byte
	// nvidia-smi or libcuda.so placeholder left behind by the NVIDIA toolkit
	// would otherwise shadow the real driver mount in the new image.
	"etc/hosts", "etc/hostname", "etc/resolv.conf",

	// platform injected credentials and per-instance state
	"etc/ssh/ssh_host_*_key", "etc/ssh/ssh_host_*_key.pub",
	"etc/profile.d/zz-devbox-docker.sh",
	"run/secrets/**", "var/run/secrets/**",
	"var/lib/devbox/**",

	// user credentials and tokens that must not be baked into committed images
	// (covers /root, /home/*, and non-root workingDir homes such as /workspace or /app)
	"root/.ssh/id_*", "home/*/.ssh/id_*", "*/.ssh/id_*",
	"root/.ssh/*.pem", "home/*/.ssh/*.pem", "*/.ssh/*.pem",
	"root/.ssh/*.key", "home/*/.ssh/*.key", "*/.ssh/*.key",
	"root/.ssh/authorized_keys", "home/*/.ssh/authorized_keys", "*/.ssh/authorized_keys",
	"root/.kube/**", "home/*/.kube/**", "*/.kube/**",
	"root/.docker/config.json", "home/*/.docker/config.json", "*/.docker/config.json",
	"root/.netrc", "home/*/.netrc", "*/.netrc",
	"root/.npmrc", "home/*/.npmrc", "*/.npmrc",
	"root/.pypirc", "home/*/.pypirc", "*/.pypirc",
	"root/.pgpass", "home/*/.pgpass", "*/.pgpass",
	"root/.git-credentials", "home/*/.git-credentials", "*/.git-credentials",
	"root/.aws/credentials", "home/*/.aws/credentials", "*/.aws/credentials",
	"root/.aws/sso/cache/**", "home/*/.aws/sso/cache/**", "*/.aws/sso/cache/**",
	"root/.config/gh/hosts.yml", "home/*/.config/gh/hosts.yml", "*/.config/gh/hosts.yml",
	"root/.config/gcloud/**", "home/*/.config/gcloud/**", "*/.config/gcloud/**",
	"root/.azure/**", "home/*/.azure/**", "*/.azure/**",
	"root/.vault-token", "home/*/.vault-token", "*/.vault-token",
	"root/.cache/huggingface/token", "home/*/.cache/huggingface/token", "*/.cache/huggingface/token",
	"root/.cache/huggingface/stored_tokens", "home/*/.cache/huggingface/stored_tokens", "*/.cache/huggingface/stored_tokens",
}

// packageCacheRules are dropped when CleanPackageCache is set. They are large,
// cheap to recreate, and never part of a reproducible environment.
var packageCacheRules = []string{
	"var/cache/apt/archives/**",
	"root/.cache/pip/**",
	"home/*/.cache/pip/**",
	"*/.cache/pip/**",
	"root/.cache/uv/**",
	"home/*/.cache/uv/**",
	"*/.cache/uv/**",
	"root/.npm/_cacache/**",
	"home/*/.npm/_cacache/**",
	"*/.npm/_cacache/**",
}

const globMetaChars = "*?[\\"

// wildcardRule is a compiled glob that contains at least one wildcard character.
type wildcardRule struct {
	pattern string
	// baseDepth is the number of '/'-separated segments in pattern (or in the
	// prefix before "/**" when subtree is true).
	baseDepth int
	subtree   bool
	// starDir is set for wildcard patterns ending in "/*" so the containing
	// directory itself is also hidden via path.Match(starDir, rel).
	starDir string
}

func (r wildcardRule) match(rel string, relDepth int) bool {
	if r.subtree {
		prefix, ok := prefixAtDepth(rel, r.baseDepth)
		if !ok {
			return false
		}
		matched, _ := path.Match(r.pattern, prefix)
		return matched
	}
	if relDepth == r.baseDepth {
		if matched, _ := path.Match(r.pattern, rel); matched {
			return true
		}
	}
	if r.starDir != "" && relDepth == r.baseDepth-1 {
		matched, _ := path.Match(r.starDir, rel)
		return matched
	}
	return false
}

// excludeMatcher indexes compiled exclude patterns by exact literal path,
// literal subtree prefix, and first path segment so non-matching paths outside
// excluded top-level trees resolve in O(1) without allocating.
type excludeMatcher struct {
	exact               map[string]struct{}
	subtrees            map[string]struct{}
	subtreeFirstSegs    map[string]struct{}
	wildcardsByFirstSeg map[string][]wildcardRule
	globalWildcards     []wildcardRule
}

// compileExcludes merges the defaults, the optional cache rules and the
// caller's globs. A bad pattern is a user error worth reporting, not something
// to skip silently.
func compileExcludes(extra []string, cleanPackageCache bool) (*excludeMatcher, error) {
	total := len(defaultExcludeRules) + len(extra)
	if cleanPackageCache {
		total += len(packageCacheRules)
	}
	patterns := make([]string, 0, total)
	patterns = append(patterns, defaultExcludeRules...)
	if cleanPackageCache {
		patterns = append(patterns, packageCacheRules...)
	}
	patterns = append(patterns, extra...)

	m := &excludeMatcher{
		exact:               make(map[string]struct{}, total),
		subtrees:            make(map[string]struct{}),
		subtreeFirstSegs:    make(map[string]struct{}),
		wildcardsByFirstSeg: make(map[string][]wildcardRule),
	}

	for _, raw := range patterns {
		pattern := strings.Trim(strings.TrimSpace(raw), "/")
		if pattern == "" {
			continue
		}
		if err := validateGlobPattern(raw, pattern); err != nil {
			return nil, err
		}
		if base, ok := strings.CutSuffix(pattern, "/**"); ok {
			if base == "" {
				continue
			}
			if !strings.ContainsAny(base, globMetaChars) {
				m.exact[base] = struct{}{}
				m.subtrees[base] = struct{}{}
				m.subtreeFirstSegs[firstSegment(base)] = struct{}{}
				continue
			}
			rule := wildcardRule{
				pattern:   base,
				baseDepth: segmentCount(base),
				subtree:   true,
			}
			m.addWildcard(rule)
			continue
		}

		if !strings.ContainsAny(pattern, globMetaChars) {
			m.exact[pattern] = struct{}{}
			continue
		}

		rule := wildcardRule{
			pattern:   pattern,
			baseDepth: segmentCount(pattern),
		}
		if base, ok := strings.CutSuffix(pattern, "/*"); ok && base != "" {
			if !strings.ContainsAny(base, globMetaChars) {
				// "dir/*" also hides dir itself so an empty directory is not
				// emitted just to hold nothing.
				m.exact[base] = struct{}{}
			} else {
				rule.starDir = base
			}
		}
		m.addWildcard(rule)
	}
	return m, nil
}

func (m *excludeMatcher) addWildcard(rule wildcardRule) {
	first := firstSegment(rule.pattern)
	if !strings.ContainsAny(first, globMetaChars) {
		m.wildcardsByFirstSeg[first] = append(m.wildcardsByFirstSeg[first], rule)
		return
	}
	m.globalWildcards = append(m.globalWildcards, rule)
}

// validateGlobPattern validates every '/'-separated segment of pattern via
// path.Match(seg, "") so malformed syntax in later segments (e.g. "foo/[bad")
// is never skipped due to an earlier segment mismatch.
func validateGlobPattern(raw, pattern string) error {
	for seg := range strings.SplitSeq(pattern, "/") {
		if _, err := path.Match(seg, ""); err != nil {
			return fmt.Errorf("invalid exclude pattern %q: %w", raw, err)
		}
	}
	if _, err := path.Match(pattern, ""); err != nil {
		return fmt.Errorf("invalid exclude pattern %q: %w", raw, err)
	}
	return nil
}

// matched reports whether a layer-relative slash-separated path is excluded.
func (m *excludeMatcher) matched(rel string) bool {
	if m == nil || rel == "" {
		return false
	}
	if _, ok := m.exact[rel]; ok {
		return true
	}

	first := firstSegment(rel)
	if _, hasSub := m.subtreeFirstSegs[first]; hasSub {
		for i := range len(rel) {
			if rel[i] == '/' {
				if _, ok := m.subtrees[rel[:i]]; ok {
					return true
				}
			}
		}
	}

	segWildcards := m.wildcardsByFirstSeg[first]
	if len(segWildcards) == 0 && len(m.globalWildcards) == 0 {
		return false
	}

	depth := segmentCount(rel)
	for _, rule := range segWildcards {
		if rule.match(rel, depth) {
			return true
		}
	}
	for _, rule := range m.globalWildcards {
		if rule.match(rel, depth) {
			return true
		}
	}
	return false
}

// excludesMatched reports whether a layer relative path is excluded.
func excludesMatched(matcher *excludeMatcher, rel string) bool {
	return matcher.matched(rel)
}

func firstSegment(p string) string {
	if seg, _, ok := strings.Cut(p, "/"); ok {
		return seg
	}
	return p
}

func segmentCount(p string) int {
	return strings.Count(p, "/") + 1
}

// prefixAtDepth returns the first depth '/'-separated segments of p without
// allocating, or ("", false) when p has fewer than depth segments.
func prefixAtDepth(p string, depth int) (string, bool) {
	seen := 0
	for i := range len(p) {
		if p[i] == '/' {
			seen++
			if seen == depth {
				return p[:i], true
			}
		}
	}
	if seen+1 == depth {
		return p, true
	}
	return "", false
}
