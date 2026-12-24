package main

import (
	"encoding/binary"
	"fmt"
	"os"

	"github.com/ctdk/briefs-utils/briefs"
)

// verifyInode checks a single inode from an already-read buffer.
// Returns the parsed inode if valid, or an error.
func verifyInode(buf []byte, ino, byteOffset, inodeSize uint64) (*briefs.Inode, error) {
	inodeBuf := buf[byteOffset : byteOffset+inodeSize]
	magic := binary.LittleEndian.Uint64(inodeBuf[8:])
	if magic == 0 {
		return nil, nil // unallocated inode
	}
	if magic != briefs.MagicInode {
		return nil, fmt.Errorf("ino %d: bad magic 0x%016X", ino, magic)
	}

	// Use the existing UnmarshalInode for full parsing
	in, err := briefs.UnmarshalInode(inodeBuf)
	if err != nil {
		return nil, fmt.Errorf("ino %d: unmarshal failed: %w", ino, err)
	}

	// Validate inode number matches
	if in.InodeNumber != ino {
		return nil, fmt.Errorf("ino %d: stored inode number mismatch (%d)", ino, in.InodeNumber)
	}

	// Validate inline-data inodes
	if in.Flags&briefs.InodeFlagInlineData != 0 {
		if in.FileSize > 256 {
			return nil, fmt.Errorf("ino %d: inline-data file size %d > 256", ino, in.FileSize)
		}
		if in.NumExtentsTotal != 0 {
			return nil, fmt.Errorf("ino %d: inline-data inode has %d extents", ino, in.NumExtentsTotal)
		}
		if in.NumExtentsInline != 0 {
			return nil, fmt.Errorf("ino %d: inline-data inode has %d inline extents", ino, in.NumExtentsInline)
		}
		if in.ExtentInlineBase != 0 {
			return nil, fmt.Errorf("ino %d: inline-data inode has extent_inline_base %d", ino, in.ExtentInlineBase)
		}
		if in.IsDir() {
			return nil, fmt.Errorf("ino %d: directory cannot use inline data", ino)
		}
	} else if in.Flags&briefs.InodeFlagIndexed != 0 {
		// Tree-backed: extents live in a B+ tree rooted at ExtentInlineBase.
		// On spill the kernel zeroes the inline array and NumExtentsInline.
		if in.NumExtentsInline != 0 {
			return nil, fmt.Errorf("ino %d: tree-backed inode has %d inline extents (must be 0)", ino, in.NumExtentsInline)
		}
		if in.ExtentInlineBase == 0 {
			return nil, fmt.Errorf("ino %d: tree-backed inode has no root (extent_inline_base=0)", ino)
		}
		if in.NumExtentsTotal == 0 {
			return nil, fmt.Errorf("ino %d: tree-backed inode claims 0 extents (should be inline-only)", ino)
		}
	} else {
		// Inline-only: up to 8 extents in the inode.
		if in.NumExtentsInline > 8 {
			return nil, fmt.Errorf("ino %d: too many inline extents %d", ino, in.NumExtentsInline)
		}
		if in.NumExtentsTotal < uint64(in.NumExtentsInline) {
			return nil, fmt.Errorf("ino %d: total extents %d < inline extents %d", ino, in.NumExtentsTotal, in.NumExtentsInline)
		}
		if in.ExtentInlineBase != 0 {
			return nil, fmt.Errorf("ino %d: inline-only inode has extent_inline_base %d (must be 0)", ino, in.ExtentInlineBase)
		}
	}

	// Validate file mode. Anything outside dir/file/symlink is accepted:
	// special files (fifo/socket/blk/chr) are legal mknod creations.
	mode := in.Filemode
	if mode == 0 {
		return nil, fmt.Errorf("ino %d: zero file mode", ino)
	}

	// xattr_offset/xattr_size are validated structurally by verifyXattrBlock
	// (called from verifyInodeTable after collectInodeExtents), which also
	// records the block in fs.usedBlocks for the allocator cross-reference.

	return in, nil
}

// verifyInodeTable scans the inode table, validates each inode, and populates
// fsckState with inode metadata for cross-referencing.
func verifyInodeTable(fs *fsckState, inodeTableBlock, inodeTableBlocks, blockSize, inodeSize uint64) (totalInodes int) {
	inodesPerBlock := blockSize / inodeSize
	ino := uint64(1)

	// Initialize maps for cross-referencing
	fs.inodes = make(map[uint64]*briefs.Inode)
	fs.dirs = nil
	fs.usedBlocks = newBlockSet()
	fs.entryCounts = make(map[uint64]int)
	fs.inodeExtents = make(map[uint64][]briefs.Extent)
	fs.failedTrieDirs = make(map[uint64]bool)
	fs.failedBtreeInos = make(map[uint64]bool)

	fmt.Fprintf(os.Stderr, "  inodes per block: %d\n", inodesPerBlock)

	// Read the inode allocator L2 bitmap so the scan below validates only the
	// slots it marks allocated.  mkfs.briefs no longer pre-zeroes the inode
	// table (it would write a device-proportionally-huge region up front and
	// EIO on large volumes -- generic/620), so an unallocated slot on a reused
	// device simply retains the previous filesystem's stale bytes, including a
	// valid inode magic.  Validating those would flood fsck with phantom
	// inodes and false "bad magic" reports.  The kernel only ever consults a
	// slot once it allocates it (writing the inode fresh), so free-slot
	// content is meaningless at runtime.  An allocated slot whose magic is
	// missing/invalid is flagged by the scan itself (the old
	// verifyInodeBitmapCrossReference second table read, folded in below).
	// If the bitmap read fails, fall back to the legacy behavior of
	// validating every non-zero-magic slot.
	pool := fs.allocatorPool(fs.sb.InodeBMOffset)
	haveBitmap := pool.err == nil
	if !haveBitmap {
		fs.errorf("read inode bitmap for table scan: %v (will scan all slots)", pool.err)
	}

	// Bitmap-allocated slots whose content is not a valid inode (magic
	// missing or wrong): a real bitmap/table mismatch.  The reverse — a
	// free slot still holding a valid magic — is fine; see the comment
	// above.
	badAllocated := 0

	// Two-arm table addressing (kernel briefs_inode_table_block, the
	// resize tool's mode I): inos below region 1's capacity live at
	// inode_table_offset; beyond it (inode_table_offset2, the
	// FeatureIncompatITable2 resize extension) in the second region.
	// The scan resolves every ino through the shared
	// briefs.InodeLocation instead of walking linearly from the table
	// start -- a linear walk reads past region 1 into the data region
	// on a resized volume and flags valid inodes as "no valid magic".
	var buf []byte
	var bufBlock uint64
	haveBuf := false
	// Scan cap: with the bitmap, both it and the table's block count
	// bound the scan; without it (bitmap read failure -- exactly the
	// corruption fsck exists to diagnose), the superblock-derived
	// table capacity bounds the scan-all fallback.  pool.hdr is nil
	// in that case; the old loop still dereferenced it and panicked
	// (2026-12-06 audit).
	scanCap := inodeTableBlocks * inodesPerBlock
	if haveBitmap && pool.hdr.BlockCount < scanCap {
		scanCap = pool.hdr.BlockCount
	}
	for ino <= scanCap {
		block, offset := briefs.InodeLocation(fs.sb, ino)
		if !haveBuf || block != bufBlock {
			buf = make([]byte, blockSize)
			if _, err := fs.file.ReadAt(buf, int64(block*blockSize)); err != nil {
				fs.errorf("read inode table block %d: %v", block, err)
				ino++
				haveBuf = false
				continue
			}
			bufBlock = block
			haveBuf = true
		}

		// Skip slots the inode bitmap marks free.  "allocated" is
		// bit clear in the L2 word.
		if haveBitmap && !briefs.AllocIsAllocated(pool.l2, pool.hdr.BlockCount, ino-1) {
			// The 467 phantom-iget check, extended to region 2: the
			// resize tool zeroes every new slot before the flip and
			// the kernel's free path zeroes freed slots, so a FREE
			// slot in the second table region holding a plausible
			// magic is a torn flip or post-resize corruption -- the
			// kernel's allocation pre-check would read it as a
			// phantom inode.  Region 1 is exempt: its free slots may
			// legitimately retain a reused device's stale bytes (mkfs
			// stopped pre-zeroing the table; see the long comment
			// above).
			if fs.sb.InodeTableOffset2 != 0 && block >= fs.sb.InodeTableOffset2 &&
				binary.LittleEndian.Uint64(buf[offset+8:]) == briefs.MagicInode {
				fs.errorf("ino %d: free slot in inode table region 2 holds a valid inode magic (torn resize or corruption)",
					ino)
			}
			ino++
			continue
		}

		magic := binary.LittleEndian.Uint64(buf[offset+8:])
		if magic == 0 {
			// Bitmap-allocated but never written: a bitmap/table
			// mismatch (the cross-ref check folded in here).
			if haveBitmap {
				fs.reportLimited(&badAllocated, 20, fs.errorf,
					"(more inode bitmap/table mismatch errors suppressed)",
					"ino %d: bitmap says allocated but inode has no valid magic (0x%016X)", ino, magic)
			}
			ino++
			continue
		}
		if haveBitmap && magic != briefs.MagicInode {
			// Wrong-magic allocated slot: verifyInode reports it below
			// as a structural error.  Count it here too so the
			// cross-ref summary stays silent, as it did when this
			// check ran as a second full inode-table read.
			badAllocated++
		}

		totalInodes++
		in, err := verifyInode(buf, ino, offset, inodeSize)
		if err != nil {
			fs.errorf("%v", err)
		}
		if in != nil {
			// Even if verifyInode returned warnings (xattr, etc.),
			// we still record the inode data for cross-referencing.
			fs.inodes[ino] = in

			// Collect extents for the block cross-reference and the
			// overlap pass, and verify the B+ tree's deep structure
			// (separator ordering, child level, cross-leaf ordering,
			// extent count) in the same walk. Populates
			// failedBtreeInos on structural faults.
			collectInodeExtents(fs, ino, in, blockSize)

			// Validate the external xattr block (if any) and record it
			// in fs.usedBlocks for the allocator cross-reference.
			verifyXattrBlock(fs, ino, in, blockSize)

			// Collect trie root for directory trie walking.  A directory
			// with DirTrieRoot == 0 is an empty directory whose trie root
			// was freed by collapse (the kernel's briefs_trie_remove frees
			// the root to 0 when the last entry is removed) or a directory
			// that never held entries; both are valid, so skip it rather
			// than flagging an error.  The link-count cross-reference still
			// catches a directory that claims subdirs it no longer has.
			if in.IsDir() && in.DirTrieRoot != 0 {
				fs.dirs = append(fs.dirs, dirInfo{ino: ino, trieRoot: in.DirTrieRoot})
				fs.usedBlocks.mark(briefs.TrieRefBlock(in.DirTrieRoot))
			}

			// File with zero size but extents
			if in.IsFile() && in.FileSize == 0 && in.NumExtentsTotal > 0 {
				fs.warnf("ino %d: file with zero size but %d extents", ino, in.NumExtentsTotal)
			}
			// Non-inline file with non-zero size but no extents
			if in.IsFile() && in.FileSize > 0 && in.NumExtentsTotal == 0 && in.Flags&briefs.InodeFlagInlineData == 0 {
				fs.warnf("ino %d: file with size %d but no extents (not inline)", ino, in.FileSize)
			}
			// Unknown user_flags bits: the kernel stores the UAPI FS_*_FL
			// values verbatim and masks writes to BRIEFS_USER_FLAG_ALL
			// (briefs.h:391), so bits outside that mask cannot have been
			// written by the kernel. A later chattr would silently drop
			// them; report them so the divergence is visible.
			if unknown := in.UserFlags &^ briefs.UserFlagAll; unknown != 0 {
				fs.warnf("ino %d: user_flags 0x%08X has unknown bits 0x%08X", ino, in.UserFlags, unknown)
			}
			// Generation must fit a u32: the kernel stamps
			// get_random_u32() and reads i_generation back as (u32),
			// so upper bits would be silently truncated — weakening the
			// NFS file-handle check and the 536 replay guard.
			if in.Generation > 0xFFFFFFFF {
				fs.warnf("ino %d: generation %d does not fit the kernel's 32-bit i_generation", ino, in.Generation)
			}
		}
		ino++
	}

	// The inode bitmap cross-reference, folded into this scan: the scan
	// already visits every bitmap-allocated slot, so the mismatch count it
	// accumulated above replaces a second full read of the inode table.
	if haveBitmap && badAllocated == 0 {
		fmt.Fprintf(os.Stderr, "  inode bitmap cross-ref: all allocated bitmap entries have valid inode magic\n")
	}

	if fs.verbose {
		dirs, files, symlinks, other := 0, 0, 0, 0
		for _, in := range fs.inodes {
			switch {
			case in.IsDir():
				dirs++
			case in.IsFile():
				files++
			case in.IsSymlink():
				symlinks++
			default:
				other++
			}
		}
		fs.verbosef("inode table: %d allocated inode(s) scanned: %d dir(s), %d file(s), %d symlink(s), %d other",
			totalInodes, dirs, files, symlinks, other)
	}

	return
}

// checkExtent validates one extent for the fsck passes: a hole has no
// physical backing (Phys == 0) and is skipped; unwritten extents are fully
// backed and must be counted; unknown flags are reported. The extent's
// physical range is returned when it has one.
func checkExtent(fs *fsckState, ino uint64, ext briefs.Extent) (phys, length uint64, ok bool) {
	if ext.Phys == 0 {
		return 0, 0, false
	}
	if ext.Flags&^uint32(briefs.ExtentFlagUnwritten) != 0 {
		fs.warnf("ino %d: extent with unknown flags 0x%08X (phys=%d, len=%d)",
			ino, ext.Flags, ext.Phys, ext.Len)
	}
	if ext.Len > 0 && ext.Phys > 0 {
		return ext.Phys, ext.Len, true
	}
	return 0, 0, false
}

// collectInodeExtents walks an inode's extents once and records:
//   - every referenced block (the extents', and for tree-backed inodes the
//     B-tree node blocks') in fs.usedBlocks for the allocator cross-reference;
//   - the extent list in fs.inodeExtents for the overlap pass;
//   - structural faults of a tree-backed index in fs.failedBtreeInos.
//
// For tree-backed inodes this is the single walk that used to be three
// (block collection, structural verify, overlap collection). Engine faults
// (read, magic, checksum, fanout, within-leaf ordering, cycle, depth) abort
// the walk under the strict policy, exactly as the block-collection walk
// always did; the deeper structural checks (level ordering, separators,
// cross-leaf ordering, null children, extent count) record the first fault
// and let the walk finish so usedBlocks stays complete — the inode is then
// failed exactly as the second, structural walk used to fail it.
func collectInodeExtents(fs *fsckState, ino uint64, in *briefs.Inode, blockSize uint64) {
	// Inline-data inodes reference no data blocks.
	if in.Flags&briefs.InodeFlagInlineData != 0 {
		return
	}

	markExtent := func(ext briefs.Extent) {
		if phys, length, ok := checkExtent(fs, ino, ext); ok {
			fs.usedBlocks.markRange(phys, length)
			fs.inodeExtents[ino] = append(fs.inodeExtents[ino], ext)
		}
	}

	// Inline-only: walk the inline array. There is no tree to verify, and
	// walk errors carry no destructive allocator risk.
	if in.Flags&briefs.InodeFlagIndexed == 0 {
		if err := briefs.IterateInodeExtents(fs.file, in, blockSize, briefs.InodeExtentVisitor{
			VisitExtent: func(ext briefs.Extent) error {
				markExtent(ext)
				return nil
			},
		}); err != nil {
			fs.errorf("ino %d: %v", ino, err)
		}
		return
	}

	root := in.ExtentInlineBase
	if root == 0 {
		return // verifyInode rejects this already
	}

	s := &btreeVerifyState{fs: fs, ino: ino}
	err := briefs.WalkBtree(fs.file, root, briefs.BtreeWalkOptions{
		BlockSize: blockSize,
		VerifyCRC: true,
	}, briefs.BtreeNodeVisitor{
		VisitNode: func(info briefs.BtreeNodeInfo) error {
			fs.usedBlocks.mark(info.Block)
			if serr := s.visitNode(info); serr != nil {
				s.recordFault(serr)
			}
			return nil
		},
		VisitLeaf: func(info briefs.BtreeNodeInfo, extents []briefs.Extent) error {
			if serr := s.visitLeaf(info, extents); serr != nil {
				s.recordFault(serr)
			}
			for _, ext := range extents {
				markExtent(ext)
			}
			return nil
		},
	})
	if err != nil {
		fs.errorf("ino %d: %v", ino, err)
		// Record tree-backed inodes whose walk failed. Their extents and node
		// blocks were not all reached, so an allocator rebuild would free
		// live data.
		fs.failedBtreeInos[ino] = true
		return
	}
	if s.fault != nil {
		// Structural fault: the walk finished (blocks stay recorded), but
		// the index is corrupt — fail the inode so the repair gate refuses
		// an allocator rebuild over it.
		fs.errorf("ino %d: %v", ino, s.fault)
		fs.failedBtreeInos[ino] = true
		return
	}
	if uint64(s.count) != in.NumExtentsTotal {
		fs.errorf("ino %d: %v (walked %d, num_extents_total %d)",
			ino, briefs.ErrBtreeCountMismatch, s.count, in.NumExtentsTotal)
		fs.failedBtreeInos[ino] = true
	}
}

// writeModifiedInodes writes any inodes staged in the repair plan back to
// their fixed slots in the inode table.
func writeModifiedInodes(file *os.File, sb *briefs.SuperblockLayout, plan *repairPlan, blockSize uint64) error {
	for ino, in := range plan.inodes {
		blockOffset, byteOffset := briefs.InodeLocation(sb, ino)
		off := int64(blockOffset*blockSize + byteOffset)
		if err := in.WriteAt(file, off); err != nil {
			return fmt.Errorf("write inode %d at offset %d: %w", ino, off, err)
		}
	}
	return nil
}
