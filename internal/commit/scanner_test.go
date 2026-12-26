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
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	testMarker      = "root/persistence-marker"
	testKeepMe      = "keep me\n"
	testProfileSh   = "etc/profile.d/x.sh"
	testEtcHosts    = "etc/hosts"
	testScript      = "print('hi')\n"
	testSSHDPath    = "usr/sbin/sshd"
	testTrainPyPath = "opt/app/train.py"
)

// layerEntry is one tar member with its body decoded as text.
type layerEntry struct {
	header  *tar.Header
	content string
}

// readLayer parses a finished layer. Duplicate names are impossible because a
// tar with repeated members would already be a bug worth failing on.
func readLayer(t *testing.T, data []byte) map[string]layerEntry {
	t.Helper()
	out := make(map[string]layerEntry)
	tr := tar.NewReader(bytes.NewReader(data))
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("read layer: %v", err)
		}
		if _, dup := out[hdr.Name]; dup {
			t.Fatalf("layer contains %s twice", hdr.Name)
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("read body of %s: %v", hdr.Name, err)
		}
		out[hdr.Name] = layerEntry{header: hdr, content: string(body)}
	}
	return out
}

// names returns the layer members in lexical order.
func names(layer map[string]layerEntry) []string {
	out := make([]string, 0, len(layer))
	for name := range layer {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

// writeTree materializes slash separated paths below a fresh directory.
func writeTree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, content := range files {
		full := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("create parent of %s: %v", name, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	return root
}

func TestWriteLayerPackagesFilesAndDirectories(t *testing.T) {
	upper := writeTree(t, map[string]string{
		testMarker:      testKeepMe,
		testTrainPyPath: testScript,
		testProfileSh:   "export A=1\n",
	})

	var buf bytes.Buffer
	stats, err := WriteLayer(&buf, Options{UpperDir: upper})
	if err != nil {
		t.Fatalf("WriteLayer: %v", err)
	}

	layer := readLayer(t, buf.Bytes())
	want := []string{
		"etc/", "etc/profile.d/", testProfileSh,
		"opt/", "opt/app/", testTrainPyPath,
		"root/", testMarker,
	}
	if got := names(layer); !reflect.DeepEqual(got, want) {
		t.Fatalf("layer members = %v, want %v", got, want)
	}

	for _, dir := range []string{"etc/", "opt/", "root/"} {
		if layer[dir].header.Typeflag != tar.TypeDir {
			t.Errorf("%s typeflag = %v, want TypeDir", dir, layer[dir].header.Typeflag)
		}
	}
	if got := layer[testTrainPyPath].content; got != testScript {
		t.Errorf("train.py content = %q", got)
	}
	if got := layer[testTrainPyPath].header.Typeflag; got != tar.TypeReg {
		t.Errorf("train.py typeflag = %v, want TypeReg", got)
	}
	if stats.Files != 3 || stats.Whiteouts != 0 || stats.OpaqueDirs != 0 || stats.Hardlinks != 0 {
		t.Errorf("stats = %+v, want 3 files and nothing else", stats)
	}
}

func TestWriteLayerRecordsSymlinks(t *testing.T) {
	upper := t.TempDir()
	if err := os.Symlink("/usr/local/cuda", filepath.Join(upper, "cuda-link")); err != nil {
		t.Fatalf("create symlink: %v", err)
	}

	var buf bytes.Buffer
	if _, err := WriteLayer(&buf, Options{UpperDir: upper}); err != nil {
		t.Fatalf("WriteLayer: %v", err)
	}

	entry, ok := readLayer(t, buf.Bytes())["cuda-link"]
	if !ok {
		t.Fatalf("symlink missing from layer: %v", names(readLayer(t, buf.Bytes())))
	}
	if entry.header.Typeflag != tar.TypeSymlink {
		t.Errorf("typeflag = %v, want TypeSymlink", entry.header.Typeflag)
	}
	if entry.header.Linkname != "/usr/local/cuda" {
		t.Errorf("linkname = %q, want /usr/local/cuda", entry.header.Linkname)
	}
}

func TestWriteLayerEmitsOpaqueMarker(t *testing.T) {
	upper := writeTree(t, map[string]string{"workspace/notes.txt": "new\n"})

	var buf bytes.Buffer
	stats, err := WriteLayer(&buf, Options{
		UpperDir:   upper,
		OpaqueDirs: []string{"./workspace"},
	})
	if err != nil {
		t.Fatalf("WriteLayer: %v", err)
	}

	layer := readLayer(t, buf.Bytes())
	marker, ok := layer["workspace/"+OpaqueMarker]
	if !ok {
		t.Fatalf("opaque marker missing: %v", names(layer))
	}
	if marker.header.Typeflag != tar.TypeReg || marker.header.Size != 0 {
		t.Errorf("marker header = %+v, want an empty regular file", marker.header)
	}
	if marker.header.Mode != int64(whiteoutMode) {
		t.Errorf("marker mode = %o, want %o", marker.header.Mode, whiteoutMode)
	}
	if stats.OpaqueDirs != 1 {
		t.Errorf("OpaqueDirs = %d, want 1", stats.OpaqueDirs)
	}
}

func TestWriteLayerAppliesDefaultExcludes(t *testing.T) {
	upper := writeTree(t, map[string]string{
		"tmp/scratch.log": "noise\n",
		testEtcHosts:      "10.0.0.1\n",
		testProfileSh:     "export A=1\n",
		testMarker:        testKeepMe,
	})

	var buf bytes.Buffer
	stats, err := WriteLayer(&buf, Options{UpperDir: upper})
	if err != nil {
		t.Fatalf("WriteLayer: %v", err)
	}

	layer := readLayer(t, buf.Bytes())
	for _, gone := range []string{"tmp/", "tmp/scratch.log", testEtcHosts} {
		if _, ok := layer[gone]; ok {
			t.Errorf("%s should have been excluded", gone)
		}
	}
	for _, kept := range []string{testMarker, testProfileSh} {
		if _, ok := layer[kept]; !ok {
			t.Errorf("%s should have been kept", kept)
		}
	}
	if stats.Skipped == 0 {
		t.Error("Skipped = 0, want the excluded paths counted")
	}
}

func TestWriteLayerCleanPackageCache(t *testing.T) {
	upper := writeTree(t, map[string]string{
		"root/.cache/pip/http-v2/abc": "wheel\n",
		testMarker:                    testKeepMe,
	})

	var kept bytes.Buffer
	if _, err := WriteLayer(&kept, Options{UpperDir: upper}); err != nil {
		t.Fatalf("WriteLayer: %v", err)
	}
	if _, ok := readLayer(t, kept.Bytes())["root/.cache/pip/http-v2/abc"]; !ok {
		t.Error("pip cache should be kept unless CleanPackageCache is set")
	}

	var cleaned bytes.Buffer
	if _, err := WriteLayer(&cleaned, Options{UpperDir: upper, CleanPackageCache: true}); err != nil {
		t.Fatalf("WriteLayer: %v", err)
	}
	layer := readLayer(t, cleaned.Bytes())
	if _, ok := layer["root/.cache/pip/http-v2/abc"]; ok {
		t.Error("pip cache should be dropped by CleanPackageCache")
	}
	if _, ok := layer[testMarker]; !ok {
		t.Error("cleanPackageCache must not touch unrelated files")
	}
}

func TestWriteLayerIsDeterministic(t *testing.T) {
	upper := writeTree(t, map[string]string{
		"a/one.txt": "1\n",
		"b/two.txt": "2\n",
		testMarker:  "3\n",
	})

	var first, second bytes.Buffer
	for _, buf := range []*bytes.Buffer{&first, &second} {
		if _, err := WriteLayer(buf, Options{UpperDir: upper}); err != nil {
			t.Fatalf("WriteLayer: %v", err)
		}
	}
	if !bytes.Equal(first.Bytes(), second.Bytes()) {
		t.Error("two scans of an unchanged disk produced different layers")
	}
}

func TestWriteLayerRejectsBadInput(t *testing.T) {
	file := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}

	cases := map[string]Options{
		"missing upper dir":   {UpperDir: filepath.Join(t.TempDir(), "absent")},
		"upper dir is a file": {UpperDir: file},
		"empty upper dir":     {},
		"bad exclude":         {UpperDir: t.TempDir(), ExcludePaths: []string{"[bad"}},
		"escaping opaque dir": {UpperDir: t.TempDir(), OpaqueDirs: []string{"../etc"}},
		"absolute opaque dir": {UpperDir: t.TempDir(), OpaqueDirs: []string{"/etc"}},
	}
	for name, opts := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := WriteLayer(io.Discard, opts); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

// fakeInfo is a FileInfo with a synthetic stat, so the whiteout branch can be
// exercised without creating a device node.
type fakeInfo struct {
	mode fs.FileMode
	sys  any
}

func (f fakeInfo) Name() string       { return "fake" }
func (f fakeInfo) Size() int64        { return 0 }
func (f fakeInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeInfo) ModTime() time.Time { return time.Unix(0, 0) }
func (f fakeInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeInfo) Sys() any           { return f.sys }

func TestWriteEntryConvertsOverlayDeletionToWhiteout(t *testing.T) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	var stats Stats
	// The root does not exist: the conversion must not open the "file".
	err := writeEntry(tw, DirSource{Root: filepath.Join(t.TempDir(), "absent")}, entry{
		rel:  "opt/nvidia/entrypoint.d/12-banner.sh",
		info: fakeInfo{mode: fs.ModeCharDevice | 0o600, sys: &syscall.Stat_t{}},
	}, nil, map[uint64]string{}, &stats)
	if err != nil {
		t.Fatalf("writeEntry: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}

	layer := readLayer(t, buf.Bytes())
	want := "opt/nvidia/entrypoint.d/" + WhiteoutPrefix + "12-banner.sh"
	whiteout, ok := layer[want]
	if !ok {
		t.Fatalf("whiteout %s missing: %v", want, names(layer))
	}
	if whiteout.header.Typeflag != tar.TypeReg || whiteout.header.Size != 0 {
		t.Errorf("whiteout header = %+v, want an empty regular file", whiteout.header)
	}
	if stats.Whiteouts != 1 || stats.Files != 0 {
		t.Errorf("stats = %+v, want one whiteout and no files", stats)
	}
}

func TestWriteEntryLeavesRealDevicesAndPipesOut(t *testing.T) {
	upper := t.TempDir()
	cases := map[string]fs.FileMode{
		"real device": fs.ModeCharDevice | 0o600,
		"fifo":        fs.ModeNamedPipe | 0o600,
		"socket":      fs.ModeSocket | 0o600,
	}
	for name, mode := range cases {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			tw := tar.NewWriter(&buf)
			var stats Stats
			// A non-zero rdev means a real device node, not a deletion.
			err := writeEntry(tw, DirSource{Root: upper}, entry{
				rel:  name,
				info: fakeInfo{mode: mode, sys: &syscall.Stat_t{Rdev: 1}},
			}, nil, map[uint64]string{}, &stats)
			if err != nil {
				t.Fatalf("writeEntry: %v", err)
			}
			if err := tw.Close(); err != nil {
				t.Fatalf("close tar: %v", err)
			}
			if got := names(readLayer(t, buf.Bytes())); len(got) != 0 {
				t.Errorf("layer members = %v, want none", got)
			}
			if !reflect.DeepEqual(stats, Stats{}) {
				t.Errorf("stats = %+v, want zero", stats)
			}
		})
	}
}

func TestNormalizeOpaqueDirs(t *testing.T) {
	got, err := normalizeOpaqueDirs([]string{"./var/lib/app", "opt", ".", "", "var/lib/app/"})
	if err != nil {
		t.Fatalf("normalizeOpaqueDirs: %v", err)
	}
	want := map[string]struct{}{"var/lib/app": {}, "opt": {}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("normalizeOpaqueDirs = %v, want %v", got, want)
	}
}

func TestCompileExcludesMatchesSubtreePatterns(t *testing.T) {
	rules, err := compileExcludes([]string{"workspace/scratch/*", "data"}, false)
	if err != nil {
		t.Fatalf("compileExcludes: %v", err)
	}

	excluded := []string{
		"tmp",
		"tmp/a/b",
		"workspace/scratch",
		"workspace/scratch/x.log",
		"data",
		"etc/ssh/ssh_host_ed25519_key",
		"etc/profile.d/zz-devbox-docker.sh",
		"var/run/docker.sock",
	}
	kept := []string{"tmpfile", "workspace/scratchpad/x", testProfileSh, "data2"}
	for _, p := range excluded {
		if !excludesMatched(rules, p) {
			t.Errorf("%s should match an exclude rule", p)
		}
	}
	for _, p := range kept {
		if excludesMatched(rules, p) {
			t.Errorf("%s should not match any exclude rule", p)
		}
	}
}

func TestWriteLayerTracksModelCacheBytes(t *testing.T) {
	upper := writeTree(t, map[string]string{
		"root/.cache/huggingface/hub/model.bin": "1234567890",
		"home/alice/.cache/modelscope/w.bin":    "12345",
		"home/bob/.cache/torch/hub/chk.pt":      "1234",
		testTrainPyPath:                         "123",
	})

	stats, err := WriteLayer(io.Discard, Options{UpperDir: upper})
	if err != nil {
		t.Fatalf("WriteLayer: %v", err)
	}
	if stats.ModelCacheBytes != 19 {
		t.Errorf("ModelCacheBytes = %d, want 19", stats.ModelCacheBytes)
	}
	if stats.UncompressedBytes != 22 {
		t.Errorf("UncompressedBytes = %d, want 22", stats.UncompressedBytes)
	}
}

func TestDefaultExcludesDropUserCredentials(t *testing.T) {
	rules, err := compileExcludes(nil, false)
	if err != nil {
		t.Fatalf("compileExcludes: %v", err)
	}
	mustExclude := []string{
		"root/.ssh/id_rsa",
		"root/.ssh/id_ed25519",
		"root/.ssh/prod.pem",
		"home/alice/.ssh/id_ed25519",
		"root/.kube/config",
		"home/alice/.kube",
		"home/alice/.kube/config",
		"root/.docker/config.json",
		"home/alice/.docker/config.json",
		"root/.netrc",
		"home/bob/.netrc",
		"root/.git-credentials",
		"home/bob/.git-credentials",
		"root/.aws/credentials",
		"home/alice/.aws/credentials",
		"root/.config/gh/hosts.yml",
		"home/alice/.config/gh/hosts.yml",
		"root/.cache/huggingface/token",
		"home/alice/.cache/huggingface/token",
		"root/.cache/huggingface/stored_tokens",
		"home/alice/.cache/huggingface/stored_tokens",
		"root/.aws/sso/cache/token.json",
		"home/alice/.aws/sso/cache/token.json",
		"var/lib/devbox",
		"var/lib/devbox/state.json",
		"root/.npmrc",
		"home/alice/.npmrc",
		"root/.pypirc",
		"home/alice/.pypirc",
		"root/.pgpass",
		"home/alice/.pgpass",
		"root/.config/gcloud/credentials.db",
		"home/alice/.config/gcloud/application_default_credentials.json",
		"root/.azure/accessTokens.json",
		"home/alice/.azure/msal_token_cache.json",
		"root/.vault-token",
		"home/alice/.vault-token",
		"root/.ssh/deploy.key",
		"home/alice/.ssh/deploy.key",
		"root/.ssh/authorized_keys",
		"home/alice/.ssh/authorized_keys",
	}
	for _, p := range mustExclude {
		if !excludesMatched(rules, p) {
			t.Errorf("expected credential path %q to be excluded by default", p)
		}
	}
	mustKeep := []string{
		"root/.ssh/config",
		"root/.ssh/known_hosts",
		"home/alice/project/train.py",
		"root/.cache/huggingface/hub/model.bin",
	}
	for _, p := range mustKeep {
		if excludesMatched(rules, p) {
			t.Errorf("expected non-credential path %q to be kept", p)
		}
	}
}

func TestCompileExcludesWildcardStarDirAndTrailingSlash(t *testing.T) {
	rules, err := compileExcludes([]string{
		"home/*/scratch/*",
		"artifacts/",
		"/cache/",
		"home/*/tmp/*/",
		"logs/**/",
	}, false)
	if err != nil {
		t.Fatalf("compileExcludes: %v", err)
	}
	for _, wantExcluded := range []string{
		"home/alice/scratch",
		"home/alice/scratch/out.log",
		"home/bob/scratch",
		"artifacts",
		"cache",
		"home/alice/tmp",
		"home/alice/tmp/a.txt",
		"logs",
		"logs/2026/app.log",
	} {
		if !excludesMatched(rules, wantExcluded) {
			t.Errorf("expected %q to be excluded", wantExcluded)
		}
	}
	for _, wantKept := range []string{
		"home/alice/scratchpad",
		"home/alice/scratch/nested/deep.log",
		"artifacts2",
		"home/alice/tmp2",
	} {
		if excludesMatched(rules, wantKept) {
			t.Errorf("expected %q to be kept", wantKept)
		}
	}
}

func TestPackageCacheRulesCoverNonRootUvAndNpm(t *testing.T) {
	rules, err := compileExcludes(nil, true)
	if err != nil {
		t.Fatalf("compileExcludes: %v", err)
	}
	for _, p := range []string{
		"root/.cache/uv/archive/pkg",
		"home/alice/.cache/uv/archive/pkg",
		"root/.npm/_cacache/index-v5/ab",
		"home/alice/.npm/_cacache/index-v5/ab",
		"home/bob/.cache/pip/wheels/x.whl",
	} {
		if !excludesMatched(rules, p) {
			t.Errorf("expected package cache path %q to be excluded", p)
		}
	}
}

func TestCompileExcludesRejectsMalformedMultiSegmentPatterns(t *testing.T) {
	for _, bad := range []string{
		"[bad",
		"foo/[bad",
		"foo/[bad/**",
		"foo/bar/baz[a-",
		"foo/[a/b]",
		"foo/bar\\",
		"foo/bar\\/**",
	} {
		if _, err := compileExcludes([]string{bad}, false); err == nil {
			t.Errorf("expected compileExcludes(%q) to fail", bad)
		}
	}
}

func TestDirSourceRejectsSymlinkTraversalEscape(t *testing.T) {
	outsideDir := t.TempDir()
	secretPath := filepath.Join(outsideDir, "config.json")
	if err := os.WriteFile(secretPath, []byte("super-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	upper := t.TempDir()
	// Simulate an intermediate directory swapped with a symlink pointing outside upper/.
	if err := os.Symlink(outsideDir, filepath.Join(upper, "escape")); err != nil {
		t.Fatal(err)
	}
	src := DirSource{Root: upper}
	if f, err := src.Open("escape/config.json", nil); err == nil {
		_ = f.Close()
		t.Fatal("expected DirSource.Open to reject path traversing an intermediate symlink outside root")
	}
}

func TestOpenDirSourcePersistentHandleAndClose(t *testing.T) {
	upper := writeTree(t, map[string]string{
		"opt/app/hello.txt": "hello\n",
	})
	src, err := OpenDirSource(upper)
	if err != nil {
		t.Fatalf("OpenDirSource: %v", err)
	}
	var buf bytes.Buffer
	stats, err := WriteLayer(&buf, Options{Source: src})
	if err != nil {
		t.Fatalf("WriteLayer: %v", err)
	}
	if stats.Files != 1 {
		t.Fatalf("stats.Files = %d, want 1", stats.Files)
	}
	if err := src.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Repeated Close must be safe.
	if err := src.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

type syntheticEntry struct {
	rel     string
	mode    fs.FileMode
	content string
	uid     int
	gid     int
	hasOwn  bool
	ino     uint64
	xattrs  map[string][]byte
}

type syntheticSource struct {
	entries []syntheticEntry
}

func (s *syntheticSource) Walk(fn func(rel string, info fs.FileInfo) error) error {
	for _, e := range s.entries {
		info := syntheticFileInfo{e: e}
		if err := fn(e.rel, info); err != nil {
			if errors.Is(err, fs.SkipDir) {
				continue
			}
			return err
		}
	}
	return nil
}

func (s *syntheticSource) Readlink(string, fs.FileInfo) (string, error) { return "", nil }
func (s *syntheticSource) Open(_ string, info fs.FileInfo) (io.ReadCloser, error) {
	se := info.(syntheticFileInfo).e
	return io.NopCloser(strings.NewReader(se.content)), nil
}
func (s *syntheticSource) Inode(info fs.FileInfo) (uint64, bool) {
	se := info.(syntheticFileInfo).e
	return se.ino, se.ino != 0
}
func (s *syntheticSource) Owner(info fs.FileInfo) (int, int, bool) {
	se := info.(syntheticFileInfo).e
	return se.uid, se.gid, se.hasOwn
}
func (s *syntheticSource) IsWhiteout(string, fs.FileInfo) bool { return false }
func (s *syntheticSource) Opaque(string, fs.FileInfo) bool     { return false }
func (s *syntheticSource) Xattrs(_ string, info fs.FileInfo) (map[string][]byte, error) {
	se := info.(syntheticFileInfo).e
	var out map[string][]byte
	for k, v := range se.xattrs {
		if !isSafeCommitXattr(k, se.uid, se.hasOwn, se.mode.IsRegular()) {
			continue
		}
		if out == nil {
			out = make(map[string][]byte)
		}
		out[k] = v
	}
	return out, nil
}

type syntheticFileInfo struct{ e syntheticEntry }

func (f syntheticFileInfo) Name() string       { return filepath.Base(f.e.rel) }
func (f syntheticFileInfo) Size() int64        { return int64(len(f.e.content)) }
func (f syntheticFileInfo) Mode() fs.FileMode  { return f.e.mode }
func (f syntheticFileInfo) ModTime() time.Time { return time.Unix(0, 0) }
func (f syntheticFileInfo) IsDir() bool        { return f.e.mode.IsDir() }
func (f syntheticFileInfo) Sys() any           { return nil }

func TestWriteLayerPreservesOwnershipStripsNonRootSetidAndFiltersXattrs(t *testing.T) {
	src := &syntheticSource{
		entries: []syntheticEntry{
			{
				rel:     "usr/bin/sudo",
				mode:    0o755 | fs.ModeSetuid | fs.ModeSetgid,
				content: "root-bin",
				uid:     0,
				gid:     0,
				hasOwn:  true,
				xattrs: map[string][]byte{
					xattrSecurityCapability:  {0x01, 0x00, 0x00, 0x02},
					"user.app.tag":           []byte("v1"),
					"trusted.overlay.opaque": []byte("y"),
					"user.overlay.whiteout":  {},
					"system.data":            []byte("inline"),
					"security.selinux":       []byte("unconfined"),
				},
			},
			{
				rel:     "home/alice/sneaky",
				mode:    0o755 | fs.ModeSetuid | fs.ModeSetgid,
				content: "non-root-bin",
				uid:     1000,
				gid:     1001,
				hasOwn:  true,
				xattrs: map[string][]byte{
					xattrSecurityCapability: {0x01, 0x00, 0x00, 0x02},
					"user.note":             []byte("keep"),
					"user.overlay.opaque":   []byte("y"),
					"user.bad=key":          []byte("drop"),
					"trusted.overlay.meta":  []byte("drop"),
				},
			},
			{
				rel:    "home/alice/shared",
				mode:   fs.ModeDir | 0o777 | fs.ModeSticky | fs.ModeSetgid,
				uid:    1000,
				gid:    1001,
				hasOwn: true,
			},
			{
				rel:    "opt/root-dir",
				mode:   fs.ModeDir | 0o755,
				uid:    0,
				gid:    0,
				hasOwn: true,
				xattrs: map[string][]byte{
					xattrSecurityCapability: {0x01, 0x00, 0x00, 0x02},
					"user.dir.tag":          []byte("dir-keep"),
				},
			},
			{
				rel:     "opt/unknown-owner",
				mode:    0o755 | fs.ModeSetuid,
				content: "unknown",
				hasOwn:  false,
				xattrs: map[string][]byte{
					xattrSecurityCapability: {0x01},
				},
			},
		},
	}

	var buf bytes.Buffer
	if _, err := WriteLayer(&buf, Options{Source: src}); err != nil {
		t.Fatalf("WriteLayer: %v", err)
	}
	layer := readLayer(t, buf.Bytes())

	sudo := layer["usr/bin/sudo"]
	if sudo.header.Uid != 0 || sudo.header.Gid != 0 {
		t.Errorf("sudo uid/gid = %d/%d, want 0/0", sudo.header.Uid, sudo.header.Gid)
	}
	if sudo.header.Mode != 0o6755 {
		t.Errorf("sudo mode = %#o, want 06755", sudo.header.Mode)
	}
	if got := sudo.header.PAXRecords["SCHILY.xattr.security.capability"]; got != "\x01\x00\x00\x02" {
		t.Errorf("sudo security.capability = %q", got)
	}
	if got := sudo.header.PAXRecords["SCHILY.xattr.user.app.tag"]; got != "v1" {
		t.Errorf("sudo user.app.tag = %q", got)
	}
	for _, forbidden := range []string{
		"SCHILY.xattr.trusted.overlay.opaque",
		"SCHILY.xattr.user.overlay.whiteout",
		"SCHILY.xattr.system.data",
		"SCHILY.xattr.security.selinux",
	} {
		if _, exists := sudo.header.PAXRecords[forbidden]; exists {
			t.Errorf("forbidden xattr %q leaked into sudo PAXRecords", forbidden)
		}
	}

	sneaky := layer["home/alice/sneaky"]
	if sneaky.header.Uid != 1000 || sneaky.header.Gid != 1001 {
		t.Errorf("sneaky uid/gid = %d/%d, want 1000/1001", sneaky.header.Uid, sneaky.header.Gid)
	}
	if sneaky.header.Mode != 0o755 {
		t.Errorf("sneaky mode = %#o, want 0755 (setuid/setgid stripped)", sneaky.header.Mode)
	}
	if _, exists := sneaky.header.PAXRecords["SCHILY.xattr.security.capability"]; exists {
		t.Error("non-root file must NOT retain security.capability")
	}
	if got := sneaky.header.PAXRecords["SCHILY.xattr.user.note"]; got != "keep" {
		t.Errorf("sneaky user.note = %q, want keep", got)
	}

	shared := layer["home/alice/shared/"]
	if shared.header.Uid != 1000 || shared.header.Gid != 1001 {
		t.Errorf("shared dir uid/gid = %d/%d, want 1000/1001", shared.header.Uid, shared.header.Gid)
	}
	if shared.header.Mode != 0o1777 {
		t.Errorf("shared dir mode = %#o, want 01777 (sticky kept, non-root setgid stripped)", shared.header.Mode)
	}

	rootDir := layer["opt/root-dir/"]
	if _, exists := rootDir.header.PAXRecords["SCHILY.xattr.security.capability"]; exists {
		t.Error("directory must NOT retain security.capability even when root-owned")
	}
	if got := rootDir.header.PAXRecords["SCHILY.xattr.user.dir.tag"]; got != "dir-keep" {
		t.Errorf("root-dir user.dir.tag = %q, want dir-keep", got)
	}

	unknown := layer["opt/unknown-owner"]
	if unknown.header.Mode != 0o755 {
		t.Errorf("unknown-owner mode = %#o, want 0755 (setuid stripped when owner unknown)", unknown.header.Mode)
	}
	if _, exists := unknown.header.PAXRecords["SCHILY.xattr.security.capability"]; exists {
		t.Error("unknown-owner file must NOT retain security.capability")
	}
}

func TestWriteLayerEnforcesDoSCaps(t *testing.T) {
	upper := writeTree(t, map[string]string{
		"a/1.txt": "12345",
		"a/2.txt": "67890",
		"b/3.txt": "abcde",
	})

	if _, _, err := writeLayerWithLimits(io.Discard, Options{UpperDir: upper}, false, writeLimits{
		maxEntries: 2,
		maxBytes:   1 << 20,
	}); err == nil || !strings.Contains(err.Error(), "entry count") {
		t.Fatalf("expected entry count cap error, got %v", err)
	}

	if _, _, err := writeLayerWithLimits(io.Discard, Options{UpperDir: upper}, false, writeLimits{
		maxEntries: 100,
		maxBytes:   10,
	}); err == nil || !strings.Contains(err.Error(), "uncompressed size") {
		t.Fatalf("expected uncompressed size cap error, got %v", err)
	}
}

func TestWriteLayerSkipsForgedWhiteoutDirectoryChildren(t *testing.T) {
	upper := writeTree(t, map[string]string{
		"app/.wh.victim/payload.txt": "should-not-leak",
		"app/legit.txt":              "ok",
	})
	var buf bytes.Buffer
	if _, err := WriteLayer(&buf, Options{UpperDir: upper}); err != nil {
		t.Fatalf("WriteLayer: %v", err)
	}
	layer := readLayer(t, buf.Bytes())
	if _, exists := layer["app/.wh.victim/payload.txt"]; exists {
		t.Fatal("child of forged .wh.* directory leaked into OCI tar layer")
	}
	if _, exists := layer["app/legit.txt"]; !exists {
		t.Fatal("expected app/legit.txt to remain in layer")
	}
}

func TestWriteLayerEnforcesDirectoryXattrBudget(t *testing.T) {
	src := &syntheticSource{
		entries: []syntheticEntry{
			{
				rel:    "opt/huge-xattr-dir",
				mode:   fs.ModeDir | 0o755,
				uid:    0,
				gid:    0,
				hasOwn: true,
				xattrs: map[string][]byte{
					"user.big": bytes.Repeat([]byte("x"), 64*1024+1024),
				},
			},
		},
	}
	if _, err := WriteLayer(io.Discard, Options{Source: src}); err == nil || !strings.Contains(err.Error(), "xattr") {
		t.Fatalf("expected directory xattr budget error, got %v", err)
	}
}

func TestWriteLayerWildcardExcludeDoesNotDropNestedSubdirsAndBlocksHardlinkEscape(t *testing.T) {
	upper := writeTree(t, map[string]string{
		"home/alice/scratch/direct.tmp":      "drop-direct\n",
		"home/alice/scratch/nested/keep.txt": "keep-nested\n",
		"keep/ok.txt":                        "ok\n",
	})

	var buf bytes.Buffer
	if _, err := WriteLayer(&buf, Options{
		UpperDir:     upper,
		ExcludePaths: []string{"home/*/scratch/*"},
	}); err != nil {
		t.Fatalf("WriteLayer: %v", err)
	}

	layer := readLayer(t, buf.Bytes())
	if _, exists := layer["home/alice/scratch/direct.tmp"]; exists {
		t.Error("direct child matched by home/*/scratch/* should be excluded")
	}
	if got, exists := layer["home/alice/scratch/nested/keep.txt"]; !exists || got.content != "keep-nested\n" {
		t.Errorf("nested child under home/*/scratch/* should be preserved, got exists=%v entry=%+v", exists, got)
	}
	if _, exists := layer["keep/ok.txt"]; !exists {
		t.Error("expected keep/ok.txt in layer")
	}

	// Verify hardlink alias pointing to a file inside an excluded directory subtree
	// is caught by collectExcludedInodes regardless of lexical walk order.
	hardlinkSrc := &syntheticSource{
		entries: []syntheticEntry{
			{rel: "aaa-public-link.key", mode: 0o600, content: "TOPSECRET\n", ino: 777},
			{rel: "secrets", mode: fs.ModeDir | 0o700},
			{rel: "secrets/private.key", mode: 0o600, content: "TOPSECRET\n", ino: 777},
			{rel: "keep.txt", mode: 0o644, content: "ok\n", ino: 888},
		},
	}
	var hlBuf bytes.Buffer
	if _, err := WriteLayer(&hlBuf, Options{
		Source:       hardlinkSrc,
		ExcludePaths: []string{"secrets"},
	}); err != nil {
		t.Fatalf("WriteLayer(hardlinkSrc): %v", err)
	}
	hlLayer := readLayer(t, hlBuf.Bytes())
	if _, exists := hlLayer["secrets/private.key"]; exists {
		t.Error("excluded secrets/private.key leaked into layer")
	}
	if _, exists := hlLayer["aaa-public-link.key"]; exists {
		t.Error("hardlink alias pointing to excluded subtree leaked into layer")
	}
	if _, exists := hlLayer["keep.txt"]; !exists {
		t.Error("expected keep.txt in layer")
	}
}
