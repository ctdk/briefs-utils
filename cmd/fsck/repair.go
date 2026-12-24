package main

import (
	"fmt"
	"math/bits"
	"os"

	"github.com/ctdk/briefs-utils/briefs"
)

// runRepair rebuilds allocator state from the verified metadata and writes the
// repaired allocator, superblock free counts, and a fresh checkpoint back to disk.
// This covers Phase 2 of the fsck repair roadmap:
//   - rebuild data/inode allocator bitmaps from the structures fsck found;
//   - fix superblock free count mismatches;
//   - free blocks that are allocated but not referenced (no failed trie walks).
func runRepair(fs *fsckState, blockSize uint64, totalInodes int, opts *repairOptions) error {
	plan := &repairPlan{
		inodes: make(map[uint64]*briefs.Inode),
	}

	// 1. Set up data allocator.
	dataRegionStart := fs.dataRegionStart()
	if dataRegionStart > fs.sb.TotalBlocks {
		return fmt.Errorf("data region start %d exceeds total blocks %d", dataRegionStart, fs.sb.TotalBlocks)
	}
	// The data region size is the superblock's data_blocks -- NOT
	// journal_offset - data_region_start, which is only accidentally
	// equal on mkfs images (data abuts the journal there).  After a
	// resize the arena (rebuilt allocator pool, mode-I inode pyramid,
	// inode-table region 2) lies between the data region end and the
	// relocated journal; sizing the pool to the journal would mark
	// those live metadata blocks free and let post-repair allocation
	// land on top of them (2026-12-06 audit).
	dataBlockCount := fs.sb.DataBlocks
	if dataRegionStart+dataBlockCount > fs.sb.TotalBlocks {
		return fmt.Errorf("data region %d+%d exceeds total blocks %d",
			dataRegionStart, dataBlockCount, fs.sb.TotalBlocks)
	}

	if opts.RebuildAllocator {
		// Rebuild data allocator from the structures fsck found.
		plan.dataAlloc = briefs.NewAllocBuilder(dataBlockCount)
		fs.usedBlocks.eachRange(func(start, end uint64) {
			// Intervals can straddle the data-region start (a metadata
			// interval ending exactly where a data interval begins
			// coalesces), so clip both ends before marking.
			if start < dataRegionStart {
				start = dataRegionStart
			}
			if end > dataRegionStart+dataBlockCount {
				end = dataRegionStart + dataBlockCount
			}
			for absBlk := start; absBlk < end; absBlk++ {
				plan.dataAlloc.MarkAllocated(absBlk - dataRegionStart)
			}
		})
	} else {
		// Use the on-disk allocator so selective repairs only touch the requested
		// phases.
		var err error
		plan.dataAlloc, err = loadAllocatorFromDisk(fs, fs.sb.TrieNodePoolStart)
		if err != nil {
			return fmt.Errorf("load data allocator: %w", err)
		}
	}

	// 2. Set up inode allocator.
	inodePool := fs.allocatorPool(fs.sb.InodeBMOffset)
	if inodePool.err != nil {
		return fmt.Errorf("read inode allocator header: %w", inodePool.err)
	}
	inodeHeader := inodePool.hdr
	if opts.RebuildAllocator {
		plan.inodeAlloc = briefs.NewAllocBuilder(inodeHeader.BlockCount)
		for ino := range fs.inodes {
			if ino > 0 && ino <= inodeHeader.BlockCount {
				plan.inodeAlloc.MarkAllocated(ino - 1)
			}
		}
	} else {
		var err error
		plan.inodeAlloc, err = loadAllocatorFromDisk(fs, fs.sb.InodeBMOffset)
		if err != nil {
			return fmt.Errorf("load inode allocator: %w", err)
		}
	}

	// 2b. Rewrite torn B-tree node checksums (Phase 3). Runs after the data
	// allocator is set up (it MarkAllocates rewritten leaf blocks in
	// plan.dataAlloc) and before any compaction/rewrite that might move blocks.
	if opts.RepairBtreeCRC {
		if err := repairBtreeChecksums(fs, plan, blockSize, dataRegionStart); err != nil {
			return fmt.Errorf("repair btree checksums: %w", err)
		}
	}

	// 2c. Rebuild corrupt B+ tree extent indexes from recovered extents
	// (Phase 4). Runs after Phase 3 (so torn-but-valid leaf checksums are already
	// rewritten) and before compaction. It allocates new node blocks and frees
	// old ones directly in plan.dataAlloc, and stages rebuilt inodes in
	// plan.inodes — both flushed later by writeModifiedInodes / writeAllocator.
	if opts.RebuildBtree {
		if err := rebuildBtreeIndex(fs, plan, blockSize, dataRegionStart); err != nil {
			return fmt.Errorf("rebuild btree indexes: %w", err)
		}
	}

	// 2d. Reclaim orphan B-tree node blocks (Phase 5). Runs after the rebuild
	// (so a rebuilt tree's fresh node blocks are already in fs.usedBlocks via the
	// rebuilt inodes' extents... note: usedBlocks was populated during the verify
	// pass before runRepair; rebuilt nodes are tracked via plan.dataAlloc
	// MarkAllocated, not usedBlocks). It scans for allocated, unreferenced blocks
	// carrying BtreeMagic and frees them when opts.ReclaimOrphanBtree is set.
	// Always runs (to surface orphans) but only frees when opted in; skipped when
	// any tree walk failed so unreached-but-live node blocks are not freed.
	if err := reclaimOrphanBtree(fs, plan, opts, blockSize, dataRegionStart, dataBlockCount); err != nil {
		return fmt.Errorf("reclaim orphan btree blocks: %w", err)
	}

	// 3. Compact file extents.
	if opts.CompactExtents {
		if err := compactFileExtents(fs, plan, blockSize); err != nil {
			return fmt.Errorf("compact file extents: %w", err)
		}
	}

	// 4. Compact directory tries.
	if opts.CompactTries {
		if err := compactDirectoryTries(fs, plan, blockSize); err != nil {
			return fmt.Errorf("compact directory tries: %w", err)
		}
	}

	// Directory inodes may have received a new trie root during compaction.
	// Keep the in-memory state in sync so the remaining repair steps walk the
	// current on-disk tries.
	if opts.CompactTries {
		for i := range fs.dirs {
			d := &fs.dirs[i]
			if updated, ok := plan.inodes[d.ino]; ok {
				d.trieRoot = updated.DirTrieRoot
				if orig, ok := fs.inodes[d.ino]; ok {
					orig.DirTrieRoot = updated.DirTrieRoot
				}
			}
		}
	}

	// 5. Repair link counts.
	if opts.RepairLinks {
		if err := repairLinkCounts(fs, plan); err != nil {
			return fmt.Errorf("repair link counts: %w", err)
		}
	}

	// 6. Stage summary values for superblock and checkpoint.
	plan.freeDataBlks = plan.dataAlloc.FreeCount
	plan.freeInodes = plan.inodeAlloc.FreeCount
	plan.checkpointSeq = fs.sb.CheckpointSeq + 1

	// 7. Write modified inodes back to the inode table.
	if err := writeModifiedInodes(fs.file, fs.sb, plan, blockSize); err != nil {
		return fmt.Errorf("write modified inodes: %w", err)
	}

	// 8. Write allocators.
	if err := writeAllocator(fs.file, fs.sb.InodeBMOffset, blockSize, plan.inodeAlloc); err != nil {
		return fmt.Errorf("write inode allocator: %w", err)
	}
	if err := writeAllocator(fs.file, fs.sb.TrieNodePoolStart, blockSize, plan.dataAlloc); err != nil {
		return fmt.Errorf("write data allocator: %w", err)
	}

	// 9. Write superblock with corrected free counts.
	fs.sb.FreeDataBlks = plan.freeDataBlks
	fs.sb.FreeInodes = plan.freeInodes
	fs.sb.CheckpointSeq = plan.checkpointSeq
	fs.sb.JournalLogStart = fs.sb.JournalOffset
	fs.sb.JournalLogEnd = fs.sb.JournalOffset
	if err := writeSuperblock(fs.file, fs.sb, blockSize); err != nil {
		return fmt.Errorf("write superblock: %w", err)
	}

	// 10. Write fresh checkpoint block.
	if err := writeCheckpoint(fs.file, fs.sb, blockSize, plan); err != nil {
		return fmt.Errorf("write checkpoint: %w", err)
	}

	return nil
}

// recomputeAllocatorFreeCount recalculates FreeCount from the L2 bitmap, masking
// off bits beyond BlockCount. In the BrieFS allocator a set bit means "free",
// so FreeCount is the number of set bits in the valid range. This is used after
// loading an allocator from disk so any written header count matches the bitmap.
func recomputeAllocatorFreeCount(b *briefs.AllocBuilder) {
	if b.BlockCount == 0 {
		b.FreeCount = 0
		return
	}
	fullWords := b.BlockCount / 64
	rem := b.BlockCount % 64
	free := uint64(0)
	for i := uint64(0); i < fullWords && i < uint64(len(b.L2)); i++ {
		free += uint64(bits.OnesCount64(b.L2[i]))
	}
	if rem > 0 && fullWords < uint64(len(b.L2)) {
		mask := (uint64(1) << rem) - 1
		free += uint64(bits.OnesCount64(b.L2[fullWords] & mask))
	}
	if free > b.BlockCount {
		free = b.BlockCount
	}
	b.FreeCount = free
}

// loadAllocatorFromDisk reads an allocator pool into an AllocBuilder for
// selective repairs that must allocate/free blocks without rebuilding the
// allocator bitmaps from scratch. The builder aliases the pass-cached
// bitmap words: repair mutates them in memory only, and the next
// verification pass re-reads the pools from disk (which repair has by then
// rewritten).
func loadAllocatorFromDisk(fs *fsckState, poolBlock uint64) (*briefs.AllocBuilder, error) {
	p := fs.allocatorPool(poolBlock)
	if p.err != nil {
		return nil, p.err
	}
	b := &briefs.AllocBuilder{
		L0:         p.l0,
		L1:         p.l1,
		L2:         p.l2,
		BlockCount: p.hdr.BlockCount,
		FreeCount:  p.hdr.FreeCount,
	}
	recomputeAllocatorFreeCount(b)
	return b, nil
}

// compactFileExtents is the Phase 6 leaf compaction. For each tree-backed inode
// (InodeFlagIndexed) whose B+ tree walked cleanly (not in failedBtreeInos), it
// collects the extents, and if the tree carries more leaves than the minimum
// (ceil(n/126) — the floor imposed by the leaf fanout), it rebuilds a minimal
// tree via the Phase 4 builders, which naturally packs 126 extents per leaf and
// drops the underfull leaves left behind by delete churn. Old node blocks are
// freed; the rebuilt root is staged in plan.inodes. Mutates plan.dataAlloc
// directly (AllocateBlock for new nodes, MarkFree for old), so it is correct
// whether RebuildAllocator is true or false.
//
// Semantics: "extents" optimizes *healthy* trees; "btree-rebuild" repairs
// *failed* ones. They are kept separate — compaction never touches an inode in
// failedBtreeInos (those need repair, not optimization), and a tree that is
// already minimally packed is left untouched (the fast path) so a healthy
// image is not rewritten for nothing.
func compactFileExtents(fs *fsckState, plan *repairPlan, blockSize uint64) error {
	dataRegionStart := fs.dataRegionStart()
	for ino, in := range fs.inodes {
		if in == nil || in.Flags&briefs.InodeFlagIndexed == 0 {
			continue
		}
		if fs.failedBtreeInos[ino] {
			continue // torn tree: compaction is for healthy trees, repair handles these
		}
		root := in.ExtentInlineBase
		if root == 0 {
			continue
		}

		extents, oldNodeBlocks, leafCount, lost := btreeCollectExtents(fs, ino, root, blockSize)
		if lost {
			// A healthy tree should not lose subtrees during collection. If it did,
			// something is inconsistent — leave it untouched and point the user at
			// the repair path rather than risking freeing the wrong blocks.
			fs.warnf("ino %d: extent compaction skipped: unreadable/invalid subtree encountered (use --repair-only=btree-rebuild)", ino)
			continue
		}
		if len(extents) == 0 {
			continue
		}
		extents = sortDedupExtents(extents)

		// Fast path: already minimally packed. ceil(n/126) is the lower bound on
		// the number of leaves, so if the tree already has that many (or fewer,
		// which can't happen for a valid tree but is guarded), there is nothing
		// to compact and we avoid rewriting a healthy tree.
		minLeaves := (uint64(len(extents)) + briefs.BtreeLeafFanout - 1) / briefs.BtreeLeafFanout
		if uint64(leafCount) <= minLeaves {
			continue
		}

		clone := *in
		nodeCount, newRoot, err := rebuildBtreeFromExtents(fs, plan, ino, &clone, extents, oldNodeBlocks, blockSize, dataRegionStart)
		if err != nil {
			fs.warnf("ino %d: extent compaction skipped: %v (inode left untouched)", ino, err)
			continue
		}
		fs.warnf("ino %d: compacted extent index: %d leaf(ves) → %d node(s), root=%d, %d extent(s)",
			ino, leafCount, nodeCount, newRoot, len(extents))
	}
	return nil
}

// writeAllocator writes a freshly built allocator pyramid to disk.
func writeAllocator(file *os.File, poolBlock, blockSize uint64, alloc *briefs.AllocBuilder) error {
	blocks := alloc.WriteBlocks()
	for i, buf := range blocks {
		off := int64((poolBlock + uint64(i)) * blockSize)
		if len(buf) < int(blockSize) {
			// WriteBlocks always returns full 4096-byte blocks; guard anyway.
			padded := make([]byte, blockSize)
			copy(padded, buf)
			buf = padded
		}
		if _, err := file.WriteAt(buf, off); err != nil {
			return fmt.Errorf("write allocator block %d at offset %d: %w", i, off, err)
		}
	}
	return nil
}

// writeSuperblock writes the updated superblock to block 0.
func writeSuperblock(file *os.File, sb *briefs.SuperblockLayout, blockSize uint64) error {
	super := &briefs.Superblock{Lay: *sb}
	buf := make([]byte, blockSize)
	copy(buf, super.MarshalBinary())
	if _, err := file.WriteAt(buf, 0); err != nil {
		return fmt.Errorf("write superblock: %w", err)
	}
	return nil
}

// writeCheckpoint writes a fresh JRN_CHECKPOINT record to the last journal
// block, clearing the active log range so the kernel sees a clean journal.
func writeCheckpoint(file *os.File, sb *briefs.SuperblockLayout, blockSize uint64, plan *repairPlan) error {
	checkpointBlock := sb.JournalOffset + sb.JournalBlocks - 1
	buf := make([]byte, blockSize)

	cp := &briefs.Checkpoint{
		Seq:            plan.checkpointSeq,
		RecordCount:    1,
		LogSequenceEnd: sb.JournalOffset,
		TrieRootNode:   sb.TrieRootBlock,
		FreeDataCount:  plan.freeDataBlks,
		FreeInodeCount: plan.freeInodes,
	}
	if err := briefs.WriteCheckpointBlock(buf, 0, cp); err != nil {
		return err
	}

	if _, err := file.WriteAt(buf, int64(checkpointBlock*blockSize)); err != nil {
		return fmt.Errorf("write checkpoint block %d: %w", checkpointBlock, err)
	}
	return nil
}

// repairLinkCounts recomputes and fixes inode nlink values. Files and symlinks
// should have nlinks equal to the number of directory entries that reference them;
// directories should have nlinks equal to 2 (for . and ..) plus the number of
// subdirectories they contain.
func repairLinkCounts(fs *fsckState, plan *repairPlan) error {
	// Count how many subdirectory entries each directory contains, from the
	// entries the verify pass already collected.
	subdirCount, err := computeDirSubdirCounts(fs)
	if err != nil {
		return err
	}

	for ino, in := range fs.inodes {
		var expected uint32
		switch {
		case in.IsDir():
			expected = uint32(2 + subdirCount[ino])
		case in.IsFile() || in.IsSymlink():
			expected = uint32(fs.entryCounts[ino])
		default:
			continue
		}

		if in.Nlinks != expected {
			clone, ok := plan.inodes[ino]
			if !ok {
				c := *in
				clone = &c
			}
			clone.Nlinks = expected
			plan.inodes[ino] = clone
		}
	}
	return nil
}
