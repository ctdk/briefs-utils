// mkfs.briefs creates a BrieFS filesystem given the relevant parameters.
package main

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/ctdk/briefs-utils/briefs"
	"github.com/ctdk/briefs-utils/device"
	"github.com/ctdk/briefs-utils/manpage"
	"github.com/urfave/cli/v3"
)

func roundUp(value, alignment uint64) uint64 {
	return (value + alignment - 1) / alignment * alignment
}

// stderrIsTerminal reports whether os.Stderr is an interactive terminal
// (a char device).  mkfs.briefs writes its human-facing progress/report to
// stderr; this gates that output so it shows up when a human runs mkfs on a
// terminal but is suppressed when stderr is redirected to a file or pipe.
// That matters under xfstests, whose `check` runs each test with
// `_run_seq >$tmp.out 2>&1`, merging the test's stderr into the output that is
// diffed against the expected .out -- so any mkfs chatter on stderr would leak
// into the compared result and spuriously fail tests (e.g. generic/732).
func stderrIsTerminal() bool {
	fi, err := os.Stderr.Stat()
	if err != nil {
		return false
	}
	return (fi.Mode() & os.ModeCharDevice) != 0
}

// fsSignature is one foreign-filesystem superblock magic that lives
// outside the first block, where the block-0 nonzero probe cannot see
// it.
type fsSignature struct {
	name  string
	off   int64
	magic string
}

// offBlockSignatures lists the filesystems whose primary superblock is
// not written into the first 4KiB of the device: btrfs puts its
// superblock copy 0 at 64KiB and writes nothing at LBA 0, jfs at 32KiB,
// the reiserfs family just above 64KiB, and UDF's anchor volume
// descriptor at sector 256.  Everything else commonly found on a disk
// (xfs, ext2/3/4, minix, cramfs, vfat, ntfs, swap, GPT) keeps its
// signature inside the first block, so the block-0 nonzero check below
// already refuses those.
var offBlockSignatures = []fsSignature{
	{"jfs", 0x8000, "JFS1"},
	{"udf", 0x8008, "NSR02"},
	{"udf", 0x8008, "NSR03"},
	{"udf", 0x8008, "BEA01"},
	{"reiser4", 0x10010, "ReIsEr4"},
	{"reiserfs", 0x10020, "ReIsErFs"},
	{"reiserfs", 0x10020, "ReIsEr2Fs"},
	{"reiserfs", 0x10020, "ReIsEr3Fs"},
	{"btrfs", 0x10040, "_BHRfS_M"},
}

func main() {
	app := &cli.Command{
		Name:            "mkfs.briefs",
		Usage:           "Create a new BrieFS filesystem",
		ArgsUsage:       "DEVICE",
		UsageText:       "mkfs.briefs [global options] DEVICE",
		Version:         briefs.VersionStr,
		HideHelpCommand: true,
		Description: "Create a new BrieFS filesystem on DEVICE.  BrieFS is an " +
			"extents-and-tries Linux filesystem.  mkfs.briefs writes the on-disk " +
			"v0.9.0 format: a packed directory-trie layout, a B+ tree extent " +
			"index for files with more than eight extents, and a user_flags " +
			"inode field exposing chattr/lsattr flags (sync, dirsync, immutable, " +
			"append-only, nodump, noatime).",
		Before: func(ctx context.Context, c *cli.Command) (context.Context, error) {
			if c.Bool("generate-man-page") {
				return ctx, nil
			}
			if c.Args().Len() < 1 {
				return ctx, fmt.Errorf("missing required argument: DEVICE")
			}
			path := c.Args().First()
			if err := device.CheckMounted(path); err != nil {
				// Reformatting a mounted filesystem is incredibly
				// dangerous. Refuse to continue.
				return ctx, fmt.Errorf("refusing to create filesystem: %w", err)
			}
			return ctx, nil
		},
		Flags: []cli.Flag{
			&cli.BoolFlag{
				Name:   "generate-man-page",
				Hidden: true,
				Usage:  "write the section-8 man page to man/man8/mkfs.briefs.8 and exit",
			},
			&cli.Int64Flag{
				Name:    "size",
				Aliases: []string{"s"},
				Value:   0,
				Usage:   "filesystem size in blocks",
			},
			&cli.IntFlag{
				Name:    "block-size",
				Aliases: []string{"b"},
				Value:   4096,
				Usage:   "block size in bytes",
			},
			&cli.IntFlag{
				Name:    "inode-size",
				Aliases: []string{"I"},
				Value:   512,
				Usage:   "inode size in bytes",
			},
			&cli.IntFlag{
				Name:    "journal-size",
				Aliases: []string{"j"},
				Value:   0,
				Usage:   "journal size in blocks (0 = auto: scale with volume size)",
			},
			&cli.StringFlag{
				Name:    "label",
				Aliases: []string{"L"},
				Value:   "BRIEFS",
				Usage:   "filesystem label",
			},
			&cli.IntFlag{
				Name:  "inode-ratio",
				Value: 8,
				Usage: "blocks per inode (one inode per N blocks)",
			},
			&cli.StringFlag{
				Name:    "uuid",
				Aliases: []string{"U"},
				Usage:   "Specify a UUID for the new volume.",
			},
			&cli.BoolFlag{
				Name:    "force",
				Aliases: []string{"f"},
				Usage:   "force overwrite of an existing filesystem",
			},
		},
		Action: func(ctx context.Context, c *cli.Command) error {
			if c.Bool("generate-man-page") {
				wrote, err := manpage.Generate(c, "man/man8")
				if err != nil {
					return err
				}
				fmt.Fprintf(os.Stderr, "wrote %s\n", wrote)
				return nil
			}
			path := c.Args().First()
			totalBlocks := c.Int64("size")
			blockSize := uint64(c.Int("block-size"))
			inodeSize := uint64(c.Int("inode-size"))
			journalBlocks := uint64(c.Int("journal-size"))
			label := c.String("label")
			inodeRatio := c.Int("inode-ratio")
			uuidStr := c.String("uuid")
			force := c.Bool("force")

			// Validate size parameters are non-negative
			if totalBlocks < 0 {
				return fmt.Errorf("size must be non-negative, got %d", totalBlocks)
			}
			if c.Int("block-size") < 0 {
				return fmt.Errorf("block-size must be non-negative, got %d", c.Int("block-size"))
			}
			if c.Int("inode-size") < 0 {
				return fmt.Errorf("inode-size must be non-negative, got %d", c.Int("inode-size"))
			}
			if c.Int("journal-size") < 0 {
				return fmt.Errorf("journal-size must be non-negative, got %d", c.Int("journal-size"))
			}

			// Enforce block size = 4096 (kernel hardcodes this value)
			if blockSize != 4096 {
				return fmt.Errorf("block-size must be 4096 bytes (kernel requirement), got %d", blockSize)
			}

			// Enforce minimum inode size (>= 512 bytes)
			if inodeSize < 512 {
				return fmt.Errorf("inode-size must be at least 512 bytes, got %d", inodeSize)
			}

			// Validate that blockSize and inodeSize are powers of two.
			if !isPowerOfTwo(blockSize) {
				return fmt.Errorf("block-size must be a power of two, which %d isn't", blockSize)
			}
			if !isPowerOfTwo(inodeSize) {
				return fmt.Errorf("inode-size must be a power of two, which %d isn't", inodeSize)
			}

			// Auto-scale journal size when not explicitly set.
			if journalBlocks == 0 {
				journalBlocks = briefs.DefaultJournalBlocks(uint64(totalBlocks))
			}

			// Enforce minimum journal size (>= 4 blocks for ring buffer to function)
			if journalBlocks < 4 {
				return fmt.Errorf("journal-size must be at least 4 blocks, got %d", journalBlocks)
			}

			if inodeRatio < 1 {
				return fmt.Errorf("inode-ratio must be at least 1, which %d isn't", inodeRatio)
			}

			// Probe device if no explicit size given
			if totalBlocks == 0 {
				bd, err := device.GetDevice(path, blockSize)
				if err != nil {
					return err
				}
				if stderrIsTerminal() {
					fmt.Fprintf(os.Stderr, "Probed device %s: %d bytes, %d blocks.\n",
						path, bd.Bytes(), bd.Blocks())
				}
				totalBlocks = bd.Blocks()
			}

			// --- Block Layout (matches kernel expectations) ---
			//
			// Block 0:       Superblock          (1 block)
			// Next:           Inode bitmap        (3-level pyramid, 1 bit per inode)
			// Next:           Inode table         (8 inodes per block)
			// Next:           EAT                 (reserved, 1 block)
			// Next:           Trie pool           (data allocator header + level blocks)
			// Next:           Data region         (free blocks)
			// Last:           Journal             (at the end of the volume)
			//
			// The kernel reads inode_table_offset directly from the superblock.
			// The legacy flat data bitmap is no longer used; the 3-level allocator
			// pyramid in the trie pool tracks all data blocks.

			estInodes := uint64(totalBlocks) / uint64(inodeRatio)
			if estInodes < briefs.MinInodes {
				estInodes = briefs.MinInodes
			}
			estInodes = roundUp(estInodes, briefs.InodeAlign)

			inodesPerBlock := blockSize / inodeSize // 8
			inodeTableBlocks := roundUp(estInodes, inodesPerBlock) / inodesPerBlock

			// Inode bitmap size (3-level bitmap pyramid); the builder is
			// kept and written out below (root inode marked allocated).
			inodeAllocBuilder := briefs.NewAllocBuilder(estInodes)
			inodeBitmapBlocks := inodeAllocBuilder.NbBlocks()
			inodeAllocBlocks := inodeBitmapBlocks

			// Compute final data blocks and exact allocator size (one pass).
			// No flat data bitmap is written; the allocator pyramid lives in
			// the trie pool region.
			// Ensure there is enough room for superblock, inode bitmap, inode
			// table, EAT, a one-block allocator, and the journal, plus at least
			// one data block.
			minBlocks := uint64(1) + inodeAllocBlocks + inodeTableBlocks + 1 + 1 + journalBlocks + 1
			if uint64(totalBlocks) < minBlocks {
				return fmt.Errorf("filesystem too small")
			}

			finalDataBlocks := uint64(totalBlocks) - 1 - inodeAllocBlocks - inodeTableBlocks - 1 - journalBlocks
			allocBlocks := briefs.AllocPoolBlocks(finalDataBlocks)
			finalDataBlocks = uint64(totalBlocks) - 1 - inodeAllocBlocks - inodeTableBlocks - 1 - allocBlocks - journalBlocks
			if finalDataBlocks < 1 {
				return fmt.Errorf("filesystem too small")
			}

			// Build final data allocator with correct block count.
			// NewDataAllocBuilder reserves block 0 as the ENOSPC sentinel.
			// Allocate block 1 for the root directory trie.
			finalBuilder := briefs.NewDataAllocBuilder(finalDataBlocks)
			finalBuilder.MarkAllocated(1) // root dir block (block 0 is ENOSPC sentinel)
			allocBlocksFinal := finalBuilder.NbBlocks()

			// --- Compute actual block offsets ---
			nextBlock := uint64(0)

			// Block 0: Superblock
			nextBlock++ // now 1

			// Inode bitmap
			inodeBMOffset := nextBlock
			inodeBMBlocks := inodeBitmapBlocks
			nextBlock += inodeBMBlocks

			// Inode table (at inode_table_offset)
			inodeTableOffset := nextBlock
			nextBlock += inodeTableBlocks

			// EAT (placeholder)
			eatOffset := nextBlock
			eatBlocks := uint64(1)
			nextBlock += eatBlocks

			// Allocator pool: header + level data (deterministic size)
			allocPoolStart := nextBlock
			allocHeaderBlock := nextBlock
			nextBlock += 1 // header block

			allocDataBlocks := allocBlocksFinal - 1
			nextBlock += allocDataBlocks

			allocPoolSize := allocBlocksFinal

			// Data region start
			dataRegionStart := nextBlock

			// Journal at end of volume
			journalOffset := uint64(totalBlocks) - journalBlocks

			if journalOffset < nextBlock {
				return fmt.Errorf("filesystem too small: metadata needs blocks up to %d, journal starts at %d",
					nextBlock-1, journalOffset)
			}

			// --- Build superblock ---
			sb, err := briefs.NewSuperblock(uint64(totalBlocks), blockSize, inodeSize, journalBlocks, label, uuidStr)
			if err != nil {
				return err
			}
			sb.Lay.DataBlocks = finalDataBlocks
			// FreeDataBlks/FreeInodes are set once below, after the
			// root trie and inode allocations are known (the stores
			// here were dead: unconditionally overwritten at the
			// final-superblock update before any marshaling in
			// between -- 2026-12-06 audit).

			sb.Lay.InodeBMOffset = inodeBMOffset
			sb.Lay.InodeBMBlocks = inodeBMBlocks
			sb.Lay.InodeTableOffset = inodeTableOffset

			sb.Lay.EATOffset = eatOffset
			sb.Lay.EATBlocks = eatBlocks

			sb.Lay.TrieRootBlock = allocHeaderBlock
			sb.Lay.TrieBlocksUsed = allocPoolSize
			sb.Lay.TrieNodePoolStart = allocPoolStart
			sb.Lay.TrieNodePoolSize = allocPoolSize

			sb.Lay.JournalOffset = journalOffset
			sb.Lay.JournalLogStart = journalOffset
			sb.Lay.JournalLogEnd = journalOffset

			// --- Open output ---
			file, err := os.Create(path)
			if err != nil {
				return fmt.Errorf("create file: %w", err)
			}
			defer file.Close()

			stat, err := file.Stat()
			if err != nil {
				return fmt.Errorf("stat: %w", err)
			}
			if !(stat.Mode().IsRegular() ||
				(stat.Mode()&os.ModeDevice != 0 && stat.Mode()&os.ModeCharDevice == 0)) {
				return fmt.Errorf("not an appropriate file or device type")
			}

			// --- Refuse to overwrite an existing filesystem unless forced ---
			// mkfs.briefs must not silently clobber a device that already
			// holds a filesystem (its own or a foreign one); xfstests
			// generic/740 checks exactly this.  A fresh device reads back
			// as all zeros.  Two probes are needed: most filesystems write
			// a non-zero superblock into block 0 (os.Create() truncates
			// regular files, so those read back zero and are always
			// allowed, but block devices are not truncated), and a few --
			// btrfs and jfs among them -- place their primary superblock
			// at 32KiB/64KiB and leave block 0 untouched, so their known
			// magics are checked at their canonical offsets instead.
			if !force {
				first := make([]byte, blockSize)
				n, err := file.ReadAt(first, 0)
				if err != nil && err != io.EOF {
					return fmt.Errorf("read first block: %w", err)
				}
				nonzero := false
				for i := 0; i < n; i++ {
					if first[i] != 0 {
						nonzero = true
						break
					}
				}
				if nonzero {
					return fmt.Errorf("%s already contains a filesystem or data; use --force/-f to overwrite", path)
				}
				for _, sig := range offBlockSignatures {
					buf := make([]byte, len(sig.magic))
					if _, err := file.ReadAt(buf, sig.off); err != nil {
						if err == io.EOF {
							continue // device smaller than the probe offset
						}
						return fmt.Errorf("read %s signature at offset %d: %w", sig.name, sig.off, err)
					}
					if string(buf) == sig.magic {
						return fmt.Errorf("%s already contains a %s filesystem; use --force/-f to overwrite", path, sig.name)
					}
				}
			}

			totalSize := sb.Lay.TotalBlocks * sb.Lay.BlockSize
			if stat.Mode().IsRegular() {
				if err := file.Truncate(int64(totalSize)); err != nil {
					return fmt.Errorf("truncate: %w", err)
				}
			}

			// --- Clear metadata regions that mkfs doesn't otherwise write ---
			// Stale journal records before the checkpoint must be zeroed so a
			// dirty-looking journal can't be misread on mount.  The inode table,
			// however, is NOT pre-zeroed: on a large volume the table scales
			// with the device (one inode per inode-ratio blocks), so zeroing it
			// in full writes a huge contiguous region up front -- enough to fill
			// a dm-snapshot COW store and EIO before mkfs even writes the root
			// inode (generic/620, 17TB dm-hugedisk).  The kernel writes each new
			// inode fresh into its slot on allocation, so unallocated slots are
			// never consulted at runtime.  fsck.briefs validates only the
			// bitmap-allocated inode slots, skipping free slots (which on a
			// reused device simply retain the previous filesystem's stale
			// bytes); the bitmap/table cross-check still flags an allocated
			// slot that lacks a valid inode magic.
			if err := zeroBlocks(file, journalOffset, journalBlocks-1, blockSize); err != nil {
				return fmt.Errorf("zero journal: %w", err)
			}

			// --- Write metadata blocks ---

			// 1. Superblock (block 0): written once, after all metadata is on
			// disk, with the final free counts and checkpoint sequence. An
			// intermediate write here would be immediately overwritten and
			// could leave a stale-count superblock behind if a later step
			// failed mid-run.
			// 2. Inode bitmap pyramid (3-level allocator)
			// Mark root inode (index 0) as allocated
			inodeAllocBuilder.MarkAllocated(0)
			inodeBitmapWrites := inodeAllocBuilder.WriteBlocks()
			for i, blk := range inodeBitmapWrites {
				writeBlock := inodeBMOffset + uint64(i)
				if _, err := file.WriteAt(blk, int64(writeBlock*blockSize)); err != nil {
					return fmt.Errorf("write inode allocator block %d at %d: %w", i, writeBlock, err)
				}
			}

			// 3. Root directory trie root
			// Allocate a block for a packed trie page; slot 0 is the root node.
			// Block 0 of the data region is reserved as ENOSPC sentinel, so root dir
			// goes at data-relative block 1 (absolute: dataRegionStart + 1).
			rootTrieBlock := dataRegionStart + 1
			trieBlock := make([]byte, blockSize)
			// Page header, via the shared codec (TriePageHeaderSize = 20 bytes).
			if err := briefs.WriteTriePage(trieBlock, &briefs.TriePage{
				Magic:       briefs.MagicTriePage,
				Version:     briefs.TriePageVersion,
				LiveCount:   1,
				FreeSlots:   ^uint64(1), // slot 0 allocated, rest free
				FreeNameOff: 0,
			}); err != nil {
				return fmt.Errorf("build root trie page: %w", err)
			}
			// Slot 0 is the root INTERM node; every field except node_type
			// defaults to zero.
			if err := briefs.WriteTrieSlot(trieBlock, 0, &briefs.TrieSlot{
				NodeType: briefs.NodeTypeInterm,
			}); err != nil {
				return fmt.Errorf("build root trie node: %w", err)
			}

			if _, err := file.WriteAt(trieBlock, int64(rootTrieBlock*blockSize)); err != nil {
				return fmt.Errorf("write root trie page at %d: %w", rootTrieBlock, err)
			}

			// 4. Root inode (inode 1) at first slot of inode table
			rootInode := briefs.NewInode(1, briefs.ModeDir|0755)
			rootInode.Nlinks = 2
			rootInode.ParentInode = 1
			rootInode.DirTrieRoot = briefs.TrieMakeRef(rootTrieBlock, 0)
			// Stable nonzero generation for the root inode so NFS export
			// handles reference it safely. Root is never freed/reallocated,
			// so a fixed value is fine and stays constant across mounts.
			rootInode.Generation = 1

			// Root-inode slot location (same math the kernel does in
			// briefs_iget).
			inodeBlock, inodeByteOffset := briefs.InodeLocation(&sb.Lay, 1)
			fileOffset := int64(inodeBlock*blockSize + inodeByteOffset)
			if err := rootInode.WriteAt(file, fileOffset); err != nil {
				return fmt.Errorf("write root inode: %w", err)
			}

			// 6. EAT block (placeholder — already zero from truncation)

			// 7. Allocator pool blocks (header + level data)
			allocWrites := finalBuilder.WriteBlocks()
			for i, blk := range allocWrites {
				writeBlock := allocPoolStart + uint64(i)
				if _, err := file.WriteAt(blk, int64(writeBlock*blockSize)); err != nil {
					return fmt.Errorf("write allocator block %d at %d: %w", i, writeBlock, err)
				}
			}

			// 8. Journal — write the initial checkpoint in the last journal
			// block. This matches the kernel's checkpoint_block location
			// (journal_offset + journal_blocks - 1).
			checkpointBlock := journalOffset + journalBlocks - 1
			journalBuf := make([]byte, blockSize)
			cp := &briefs.Checkpoint{
				Seq:            1,
				RecordCount:    1,
				LogSequenceEnd: journalOffset,
				TrieRootNode:   0,
				// Block 0 is ENOSPC sentinel, block 1 is root dir trie.
				FreeDataCount:  finalDataBlocks - 2,
				FreeInodeCount: estInodes - 1,
			}
			if err := briefs.WriteCheckpointBlock(journalBuf, 0, cp); err != nil {
				return err
			}
			if _, err := file.WriteAt(journalBuf, int64(checkpointBlock*blockSize)); err != nil {
				return fmt.Errorf("write journal checkpoint at block %d: %w", checkpointBlock, err)
			}

			// Update superblock's free counts and checkpoint sequence.
			// Block 0 is reserved as ENOSPC sentinel, block 1 is root dir trie.
			sb.Lay.FreeDataBlks = finalDataBlocks - 2 // -1 for ENOSPC sentinel, -1 for root dir
			sb.Lay.FreeInodes = estInodes - 1         // -1 for root inode
			sb.Lay.CheckpointSeq = cp.Seq

			// Write updated superblock after all metadata is on disk.
			updatedSbData := make([]byte, blockSize)
			copy(updatedSbData, sb.MarshalBinary())
			if _, err := file.WriteAt(updatedSbData, 0); err != nil {
				return fmt.Errorf("write updated superblock: %w", err)
			}

			// Flush the device and check for write errors before reporting
			// success.  os.File.WriteAt only stages pages in the page cache;
			// deferred Close does not fsync a block device.  On a thin-
			// provisioned volume with error_if_no_space (e.g. xfstests
			// generic/405's 1 TiB volume over a 1 MiB pool), provisioning
			// fails asynchronously at writeback time, so without an explicit
			// fsync mkfs returns success while the superblock never lands and
			// the filesystem is left inconsistent on disk.  fsync propagates
			// the writeback EIO so mkfs fails non-zero and the test's "mkfs
			// failed" branch is taken.
			if err := file.Sync(); err != nil {
				return fmt.Errorf("fsync after mkfs: %w", err)
			}

			// --- Report ---
			if stderrIsTerminal() {
				fmt.Fprintf(os.Stderr, "Created filesystem: %s (%d blocks × %d bytes)\n",
					path, totalBlocks, blockSize)
				fmt.Fprintf(os.Stderr, "  inodes:       %d (ratio 1 inode per %d blocks)\n", estInodes, inodeRatio)
				fmt.Fprintf(os.Stderr, "  journal:      %d blocks at %d\n", journalBlocks, journalOffset)
				fmt.Fprintf(os.Stderr, "  data blocks:  %d (blocks %d..%d, %d free)\n",
					finalDataBlocks, dataRegionStart, journalOffset-1, finalDataBlocks-1)
				fmt.Fprintf(os.Stderr, "  inode bitmap: %d blocks at offset %d (3-level bitmap pyramid)\n", inodeBMBlocks, inodeBMOffset)
				fmt.Fprintf(os.Stderr, "  inode table:  %d blocks at offset %d\n", inodeTableBlocks, inodeTableOffset)
				fmt.Fprintf(os.Stderr, "  EAT:          %d block(s) at offset %d\n", eatBlocks, eatOffset)
				fmt.Fprintf(os.Stderr, "  alloc pool:   %d blocks at offset %d (3-level bitmap)\n",
					allocPoolSize, allocPoolStart)
				fmt.Fprintf(os.Stderr, "  root dir:     trie root at block %d\n", rootTrieBlock)
			}
			return nil
		},
	}

	if err := app.Run(context.Background(), os.Args); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func isPowerOfTwo(n uint64) bool {
	return n != 0 && (n&(n-1)) == 0
}

// zeroBlocks overwrites a range of blocks with zeros.  start is the first
// block offset and count is the number of blocks.  The caller must ensure
// start and count are within the device bounds.
//
// The zeros go out in large batches instead of one WriteAt per block: mkfs
// clears the journal region this way (up to a few thousand blocks), and the
// per-block syscalls dominate that step's runtime for no benefit.
func zeroBlocks(file *os.File, start, count, blockSize uint64) error {
	const maxBatchBlocks = 1024 // 4 MiB at the default 4K block size
	if count == 0 {
		return nil
	}
	for first := uint64(0); first < count; first += maxBatchBlocks {
		n := min(maxBatchBlocks, count-first)
		batch := make([]byte, n*blockSize)
		off := int64((start + first) * blockSize)
		if _, err := file.WriteAt(batch, off); err != nil {
			return fmt.Errorf("write zero blocks at %d: %w", start+first, err)
		}
	}
	return nil
}
