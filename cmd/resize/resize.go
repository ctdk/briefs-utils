// resize.briefs grows a BrieFS volume offline
// (briefs-notes/resize-tool-plan.md, Phase 1, grow mode G).
//
// The algorithm is two-phase and crash-atomic at the superblock flip:
//
//	Phase A -- build the new structures in the arena (every write goes
//	to blocks the OLD layout's total_blocks bound makes invisible, so a
//	crash anywhere in phase A leaves the old filesystem fully valid):
//	  A1. zero the new journal region at the new tail
//	  A2. build the new allocator pool there (carry the old allocation
//	      bits, extend with free, recompute L0/L1 and counts)
//	  A3. fsync the device -- the arena must be durable before the
//	      superblock names it
//
//	Phase B -- THE FLIP: one 4K block-0 write carrying every new value
//	at once (sizes, counts, journal offsets, the new pool pointers, the
//	explicit data_region_start + DATA_START bit, resize_seq++).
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
	"github.com/urfave/cli/v3"
)

var version = "0.1.0"

func main() {
	cmd := &cli.Command{
		Name:    "resize.briefs",
		Usage:   "grow a BrieFS volume offline (see manpage for the crash-atomicity contract)",
		Version: version,
		UsageText: "resize.briefs [global options] DEVICE",
		Flags: []cli.Flag{
			&cli.Uint64Flag{
				Name:  "size",
				Usage: "target volume size in bytes (default: the device/file size; rounded down to the block size)",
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
				Usage:  "print verbose block accounting",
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

	newTotalBlocks, err := targetBlocks(devPath, cmd.Uint64("size"), sb)
	if err != nil {
		return err
	}
	if newTotalBlocks == sb.TotalBlocks {
		fmt.Printf("%s: already %d blocks; nothing to do\n", devPath, sb.TotalBlocks)
		return nil
	}

	lay, err := briefs.ComputeResizeLayout(sb, newTotalBlocks, sb.JournalBlocks)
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

	// Phase A: the arena (all writes are invisible to the old layout).
	if err := zeroRange(f, lay.NewJournalStart, lay.JournalBlocks); err != nil {
		return fmt.Errorf("zero new journal: %w", err)
	}
	_, oldL2, hdr, err := readOldDataPool(f, sb)
	if err != nil {
		return err
	}
	if hdr.BlockCount != sb.DataBlocks {
		return fmt.Errorf("allocator tracks %d blocks but superblock says %d: run fsck first",
			hdr.BlockCount, sb.DataBlocks)
	}
	pool := lay.BuildResizedDataPool(oldL2)
	blocks := pool.WriteBlocks()
	for i, blk := range blocks {
		if _, err := f.WriteAt(blk, int64((lay.NewPoolStart+uint64(i))*4096)); err != nil {
			return fmt.Errorf("write pool block %d: %w", lay.NewPoolStart+uint64(i), err)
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
	if _, _, hdr, err := readOldDataPool(f, sb); err != nil {
		return fmt.Errorf("data allocator: %w", err)
	} else if hdr.BlockCount != sb.DataBlocks {
		return fmt.Errorf("allocator tracks %d blocks but superblock says %d: run fsck first",
			hdr.BlockCount, sb.DataBlocks)
	}
	if _, err := briefs.ReadAllocatorHeader(f, sb.InodeBMOffset, sb.BlockSize); err != nil {
		return fmt.Errorf("inode allocator: %w", err)
	}
	return nil
}

func readOldDataPool(f *os.File, sb *briefs.SuperblockLayout) (l0, l2 []uint64, hdr *briefs.AllocHeader, err error) {
	// The data pool's location is the trie_node_pool_start field (the
	// kernel's briefs_alloc_init reads it from there; see the resize
	// plan's layout facts).
	_, _, l2, hdr, err = briefs.ReadAllocatorBitmap(f, sb.TrieNodePoolStart, sb.BlockSize)
	if err != nil {
		return nil, nil, nil, err
	}
	return nil, l2, hdr, nil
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
	if stats {
		fmt.Printf("  resize_seq:       %d -> %d\n", sb.ResizeSeq, lay.ResizeSeq)
	}
}

