package briefs

// Superblock structs and methods

import (
	"fmt"
	"io"
	"time"

	"github.com/google/uuid"
)

// SuperblockLayout is the on-disk format (first 1KB block).
//
//go:briefs-disk size=1024
type SuperblockLayout struct {
	// Block 0: core fields
	Magic        uint64
	MajorVer     uint64 // Changed from uint32 to match C struct (8 bytes)
	MinorVer     uint64 // Changed from uint32 to match C struct (8 bytes)
	PatchVer     uint64 // Changed from uint32 to match C struct (8 bytes)
	TotalBlocks  uint64
	DataBlocks   uint64
	BlockSize    uint64
	InodeSize    uint64
	BlocksGrp    uint64
	InodesGrp    uint64
	FSCreated    uint64
	FSLastMount  uint64
	FSLastChkpt  uint64
	FreeDataBlks uint64
	FreeInodes   uint64
	RootIno      uint64
	FeatCompat   uint64
	FeatROCompat uint64
	FeatIncompat uint64
	UUID         [16]byte
	// C struct: __u8 uuid[16] ends at byte 168. __u64 eat_offset follows
	// at byte 168 (8-byte aligned, no padding needed). The comments in
	// the C header (/* 176 */) are incorrect.
	// No _Padding field needed.

	// Block 0: metadata pointers. Offsets are authoritative per the generated
	// MarshalBinary in gen_disk.go (the sequential marshal pins the on-disk
	// byte order; the size assertion pins the total to 1024).
	EATOffset         uint64 // offset 168
	EATBlocks         uint64 // offset 176
	TrieRootBlock     uint64 // offset 184
	TrieBlocksUsed    uint64 // offset 192
	TrieNodePoolStart uint64 // offset 200
	TrieNodePoolSize  uint64 // offset 208
	InodeBMOffset     uint64 // offset 216
	InodeBMBlocks     uint64 // offset 224
	InodeTableOffset  uint64 // offset 232
	JournalOffset     uint64 // offset 240
	JournalBlocks     uint64 // offset 248
	CheckpointSeq     uint64 // offset 256
	JournalLogStart   uint64 // offset 264
	JournalLogEnd     uint64 // offset 272
	ReservedJournal   [4]uint64

	// utf8, null padded
	Label [BrieFSVolLabelLen]byte

	// Resize-extension fields (kernel briefs_format.h; zero on all
	// pre-resize images).  data_region_start 0 = derive as
	// trie_node_pool_start + trie_blocks_used; inode_table_offset2 0 =
	// single-arm inode table.  Both are gated by feature_incompat bits.
	DataRegionStart   uint64 // offset 376
	InodeTableOffset2 uint64 // offset 384
	ResizeSeq         uint64 // offset 392

	Reserved [BrieFSSuperReserved]uint8
}

// Superblock represents the filesystem superblock.
type Superblock struct {
	Lay SuperblockLayout
}

// NewSuperblock creates a new superblock with the given metadata.
// mkfs.briefs will set the layout fields (bitmap offsets, etc.) after creation.
func NewSuperblock(totalBlocks, blockSize, inodeSize, journalBlocks uint64, label string, uuidStr string) (*Superblock, error) {
	sb := &Superblock{}

	sb.Lay.Magic = MagicSuperblock
	sb.Lay.MajorVer = BrieFSMajorVersion
	sb.Lay.MinorVer = BrieFSMinorVersion
	sb.Lay.PatchVer = BrieFSPatchVersion
	sb.Lay.FeatIncompat = FeatureIncompatBtree
	sb.Lay.TotalBlocks = totalBlocks
	sb.Lay.BlockSize = blockSize
	sb.Lay.InodeSize = inodeSize
	sb.Lay.BlocksGrp = 1024 // TODO
	sb.Lay.InodesGrp = 256  // TODO
	sb.Lay.FSCreated = uint64(time.Now().Unix())
	sb.Lay.FSLastMount = 0
	sb.Lay.FSLastChkpt = 0
	sb.Lay.FreeInodes = 0   // set by mkfs
	sb.Lay.FreeDataBlks = 0 // set by mkfs
	sb.Lay.RootIno = 1

	sb.Lay.JournalOffset = totalBlocks - journalBlocks
	sb.Lay.JournalBlocks = journalBlocks
	sb.Lay.JournalLogStart = sb.Lay.JournalOffset
	sb.Lay.JournalLogEnd = sb.Lay.JournalOffset

	// Set label
	copy(sb.Lay.Label[:], []byte(label))

	// Generate a UUID for this volume, or use one passed into this
	// function. Return an error if it fails.
	var fsUuid uuid.UUID
	var err error
	if uuidStr != "" {
		if fsUuid, err = uuid.Parse(uuidStr); err != nil {
			return nil, err
		}
	} else {
		fsUuid = uuid.New()
	}

	copy(sb.Lay.UUID[:], fsUuid[:])

	return sb, nil
}

// MarshalBinary converts the superblock to binary format.
func (sb *Superblock) MarshalBinary() []byte {
	data, err := sb.Lay.MarshalBinary()
	if err != nil {
		panic(err)
	}
	return data
}

// Region1Inodes returns the inode capacity of the FIRST inode-table
// region: the table spans inode_table_offset..eat_offset, so its
// capacity is (eat_offset - inode_table_offset) * inodes_per_block.
// Inodes beyond this live in region 2 (InodeTableOffset2, the resize
// tool's inode-map extension).  This is the SINGLE source of the
// region-1 capacity formula -- the 2026-12-06 audit found five
// open-coded copies (InodeLocation, both resize layout functions, the
// resize tool's minimal-target math, and fsck's validation), one of
// which had already drifted into a uint64 underflow.  Mirrors the
// kernel's briefs_inode_table_region1_count.
func Region1Inodes(sb *SuperblockLayout) uint64 {
	return (sb.EATOffset - sb.InodeTableOffset) * (sb.BlockSize / sb.InodeSize)
}

// InodeLocation computes the inode-table block and the byte offset within
// that block for the given 1-based inode number, from the superblock's
// inode-table offset, block size, and inode size. It is the single source
// of the inode-table indexing formula shared by mkfs, fsck, and the FUSE
// bridge, mirroring the kernel's briefs_iget inode-table lookup.
func InodeLocation(sb *SuperblockLayout, ino uint64) (block, off uint64) {
	inodesPerBlock := sb.BlockSize / sb.InodeSize
	idx := ino - 1
	// Two-arm layout (kernel briefs_inode_table_block, resize-tool-plan.md):
	// region 1 (inos 1..S) at InodeTableOffset up to EATOffset; when
	// InodeTableOffset2 is set (FeatureIncompatITable2, the resize
	// tool's inode-map extension), inos beyond S live at the second
	// region -- existing inodes keep their addresses, so NFS
	// generation-based handles stay valid.  Zero InodeTableOffset2 =
	// the original single-arm layout.
	region1 := Region1Inodes(sb)
	if sb.InodeTableOffset2 != 0 && idx >= region1 {
		idx2 := idx - region1
		block = sb.InodeTableOffset2 + idx2/inodesPerBlock
	} else {
		block = sb.InodeTableOffset + idx/inodesPerBlock
	}
	off = (idx % inodesPerBlock) * sb.InodeSize
	return
}

// DataRegionStart returns the absolute block of data-relative block 0.
// Derived from the allocator pool position for every pre-resize image
// (TrieNodePoolStart + TrieBlocksUsed); a resized volume carries an
// explicit DataRegionStart gated by FeatureIncompatDataStart, because
// the resize tool rebuilds the pool elsewhere and the derived value
// would move. Mirrors the kernel's briefs_data_region_start.
func DataRegionStart(sb *SuperblockLayout) uint64 {
	if sb.DataRegionStart != 0 {
		return sb.DataRegionStart
	}
	return sb.TrieNodePoolStart + sb.TrieBlocksUsed
}

// ReadSuperblock reads and parses the superblock from an io.ReaderAt.
func ReadSuperblock(r io.ReaderAt, blockSize uint64) (*SuperblockLayout, error) {
	buf := make([]byte, blockSize)
	if _, err := r.ReadAt(buf, 0); err != nil {
		return nil, fmt.Errorf("read superblock: %w", err)
	}
	sb := &SuperblockLayout{}
	if err := sb.UnmarshalBinary(buf); err != nil {
		return nil, fmt.Errorf("unmarshal superblock: %w", err)
	}
	if sb.Magic != MagicSuperblock {
		return nil, fmt.Errorf("bad superblock magic: 0x%016X (expected 0x%016X)", sb.Magic, MagicSuperblock)
	}
	// On-disk format gate (clean break, v0.9.0 B+ tree extent index).
	if sb.MinorVer != BrieFSMinorVersion {
		return nil, fmt.Errorf("incompatible on-disk minor version %d (need %d)", sb.MinorVer, BrieFSMinorVersion)
	}
	if sb.FeatIncompat&FeatureIncompatBtree == 0 {
		return nil, fmt.Errorf("image is not B-tree formatted (feature_incompat 0x%016X)", sb.FeatIncompat)
	}
	// Geometry pin: the kernel hardcodes 4096/512 (sb_set_blocksize
	// and BRIEFS_INODE_SIZE) and never reads these fields, while the
	// Go tools compute with them -- an image carrying other values
	// passed both gates and made the two sides silently disagree about
	// the inode table's layout (2026-12-06 audit, P5).  mkfs never
	// writes anything else; refuse here so every Go tool (mount gate,
	// fsck, resize) rejects what the kernel would misread.
	if sb.BlockSize != 4096 || sb.InodeSize != 512 {
		return nil, fmt.Errorf("unsupported geometry: block_size %d, inode_size %d (must be 4096/512)",
			sb.BlockSize, sb.InodeSize)
	}
	if err := sb.ValidateResizeFields(); err != nil {
		return nil, err
	}
	return sb, nil
}

// ValidateResizeFields enforces the resize-campaign feature-field
// pairing and geometry on an already-unmarshaled layout: every
// understood feature_incompat bit must carry its explicit superblock
// field, every field must carry its bit -- a bit without its field or
// a field without its bit is a torn resize -- and each field must
// land inside the volume (the kernel's mount gate refuses
// data_region_start / inode_table_offset2 outside
// [eat_offset, total_blocks); the bridge gate here refused only the
// pairings before the 2026-12-06 audit, mounting images the kernel
// and fsck both reject and then translating through an out-of-range
// base).  Shared by ReadSuperblock (the mount-side gate) and the
// resize tool (its flipped superblock must pass the same gate before
// it is written).
func (sb *SuperblockLayout) ValidateResizeFields() error {
	knownBits := FeatureIncompatBtree | FeatureIncompatDataStart | FeatureIncompatITable2
	if sb.FeatIncompat&^knownBits != 0 {
		return fmt.Errorf("unknown incompatible feature bits 0x%016X", sb.FeatIncompat&^knownBits)
	}
	if sb.FeatIncompat&FeatureIncompatDataStart != 0 && sb.DataRegionStart == 0 {
		return fmt.Errorf("DATA_START bit set but data_region_start is 0")
	}
	if sb.FeatIncompat&FeatureIncompatDataStart == 0 && sb.DataRegionStart != 0 {
		return fmt.Errorf("data_region_start set without the DATA_START bit")
	}
	if sb.FeatIncompat&FeatureIncompatITable2 != 0 && sb.InodeTableOffset2 == 0 {
		return fmt.Errorf("ITABLE2 bit set but inode_table_offset2 is 0")
	}
	if sb.FeatIncompat&FeatureIncompatITable2 == 0 && sb.InodeTableOffset2 != 0 {
		return fmt.Errorf("inode_table_offset2 set without the ITABLE2 bit")
	}
	if sb.DataRegionStart != 0 &&
		(sb.DataRegionStart < sb.EATOffset || sb.DataRegionStart >= sb.TotalBlocks) {
		return fmt.Errorf("data_region_start %d out of range (volume %d blocks)",
			sb.DataRegionStart, sb.TotalBlocks)
	}
	if sb.InodeTableOffset2 != 0 &&
		(sb.InodeTableOffset2 < sb.EATOffset || sb.InodeTableOffset2 >= sb.TotalBlocks) {
		return fmt.Errorf("inode_table_offset2 %d out of range (volume %d blocks)",
			sb.InodeTableOffset2, sb.TotalBlocks)
	}
	return nil
}
