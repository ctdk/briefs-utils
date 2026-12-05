package briefs

import (
	"testing"
)

// mkLayout builds a small synthetic pre-resize superblock: the same
// region ordering mkfs produces (front | pool | data | journal@tail),
// with derived (zero) DataRegionStart like every real mkfs image.
func mkResizeSB(totalBlocks, dataBlocks uint64) *SuperblockLayout {
	sb := &SuperblockLayout{
		Magic:       MagicSuperblock,
		MinorVer:    BrieFSMinorVersion,
		TotalBlocks: totalBlocks,
		DataBlocks:  dataBlocks,
		BlockSize:   4096,
		InodeSize:   512,
		FeatIncompat: FeatureIncompatBtree,
		// front: sb | ibm(1) | itable(2) | eat(1) | pool(4) => data at 8
		InodeBMOffset:    1,
		InodeBMBlocks:   1,
		InodeTableOffset: 2,
		EATOffset:        4,
		TrieNodePoolStart: 5,
		TrieNodePoolSize:  4,
		TrieBlocksUsed:   4,
		TrieRootBlock:    5,
	}
	sb.JournalOffset = totalBlocks - 64
	sb.JournalBlocks = 64
	sb.JournalLogStart = sb.JournalOffset
	sb.JournalLogEnd = sb.JournalOffset
	sb.FreeDataBlks = dataBlocks
	return sb
}

func TestComputeResizeLayoutBasics(t *testing.T) {
	sb := mkResizeSB(10000, 10000-64-(5+4)) // data ends exactly at the journal
	lay, err := ComputeResizeLayout(sb, 20000, 64)
	if err != nil {
		t.Fatalf("ComputeResizeLayout: %v", err)
	}

	// The data region start is the derived one (pool start + pool size).
	if lay.DataRegionStart != 5+4 {
		t.Fatalf("DataRegionStart = %d, want 9", lay.DataRegionStart)
	}
	// The extension starts exactly at the old data end = old journal start.
	if lay.ExtensionStart != sb.JournalOffset {
		t.Fatalf("ExtensionStart = %d, want old journal start %d",
			lay.ExtensionStart, sb.JournalOffset)
	}
	// The new journal sits at the new tail.
	if lay.NewJournalStart != 20000-64 {
		t.Fatalf("NewJournalStart = %d, want %d", lay.NewJournalStart, 20000-64)
	}
	// The new pool abuts the new journal.
	if lay.NewPoolStart+lay.NewPoolBlocks != lay.NewJournalStart {
		t.Fatalf("pool %d+%d != journal start %d",
			lay.NewPoolStart, lay.NewPoolBlocks, lay.NewJournalStart)
	}
	// The extension fills exactly up to the new pool.
	if lay.ExtensionEnd != lay.NewPoolStart {
		t.Fatalf("ExtensionEnd = %d, want new pool start %d",
			lay.ExtensionEnd, lay.NewPoolStart)
	}
	// New data = old + extension; new free = old free + extension.
	ext := lay.ExtensionEnd - lay.ExtensionStart
	if lay.NewDataBlocks != lay.OldDataBlocks+ext {
		t.Fatalf("NewDataBlocks = %d, want %d", lay.NewDataBlocks, lay.OldDataBlocks+ext)
	}
	if lay.NewFreeDataBlocks != sb.FreeDataBlks+ext {
		t.Fatalf("NewFreeDataBlocks = %d, want %d", lay.NewFreeDataBlocks, sb.FreeDataBlks+ext)
	}
}

func TestComputeResizeLayoutRefusesShrink(t *testing.T) {
	sb := mkResizeSB(10000, 10000-64-9)
	if _, err := ComputeResizeLayout(sb, 9999, 64); err == nil {
		t.Fatal("expected shrink refusal")
	}
}

func TestComputeResizeLayoutSameSizeIsNoOp(t *testing.T) {
	sb := mkResizeSB(10000, 10000-64-9)
	if _, err := ComputeResizeLayout(sb, 10000, 64); err != ErrNoResizeNeeded {
		t.Fatalf("expected ErrNoResizeNeeded, got %v", err)
	}
}

func TestComputeResizeLayoutTooSmall(t *testing.T) {
	sb := mkResizeSB(10000, 10000-64-9)
	// 10064: the old journal region is exactly the arena; the pool the
	// larger bitmap needs eats part of it and the rest becomes data --
	// this is a VALID resize (the old journal blocks get repurposed),
	// not a refusal.  Exercise it as a positive case.
	if _, err := ComputeResizeLayout(sb, 10064, 64); err != nil {
		t.Fatalf("old-journal-as-arena resize should succeed: %v", err)
	}
	// 10001: one block of arena beyond the old journal -- the pool the
	// bitmap needs cannot fit, the extension underflowed before the
	// guard was added.
	if _, err := ComputeResizeLayout(sb, 10001, 64); err == nil {
		t.Fatal("expected too-small refusal when the pool cannot fit")
	}
}

func TestResizedSuperblockFlip(t *testing.T) {
	sb := mkResizeSB(10000, 10000-64-9)
	lay, err := ComputeResizeLayout(sb, 30000, 64)
	if err != nil {
		t.Fatalf("ComputeResizeLayout: %v", err)
	}
	nsb := lay.ResizedSuperblock(sb)

	if nsb.TotalBlocks != 30000 {
		t.Fatalf("TotalBlocks = %d", nsb.TotalBlocks)
	}
	if nsb.DataRegionStart != lay.DataRegionStart {
		t.Fatalf("explicit DataRegionStart = %d, want %d",
			nsb.DataRegionStart, lay.DataRegionStart)
	}
	if nsb.FeatIncompat&FeatureIncompatDataStart == 0 {
		t.Fatal("DATA_START bit not set")
	}
	if nsb.JournalOffset != lay.NewJournalStart || nsb.JournalLogStart != lay.NewJournalStart {
		t.Fatalf("journal fields = %d/%d/%d", nsb.JournalOffset, nsb.JournalLogStart, nsb.JournalLogEnd)
	}
	if nsb.JournalLogEnd != nsb.JournalLogStart {
		t.Fatal("flipped journal window must be empty")
	}
	if nsb.ResizeSeq != sb.ResizeSeq+1 {
		t.Fatalf("ResizeSeq = %d", nsb.ResizeSeq)
	}
	// The flipped sb must pass its own gate: bit + field together.
	if err := nsb.ValidateResizeFields(); err != nil {
		t.Fatalf("flipped sb failed validation: %v", err)
	}
	// The data region mapping is preserved: every rel maps to the same
	// absolute block before and after.
	if DataRegionStart(nsb) != DataRegionStart(sb) {
		t.Fatalf("data mapping moved: %d -> %d", DataRegionStart(sb), DataRegionStart(nsb))
	}
}

func TestBuildResizedDataPoolCarriesBits(t *testing.T) {
	sb := mkResizeSB(10000, 10000-64-9)
	lay, err := ComputeResizeLayout(sb, 20000, 64)
	if err != nil {
		t.Fatalf("ComputeResizeLayout: %v", err)
	}

	// Old pool: rel 0 reserved (sentinel), rel 1..4 allocated, the rest free.
	// L2 convention: 1 = FREE, 0 = ALLOCATED.
	oldL2 := make([]uint64, (lay.OldDataBlocks+63)/64)
	for i := range oldL2 {
		oldL2[i] = ^uint64(0)
	}
	oldL2[0] &^= 0x1f // clear bits 0..4: allocated
	b := lay.BuildResizedDataPool(oldL2)

	if b.BlockCount != lay.NewDataBlocks {
		t.Fatalf("BlockCount = %d, want %d", b.BlockCount, lay.NewDataBlocks)
	}
	// Carried bits.
	for rel := uint64(0); rel < 5; rel++ {
		if !b.IsAllocated(rel) {
			t.Fatalf("rel %d lost its allocation bit", rel)
		}
	}
	// The extension is free.
	for rel := lay.OldDataBlocks; rel < lay.NewDataBlocks; rel++ {
		if b.IsAllocated(rel) {
			t.Fatalf("extension rel %d must be free", rel)
		}
	}
	// The old L2's tail words beyond OldDataBlocks are all-ones in a
	// real pool only up to the region end; the builder ignores them.
	// Free count: old free (old-5) + extension.
	ext := lay.NewDataBlocks - lay.OldDataBlocks
	if b.FreeCount != lay.OldDataBlocks-5+ext {
		t.Fatalf("FreeCount = %d, want %d", b.FreeCount, lay.OldDataBlocks-5+ext)
	}
}
