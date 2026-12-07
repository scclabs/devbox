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

package ext4

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// The fixtures in testdata are produced by hack/ext4-fixtures.sh with the
// real mkfs.ext4 and Linux kernel; the manifests record the kernel's view of
// the mounted filesystems.

type manifestEntry struct {
	Path      string            `json:"path"`
	Ino       uint32            `json:"ino"`
	Mode      uint32            `json:"mode"`
	UID       uint32            `json:"uid"`
	GID       uint32            `json:"gid"`
	Size      int64             `json:"size"`
	Nlink     uint32            `json:"nlink"`
	MtimeNs   int64             `json:"mtime_ns"`
	SHA256    string            `json:"sha256"`
	Link      *string           `json:"link"`
	RdevMajor *uint32           `json:"rdev_major"`
	RdevMinor *uint32           `json:"rdev_minor"`
	Xattrs    map[string]string `json:"xattrs"`
}

func fixturePath(t testing.TB, name string) string {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", name+".img.gz"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), name+".img")
	o, err := os.Create(out)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(o, zr); err != nil {
		t.Fatal(err)
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	return out
}

func openFixture(t testing.TB, name string) *Image {
	t.Helper()
	img, err := OpenFile(fixturePath(t, name))
	if err != nil {
		t.Fatalf("open %s: %v", name, err)
	}
	t.Cleanup(func() { _ = img.Close() })
	return img
}

func loadManifest(t testing.TB, name string) []manifestEntry {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name+".manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Entries []manifestEntry `json:"entries"`
	}
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m.Entries
}

func fileSHA(t testing.TB, img *Image, ino *Inode) string {
	t.Helper()
	r, err := img.OpenSection(ino)
	if err != nil {
		t.Fatalf("open inode %d: %v", ino.Number, err)
	}
	h := sha256.New()
	if _, err := io.CopyBuffer(h, r, make([]byte, 1<<20)); err != nil {
		t.Fatalf("read inode %d: %v", ino.Number, err)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func readAll(t testing.TB, img *Image, path string) []byte {
	t.Helper()
	ino, err := img.Lookup(path)
	if err != nil {
		t.Fatal(err)
	}
	r, err := img.OpenSection(ino)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func verifyManifestEntry(t *testing.T, img *Image, e manifestEntry) {
	t.Helper()
	ino, err := img.Lookup(e.Path)
	if err != nil {
		t.Errorf("%s: lookup: %v", e.Path, err)
		return
	}
	errorf := func(format string, args ...any) {
		t.Helper()
		t.Errorf("%s: %s", e.Path, fmt.Sprintf(format, args...))
	}
	if ino.Number != e.Ino {
		errorf("ino %d, want %d", ino.Number, e.Ino)
	}
	if uint32(ino.RawMode) != e.Mode {
		errorf("mode %#o, want %#o", ino.RawMode, e.Mode)
	}
	if ino.UID != e.UID || ino.GID != e.GID {
		errorf("owner %d:%d, want %d:%d", ino.UID, ino.GID, e.UID, e.GID)
	}
	if ino.Size != e.Size {
		errorf("size %d, want %d", ino.Size, e.Size)
	}
	if ino.Links != e.Nlink {
		errorf("nlink %d, want %d", ino.Links, e.Nlink)
	}
	if got := ino.Mtime.UnixNano(); got != e.MtimeNs {
		errorf("mtime %d (%v), want %d", got, ino.Mtime, e.MtimeNs)
	}
	if e.SHA256 != "" {
		if got := fileSHA(t, img, ino); got != e.SHA256 {
			errorf("sha256 %s, want %s", got, e.SHA256)
		}
	}
	if e.Link != nil {
		got, err := img.Readlink(ino)
		if err != nil || got != *e.Link {
			errorf("readlink %q (%v), want %q", got, err, *e.Link)
		}
	}
	if e.RdevMajor != nil {
		if ino.DevMajor != *e.RdevMajor || ino.DevMinor != *e.RdevMinor {
			errorf("rdev %d:%d, want %d:%d", ino.DevMajor, ino.DevMinor, *e.RdevMajor, *e.RdevMinor)
		}
	}
	verifyManifestXattrs(t, img, ino, e)
}

func verifyManifestXattrs(t *testing.T, img *Image, ino *Inode, e manifestEntry) {
	t.Helper()
	xs, err := img.Xattrs(ino)
	if err != nil {
		t.Errorf("%s: xattrs: %v", e.Path, err)
		return
	}
	delete(xs, "system.data") // inline data, hidden by the kernel
	if len(xs) != len(e.Xattrs) {
		t.Errorf("%s: xattrs %v, want %v", e.Path, keys(xs), keys(e.Xattrs))
	}
	for k, v := range e.Xattrs {
		wv, _ := base64.StdEncoding.DecodeString(v)
		if gv, ok := xs[k]; !ok || !bytes.Equal(gv, wv) {
			t.Errorf("%s: xattr %s = %q, want %q", e.Path, k, gv, wv)
		}
	}
}

// verifyManifest checks every manifest entry against the reader and that
// Walk visits exactly the manifest paths.
func verifyManifest(t *testing.T, img *Image, name string) {
	entries := loadManifest(t, name)
	if len(entries) == 0 {
		t.Fatal("empty manifest")
	}
	want := make(map[string]bool, len(entries))
	for _, e := range entries {
		want[e.Path] = true
		verifyManifestEntry(t, img, e)
	}
	seen := map[string]bool{}
	var order []string
	err := img.Walk("/", func(rel string, ino *Inode) error {
		seen[rel] = true
		order = append(order, rel)
		return nil
	})
	if err != nil {
		t.Fatalf("walk: %v", err)
	}
	for p := range want {
		if !seen[p] {
			t.Errorf("walk did not visit %s", p)
		}
	}
	for p := range seen {
		if !want[p] {
			t.Errorf("walk visited unexpected %s", p)
		}
	}
	// lexical order, parents first
	for i := 1; i < len(order); i++ {
		if order[i-1] != "." && !(pathLess(order[i-1], order[i])) {
			t.Errorf("walk order: %q before %q", order[i-1], order[i])
			break
		}
	}
}

// pathLess orders paths component-wise (the order of a sorted DFS).
func pathLess(a, b string) bool {
	ac, bc := strings.Split(a, "/"), strings.Split(b, "/")
	for i := 0; i < len(ac) && i < len(bc); i++ {
		if ac[i] != bc[i] {
			return ac[i] < bc[i]
		}
	}
	return len(ac) < len(bc)
}

func keys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func TestCleanManifest(t *testing.T) {
	img := openFixture(t, "clean")
	if img.Replayed() != 0 || img.NeedsRecovery() {
		t.Errorf("Replayed() = %d, NeedsRecovery() = %v for clean image", img.Replayed(), img.NeedsRecovery())
	}
	if w := img.Warnings(); len(w) != 0 {
		t.Errorf("warnings: %v", w)
	}
	verifyManifest(t, img, "clean")
}

func TestLegacyManifest(t *testing.T) {
	img := openFixture(t, "legacy")
	verifyManifest(t, img, "legacy")
	ino, err := img.Lookup("big.bin")
	if err != nil {
		t.Fatal(err)
	}
	if ino.Flags&flagExtents != 0 {
		t.Fatal("legacy big.bin unexpectedly uses extents")
	}
	// the triple indirect block of the huge sparse file
	b := readAll(t, img, "frag.bin")
	for i := range 300 {
		blk := b[2*i*4096 : 2*i*4096+4096]
		if !bytes.HasPrefix(blk, fmt.Appendf(nil, "blk%06d|", i)) {
			t.Fatalf("frag.bin block %d: %q", i, blk[:16])
		}
	}
	r, _ := img.Lookup("sparse-huge.bin")
	f, _ := img.Open(r)
	got := make([]byte, 4096)
	if _, err := f.ReadAt(got, (4<<30)+(16<<20)); err != nil && err != io.EOF {
		t.Fatal(err)
	}
	if !bytes.Equal(got, bytes.Repeat([]byte("D"), 4096)) {
		t.Fatalf("triple indirect block: %q", got[:16])
	}
}

func TestFeaturesManifest(t *testing.T) {
	img := openFixture(t, "features")
	verifyManifest(t, img, "features")
	ino, err := img.Lookup("tiny.txt")
	if err != nil {
		t.Fatal(err)
	}
	if !ino.inline() {
		t.Error("tiny.txt is not stored inline")
	}
	dir, err := img.Lookup("smalldir")
	if err != nil {
		t.Fatal(err)
	}
	if !dir.inline() {
		t.Error("smalldir is not stored inline")
	}
	ents, err := img.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != 3 || ents[0].Name != "a" || ents[2].Name != "ccc" {
		t.Errorf("smalldir entries %+v", ents)
	}
	ea, err := img.Lookup("ea.txt")
	if err != nil {
		t.Fatal(err)
	}
	xs, err := img.Xattrs(ea)
	if err != nil {
		t.Fatal(err)
	}
	if len(xs["user.huge"]) != 10000 {
		t.Errorf("user.huge len %d", len(xs["user.huge"]))
	}
}

func TestTinyManifest(t *testing.T) {
	img := openFixture(t, "tiny")
	if img.BlockSize() != 1024 {
		t.Errorf("block size %d", img.BlockSize())
	}
	verifyManifest(t, img, "tiny")
}

func testDirty(t *testing.T, name string) {
	path := fixturePath(t, name)
	img, err := OpenFile(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = img.Close() }()
	if img.Replayed() < 1 || !img.NeedsRecovery() {
		t.Fatalf("Replayed() = %d, NeedsRecovery() = %v", img.Replayed(), img.NeedsRecovery())
	}
	t.Logf("%s: replayed %d transactions, %d blocks", name, img.Replayed(), len(img.overlay))
	verifyManifest(t, img, name)

	for _, p := range []string{"new", "new/sub/data.bin", "new/file-49", "renamed3.txt", "after-revoke.bin"} {
		if _, err := img.Lookup(p); err != nil {
			t.Errorf("lookup %s after replay: %v", p, err)
		}
	}
	for _, p := range []string{"base2.txt", "base3.txt", "doomed"} {
		if _, err := img.Lookup(p); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("lookup %s after replay: %v, want ErrNotExist", p, err)
		}
	}
	if got := string(readAll(t, img, "a/base1.txt")); got != "base1\nappended after mount\n" {
		t.Errorf("a/base1.txt = %q", got)
	}
	nw, _ := img.Lookup("new")
	xs, _ := img.Xattrs(nw)
	if string(xs["trusted.overlay.opaque"]) != "y" {
		t.Errorf("new: trusted.overlay.opaque = %q", xs["trusted.overlay.opaque"])
	}

	// Without replay the new tree only exists in the journal.
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	st, _ := f.Stat()
	raw, err := OpenWithOptions(f, st.Size(), Options{SkipJournalReplay: true})
	if err != nil {
		t.Fatal(err)
	}
	if raw.Replayed() != 0 {
		t.Errorf("Replayed() = %d with SkipJournalReplay", raw.Replayed())
	}
	if _, err := raw.Lookup("new"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("without replay, lookup new: %v, want ErrNotExist", err)
	}
}

func TestDirtyReplay(t *testing.T)       { testDirty(t, "dirty") }
func TestDirtyLegacyReplay(t *testing.T) { testDirty(t, "dirty-legacy") }

func TestCleanDetails(t *testing.T) {
	img := openFixture(t, "clean")
	t.Run("htree", func(t *testing.T) { testCleanHtree(t, img) })
	t.Run("symlinks", func(t *testing.T) { testCleanSymlinks(t, img) })
	t.Run("devices", func(t *testing.T) { testCleanDevices(t, img) })
	t.Run("xattrs", func(t *testing.T) { testCleanXattrs(t, img) })
	t.Run("sparse", func(t *testing.T) { testCleanSparse(t, img) })
	t.Run("frag-depth2", func(t *testing.T) { testCleanFragDepth2(t, img) })
	t.Run("hardlinks", func(t *testing.T) { testCleanHardlinks(t, img) })
	t.Run("modes", func(t *testing.T) { testCleanModes(t, img) })
	t.Run("lookup", func(t *testing.T) { testCleanLookup(t, img) })
	t.Run("walk-skipdir", func(t *testing.T) { testCleanWalkSkipDir(t, img) })
}

func testCleanHtree(t *testing.T, img *Image) {
	dir, err := img.Lookup("htree")
	if err != nil {
		t.Fatal(err)
	}
	if dir.Flags&flagIndex == 0 {
		t.Error("htree directory is not indexed")
	}
	ents, err := img.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != 3000 {
		t.Fatalf("htree has %d entries, want 3000", len(ents))
	}
	for i, e := range ents {
		if want := fmt.Sprintf("entry-with-a-longer-name-%05d", i); e.Name != want || e.Type != FileTypeRegular {
			t.Fatalf("entry %d = %+v, want %s", i, e, want)
		}
	}
	if _, err := img.Lookup("htree/entry-with-a-longer-name-02999"); err != nil {
		t.Error(err)
	}
}

func testCleanSymlinks(t *testing.T, img *Image) {
	for p, want := range map[string]string{
		"sym-short": "hello.txt",
		"sym-long":  "dir1/dir2/dir3/" + strings.Repeat("x", 80),
	} {
		ino, err := img.Lookup(p)
		if err != nil {
			t.Fatal(err)
		}
		if ino.Mode()&fs.ModeSymlink == 0 {
			t.Errorf("%s mode %v", p, ino.Mode())
		}
		got, err := img.Readlink(ino)
		if err != nil || got != want {
			t.Errorf("%s -> %q (%v), want %q", p, got, err, want)
		}
	}
	if _, err := img.Lookup("sym-short/x"); err == nil {
		t.Error("lookup through symlink succeeded")
	}
}

func testCleanDevices(t *testing.T, img *Image) {
	for p, want := range map[string][3]uint32{
		"devs/whiteout": {0, 0, 1},
		"devs/null":     {1, 3, 1},
		"devs/sda1":     {8, 1, 0},
		"devs/bigdev":   {300, 70000, 1},
	} {
		ino, err := img.Lookup(p)
		if err != nil {
			t.Fatal(err)
		}
		if ino.DevMajor != want[0] || ino.DevMinor != want[1] {
			t.Errorf("%s: %d:%d, want %d:%d", p, ino.DevMajor, ino.DevMinor, want[0], want[1])
		}
		m := ino.Mode()
		if m&fs.ModeDevice == 0 || (m&fs.ModeCharDevice != 0) != (want[2] == 1) {
			t.Errorf("%s: mode %v", p, m)
		}
	}
	fifo, _ := img.Lookup("devs/fifo")
	if fifo.Mode()&fs.ModeNamedPipe == 0 {
		t.Errorf("fifo mode %v", fifo.Mode())
	}
	sock, _ := img.Lookup("devs/sock")
	if sock.Mode()&fs.ModeSocket == 0 {
		t.Errorf("sock mode %v", sock.Mode())
	}
	if _, err := img.Open(fifo); err == nil {
		t.Error("Open(fifo) succeeded")
	}
}

func testCleanXattrs(t *testing.T, img *Image) {
	ino, _ := img.Lookup("opaque")
	xs, err := img.Xattrs(ino)
	if err != nil {
		t.Fatal(err)
	}
	if string(xs["trusted.overlay.opaque"]) != "y" {
		t.Errorf("opaque xattrs %v", xs)
	}
	ino, _ = img.Lookup("uopaque")
	xs, _ = img.Xattrs(ino)
	if string(xs["user.overlay.opaque"]) != "y" {
		t.Errorf("uopaque xattrs %v", xs)
	}
	ino, _ = img.Lookup("xattrs.txt")
	if ino.fileACL == 0 {
		t.Error("xattrs.txt has no external xattr block")
	}
	xs, _ = img.Xattrs(ino)
	if len(xs["user.big"]) != 3000 || string(xs["user.small"]) != "v" || string(xs["trusted.t"]) != "trusted-value" {
		t.Errorf("xattrs.txt: %v", keys(xs))
	}
	ino, _ = img.Lookup("acl.txt")
	xs, _ = img.Xattrs(ino)
	if _, ok := xs["system.posix_acl_access"]; !ok {
		t.Errorf("acl.txt: %v", keys(xs))
	}
}

func testCleanSparse(t *testing.T, img *Image) {
	b := readAll(t, img, "sparse.bin")
	if len(b) != 8<<20 {
		t.Fatalf("size %d", len(b))
	}
	check := func(from, to int, c byte) {
		t.Helper()
		for i := from; i < to; i++ {
			if b[i] != c {
				t.Fatalf("sparse.bin[%d] = %q, want %q", i, b[i], c)
			}
		}
	}
	check(0, 4096, 'A')
	check(4096, (1<<20)+(512<<10), 0) // hole + unwritten
	check((1<<20)+(512<<10), (1<<20)+(512<<10)+4096, 'B')
	check((1<<20)+(512<<10)+4096, 3<<20, 0) // unwritten + hole
	check(3<<20, (3<<20)+65536, 'C')
	check((3<<20)+65536, (8<<20)-4096, 0)
	check((8<<20)-4096, 8<<20, 'D')

	ks := readAll(t, img, "keepsize.bin")
	if !bytes.Equal(ks, bytes.Repeat([]byte("K"), 5000)) {
		t.Errorf("keepsize.bin: len %d", len(ks))
	}
}

func testCleanFragDepth2(t *testing.T, img *Image) {
	ino, _ := img.Lookup("frag.bin")
	if d := ino.iblock[6]; d < 2 {
		t.Errorf("frag.bin extent depth %d, want >= 2", d)
	}
	b := readAll(t, img, "frag.bin")
	for i := range 2000 {
		blk := b[2*i*4096 : 2*i*4096+4096]
		if !bytes.HasPrefix(blk, fmt.Appendf(nil, "blk%06d|", i)) {
			t.Fatalf("frag.bin block %d: %q", i, blk[:16])
		}
		if i < 1999 && !bytes.Equal(b[(2*i+1)*4096:(2*i+2)*4096], make([]byte, 4096)) {
			t.Fatalf("frag.bin hole %d not zero", i)
		}
	}
}

func testCleanHardlinks(t *testing.T, img *Image) {
	a, _ := img.Lookup("linked.txt")
	b, _ := img.Lookup("dir1/linked-hard.txt")
	if a.Number != b.Number || a.Links != 2 {
		t.Errorf("hardlinks: %d/%d links %d", a.Number, b.Number, a.Links)
	}
}

func testCleanModes(t *testing.T, img *Image) {
	for p, want := range map[string]fs.FileMode{
		"suid":       fs.ModeSetuid | 0o755,
		"sgid-dir":   fs.ModeDir | fs.ModeSetgid | 0o775,
		"sticky-dir": fs.ModeDir | fs.ModeSticky | 0o777,
		"hello.txt":  0o640,
	} {
		ino, _ := img.Lookup(p)
		if ino.Mode() != want {
			t.Errorf("%s: mode %v, want %v", p, ino.Mode(), want)
		}
		fi := ino.FileInfo(filepath.Base(p))
		if fi.Name() != filepath.Base(p) || fi.Mode() != want || fi.Sys().(*Inode) != ino || fi.IsDir() != ino.IsDir() {
			t.Errorf("%s: bad FileInfo", p)
		}
	}
	h, _ := img.Lookup("hello.txt")
	if h.Mtime.Nanosecond() != 123456789 || h.Atime.Nanosecond() != 987654321 {
		t.Errorf("hello.txt times %v %v", h.Mtime, h.Atime)
	}
}

func testCleanLookup(t *testing.T, img *Image) {
	for _, p := range []string{"", "/", ".", "//dir1//", "dir1/dir2/../dir2/dir3/deep.txt"} {
		if _, err := img.Lookup(p); err != nil {
			t.Errorf("lookup %q: %v", p, err)
		}
	}
	if _, err := img.Lookup("nope/x"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing: %v", err)
	}
	if _, err := img.Lookup("hello.txt/x"); !errors.Is(err, ErrNotDir) {
		t.Errorf("through file: %v", err)
	}
	root, _ := img.Lookup("")
	if root.Number != rootIno || !root.IsDir() {
		t.Errorf("root %+v", root)
	}
}

func testCleanWalkSkipDir(t *testing.T, img *Image) {
	var got []string
	err := img.Walk("dir1", func(rel string, ino *Inode) error {
		got = append(got, rel)
		if rel == "dir2/dir3" {
			return fs.SkipDir
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{".", "dir2", "dir2/dir3", "linked-hard.txt"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("walk = %v, want %v", got, want)
	}
	boom := errors.New("boom")
	if err := img.Walk("", func(string, *Inode) error { return boom }); !errors.Is(err, boom) {
		t.Errorf("walk error = %v", err)
	}
}

type countingReaderAt struct {
	r     io.ReaderAt
	calls atomic.Int64
}

func (c *countingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	c.calls.Add(1)
	return c.r.ReadAt(p, off)
}

func TestLargeReadsAreCoalesced(t *testing.T) {
	path := fixturePath(t, "clean")
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	st, _ := f.Stat()
	cr := &countingReaderAt{r: f}
	img, err := Open(cr, st.Size())
	if err != nil {
		t.Fatal(err)
	}
	ino, err := img.Lookup("big.bin")
	if err != nil {
		t.Fatal(err)
	}
	r, _ := img.Open(ino)
	buf := make([]byte, ino.Size)
	before := cr.calls.Load()
	if n, err := r.ReadAt(buf, 0); n != len(buf) || (err != nil && err != io.EOF) {
		t.Fatal(n, err)
	}
	calls := cr.calls.Load() - before
	t.Logf("5 MiB read took %d ReadAt calls", calls)
	if calls > 8 {
		t.Errorf("5 MiB read took %d ReadAt calls", calls)
	}
	for i := range buf {
		if buf[i] != byte(i%251) {
			t.Fatalf("big.bin[%d] = %d", i, buf[i])
		}
	}
	// partial, unaligned reads
	p := make([]byte, 10000)
	n, err := r.ReadAt(p, 12345)
	if n != len(p) || err != nil {
		t.Fatal(n, err)
	}
	for i := range p {
		if p[i] != byte((12345+i)%251) {
			t.Fatalf("unaligned read mismatch at %d", i)
		}
	}
	n, err = r.ReadAt(p, ino.Size-100)
	if n != 100 || err != io.EOF {
		t.Fatalf("tail read n=%d err=%v", n, err)
	}
}

func TestRejectsGarbage(t *testing.T) {
	if _, err := Open(bytes.NewReader(make([]byte, 4096)), 4096); err == nil {
		t.Error("opened zeros")
	}
	if _, err := Open(bytes.NewReader(nil), 0); err == nil {
		t.Error("opened empty")
	}
	// unsupported incompat feature
	path := fixturePath(t, "tiny")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	b[1024+0x60] |= incompatCompression
	if _, err := Open(bytes.NewReader(b), int64(len(b))); !errors.Is(err, ErrUnsupported) {
		t.Errorf("compression feature: %v", err)
	}
}

func TestConcurrentReads(t *testing.T) {
	img := openFixture(t, "clean")
	var paths []string
	want := map[string]string{}
	for _, e := range loadManifest(t, "clean") {
		if e.SHA256 != "" && e.Size > 0 {
			paths = append(paths, e.Path)
			want[e.Path] = e.SHA256
		}
	}
	errs := make(chan error, 8)
	for w := range 8 {
		go func(w int) {
			for i := w; i < len(paths); i += 8 {
				ino, err := img.Lookup(paths[i])
				if err != nil {
					errs <- err
					return
				}
				r, err := img.OpenSection(ino)
				if err != nil {
					errs <- err
					return
				}
				h := sha256.New()
				if _, err := io.Copy(h, r); err != nil {
					errs <- err
					return
				}
				if hex.EncodeToString(h.Sum(nil)) != want[paths[i]] {
					errs <- fmt.Errorf("%s: checksum mismatch", paths[i])
					return
				}
			}
			errs <- nil
		}(w)
	}
	for range 8 {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
}

func TestReplayedSuperblockBlockSizeMismatch(t *testing.T) {
	raw, err := os.ReadFile(fixturePath(t, "dirty-legacy"))
	if err != nil {
		t.Fatal(err)
	}
	// Open without replay to locate the physical blocks of the journal inode.
	img, err := OpenWithOptions(bytes.NewReader(raw), int64(len(raw)), Options{SkipJournalReplay: true})
	if err != nil {
		t.Fatal(err)
	}
	bs := int(img.blockSize)
	jino, err := img.Inode(img.sb.journalInum)
	if err != nil {
		t.Fatal(err)
	}
	jf, err := img.openReader(jino)
	if err != nil {
		t.Fatal(err)
	}
	pblks := make([]uint64, 4)
	for i := range pblks {
		r, err := jf.mapRun(uint64(i))
		if err != nil || r.kind != runData {
			t.Fatalf("mapRun(%d): run=%+v err=%v", i, r, err)
		}
		pblks[i] = r.pblk
	}

	be := binary.BigEndian
	jblk := func(i int) []byte {
		off := int(pblks[i]) * bs
		blk := raw[off : off+bs]
		clear(blk)
		return blk
	}
	// Block 0: jbd2 v2 superblock (no checksum, 32-bit tags).
	jsb := jblk(0)
	be.PutUint32(jsb[0:], jbd2Magic)
	be.PutUint32(jsb[4:], jbd2SuperV2)
	be.PutUint32(jsb[0xC:], uint32(bs))
	be.PutUint32(jsb[0x10:], 16)
	be.PutUint32(jsb[0x14:], 1)
	be.PutUint32(jsb[0x18:], 1)
	be.PutUint32(jsb[0x1C:], 1)
	be.PutUint32(jsb[0x28:], jbd2IncompatRevoke)

	// Block 1: descriptor with 1 tag targeting the superblock's fs block.
	sbBlk := uint64(superblockOffset / img.blockSize)
	desc := jblk(1)
	be.PutUint32(desc[0:], jbd2Magic)
	be.PutUint32(desc[4:], jbd2Descriptor)
	be.PutUint32(desc[8:], 1)
	be.PutUint32(desc[12:], uint32(sbBlk))
	be.PutUint16(desc[18:], jbd2FlagLastTag)

	// Block 2: replayed copy of sbBlk with logBlockSize bumped by 1.
	sbCopy := jblk(2)
	copy(sbCopy, raw[int(sbBlk)*bs:int(sbBlk+1)*bs])
	sbOff := int(superblockOffset % img.blockSize)
	binary.LittleEndian.PutUint32(sbCopy[sbOff+0x18:], img.sb.logBlockSize+1)

	// Block 3: commit for seq 1.
	commit := jblk(3)
	be.PutUint32(commit[0:], jbd2Magic)
	be.PutUint32(commit[4:], jbd2Commit)
	be.PutUint32(commit[8:], 1)

	_, err = Open(bytes.NewReader(raw), int64(len(raw)))
	if !errors.Is(err, ErrCorrupt) {
		t.Fatalf("Open with mismatched replayed logBlockSize: err = %v, want ErrCorrupt", err)
	}
	if !strings.Contains(err.Error(), "block size log") {
		t.Errorf("unexpected error message: %v", err)
	}
}

func TestMultiBlockSymlink1KiB(t *testing.T) {
	raw, err := os.ReadFile(fixturePath(t, "tiny"))
	if err != nil {
		t.Fatal(err)
	}
	img, err := Open(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	if img.BlockSize() != 1024 {
		t.Fatalf("tiny blockSize = %d, want 1024", img.BlockSize())
	}
	// z.txt is a 3000-byte (3-block) regular file on this 1 KiB block filesystem.
	zino, err := img.Lookup("z.txt")
	if err != nil {
		t.Fatal(err)
	}
	wantTarget := string(readAll(t, img, "z.txt"))
	if len(wantTarget) != 3000 {
		t.Fatalf("z.txt len = %d, want 3000", len(wantTarget))
	}

	// Patch z.txt's on-disk inode mode from regular file to symlink.
	ipg := uint64(img.sb.inodesPerGroup)
	g := uint64(zino.Number-1) / ipg
	idx := uint64(zino.Number-1) % ipg
	table, err := img.inodeTable(g)
	if err != nil {
		t.Fatal(err)
	}
	inoOff := table*uint64(img.blockSize) + idx*uint64(img.sb.inodeSize)
	binary.LittleEndian.PutUint16(raw[inoOff:], sIFLNK|0o777)

	img2, err := Open(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	sym, err := img2.Lookup("z.txt")
	if err != nil {
		t.Fatal(err)
	}
	if !sym.IsSymlink() {
		t.Fatalf("patched inode mode %#o is not a symlink", sym.RawMode)
	}
	got, err := img2.Readlink(sym)
	if err != nil {
		t.Fatalf("Readlink on 3-block 1KiB symlink failed: %v", err)
	}
	if got != wantTarget {
		t.Errorf("Readlink len=%d mismatch want len=%d", len(got), len(wantTarget))
	}

	// Symlinks exceeding maxSymlinkSize (64 KiB) are still rejected.
	tooBig := *sym
	tooBig.Size = maxSymlinkSize + 1
	if _, err := img2.Readlink(&tooBig); !errors.Is(err, ErrCorrupt) {
		t.Errorf("oversized symlink err = %v, want ErrCorrupt", err)
	}
}

func TestInodeSizeHighNonRegularGuard(t *testing.T) {
	img := &Image{blockSize: 4096}
	le := binary.LittleEndian

	makeRaw := func(mode uint16, sizeLo, sizeHigh uint32, withXattr bool) []byte {
		raw := make([]byte, 256)
		le.PutUint16(raw[0x0:], mode)
		le.PutUint32(raw[0x4:], sizeLo)
		le.PutUint32(raw[0x6C:], sizeHigh)
		le.PutUint16(raw[0x80:], 32) // i_extra_isize
		if withXattr {
			le.PutUint32(raw[160:], xattrMagic)
		}
		return raw
	}

	// Non-regular inodes must ignore i_size_high (ext2/3 stores i_dir_acl at 0x6C).
	for _, tc := range []struct {
		name string
		mode uint16
	}{
		{"dir", sIFDIR | 0o755},
		{"symlink", sIFLNK | 0o777},
		{"chardev", sIFCHR | 0o666},
		{"blkdev", sIFBLK | 0o660},
		{"fifo", sIFIFO | 0o644},
		{"socket", sIFSOCK | 0o755},
	} {
		ino, err := img.parseInode(12, makeRaw(tc.mode, 4096, 0x12345678, false))
		if err != nil {
			t.Fatalf("%s: parseInode: %v", tc.name, err)
		}
		if ino.Size != 4096 {
			t.Errorf("%s: Size = %d, want 4096 (0x6C must be ignored)", tc.name, ino.Size)
		}
		if ino.ibody != nil {
			t.Errorf("%s: expected nil ibody without xattrMagic", tc.name)
		}
	}

	// Regular files must combine i_size_high << 32 | i_size_lo.
	reg, err := img.parseInode(13, makeRaw(sIFREG|0o644, 100, 3, true))
	if err != nil {
		t.Fatalf("reg: parseInode: %v", err)
	}
	want := (int64(3) << 32) | 100
	if reg.Size != want {
		t.Errorf("reg: Size = %d, want %d", reg.Size, want)
	}
	if len(reg.ibody) == 0 {
		t.Errorf("reg: expected non-empty ibody when xattrMagic is present")
	}
}

func TestLookupXattr(t *testing.T) {
	for _, fixture := range []string{"clean", "features"} {
		t.Run(fixture, func(t *testing.T) {
			img := openFixture(t, fixture)
			for _, e := range loadManifest(t, fixture) {
				if len(e.Xattrs) == 0 {
					continue
				}
				ino, err := img.Lookup(e.Path)
				if err != nil {
					t.Fatalf("%s: lookup: %v", e.Path, err)
				}
				all, err := img.Xattrs(ino)
				if err != nil {
					t.Fatalf("%s: Xattrs: %v", e.Path, err)
				}
				for k, want := range all {
					got, ok, err := img.LookupXattr(ino, k)
					if err != nil {
						t.Errorf("%s: LookupXattr(%q): %v", e.Path, k, err)
					}
					if !ok || !bytes.Equal(got, want) {
						t.Errorf("%s: LookupXattr(%q) = (%q, %v), want (%q, true)", e.Path, k, got, ok, want)
					}
				}
				if got, ok, err := img.LookupXattr(ino, "user.does.not.exist"); err != nil || ok || got != nil {
					t.Errorf("%s: missing attr = (%q, %v, %v), want (nil, false, nil)", e.Path, got, ok, err)
				}
			}
		})
	}

	t.Run("edge-cases", func(t *testing.T) {
		img := openFixture(t, "clean")

		// Inode without xattrs should skip ibody allocation completely.
		hello, err := img.Lookup("hello.txt")
		if err != nil {
			t.Fatal(err)
		}
		if hello.ibody != nil {
			t.Errorf("hello.txt ibody len = %d, want nil", len(hello.ibody))
		}
		if val, ok, err := img.LookupXattr(hello, "user.overlay.opaque"); err != nil || ok || val != nil {
			t.Errorf("hello.txt LookupXattr = (%v, %v, %v)", val, ok, err)
		}

		// Nil inode and unknown namespace prefix.
		if val, ok, err := img.LookupXattr(nil, "user.overlay.opaque"); err != nil || ok || val != nil {
			t.Errorf("nil inode = (%v, %v, %v)", val, ok, err)
		}
		uopaque, err := img.Lookup("uopaque")
		if err != nil {
			t.Fatal(err)
		}
		if val, ok, err := img.LookupXattr(uopaque, "bogus.attr"); err != nil || ok || val != nil {
			t.Errorf("unknown prefix = (%v, %v, %v)", val, ok, err)
		}

		// Zero-length value (e.g., user.overlay.whiteout = "") in ibody.
		ibody := make([]byte, 64)
		le := binary.LittleEndian
		le.PutUint32(ibody[0:], xattrMagic)
		suffix := "overlay.whiteout"
		ibody[4] = byte(len(suffix))
		ibody[5] = xattrIndexUser
		le.PutUint16(ibody[6:], 0)
		le.PutUint32(ibody[8:], 0)
		le.PutUint32(ibody[12:], 0) // vsize == 0
		copy(ibody[20:], suffix)
		whIno := &Inode{Number: 99, RawMode: sIFREG | 0o644, ibody: ibody}
		val, ok, err := img.LookupXattr(whIno, "user.overlay.whiteout")
		if err != nil || !ok || len(val) != 0 {
			t.Errorf("whiteout LookupXattr = (%q, %v, %v), want (\"\", true, nil)", val, ok, err)
		}
	})
}

func TestSplitXattrName(t *testing.T) {
	// splitXattrName must require exact matches for POSIX ACL / richacl names
	// rather than prefix matching, letting longer system.* names use xattrIndexSystem.
	for _, tc := range []struct {
		name    string
		wantIdx uint8
		wantSuf string
	}{
		{"system.posix_acl_access", xattrIndexACLAccess, ""},
		{"system.posix_acl_default", xattrIndexACLDefault, ""},
		{"system.richacl", xattrIndexRichACL, ""},
		{"system.posix_acl_access_extra", xattrIndexSystem, "posix_acl_access_extra"},
		{"system.posix_acl_default2", xattrIndexSystem, "posix_acl_default2"},
		{"system.richacl_custom", xattrIndexSystem, "richacl_custom"},
		{"system.data", xattrIndexSystem, "data"},
	} {
		idx, suf, ok := splitXattrName(tc.name)
		if !ok || idx != tc.wantIdx || suf != tc.wantSuf {
			t.Errorf("splitXattrName(%q) = (%d, %q, %v), want (%d, %q, true)",
				tc.name, idx, suf, ok, tc.wantIdx, tc.wantSuf)
		}
	}
}

func TestWalkReadAheadCoalescing(t *testing.T) {
	path := fixturePath(t, "clean")
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	cr := &countingReaderAt{r: f}
	img, err := Open(cr, st.Size())
	if err != nil {
		t.Fatal(err)
	}
	before := cr.calls.Load()
	count := 0
	if err := img.Walk("/", func(_ string, _ *Inode) error {
		count++
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	calls := cr.calls.Load() - before
	t.Logf("Walk of %d entries took %d ReadAt calls", count, calls)
	if count < 3000 {
		t.Fatalf("expected >= 3000 entries, got %d", count)
	}
	// 3000+ inodes across ~200 inode table blocks + htree dir blocks should
	// coalesce into a few dozen 256 KiB ReadAt calls rather than hundreds.
	if calls > 60 {
		t.Errorf("Walk of %d entries took %d ReadAt calls, want <= 60", count, calls)
	}
}

func TestBlockCacheEvictionAndPinning(t *testing.T) {
	c := newBlockCache(4, 16)
	makeBlock := func(v byte) []byte { return bytes.Repeat([]byte{v}, 16) }

	// Pin all 4 slots simultaneously.
	handles := make([]int, 4)
	for i := range 4 {
		b, h := c.putAndPin(uint64(i), makeBlock(byte('A'+i)))
		if h < 0 || b[0] != byte('A'+i) {
			t.Fatalf("slot %d: handle=%d data=%q", i, h, b)
		}
		if cap(b) != 16 {
			t.Fatalf("slot %d: cap(b) = %d, want 16 (3-index slice cap)", i, cap(b))
		}
		handles[i] = h
	}

	// putRangeAndPin while all slots are pinned must fall back only for targetBlk.
	slab := make([]byte, 4*16)
	for i := range 4 {
		copy(slab[i*16:(i+1)*16], makeBlock(byte('0'+i)))
	}
	fb, fh := c.putRangeAndPin(50, slab, 4, 52)
	if fh != -1 || len(fb) != 16 || fb[0] != '2' {
		t.Fatalf("putRangeAndPin full fallback: handle=%d data=%q", fh, fb)
	}
	c.release(fh)

	// Inserting a 5th block while all 4 are pinned must fall back safely (handle -1)
	// without evicting or overwriting any pinned slot.
	b5, h5 := c.putAndPin(99, makeBlock('Z'))
	if h5 != -1 || b5[0] != 'Z' {
		t.Fatalf("pinned fallback: handle=%d data=%q", h5, b5)
	}
	c.release(h5)

	// Release slot 2, then insert block 100: slot 2 must be evicted.
	c.release(handles[2])
	b100, h100 := c.putAndPin(100, makeBlock('X'))
	if h100 < 0 || b100[0] != 'X' {
		t.Fatalf("after release: handle=%d data=%q", h100, b100)
	}
	// Verify still-pinned slots 0, 1, 3 were never corrupted.
	for _, i := range []int{0, 1, 3} {
		got, h := c.get(uint64(i))
		if got == nil || got[0] != byte('A'+i) {
			t.Errorf("pinned block %d corrupted: %v", i, got)
		}
		c.release(h)
		c.release(handles[i])
	}
	c.release(h100)

	// Reset before verifying putRangeAndPin used bit semantics and concurrent stress.
	c.reset()
	tb, th := c.putRangeAndPin(10, slab, 4, 11)
	if th < 0 || tb[0] != '1' || cap(tb) != 16 {
		t.Fatalf("putRangeAndPin cold: handle=%d data=%q cap=%d", th, tb, cap(tb))
	}
	for blk := uint64(10); blk < 14; blk++ {
		idx, ok := c.index[blk]
		if !ok {
			t.Fatalf("expected block %d cached", blk)
		}
		wantUsed := uint8(0)
		if blk == 11 {
			wantUsed = 1
		}
		if c.slots[idx].used != wantUsed {
			t.Errorf("block %d used = %d, want %d", blk, c.slots[idx].used, wantUsed)
		}
	}
	c.release(th)

	c.reset()
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 200 {
				blk := uint64((id*31 + i) % 12)
				want := byte('a' + blk)
				b, h := c.get(blk)
				if b == nil {
					b, h = c.putAndPin(blk, makeBlock(want))
				}
				for _, ch := range b {
					if ch != want {
						t.Errorf("block %d byte = %q, want %q", blk, ch, want)
						break
					}
				}
				c.release(h)
			}
		}(g)
	}
	wg.Wait()
}

func openFixtureBytes(b *testing.B, name string) (*Image, []byte) {
	b.Helper()
	raw, err := os.ReadFile(fixturePath(b, name))
	if err != nil {
		b.Fatal(err)
	}
	img, err := Open(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		b.Fatal(err)
	}
	return img, raw
}

func BenchmarkExt4Walk(b *testing.B) {
	img, _ := openFixtureBytes(b, "clean")

	b.Run("ColdCache", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			img.cache.reset()
			img.initGroupTables()
			if err := img.Walk("/", func(_ string, _ *Inode) error { return nil }); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("WarmCache", func(b *testing.B) {
		if err := img.Walk("/", func(_ string, _ *Inode) error { return nil }); err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			if err := img.Walk("/", func(_ string, _ *Inode) error { return nil }); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkLookupXattr(b *testing.B) {
	img, _ := openFixtureBytes(b, "clean")
	hello, err := img.Lookup("hello.txt")
	if err != nil {
		b.Fatal(err)
	}
	uopaque, err := img.Lookup("uopaque")
	if err != nil {
		b.Fatal(err)
	}
	xfile, err := img.Lookup("xattrs.txt")
	if err != nil {
		b.Fatal(err)
	}
	aclFile, err := img.Lookup("acl.txt")
	if err != nil {
		b.Fatal(err)
	}

	b.Run("NoXattr", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			_, _, err := img.LookupXattr(hello, "user.overlay.opaque")
			if err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("IbodyHit", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			v, ok, err := img.LookupXattr(uopaque, "user.overlay.opaque")
			if err != nil || !ok || len(v) != 1 {
				b.Fatal(v, ok, err)
			}
		}
	})

	b.Run("IbodyMiss", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			_, ok, err := img.LookupXattr(uopaque, "user.overlay.whiteout")
			if err != nil || ok {
				b.Fatal(ok, err)
			}
		}
	})

	b.Run("ExtBlockMiss", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			_, ok, err := img.LookupXattr(xfile, "user.overlay.opaque")
			if err != nil || ok {
				b.Fatal(ok, err)
			}
		}
	})

	b.Run("ExtBlockHit", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			v, ok, err := img.LookupXattr(xfile, "user.big")
			if err != nil || !ok || len(v) != 3000 {
				b.Fatal(len(v), ok, err)
			}
		}
	})

	b.Run("ACLHit", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			v, ok, err := img.LookupXattr(aclFile, "system.posix_acl_access")
			if err != nil || !ok || len(v) == 0 {
				b.Fatal(v, ok, err)
			}
		}
	})
}
