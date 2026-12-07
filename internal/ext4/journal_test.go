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
	"encoding/binary"
	"errors"
	"os"
	"testing"
)

// jbuilder assembles a synthetic jbd2 journal in memory.
type jbuilder struct {
	bs       int
	maxLen   uint32
	incompat uint32
	uuid     [16]byte
	data     []byte
}

func newJBuilder(incompat uint32) *jbuilder {
	b := &jbuilder{bs: 1024, maxLen: 20, incompat: incompat}
	copy(b.uuid[:], "0123456789abcdef")
	b.data = make([]byte, b.bs*int(b.maxLen))
	return b
}

func (b *jbuilder) block(i int) []byte { return b.data[i*b.bs : (i+1)*b.bs] }

func (b *jbuilder) seed() uint32 { return crc32cRaw(^uint32(0), b.uuid[:]) }

func (b *jbuilder) csum() bool { return b.incompat&(jbd2IncompatCsumV2|jbd2IncompatCsumV3) != 0 }

func (b *jbuilder) header(i int, btype, seq uint32) []byte {
	blk := b.block(i)
	clear(blk)
	be := binary.BigEndian
	be.PutUint32(blk[0:], jbd2Magic)
	be.PutUint32(blk[4:], btype)
	be.PutUint32(blk[8:], seq)
	return blk
}

func (b *jbuilder) super(seq, start uint32) {
	blk := b.header(0, jbd2SuperV2, 0)
	be := binary.BigEndian
	be.PutUint32(blk[0xC:], uint32(b.bs))
	be.PutUint32(blk[0x10:], b.maxLen)
	be.PutUint32(blk[0x14:], 1)
	be.PutUint32(blk[0x18:], seq)
	be.PutUint32(blk[0x1C:], start)
	be.PutUint32(blk[0x28:], b.incompat)
	copy(blk[0x30:], b.uuid[:])
}

func (b *jbuilder) tail(blk []byte) {
	if b.csum() {
		binary.BigEndian.PutUint32(blk[b.bs-4:], 0)
		binary.BigEndian.PutUint32(blk[b.bs-4:], crc32cRaw(b.seed(), blk))
	}
}

type jtagSpec struct {
	fsblk uint64
	at    int // journal block holding the data
	data  []byte
}

func (b *jbuilder) descriptor(i int, seq uint32, tags []jtagSpec) {
	blk := b.header(i, jbd2Descriptor, seq)
	be := binary.BigEndian
	// Compute on-disk tag size directly from the jbd2 wire format (independent
	// of journalSuper.tagBytes) so tests catch tag offset bugs.
	wireTagSize := 8
	switch {
	case b.incompat&jbd2IncompatCsumV3 != 0:
		wireTagSize = 16
	case b.incompat&jbd2Incompat64Bit != 0:
		wireTagSize = 12
	}
	off := 12
	for n, t := range tags {
		data := b.block(t.at)
		copy(data, t.data)
		var flags uint32
		if be.Uint32(t.data) == jbd2Magic {
			flags |= jbd2FlagEscape
			be.PutUint32(data, 0)
		}
		if n > 0 {
			flags |= jbd2FlagSameUUID
		}
		if n == len(tags)-1 {
			flags |= jbd2FlagLastTag
		}
		var sb [4]byte
		be.PutUint32(sb[:], seq)
		sum := crc32cRaw(crc32cRaw(b.seed(), sb[:]), data)
		be.PutUint32(blk[off:], uint32(t.fsblk))
		if b.incompat&jbd2IncompatCsumV3 != 0 {
			be.PutUint32(blk[off+4:], flags)
			be.PutUint32(blk[off+8:], uint32(t.fsblk>>32))
			be.PutUint32(blk[off+12:], sum)
		} else {
			be.PutUint16(blk[off+4:], uint16(sum))
			be.PutUint16(blk[off+6:], uint16(flags))
			if b.incompat&jbd2Incompat64Bit != 0 {
				be.PutUint32(blk[off+8:], uint32(t.fsblk>>32))
			}
		}
		off += wireTagSize
		if n == 0 {
			copy(blk[off:], b.uuid[:])
			off += 16
		}
	}
	b.tail(blk)
}

func (b *jbuilder) commit(i int, seq uint32) {
	blk := b.header(i, jbd2Commit, seq)
	if b.csum() {
		binary.BigEndian.PutUint32(blk[16:], crc32cRaw(b.seed(), blk))
	}
}

func (b *jbuilder) revoke(i int, seq uint32, fsblks ...uint64) {
	blk := b.header(i, jbd2Revoke, seq)
	be := binary.BigEndian
	off := 16
	for _, f := range fsblks {
		if b.incompat&jbd2Incompat64Bit != 0 {
			be.PutUint64(blk[off:], f)
			off += 8
		} else {
			be.PutUint32(blk[off:], uint32(f))
			off += 4
		}
	}
	be.PutUint32(blk[12:], uint32(off))
	b.tail(blk)
}

func fill(c byte) []byte { return bytes.Repeat([]byte{c}, 1024) }

func TestPlanReplaySynthetic(t *testing.T) {
	escaped := fill('E')
	binary.BigEndian.PutUint32(escaped, jbd2Magic)

	for name, incompat := range map[string]uint32{
		"32bit-nocsum": jbd2IncompatRevoke,
		"32bit-csum2":  jbd2IncompatRevoke | jbd2IncompatCsumV2,
		"64bit-csum3":  jbd2IncompatRevoke | jbd2Incompat64Bit | jbd2IncompatCsumV3,
		"64bit-csum2":  jbd2IncompatRevoke | jbd2Incompat64Bit | jbd2IncompatCsumV2,
	} {
		t.Run(name, func(t *testing.T) {
			b := newJBuilder(incompat)
			b.super(100, 15)
			big := uint64(600)
			if incompat&jbd2Incompat64Bit != 0 {
				big = 1<<33 + 7
			}
			// txn 100: wraps nothing yet
			b.descriptor(15, 100, []jtagSpec{{500, 16, escaped}, {501, 17, fill('a')}})
			b.commit(18, 100)
			// txn 101: data wraps around to the start of the log; revokes 501
			b.descriptor(19, 101, []jtagSpec{{502, 1, fill('b')}, {503, 2, fill('c')}})
			b.revoke(3, 101, 501)
			b.commit(4, 101)
			// txn 102: rewrites 503
			b.descriptor(5, 102, []jtagSpec{{503, 6, fill('d')}, {big, 7, fill('g')}})
			b.commit(8, 102)
			// txn 103: never committed
			b.descriptor(9, 103, []jtagSpec{{504, 10, fill('x')}})

			src := memJournal{data: b.data, bs: b.bs}
			js, err := parseJournalSuper(b.block(0))
			if err != nil {
				t.Fatal(err)
			}
			plan, err := planReplay(js, src)
			if err != nil {
				t.Fatal(err)
			}
			if plan.txns != 3 {
				t.Fatalf("txns = %d, want 3", plan.txns)
			}
			if plan.revoked != 1 {
				t.Errorf("revoked = %d, want 1", plan.revoked)
			}
			want := map[uint64]journalTag{
				500: {fsblk: 500, jblk: 16, escape: true},
				502: {fsblk: 502, jblk: 1},
				503: {fsblk: 503, jblk: 6},
				big: {fsblk: big, jblk: 7},
			}
			if len(plan.blocks) != len(want) {
				t.Errorf("blocks = %+v", plan.blocks)
			}
			for k, v := range want {
				if plan.blocks[k] != v {
					t.Errorf("block %d = %+v, want %+v", k, plan.blocks[k], v)
				}
			}

			if !b.csum() {
				return
			}
			// A bad data checksum in txn 102 ends the log before it.
			b.block(6)[100] ^= 0xFF
			plan, err = planReplay(js, src)
			if err != nil {
				t.Fatal(err)
			}
			if plan.txns != 2 || plan.blocks[503].jblk != 2 {
				t.Errorf("after data corruption: txns=%d 503=%+v", plan.txns, plan.blocks[503])
			}
			// A bad commit checksum ends the log too.
			b.block(6)[100] ^= 0xFF
			b.block(4)[200] ^= 0xFF
			plan, _ = planReplay(js, src)
			if plan.txns != 1 {
				t.Errorf("after commit corruption: txns=%d", plan.txns)
			}
		})
	}
}

func TestPlanReplaySequenceMismatch(t *testing.T) {
	b := newJBuilder(jbd2IncompatRevoke)
	b.super(7, 1)
	b.descriptor(1, 7, []jtagSpec{{10, 2, fill('a')}})
	b.commit(3, 7)
	b.descriptor(4, 9, []jtagSpec{{11, 5, fill('b')}}) // wrong sequence: stale
	b.commit(6, 9)
	js, _ := parseJournalSuper(b.block(0))
	plan, err := planReplay(js, memJournal{data: b.data, bs: b.bs})
	if err != nil {
		t.Fatal(err)
	}
	if plan.txns != 1 || len(plan.blocks) != 1 {
		t.Errorf("txns=%d blocks=%v", plan.txns, plan.blocks)
	}
}

// TestCSUMV2MultiTagOffsets verifies that CSUM_V2 descriptor blocks decode
// every tag at the exact Linux jbd2.h offset (12 bytes for 64-bit, 8 bytes
// for 32-bit; CSUM_V2 reuses the existing 2-byte t_checksum field rather than
// adding 2 bytes per tag).
func TestCSUMV2MultiTagOffsets(t *testing.T) {
	be := binary.BigEndian
	cases := []struct {
		name        string
		incompat    uint32
		wantTagSize int
		fsblks      []uint64
	}{
		{
			name:        "64bit-csum2",
			incompat:    jbd2IncompatRevoke | jbd2Incompat64Bit | jbd2IncompatCsumV2,
			wantTagSize: 12,
			fsblks:      []uint64{100, (1 << 33) + 201, 302, (3 << 32) + 403},
		},
		{
			name:        "32bit-csum2",
			incompat:    jbd2IncompatRevoke | jbd2IncompatCsumV2,
			wantTagSize: 8,
			fsblks:      []uint64{100, 201, 302, 403},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := newJBuilder(tc.incompat)
			b.super(42, 1)

			// Manually encode the descriptor block at exact jbd2.h offsets:
			// header = 12B, tag0 = wantTagSize + 16B UUID, tags 1..3 = wantTagSize each.
			desc := b.header(1, jbd2Descriptor, 42)
			var seqBytes [4]byte
			be.PutUint32(seqBytes[:], 42)
			off := 12
			for i, fsblk := range tc.fsblks {
				data := b.block(2 + i)
				for j := range data {
					data[j] = byte(0x10*(i+1) + (j & 0x0F))
				}
				var flags uint16
				if i == 0 {
					flags |= jbd2FlagEscape
				} else {
					flags |= jbd2FlagSameUUID
				}
				if i == len(tc.fsblks)-1 {
					flags |= jbd2FlagLastTag
				}
				csum := uint16(crc32cRaw(crc32cRaw(b.seed(), seqBytes[:]), data))
				be.PutUint32(desc[off:], uint32(fsblk))
				be.PutUint16(desc[off+4:], csum)
				be.PutUint16(desc[off+6:], flags)
				if tc.incompat&jbd2Incompat64Bit != 0 {
					be.PutUint32(desc[off+8:], uint32(fsblk>>32))
				}
				off += tc.wantTagSize
				if i == 0 {
					copy(desc[off:], b.uuid[:])
					off += 16
				}
			}
			// Sanity-check exact wire end offset: 12 + 4*tagSize + 16 (UUID).
			if wantEnd := 12 + len(tc.fsblks)*tc.wantTagSize + 16; off != wantEnd {
				t.Fatalf("descriptor end offset = %d, want %d", off, wantEnd)
			}
			b.tail(desc)
			b.commit(2+len(tc.fsblks), 42)

			js, err := parseJournalSuper(b.block(0))
			if err != nil {
				t.Fatal(err)
			}
			if got := js.tagBytes(); got != tc.wantTagSize {
				t.Fatalf("tagBytes() = %d, want %d", got, tc.wantTagSize)
			}
			plan, err := planReplay(js, memJournal{data: b.data, bs: b.bs})
			if err != nil {
				t.Fatal(err)
			}
			if plan.txns != 1 || len(plan.blocks) != len(tc.fsblks) {
				t.Fatalf("txns=%d blocks=%+v, want 1 txn and %d blocks", plan.txns, plan.blocks, len(tc.fsblks))
			}
			for i, fsblk := range tc.fsblks {
				want := journalTag{fsblk: fsblk, jblk: uint64(2 + i), escape: i == 0}
				if got := plan.blocks[fsblk]; got != want {
					t.Errorf("tag %d (fsblk=%d): got %+v, want %+v", i, fsblk, got, want)
				}
			}
		})
	}
}

type failingJournalSource struct {
	reads int
}

func (f *failingJournalSource) read(uint64) ([]byte, error) {
	f.reads++
	return nil, errors.New("unexpected read")
}

// repeatingJournalSource simulates a crafted sparse disk.img whose journal
// inode repeats the same physical revoke/descriptor/commit blocks via extents.
type repeatingJournalSource struct {
	seqFn func(jblk uint64) []byte
}

func (r *repeatingJournalSource) read(i uint64) ([]byte, error) {
	return r.seqFn(i), nil
}

func TestJournalOOMCaps(t *testing.T) {
	t.Run("maxJournalBlocks", func(t *testing.T) {
		js := journalSuper{
			blockSize: 4096,
			first:     1,
			start:     1,
			maxLen:    maxJournalBlocks + 1,
			sequence:  1,
		}
		src := &failingJournalSource{}
		_, err := planReplay(js, src)
		if !errors.Is(err, ErrCorrupt) {
			t.Fatalf("err = %v, want ErrCorrupt", err)
		}
		if src.reads != 0 {
			t.Errorf("expected 0 reads before rejecting oversized journal, got %d", src.reads)
		}
	})

	t.Run("maxJournalRevokes-default-cap", func(t *testing.T) {
		// 4 KiB 32-bit revoke block holds (4096-16)/4 = 1020 revoke entries.
		// Repeating a revoke block + commit block for 300 txns yields 306,000
		// revoke entries (> maxJournalRevokes = 262,144) with only 2 backing blocks.
		const bs = 4096
		be := binary.BigEndian
		revokeTmpl := make([]byte, bs)
		be.PutUint32(revokeTmpl[0:], jbd2Magic)
		be.PutUint32(revokeTmpl[4:], jbd2Revoke)
		be.PutUint32(revokeTmpl[12:], bs)
		for off := 16; off+4 <= bs; off += 4 {
			be.PutUint32(revokeTmpl[off:], uint32(off))
		}
		commitTmpl := make([]byte, bs)
		be.PutUint32(commitTmpl[0:], jbd2Magic)
		be.PutUint32(commitTmpl[4:], jbd2Commit)

		buf := make([]byte, bs)
		src := &repeatingJournalSource{
			seqFn: func(jblk uint64) []byte {
				// Odd blocks are revoke, even blocks are commit; seq increments per pair.
				seq := uint32(1 + (jblk-1)/2)
				if (jblk-1)%2 == 0 {
					copy(buf, revokeTmpl)
				} else {
					copy(buf, commitTmpl)
				}
				be.PutUint32(buf[8:], seq)
				return buf
			},
		}
		js := journalSuper{
			blockSize: bs,
			first:     1,
			start:     1,
			maxLen:    700, // 349 revoke+commit pairs -> > 350,000 revoke entries
			sequence:  1,
			incompat:  jbd2IncompatRevoke,
		}
		_, err := planReplay(js, src)
		if !errors.Is(err, ErrCorrupt) {
			t.Fatalf("err = %v, want ErrCorrupt", err)
		}
	})

	t.Run("maxJournalTags", func(t *testing.T) {
		b := newJBuilder(jbd2IncompatRevoke)
		b.super(1, 1)
		b.descriptor(1, 1, []jtagSpec{
			{10, 2, fill('a')},
			{11, 3, fill('b')},
			{12, 4, fill('c')},
			{13, 5, fill('d')},
		})
		b.commit(6, 1)
		js, err := parseJournalSuper(b.block(0))
		if err != nil {
			t.Fatal(err)
		}
		limits := defaultJournalLimits
		limits.maxTags = 3
		_, err = planReplayWithLimits(js, memJournal{data: b.data, bs: b.bs}, limits)
		if !errors.Is(err, ErrCorrupt) {
			t.Fatalf("err = %v, want ErrCorrupt", err)
		}
	})

	t.Run("maxJournalOverlay", func(t *testing.T) {
		b := newJBuilder(jbd2IncompatRevoke)
		b.super(1, 1)
		b.descriptor(1, 1, []jtagSpec{
			{10, 2, fill('a')},
			{11, 3, fill('b')},
			{12, 4, fill('c')},
		})
		b.commit(5, 1)
		js, err := parseJournalSuper(b.block(0))
		if err != nil {
			t.Fatal(err)
		}
		limits := defaultJournalLimits
		limits.maxOverlay = 2
		_, err = planReplayWithLimits(js, memJournal{data: b.data, bs: b.bs}, limits)
		if !errors.Is(err, ErrCorrupt) {
			t.Fatalf("err = %v, want ErrCorrupt", err)
		}
	})
}

func TestJournalReadAheadCoalescing(t *testing.T) {
	path := fixturePath(t, "dirty")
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
	img, err := OpenWithOptions(cr, st.Size(), Options{SkipJournalReplay: true})
	if err != nil {
		t.Fatal(err)
	}
	before := cr.calls.Load()
	if err := img.replayJournal(); err != nil {
		t.Fatal(err)
	}
	replayCalls := cr.calls.Load() - before
	t.Logf("dirty replayJournal (%d txns, %d overlay blocks) took %d ReadAt calls", img.Replayed(), len(img.overlay), replayCalls)
	if img.Replayed() < 1 {
		t.Fatalf("Replayed() = %d, want >= 1", img.Replayed())
	}
	// Replaying 55 transactions (hundreds of journal blocks) with 256 KiB
	// contiguous read-ahead should take only a handful of ReadAt calls.
	if replayCalls > 16 {
		t.Errorf("dirty replayJournal took %d ReadAt calls, want <= 16", replayCalls)
	}
}
