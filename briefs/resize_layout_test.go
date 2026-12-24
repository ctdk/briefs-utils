package briefs

import (
	"strings"
	"testing"
)

// mkLayout builds a small synthetic pre-resize superblock: the same
// region ordering mkfs produces (front | pool | data | journal@tail),
// with derived (zero) DataRegionStart like every real mkfs image.
func mkResizeSB(totalBlocks, dataBlocks uint64) *SuperblockLayout {
	sb := &SuperblockLayout{
		Magic:        MagicSuperblock,
		MinorVer:     BrieFSMinorVersion,
		TotalBlocks:  totalBlocks,
		DataBlocks:   dataBlocks,
		BlockSize:    4096,
		InodeSize:    512,
		FeatIncompat: FeatureIncompatBtree,
		// front: sb | ibm(1) | itable(2) | eat(1) | pool(4) => data at 8
		InodeBMOffset:     1,
		InodeBMBlocks:     1,
		InodeTableOffset:  2,
		EATOffset:         4,
		TrieNodePoolStart: 5,
		TrieNodePoolSize:  4,
		TrieBlocksUsed:    4,
		TrieRootBlock:     5,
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

func TestComputeResizeLayoutInodes(t *testing.T) {
	// Fixture: region 1 = (EAT 4 - table 2) * 8 = 16 inodes.
	sb := mkResizeSB(10000, 10000-64-9)
	sb.FreeInodes = 16 - 3 // 3 inodes used (root + 2)

	// --inodes 64 with a size grow: region 2 = (64-16)/8 = 6 blocks.
	lay, err := ComputeResizeLayoutInodes(sb, 20000, 64, 64)
	if err != nil {
		t.Fatalf("ComputeResizeLayoutInodes: %v", err)
	}
	if lay.Region1Inodes != 16 {
		t.Fatalf("Region1Inodes = %d, want 16", lay.Region1Inodes)
	}
	if lay.NewITable2Blocks != 6 {
		t.Fatalf("NewITable2Blocks = %d, want 6", lay.NewITable2Blocks)
	}
	// I regions sit between the extension end and the pool start.
	if lay.ExtensionEnd != lay.NewITable2Start-lay.NewInodePyramidBlocks {
		t.Fatalf("I region placement: extension end %d, pyramid start %d",
			lay.ExtensionEnd, lay.NewInodePyramidStart)
	}
	if lay.NewITable2Start+lay.NewITable2Blocks != lay.NewPoolStart {
		t.Fatalf("itable2 %d+%d != pool start %d",
			lay.NewITable2Start, lay.NewITable2Blocks, lay.NewPoolStart)
	}
	// Free inodes: old free + (64 - 16).
	if lay.NewFreeInodes != 13+48 {
		t.Fatalf("NewFreeInodes = %d, want 61", lay.NewFreeInodes)
	}
	// The flip carries the I fields and the ITABLE2 bit.
	nsb := lay.ResizedSuperblock(sb)
	if nsb.InodeTableOffset2 != lay.NewITable2Start {
		t.Fatalf("InodeTableOffset2 = %d", nsb.InodeTableOffset2)
	}
	if nsb.InodeBMOffset != lay.NewInodePyramidStart {
		t.Fatalf("InodeBMOffset = %d", nsb.InodeBMOffset)
	}
	if nsb.FreeInodes != 61 {
		t.Fatalf("FreeInodes = %d", nsb.FreeInodes)
	}
	if nsb.FeatIncompat&FeatureIncompatITable2 == 0 {
		t.Fatal("ITABLE2 bit not set")
	}
	if err := nsb.ValidateResizeFields(); err != nil {
		t.Fatalf("flipped sb failed validation: %v", err)
	}
}

func TestComputeResizeLayoutInodesNoGrowth(t *testing.T) {
	sb := mkResizeSB(10000, 10000-64-9)
	sb.FreeInodes = 13
	// --no-grow-data semantics: the arena is exactly the I regions
	// plus the relocated data pool's blocks (the pool abuts the new
	// journal, so it moves even when the data does not grow).
	iTable2 := uint64(6)
	iPyramid := NewAllocBuilder(64).NbBlocks()
	pool := NewDataAllocBuilder(sb.DataBlocks).NbBlocks()
	target := sb.TotalBlocks + iTable2 + iPyramid + pool
	lay, err := ComputeResizeLayoutInodes(sb, target, 64, 64)
	if err != nil {
		t.Fatalf("minimal-I layout: %v", err)
	}
	if lay.NewDataBlocks != lay.OldDataBlocks {
		t.Fatalf("data grew in --no-grow-data mode: %d -> %d",
			lay.OldDataBlocks, lay.NewDataBlocks)
	}
	if lay.ExtensionEnd != lay.ExtensionStart {
		t.Fatalf("extension should be empty")
	}
}

func TestComputeResizeLayoutInodesRefusals(t *testing.T) {
	sb := mkResizeSB(10000, 10000-64-9)
	sb.FreeInodes = 13
	// Target within region 1: nothing to extend.
	if _, err := ComputeResizeLayoutInodes(sb, 20000, 64, 16); err == nil {
		t.Fatal("expected refusal when target fits region 1")
	}
	// Same size, inodes requested, no room at all.
	if _, err := ComputeResizeLayoutInodes(sb, 10000, 64, 64); err == nil {
		t.Fatal("expected no-room refusal at same size")
	}
}

func TestBuildResizedInodePoolCarries(t *testing.T) {
	sb := mkResizeSB(10000, 10000-64-9)
	sb.FreeInodes = 13 // 3 used
	lay, err := ComputeResizeLayoutInodes(sb, 20000, 64, 64)
	if err != nil {
		t.Fatalf("ComputeResizeLayoutInodes: %v", err)
	}
	// Old pyramid: inos 1..3 allocated (rel 0..2), rest free.
	// Convention: 1 = free, 0 = allocated.
	oldL2 := make([]uint64, (16+63)/64)
	for i := range oldL2 {
		oldL2[i] = ^uint64(0)
	}
	oldL2[0] &^= 0x7 // clear bits 0..2: allocated

	b := lay.BuildResizedInodePool(oldL2)
	if b.BlockCount != 64 {
		t.Fatalf("BlockCount = %d, want 64", b.BlockCount)
	}
	for rel := uint64(0); rel < 3; rel++ {
		if !b.IsAllocated(rel) {
			t.Fatalf("rel %d lost its allocation", rel)
		}
	}
	for rel := uint64(3); rel < 64; rel++ {
		if b.IsAllocated(rel) {
			t.Fatalf("rel %d must be free", rel)
		}
	}
	if b.FreeCount != 61 {
		t.Fatalf("FreeCount = %d, want 61", b.FreeCount)
	}
}

func TestComputeResizeLayoutRefusesGrowOnITable2(t *testing.T) {
	// A mode-G (data-only) grow of an inode-extended volume must be
	// refused: region 2 is absolutely addressed and sits in the arena
	// directly above the data end, so the contiguous extension would
	// swallow the live pyramid and the live second table region while
	// the flipped superblock keeps pointing at them (2026-12-07).
	sb := mkResizeSB(10000, 10000-64-(5+4))
	sb.InodeTableOffset2 = 9000
	sb.FeatIncompat = FeatureIncompatBtree | FeatureIncompatDataStart | FeatureIncompatITable2
	_, err := ComputeResizeLayout(sb, 20000, 64)
	if err == nil {
		t.Fatal("mode-G grow of an ITABLE2 volume must be refused")
	}
	if !strings.Contains(err.Error(), "absolutely addressed") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestComputeResizeLayoutInodesStillWorksOnFreshImage(t *testing.T) {
	// The refusal must not fence the original mode-I path: no ITABLE2
	// bit on the source image, a mode-I target computes normally.
	sb := mkResizeSB(10000, 10000-64-(5+4))
	lay, err := ComputeResizeLayoutInodes(sb, 20000, 64, 64*8*4)
	if err != nil {
		t.Fatalf("mode-I on a fresh image must work: %v", err)
	}
	if lay.NewITable2Blocks == 0 || lay.NewInodePyramidBlocks == 0 {
		t.Errorf("expected nonzero mode-I regions, got itable2=%d pyramid=%d",
			lay.NewITable2Blocks, lay.NewInodePyramidBlocks)
	}
}
