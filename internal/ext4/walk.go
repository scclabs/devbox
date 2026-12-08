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
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"slices"
)

const (
	maxWalkDepth        = 4096
	walkPrefetchBatch   = 512
	maxWalkLiveDirBytes = 64 << 20 // 64 MiB cap on live directory entries across active recursion frames
)

// Walk walks the tree rooted at root (resolved with Lookup) in lexical
// order, parents before children. fn is called first with rel "." for root
// itself, then with slash-separated paths relative to root. Returning
// fs.SkipDir from fn for a directory skips its contents (for a
// non-directory it skips the remaining entries of the containing
// directory); fs.SkipAll stops the walk without error. Any other error
// aborts the walk and is returned.
//
// Directory hard links / cycles in a corrupted image are reported as errors
// rather than walked repeatedly.
func (img *Image) Walk(root string, fn func(rel string, ino *Inode) error) error {
	ino, err := img.Lookup(root)
	if err != nil {
		return err
	}
	w := walker{img: img, fn: fn, seen: map[uint32]bool{}}
	err = w.visit(".", ino, 0)
	if errors.Is(err, fs.SkipDir) || errors.Is(err, fs.SkipAll) {
		return nil
	}
	return err
}

type walker struct {
	img          *Image
	fn           func(string, *Inode) error
	seen         map[uint32]bool
	liveDirBytes int64
}

// prefetchInodes reads the inodes for ents in ascending inode-number order so
// inode table blocks are fetched sequentially through the read-ahead slabs.
// On any error, prefetching stops early and the caller loads remaining entries
// on demand in lexical order, preserving exact error and SkipDir/SkipAll
// semantics.
func (img *Image) prefetchInodes(ents []DirEntry, dst []*Inode) {
	var stackOrder [64]int
	var order []int
	if len(ents) <= len(stackOrder) {
		order = stackOrder[:len(ents)]
	} else {
		order = make([]int, len(ents))
	}
	for i := range order {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int {
		return cmp.Compare(ents[a].Inode, ents[b].Inode)
	})
	for _, idx := range order {
		ino, err := img.Inode(ents[idx].Inode)
		if err != nil {
			return
		}
		dst[idx] = ino
	}
}

func (w *walker) visit(rel string, ino *Inode, depth int) error {
	if err := w.fn(rel, ino); err != nil {
		return err
	}
	if !ino.IsDir() {
		return nil
	}
	if depth >= maxWalkDepth {
		return corruptf("directory tree deeper than %d at %q", maxWalkDepth, rel)
	}
	if w.seen[ino.Number] {
		return corruptf("directory inode %d reached twice (at %q)", ino.Number, rel)
	}
	w.seen[ino.Number] = true
	ents, err := w.img.ReadDir(ino)
	if err != nil {
		return fmt.Errorf("ext4: %s: %w", rel, err)
	}
	var frameBytes int64
	for _, e := range ents {
		frameBytes += int64(len(e.Name)) + 32
	}
	if w.liveDirBytes+frameBytes > maxWalkLiveDirBytes {
		return corruptf("live directory entry memory exceeds %d bytes at %q", maxWalkLiveDirBytes, rel)
	}
	w.liveDirBytes += frameBytes
	defer func() { w.liveDirBytes -= frameBytes }()
	for base := 0; base < len(ents); base += walkPrefetchBatch {
		batch := ents[base:min(base+walkPrefetchBatch, len(ents))]
		var inodes []*Inode
		if len(batch) > 1 {
			inodes = make([]*Inode, len(batch))
			w.img.prefetchInodes(batch, inodes)
		}
		for i, e := range batch {
			var child *Inode
			if inodes != nil {
				child = inodes[i]
				inodes[i] = nil
			}
			if child == nil {
				child, err = w.img.Inode(e.Inode)
				if err != nil {
					return fmt.Errorf("ext4: %s/%s: %w", rel, e.Name, err)
				}
			}
			crel := e.Name
			if rel != "." {
				crel = rel + "/" + e.Name
			}
			err = w.visit(crel, child, depth+1)
			if err == nil {
				continue
			}
			if errors.Is(err, fs.SkipDir) {
				if child.IsDir() {
					continue
				}
				return nil // skip the rest of this directory
			}
			return err
		}
	}
	return nil
}
