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

package main

import (
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	v1empty "github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/types"

	"github.com/scclabs/devbox/internal/commit"
	"github.com/scclabs/devbox/internal/commitauth"
	"github.com/scclabs/devbox/internal/ext4"
	"github.com/scclabs/devbox/internal/initroot"
)

const (
	testShell    = "/bin/bash"
	testBaseRef  = "registry.example.com/base/pytorch:2"
	testRepoRef  = "dest.example.com/team/app"
	testTagsFlag = "--tags=v1"
)

func TestSplitCommand(t *testing.T) {
	cases := map[string][]string{
		testShell:                            {testShell},
		"/entry.sh --no-browser":             {"/entry.sh --no-browser"},
		`["/bin/bash", "-lc", "echo hi"]`:    {testShell, "-lc", "echo hi"},
		`sh -c "python train.py --epochs 3"`: {"sh", "-c", "python train.py --epochs 3"},
		`bash -c 'echo "quoted"'`:            {"bash", "-c", `echo "quoted"`},
	}
	for line, want := range cases {
		t.Run(line, func(t *testing.T) {
			got, err := splitCommand(line)
			if err != nil {
				t.Fatalf("splitCommand(%q): %v", line, err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("splitCommand(%q) = %#v, want %#v", line, got, want)
			}
		})
	}
}

func TestSplitCommandRejectsMalformedInput(t *testing.T) {
	for _, line := range []string{`["/bin/bash"`, `sh -c "unterminated`, `[testShell, ]`} {
		t.Run(line, func(t *testing.T) {
			if _, err := splitCommand(line); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestBuildChanges(t *testing.T) {
	changes, err := buildChanges("alice", "install einops", "A=1, B=two,EMPTY=", "/opt/app", `sh -c "echo hi"`)
	if err != nil {
		t.Fatalf("buildChanges: %v", err)
	}
	if changes.Author != "alice" || changes.Comment != "install einops" || changes.WorkingDir != "/opt/app" {
		t.Errorf("changes = %+v", changes)
	}
	wantEnv := []struct{ Name, Value string }{{"A", "1"}, {"B", "two"}, {"EMPTY", ""}}
	if len(changes.Env) != len(wantEnv) {
		t.Fatalf("env = %+v, want %d entries", changes.Env, len(wantEnv))
	}
	for i, want := range wantEnv {
		if changes.Env[i].Name != want.Name || changes.Env[i].Value != want.Value {
			t.Errorf("env[%d] = %+v, want %+v", i, changes.Env[i], want)
		}
	}
	if !reflect.DeepEqual(changes.Cmd, []string{"sh", "-c", "echo hi"}) {
		t.Errorf("cmd = %#v", changes.Cmd)
	}
}

func TestBuildChangesRejectsBadEnv(t *testing.T) {
	if _, err := buildChanges("", "", "NOEQUALS", "", ""); err == nil {
		t.Fatal("expected an error for an env entry without a value")
	}
}

// A missing env value is legal in a Dockerfile, so an explicit trailing "="
// must not be rejected.
func TestBuildChangesAllowsEmptyValue(t *testing.T) {
	changes, err := buildChanges("", "", "DEBIAN_FRONTEND=", "", "")
	if err != nil {
		t.Fatalf("buildChanges: %v", err)
	}
	if len(changes.Env) != 1 || changes.Env[0].Value != "" {
		t.Errorf("env = %+v", changes.Env)
	}
}

func TestResolveBasePrefersExplicitFlagsOverRecordedPin(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, initroot.MetaDir), 0o755); err != nil {
		t.Fatalf("create meta dir: %v", err)
	}
	pin := initroot.BaseImageMeta{
		ImageRef:    "tampered.example.com/private/secret:latest",
		ImageDigest: "sha256:1111111111111111111111111111111111111111111111111111111111111111",
	}
	data, err := json.Marshal(pin)
	if err != nil {
		t.Fatalf("encode pin: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, initroot.MetaDir, initroot.BaseImageFile), data, 0o644); err != nil {
		t.Fatalf("write pin: %v", err)
	}
	meta, metaErr := initroot.ReadBaseImageMeta(root)

	wantDigest := "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	image, digest := testBaseRef, wantDigest
	if err := resolveBaseMeta(meta, metaErr, &image, &digest); err != nil {
		t.Fatalf("resolveBaseMeta: %v", err)
	}
	if image != testBaseRef || digest != wantDigest {
		t.Errorf("base = %s@%s, want the explicit operator flags", image, digest)
	}

	// When flags are omitted (standalone CLI usage), fall back to the recorded pin.
	emptyImg, emptyDigest := "", ""
	if err := resolveBaseMeta(meta, metaErr, &emptyImg, &emptyDigest); err != nil {
		t.Fatalf("resolveBaseMeta fallback to pin: %v", err)
	}
	if emptyImg != pin.ImageRef || emptyDigest != pin.ImageDigest {
		t.Errorf("fallback base = %s@%s, want the recorded pin", emptyImg, emptyDigest)
	}
}

// Without a pin the explicit flags are the only source, and a missing base is a
// startup error rather than a mysterious failure during the push.
func TestResolveBaseFallsBackToFlags(t *testing.T) {
	root := t.TempDir()
	meta, metaErr := initroot.ReadBaseImageMeta(root)

	image, digest := testBaseRef, "sha256:3333"
	if err := resolveBaseMeta(meta, metaErr, &image, &digest); err != nil {
		t.Fatalf("resolveBaseMeta: %v", err)
	}
	if image != testBaseRef || digest != "sha256:3333" {
		t.Errorf("base = %s@%s, want the flags unchanged", image, digest)
	}

	empty := ""
	if err := resolveBaseMeta(meta, metaErr, &empty, &digest); err == nil {
		t.Fatal("expected an error when no base image is known")
	}
}

func TestReadPassword(t *testing.T) {
	file := filepath.Join(t.TempDir(), "password")
	if err := os.WriteFile(file, []byte("s3cret\n"), 0o600); err != nil {
		t.Fatalf("write password: %v", err)
	}
	got, err := readPassword("inline", file)
	if err != nil {
		t.Fatalf("readPassword: %v", err)
	}
	if got != "s3cret" {
		t.Errorf("password = %q, want the file contents with the newline stripped", got)
	}

	if got, err := readPassword("inline", ""); err != nil || got != "inline" {
		t.Errorf("readPassword without a file = %q, %v", got, err)
	}
}

func TestSplitList(t *testing.T) {
	got := splitList(" v1 , ,v2,, v3 ")
	want := []string{"v1", "v2", "v3"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("splitList = %v, want %v", got, want)
	}
	if splitList("  ") != nil {
		t.Error("a blank value should produce no entries")
	}
}

func TestParseListJSONKeepsCommas(t *testing.T) {
	got, err := parseList(`["NO_PROXY=a,b", "", "{x,y}/*"]`)
	if err != nil {
		t.Fatalf("parseList: %v", err)
	}
	want := []string{"NO_PROXY=a,b", "{x,y}/*"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("parseList = %v, want %v", got, want)
	}
	if got, _ := parseList("a, b"); !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Errorf("legacy parseList = %v", got)
	}
	if _, err := parseList(`["unterminated`); err == nil {
		t.Error("a malformed JSON list should fail")
	}
	changes, err := buildChanges("", "", `["NO_PROXY=a,b"]`, "", "")
	if err != nil || len(changes.Env) != 1 || changes.Env[0].Value != "a,b" {
		t.Errorf("buildChanges JSON env = %+v, %v", changes.Env, err)
	}
}

func decompressFixture(t *testing.T, fixtureName, dst string) {
	t.Helper()
	src, err := os.Open(filepath.Join("..", "..", "internal", "ext4", "testdata", fixtureName+".img.gz"))
	if err != nil {
		t.Fatalf("open fixture: %v", err)
	}
	defer func() { _ = src.Close() }()
	zr, err := gzip.NewReader(src)
	if err != nil {
		t.Fatalf("gunzip fixture: %v", err)
	}
	defer func() { _ = zr.Close() }()
	out, err := os.Create(dst)
	if err != nil {
		t.Fatalf("create %s: %v", dst, err)
	}
	if _, err := io.Copy(out, zr); err != nil {
		_ = out.Close()
		t.Fatalf("copy %s: %v", dst, err)
	}
	if err := out.Close(); err != nil {
		t.Fatalf("close %s: %v", dst, err)
	}
}

func TestOpenCommitInputSelectsDiskImg(t *testing.T) {
	root := t.TempDir()
	decompressFixture(t, "clean", filepath.Join(root, diskImageFile))

	input, closeFn, err := openCommitInput(root, "", nil)
	if err != nil {
		t.Fatalf("openCommitInput: %v", err)
	}
	defer closeFn()

	extSrc, ok := input.source.(*commit.Ext4Source)
	if !ok || extSrc.Img == nil {
		t.Fatalf("expected *commit.Ext4Source, got %T", input.source)
	}
	if extSrc.Root != initroot.UpperDir {
		t.Errorf("Ext4Source.Root = %q, want %q", extSrc.Root, initroot.UpperDir)
	}
	if input.upperDir != "" {
		t.Errorf("upperDir = %q, want empty when using disk.img", input.upperDir)
	}
	if !errors.Is(input.metaErr, fs.ErrNotExist) {
		t.Errorf("expected fs.ErrNotExist for absent .meta/base-image.json in fixture, got %v", input.metaErr)
	}
	if input.opaqueErr != nil || len(input.opaque) != 0 {
		t.Errorf("opaque = %v, err = %v; want nil, nil", input.opaque, input.opaqueErr)
	}

	// Missing base pin still falls back cleanly to explicit flags.
	image, digest := testBaseRef, "sha256:4444"
	if err := resolveBaseMeta(input.meta, input.metaErr, &image, &digest); err != nil {
		t.Fatalf("resolveBaseMeta fallback: %v", err)
	}
}

func TestReadExt4JSONCapsSizeAt1MiB(t *testing.T) {
	diskPath := filepath.Join(t.TempDir(), diskImageFile)
	decompressFixture(t, "clean", diskPath)
	img, err := ext4.OpenFile(diskPath)
	if err != nil {
		t.Fatalf("ext4.OpenFile: %v", err)
	}
	defer func() { _ = img.Close() }()

	// big.bin in clean.img is 5 MiB (> 1 MiB cap).
	var out map[string]any
	err = readExt4JSON(img, "big.bin", &out)
	if err == nil || !strings.Contains(err.Error(), "exceeds maximum allowed size") {
		t.Fatalf("expected 1 MiB cap error for big.bin, got %v", err)
	}
}

func TestOpenCommitInputPrefersUpperDir(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, initroot.UpperDir), 0o755); err != nil {
		t.Fatal(err)
	}
	// Even if a stray disk.img exists, an existing upper/ directory takes precedence.
	if err := os.WriteFile(filepath.Join(root, diskImageFile), []byte("not-an-ext4"), 0o644); err != nil {
		t.Fatal(err)
	}

	input, closeFn, err := openCommitInput(root, "", nil)
	if err != nil {
		t.Fatalf("openCommitInput: %v", err)
	}
	defer closeFn()

	if input.source != nil {
		t.Fatalf("expected nil Source when upper/ exists, got %T", input.source)
	}
	if input.upperDir != filepath.Join(root, initroot.UpperDir) {
		t.Errorf("upperDir = %q, want %s", input.upperDir, filepath.Join(root, initroot.UpperDir))
	}
}

func TestOpenCommitInputRejectsCorruptDiskImg(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, diskImageFile), []byte("garbage"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := openCommitInput(root, "", nil); err == nil {
		t.Fatal("expected error for corrupt disk.img")
	}
}

func TestOpenCommitInputIgnoresStaleOpaqueIndexOnUserXattrVolume(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, initroot.UpperDir), 0o755); err != nil {
		t.Fatal(err)
	}
	metaDir := filepath.Join(root, initroot.MetaDir)
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	meta := `{"imageRef":"ubuntu:24.04","imageDigest":"sha256:1234","xattrNamespace":"user"}`
	if err := os.WriteFile(filepath.Join(metaDir, initroot.BaseImageFile), []byte(meta), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(metaDir, initroot.OpaqueIndexFile), []byte(`["stale/dir"]`), 0o600); err != nil {
		t.Fatal(err)
	}

	input, closeFn, err := openCommitInput(root, "", nil)
	if err != nil {
		t.Fatalf("openCommitInput: %v", err)
	}
	defer closeFn()

	if len(input.opaque) != 0 || input.opaqueErr != nil {
		t.Fatalf(
			"expected stale opaque-dirs.json to be ignored on userxattr volume, got opaque=%v err=%v",
			input.opaque, input.opaqueErr,
		)
	}
}

func TestBuildChangesRejectsReservedEnv(t *testing.T) {
	for _, pair := range []string{
		"DEVBOX_ROOT_DISK=/evil",
		"NVIDIA_VISIBLE_DEVICES=all",
		"LD_PRELOAD=/tmp/pwn.so",
		"ld_audit=/tmp/pwn.so",
		" LD_LIBRARY_PATH =/tmp",
	} {
		if _, err := buildChanges("", "", pair, "", ""); err == nil {
			t.Errorf("expected reserved env %q to be rejected", pair)
		}
	}
	ch, err := buildChanges("", "", "APP_ENV=prod", "", "")
	if err != nil {
		t.Fatalf("unexpected error for benign env: %v", err)
	}
	if len(ch.Env) != 1 || ch.Env[0].Name != "APP_ENV" || ch.Env[0].Value != "prod" {
		t.Fatalf("unexpected env parsed: %+v", ch.Env)
	}
}

func TestRegistryAuthenticatorSupportsTokenOnlyAuth(t *testing.T) {
	auth, err := registryAuthenticator("", "bearer-secret-token", testRepoRef, false)
	if err != nil {
		t.Fatalf("registryAuthenticator(token-only): %v", err)
	}
	cfg, err := auth.Authorization()
	if err != nil {
		t.Fatalf("Authorization: %v", err)
	}
	if cfg.RegistryToken != "bearer-secret-token" {
		t.Errorf("RegistryToken = %q, want bearer-secret-token", cfg.RegistryToken)
	}

	if _, err := registryAuthenticator("alice", "", testRepoRef, false); err == nil {
		t.Fatal("expected error when username is given without password")
	}
	if _, err := registryOptions("alice", "", nil); err == nil {
		t.Fatal("expected registryOptions error when username is given without password")
	}
	opts, err := registryOptions("", "bearer-secret-token", nil)
	if err != nil || len(opts) != 1 {
		t.Fatalf("registryOptions(token-only) = len %d, err %v", len(opts), err)
	}
}

func TestConfigureRegistryClientsPlainHTTPCredentialGuard(t *testing.T) {
	// Point DOCKER_CONFIG to an empty directory so local workstation creds don't interfere.
	t.Setenv("DOCKER_CONFIG", t.TempDir())

	// Non-loopback + --plain-http + credentials without --allow-insecure-credentials -> rejected.
	_, err := configureRegistryClients(
		testBaseRef, testRepoRef, "robot", "secret", true, false,
	)
	if err == nil || !strings.Contains(err.Error(), "allow-insecure-credentials") {
		t.Fatalf("expected plain-HTTP credential rejection, got %v", err)
	}

	// Non-loopback + --plain-http + token-only without --allow-insecure-credentials -> rejected.
	_, err = configureRegistryClients(
		testBaseRef, testRepoRef, "", "secret-token", true, false,
	)
	if err == nil || !strings.Contains(err.Error(), "allow-insecure-credentials") {
		t.Fatalf("expected plain-HTTP token-only credential rejection, got %v", err)
	}

	// Non-loopback + --plain-http + credentials WITH --allow-insecure-credentials -> allowed.
	if _, err := configureRegistryClients(
		testBaseRef, testRepoRef, "robot", "secret", true, true,
	); err != nil {
		t.Fatalf("expected --allow-insecure-credentials=true to succeed, got %v", err)
	}

	// Loopback + --plain-http + credentials without --allow-insecure-credentials -> allowed.
	if _, err := configureRegistryClients(
		"127.0.0.1:5000/base/img:1", "127.0.0.1:5000/team/app", "robot", "secret", true, false,
	); err != nil {
		t.Fatalf("expected loopback plain-HTTP with credentials to succeed, got %v", err)
	}

	// Non-loopback + --plain-http + anonymous (no credentials) -> allowed.
	if _, err := configureRegistryClients(
		"zot.llmdev.svc.cluster.local:5000/base/img:1",
		"zot.llmdev.svc.cluster.local:5000/team/app",
		"", "", true, false,
	); err != nil {
		t.Fatalf("expected anonymous plain-HTTP to in-cluster registry to succeed, got %v", err)
	}

	// Different base vs dest registries isolate BaseOptions from destination creds.
	cfg, err := configureRegistryClients(
		testBaseRef, testRepoRef, "dest-user", "dest-pass", false, false,
	)
	if err != nil {
		t.Fatalf("configureRegistryClients cross-registry: %v", err)
	}
	if reflect.DeepEqual(cfg.destOptions, cfg.baseOptions) {
		t.Fatal("expected BaseOptions to be isolated from destination credentials for distinct registries")
	}
}

func TestParseCLIArchDefaultAndOverride(t *testing.T) {
	opts, err := parseCLI(nil, io.Discard)
	if err != nil {
		t.Fatalf("parseCLI default: %v", err)
	}
	if opts.arch != runtime.GOARCH {
		t.Errorf("default --arch = %q, want %q", opts.arch, runtime.GOARCH)
	}
	if opts.allowInsecureCreds {
		t.Error("default --allow-insecure-credentials should be false")
	}

	opts, err = parseCLI([]string{"--arch=arm64", "--allow-insecure-credentials"}, io.Discard)
	if err != nil {
		t.Fatalf("parseCLI override: %v", err)
	}
	if opts.arch != "arm64" || !opts.allowInsecureCreds {
		t.Errorf("parsed = arch=%q allowInsecure=%v", opts.arch, opts.allowInsecureCreds)
	}
}

func TestRunWritesEarlyErrorsToResultFile(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, initroot.UpperDir), 0o755); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name     string
		args     []string
		wantCode int
		wantSub  string
	}{
		{
			name:     "missing base image",
			args:     []string{"--rootdisk=" + root, "--repository=" + testRepoRef, testTagsFlag},
			wantCode: 1,
			wantSub:  "no base image reference",
		},
		{
			name:     "missing repository",
			args:     []string{"--rootdisk=" + root, "--base-image=" + testBaseRef, testTagsFlag},
			wantCode: 2,
			wantSub:  "destination repository is required",
		},
		{
			name:     "missing tags",
			args:     []string{"--rootdisk=" + root, "--base-image=" + testBaseRef, "--repository=" + testRepoRef},
			wantCode: 2,
			wantSub:  "at least one destination tag is required",
		},
		{
			name: "bad env",
			args: []string{
				"--rootdisk=" + root, "--base-image=" + testBaseRef,
				"--repository=" + testRepoRef, testTagsFlag, "--env=DEVBOX_X=1",
			},
			wantCode: 2,
			wantSub:  "reserved environment variable",
		},
		{
			name: "bad exclude",
			args: []string{
				"--rootdisk=" + root, "--base-image=" + testBaseRef,
				"--repository=" + testRepoRef, testTagsFlag, `--exclude=["unterminated`,
			},
			wantCode: 2,
			wantSub:  "invalid --exclude",
		},
		{
			name: "missing password file",
			args: []string{
				"--rootdisk=" + root, "--base-image=" + testBaseRef,
				"--repository=" + testRepoRef, testTagsFlag,
				"--password-file=" + filepath.Join(t.TempDir(), "absent"),
			},
			wantCode: 2,
			wantSub:  "no such file",
		},
		{
			name: "plain-http non-loopback creds rejected",
			args: []string{
				"--rootdisk=" + root, "--base-image=" + testBaseRef,
				"--repository=" + testRepoRef, testTagsFlag,
				"--plain-http", "--username=u", "--password=p",
			},
			wantCode: 2,
			wantSub:  "allow-insecure-credentials",
		},
		{
			name: "negative upload chunk size rejected",
			args: []string{
				"--rootdisk=" + root, "--base-image=" + testBaseRef,
				"--repository=" + testRepoRef, testTagsFlag,
				"--upload-chunk-size=-1",
			},
			wantCode: 2,
			wantSub:  "invalid --upload-chunk-size",
		},
		{
			name: "invalid working-dir rejected",
			args: []string{
				"--rootdisk=" + root, "--base-image=" + testBaseRef,
				"--repository=" + testRepoRef, testTagsFlag,
				"--working-dir=relative/dir",
			},
			wantCode: 2,
			wantSub:  "invalid --working-dir",
		},
	}

	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = devNull.Close() }()

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resFile := filepath.Join(t.TempDir(), "termination-log")
			args := append([]string{"--result-file=" + resFile}, tc.args...)
			code := run(args, devNull, devNull)
			if code != tc.wantCode {
				t.Fatalf("exit code = %d, want %d", code, tc.wantCode)
			}
			raw, err := os.ReadFile(resFile)
			if err != nil {
				t.Fatalf("expected error written to result file %s: %v", resFile, err)
			}
			var payload map[string]string
			if err := json.Unmarshal(raw, &payload); err != nil {
				t.Fatalf("unmarshal result file %q: %v", string(raw), err)
			}
			if !strings.Contains(payload["error"], tc.wantSub) {
				t.Errorf("result error = %q, want substring %q", payload["error"], tc.wantSub)
			}
		})
	}
}

func TestOpenCommitInputRejectsSymlinks(t *testing.T) {
	outside := t.TempDir()
	outsideDisk := filepath.Join(outside, diskImageFile)
	decompressFixture(t, "clean", outsideDisk)

	t.Run("symlinked default upper dir", func(t *testing.T) {
		root := t.TempDir()
		if err := os.Symlink(outside, filepath.Join(root, initroot.UpperDir)); err != nil {
			t.Fatal(err)
		}
		if _, _, err := openCommitInput(root, "", nil); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("expected symlink rejection for default upper dir, got %v", err)
		}
	})

	t.Run("symlinked explicit upper dir", func(t *testing.T) {
		root := t.TempDir()
		link := filepath.Join(root, "custom-upper")
		if err := os.Symlink(outside, link); err != nil {
			t.Fatal(err)
		}
		if _, _, err := openCommitInput(root, link, nil); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("expected symlink rejection for explicit upper dir, got %v", err)
		}
	})

	t.Run("symlinked disk.img", func(t *testing.T) {
		root := t.TempDir()
		if err := os.Symlink(outsideDisk, filepath.Join(root, diskImageFile)); err != nil {
			t.Fatal(err)
		}
		if _, _, err := openCommitInput(root, "", nil); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("expected symlink rejection for disk.img, got %v", err)
		}
	})
}

func TestBuildChangesValidatesWorkingDirAndEnvKey(t *testing.T) {
	for _, badDir := range []string{"relative/path", "/opt/app/", "/opt/../etc", "/opt/app\n"} {
		if _, err := buildChanges("", "", "", badDir, ""); err == nil {
			t.Errorf("expected workingDir %q to be rejected", badDir)
		}
	}
	for _, goodDir := range []string{"", "/", "/opt/app"} {
		if _, err := buildChanges("", "", "", goodDir, ""); err != nil {
			t.Errorf("expected workingDir %q to be allowed, got %v", goodDir, err)
		}
	}
	for _, badEnv := range []string{"BAD KEY=1", "BAD\tKEY=1", "BAD\nKEY=1"} {
		if _, err := buildChanges("", "", badEnv, "", ""); err == nil {
			t.Errorf("expected env %q to be rejected", badEnv)
		}
	}
}

func TestConfigureRegistryClientsCrossRegistryPlainHTTPAndCanonicalHost(t *testing.T) {
	dockerCfgDir := t.TempDir()
	t.Setenv("DOCKER_CONFIG", dockerCfgDir)
	// Seed Docker Hub credentials to prove cross-registry --plain-http keeps
	// upstream Docker Hub pulls on HTTPS and does not trip the plain-HTTP cred guard.
	authJSON := `{"auths":{"https://index.docker.io/v1/":{"auth":"dXNlcjpwYXNz"}}}`
	if err := os.WriteFile(filepath.Join(dockerCfgDir, "config.json"), []byte(authJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := configureRegistryClients(
		"ubuntu:24.04",
		"zot.llmdev.svc.cluster.local:5000/team/app",
		"", "", true, false,
	)
	if err != nil {
		t.Fatalf("cross-registry plain-HTTP configure failed: %v", err)
	}
	baseRef, err := name.ParseReference("ubuntu:24.04", cfg.baseNameOptions...)
	if err != nil {
		t.Fatalf("parse base with baseNameOptions: %v", err)
	}
	if baseRef.Context().Scheme() != "https" {
		t.Fatalf("base scheme = %q, want https (must not inherit destination --plain-http)", baseRef.Context().Scheme())
	}
	// baseTransport must reject plain http:// requests for non-loopback base host.
	req, _ := http.NewRequest(http.MethodGet, "http://index.docker.io/v2/", nil)
	if _, err := cfg.baseTransport.RoundTrip(req); err == nil || !strings.Contains(err.Error(), "must use https") {
		t.Fatalf("expected baseTransport to require HTTPS, got %v", err)
	}

	// Canonical Docker Hub aliases (registry-1.docker.io vs docker.io) must be
	// recognized as the same registry so explicit creds are rejected under --plain-http.
	_, err = configureRegistryClients(
		"registry-1.docker.io/library/ubuntu:24.04",
		"docker.io/team/app",
		"u", "p", true, false,
	)
	if err == nil || !strings.Contains(err.Error(), "allow-insecure-credentials") {
		t.Fatalf("expected canonical Docker Hub plain-HTTP creds rejection, got %v", err)
	}

	// Same canonical host with trailing dot must inherit base plain-HTTP when allowed.
	dotCfg, err := configureRegistryClients(
		"zot.llmdev.svc.cluster.local.:5000/base/img:1",
		"zot.llmdev.svc.cluster.local:5000/team/app",
		"", "", true, false,
	)
	if err != nil {
		t.Fatalf("trailing-dot same-registry configure failed: %v", err)
	}
	if len(dotCfg.baseNameOptions) == 0 {
		t.Fatal("expected trailing-dot same registry to inherit plain-HTTP baseNameOptions")
	}
}

func TestSafeRegistryTransportEnforcesLoopbackPortScopeAndLocalHTTPS(t *testing.T) {
	// Loopback transport for 127.0.0.1:5000 must reject a different loopback port.
	loopRT := safeRegistryTransport("127.0.0.1:5000", true)
	otherPortReq, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:8080/secret", nil)
	if _, err := loopRT.RoundTrip(otherPortReq); err == nil || !strings.Contains(err.Error(), "loopback") {
		t.Fatalf("expected loopback transport to reject arbitrary loopback port, got %v", err)
	}

	// *.local registry without --plain-http must enforce RequireHTTPS.
	localRT := safeRegistryTransport("zot.llmdev.svc.cluster.local:5000", false)
	plainLocalReq, _ := http.NewRequest(http.MethodGet, "http://zot.llmdev.svc.cluster.local:5000/v2/", nil)
	if _, err := localRT.RoundTrip(plainLocalReq); err == nil || !strings.Contains(err.Error(), "must use https") {
		t.Fatalf("expected *.local transport without plainHTTP to require HTTPS, got %v", err)
	}
}

type bearerPushTestServer struct {
	srv                 *httptest.Server
	host                string
	caFile              string
	seedPhase           atomic.Bool
	forbidTokenEndpoint atomic.Bool
	tokenHitsDuringPush atomic.Int32
	basicHitsDuringPush atomic.Int32
	destBearerHits      atomic.Int32
	basePullBearerHits  atomic.Int32
	mu                  sync.Mutex
	seenAuthByPath      map[string]string
}

func newBearerPushTestServer(
	t *testing.T,
	robotUser, robotPass, expectedPushJWT, pullToken, destRepoPath, baseRepoPath string,
) *bearerPushTestServer {
	t.Helper()
	regHandler := registry.New(registry.Logger(log.New(io.Discard, "", 0)))
	ts := &bearerPushTestServer{seenAuthByPath: map[string]string{}}
	ts.seedPhase.Store(true)

	ts.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ts.seedPhase.Load() {
			regHandler.ServeHTTP(w, r)
			return
		}
		challenge := fmt.Sprintf(`Bearer realm="%s/service/token",service="harbor-registry"`, ts.srv.URL)
		switch r.URL.Path {
		case "/service/token":
			if ts.forbidTokenEndpoint.Load() {
				ts.tokenHitsDuringPush.Add(1)
				http.Error(w, "must not call /service/token with registrytoken", http.StatusInternalServerError)
				return
			}
			u, p, ok := r.BasicAuth()
			if !ok || u != robotUser || p != robotPass {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"token": expectedPushJWT, "expires_in": 1800})
			return
		case "/v2/":
			w.Header().Set("WWW-Authenticate", challenge)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		authHdr := r.Header.Get("Authorization")
		if strings.HasPrefix(authHdr, "Basic ") {
			ts.basicHitsDuringPush.Add(1)
			http.Error(w, "Basic auth must never be sent during registrytoken push", http.StatusForbidden)
			return
		}
		ts.mu.Lock()
		ts.seenAuthByPath[r.Method+" "+r.URL.Path] = authHdr
		ts.mu.Unlock()

		if strings.HasPrefix(r.URL.Path, "/v2/"+destRepoPath+"/") {
			if authHdr != "Bearer "+expectedPushJWT {
				w.Header().Set("WWW-Authenticate", challenge)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			ts.destBearerHits.Add(1)
		} else if strings.HasPrefix(r.URL.Path, "/v2/"+baseRepoPath+"/") {
			if authHdr != "Bearer "+pullToken && authHdr != "Bearer "+expectedPushJWT {
				w.Header().Set("WWW-Authenticate", challenge)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if authHdr == "Bearer "+pullToken {
				ts.basePullBearerHits.Add(1)
			}
		}
		regHandler.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.srv.Close)

	ts.host = strings.TrimPrefix(ts.srv.URL, "https://")
	ts.caFile = filepath.Join(t.TempDir(), "ca.crt")
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ts.srv.Certificate().Raw})
	if err := os.WriteFile(ts.caFile, caPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	return ts
}

func seedTestBaseOCIImage(t *testing.T, ts *bearerPushTestServer, baseRepoPath string) (baseRefStr, baseDigest string) {
	t.Helper()
	baseLayer, err := random.Layer(512, types.OCILayer)
	if err != nil {
		t.Fatal(err)
	}
	baseImg, err := mutate.Append(v1empty.Image, mutate.Addendum{Layer: baseLayer})
	if err != nil {
		t.Fatal(err)
	}
	baseImg = mutate.MediaType(baseImg, types.OCIManifestSchema1)
	baseRefStr = ts.host + "/" + baseRepoPath + ":v1"
	baseRef, err := name.ParseReference(baseRefStr)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(baseRef, baseImg, remote.WithTransport(ts.srv.Client().Transport)); err != nil {
		t.Fatalf("seed base image: %v", err)
	}
	digest, err := baseImg.Digest()
	if err != nil {
		t.Fatal(err)
	}
	return baseRefStr, digest.String()
}

func TestRegistryTokenDirectBearerPushWithoutBasicAuthLogin(t *testing.T) {
	const (
		robotUser    = "robot$devbox-commit-robot"
		robotPass    = "super-secret-robot-pass"
		pullToken    = "readonly-pull-bearer-jwt"
		destRepoPath = "team-a/my-devbox"
		baseRepoPath = "team-a/base-img"
	)

	jwtHeader := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	jwtPayloadBytes, err := json.Marshal(map[string]any{
		"sub": robotUser,
		"access": []map[string]any{
			{"type": "repository", "name": destRepoPath, "actions": []string{"pull", "push"}},
			{"type": "repository", "name": baseRepoPath, "actions": []string{"pull"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	expectedPushJWT := jwtHeader + "." + base64.RawURLEncoding.EncodeToString(jwtPayloadBytes) + ".sig"

	ts := newBearerPushTestServer(t, robotUser, robotPass, expectedPushJWT, pullToken, destRepoPath, baseRepoPath)
	baseRefStr, baseDigest := seedTestBaseOCIImage(t, ts, baseRepoPath)
	ts.seedPhase.Store(false)

	// Step 1: Controller exchanges System Robot credentials for a scoped Bearer JWT.
	robotCredsPath := filepath.Join(t.TempDir(), ".dockerconfigjson")
	robotCfg, err := json.Marshal(map[string]any{
		"auths": map[string]any{
			ts.host: map[string]string{
				"auth": base64.StdEncoding.EncodeToString([]byte(robotUser + ":" + robotPass)),
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(robotCredsPath, robotCfg, 0o600); err != nil {
		t.Fatal(err)
	}
	exchanger, err := commitauth.NewTokenExchanger(commitauth.ExchangeOptions{
		CredentialsFile: robotCredsPath,
		CAFile:          ts.caFile,
		AllowLoopback:   true,
	})
	if err != nil {
		t.Fatalf("NewTokenExchanger: %v", err)
	}
	tokRes, err := exchanger.MintRepoPushToken(context.Background(), commitauth.TokenRequest{
		Repository:            ts.host + "/" + destRepoPath,
		ExtraPullRepositories: []string{ts.host + "/" + baseRepoPath},
	})
	if err != nil {
		t.Fatalf("MintRepoPushToken: %v", err)
	}

	// From here on, devbox-commit runs with ONLY the marshaled registrytoken
	// dockerconfigjson and must NEVER contact /service/token or send Basic auth.
	ts.forbidTokenEndpoint.Store(true)

	dockerCfgDir := t.TempDir()
	t.Setenv("DOCKER_CONFIG", dockerCfgDir)
	t.Setenv("HOME", t.TempDir())
	pushCfgBytes, err := commitauth.MarshalDockerConfigJSON(tokRes.Registry, tokRes.Token)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dockerCfgDir, "config.json"), pushCfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// Also supply a separate read-only --base-docker-config to verify base/push isolation.
	baseCfgPath := filepath.Join(t.TempDir(), "pull-config.json")
	pullCfgBytes, err := commitauth.MarshalDockerConfigJSON(ts.host, pullToken)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(baseCfgPath, pullCfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	regCfg, err := configureRegistryClientsWithOptions(registryClientOptions{
		baseImage:        baseRefStr,
		repository:       ts.host + "/" + destRepoPath,
		baseDockerConfig: baseCfgPath,
		registryCAFile:   ts.caFile,
		allowLoopback:    true,
	})
	if err != nil {
		t.Fatalf("configureRegistryClientsWithOptions: %v", err)
	}
	authCfg, err := regCfg.destAuth.Authorization()
	if err != nil {
		t.Fatalf("destAuth.Authorization: %v", err)
	}
	if authCfg.RegistryToken != expectedPushJWT || authCfg.Username != "" || authCfg.Password != "" {
		t.Fatalf("unexpected destAuth config: %+v", authCfg)
	}

	upperDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(upperDir, "hello.txt"), []byte("hello bearer push\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	uploader := &commit.RegistryUploader{
		ChunkSize:   commit.ChunkSize,
		Auth:        regCfg.destAuth,
		Transport:   regCfg.destTransport,
		NameOptions: regCfg.destNameOptions,
	}
	pushRes, err := commit.Push(context.Background(), commit.PushRequest{
		BaseReference:   baseRefStr,
		BaseDigest:      baseDigest,
		Repository:      ts.host + "/" + destRepoPath,
		Tags:            []string{"v1"},
		Platform:        &v1.Platform{OS: "linux", Architecture: "amd64"},
		UpperDir:        upperDir,
		Compression:     commit.CompressionZstd,
		ScratchDir:      t.TempDir(),
		Options:         regCfg.destOptions,
		BaseOptions:     regCfg.baseOptions,
		BaseTransport:   regCfg.baseTransport,
		NameOptions:     regCfg.destNameOptions,
		BaseNameOptions: regCfg.baseNameOptions,
		Uploader:        uploader,
	})
	if err != nil {
		t.Fatalf("commit.Push with registrytoken failed: %v", err)
	}
	if len(pushRes.Images) != 1 || !strings.HasPrefix(pushRes.Images[0], ts.host+"/"+destRepoPath+":v1@sha256:") {
		t.Fatalf("unexpected pushed images: %v", pushRes.Images)
	}
	if hits := ts.tokenHitsDuringPush.Load(); hits != 0 {
		t.Fatalf("devbox-commit contacted /service/token %d times; expected 0 with registrytoken", hits)
	}
	if hits := ts.basicHitsDuringPush.Load(); hits != 0 {
		t.Fatalf("devbox-commit sent Basic auth %d times; expected Bearer token only", hits)
	}
	if ts.destBearerHits.Load() == 0 {
		t.Fatal("expected destination registry requests to carry Authorization: Bearer <jwt>")
	}
	if ts.basePullBearerHits.Load() == 0 {
		t.Fatal("expected base image reads to use isolated --base-docker-config pull credential")
	}
}

func TestWriteResultTruncatesOversizedErrorWithinTerminationLogCap(t *testing.T) {
	resultPath := filepath.Join(t.TempDir(), "termination-log")
	hugeErr := strings.Repeat("镜像构建失败-", 600) // multi-byte UTF-8 > 4096 bytes
	writeResult(os.Stderr, resultPath, map[string]any{
		"error": hugeErr,
	})
	raw, err := os.ReadFile(resultPath)
	if err != nil {
		t.Fatalf("read result file: %v", err)
	}
	if len(raw) > maxTerminationLogBytes {
		t.Fatalf("termination-log payload length = %d, exceeds %d-byte kubelet cap", len(raw), maxTerminationLogBytes)
	}
	var decoded map[string]string
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("truncated termination-log JSON is invalid: %v", err)
	}
	if !strings.HasSuffix(decoded["error"], "...") {
		t.Fatalf("expected truncated error suffix '...', got %q", decoded["error"])
	}
}

func TestSameRegistryPublicBaseFallsBackToAnonymousWhenDestJWTIsSingleRepo(t *testing.T) {
	// Same Harbor registry hosts both a public base image (library/ubuntu:v1)
	// and a tenant repo (team-a/custom). When DOCKER_CONFIG holds a single-repo
	// registrytoken JWT scoped ONLY to team-a/custom, destKeychainAllowsBasePull
	// must return false so base reads fall back to anonymous instead of sending
	// the out-of-scope JWT.
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	body := base64.RawURLEncoding.EncodeToString([]byte(
		`{"access":[{"type":"repository","name":"team-a/custom","actions":["pull","push"]}]}`,
	))
	singleRepoJWT := hdr + "." + body + ".sig"

	const host = "cr.example.com:7443"
	pushCfgBytes, err := commitauth.MarshalDockerConfigJSON(host, singleRepoJWT)
	if err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(cfgPath, pushCfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	kc, err := loadDockerConfigKeychain(cfgPath)
	if err != nil {
		t.Fatalf("loadDockerConfigKeychain: %v", err)
	}
	publicBaseRepo, err := name.NewRepository(host + "/library/ubuntu")
	if err != nil {
		t.Fatal(err)
	}
	sameDestRepo, err := name.NewRepository(host + "/team-a/custom")
	if err != nil {
		t.Fatal(err)
	}
	if destKeychainAllowsBasePull(kc, "", "", publicBaseRepo) {
		t.Fatal("expected destKeychainAllowsBasePull=false when single-repo JWT lacks pull scope on base repo")
	}
	if !destKeychainAllowsBasePull(kc, "", "", sameDestRepo) {
		t.Fatal("expected destKeychainAllowsBasePull=true when JWT includes pull scope on repo")
	}
}
