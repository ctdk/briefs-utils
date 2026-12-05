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
	NewDataBlocks  uint64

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
	NewPoolStart uint64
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
}

// ComputeResizeLayout computes the grow-mode target for @sb resized to
// @newTotalBlocks (in blocks, must be block-aligned caller-side).
// @journalBlocks is kept as the journal's size (64 on every image to
// date).  The pool size depends on the data size, which depends on the
// extension, which depends on the pool size -- a fixed point that
// converges in a handful of passes (the pool grows by a few blocks when
// the data grows by the arena's size).
func ComputeResizeLayout(sb *SuperblockLayout, newTotalBlocks, journalBlocks uint64) (*ResizeLayout, error) {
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
	if newTotalBlocks == sb.TotalBlocks {
		return nil, ErrNoResizeNeeded
	}

	newJournalStart := newTotalBlocks - journalBlocks
	if newJournalStart <= dataEnd {
		return nil, fmt.Errorf("target size too small: metadata ends at block %d, journal would start at %d",
			dataEnd, newJournalStart)
	}

	// Fixed point on the pool size: the extension fills the arena
	// between the current data end and the new pool's start; the pool
	// size grows with the data size.  Start with the pool occupying
	// nothing and iterate.
	poolBlocks := uint64(0)
	newData := oldData
	for i := 0; i < 8; i++ {
		if newJournalStart <= dataEnd+poolBlocks {
			return nil, fmt.Errorf("target size too small: the journal and pool leave no room for data (need at least %d blocks)",
				dataEnd+poolBlocks+64+1)
		}
		newPoolStart := newJournalStart - poolBlocks
		extension := newPoolStart - dataEnd
		if extension == 0 {
			return nil, fmt.Errorf("target size leaves no room for new data (journal+pool exactly fill the arena)")
		}
		// The extension must be at least one data block; the pool
		// above.  Recompute the pool for the new data size.
		newData = oldData + extension
		b := NewDataAllocBuilder(newData)
		newPool := b.NbBlocks()
		if newPool == poolBlocks {
			// Converged: the pool size no longer changes the
			// extension.
			return &ResizeLayout{
				OldTotalBlocks:    sb.TotalBlocks,
				NewTotalBlocks:    newTotalBlocks,
				DataRegionStart:   D,
				OldDataBlocks:     oldData,
				NewDataBlocks:     newData,
				NewFreeDataBlocks: sb.FreeDataBlks + extension,
				ExtensionStart:    dataEnd,
				ExtensionEnd:      newPoolStart,
				NewPoolStart:      newPoolStart,
				NewPoolBlocks:     poolBlocks,
				NewJournalStart:   newJournalStart,
				JournalBlocks:     journalBlocks,
				NewTrieRootBlock:  newPoolStart,
				ResizeSeq:         sb.ResizeSeq + 1,
			}, nil
		}
		poolBlocks = newPool
	}
	return nil, fmt.Errorf("pool size did not converge (unexpected)")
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
	nsb.DataRegionStart = lay.DataRegionStart
	nsb.ResizeSeq = lay.ResizeSeq
	nsb.FeatIncompat = sb.FeatIncompat | FeatureIncompatDataStart
	return &nsb
}

// BuildResizedDataPool builds the new data allocator pool: the old L2
// allocation state carried over (rel 0..OldDataBlocks-1 unchanged),
// the extension range free.  @oldL2 is the old pool's L2 word array
// (from ReadAllocatorBitmap).
//
// CONVENTION: the pyramid's L2 is 1=FREE, 0=ALLOCATED (NewAllocBuilder
// starts all-ones; MarkAllocated clears).  The first implementation of
// this carry marked the SET bits as allocated -- inverting the volume
// and marking every old free block busy while losing every real
// allocation; caught by the tool's post-flip verification (pool free
// disagreed with the superblock).  Carry the CLEARED bits.
func (lay *ResizeLayout) BuildResizedDataPool(oldL2 []uint64) *AllocBuilder {
	b := NewDataAllocBuilder(lay.NewDataBlocks)
	for w, word := range oldL2 {
		base := uint64(w) * 64
		if base >= lay.OldDataBlocks {
			break
		}
		for bit := uint(0); bit < 64; bit++ {
			rel := base + uint64(bit)
			if rel >= lay.OldDataBlocks {
				break
			}
			if word&(1<<bit) == 0 {
				// 0 = allocated in the old pool.
				b.MarkAllocated(rel)
			}
		}
	}
	return b
}
