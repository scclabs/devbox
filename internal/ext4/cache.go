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

import "sync"

const cacheChunkBytes = 256 << 10

type cacheSlot struct {
	blk   uint64
	pins  int32
	used  uint8
	inUse bool
}

// blockCache is a fixed-capacity, slab-backed clock cache of metadata blocks
// (group descriptors, inode tables, extent tree nodes, indirect blocks, xattr
// blocks). Images commonly live on network filesystems, where re-reading the
// same metadata block for every inode would be slow.
//
// Backing memory is allocated lazily in pointer-free chunks and reused in
// place upon eviction. Callers receive a slot handle alongside the block slice
// and must call release(handle) when finished reading it so concurrent evictions
// never overwrite a slice in use.
type blockCache struct {
	mu          sync.Mutex
	max         int
	blockSize   int
	chunkBlocks int
	index       map[uint64]int
	slots       []cacheSlot
	chunks      [][]byte
	hand        int
}

func newBlockCache(maxBlocks, blockSize int) *blockCache {
	if maxBlocks < 1 {
		maxBlocks = 1
	}
	chunkBlocks := min(max(cacheChunkBytes/blockSize, 1), maxBlocks)
	return &blockCache{
		max:         maxBlocks,
		blockSize:   blockSize,
		chunkBlocks: chunkBlocks,
		index:       make(map[uint64]int),
	}
}

func (c *blockCache) slotBytes(idx int) []byte {
	ci := idx / c.chunkBlocks
	off := (idx % c.chunkBlocks) * c.blockSize
	return c.chunks[ci][off : off+c.blockSize : off+c.blockSize]
}

// get returns the cached block and a pin handle, or (nil, -1) on miss.
func (c *blockCache) get(blk uint64) ([]byte, int) {
	c.mu.Lock()
	idx, ok := c.index[blk]
	if !ok {
		c.mu.Unlock()
		return nil, -1
	}
	c.slots[idx].used = 1
	c.slots[idx].pins++
	b := c.slotBytes(idx)
	c.mu.Unlock()
	return b, idx
}

// release unpins a handle returned by get, putAndPin, or putRangeAndPin.
func (c *blockCache) release(handle int) {
	if handle < 0 {
		return
	}
	c.mu.Lock()
	c.slots[handle].pins--
	c.mu.Unlock()
}

func (c *blockCache) allocSlotLocked() int {
	if len(c.slots) < c.max {
		idx := len(c.slots)
		ci := idx / c.chunkBlocks
		if ci >= len(c.chunks) {
			chunkLen := min(c.chunkBlocks, c.max-ci*c.chunkBlocks)
			c.chunks = append(c.chunks, make([]byte, chunkLen*c.blockSize))
		}
		c.slots = append(c.slots, cacheSlot{})
		return idx
	}
	n := len(c.slots)
	for range 2 * n {
		idx := c.hand
		c.hand++
		if c.hand == n {
			c.hand = 0
		}
		s := &c.slots[idx]
		if s.pins > 0 {
			continue
		}
		if s.used != 0 {
			s.used = 0
			continue
		}
		if s.inUse {
			delete(c.index, s.blk)
			s.inUse = false
		}
		return idx
	}
	return -1
}

// putAndPin inserts blk into the cache (if not already present), pins it, and
// returns its slice and pin handle.
func (c *blockCache) putAndPin(blk uint64, src []byte) ([]byte, int) {
	c.mu.Lock()
	if idx, ok := c.index[blk]; ok {
		c.slots[idx].used = 1
		c.slots[idx].pins++
		b := c.slotBytes(idx)
		c.mu.Unlock()
		return b, idx
	}
	idx := c.allocSlotLocked()
	if idx < 0 {
		c.mu.Unlock()
		// Every slot is currently pinned; fall back to an uncached copy.
		cp := make([]byte, len(src))
		copy(cp, src)
		return cp, -1
	}
	b := c.slotBytes(idx)
	copy(b, src)
	c.slots[idx] = cacheSlot{blk: blk, pins: 1, used: 1, inUse: true}
	c.index[blk] = idx
	c.mu.Unlock()
	return b, idx
}

// putRangeAndPin inserts nblocks contiguous blocks from slab starting at
// startBlk under a single lock, pins targetBlk, and returns its slice and
// handle. Speculatively prefetched neighbors are inserted with used=0 so they
// do not pollute the clock hand unless actually accessed; when all cache slots
// are pinned, eviction attempts stop immediately for non-target blocks.
func (c *blockCache) putRangeAndPin(startBlk uint64, slab []byte, nblocks int, targetBlk uint64) ([]byte, int) {
	bs := c.blockSize
	c.mu.Lock()
	var targetBuf []byte
	targetHandle := -1
	cacheFull := false
	for i := range nblocks {
		blk := startBlk + uint64(i)
		if cacheFull && blk != targetBlk {
			continue
		}
		src := slab[i*bs : (i+1)*bs]
		if idx, ok := c.index[blk]; ok {
			if blk == targetBlk {
				c.slots[idx].used = 1
				c.slots[idx].pins++
				targetBuf = c.slotBytes(idx)
				targetHandle = idx
				if cacheFull {
					break
				}
			}
			continue
		}
		if cacheFull {
			cp := make([]byte, len(src))
			copy(cp, src)
			targetBuf = cp
			break
		}
		idx := c.allocSlotLocked()
		if idx < 0 {
			cacheFull = true
			if blk == targetBlk {
				cp := make([]byte, len(src))
				copy(cp, src)
				targetBuf = cp
			}
			if targetBuf != nil {
				break
			}
			continue
		}
		b := c.slotBytes(idx)
		copy(b, src)
		var pins int32
		var used uint8
		if blk == targetBlk {
			pins = 1
			used = 1
			targetBuf = b
			targetHandle = idx
		}
		c.slots[idx] = cacheSlot{blk: blk, pins: pins, used: used, inUse: true}
		c.index[blk] = idx
	}
	c.mu.Unlock()
	return targetBuf, targetHandle
}

func (c *blockCache) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.index)
	clear(c.slots)
	c.slots = c.slots[:0]
	c.hand = 0
}
