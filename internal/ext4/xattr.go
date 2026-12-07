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
	"encoding/binary"
	"fmt"
	"io"
	"slices"
	"strings"
)

const (
	xattrMagic        = 0xEA020000
	xattrBlockHeader  = 32
	xattrEntryHeader  = 16
	xattrMaxValueSize = 65536 // XATTR_SIZE_MAX
	// xattrMaxTotal bounds the memory a single Xattrs call may allocate.
	xattrMaxTotal = 16 << 20

	xattrIndexUser       = 1
	xattrIndexACLAccess  = 2
	xattrIndexACLDefault = 3
	xattrIndexTrusted    = 4
	xattrIndexLustre     = 5
	xattrIndexSecurity   = 6
	xattrIndexSystem     = 7
	xattrIndexRichACL    = 8
	xattrIndexGNU        = 10
)

// xattrPrefixes is the ext4 name-index table. Index 9 (encryption context)
// is internal to the kernel and never exposed.
var xattrPrefixes = map[uint8]string{
	xattrIndexUser:       "user.",
	xattrIndexACLAccess:  "system.posix_acl_access",
	xattrIndexACLDefault: "system.posix_acl_default",
	xattrIndexTrusted:    "trusted.",
	xattrIndexLustre:     "lustre.",
	xattrIndexSecurity:   "security.",
	xattrIndexSystem:     "system.",
	xattrIndexRichACL:    "system.richacl",
	xattrIndexGNU:        "gnu.",
}

var emptyXattrValue = []byte{}

func splitXattrName(name string) (index uint8, suffix string, ok bool) {
	switch {
	case strings.HasPrefix(name, "user."):
		return xattrIndexUser, name[len("user."):], true
	case strings.HasPrefix(name, "trusted."):
		return xattrIndexTrusted, name[len("trusted."):], true
	case strings.HasPrefix(name, "security."):
		return xattrIndexSecurity, name[len("security."):], true
	case strings.HasPrefix(name, "system."):
		switch name {
		case "system.posix_acl_access":
			return xattrIndexACLAccess, "", true
		case "system.posix_acl_default":
			return xattrIndexACLDefault, "", true
		case "system.richacl":
			return xattrIndexRichACL, "", true
		default:
			return xattrIndexSystem, name[len("system."):], true
		}
	case strings.HasPrefix(name, "lustre."):
		return xattrIndexLustre, name[len("lustre."):], true
	case strings.HasPrefix(name, "gnu."):
		return xattrIndexGNU, name[len("gnu."):], true
	default:
		return 0, "", false
	}
}

type rawXattr struct {
	index uint8
	name  string
	value []byte
}

// parseXattrEntries decodes an xattr entry table. Entries start at
// buf[start:]; value offsets are relative to valueBase.
func (img *Image) parseXattrEntries(ino uint32, buf []byte, start int, valueBase []byte, fn func(rawXattr) error) error {
	le := binary.LittleEndian
	off := start
	for {
		if off+4 > len(buf) {
			return corruptf("inode %d: unterminated xattr table", ino)
		}
		if le.Uint32(buf[off:]) == 0 {
			return nil
		}
		if off+xattrEntryHeader > len(buf) {
			return corruptf("inode %d: truncated xattr entry", ino)
		}
		nameLen := int(buf[off])
		index := buf[off+1]
		voff := int(le.Uint16(buf[off+2:]))
		vinum := le.Uint32(buf[off+4:])
		vsize := int64(le.Uint32(buf[off+8:]))
		entLen := (xattrEntryHeader + nameLen + 3) &^ 3
		if off+entLen > len(buf) || off+xattrEntryHeader+nameLen > len(buf) {
			return corruptf("inode %d: xattr entry overflows table", ino)
		}
		name := string(buf[off+xattrEntryHeader : off+xattrEntryHeader+nameLen])
		if vsize > xattrMaxValueSize {
			return corruptf("inode %d: xattr value size %d", ino, vsize)
		}
		var value []byte
		if vinum != 0 {
			v, err := img.readEAInode(ino, vinum, vsize)
			if err != nil {
				return err
			}
			value = v
		} else {
			if int64(voff)+vsize > int64(len(valueBase)) {
				return corruptf("inode %d: xattr value [%d,+%d) out of bounds", ino, voff, vsize)
			}
			value = append([]byte{}, valueBase[voff:int64(voff)+vsize]...)
		}
		if err := fn(rawXattr{index: index, name: name, value: value}); err != nil {
			return err
		}
		off += entLen
	}
}

// lookupXattrInTable scans an xattr entry table for a single (wantIndex,
// wantSuffix) entry without allocating for non-matching entries. When
// copyValue is false, a non-EA value is returned as a read-only subslice of
// valueBase; when copyValue is true, non-empty values are copied so the caller
// can safely release the backing cache block.
func (img *Image) lookupXattrInTable(
	ino uint32, buf []byte, start int, valueBase []byte,
	wantIndex uint8, wantSuffix string, copyValue bool,
) ([]byte, bool, error) {
	le := binary.LittleEndian
	off := start
	for {
		if off+4 > len(buf) {
			return nil, false, corruptf("inode %d: unterminated xattr table", ino)
		}
		if le.Uint32(buf[off:]) == 0 {
			return nil, false, nil
		}
		if off+xattrEntryHeader > len(buf) {
			return nil, false, corruptf("inode %d: truncated xattr entry", ino)
		}
		nameLen := int(buf[off])
		index := buf[off+1]
		entLen := (xattrEntryHeader + nameLen + 3) &^ 3
		if off+entLen > len(buf) || off+xattrEntryHeader+nameLen > len(buf) {
			return nil, false, corruptf("inode %d: xattr entry overflows table", ino)
		}
		if index == wantIndex && nameLen == len(wantSuffix) &&
			string(buf[off+xattrEntryHeader:off+xattrEntryHeader+nameLen]) == wantSuffix {
			voff := int(le.Uint16(buf[off+2:]))
			vinum := le.Uint32(buf[off+4:])
			vsize := int64(le.Uint32(buf[off+8:]))
			if vsize > xattrMaxValueSize {
				return nil, false, corruptf("inode %d: xattr value size %d", ino, vsize)
			}
			if vinum != 0 {
				v, err := img.readEAInode(ino, vinum, vsize)
				if err != nil {
					return nil, false, err
				}
				return v, true, nil
			}
			if int64(voff)+vsize > int64(len(valueBase)) {
				return nil, false, corruptf("inode %d: xattr value [%d,+%d) out of bounds", ino, voff, vsize)
			}
			if vsize == 0 {
				return emptyXattrValue, true, nil
			}
			raw := valueBase[voff : int64(voff)+vsize]
			if copyValue {
				cp := make([]byte, len(raw))
				copy(cp, raw)
				return cp, true, nil
			}
			return slices.Clip(raw), true, nil
		}
		off += entLen
	}
}

func (img *Image) readEAInode(owner, num uint32, size int64) ([]byte, error) {
	if img.sb.incompat&incompatEAInode == 0 {
		return nil, corruptf("inode %d: xattr value in inode %d without ea_inode feature", owner, num)
	}
	if num == owner {
		return nil, corruptf("inode %d: xattr value inode refers to itself", owner)
	}
	ea, err := img.Inode(num)
	if err != nil {
		return nil, fmt.Errorf("ext4: inode %d: xattr value inode: %w", owner, err)
	}
	if ea.Flags&flagEAInode == 0 || ea.inline() {
		return nil, corruptf("inode %d: xattr value inode %d is not an EA inode", owner, num)
	}
	if ea.Size < size {
		return nil, corruptf("inode %d: xattr value inode %d too short", owner, num)
	}
	r, err := img.openReader(ea)
	if err != nil {
		return nil, err
	}
	buf := make([]byte, size)
	if _, err := r.ReadAt(buf, 0); err != nil && err != io.EOF {
		return nil, err
	}
	return buf, nil
}

// forEachXattr visits in-inode then external-block attributes.
func (img *Image) forEachXattr(ino *Inode, fn func(rawXattr) error) error {
	if err := img.forEachIbodyXattr(ino, fn); err != nil {
		return err
	}
	if ino.fileACL == 0 {
		return nil
	}
	if ino.fileACL >= img.sb.blocksCount {
		return corruptf("inode %d: xattr block %d beyond end of filesystem", ino.Number, ino.fileACL)
	}
	b, h, err := img.readBlock(ino.fileACL)
	if err != nil {
		return err
	}
	defer img.cache.release(h)
	le := binary.LittleEndian
	if le.Uint32(b[0:]) != xattrMagic {
		return corruptf("inode %d: bad xattr block magic %#x", ino.Number, le.Uint32(b[0:]))
	}
	if le.Uint32(b[8:]) != 1 {
		return corruptf("inode %d: xattr block h_blocks=%d", ino.Number, le.Uint32(b[8:]))
	}
	return img.parseXattrEntries(ino.Number, b, xattrBlockHeader, b, fn)
}

func (img *Image) forEachIbodyXattr(ino *Inode, fn func(rawXattr) error) error {
	if len(ino.ibody) < 4 || binary.LittleEndian.Uint32(ino.ibody) != xattrMagic {
		return nil
	}
	region := ino.ibody[4:]
	return img.parseXattrEntries(ino.Number, region, 0, region, fn)
}

func finalizeXattrLookup(ino uint32, fullName string, index uint8, val []byte) ([]byte, bool, error) {
	if index == xattrIndexACLAccess || index == xattrIndexACLDefault {
		v, err := aclToXattr(val)
		if err != nil {
			return nil, false, fmt.Errorf("inode %d: %s: %w", ino, fullName, err)
		}
		if v == nil {
			return nil, false, nil
		}
		return v, true, nil
	}
	return val, true, nil
}

// LookupXattr returns the value of a single extended attribute by its full name
// (e.g. "user.overlay.opaque", "trusted.overlay.whiteout",
// "system.posix_acl_access") without allocating a map or decoding unrelated
// attributes. POSIX ACLs are converted to the posix_acl_xattr (version 2)
// format, and empty ACLs are reported as not found, matching Xattrs.
//
// Callers must treat the returned byte slice as read-only.
func (img *Image) LookupXattr(ino *Inode, name string) ([]byte, bool, error) {
	if ino == nil || (len(ino.ibody) == 0 && ino.fileACL == 0) {
		return nil, false, nil
	}
	wantIdx, wantSuffix, ok := splitXattrName(name)
	if !ok {
		return nil, false, nil
	}
	if len(ino.ibody) >= 4 && binary.LittleEndian.Uint32(ino.ibody) == xattrMagic {
		region := ino.ibody[4:]
		val, found, err := img.lookupXattrInTable(ino.Number, region, 0, region, wantIdx, wantSuffix, false)
		if err != nil {
			return nil, false, err
		}
		if found {
			v, present, err := finalizeXattrLookup(ino.Number, name, wantIdx, val)
			if err != nil || present {
				return v, present, err
			}
		}
	}
	if ino.fileACL == 0 {
		return nil, false, nil
	}
	if ino.fileACL >= img.sb.blocksCount {
		return nil, false, corruptf("inode %d: xattr block %d beyond end of filesystem", ino.Number, ino.fileACL)
	}
	b, h, err := img.readBlock(ino.fileACL)
	if err != nil {
		return nil, false, err
	}
	le := binary.LittleEndian
	if magic := le.Uint32(b[0:]); magic != xattrMagic {
		img.cache.release(h)
		return nil, false, corruptf("inode %d: bad xattr block magic %#x", ino.Number, magic)
	}
	if hb := le.Uint32(b[8:]); hb != 1 {
		img.cache.release(h)
		return nil, false, corruptf("inode %d: xattr block h_blocks=%d", ino.Number, hb)
	}
	val, found, err := img.lookupXattrInTable(ino.Number, b, xattrBlockHeader, b, wantIdx, wantSuffix, true)
	img.cache.release(h)
	if err != nil || !found {
		return nil, false, err
	}
	return finalizeXattrLookup(ino.Number, name, wantIdx, val)
}

// Xattrs returns all extended attributes of the inode keyed by their full
// name ("user.foo", "trusted.overlay.opaque", "security.capability",
// "system.posix_acl_access", "system.data", ...), from the in-inode area and
// the external xattr block; values stored in EA inodes are resolved.
//
// POSIX ACLs are converted from the ext4 on-disk encoding to the
// posix_acl_xattr format returned by getxattr(2) (version 2), so they can
// be used directly (e.g. in tar PAX headers or setxattr).
func (img *Image) Xattrs(ino *Inode) (map[string][]byte, error) {
	if ino == nil || (len(ino.ibody) == 0 && ino.fileACL == 0) {
		return map[string][]byte{}, nil
	}
	out := map[string][]byte{}
	total := 0
	err := img.forEachXattr(ino, func(x rawXattr) error {
		total += len(x.value) + len(x.name)
		if total > xattrMaxTotal {
			return corruptf("inode %d: extended attributes exceed %d bytes", ino.Number, xattrMaxTotal)
		}
		prefix, ok := xattrPrefixes[x.index]
		if !ok {
			return nil
		}
		value := x.value
		if x.index == xattrIndexACLAccess || x.index == xattrIndexACLDefault {
			v, err := aclToXattr(value)
			if err != nil {
				return fmt.Errorf("inode %d: %s: %w", ino.Number, prefix+x.name, err)
			}
			if v == nil {
				return nil // empty ACL: the kernel reports no attribute
			}
			value = v
		}
		name := prefix + x.name
		if _, dup := out[name]; !dup {
			out[name] = value
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ACL tags.
const (
	aclUserObj  = 0x01
	aclUser     = 0x02
	aclGroupObj = 0x04
	aclGroup    = 0x08
	aclMask     = 0x10
	aclOther    = 0x20
)

// aclToXattr converts an ext4 on-disk ACL (version 1, short entries for
// *_OBJ/MASK/OTHER) into the posix_acl_xattr format (version 2).
func aclToXattr(raw []byte) ([]byte, error) {
	le := binary.LittleEndian
	if len(raw) < 4 || le.Uint32(raw) != 1 {
		return nil, corruptf("bad ACL header")
	}
	p := raw[4:]
	if len(p) == 0 {
		return nil, nil
	}
	out := make([]byte, 4, 4+2*len(p))
	le.PutUint32(out, 2)
	for len(p) > 0 {
		if len(p) < 4 {
			return nil, corruptf("truncated ACL entry")
		}
		tag := le.Uint16(p)
		perm := le.Uint16(p[2:])
		id := uint32(0xFFFFFFFF)
		switch tag {
		case aclUserObj, aclGroupObj, aclMask, aclOther:
			p = p[4:]
		case aclUser, aclGroup:
			if len(p) < 8 {
				return nil, corruptf("truncated ACL entry")
			}
			id = le.Uint32(p[4:])
			p = p[8:]
		default:
			return nil, corruptf("bad ACL tag %#x", tag)
		}
		out = le.AppendUint16(out, tag)
		out = le.AppendUint16(out, perm)
		out = le.AppendUint32(out, id)
	}
	return out, nil
}

// inlineData returns the inline contents of an inline_data inode: the 60
// bytes of i_block followed by the value of the in-inode "system.data"
// attribute.
func (img *Image) inlineData(ino *Inode) ([]byte, error) {
	sys, err := img.systemData(ino)
	if err != nil {
		return nil, err
	}
	data := make([]byte, 0, 60+len(sys))
	data = append(data, ino.iblock[:]...)
	return append(data, sys...), nil
}

func (img *Image) systemData(ino *Inode) ([]byte, error) {
	if len(ino.ibody) >= 4 && binary.LittleEndian.Uint32(ino.ibody) == xattrMagic {
		region := ino.ibody[4:]
		val, found, err := img.lookupXattrInTable(ino.Number, region, 0, region, xattrIndexSystem, "data", false)
		if err != nil {
			return nil, err
		}
		if found {
			return val, nil
		}
	}
	return nil, corruptf("inode %d: inline data without system.data attribute", ino.Number)
}
