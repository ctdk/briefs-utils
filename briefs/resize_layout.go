// Package briefs: offline resize layout computation (resize-tool-plan.md,
// Phase 1, grow mode G).  The layout math is pure so it is unit-testable
// without a device; cmd/resize drives the I/O phases against it.
//
// The immovable anchor: the data region start D (absolute block of
// data-relative block 0).  Every extent phys and trie ref on the volume
// is absolute, so a resize NEVER moves D -- it carries the old sb's
// DataRegionStart (explicit, or derived for pre-resize images) into the
// explicit field of the flipped superblock and sets
// FeatureIncompatDataStart.  Growth extends the data region contiguously
// from the current end into the arena (old journal region + new space),
// rebuilds the allocator pool at the top of the arena abutting the new
// journal, and relocates the journal to the new tail.  The old pool
// region becomes dead space (never repurposed: it lies below D).
//
// Mode I (inode-map extension): the inode PYRAMID relocates freely
// (nothing references into it -- a rebuilt, bigger pyramid at a new
// location is a pure superblock pointer flip), but the inode TABLE is
// absolutely addressed by formula: region 1 stays put, and the new
// inodes live in a SECOND table region in the arena
// (inode_table_offset2, gated by FeatureIncompatITable2 -- the
// two-arm InodeLocation of Phase 0 maps inos beyond region 1's
// capacity there, so existing inodes keep their addresses and NFS
// generation-based handles stay valid).  New table slots MUST be
// zeroed: the magic pre-check (the generic/467 phantom-iget fix)
// reads whatever is on the grown blocks, and stale bytes with a
// plausible magic are phantom inodes.  Mode I needs free space on the
// device -- the arena hosts the new table and pyramid; there is no
// room on a same-size volume.
package briefs

import "fmt"

// ResizeLayout is the computed target of a grow resize: everything the
// caller needs to build the new structures and flip the superblock.
type ResizeLayout struct {
	// OldTotalBlocks / NewTotalBlocks: the volume size before and after.
	OldTotalBlocks uint64
	NewTotalBlocks uint64

	// DataRegionStart is the (unchanged) absolute block of rel 0,
	// carried explicitly into the flipped superblock.
	DataRegionStart uint64

	// OldDataBlocks / NewDataBlocks: data region size before and after.
	OldDataBlocks uint64
	NewDataBlocks uint64

	// NewFreeDataBlocks: the flipped sb's free count (old free +
	// extension size).
	NewFreeDataBlocks uint64

	// ExtensionStart / ExtensionEnd: the absolute block range appended
	// to the data region (all free).  The caller must zero nothing here
	// (data blocks are written by file data, not the tool), but the new
	// allocator's L2 must carry the old allocation bits and mark the
	// extension free.
	ExtensionStart uint64
	ExtensionEnd   uint64

	// NewPoolStart / NewPoolBlocks: the rebuilt allocator pool, placed
	// at the top of the arena abutting the new journal.
	NewPoolStart  uint64
	NewPoolBlocks uint64

	// NewJournalStart: the relocated journal (journal_blocks is kept;
	// the tool requires the old window empty, so relocation is only a
	// superblock field change plus zeroed blocks).
	NewJournalStart uint64
	JournalBlocks   uint64

	// NewTrieRootBlock: the allocator pool header block, matching the
	// mkfs convention (trie_root_block is only written into checkpoint
	// records and never consumed by replay, but the image stays
	// conventionally shaped).
	NewTrieRootBlock uint64

	// ResizeSeq: the bumped completed-resize counter.
	ResizeSeq uint64

	// Mode I (inode-map extension).  Zero when not requested.
	//
	// OldInodeCount / NewInodeCount: the inode capacity before and
	// after (the inode pyramid's block_count; region 1's capacity is
	// derived as (EATOffset - InodeTableOffset) * inodes_per_block).
	OldInodeCount uint64
	NewInodeCount uint64

	// Region1Inodes: the capacity of the first table region; inos
	// beyond it map to the second.
	Region1Inodes uint64

	// NewInodePyramidStart / NewInodePyramidBlocks: the rebuilt inode
	// bitmap pyramid (carried used bits, new capacity) in the arena.
	NewInodePyramidStart  uint64
	NewInodePyramidBlocks uint64

	// NewITable2Start / NewITable2Blocks: the second inode-table
	// region, zeroed by the caller (the 467 phantom-iget rule).
	NewITable2Start  uint64
	NewITable2Blocks uint64

	// NewFreeInodes: the flipped sb's free-inode count (old free +
	// the new capacity minus the old).
	NewFreeInodes uint64
}

// ComputeResizeLayout computes the grow-mode-G-only target (no inode
// extension); see ComputeResizeLayoutInodes for the full form.
func ComputeResizeLayout(sb *SuperblockLayout, newTotalBlocks, journalBlocks uint64) (*ResizeLayout, error) {
	return ComputeResizeLayoutInodes(sb, newTotalBlocks, journalBlocks, 0)
}

// ComputeResizeLayoutInodes computes the resize target for @sb at
// @newTotalBlocks with an inode capacity of @newInodeCount (0 = leave
// the inode map unchanged).  @journalBlocks is kept (64 on every image
// to date).  The pool size depends on the data size, which depends on
// the extension, which depends on the pool size -- a fixed point that
// converges in a handful of passes; the mode-I regions (second table,
// inode pyramid) depend only on the inode target and are fixed inputs
// to it.
//
// Arena layout, from the new tail down: journal | data pool' | inode
// pyramid' | itable2 | data extension.  The pool keeps its mkfs
// position convention (abutting the journal); the I regions sit below
// it; the data extension fills the rest down to the current data end.
func ComputeResizeLayoutInodes(sb *SuperblockLayout, newTotalBlocks, journalBlocks, newInodeCount uint64) (*ResizeLayout, error) {
	if journalBlocks == 0 {
		return nil, fmt.Errorf("journal_blocks must be nonzero")
	}

	D := DataRegionStart(sb)
	oldData := sb.DataBlocks
	dataEnd := D + oldData

	if newTotalBlocks < sb.TotalBlocks {
		return nil, fmt.Errorf("shrinking is not supported (current %d blocks, requested %d)",
			sb.TotalBlocks, newTotalBlocks)
	}
	if newTotalBlocks == sb.TotalBlocks && newInodeCount == 0 {
		return nil, ErrNoResizeNeeded
	}
	// Mode G (data-only grow) on an inode-extended volume is REFUSED:
	// region 2 is absolutely addressed by the two-arm formula and sits
	// in the arena directly above the data end, so the contiguous data
	// extension would swallow the live inode pyramid AND the live
	// second table region while the flipped superblock keeps pointing
	// at them -- the first data allocation into the extension can land
	// on top of live inodes.  Supporting it needs region 2 kept in
	// place with its blocks shielded out of the allocator (or moved,
	// which breaks existing inodes); planned, not built.  Found
	// validating the --no-grow-data path end to end (2026-12-07): the
	// full-grow ladders only ever doubled mode-G volumes, which masked
	// it, and the post-flip verify's sticky-bit gating reported the
	// wrong error for this case.
	if newInodeCount == 0 && sb.InodeTableOffset2 != 0 {
		return nil, fmt.Errorf("cannot grow the data region on an inode-extended (ITABLE2) volume: the second inode-table region is absolutely addressed and lies in the growth path; support is planned, for now re-run with --inodes on a fresh layout or restore from backup")
	}

	newJournalStart := newTotalBlocks - journalBlocks
	if newJournalStart <= dataEnd {
		return nil, fmt.Errorf("target size too small: metadata ends at block %d, journal would start at %d",
			dataEnd, newJournalStart)
	}

	// Mode-I regions: fixed sizes from the inode target.  Region 1's
	// capacity is derived from the front layout (the EAT block follows
	// the table; the EAT is dead metadata whose offset is fixed).
	var region1 uint64
	iTable2Blocks := uint64(0)
	iPyramidBlocks := uint64(0)
	oldInodeCount := uint64(0)
	ipb := sb.BlockSize / sb.InodeSize
	if newInodeCount != 0 {
		region1 = Region1Inodes(sb)
		if newInodeCount <= region1 {
			return nil, fmt.Errorf("target inode count %d fits in region 1 (%d inodes): nothing to extend",
				newInodeCount, region1)
		}
		iTable2Blocks = (newInodeCount - region1 + ipb - 1) / ipb
		iPyramidBlocks = NewAllocBuilder(newInodeCount).NbBlocks()
		oldInodeCount = sb.FreeInodes + usedInodesEstimate(sb)
		// The old capacity must be region 1 exactly: the pyramid and
		// the table were sized together at mkfs, and the two-arm
		// formula's region-1 derivation must match the pyramid the
		// kernel actually allocates from.
		if oldInodeCount != region1 && oldInodeCount != 0 {
			// The estimate disagrees with the derived capacity; the
			// caller (the tool) verifies against the on-disk pyramid
			// header before committing, so this is a cheap sanity net.
			return nil, fmt.Errorf("inode accounting inconsistent: sb suggests %d inodes, region 1 holds %d -- run fsck first",
				oldInodeCount, region1)
		}
		oldInodeCount = region1
	}

	// Fixed point on the pool size: the extension fills the arena
	// between the current data end and the bottom of the mode-I
	// regions; the pool size grows with the data size.
	poolBlocks := uint64(0)
	newData := oldData
	for i := 0; i < 12; i++ {
		iRegions := iPyramidBlocks + iTable2Blocks
		// Strict: equality is the zero-extension shape, legal in
		// mode I (--no-grow-data: the arena hosts exactly the pool
		// and the inode regions); only BELOW is the underflow.
		if newJournalStart < dataEnd+poolBlocks+iRegions {
			return nil, fmt.Errorf("target size too small: the journal, pool, and inode regions leave no room for data (need at least %d blocks)",
				dataEnd+poolBlocks+iRegions+journalBlocks)
		}
		newPoolStart := newJournalStart - poolBlocks
		iRegionsStart := newPoolStart - iRegions
		extension := iRegionsStart - dataEnd
		if extension == 0 && newInodeCount == 0 {
			return nil, fmt.Errorf("target size leaves no room for new data (journal+pool exactly fill the arena)")
		}
		newData = oldData + extension
		// Pool geometry is a pure function of the entry count -- no
		// builder needed (2026-12-06 audit: the loop built a full
		// pyramid per iteration just to ask NbBlocks()).
		newPool := AllocPoolBlocks(newData)
		if newPool == poolBlocks {
			lay := &ResizeLayout{
				OldTotalBlocks:    sb.TotalBlocks,
				NewTotalBlocks:    newTotalBlocks,
				DataRegionStart:   D,
				OldDataBlocks:     oldData,
				NewDataBlocks:     newData,
				NewFreeDataBlocks: sb.FreeDataBlks + extension,
				ExtensionStart:    dataEnd,
				ExtensionEnd:      iRegionsStart,
				NewPoolStart:      newPoolStart,
				NewPoolBlocks:     poolBlocks,
				NewJournalStart:   newJournalStart,
				JournalBlocks:     journalBlocks,
				NewTrieRootBlock:  newPoolStart,
				ResizeSeq:         sb.ResizeSeq + 1,
				OldInodeCount:     oldInodeCount,
				NewInodeCount:     newInodeCount,
				Region1Inodes:     region1,
				NewFreeInodes:     sb.FreeInodes,
			}
			if newInodeCount != 0 {
				lay.NewInodePyramidStart = iRegionsStart
				lay.NewInodePyramidBlocks = iPyramidBlocks
				lay.NewITable2Start = iRegionsStart + iPyramidBlocks
				lay.NewITable2Blocks = iTable2Blocks
				lay.NewFreeInodes = sb.FreeInodes + (newInodeCount - region1)
			}
			return lay, nil
		}
		poolBlocks = newPool
	}
	return nil, fmt.Errorf("pool size did not converge (unexpected)")
}

// usedInodesEstimate is a cheap cross-check of the sb's free-inode
// count against the derived region-1 capacity: mkfs set free_inodes =
// capacity - used, so capacity = free + used implies
// free + (capacity - free) == capacity -- a tautology by
// construction: the sum always equals region 1's capacity whenever
// free <= capacity, so the "inconsistent" branch can only fire on a
// superblock whose FreeInodes exceeds region 1's capacity (a grossly
// corrupt sb).  It CANNOT catch a wrong-but-plausible free count --
// the tool verifies the real numbers against the on-disk pyramid
// header (2026-12-06 audit: the old comment overstated this).
func usedInodesEstimate(sb *SuperblockLayout) uint64 {
	capacity := Region1Inodes(sb)
	if sb.FreeInodes > capacity {
		return 0
	}
	return capacity - sb.FreeInodes
}

// ErrNoResizeNeeded is returned when the target size equals the
// current size: a clean no-op the caller reports and exits 0 on.
var ErrNoResizeNeeded = fmt.Errorf("target size equals current size: nothing to do")

// ResizedSuperblock applies the layout to @sb, producing the flipped
// superblock.  Every new value is set at once by the caller's single
// block-0 write (the plan's phase B); this helper only computes it.
func (lay *ResizeLayout) ResizedSuperblock(sb *SuperblockLayout) *SuperblockLayout {
	nsb := *sb
	nsb.TotalBlocks = lay.NewTotalBlocks
	nsb.DataBlocks = lay.NewDataBlocks
	nsb.FreeDataBlks = lay.NewFreeDataBlocks
	nsb.TrieNodePoolStart = lay.NewPoolStart
	nsb.TrieNodePoolSize = lay.NewPoolBlocks
	nsb.TrieBlocksUsed = lay.NewPoolBlocks
	nsb.TrieRootBlock = lay.NewTrieRootBlock
	nsb.JournalOffset = lay.NewJournalStart
	nsb.JournalLogStart = lay.NewJournalStart
	nsb.JournalLogEnd = lay.NewJournalStart
	// The fresh window's initial checkpoint carries Seq 1 (written by
	// the tool right after the window is zeroed, exactly like mkfs), so
	// the superblock's checkpoint_seq restarts with it -- the old
	// window is dead space, its history abandoned.
	nsb.CheckpointSeq = 1
	nsb.DataRegionStart = lay.DataRegionStart
	nsb.ResizeSeq = lay.ResizeSeq
	nsb.FeatIncompat = sb.FeatIncompat | FeatureIncompatDataStart
	if lay.NewInodeCount != 0 {
		nsb.InodeBMOffset = lay.NewInodePyramidStart
		nsb.InodeBMBlocks = lay.NewInodePyramidBlocks
		nsb.InodeTableOffset2 = lay.NewITable2Start
		nsb.FreeInodes = lay.NewFreeInodes
		nsb.FeatIncompat |= FeatureIncompatITable2
	}
	return &nsb
}

// BuildResizedDataPool builds the new data allocator pool: the old L2
// allocation state carried over (rel 0..OldDataBlocks-1 unchanged),
// the extension range free.  @oldL2 is the old pool's L2 word array
// (from ReadAllocatorBitmap).
func (lay *ResizeLayout) BuildResizedDataPool(oldL2 []uint64) *AllocBuilder {
	b := NewDataAllocBuilder(lay.NewDataBlocks)
	carryAllocatedBits(b, oldL2, lay.OldDataBlocks)
	return b
}

// BuildResizedInodePool builds the new inode bitmap pyramid: the old
// allocation state carried (rel 0..OldInodeCount-1 = ino 1..old
// capacity unchanged), the new capacity free.  @oldL2 is the old
// pyramid's L2 word array.
func (lay *ResizeLayout) BuildResizedInodePool(oldL2 []uint64) *AllocBuilder {
	b := NewAllocBuilder(lay.NewInodeCount)
	carryAllocatedBits(b, oldL2, lay.OldInodeCount)
	return b
}

// carryAllocatedBits carries the old pool's allocation state into the
// (all-free) builder @b up to @limit entries.
//
// CONVENTION: the pyramid's L2 is 1=FREE, 0=ALLOCATED
// (NewAllocBuilder starts all-ones; MarkAllocated clears).  The first
// implementation of this carry marked the SET bits as allocated --
// inverting the volume and marking every old free block busy while
// losing every real allocation; caught by the tool's post-flip
// verification (pool free disagreed with the superblock).  Carry the
// CLEARED bits.
func carryAllocatedBits(b *AllocBuilder, oldL2 []uint64, limit uint64) {
	for w, word := range oldL2 {
		base := uint64(w) * 64
		if base >= limit {
			break
		}
		for bit := uint(0); bit < 64; bit++ {
			rel := base + uint64(bit)
			if rel >= limit {
				break
			}
			if word&(1<<bit) == 0 {
				// 0 = allocated in the old pool.
				b.MarkAllocated(rel)
			}
		}
	}
}
