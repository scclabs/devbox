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
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"slices"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

const (
	testDigest64            = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	testBlankSpaces         = "   "
	testRegistryNVCR        = "nvcr.io"
	testRegistryLocalPort   = "cr.local:5000"
	testWildcardExample     = "*.example.com"
	testWildcardExamplePort = "*.example.com:5000"
	testRegExample          = "reg.example.com"
	testUbuntuImage         = "ubuntu:24.04"
	testPyTorchImage        = "nvcr.io/nvidia/pytorch:25.08"
	testInvalidRef          = ":::invalid-ref"
	testDockerHubUbuntu     = "docker.io/ubuntu"
	testTolOpExists         = "Exists"
	testTolOpEqual          = "Equal"
)

func TestNormalizeRegistry(t *testing.T) {
	t.Parallel()

	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{testBlankSpaces, ""},
		{"https:///", ""},
		{"https://", ""},
		{"http://:5000/", ""},
		{CanonicalDockerHub, CanonicalDockerHub},
		{"DOCKER.IO", CanonicalDockerHub},
		{"index.docker.io", CanonicalDockerHub},
		{"registry-1.docker.io", CanonicalDockerHub},
		{"https://index.docker.io/v1/", CanonicalDockerHub},
		{"https://registry-1.docker.io/v2/", CanonicalDockerHub},
		{"docker.io.", CanonicalDockerHub},
		{"index.docker.io.", CanonicalDockerHub},
		{"HTTPS://GHCR.IO/scclabs/devbox", "ghcr.io"},
		{"nvcr.io.", testRegistryNVCR},
		{"cr.local:5000/team-a/app", testRegistryLocalPort},
		{"CR.LOCAL.:5000/team-a", testRegistryLocalPort},
		{testWildcardExample, testWildcardExample},
		{"*.Example.COM:5000/org", testWildcardExamplePort},
	}
	for _, tc := range cases {
		if got := NormalizeRegistry(tc.in); got != tc.want {
			t.Errorf("NormalizeRegistry(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestImageRegistry(t *testing.T) {
	t.Parallel()

	cases := []struct {
		ref     string
		want    string
		wantErr bool
	}{
		{testUbuntuImage, CanonicalDockerHub, false},
		{"docker.io/library/ubuntu:24.04", CanonicalDockerHub, false},
		{"index.docker.io/library/ubuntu:24.04", CanonicalDockerHub, false},
		{"registry-1.docker.io/library/ubuntu:24.04", CanonicalDockerHub, false},
		{"ubuntu@" + testDigest64, CanonicalDockerHub, false},
		{testPyTorchImage, testRegistryNVCR, false},
		{"nvcr.io/nvidia/pytorch@" + testDigest64, testRegistryNVCR, false},
		{"nvcr.io/nvidia/pytorch:25.08@" + testDigest64, testRegistryNVCR, false},
		{"cr.local:5000/team-a/img:v1", testRegistryLocalPort, false},
		{"", "", true},
		{testBlankSpaces, "", true},
		{"ubuntu:24.04 extra", "", true},
		{"ubuntu:24.04\n", "", true},
		{" ubuntu:24.04 ", "", true},
		{"\tubuntu:24.04", "", true},
		{"ubuntu\n:24.04", "", true},
		{testInvalidRef, "", true},
		{"nvcr.io/nvidia/pytorch@sha256:short", "", true},
	}
	for _, tc := range cases {
		got, err := ImageRegistry(tc.ref)
		if (err != nil) != tc.wantErr {
			t.Errorf("ImageRegistry(%q) err = %v, wantErr %v", tc.ref, err, tc.wantErr)
			continue
		}
		if !tc.wantErr && got != tc.want {
			t.Errorf("ImageRegistry(%q) = %q, want %q", tc.ref, got, tc.want)
		}
	}
}

func TestMatchRegistry(t *testing.T) {
	t.Parallel()

	cases := []struct {
		reg  string
		pat  string
		want bool
	}{
		{CanonicalDockerHub, CanonicalDockerHub, true},
		{"index.docker.io", CanonicalDockerHub, true},
		{"registry-1.docker.io", "https://index.docker.io/v1/", true},
		{"", CanonicalDockerHub, false},
		{"https:///", CanonicalDockerHub, false},
		{CanonicalDockerHub, "", false},
		{CanonicalDockerHub, testBlankSpaces, false},
		{testRegistryNVCR, testRegistryNVCR, true},
		{"nvcr.io.evil.com", testRegistryNVCR, false},
		{testRegExample, testWildcardExample, true},
		{"a.b.example.com", testWildcardExample, true},
		{"example.com", testWildcardExample, false},
		{"notexample.com", testWildcardExample, false},
		{"reg.example.com.evil.com", testWildcardExample, false},
		{"reg.example.com:5000", testWildcardExample, false},
		{"reg.example.com:5000", testWildcardExamplePort, true},
		{testRegExample, testWildcardExamplePort, false},
		{testRegExample, "*.", false},
		{testRegExample, "*", false},
		{"a.b.example.com", "*.*.example.com", false},
		{"a.example.com", "*..example.com", false},
	}
	for _, tc := range cases {
		if got := MatchRegistry(tc.reg, tc.pat); got != tc.want {
			t.Errorf("MatchRegistry(%q, %q) = %v, want %v", tc.reg, tc.pat, got, tc.want)
		}
	}
}

func TestValidateImageAllowed(t *testing.T) {
	t.Parallel()

	if err := ValidateImageAllowed("anything.example.com/team/img:v1", nil); err != nil {
		t.Fatalf("empty allowlist must allow any valid image, got %v", err)
	}
	for _, bad := range []string{
		"",
		testBlankSpaces,
		testInvalidRef,
		"ubuntu:24.04\n",
		" ubuntu:24.04 ",
		"ubuntu:24.04\x00",
		"nvcr.io/nvidia/pytorch@sha256:bad",
		"nvcr.io/nvidia/pytorch:25.08 extra",
	} {
		if err := ValidateImageAllowed(bad, nil); !errors.Is(err, ErrImageRegistryForbidden) {
			t.Errorf("ValidateImageAllowed(%q, nil) = %v, want ErrImageRegistryForbidden", bad, err)
		}
	}

	allowedList := []string{
		testRegistryNVCR,
		"https://ghcr.io/scclabs/",
		"docker.io/library",
		testDockerHubUbuntu,
		"cr.local:5000/team-a",
		"*.corp.example.com/ml",
		"*.trusted.io",
	}

	okImages := []string{
		testPyTorchImage,
		"nvcr.io/nvidia/pytorch@" + testDigest64,
		"nvcr.io/nvidia/pytorch:25.08@" + testDigest64,
		"ghcr.io/scclabs/devbox:v0.9.0",
		"ghcr.io/scclabs/sub/devbox@" + testDigest64,
		testUbuntuImage,
		"ubuntu@" + testDigest64,
		"docker.io/library/alpine:3.20",
		"index.docker.io/library/alpine:3.20",
		"registry-1.docker.io/library/alpine:3.20",
		"cr.local:5000/team-a/my-img:v1",
		"cr.local:5000/team-a/my-img@" + testDigest64,
		"harbor.corp.example.com/ml/trainer:v1",
		"reg.trusted.io/any/repo:latest",
	}
	for _, img := range okImages {
		if err := ValidateImageAllowed(img, allowedList); err != nil {
			t.Errorf("ValidateImageAllowed(%q) = %v, want nil", img, err)
		}
	}

	deniedImages := []string{
		"",
		testBlankSpaces,
		"nvcr.io.evil.com/nvidia/pytorch:25.08",
		"ghcr.io/scclabs-evil/devbox:v0.9.0",
		"pytorch/pytorch:2.4.0",
		"cr.local:5000/team-b/my-img:v1",
		"harbor.corp.example.com/other/trainer:v1",
		"corp.example.com/ml/trainer:v1",
		"trusted.io/repo:v1",
		"reg.trusted.io:5000/repo:v1",
		testInvalidRef,
		"nvcr.io/nvidia/pytorch@sha256:bad",
		"nvcr.io/nvidia/pytorch:25.08 extra",
	}
	for _, img := range deniedImages {
		err := ValidateImageAllowed(img, allowedList)
		if !errors.Is(err, ErrImageRegistryForbidden) {
			t.Errorf("ValidateImageAllowed(%q) = %v, want ErrImageRegistryForbidden", img, err)
		}
	}

	// Docker Hub shorthand allowlist entry ("docker.io/ubuntu") must allow "ubuntu:24.04"
	// while still rejecting "alpine:3.20" and "evil/ubuntu:24.04".
	shorthandOnly := []string{testDockerHubUbuntu}
	if err := ValidateImageAllowed(testUbuntuImage, shorthandOnly); err != nil {
		t.Errorf("shorthand docker.io/ubuntu rejected ubuntu:24.04: %v", err)
	}
	if err := ValidateImageAllowed("alpine:3.20", shorthandOnly); !errors.Is(err, ErrImageRegistryForbidden) {
		t.Errorf("shorthand docker.io/ubuntu allowed alpine:3.20")
	}
	if err := ValidateImageAllowed("evil/ubuntu:24.04", shorthandOnly); !errors.Is(err, ErrImageRegistryForbidden) {
		t.Errorf("shorthand docker.io/ubuntu allowed evil/ubuntu:24.04")
	}
}

func TestPinImageDigest(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		base   string
		digest string
		want   string
	}{
		{
			name:   "tagged image gets digest pinned",
			base:   testPyTorchImage,
			digest: testDigest64,
			want:   "nvcr.io/nvidia/pytorch@" + testDigest64,
		},
		{
			name:   "registry port preserved while stripping tag",
			base:   "localhost:5000/team/pytorch:v1",
			digest: testDigest64,
			want:   "localhost:5000/team/pytorch@" + testDigest64,
		},
		{
			name:   "registry port without tag preserved",
			base:   "localhost:5000/team/pytorch",
			digest: testDigest64,
			want:   "localhost:5000/team/pytorch@" + testDigest64,
		},
		{
			name:   "full repo@digest extracts digest and pins to imageRef repo",
			base:   testPyTorchImage,
			digest: "nvcr.io/nvidia/pytorch@" + testDigest64,
			want:   "nvcr.io/nvidia/pytorch@" + testDigest64,
		},
		{
			name:   "untrusted repo@digest cannot swap registry or repository",
			base:   testPyTorchImage,
			digest: "evil.io/attacker/pwn@" + testDigest64,
			want:   "nvcr.io/nvidia/pytorch@" + testDigest64,
		},
		{
			name:   "invalid digest with @ is ignored instead of returned verbatim",
			base:   testPyTorchImage,
			digest: "evil.io/attacker/pwn@sha256:notvalid",
			want:   testPyTorchImage,
		},
		{
			name:   "empty digest keeps base image",
			base:   testUbuntuImage,
			digest: "",
			want:   testUbuntuImage,
		},
		{
			name:   "empty base returns normalized digest only",
			base:   "",
			digest: testDigest64,
			want:   testDigest64,
		},
		{
			name:   "empty base strips untrusted repo prefix from digest",
			base:   "",
			digest: "evil.io/attacker/pwn@" + testDigest64,
			want:   testDigest64,
		},
		{
			name:   "empty base with invalid digest returns empty",
			base:   "",
			digest: "evil.io/attacker/pwn@bad",
			want:   "",
		},
		{
			name:   "bare docker hub image resolves to canonical repo@digest",
			base:   testUbuntuImage,
			digest: testDigest64,
			want:   "index.docker.io/library/ubuntu@" + testDigest64,
		},
		{
			name:   "existing digest replaced",
			base:   "nvcr.io/nvidia/pytorch@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			digest: testDigest64,
			want:   "nvcr.io/nvidia/pytorch@" + testDigest64,
		},
		{
			name:   "unparseable base returns base",
			base:   testInvalidRef,
			digest: testDigest64,
			want:   testInvalidRef,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := PinImageDigest(tc.base, tc.digest); got != tc.want {
				t.Errorf("PinImageDigest(%q, %q) = %q, want %q", tc.base, tc.digest, got, tc.want)
			}
		})
	}
}

func TestNormalizeDigestAndValidatePinnedImageAllowed(t *testing.T) {
	t.Parallel()

	digestCases := []struct {
		in   string
		want string
	}{
		{testDigest64, testDigest64},
		{"  " + testDigest64 + "  ", testDigest64},
		{"nvcr.io/nvidia/pytorch@" + testDigest64, testDigest64},
		{"evil.io/attacker/pwn@" + testDigest64, testDigest64},
		{"a@b@" + testDigest64, testDigest64},
		{"", ""},
		{testBlankSpaces, ""},
		{"sha256:short", ""},
		{"sha256:" + strings.Repeat("A", 64), ""},
		{"md5:" + strings.Repeat("a", 32), ""},
		{testDigest64 + "\n", ""},
		{testDigest64 + " extra", ""},
		{"evil.io/attacker/pwn:latest", ""},
	}
	for _, tc := range digestCases {
		if got := NormalizeDigest(tc.in); got != tc.want {
			t.Errorf("NormalizeDigest(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	allowed := []string{testRegistryNVCR, testDockerHubUbuntu}
	if err := ValidatePinnedImageAllowed(testPyTorchImage, "", allowed); err != nil {
		t.Errorf("ValidatePinnedImageAllowed without digest: %v", err)
	}
	if err := ValidatePinnedImageAllowed(testPyTorchImage, testDigest64, allowed); err != nil {
		t.Errorf("ValidatePinnedImageAllowed with valid digest: %v", err)
	}
	if err := ValidatePinnedImageAllowed(testPyTorchImage, "nvcr.io/nvidia/pytorch@"+testDigest64, allowed); err != nil {
		t.Errorf("ValidatePinnedImageAllowed with matching repo@digest: %v", err)
	}
	if err := ValidatePinnedImageAllowed(testUbuntuImage, testDigest64, allowed); err != nil {
		t.Errorf("ValidatePinnedImageAllowed with Docker Hub shorthand: %v", err)
	}
	for _, bad := range []struct {
		img    string
		digest string
	}{
		{testPyTorchImage, "sha256:bad"},
		{testPyTorchImage, testBlankSpaces},
		{testPyTorchImage, testDigest64 + "\n"},
		{testPyTorchImage, "evil.io/attacker/pwn@" + testDigest64},
		{"quay.io/org/img:v1", testDigest64},
		{testInvalidRef, testDigest64},
	} {
		if err := ValidatePinnedImageAllowed(bad.img, bad.digest, allowed); !errors.Is(err, ErrImageRegistryForbidden) {
			t.Errorf("ValidatePinnedImageAllowed(%q, %q) = %v, want ErrImageRegistryForbidden", bad.img, bad.digest, err)
		}
	}
}

func TestPathHelpers(t *testing.T) {
	t.Parallel()

	cleanAbs := []string{"/", "/workspace", "/workspace/project", "/bin/zsh", "/a/.hidden"}
	for _, p := range cleanAbs {
		if !IsCleanAbsPath(p) {
			t.Errorf("IsCleanAbsPath(%q) = false, want true", p)
		}
	}
	badAbs := []string{"", "workspace", "/workspace/", "/a//b", "/a/./b", "/a/../b", "/..", "/.", "/a/\x00b", "/a/\nb"}
	for _, p := range badAbs {
		if IsCleanAbsPath(p) {
			t.Errorf("IsCleanAbsPath(%q) = true, want false", p)
		}
	}
	if IsCleanNonRootAbsPath("/") {
		t.Error("IsCleanNonRootAbsPath(\"/\") = true, want false")
	}
	if !IsCleanNonRootAbsPath("/bin/bash") {
		t.Error("IsCleanNonRootAbsPath(\"/bin/bash\") = false, want true")
	}

	cleanRel := []string{"app.yaml", "conf/app.yaml", "a/b/c.txt", ".env"}
	for _, p := range cleanRel {
		if !IsCleanRelativePath(p) {
			t.Errorf("IsCleanRelativePath(%q) = false, want true", p)
		}
	}
	badRel := []string{"", "/", "/abs", "dir/", "a//b", ".", "..", "../escape", "a/../b", "a/./b", "a\x00b", "a\nb"}
	for _, p := range badRel {
		if IsCleanRelativePath(p) {
			t.Errorf("IsCleanRelativePath(%q) = true, want false", p)
		}
	}

	if !HasControlChar("a\nb") || !HasControlChar("a\x00b") || !HasControlChar("a\tb") || HasControlChar("a b") {
		t.Error("HasControlChar returned unexpected result")
	}
	if !HasWhitespaceOrControl("a b") || !HasWhitespaceOrControl("a\nb") || HasWhitespaceOrControl("/bin/zsh") {
		t.Error("HasWhitespaceOrControl returned unexpected result")
	}
}

func TestEnvAndTolerationHelpers(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"DEVBOX_BASE_IMAGE", "DEVBOX_X", "NVIDIA_VISIBLE_DEVICES", "LD_PRELOAD", "LD_AUDIT", "LD_LIBRARY_PATH"} {
		if !IsForbiddenEnvName(name) {
			t.Errorf("IsForbiddenEnvName(%q) = false, want true", name)
		}
		if !IsReservedCommitEnvKey(name) {
			t.Errorf("IsReservedCommitEnvKey(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"PATH", "HOME", "MY_APP", "LD_OTHER"} {
		if IsForbiddenEnvName(name) {
			t.Errorf("IsForbiddenEnvName(%q) = true, want false", name)
		}
		if IsReservedCommitEnvKey(name) {
			t.Errorf("IsReservedCommitEnvKey(%q) = true, want false", name)
		}
	}
	if !IsReservedCommitEnvKey("  ld_preload ") || !IsReservedCommitEnvKey("devbox_foo") {
		t.Error("IsReservedCommitEnvKey must be case-insensitive and whitespace-trimmed")
	}

	for _, prefix := range []string{"DEVBOX_", "NVIDIA_", "LD_", "LD_CUSTOM_"} {
		if !IsForbiddenEnvFromPrefix(prefix) {
			t.Errorf("IsForbiddenEnvFromPrefix(%q) = false, want true", prefix)
		}
	}
	for _, prefix := range []string{"", "APP_", "MY_"} {
		if IsForbiddenEnvFromPrefix(prefix) {
			t.Errorf("IsForbiddenEnvFromPrefix(%q) = true, want false", prefix)
		}
	}

	if !IsForbiddenImageConfigEnvName("DEVBOX_ROOT_DISK") || !IsForbiddenImageConfigEnvName("LD_PRELOAD") || !IsForbiddenImageConfigEnvName("LD_AUDIT") {
		t.Error("IsForbiddenImageConfigEnvName must reject DEVBOX_*, LD_PRELOAD, LD_AUDIT")
	}
	if IsForbiddenImageConfigEnvName("NVIDIA_VISIBLE_DEVICES") || IsForbiddenImageConfigEnvName("LD_LIBRARY_PATH") {
		t.Error("IsForbiddenImageConfigEnvName must allow official NVIDIA_* and LD_LIBRARY_PATH")
	}

	if !IsForbiddenTolerationKey("node-role.kubernetes.io/control-plane") || !IsForbiddenTolerationKey("node-role.kubernetes.io/master") {
		t.Error("IsForbiddenTolerationKey must block control-plane and master taints")
	}
	if IsForbiddenTolerationKey("nvidia.com/gpu") || IsForbiddenTolerationKey("") {
		t.Error("IsForbiddenTolerationKey unexpectedly blocked allowed taint key")
	}
	for _, tc := range []struct {
		key  string
		op   string
		want bool
	}{
		{"", testTolOpExists, true},
		{"", testTolOpEqual, true},
		{testBlankSpaces, testTolOpEqual, true},
		{"node-role.kubernetes.io/control-plane", testTolOpExists, true},
		{"node-role.kubernetes.io/master", "", true},
		{"nvidia.com/gpu", testTolOpExists, false},
		{"nvidia.com/gpu", testTolOpEqual, false},
	} {
		if got := IsForbiddenToleration(tc.key, tc.op); got != tc.want {
			t.Errorf("IsForbiddenToleration(%q, %q) = %v, want %v", tc.key, tc.op, got, tc.want)
		}
	}
}

func TestManagedResourceAndVolumeHelpers(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"box-hostkey", "box-registry", " box-hostkey ", "devbox-commit-0123456789abcdef-auth", "devbox-commit-anything"} {
		if !IsManagedSecretName(name) {
			t.Errorf("IsManagedSecretName(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"", "my-secret", "hostkey", "registry-creds", "imgbuild-registry-pull"} {
		if IsManagedSecretName(name) {
			t.Errorf("IsManagedSecretName(%q) = true, want false", name)
		}
	}

	for _, name := range []string{"box-rootdisk", "box-docker", " box-docker "} {
		if !IsManagedPVCName(name) {
			t.Errorf("IsManagedPVCName(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"", "shared-data", "rootdisk", "docker-cache"} {
		if IsManagedPVCName(name) {
			t.Errorf("IsManagedPVCName(%q) = true, want false", name)
		}
	}

	volNames := ReservedVolumeNames()
	for _, required := range []string{"devbox-init", "devbox-state", "rootdisk", "docker-data", "shm", "ssh-hostkey"} {
		if !slices.Contains(volNames, required) || !IsReservedVolumeName(required) {
			t.Errorf("reserved volume name %q missing", required)
		}
	}
	volNames[0] = "mutated"
	if IsReservedVolumeName("mutated") || IsReservedVolumeName("data") {
		t.Error("ReservedVolumeNames() returned aliased slice or matched non-reserved name")
	}
}

func TestMountPathHelpers(t *testing.T) {
	t.Parallel()

	owned := OperatorOwnedMountPaths()
	for _, required := range []string{
		"/mnt/.devbox-rootdisk",
		"/mnt/.devbox-docker",
		"/run/devbox",
		"/run/devbox-ssh",
		"/run/devbox-docker",
		"/run/devbox-state",
		"/dev/shm",
		"/var/lib/devbox",
		"/etc/profile.d",
	} {
		if !slices.Contains(owned, required) {
			t.Errorf("OperatorOwnedMountPaths() missing %q", required)
		}
	}
	// Mutating returned slice must not affect package state.
	owned[0] = "/mutated"
	if slices.Contains(OperatorOwnedMountPaths(), "/mutated") {
		t.Fatal("OperatorOwnedMountPaths() returned aliased slice")
	}

	blockedOwned := []string{
		"/",
		"/mnt",
		"/mnt/.devbox-rootdisk",
		"/mnt/.devbox-rootdisk/upper",
		"/mnt/.devbox-docker",
		"/run",
		"/run/devbox",
		"/run/devbox/init",
		"/run/devbox-ssh",
		"/run/devbox-docker",
		"/run/devbox-state",
		"/run/devbox-state/ready",
		"/run/./devbox-state/",
		"/data/../run/devbox-state",
		"/dev/shm",
		"/dev/shm/sub",
		"/var",
		"/var/lib",
		"/var/lib/devbox",
		"/var/lib/devbox/.post-create-done",
		"/etc",
		"/etc/profile.d",
		"/etc/profile.d/zz-devbox-docker.sh",
	}
	for _, p := range blockedOwned {
		if !IsOperatorOwnedMountPath(p) {
			t.Errorf("IsOperatorOwnedMountPath(%q) = false, want true", p)
		}
		if ForbiddenVolumeMountTarget(p) == "" {
			t.Errorf("ForbiddenVolumeMountTarget(%q) = \"\", want non-empty", p)
		}
	}

	allowed := []string{
		"/data",
		"/workspace/data",
		"/etc/my-cfg",
		"/var/lib/devbox-other",
		"/run/devbox-other",
		"/tmp/scratch",
		"/mnt/shared",
	}
	for _, p := range allowed {
		if IsOperatorOwnedMountPath(p) {
			t.Errorf("IsOperatorOwnedMountPath(%q) = true, want false", p)
		}
		if IsKernelPseudoMountPath(p) {
			t.Errorf("IsKernelPseudoMountPath(%q) = true, want false", p)
		}
		if got := ForbiddenVolumeMountTarget(p); got != "" {
			t.Errorf("ForbiddenVolumeMountTarget(%q) = %q, want \"\"", p, got)
		}
	}
	if IsOperatorOwnedMountPath("") || IsKernelPseudoMountPath("") {
		t.Error("empty path must not match mount path guards")
	}

	for _, p := range []string{"/proc", "/proc/", "/proc/sys", "/data/../proc/1", "/sys", "/sys/fs/cgroup", "/dev", "/dev/bus"} {
		if !IsKernelPseudoMountPath(p) {
			t.Errorf("IsKernelPseudoMountPath(%q) = false, want true", p)
		}
		if ForbiddenVolumeMountTarget(p) == "" {
			t.Errorf("ForbiddenVolumeMountTarget(%q) = \"\", want non-empty", p)
		}
	}
}

func TestValidateProbeHost(t *testing.T) {
	t.Parallel()

	if err := ValidateProbeHost(""); err != nil {
		t.Fatalf("ValidateProbeHost(\"\") = %v, want nil", err)
	}
	for _, host := range []string{" ", "127.0.0.1", "localhost", "::1", "169.254.169.254", "10.0.0.1", "kubelet.local"} {
		if err := ValidateProbeHost(host); err == nil {
			t.Errorf("ValidateProbeHost(%q) = nil, want error", host)
		}
	}
}

func TestValidateSSHAuthorizedKey(t *testing.T) {
	t.Parallel()

	edPub, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sshEdPub, err := ssh.NewPublicKey(edPub)
	if err != nil {
		t.Fatal(err)
	}
	edLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshEdPub)))
	edSigner, err := ssh.NewSignerFromKey(edPriv)
	if err != nil {
		t.Fatal(err)
	}

	ecPriv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sshECPub, err := ssh.NewPublicKey(&ecPriv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	ecLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshECPub)))

	rsa2048Priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	sshRSA2048Pub, err := ssh.NewPublicKey(&rsa2048Priv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	rsa2048Line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshRSA2048Pub)))

	rsa1024Priv, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	sshRSA1024Pub, err := ssh.NewPublicKey(&rsa1024Priv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	rsa1024Line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshRSA1024Pub)))

	cert := &ssh.Certificate{
		Key:             sshEdPub,
		CertType:        ssh.UserCert,
		KeyId:           "user-cert",
		ValidPrincipals: []string{"devbox"},
	}
	if err := cert.SignCert(rand.Reader, edSigner); err != nil {
		t.Fatal(err)
	}
	certLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(cert)))

	validKeys := []string{
		edLine,
		edLine + " alice@laptop",
		"  " + ecLine + " bob@workstation  ",
		rsa2048Line + " carol@rsa",
	}
	for _, k := range validKeys {
		if err := ValidateSSHAuthorizedKey(k); err != nil {
			t.Errorf("ValidateSSHAuthorizedKey(%q) = %v, want nil", k, err)
		}
	}

	invalidKeys := []string{
		"",
		testBlankSpaces,
		"# comment only",
		"ssh-ed25519 not-valid-base64",
		"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExampleKey truncated@host",
		edLine + "\n" + ecLine,
		edLine + "\r\n",
		edLine + "\x00comment",
		edLine + "\x1b[31mred",
		edLine + "\tcomment",
		edLine + " " + strings.Repeat("a", maxAuthorizedKeyLength),
		`command="/bin/false" ` + edLine,
		`restrict ` + edLine,
		`from="10.0.0.0/8",no-port-forwarding ` + edLine,
		rsa1024Line,
		certLine,
		"ssh-dss AAAAB3NzaC1kc3MAAACBAP1/U4EddRIpUt9KnC7s5Of2EbdSPO9EAMMeP4C2USZpRV1AIlH7WT2NWPq/xfW6MPbLm1Vs14E7gB00b/JmYLdrmVClpJ+f6AR7ECLCT7up1/63xhv4O1fnxqimFQ8E+4P208UewwI1VBNaFpEy9nXzrith1yrv8iIDGZ3RSAHAAAAFQD2b/jLAA== dsa@legacy",
	}
	for _, k := range invalidKeys {
		if err := ValidateSSHAuthorizedKey(k); err == nil {
			t.Errorf("ValidateSSHAuthorizedKey(%q) = nil, want error", k)
		}
	}
}
