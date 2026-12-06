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
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/scclabs/devbox/internal/commit"
	"github.com/scclabs/devbox/internal/initroot"
)

const (
	testShell   = "/bin/bash"
	testBaseRef = "registry.example.com/base/pytorch:2"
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

	image, digest := testBaseRef, "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	if err := resolveBase(root, &image, &digest); err != nil {
		t.Fatalf("resolveBase: %v", err)
	}
	if image != testBaseRef || digest != "sha256:2222222222222222222222222222222222222222222222222222222222222222" {
		t.Errorf("base = %s@%s, want the explicit operator flags", image, digest)
	}

	// When flags are omitted (standalone CLI usage), fall back to the recorded pin.
	emptyImg, emptyDigest := "", ""
	if err := resolveBase(root, &emptyImg, &emptyDigest); err != nil {
		t.Fatalf("resolveBase fallback to pin: %v", err)
	}
	if emptyImg != pin.ImageRef || emptyDigest != pin.ImageDigest {
		t.Errorf("fallback base = %s@%s, want the recorded pin", emptyImg, emptyDigest)
	}
}

// Without a pin the explicit flags are the only source, and a missing base is a
// startup error rather than a mysterious failure during the push.
func TestResolveBaseFallsBackToFlags(t *testing.T) {
	root := t.TempDir()
	image, digest := testBaseRef, "sha256:3333"
	if err := resolveBase(root, &image, &digest); err != nil {
		t.Fatalf("resolveBase: %v", err)
	}
	if image != testBaseRef || digest != "sha256:3333" {
		t.Errorf("base = %s@%s, want the flags unchanged", image, digest)
	}

	empty := ""
	if err := resolveBase(root, &empty, &digest); err == nil {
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

func decompressFixture(t *testing.T, name, dst string) {
	t.Helper()
	src, err := os.Open(filepath.Join("..", "..", "internal", "ext4", "testdata", name+".img.gz"))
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
