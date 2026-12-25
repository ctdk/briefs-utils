// resize.briefs grows a BrieFS volume offline
// (briefs-notes/resize-tool-plan.md, Phase 1, grow mode G).
//
// The algorithm is two-phase and crash-atomic at the superblock flip:
//
//	Phase A -- build the new structures in the arena.  A crash
//	anywhere in phase A leaves the old filesystem fully valid, but
//	NOT because the writes are invisible to the old total_blocks
//	bound (the 2026-12-06 audit caught this header claiming that):
//	on a small grow the arena's bottom (the new journal region)
//	lands INSIDE the old journal window, which the old bound covers.
//	The actual protection is the empty-journal precheck
//	(log_start == log_end, enforced before phase A runs): with the
//	window empty, no pre-flip consumer reads the old journal's
//	content (replay walks nothing, and the next checkpoint
//	overwrites the block), so overwriting it is harmless.  Every
//	write outside that window is genuinely beyond the old bound.
//	  A1. zero the new journal region at the new tail
//	  A2. build the new allocator pool there (carry the old allocation
//	      bits, extend with free, recompute L0/L1 and counts)
//	  A2b. mode I: build the new inode pyramid (carry used bits) and
//	      zero the second inode-table region (the 467 phantom-iget
//	      rule: new slots must read as no-magic)
//	  A3. fsync the device -- the arena must be durable before the
//	      superblock names it
//
//	Phase B -- THE FLIP: one 4K block-0 write carrying every new value
//	at once (sizes, counts, journal offsets, the new pool pointers, the
//	explicit data_region_start + DATA_START bit, and mode I: the new
//	inode pyramid pointer, inode_table_offset2 + the ITABLE2 bit, the
//	free-inode count, resize_seq++).
//
// Shrinking is refused (data compaction).  The tool never repairs; it
// refuses a dirty image and points at fsck.
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/ctdk/briefs-utils/briefs"
	"github.com/ctdk/briefs-utils/device"
	"github.com/ctdk/briefs-utils/manpage"
	"github.com/urfave/cli/v3"
)

func main() {
	cmd := &cli.Command{
		Name:      "resize.briefs",
		Usage:     "grow a BrieFS volume offline (see manpage for the crash-atomicity contract)",
		Version:   briefs.VersionStr,
		UsageText: "resize.briefs [global options] DEVICE",
		Description: "Grow a BrieFS volume offline.  The tool relocates the " +
			"journal to the new tail, rebuilds the allocator pool in the freed " +
			"space, and appends the old journal region plus the new space to " +
			"the data region -- the data region start never moves.  With " +
			"--inodes it also extends the inode map: the inode bitmap " +
			"pyramid is rebuilt with the new capacity and the inodes beyond " +
			"region 1 land in a second, zeroed table region " +
			"(inode_table_offset2, the ITABLE2 incompat bit) so existing " +
			"inodes keep their addresses.  The resize is crash-atomic at the " +
			"superblock flip: an interruption before the flip leaves the " +
			"old layout fully valid; after it the new layout is durable.  " +
			"Shrinking is not supported, and a data-only grow of an " +
			"inode-extended volume is refused (region 2 of the inode table " +
			"is absolutely addressed and lies in the growth path; re-run " +
			"with --inodes on a fresh layout instead).",
		Before: func(ctx context.Context, c *cli.Command) (context.Context, error) {
			if c.Bool("generate-man-page") {
				return ctx, nil
			}
			if c.Args().Len() != 1 {
				return ctx, fmt.Errorf("missing required argument: DEVICE")
			}
			return ctx, nil
		},
		Flags: []cli.Flag{
			&cli.Uint64Flag{
				Name:  "size",
				Usage: "target volume size in bytes (default: the device/file size; rounded down to the block size)",
			},
			&cli.Uint64Flag{
				Name:  "inodes",
				Usage: "grow the inode capacity to N total inodes (mode I; requires free space on the device)",
			},
			&cli.Uint64Flag{
				Name:  "inode-ratio",
				Usage: "grow the inode capacity to one inode per N blocks of the target size (mode I)",
			},
			&cli.BoolFlag{
				Name:  "no-grow-data",
				Usage: "with --inodes: grow only the inode map (the target size is the minimum that hosts the new regions)",
			},
			&cli.BoolFlag{
				Name:  "dry-run",
				Usage: "print the layout diff, touch nothing",
			},
			&cli.BoolFlag{
				Name:    "force",
				Aliases: []string{"y"},
				Usage:   "skip the confirmation prompt",
			},
			&cli.BoolFlag{
				Name:  "stats",
				Usage: "print verbose block accounting",
			},
			&cli.BoolFlag{
				Name:   "generate-man-page",
				Hidden: true,
				Usage:  "write the section-8 man page to man/man8/resize.briefs.8 and exit",
			},
		},
		Action: run,
	}
	if err := cmd.Run(context.Background(), os.Args); err != nil {
		fmt.Fprintf(os.Stderr, "resize.briefs: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, cmd *cli.Command) error {
	if cmd.Bool("generate-man-page") {
		wrote, err := manpage.Generate(cmd, "man/man8")
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "wrote %s\n", wrote)
		return nil
	}
	if cmd.Args().Len() != 1 {
		return fmt.Errorf("exactly one DEVICE argument required")
	}
	devPath := cmd.Args().Get(0)
	dryRun := cmd.Bool("dry-run")
	force := cmd.Bool("force")

	f, err := openUnexclusively(devPath)
	if err != nil {
		return err
	}
	defer f.Close()

	sb, err := briefs.ReadSuperblock(f, 4096)
	if err != nil {
		return fmt.Errorf("%s: %w", devPath, err)
	}

	if sb.JournalLogStart != sb.JournalLogEnd {
		return fmt.Errorf("journal is not empty (log_start=%d log_end=%d): mount the filesystem clean, unmount it, and retry",
			sb.JournalLogStart, sb.JournalLogEnd)
	}

	if err := preflight(f, sb); err != nil {
		return err
	}

	// Resolve the mode-I target first (it can change the size target).
	newInodes, err := inodeTarget(cmd, sb)
	if err != nil {
		return err
	}

	var newTotalBlocks uint64
	if cmd.Bool("no-grow-data") {
		// Minimal mode-I target: the arena hosts exactly the relocated
		// pool plus the inode regions and the data region does not
		// grow.  Two bugs fixed here (2026-12-06 audit): (1) the target
		// used to default to the WHOLE DEVICE and was only RAISED to
		// the minimum, so on a larger device the data region grew
		// anyway and a user-supplied --size was silently ignored -- now
		// the minimum IS the target and --size is refused as a
		// contradiction; (2) with no mode-I target the region-2 block
		// count underflowed (newInodes=0 -> ~2^60) and the giant
		// makescale panicked the tool.  The minimum is computed from
		// the ACTUAL data end (dataRegionStart + DataBlocks), so a
		// previously-resized volume's dead space is not counted twice.
		if newInodes == 0 {
			return fmt.Errorf("--no-grow-data needs --inodes or --inode-ratio (it grows only the inode map)")
		}
		if cmd.Uint64("size") != 0 {
			return fmt.Errorf("--size with --no-grow-data is a contradiction: the target is the minimum that hosts the inode regions (drop one)")
		}
		region1 := briefs.Region1Inodes(sb)
		if newInodes <= region1 {
			return fmt.Errorf("target inode count %d fits in region 1 (%d inodes): nothing to extend",
				newInodes, region1)
		}
		ipb := sb.BlockSize / sb.InodeSize
		pool := briefs.AllocPoolBlocks(sb.DataBlocks)
		iTable2 := (newInodes - region1 + ipb - 1) / ipb
		iPyramid := briefs.AllocPoolBlocks(newInodes)
		dataEnd := briefs.DataRegionStart(sb) + sb.DataBlocks
		minBlocks := dataEnd + pool + iPyramid + iTable2 + sb.JournalBlocks
		if minBlocks < sb.TotalBlocks {
			// Existing space above the data end already fits the new
			// regions (dead arena from a previous resize); do not grow.
			minBlocks = sb.TotalBlocks
		}
		newTotalBlocks = minBlocks
		if err := checkTargetFits(devPath, newTotalBlocks, sb); err != nil {
			return err
		}
	} else {
		newTotalBlocks, err = targetBlocks(devPath, cmd.Uint64("size"), sb)
		if err != nil {
			return err
		}
	}
	if newTotalBlocks == sb.TotalBlocks && newInodes == 0 {
		fmt.Printf("%s: already %d blocks; nothing to do\n", devPath, sb.TotalBlocks)
		return nil
	}

	lay, err := briefs.ComputeResizeLayoutInodes(sb, newTotalBlocks, sb.JournalBlocks, newInodes)
	if err == briefs.ErrNoResizeNeeded {
		fmt.Printf("%s: already %d blocks; nothing to do\n", devPath, sb.TotalBlocks)
		return nil
	}
	if err != nil {
		return err
	}

	printLayout(sb, lay, cmd.Bool("stats"))
	if dryRun {
		fmt.Println("dry run: no changes written")
		return nil
	}
	if !force && !confirm() {
		fmt.Println("aborted")
		return nil
	}

	nsb := lay.ResizedSuperblock(sb)
	if err := nsb.ValidateResizeFields(); err != nil {
		return fmt.Errorf("internal error: computed superblock failed its own gate: %w", err)
	}

	// Phase A: the arena (the header above documents why overwriting the
	// old journal window is safe after the empty-journal precheck).
	if err := zeroRange(f, lay.NewJournalStart, lay.JournalBlocks); err != nil {
		return fmt.Errorf("zero new journal: %w", err)
	}
	// Initialize the relocated journal window to the mkfs-initial state:
	// a fresh checkpoint block in the window's tail.  Zeroes alone break
	// the invariant every legitimate image keeps -- at least one valid
	// magic in the window -- so a NEVER-MOUNTED resized volume failed
	// fsck's journal check and walk with bad magic (found validating the
	// --no-grow-data path end to end: the full-grow ladders always
	// mounted before fscking, which masked it).  Mirrors mkfs's initial
	// checkpoint exactly; the flipped superblock's checkpoint_seq is
	// reset to 1 to match (the old window, like the old pool, is dead
	// space now).
	{
		journalBuf := make([]byte, 4096)
		cp := &briefs.Checkpoint{
			Seq:            1,
			RecordCount:    1,
			LogSequenceEnd: lay.NewJournalStart,
			TrieRootNode:   0,
			FreeDataCount:  lay.NewFreeDataBlocks,
			FreeInodeCount: lay.NewFreeInodes,
		}
		if err := briefs.WriteCheckpointBlock(journalBuf, 0, cp); err != nil {
			return fmt.Errorf("build initial checkpoint: %w", err)
		}
		checkpointBlock := lay.NewJournalStart + lay.JournalBlocks - 1
		if _, err := f.WriteAt(journalBuf, int64(checkpointBlock*4096)); err != nil {
			return fmt.Errorf("write initial checkpoint at block %d: %w", checkpointBlock, err)
		}
	}
	oldL2, _, err := readOldDataPool(f, sb)
	if err != nil {
		return err
	}
	// BlockCount and FreeCount agreement with the superblock was
	// verified by preflight (and its FreeCount extension) before any
	// phase-A write; re-checking here duplicated it (2026-12-06
	// audit D4).
	pool := lay.BuildResizedDataPool(oldL2)
	blocks := pool.WriteBlocks()
	for i, blk := range blocks {
		if _, err := f.WriteAt(blk, int64((lay.NewPoolStart+uint64(i))*4096)); err != nil {
			return fmt.Errorf("write pool block %d: %w", lay.NewPoolStart+uint64(i), err)
		}
	}
	// Mode I: build the new inode pyramid (carry used bits) and zero
	// the second table region -- new slots must read as no-magic
	// (the 467 phantom-iget rule) on a grown device's stale blocks.
	var inodePool *briefs.AllocBuilder
	if lay.NewInodeCount != 0 {
		oldInodeL2, inodeHdr, err := readInodePyramid(f, sb)
		if err != nil {
			return err
		}
		if inodeHdr.BlockCount != lay.OldInodeCount {
			return fmt.Errorf("inode pyramid tracks %d inodes but region 1 holds %d: run fsck first",
				inodeHdr.BlockCount, lay.OldInodeCount)
		}
		if inodeHdr.FreeCount != sb.FreeInodes {
			return fmt.Errorf("inode pyramid free %d but superblock says %d: run fsck first",
				inodeHdr.FreeCount, sb.FreeInodes)
		}
		inodePool = lay.BuildResizedInodePool(oldInodeL2)
		for i, blk := range inodePool.WriteBlocks() {
			if _, err := f.WriteAt(blk, int64((lay.NewInodePyramidStart+uint64(i))*4096)); err != nil {
				return fmt.Errorf("write inode pyramid block %d: %w", lay.NewInodePyramidStart+uint64(i), err)
			}
		}
		if err := zeroRange(f, lay.NewITable2Start, lay.NewITable2Blocks); err != nil {
			return fmt.Errorf("zero inode table region 2: %w", err)
		}
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("fsync arena: %w", err)
	}

	// Pre-flip read-back: the pool must round-trip through the disk
	// exactly as built (this is the check that caught the first
	// implementation's inverted bit carry before the flip could name
	// it -- better to refuse here than to flip onto a bad pool).
	{
		_, _, l2, hdr, err := briefs.ReadAllocatorBitmap(f, lay.NewPoolStart, sb.BlockSize)
		if err != nil {
			return fmt.Errorf("re-read new pool: %w", err)
		}
		if hdr.BlockCount != lay.NewDataBlocks {
			return fmt.Errorf("re-read pool tracks %d blocks, want %d",
				hdr.BlockCount, lay.NewDataBlocks)
		}
		if hdr.FreeCount != pool.FreeCount {
			return fmt.Errorf("re-read pool free count %d, built %d: arena not durable",
				hdr.FreeCount, pool.FreeCount)
		}
		old := pool.L2
		for i := range l2 {
			if l2[i] != old[i] {
				return fmt.Errorf("re-read pool L2 word %d differs from the built pool: arena not durable", i)
			}
		}
	}

	// Phase B: the flip -- one 4K block-0 write.
	if err := writeSuperblock(f, nsb); err != nil {
		return fmt.Errorf("flip superblock: %w", err)
	}

	// Verification pass: re-read and re-validate everything the flip names.
	if err := verify(f, nsb, lay, pool); err != nil {
		return fmt.Errorf("POST-FLIP VERIFICATION FAILED: %w\nthe filesystem may be inconsistent; run fsck.briefs immediately", err)
	}

	fmt.Printf("resized: %d -> %d blocks (data %d -> %d, free %d -> %d)\n",
		lay.OldTotalBlocks, lay.NewTotalBlocks,
		lay.OldDataBlocks, lay.NewDataBlocks,
		sb.FreeDataBlks, lay.NewFreeDataBlocks)
	fmt.Printf("journal relocated to block %d; allocator pool rebuilt at block %d (%d blocks)\n",
		lay.NewJournalStart, lay.NewPoolStart, lay.NewPoolBlocks)
	fmt.Println("recommended: fsck.briefs " + devPath)
	return nil
}

// openUnexclusively opens the target for read-write, refusing a
// mounted filesystem: the shared device package resolves loop
// backing files and compares device numbers (better than a bare
// /proc/mounts string match), and O_EXCL on a block device fails
// with EBUSY when the kernel holds it (the resize2fs guard).
func openUnexclusively(devPath string) (*os.File, error) {
	if err := device.CheckMounted(devPath); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(devPath, os.O_RDWR|os.O_EXCL, 0)
	if err != nil {
		// Regular files legitimately reject O_EXCL; retry without it
		// (the mount scan already cleared it).
		f, err = os.OpenFile(devPath, os.O_RDWR, 0)
		if err != nil {
			return nil, err
		}
	}
	return f, nil
}

// preflight refuses a dirty/suspicious image: the allocator pool must
// match the superblock (the tool never repairs), and both pyramids'
// magic must be intact.
func preflight(f *os.File, sb *briefs.SuperblockLayout) error {
	if _, hdr, err := readOldDataPool(f, sb); err != nil {
		return fmt.Errorf("data allocator: %w", err)
	} else if hdr.BlockCount != sb.DataBlocks {
		return fmt.Errorf("allocator tracks %d blocks but superblock says %d: run fsck first",
			hdr.BlockCount, sb.DataBlocks)
	} else if hdr.FreeCount != sb.FreeDataBlks {
		// Check the free count BEFORE the flip too (the 2026-12-06
		// audit: it was only verified post-flip, so a dirty image's
		// inconsistency surfaced after block 0 was already rewritten).
		// The rebuilt pool carries the old allocation bits, so the
		// flipped superblock's free count would disagree with the
		// pool the flip names -- refuse up front instead.
		return fmt.Errorf("allocator free %d but superblock says %d: run fsck first",
			hdr.FreeCount, sb.FreeDataBlks)
	}
	if _, err := briefs.ReadAllocatorHeader(f, sb.InodeBMOffset, sb.BlockSize); err != nil {
		return fmt.Errorf("inode allocator: %w", err)
	}
	return nil
}

func readOldDataPool(f *os.File, sb *briefs.SuperblockLayout) (l2 []uint64, hdr *briefs.AllocHeader, err error) {
	// The data pool's location is the trie_node_pool_start field (the
	// kernel's briefs_alloc_init reads it from there; see the resize
	// plan's layout facts).  Only the L2 words and the header are
	// needed (the carry reads allocated bits from L2).
	_, _, l2, hdr, err = briefs.ReadAllocatorBitmap(f, sb.TrieNodePoolStart, sb.BlockSize)
	if err != nil {
		return nil, nil, err
	}
	return l2, hdr, nil
}

// readInodePyramid reads the inode bitmap pyramid's L2 and header.
func readInodePyramid(f *os.File, sb *briefs.SuperblockLayout) (l2 []uint64, hdr *briefs.AllocHeader, err error) {
	_, _, l2, hdr, err = briefs.ReadAllocatorBitmap(f, sb.InodeBMOffset, sb.BlockSize)
	if err != nil {
		return nil, nil, err
	}
	return l2, hdr, nil
}

// inodeTarget resolves --inodes / --inode-ratio into the target total
// inode capacity (0 = no extension).  --inode-ratio computes from the
// TARGET size the way mkfs does: one inode per R blocks.
func inodeTarget(cmd *cli.Command, sb *briefs.SuperblockLayout) (uint64, error) {
	n := cmd.Uint64("inodes")
	r := cmd.Uint64("inode-ratio")
	if n != 0 && r != 0 {
		return 0, fmt.Errorf("--inodes and --inode-ratio are mutually exclusive")
	}
	if n != 0 {
		return n, nil
	}
	if r != 0 {
		if cmd.Uint64("size") == 0 {
			return 0, fmt.Errorf("--inode-ratio needs --size (the ratio is computed against the target size)")
		}
		return cmd.Uint64("size") / (r * sb.BlockSize), nil
	}
	return 0, nil
}

func targetBlocks(devPath string, sizeFlag uint64, sb *briefs.SuperblockLayout) (uint64, error) {
	var devBytes int64
	bd, err := device.GetDevice(devPath, sb.BlockSize)
	if err != nil {
		return 0, err
	}
	if sizeFlag != 0 {
		if sizeFlag > uint64(bd.Bytes()) {
			return 0, fmt.Errorf("target size %d exceeds the device size %d: grow the device first",
				sizeFlag, bd.Bytes())
		}
		devBytes = int64(sizeFlag)
	} else {
		devBytes = bd.Bytes()
	}

	bs := int64(sb.BlockSize)
	if devBytes%bs != 0 {
		fmt.Fprintf(os.Stderr, "resize.briefs: warning: size %d is not block-aligned; rounding down\n", devBytes)
	}
	n := uint64(devBytes / bs)
	if n < sb.TotalBlocks {
		return 0, fmt.Errorf("target %d blocks is smaller than the current %d: shrinking is not supported",
			n, sb.TotalBlocks)
	}
	return n, nil
}

// checkTargetFits verifies a computed target block count against the
// device's size (the minimal-target path computes the target itself, so
// targetBlocks' device bound does not run).
func checkTargetFits(devPath string, target uint64, sb *briefs.SuperblockLayout) error {
	bd, err := device.GetDevice(devPath, sb.BlockSize)
	if err != nil {
		return err
	}
	if target*sb.BlockSize > uint64(bd.Bytes()) {
		return fmt.Errorf("minimum target %d blocks exceeds the device size %d blocks: grow the device first",
			target, uint64(bd.Bytes())/sb.BlockSize)
	}
	return nil
}

func confirm() bool {
	fmt.Print("proceed? [y/N] ")
	var ans string
	fmt.Scanln(&ans)
	return ans == "y" || ans == "Y" || ans == "yes"
}

func zeroRange(f *os.File, start, count uint64) error {
	zero := make([]byte, 4096)
	for i := uint64(0); i < count; i++ {
		if _, err := f.WriteAt(zero, int64((start+i)*4096)); err != nil {
			return err
		}
	}
	return nil
}

func writeSuperblock(f *os.File, sb *briefs.SuperblockLayout) error {
	w := &briefs.Superblock{Lay: *sb}
	data := w.MarshalBinary()
	if _, err := f.WriteAt(data, 0); err != nil {
		return err
	}
	return f.Sync()
}

// verify re-reads the flipped image and re-validates everything the
// superblock now names: the pool header, the carried free count, and
// the empty journal window.
func verify(f *os.File, nsb *briefs.SuperblockLayout, lay *briefs.ResizeLayout, pool *briefs.AllocBuilder) error {
	rsb, err := briefs.ReadSuperblock(f, nsb.BlockSize)
	if err != nil {
		return err
	}
	if rsb.TotalBlocks != nsb.TotalBlocks || rsb.JournalOffset != nsb.JournalOffset ||
		rsb.TrieNodePoolStart != nsb.TrieNodePoolStart ||
		rsb.DataRegionStart != nsb.DataRegionStart {
		return fmt.Errorf("superblock re-read mismatch")
	}
	if rsb.JournalLogStart != rsb.JournalLogEnd {
		return fmt.Errorf("flipped journal window is not empty")
	}
	hdr, err := briefs.ReadAllocatorHeader(f, rsb.TrieNodePoolStart, rsb.BlockSize)
	if err != nil {
		return err
	}
	if hdr.BlockCount != nsb.DataBlocks {
		return fmt.Errorf("pool tracks %d blocks, want %d", hdr.BlockCount, nsb.DataBlocks)
	}
	if hdr.FreeCount != pool.FreeCount {
		return fmt.Errorf("pool free count %d, want %d", hdr.FreeCount, pool.FreeCount)
	}
	if hdr.FreeCount != nsb.FreeDataBlks {
		return fmt.Errorf("pool free %d disagrees with superblock free %d", hdr.FreeCount, nsb.FreeDataBlks)
	}
	// Gate on the mode-I layout, not on the (sticky) ITABLE2 bit: the
	// bit stays set from a previous resize, but mode G never touches
	// the inode structures, so verifying the pyramid/itable2 against a
	// mode-G layout compared real metadata against want-0 (found
	// validating a mode-G grow of a mode-I volume, 2026-12-07).
	if lay.NewInodeCount != 0 {
		ihdr, err := briefs.ReadAllocatorHeader(f, rsb.InodeBMOffset, rsb.BlockSize)
		if err != nil {
			return err
		}
		if ihdr.BlockCount != lay.NewInodeCount {
			return fmt.Errorf("inode pyramid tracks %d inodes, want %d", ihdr.BlockCount, lay.NewInodeCount)
		}
		if ihdr.FreeCount != nsb.FreeInodes {
			return fmt.Errorf("inode pyramid free %d disagrees with superblock free %d",
				ihdr.FreeCount, nsb.FreeInodes)
		}
		// The second table region's first block must still be zeroed
		// (no phantom magic on the grown device's stale blocks).
		buf := make([]byte, rsb.BlockSize)
		if _, err := f.ReadAt(buf, int64(rsb.InodeTableOffset2*rsb.BlockSize)); err != nil {
			return err
		}
		for _, b := range buf {
			if b != 0 {
				return fmt.Errorf("inode table region 2 block %d is not zeroed", rsb.InodeTableOffset2)
			}
		}
	}
	return nil
}

func printLayout(sb *briefs.SuperblockLayout, lay *briefs.ResizeLayout, stats bool) {
	fmt.Printf("resizing %d -> %d blocks:\n", sb.TotalBlocks, lay.NewTotalBlocks)
	fmt.Printf("  data region:      %d -> %d blocks (start %d unchanged)\n",
		lay.OldDataBlocks, lay.NewDataBlocks, lay.DataRegionStart)
	fmt.Printf("  extension:        blocks %d..%d (%d new data blocks, all free)\n",
		lay.ExtensionStart, lay.ExtensionEnd-1, lay.ExtensionEnd-lay.ExtensionStart)
	fmt.Printf("  allocator pool:   rebuilt at block %d (%d blocks; the old pool at %d becomes dead space)\n",
		lay.NewPoolStart, lay.NewPoolBlocks, sb.TrieNodePoolStart)
	fmt.Printf("  journal:          relocated %d -> %d (%d blocks, empty)\n",
		sb.JournalOffset, lay.NewJournalStart, lay.JournalBlocks)
	fmt.Printf("  free data:        %d -> %d\n", sb.FreeDataBlks, lay.NewFreeDataBlocks)
	if lay.NewInodeCount != 0 {
		fmt.Printf("  inodes:           %d -> %d (region 1 holds %d; region 2 = blocks %d..%d, zeroed)\n",
			lay.OldInodeCount, lay.NewInodeCount, lay.Region1Inodes,
			lay.NewITable2Start, lay.NewITable2Start+lay.NewITable2Blocks-1)
		fmt.Printf("  inode pyramid:    rebuilt at block %d (%d blocks; old at %d becomes dead space)\n",
			lay.NewInodePyramidStart, lay.NewInodePyramidBlocks, sb.InodeBMOffset)
		fmt.Printf("  free inodes:      %d -> %d\n", sb.FreeInodes, lay.NewFreeInodes)
	}
	if stats {
		fmt.Printf("  resize_seq:       %d -> %d\n", sb.ResizeSeq, lay.ResizeSeq)
	}
}
