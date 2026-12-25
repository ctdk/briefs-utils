// Package briefs: journal write path.
//
// This is a Go port of the kernel journal.c write/sync/checkpoint paths
// (briefs_journal_init, __briefs_journal_write_record_locked,
// __briefs_journal_sync_locked, __briefs_journal_checkpoint_locked,
// briefs_journal_sync_superblock).  It produces journal records byte-for-byte
// compatible with the kernel's on-disk format so a volume written by the FUSE
// bridge can be mounted and replayed by the kernel module after a crash.
//
// Durability model: the kernel's "mark_buffer_dirty + lazy flush" becomes
// file.WriteAt into the backing file's page cache (the FUSE bridge also keeps
// a per-op block cache).  Standalone users (tests, fsck, mkfs) sync with
// file.Sync; the FUSE bridge installs WBFlusher, which uses
// sync_file_range over just the blocks written since the last flush.  The
// commit-before-flush ordering is preserved: a journal block is written and
// log_end advanced + the superblock persisted BEFORE the metadata referenced
// by the records is flushed, so replay can re-derive any metadata that did not
// reach disk.

package briefs

import (
	"fmt"
	"os"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

// Journal ring geometry bounds (match briefs_journal.h).
const (
	JournalBlockSize      = 4096
	JournalMinBlocks      = 4
	JournalMaxBlocks      = 65536
	JrnCheckpointInterval = 4096
)

// AllocatorSyncer is implemented by the FUSE bridge (and later fsck) to give
// the journal access to the in-memory allocators without creating an import
// cycle (briefs cannot import fuse).  It is optional: a nil syncer leaves the
// superblock free counts unchanged and skips the bitmap flush, which is fine
// for pure-writer tests that do not allocate.
type AllocatorSyncer interface {
	// RefreshFreeCounts updates the in-memory superblock's FreeDataBlks and
	// FreeInodes from the authoritative allocator free counts.  Cheap; no
	// disk I/O.  Called before persisting the superblock in Sync and
	// Checkpoint, mirroring briefs_journal_sync_superblock().
	RefreshFreeCounts()

	// SyncAllocators writes both (data and inode) allocator bitmap pools to
	// disk.  Expensive; called at checkpoint and by ordinary sync when the
	// pools are dirty, mirroring the kernel's briefs_alloc_sync() pair.
	// Without this, a back-pressure checkpoint
	// mid-burst advances log_start past the JRN_TRIE_ALLOC/JRN_INODE_ALLOC
	// records while the on-disk bitmap still fails to mark those blocks
	// allocated (generic/040/041 hardlink-storm family).
	SyncAllocators() error
}

// Journal mirrors struct briefs_journal (briefs_journal.h:24).  All ring
// state is protected by mu (j->write_lock).
type Journal struct {
	mu sync.Mutex

	sb        *SuperblockLayout
	file      *os.File
	blockSize uint64

	// Ring buffer state.
	curBlock               []byte // current 4096-byte journal block under construction
	blockSeq               uint32 // monotonic per-block sequence (cur_hdr->block_seq)
	writeOffset            uint64 // byte offset of next record within curBlock
	writePos               uint64 // journal block number curBlock will be written to
	syncedPos              uint64 // journal blocks before this are durably on disk
	journalStart           uint64
	journalEnd             uint64
	checkpointBlk          uint64
	checkpointSeq          uint64
	recordsSinceCheckpoint uint32
	// blocksSinceCheckpoint counts ring positions advanced (writePos moves)
	// since the last checkpoint.  It is the only discriminator between the
	// post-checkpoint EMPTY ring (logStart == logEnd == writePos, nothing
	// live) and a FULLY WRAPPED ring (same three field values, every block
	// live): on disk the two states are identical, so the sync-time
	// back-pressure needs this history.  Reset wherever logStart is reset.
	blocksSinceCheckpoint uint32
	dirty                 bool
	inCheckpoint          bool

	// inReplay is set during journal replay at mount. While set, WriteRecord
	// is a no-op: replay re-derives metadata from existing records and must
	// not append fresh records (e.g. the JRN_TRIE_ALLOC that trie_page_init
	// would otherwise log), which would advance write_pos into the range
	// still being replayed and clobber unprocessed records. Mirrors the
	// kernel's j->in_replay gating in briefs_trie_page_init/trie_free_node.
	inReplay bool

	allocSyncer AllocatorSyncer
	metaSyncer  MetaSyncer
	dataDrainer DataDrainer
	wbFlusher   WBFlusher
}

// NewJournal initializes a Journal from an already-loaded superblock and an
// open, read-write device file.  It reads journal geometry from the
// superblock; it does NOT replay (replay is the kernel's / fsck's job).  The
// caller owns sb and file; the Journal mutates sb in place and writes through
// file.
func NewJournal(sb *SuperblockLayout, file *os.File, blockSize uint64) (*Journal, error) {
	if sb == nil || file == nil {
		return nil, fmt.Errorf("briefs: new journal: nil sb or file")
	}
	if blockSize == 0 {
		blockSize = JournalBlockSize
	}
	j := &Journal{
		sb:            sb,
		file:          file,
		blockSize:     blockSize,
		journalStart:  sb.JournalOffset,
		journalEnd:    sb.JournalOffset + sb.JournalBlocks,
		checkpointBlk: sb.JournalOffset + sb.JournalBlocks - 1,
		checkpointSeq: sb.CheckpointSeq,
		writePos:      sb.JournalLogStart,
		syncedPos:     sb.JournalLogStart,
		curBlock:      make([]byte, JournalBlockSize),
	}
	if err := j.validate(); err != nil {
		return nil, err
	}
	j.initCurBlock(0)
	return j, nil
}

// SetAllocatorSyncer wires the allocator interface after construction (the
// FUSE bridge builds the Journal and allocators separately during Mount).
func (j *Journal) SetAllocatorSyncer(s AllocatorSyncer) { j.allocSyncer = s }

// MetaSyncer drains deferred metadata blocks at commit time.  The FUSE bridge
// keeps metadata blocks in daemon memory between ops (the analog of the
// kernel's pinned, not-yet-dirty buffer heads); the journal calls SyncMeta
// after persisting the commit point so the blocks reach the device page cache
// only after the records that justify them are durable (kernel parity:
// briefs_journal_flush_owned after the log_end persist).  Writes only -- the
// enclosing sync's device sync flushes them.
type MetaSyncer interface {
	SyncMeta() error
}

// SetMetaSyncer wires the deferred-metadata drain after construction.
func (j *Journal) SetMetaSyncer(s MetaSyncer) { j.metaSyncer = s }

// DataDrainer flushes buffered extent-op data before the commit point.  The
// FUSE bridge writes new data and btree node blocks to the device page cache
// and defers their journal sync (kernel parity: the buffered-write path only
// appends records — the JRN_EXTENT_ALLOC sites in btree.c — and the journal
// syncs solely on explicit fsync/sync_fs, which drain the data first,
// file.c:103-180).  The commit point below publishes those ops' INODE_FULL
// snapshots, and replay trusts the btree root pointers without re-deriving
// node contents, so the new blocks must reach the disk BEFORE log_end
// advances.  The bridge's implementation is flag-gated: a no-op when no
// buffered extent op is pending.
type DataDrainer interface {
	DrainPendingData() error
}

// SetDataDrainer wires the pre-commit data drain after construction.
func (j *Journal) SetDataDrainer(s DataDrainer) { j.dataDrainer = s }

// WBFlusher flushes the caller's tracked page-cache writes to writeback
// completion.  The FUSE bridge implements it over BlockDevice.FlushPendingWB
// (sync_file_range over just the blocks written since the last flush) so
// journal-commit barriers drain targeted ranges instead of whole-device
// fsyncs — the 2026-09 fuse 63-HANG family was one device cache flush per
// commit taking seconds on the VM's virtio disk.  Standalone users (tests,
// fsck, mkfs) leave it nil and get the previous whole-file Sync behavior.
type WBFlusher interface {
	FlushWB() error
	// KickWB starts writeback of the tracked blocks WITHOUT waiting for it
	// (the bridge's over-cap path).  The journal uses it where the kernel
	// would leave a dirty page to its own writeback and never wait.
	KickWB() error
}

// SetWBFlusher wires the targeted writeback flush after construction.
func (j *Journal) SetWBFlusher(f WBFlusher) { j.wbFlusher = f }

// kickWB starts writeback of the caller's tracked page-cache writes without
// waiting for completion.  Kernel parity for the checkpoint's data half:
// __briefs_journal_checkpoint_locked (journal.c:705) flushes only the
// journal-owned metadata buffers and the allocator bitmaps — user data is
// left to the kernel's own dirty-page writeback, and nothing waits for it.
func (j *Journal) kickWB() error {
	if j.wbFlusher == nil {
		return nil
	}
	if err := j.wbFlusher.KickWB(); err != nil {
		return fmt.Errorf("briefs: kick tracked writeback: %w", err)
	}
	return nil
}

// syncWB drains the caller's page-cache writes to writeback completion: the
// bridge-side equivalent of the kernel's sync_dirty_buffer() flush of dirty
// metadata buffers at commit, NOT the whole-device fsync the old
// j.file.Sync() issued.  Writeback-complete is durable under the crash model
// (kill -9 loses the page cache, not the device cache); the bridge issues one
// device flush per fsync and at unmount for power-fail parity.
func (j *Journal) syncWB() error {
	if j.wbFlusher != nil {
		if err := j.wbFlusher.FlushWB(); err != nil {
			return fmt.Errorf("briefs: flush tracked writeback: %w", err)
		}
		return nil
	}
	return j.file.Sync()
}

// writeThrough writes data at off and waits for its writeback to complete:
// WriteAt + sync_file_range(WAIT_BEFORE|WRITE|WAIT_AFTER).  The kernel writes
// journal and superblock blocks via mark_buffer_dirty and completes each at
// commit with sync_dirty_buffer (journal.c:426 comment); the bridge has no
// buffer cache, so the equivalent is a write whose writeback is waited for.
// sync_file_range deliberately does NOT flush the device cache (unlike
// RWF_SYNC/RWF_DSYNC pwritev2, which the kernel routes through
// vfs_fsync_range → blkdev_issue_flush).  Platforms without sync_file_range
// fall back to WriteAt + whole-file Sync.
func (j *Journal) writeThrough(off int64, data []byte) error {
	if len(data) == 0 {
		return nil
	}
	if _, err := j.file.WriteAt(data, off); err != nil {
		return err
	}
	err := unix.SyncFileRange(int(j.file.Fd()), off, int64(len(data)),
		unix.SYNC_FILE_RANGE_WAIT_BEFORE|unix.SYNC_FILE_RANGE_WRITE|unix.SYNC_FILE_RANGE_WAIT_AFTER)
	if err == nil {
		return nil
	}
	if err != syscall.ENOSYS && err != syscall.EINVAL {
		return err
	}
	if serr := j.file.Sync(); serr != nil {
		return fmt.Errorf("write-through (sync fallback): %w", serr)
	}
	return nil
}

func (j *Journal) validate() error {
	if j.journalEnd <= j.journalStart {
		return fmt.Errorf("briefs: invalid journal geometry [start=%d end=%d)",
			j.journalStart, j.journalEnd)
	}
	n := j.journalEnd - j.journalStart
	if n < JournalMinBlocks {
		return fmt.Errorf("briefs: journal too small (%d blocks, min %d)", n, JournalMinBlocks)
	}
	if n > JournalMaxBlocks {
		return fmt.Errorf("briefs: journal too large (%d blocks, max %d)", n, JournalMaxBlocks)
	}
	return nil
}

// initCurBlock resets curBlock to a fresh journal block header with the given
// sequence number.
func (j *Journal) initCurBlock(seq uint32) {
	clear(j.curBlock[:])
	MarshalJournalBlockHeader(j.curBlock, JournalBlockHeader{
		Magic:    MagicJournal,
		BlockSeq: seq,
		// record_count at 8 = 0, reserved at 12 = 0
	})
	j.blockSeq = seq
	j.writeOffset = JournalBlockHdrSize
}

// nextBlock advances a journal block number, wrapping at journalEnd.
func (j *Journal) nextBlock(cur uint64) uint64 {
	return NextRingBlock(cur, j.journalStart, j.journalEnd-j.journalStart)
}

// writeBlock writes a 4096-byte block at the given journal block number
// (absolute).  The write goes into the backing file's page cache; durability
// is provided by the caller's subsequent Sync/Checkpoint.
func (j *Journal) writeBlock(block uint64, data []byte) error {
	if block < j.journalStart || block >= j.journalEnd {
		return fmt.Errorf("briefs: journal write out of range (block=%d, [%d,%d))",
			block, j.journalStart, j.journalEnd)
	}
	off := int64(block * j.blockSize)
	// Write-through: the block must be writeback-complete before the commit
	// point (log_end) advances past it, so replay never trusts a record whose
	// block is still only in the page cache.  The kernel gets this ordering
	// from sync_dirty_buffer over [sync_start, sync_end] at commit.
	if err := j.writeThrough(off, data); err != nil {
		return fmt.Errorf("briefs: write journal block %d: %w", block, err)
	}
	return nil
}

// writeRecordLocked appends a record to curBlock, flushing and advancing the
// ring when it does not fit.  Caller must hold j.mu.  Mirrors
// __briefs_journal_write_record_locked (journal.c:226).
func (j *Journal) writeRecordLocked(typ uint32, data []byte) error {
	if typ <= JRN_NONE || typ >= JRN_END {
		return fmt.Errorf("briefs: invalid journal record type %d", typ)
	}
	if len(data) == 0 {
		return fmt.Errorf("briefs: empty journal record data")
	}
	total := uint32(JournalRecordHdrSize) + uint32(len(data))

	if j.writeOffset+uint64(total) > JournalBlockSize {
		// Flush current block, advance write position.
		if err := j.writeBlock(j.writePos, j.curBlock); err != nil {
			return err
		}
		j.writePos = j.nextBlock(j.writePos)
		j.blocksSinceCheckpoint++
		// Never clobber the checkpoint block.
		if j.writePos == j.checkpointBlk {
			j.writePos = j.nextBlock(j.writePos)
			j.blocksSinceCheckpoint++
		}
		j.initCurBlock(j.blockSeq + 1)
		// curBlock is now empty; the flushed block lives only in the page
		// cache until the next Sync.  Mirror the kernel's post-flush state so
		// the back-pressure checkpoint below sees nothing pending.
		j.dirty = false

		// Back-pressure: ring completely full.  write_pos == log_start only
		// holds when the ring has wrapped full (an empty ring has
		// next_block(write_pos) != write_pos).  Force a checkpoint to retire
		// the tail instead of overwriting live records.
		if j.writePos == j.sb.JournalLogStart {
			// dirty is false here (the flush above reset it), so the
			// pending-flush inside the checkpoint is a no-op; the record
			// appends into the fresh curBlock after the retire.
			if err := j.checkpointLocked(true); err != nil {
				return fmt.Errorf("briefs: back-pressure checkpoint: %w", err)
			}
			// A ring with >=2 usable blocks is now clear.  A degenerate
			// 1-block ring stays collidable; refuse rather than corrupt.
			if j.nextBlock(j.writePos) == j.sb.JournalLogStart {
				return fmt.Errorf("briefs: journal ring exhausted (size=%d blocks)",
					j.journalEnd-j.journalStart)
			}
		}
	}

	// Append record header + data.
	off := j.writeOffset
	rh := RecordHeader{
		Type:     typ,
		DataLen:  uint32(len(data)),
		Checksum: ComputeJournalRecordChecksum(typ, 0, data),
	}
	rhBytes, _ := rh.MarshalBinary()
	copy(j.curBlock[off:], rhBytes)
	copy(j.curBlock[off+JournalRecordHdrSize:], data)

	j.writeOffset += uint64(total)
	// Increment the block's record_count.
	bh := ParseJournalBlockHeader(j.curBlock)
	bh.RecordCount++
	MarshalJournalBlockHeader(j.curBlock, bh)
	j.dirty = true
	j.recordsSinceCheckpoint++
	return nil
}

// WriteRecord is the public entry: it serializes writers on j.mu then appends
// the record.  Mirrors briefs_journal_write_record (journal.c:347).
func (j *Journal) WriteRecord(typ uint32, data []byte) error {
	if j == nil {
		return fmt.Errorf("briefs: write record on nil journal")
	}
	// Replay re-derives metadata from existing records; it must not append
	// new ones (see the inReplay field comment).
	if j.inReplay {
		return nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.writeRecordLocked(typ, data)
}

// Sync flushes the current journal block to disk, commits log_end in the
// superblock, then flushes metadata.  If checkpoint is true and enough records
// have accumulated, a periodic checkpoint follows.  Mirrors
// __briefs_journal_sync_locked (journal.c:2048) with commit-before-flush.
func (j *Journal) Sync(checkpoint bool) error {
	if j == nil {
		return nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.syncLocked(checkpoint)
}

func (j *Journal) syncLocked(checkpoint bool) error {
	if !j.dirty {
		return nil
	}

	// Back-pressure: if the current block is also the oldest uncheckpointed
	// block, retire it first (journal.c:2476).  writePos == logStart is true
	// both for a fully wrapped ring (checkpoint required: the block about to
	// be written is the oldest live one) and for the post-checkpoint EMPTY
	// ring (writePos never moved past logStart, so the block at writePos was
	// already retired by that checkpoint).  The kernel takes this path in the
	// empty state too, which is harmless there because the kernel only syncs
	// the journal on explicit fsync/sync_fs/DIRSYNC (dir.c:25 rejects
	// per-create syncs as far too slow).  The bridge coalesces writes between
	// commits, so an empty-ring checkpoint would add a full checkpoint to an
	// otherwise cheap commit -- the fuse 63-HANG throughput family.  Gate on
	// blocksSinceCheckpoint: 0 positions advanced since the last checkpoint
	// means the ring is empty and the write is safe.
	if !j.inCheckpoint && j.writePos == j.sb.JournalLogStart &&
		j.blocksSinceCheckpoint > 0 {
		j.inCheckpoint = true
		// flushPending=false: with a full ring, writePos == logStart is the
		// oldest live block; retire first, write the pending block after.
		err := j.checkpointLocked(false)
		j.inCheckpoint = false
		if err != nil {
			return err
		}
		if !j.dirty {
			return nil
		}
	}

	// Write the current block and advance.
	if err := j.writeBlock(j.writePos, j.curBlock); err != nil {
		return err
	}
	j.writePos = j.nextBlock(j.writePos)
	j.blocksSinceCheckpoint++
	if j.writePos == j.checkpointBlk {
		j.writePos = j.nextBlock(j.writePos)
		j.blocksSinceCheckpoint++
	}
	j.initCurBlock(j.blockSeq + 1)
	j.dirty = false

	// Pre-commit data drain: buffered extent ops leave new data and btree
	// node blocks in the device page cache with their journal sync deferred
	// (kernel parity: records-only buffered writes, btree.c).  The commit
	// point below publishes their INODE_FULL snapshots, and replay trusts
	// the btree root pointers without re-deriving node contents — so those
	// blocks must be durable BEFORE log_end advances (the kernel gets this
	// ordering from fsync's file_write_and_wait_range preceding the journal
	// sync, file.c:103-180).
	if j.dataDrainer != nil {
		if err := j.dataDrainer.DrainPendingData(); err != nil {
			return fmt.Errorf("briefs: drain pending data: %w", err)
		}
	}

	// Commit point: advance log_end and persist the superblock BEFORE the
	// metadata flush.  Replay is idempotent, so committing before the flush
	// is safe (journal.c:2105-2118).
	j.sb.JournalLogEnd = j.writePos
	if err := j.syncSuperblock(); err != nil {
		return fmt.Errorf("briefs: persist journal tail: %w", err)
	}

	// Deferred metadata: the bridge holds metadata blocks in daemon memory
	// between ops (no per-op flush -- kernel parity, where metadata buffers
	// stay pinned and not-yet-dirty until the journal sync).  The commit
	// point is persisted above, so the records justifying these blocks are
	// durable; write them to the device page cache now (kernel parity:
	// briefs_journal_flush_owned after the commit).  Writes only -- the
	// single device Sync below flushes them.  SyncMeta also applies the
	// block frees deferred at op time, so it must run BEFORE the allocator
	// persist below: the bitmap must not call a block free while the drain
	// has yet to remove its old references from the on-disk structure
	// (generic/040/041 family).
	if j.metaSyncer != nil {
		if err := j.metaSyncer.SyncMeta(); err != nil {
			return fmt.Errorf("briefs: sync deferred metadata: %w", err)
		}
	}

	// Allocator bitmaps are metadata the kernel's sync_blockdev would flush
	// at journal-sync time (its bitmap buffers sit dirty in the buffer
	// cache); the bridge keeps the bitmaps in memory, so write the changed
	// pool blocks here, after the deferred-metadata drain and before the
	// single device Sync below.  Without this a crash left stale on-disk
	// bitmaps (superblock free counts refreshed from the in-memory
	// allocators, pool blocks not) and only replay could reconcile them --
	// the old code masked this by full-checkpointing every op, whose
	// SyncAllocators wrote the pools as a side effect.
	if j.allocSyncer != nil {
		if err := j.allocSyncer.SyncAllocators(); err != nil {
			return fmt.Errorf("briefs: sync allocators: %w", err)
		}
	}

	// Metadata flush (= sync_blockdev, targeted): the deferred-metadata drain
	// and allocator persist above wrote blocks into the page cache; complete
	// their writeback (syncWB → the bridge's tracked-block sync_file_range,
	// or whole-file Sync for standalone users).  The old j.file.Sync() here
	// was a whole-device fsync per commit — the fsync-path hang family.
	if err := j.syncWB(); err != nil {
		return fmt.Errorf("briefs: metadata flush: %w", err)
	}
	j.syncedPos = j.writePos

	// Periodic checkpoint (journal.c:2189).
	if checkpoint && j.recordsSinceCheckpoint >= JrnCheckpointInterval {
		if err := j.checkpointLocked(true); err != nil {
			return fmt.Errorf("briefs: periodic checkpoint: %w", err)
		}
	}
	// Back-pressure after advance (journal.c:2202).
	if !j.inCheckpoint && j.nextBlock(j.writePos) == j.sb.JournalLogStart {
		j.inCheckpoint = true
		err := j.checkpointLocked(true)
		j.inCheckpoint = false
		if err != nil {
			return fmt.Errorf("briefs: back-pressure checkpoint: %w", err)
		}
	}
	return nil
}

// Checkpoint flushes all pending records, syncs the allocator bitmaps, writes
// a JRN_CHECKPOINT record, and advances log_start to write_pos so the retired
// records are no longer needed for replay.  Mirrors
// __briefs_journal_checkpoint_locked (journal.c:366).
func (j *Journal) Checkpoint() error {
	if j == nil {
		return nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.checkpointLocked(true)
}

// WriteCheckpointBlock builds a checkpoint journal block in buf: a 16-byte
// journal block header (magic=MagicCheckpoint, the given block_seq,
// record_count=1), a single JRN_CHECKPOINT record header carrying a CRC32C
// over type+flags+payload, and the marshaled Checkpoint payload. The caller
// allocates buf (at least the journal block size) and writes it to the
// checkpoint block location (journal_offset + journal_blocks - 1).
//
// This is the single source of the checkpoint framing shared by the journal
// runtime (checkpointLocked), fsck (writeCheckpoint), and mkfs. It replaces
// the hand-rolled block/record header puts that had drifted across the three
// callers, and routes the framing through the generated
// JournalBlockHeader/RecordHeader marshalers so the layout cannot drift from
// the on-disk codec.
func WriteCheckpointBlock(buf []byte, blockSeq uint32, cp *Checkpoint) error {
	MarshalJournalBlockHeader(buf, JournalBlockHeader{
		Magic:       MagicCheckpoint,
		BlockSeq:    blockSeq,
		RecordCount: 1,
	})

	cpBytes, err := cp.MarshalBinary()
	if err != nil {
		return fmt.Errorf("marshal checkpoint: %w", err)
	}

	rh := RecordHeader{
		Type:     JRN_CHECKPOINT,
		Flags:    JRN_FLAGS_NONE,
		DataLen:  uint32(len(cpBytes)),
		Checksum: ComputeJournalRecordChecksum(JRN_CHECKPOINT, JRN_FLAGS_NONE, cpBytes),
	}
	rhBytes, _ := rh.MarshalBinary()
	recOff := uint64(JournalBlockHdrSize)
	copy(buf[recOff:], rhBytes)
	copy(buf[recOff+JournalRecordHdrSize:], cpBytes)
	return nil
}

// checkpointLocked retires the live region [logStart, logEnd) by flushing
// metadata, persisting allocator bitmaps, writing a checkpoint block, and
// setting logStart = logEnd = writePos.  flushPending selects whether
// records still sitting in curBlock are committed first (journal.c:374).
// The sync-time back-pressure caller passes false: when the ring is FULL,
// writePos == logStart is the oldest LIVE block, and an inner sync there
// would overwrite records whose metadata this checkpoint has not flushed
// yet -- retire first, and let the caller's outer syncLocked write the
// pending block into the now-retired position afterwards.
func (j *Journal) checkpointLocked(flushPending bool) error {
	// Flush any pending records first (journal.c:374).
	if flushPending && j.dirty {
		if err := j.syncLocked(true); err != nil {
			return err
		}
	}

	// Kick the tracked page-cache writes instead of waiting for them
	// (journal.c:394's "flush all dirty metadata buffers" covers only the
	// metadata the checkpoint retires records for; the kernel never waits
	// for user data at checkpoint — it is left to dirty-page writeback).
	// Retiring JRN_EXTENT_ALLOC/INODE_FULL records while their data and
	// btree blocks are merely in the page cache is safe under the crash
	// model: the blocks were WriteAt'd the moment they were noted, kill -9
	// keeps the kernel page cache, and power-fail durability is promised
	// only at fsync and unmount, which still wait.  The old WAIT here
	// stalled every ring wrap behind up to pendingWritebackCap (32 MB) of
	// mixed data+metadata writeback under j.mu; with ~5 records per
	// buffered extent add the wrap fires every few hundred fragmented
	// writes, and those stalls were the dominant per-op cost of
	// generic/074 (900s+ for a workload the write path itself finishes in
	// seconds).  The allocator pools below are still flushed with a wait —
	// only the blocks SyncAllocators just wrote remain in the set after
	// the kick, so that wait is a handful of blocks, not the data set.
	if err := j.kickWB(); err != nil {
		return fmt.Errorf("briefs: checkpoint writeback kick: %w", err)
	}
	if j.allocSyncer != nil {
		if err := j.allocSyncer.SyncAllocators(); err != nil {
			return fmt.Errorf("briefs: sync allocators: %w", err)
		}
		// The checkpoint block snapshots the allocator pools (free counts,
		// trie root); those pool blocks must be durable BEFORE the checkpoint
		// block is written, or a crash after the checkpoint leaves it
		// referencing pool blocks whose old contents are still on disk.  The
		// old code ordered this correctly only by accident: its whole-device
		// Sync below flushed pools and checkpoint block together, after.
		if err := j.syncWB(); err != nil {
			return fmt.Errorf("briefs: checkpoint allocator flush: %w", err)
		}
	}

	// Refresh superblock free counts from the authoritative allocators
	// (journal.c:442).
	if j.allocSyncer != nil {
		j.allocSyncer.RefreshFreeCounts()
	}

	// Build the checkpoint record in a fresh block.
	cpBuf := make([]byte, JournalBlockSize)

	curBh := ParseJournalBlockHeader(j.curBlock)
	cp := &Checkpoint{
		Seq:            j.checkpointSeq + 1,
		RecordCount:    curBh.RecordCount,
		LogSequenceEnd: j.writePos,
		TrieRootNode:   j.sb.TrieRootBlock,
		FreeDataCount:  j.sb.FreeDataBlks,
		FreeInodeCount: j.sb.FreeInodes,
	}
	if err := WriteCheckpointBlock(cpBuf, j.blockSeq, cp); err != nil {
		return err
	}

	if err := j.writeBlock(j.checkpointBlk, cpBuf); err != nil {
		return fmt.Errorf("briefs: write checkpoint block: %w", err)
	}

	j.checkpointSeq = cp.Seq
	j.sb.CheckpointSeq = j.checkpointSeq
	j.sb.JournalLogStart = j.writePos
	j.sb.JournalLogEnd = j.writePos
	// Do NOT clear j.dirty here: with flushPending=false the pending block
	// is still unwritten (the sync-time back-pressure retires first, then
	// the caller's outer syncLocked writes it into the retired position);
	// clearing dirty would drop those records.  Every flushPending=true
	// path already cleared it via the inner syncLocked (which wrote the
	// pending block before we got here).
	j.recordsSinceCheckpoint = 0
	j.blocksSinceCheckpoint = 0

	// The checkpoint block itself was written write-through above and the
	// allocator pools were flushed before it, so no barrier is needed here;
	// persist the updated superblock (free counts + new log boundaries).
	return j.syncSuperblock()
}

// syncSuperblock persists the in-memory superblock back to block 0, after
// refreshing free counts from the allocators.  Mirrors
// briefs_journal_sync_superblock (journal.c:799).
func (j *Journal) syncSuperblock() error {
	if j.allocSyncer != nil {
		j.allocSyncer.RefreshFreeCounts()
	}
	buf := make([]byte, j.blockSize)
	data, err := j.sb.MarshalBinary()
	if err != nil {
		return fmt.Errorf("briefs: marshal superblock: %w", err)
	}
	copy(buf, data)
	// Write-through: the superblock write IS the commit point (log_end /
	// checkpoint state), so it must not sit in the page cache while replay
	// could act on it.  The old file.Sync() here was a whole-device fsync
	// per commit — the 521/522/642/748/750 fsync-path hang family.
	if err := j.writeThrough(0, buf); err != nil {
		return fmt.Errorf("briefs: write superblock: %w", err)
	}
	return nil
}

// Close flushes any pending records.  Callers that want a clean unmount
// (log_start == log_end, nothing to replay on next mount) must call
// Checkpoint before Close — mirroring the kernel's put_super
// always-checkpoint-at-unmount (commit f8ef293).
func (j *Journal) Close() error {
	if j == nil {
		return nil
	}
	if j.dirty {
		if err := j.Sync(false); err != nil {
			return err
		}
	}
	return nil
}

// Dirty reports whether the journal has uncommitted records.  Test helper.
func (j *Journal) Dirty() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.dirty
}

// Label returns the volume label from the in-memory superblock under the
// journal lock (the reader side of the kernel's lock_buffer(sb_bh) pairing
// around sb->label access, file.c:287/:317).
func (j *Journal) Label() [BrieFSVolLabelLen]byte {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.sb.Label
}

// UpdateLabel replaces the volume label in the in-memory superblock and
// persists block 0, all under the journal lock — the same serialization the
// kernel gets from lock_buffer(sb_bh) in FS_IOC_SETFSLABEL (file.c:317).
// The label is not journaled: the kernel memcpy's it into the locked sb
// buffer and syncs that buffer directly, and the bridge matches (a torn
// label against a concurrent checkpoint is cosmetic — a 64-byte display
// field, never parsed structurally — and the next sync rewrites it whole).
func (j *Journal) UpdateLabel(label [BrieFSVolLabelLen]byte) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.sb.Label = label
	return j.syncSuperblock()
}
