// Package briefs defines the BrieFS on-disk format shared by mkfs, fsck, and
// the FUSE bridge, and kept byte-for-byte compatible with the kernel module.
//
// On-disk struct convention. Every fixed-layout struct that is persisted to
// disk lives in this package and carries a gendisk marker of the form
//
//	//go:briefs-disk size=N
//
// or, for structs whose C layout is packed (unaligned fields, where Go's
// struct alignment cannot represent the on-disk size), the packed variant
//
//	//go:briefs-disk packed size=N
//
// The codegen tool (cmd/gendisk, run via `//go:generate` in generate.go and
// the Makefile `generate` target) emits little-endian MarshalBinary /
// UnmarshalBinary / Size methods plus a compile-time size assertion
// (unsafe.Sizeof == N for plain structs; a declared Size() and a gen-time
// field-width sum check for packed structs). The assertion turns any future
// layout drift into a build or generation failure, so the on-disk layer is
// guarded automatically. Where the C struct has implicit alignment padding,
// the Go struct carries an explicit _Pad/Reserved field so the sequential
// marshal writes the correct bytes. mkfs/fsck/fuse consume the generated
// methods (often through thin adapter functions); no package keeps its own
// hand-rolled copy of a persisted struct's layout.
package briefs

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// ErrChecksumMismatch is returned when a stored CRC32C checksum does not
// match the computed value.
var ErrChecksumMismatch = errors.New("CRC32C checksum mismatch")

// Magic numbers for our filesystem structures.
const (
	MagicSuperblock = 0x504C434E // "PLCN"
	MagicInode      = 0x494E4F44 // "INOD"
	MagicTriePage   = 0x54524E50 // "TRNP"
	MagicTrieNode   = 0x54524E20 // "TRN " — legacy single-node blocks (briefs.h:801); no Go reader
	MagicJournal    = 0x4A4E4C5A // "JNLZ"
	MagicCheckpoint = 0x43485053 // "CHPS"
	MagicXattr      = 0x58415454 // "XATT" -- xattr block header magic

	// File mode constants. Not using the normal Go ones from io/fs because
	// they aren't what we need for something this low level.
	ModeTypeMask = 0170000
	ModeDir      = 0040000
	ModeFile     = 0100000
	ModeSymlink  = 0120000

	// Default values.
	DefaultBlockSize        = 4096
	DefaultInodeSize        = 512
	DefaultJournalMinBlocks = 64   // minimum journal size in blocks
	DefaultJournalMaxBlocks = 4096 // cap journal at 16 MiB

	// Journal flags. Not much here yet.
	JRN_FLAGS_NONE = 0
)

// Journal record types — mirrors briefs.h enum journal_record_type.
// These are used by fsck and mkfs to avoid magic numbers.
const (
	JRN_NONE = iota
	JRN_EXTENT_ALLOC
	JRN_EXTENT_FREE
	JRN_INODE_UPDATE
	JRN_INODE_ALLOC
	JRN_INODE_FREE
	JRN_TRIE_ALLOC
	JRN_DIR_UPDATE
	JRN_CHECKPOINT
	JRN_INODE_FULL
	JRN_SYMLINK_DATA
	JRN_XATTR_DATA
	// JRN_TRIE_PAGE (12) exists only on the unmerged kernel branch
	// wip/475-content-journaling, where it restores full trie page
	// contents during replay.  Mainline kernels never write it (their
	// JRN_END is 12), so reserving the number here changes nothing for
	// mainline images — but it means the value is already correct the day
	// that branch merges, instead of colliding silently with this
	// constant block's old JRN_END.  When the branch merges: add the
	// payload struct + replay handler here and in fuse/journal_replay.go's
	// applyRecord (which currently fails loudly on this type), and update
	// briefs_test.go's parity table.
	JRN_TRIE_PAGE
	JRN_END
)

// Trie, inode, extent, superblock and feature bits — mirrors the rest of
// briefs.h.
const (
	// Trie node types — mirrors briefs.h NODE_TYPE_* / NODE_STATUS_*
	NodeTypeFile   = 0x01
	NodeTypeDir    = 0x02
	NodeTypeInterm = 0x04
	NodeStatusLeaf = 0x08

	// Trie page constants — packed node pages (BrieFS >= 0.7.0)
	TrieSlotsPerBlock = 64
	TrieSlotBits      = 6
	TrieSlotMask      = (1 << TrieSlotBits) - 1
	TriePageVersion   = 1

	// Trie node flags — mirrors briefs.h NODE_FLAG_*
	NodeFlagDeleted = 0x00000004
	NodeFlagRoot    = 0x00000008

	// Inode flags
	InodeFlagIndexed    = 0x00000004
	InodeFlagInlineData = 0x00000008

	// User-visible inode flags stored in disk_inode.user_flags — mirrors
	// the kernel's BRIEFS_USER_FLAG_* (briefs.h:383-393), which are the UAPI
	// FS_*_FL values stored verbatim (so chattr/lsattr see them without
	// translation). Fuse's fileattr layer keeps FS_*_FL-named aliases for
	// the ioctl paths; the values are pinned here as the on-disk truth.
	UserFlagSync      uint32 = 0x00000008 // FS_SYNC_FL
	UserFlagImmutable uint32 = 0x00000010 // FS_IMMUTABLE_FL
	UserFlagAppend    uint32 = 0x00000020 // FS_APPEND_FL
	UserFlagNodump    uint32 = 0x00000040 // FS_NODUMP_FL
	UserFlagNoatime   uint32 = 0x00000080 // FS_NOATIME_FL
	UserFlagDirsync   uint32 = 0x00010000 // FS_DIRSYNC_FL
	UserFlagAll       uint32 = UserFlagSync | UserFlagImmutable | UserFlagAppend |
		UserFlagNodump | UserFlagNoatime | UserFlagDirsync

	// Extent flags — mirrors briefs.h BRIEFS_EXT_*.
	// A hole is indicated by Phys == 0, not by a flag.  BRIEFS_EXT_UNWRITTEN
	// marks fallocate()-allocated extents that have not yet been written to;
	// their blocks are zeroed on allocation and convert to ordinary data on the
	// first write.
	ExtentFlagUnwritten = 0x00000001

	// Superblock reserved area padding. Matches _BRIEFS_SUPER_RESERVED in
	// briefs.h in the kernel module.
	BrieFSSuperReserved = 624

	// Size of the superblock in bytes. This matches the expectation on the
	// C side of things. The golang side treating the superblock as being
	// 4096 bytes works and all, but it's better to have both sides of this
	// equation doing the same thing.
	BrieFSSuperSize = 1024

	// BrieFS max name length. Theoretically there's nothing keeping this
	// from being nearly infinite in length, but POSIX caps the name length
	// to 255.
	BrieFSMaxNameLen = 255

	// TrieSiblingMax caps every sibling-chain walk (kernel
	// BRIEFS_TRIE_SIBLING_MAX, briefs.h:744).  A healthy chain (children of
	// one node, at most 256 by byte_val) is far shorter, but a stale trie
	// with a back-edge in next_sibling would otherwise loop forever
	// reading pages with no way out; walkers abort instead.
	TrieSiblingMax = 1024

	// BrieFS xattr block version. Matches BRIEFS_XATTR_VERSION in the kernel.
	BrieFSXattrVersion = 2

	// BrieFS xattr block flags. Matches BRIEFS_XATTR_FLAG_CONT in the kernel.
	BrieFSXattrFlagCont = 0x00000001

	// Volume labels are straight up allocated 64 bytes, though. I don't
	// know if that's for a reason or what, but I don't care that much. This
	// const at least helps keep the magic numbers down.
	BrieFSVolLabelLen = 64

	// BrieFS version numbers for this version of briefs-utils.
	// Keep in lockstep with the same three numbers in the kernel
	// module's briefs.h (_BRIEFS_MAJOR_VER etc.): mkfs stamps them
	// into the superblock, and only the minor is enforced anywhere
	// (ReadSuperblock here, the mount gate in the kernel) -- the
	// major and patch are declaration-only.
	BrieFSMajorVersion = 0
	BrieFSMinorVersion = 9
	BrieFSPatchVersion = 8

	// feature_incompat bits (superblock FeatIncompat field). A clean break gates
	// the on-disk format: mkfs sets the bits for the features it writes;
	// ReadSuperblock rejects an image whose incompat bits are not all understood.
	// The v0.9.0 B+ tree extent index is the first one.
	FeatureIncompatBtree = 0x0000000000000001 // B+ tree extent index (v0.9.0)
	// Resize-campaign bits (kernel briefs_format.h; resize-tool-plan.md):
	// set only by the offline resize tool together with their explicit
	// superblock fields.
	FeatureIncompatDataStart uint64 = 0x0000000000000002 // explicit DataRegionStart
	FeatureIncompatITable2          = 0x0000000000000004 // inode table region 2
)

// constants for mkfs.briefs
const (
	MinInodes  = 100
	InodeAlign = 32
)

var VersionStr = fmt.Sprintf("v%d.%d.%d", BrieFSMajorVersion, BrieFSMinorVersion, BrieFSPatchVersion)

// Block layout constants - defines the order of metadata on disk
// Block 0: Superblock
// Block 1+: Inode bitmap
// Next:    Data bitmap
// Next:    Inode table
// Next:    EAT (extent allocation table) - reserved space
// Next:    Trie root header (first block of trie node pool)
// Next:    Trie node data blocks
// Next:    Data region
// Last:    Journal

// TrieMakeRef encodes a block number and slot index into a node reference.
func TrieMakeRef(block uint64, slot uint) uint64 {
	return (block << TrieSlotBits) | (uint64(slot) & TrieSlotMask)
}

// TrieRefBlock returns the block number encoded in a node reference.
func TrieRefBlock(ref uint64) uint64 {
	return ref >> TrieSlotBits
}

// TrieRefSlot returns the slot index encoded in a node reference.
func TrieRefSlot(ref uint64) uint {
	return uint(ref & TrieSlotMask)
}

// TrieRefIsNull reports whether a node reference is the null pointer.
func TrieRefIsNull(ref uint64) bool {
	return ref == 0
}

// DefaultJournalBlocks returns the default journal size for a volume with
// totalBlocks blocks.  The journal scales as max(64, totalBlocks / 4096),
// capped at DefaultJournalMaxBlocks (4096 = 16 MiB).  This keeps the journal
// at 64 blocks for volumes up to ~256K blocks (1 GiB) and grows it
// proportionally for larger volumes, so the ring does not fill under
// metadata-heavy workloads.
func DefaultJournalBlocks(totalBlocks uint64) uint64 {
	n := totalBlocks / 4096
	if n < DefaultJournalMinBlocks {
		n = DefaultJournalMinBlocks
	}
	if n > DefaultJournalMaxBlocks {
		n = DefaultJournalMaxBlocks
	}
	return n
}

// Keeping extents in the main briefs.go file for the time being, until there's
// more going on.

// Extent represents a file extent (32 bytes).
//
//go:briefs-disk size=32
type Extent struct {
	Offset uint64
	Phys   uint64
	Len    uint64
	Flags  uint32
	Pad    uint32
}

// ExtentChainHeaderSize is the size of the header in an extent chain block
// (next_overflow_block + num_extents_in_block + pad).
const ExtentChainHeaderSize = 16

// ExtentChainChecksumOffset is the byte offset of the checksum field within a
// 4096-byte metadata block (chain block historically; now also the B+ tree
// node). It follows the 16-byte header and 127 inline extents / leaf records.
const ExtentChainChecksumOffset = ExtentChainHeaderSize + 127*32 // 4080 for 4KiB blocks

// ReadChainChecksum reads the checksum field from a chain block buffer.
// blockSize is unused by the reader itself (the checksum sits at a fixed
// tail offset); it is retained so callers can pass the geometry they
// already hold, mirroring the writer's signature.
func ReadChainChecksum(buf []byte, blockSize uint64) uint64 {
	return binary.LittleEndian.Uint64(buf[ExtentChainChecksumOffset:])
}
