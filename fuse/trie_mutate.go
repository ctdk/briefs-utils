// Package fuse: directory trie mutation (insert / remove / update).
//
// This is a Go port of the kernel's trie.c (briefs_trie_insert:605,
// briefs_trie_remove:803, briefs_trie_update_entry:724, trie_split_leaf:519,
// trie_link_child:177, briefs_trie_create_child:227) and trie_page.c
// (briefs_trie_alloc_node:553, briefs_trie_free_node:711,
// briefs_trie_page_init:240, briefs_trie_node_store_name:664).  It produces
// on-disk trie pages byte-compatible with the kernel so a FUSE-written volume
// mounts and replays under the kernel module.
//
// BrieFS has no buffer cache, so the kernel's "mark_buffer_dirty + lazy
// writeback" becomes direct WriteBlock into the backing file's page cache,
// and the kernel's sync_dirty_buffer in briefs_trie_page_init becomes the
// deferred-metadata drain at the next journal sync, so a freshly allocated
// trie page is writeback-complete before any later journal record that
// traverses into it can be committed (the generic/065 bad-magic family).
//
// All slot/page reads and writes go through the shared briefs.TrieSlot /
// briefs.TriePage codec (briefs/trie_disk.go). Mutations load a *TrieSlot /
// *TriePage struct, edit its fields, and write it back into the page buffer
// with putSlot / putPage before the buffer is persisted -- there is no
// hand-written field-offset arithmetic here.

package fuse

import (
	"fmt"
	"syscall"

	"github.com/ctdk/briefs-utils/briefs"
)

// triePageDataEnd is the byte offset where the name heap begins growing
// downward: 20-byte page header + 64 slots of 36 bytes = 2324.
func triePageDataEnd() uint16 {
	return uint16(briefs.TriePageHeaderSize + briefs.TrieSlotsPerBlock*briefs.TrieSlotSize)
}

// putPage writes the trie page header back into buf. The header was just read
// from the same buffer, so the only failure mode (out-of-range) is impossible;
// this mirrors the old infallible pageSet* byte writes.
func putPage(buf []byte, pg *briefs.TriePage) {
	if err := briefs.WriteTriePage(buf, pg); err != nil {
		panic("trie: putPage " + err.Error())
	}
}

// putSlot writes a trie slot back into buf at the given slot index. The slot
// index is always valid (it was just read from the same buffer), so the only
// failure mode (out-of-range) is impossible -- this mirrors the old
// infallible slotSet* byte writes, which would panic on the same out-of-range
// slice access.
func putSlot(buf []byte, slot uint, s *briefs.TrieSlot) {
	if err := briefs.WriteTrieSlot(buf, slot, s); err != nil {
		panic("trie: putSlot " + err.Error())
	}
}

// triePageAllocSlot finds the first free slot (bit set in free_slots), clears
// it, bumps live_count, and returns the slot index. Returns ok=false if full.
func triePageAllocSlot(pg *briefs.TriePage) (uint, bool) {
	for slot := uint(0); slot < briefs.TrieSlotsPerBlock; slot++ {
		if pg.FreeSlots&(1<<slot) != 0 {
			pg.FreeSlots &^= 1 << slot
			pg.LiveCount++
			return slot, true
		}
	}
	return 0, false
}

// triePageHasNameHeap reports whether the page can fit a name entry of
// nameSize bytes (name_len + 2) in the heap.
func triePageHasNameHeap(pg *briefs.TriePage, blockSize uint64, nameSize uint16) bool {
	if nameSize == 0 {
		return true
	}
	return uint64(pg.FreeNameOff)+uint64(nameSize) <= blockSize-uint64(triePageDataEnd())
}

// triePageCompactNames reclaims dead name-heap space on a trie page.  A port
// of trie_page_compact_names (trie_page.c:427).
//
// The name heap is a bump allocator whose high-water mark (FreeNameOff) grows
// from the end of the block toward the slot array and is never decremented when
// a node is freed: trieFreeNode zeroes the freed slot (clearing its
// NameOffset/NameLen) but leaves its name bytes orphaned above the live names.
// Under create/delete-heavy directories (e.g. generic/007's nametest churn) the
// heap fills with dead space from freed nodes while only a handful of names
// stay live, until a fresh allocation fails ENOSPC even though most of the heap
// is unused.
//
// Compaction rewrites every live node's name compactly from the end of the
// block, reclaiming all dead space, and resets FreeNameOff to the live total.
// Only the name heap is repacked; node references (block, slot) and trie
// structure are untouched.  The compacted layout is persisted by the caller
// (saveBlock) regardless of whether the triggering allocation ultimately
// succeeds — the compacted heap is a valid state either way.  Reports whether
// the page was compacted; on any anomaly (corrupt node) it aborts without
// modifying the page so the caller's ENOSPC surfaces a real error rather than
// scrambling the heap.
func triePageCompactNames(buf []byte, pg *briefs.TriePage) bool {
	blockSize := uint64(len(buf))
	oldOff := pg.FreeNameOff
	if oldOff == 0 {
		return false
	}
	liveSlots := ^pg.FreeSlots

	// Pass 1: copy each live node's name into the scratch buffer, in slot
	// order.  A freed slot (bit set in FreeSlots) was zeroed and has
	// NameOffset == 0; its orphaned name bytes are the dead space skipped
	// here and reclaimed below.  A live INTERM-only node also has
	// NameOffset == 0 (it stores no name) and is skipped.  Validate each
	// name against the heap bounds; on any anomaly abort without modifying
	// the page.
	tmp := make([]byte, oldOff)
	tmpUsed := uint16(0)
	for slot := uint(0); slot < briefs.TrieSlotsPerBlock; slot++ {
		if liveSlots&(1<<slot) == 0 {
			continue // free slot
		}
		n, err := briefs.ReadTrieSlot(buf, slot)
		if err != nil {
			return false
		}
		noff, nlen := n.NameOffset, n.NameLen
		if noff == 0 || nlen == 0 {
			continue // live node without a stored name
		}
		if uint64(noff) > uint64(oldOff) || uint64(nlen) > uint64(noff) ||
			uint64(tmpUsed)+uint64(nlen) > uint64(oldOff) {
			return false // corrupt heap; leave untouched
		}
		nameStart := int(blockSize) - int(noff)
		copy(tmp[tmpUsed:], buf[nameStart:nameStart+int(nlen)])
		tmpUsed += nlen
	}

	// Pass 2: rewrite the names compactly from the end of the block,
	// re-iterating in the same slot order so each name is read from its
	// scratch-buffer position.  The compact region lies within the old
	// heap, but writes draw from the scratch buffer, so no live name is
	// clobbered before it is copied.
	tmpUsed = 0
	newOff := uint16(0)
	for slot := uint(0); slot < briefs.TrieSlotsPerBlock; slot++ {
		if liveSlots&(1<<slot) == 0 {
			continue
		}
		n, err := briefs.ReadTrieSlot(buf, slot)
		if err != nil {
			return false
		}
		noff, nlen := n.NameOffset, n.NameLen
		if noff == 0 || nlen == 0 {
			continue
		}
		newOff += nlen
		n.NameOffset = newOff
		putSlot(buf, slot, n)
		nameStart := int(blockSize) - int(newOff)
		copy(buf[nameStart:], tmp[tmpUsed:tmpUsed+nlen])
		tmpUsed += nlen
	}

	pg.FreeNameOff = newOff
	return true
}

// triePageAllocName allocates name-heap space for a node, reusing an existing
// allocation if it is large enough.  Sets the node's name_offset and name_len.
// On a full heap it first compacts dead name space (triePageCompactNames) and
// retries, mirroring trie_page_alloc_name (trie_page.c:510); reports whether
// compaction rewrote the page (the compacted layout must be persisted even
// when the allocation still fails).  Returns ENOSPC only when the heap is
// genuinely full of live names.
func (b *BrieFS) triePageAllocName(buf []byte, pg *briefs.TriePage, slot *briefs.TrieSlot, nameLen int) (bool, error) {
	if nameLen == 0 {
		return false, nil
	}
	if nameLen > briefs.BrieFSMaxNameLen {
		return false, syscall.ENAMETOOLONG
	}
	nameSize := uint16(nameLen + 2)
	// Reuse an existing allocation that is large enough.
	if slot.NameOffset > 0 && slot.NameLen >= nameSize {
		return false, nil
	}
	if uint64(pg.FreeNameOff)+uint64(nameSize) > uint64(len(buf))-uint64(triePageDataEnd()) {
		// Heap full against the slot array.  FreeNameOff is a monotonic
		// high-water mark never decremented on free, so freed nodes'
		// name bytes accumulate as dead space.  Compact the heap to
		// reclaim it, then recheck; if still no room, the heap is
		// genuinely full of live names.
		compacted := triePageCompactNames(buf, pg)
		if uint64(pg.FreeNameOff)+uint64(nameSize) > uint64(len(buf))-uint64(triePageDataEnd()) {
			return compacted, syscall.ENOSPC
		}
	}
	newOff := pg.FreeNameOff + nameSize
	pg.FreeNameOff = newOff
	slot.NameOffset = newOff
	slot.NameLen = nameSize
	return false, nil
}

// addPartial adds a block to the partial-page pool (deduped).
func (b *BrieFS) addPartial(block uint64) {
	for _, e := range b.triePartials {
		if e == block {
			return
		}
	}
	b.triePartials = append(b.triePartials, block)
}

// removePartial removes a block from the partial-page pool.
func (b *BrieFS) removePartial(block uint64) {
	out := b.triePartials[:0]
	for _, e := range b.triePartials {
		if e != block {
			out = append(out, e)
		}
	}
	b.triePartials = out
}

// triePageInit allocates a fresh data block, formats it as a trie page with
// slot 0 holding the requested node, journals JRN_TRIE_ALLOC, makes it
// durable, and adds it to the partial pool.  Returns the node ref (slot 0).
func (b *BrieFS) triePageInit(depth, byteVal, nodeType uint8) (uint64, error) {
	// During journal replay, reuse a trie block pass 1 reserved from a
	// JRN_TRIE_ALLOC record instead of re-allocating from the data
	// allocator.  Re-allocating would (a) ENOSPC on a full fs — the
	// recorded blocks are reserved and thus invisible to AllocBlock's
	// free-scan (generic/475), and (b) risk aliasing a later-reserved data
	// block.  The pool holds exactly the trie blocks the journal recorded;
	// popping one in replay page-init order yields a self-consistent
	// re-derived trie (parent child-pointers reference whatever block we
	// return) even though the physical block number need not match the
	// live path's assignment.  A block still referenced by a snapshot the
	// window will restore, or by the crash-time trie content, is CONSUMED
	// but SKIPPED (port of the kernel's generic/335 fix): zeroing one
	// would corrupt the directory that points at it — tail-first order
	// alone is NOT airtight (a record whose effect was later reversed on
	// disk can leave its page referenced).  A directory whose restore
	// pins a marked block gets it via ADOPTION in trieCreateRoot, not via
	// a pop (generic/392).  If the pool is empty (more page-inits than
	// recorded allocs), fall back to the normal allocator.
	var rel uint64
	if b.inReplay {
		for len(b.replayTrieBlocks) > 0 {
			last := len(b.replayTrieBlocks) - 1
			cand := b.replayTrieBlocks[last]
			b.replayTrieBlocks = b.replayTrieBlocks[:last]
			if !b.replayTrieExcluded[b.dataRegionStart+cand] {
				rel = cand
				break
			}
			rlog("    triePageInit(replay pop) skipping excluded trie block abs=%d rel=%d",
				b.dataRegionStart+cand, cand)
		}
	}
	if rel == 0 {
		rel = b.dataAlloc.AllocBlock()
	}
	if rel == 0 {
		return 0, syscall.ENOSPC
	}
	block := b.dataRegionStart + rel
	if b.inReplay {
		rlog("    triePageInit(replay alloc) depth=%d block=%d rel=%d", depth, block, rel)
	}

	buf := make([]byte, b.blockSize)
	pg := &briefs.TriePage{
		Magic:       briefs.MagicTriePage,
		Version:     1,
		LiveCount:   1,
		FreeNameOff: 0,
		FreeSlots:   ^uint64(1), // slot 0 allocated; rest free
	}
	putPage(buf, pg)

	slot := &briefs.TrieSlot{
		Depth:    depth,
		ByteVal:  byteVal,
		NodeType: nodeType,
	}
	putSlot(buf, 0, slot)

	if err := b.saveBlock(block, buf); err != nil {
		b.dataAlloc.FreeBlock(rel)
		return 0, err
	}
	// Journal the trie-page allocation (absolute block) so replay reserves it.
	if err := b.journal.WriteRecord(briefs.JRN_TRIE_ALLOC,
		(&briefs.JrnTrieAlloc{Block: block, Op: 0}).Marshal()); err != nil {
		b.dataAlloc.FreeBlock(rel)
		return 0, err
	}
	// The page is held in the operation's block cache and reaches the device
	// through the deferred-metadata drain at the next journal sync — always
	// after the commit point, so the JRN_TRIE_ALLOC record reserving the
	// block is durable before the page content (the kernel pins the buffer
	// in briefs_trie_page_init; generic/065).
	b.addPartial(block)
	return briefs.TrieMakeRef(block, 0), nil
}

// trieSeedPool populates the partial-page pool from a directory's on-disk
// trie.  Port of briefs_trie_seed_pool (trie.c:341), the generic/475 replay
// fix: during replay, replayDirUpdate re-derives a directory trie by
// re-running TrieInsert, but the per-superblock partial pool starts EMPTY
// (live mutations build it lazily; nothing scans existing pages for free
// slots), so replay's first trieAllocNode per insert takes the fresh-alloc
// branch where the live path reused a free slot — replay over-allocates trie
// pages and ENOSPCs on a full fs (the generic/073 replay family, 2026-09-11).
//
// Walking every page reachable from rootRef and adding each page that still
// has room (free slot AND name-heap space — briefs_trie_page_has_room)
// reproduces the pool state the live path would have had at this trie.
// addPartial dedups by block, so the several nodes a page hosts are
// harmless.  Unreadable/corrupt pages are skipped silently (nil Note): a
// later re-derivation step surfaces the error, and the TrieWalker's
// visited-set and sibling-cap cycle protection replaces the kernel's visit
// cap as the "never hang on a corrupt trie" guarantee.
func (b *BrieFS) trieSeedPool(rootRef uint64) {
	if briefs.TrieRefIsNull(rootRef) {
		return
	}
	w := briefs.NewTrieWalker(b.loadBlock, rootRef)
	for {
		ref, _, _, pg, _, ok := w.Next()
		if !ok {
			return
		}
		if pg.FreeSlots != 0 && triePageHasNameHeap(pg, b.blockSize, 1) {
			b.addPartial(briefs.TrieRefBlock(ref))
		}
	}
}

// reserveNameHeap carves @nameSize bytes off the front of the page's name
// heap and stamps the reservation onto slot @s.
func reserveNameHeap(pg *briefs.TriePage, s *briefs.TrieSlot, nameSize uint16) {
	newOff := pg.FreeNameOff + nameSize
	pg.FreeNameOff = newOff
	s.NameOffset = newOff
	s.NameLen = nameSize
}

// trieAllocNode allocates a node (and name-heap space if nameLen > 0) from a
// partial page, or a fresh page if none has room.  Mirrors
// briefs_trie_alloc_node (trie_page.c:553), minus the hot-page cache.
func (b *BrieFS) trieAllocNode(nameLen int) (uint64, error) {
	nameSize := uint16(0)
	if nameLen > 0 {
		nameSize = uint16(nameLen + 2)
	}

	// Scan the partial pool for a page with a free slot and name-heap room.
	// Build the surviving list in a fresh slice: aliasing b.triePartials[:0]
	// would overwrite entries we have not yet read.
	out := make([]uint64, 0, len(b.triePartials))
	var ref uint64
	found := false
	for _, block := range b.triePartials {
		if found {
			out = append(out, block)
			continue
		}
		buf, err := b.loadBlock(block)
		if err != nil {
			continue
		}
		pg, err := briefs.ReadTriePage(buf)
		if err != nil {
			continue // stale/corrupt; drop from pool
		}
		if !triePageHasNameHeap(pg, b.blockSize, nameSize) {
			out = append(out, block)
			continue
		}
		slot, ok := triePageAllocSlot(pg)
		if !ok {
			continue // full; drop from pool (don't re-add)
		}
		s := &briefs.TrieSlot{}
		if nameSize > 0 {
			reserveNameHeap(pg, s, nameSize)
		}
		putPage(buf, pg)
		putSlot(buf, slot, s)
		if err := b.saveBlock(block, buf); err != nil {
			return 0, err
		}
		ref = briefs.TrieMakeRef(block, slot)
		// Keep the page in the pool only if it still has free slots.
		if pg.FreeSlots != 0 {
			out = append(out, block)
		}
		found = true
	}
	b.triePartials = out
	if found {
		return ref, nil
	}

	// No partial page had room: allocate a fresh page whose slot 0 is the node.
	r, err := b.triePageInit(0, 0, 0)
	if err != nil {
		return 0, err
	}
	if nameSize > 0 {
		block := briefs.TrieRefBlock(r)
		buf, err := b.loadBlock(block)
		if err != nil {
			return 0, err
		}
		pg, err := briefs.ReadTriePage(buf)
		if err != nil {
			return 0, err
		}
		s, err := briefs.ReadTrieSlot(buf, 0)
		if err != nil {
			return 0, err
		}
		reserveNameHeap(pg, s, nameSize)
		putPage(buf, pg)
		putSlot(buf, 0, s)
		if err := b.saveBlock(block, buf); err != nil {
			return 0, err
		}
	}
	return r, nil
}

// trieFreeNode frees a node's slot.  If the page becomes empty, the data block
// is returned to the allocator and JRN_TRIE_FREE is journaled.  Mirrors
// briefs_trie_free_node (trie_page.c:711).
func (b *BrieFS) trieFreeNode(ref uint64) error {
	if briefs.TrieRefIsNull(ref) {
		return nil
	}
	block := briefs.TrieRefBlock(ref)
	slot := uint(briefs.TrieRefSlot(ref))

	buf, err := b.loadBlock(block)
	if err != nil {
		return err
	}
	pg, err := briefs.ReadTriePage(buf)
	if err != nil {
		return err
	}
	if pg.FreeSlots&(1<<slot) != 0 { // already free
		return nil
	}
	pg.FreeSlots |= 1 << slot
	pg.LiveCount--
	putSlot(buf, slot, &briefs.TrieSlot{}) // zero the freed slot
	pageEmpty := pg.LiveCount == 0

	if !pageEmpty {
		if pg.FreeSlots != 0 {
			b.addPartial(block)
		}
		putPage(buf, pg)
		return b.saveBlock(block, buf)
	}

	// Page is empty: the parent no longer references the block, so it is
	// dead to the live path — but NOT to replay, which re-derives earlier
	// window ops against on-disk state that may still point here
	// (generic/335), so any deferred copy stays in the map for the next
	// drain (deferBlockFree).  Drop it from the op cache only: a saveBlock
	// here would re-enter a newer empty copy into the deferred map, and the
	// block must not re-enter the allocator before that map drains
	// (SyncMeta drains before applying frees).  Journal the free and defer
	// returning the block to the allocator until that record commits.
	b.cacheDrop(block)
	b.removePartial(block)
	if err := b.journal.WriteRecord(briefs.JRN_TRIE_ALLOC,
		(&briefs.JrnTrieAlloc{Block: block, Op: 1}).Marshal()); err != nil {
		return err
	}
	b.deferBlockFree(block)
	return nil
}

// trieStoreName writes the name bytes (2-byte LE length prefix + name) into
// the node's allocated name-heap space, growing it if needed.  Mirrors
// briefs_trie_node_store_name (trie_page.c:664).
func (b *BrieFS) trieStoreName(ref uint64, name string) error {
	block := briefs.TrieRefBlock(ref)
	slot := uint(briefs.TrieRefSlot(ref))
	buf, err := b.loadBlock(block)
	if err != nil {
		return err
	}
	pg, err := briefs.ReadTriePage(buf)
	if err != nil {
		return err
	}
	s, err := briefs.ReadTrieSlot(buf, slot)
	if err != nil {
		return err
	}
	compacted, err := b.triePageAllocName(buf, pg, s, len(name))
	if err != nil {
		if compacted {
			// The allocation failed but compaction rewrote the heap
			// into a valid, denser state — persist it regardless
			// (kernel parity: trie_page_compact_names marks the
			// buffer dirty even when its caller still fails).
			putPage(buf, pg)
			if serr := b.saveBlock(block, buf); serr != nil {
				return serr
			}
		}
		return err
	}
	if len(name) == 0 {
		s.NameLen = 0
		s.NameOffset = 0
		putPage(buf, pg)
		putSlot(buf, slot, s)
		return b.saveBlock(block, buf)
	}
	nameLen, err := briefs.WriteTrieName(buf, s.NameOffset, name)
	if err != nil {
		return err
	}
	s.NameLen = nameLen
	putPage(buf, pg)
	putSlot(buf, slot, s)
	return b.saveBlock(block, buf)
}

// trieLinkChild links a child into the parent's sibling chain and bumps the
// parent's child_count.  Mirrors trie_link_child (trie.c:177).
func (b *BrieFS) trieLinkChild(parent, child uint64) error {
	pbuf, pnode, err := b.trieRead(parent)
	if err != nil {
		return err
	}
	if briefs.TrieRefIsNull(pnode.FirstChild) {
		pnode.FirstChild = child
		pnode.ChildCount++
		putSlot(pbuf, uint(briefs.TrieRefSlot(parent)), pnode)
		return b.saveBlock(briefs.TrieRefBlock(parent), pbuf)
	}
	// Walk to the last sibling (capped at briefs.TrieSiblingMax: a
	// next_sibling back-edge aborts with an error instead of spinning
	// forever, kernel trie.c trie_link_child).
	last := pnode.FirstChild
	visited := 0
	for {
		visited++
		if visited > briefs.TrieSiblingMax {
			return fmt.Errorf("trie link sibling walk exceeded %d nodes from parent ref %d (corrupt/cyclic trie)",
				briefs.TrieSiblingMax, parent)
		}
		lbuf, lnode, err := b.trieRead(last)
		if err != nil {
			return err
		}
		if briefs.TrieRefIsNull(lnode.NextSibling) {
			lnode.NextSibling = child
			putSlot(lbuf, uint(briefs.TrieRefSlot(last)), lnode)
			if err := b.saveBlock(briefs.TrieRefBlock(last), lbuf); err != nil {
				return err
			}
			break
		}
		last = lnode.NextSibling
	}
	pnode.ChildCount++
	putSlot(pbuf, uint(briefs.TrieRefSlot(parent)), pnode)
	return b.saveBlock(briefs.TrieRefBlock(parent), pbuf)
}

// trieCreateChild allocates a child node, sets its depth/byte_val/node_type,
// and links it to the parent.  Mirrors briefs_trie_create_child (trie.c:227).
func (b *BrieFS) trieCreateChild(parent uint64, depth, byteVal, nodeType uint8, nameLen int) (uint64, error) {
	child, err := b.trieAllocNode(nameLen)
	if err != nil || briefs.TrieRefIsNull(child) {
		return 0, err
	}
	cbuf, cnode, err := b.trieRead(child)
	if err != nil {
		_ = b.trieFreeNode(child)
		return 0, err
	}
	// Preserve the name_offset/name_len that trieAllocNode may have set.
	cnode.Depth = depth
	cnode.ByteVal = byteVal
	cnode.NodeType = nodeType
	putSlot(cbuf, uint(briefs.TrieRefSlot(child)), cnode)
	if err := b.saveBlock(briefs.TrieRefBlock(child), cbuf); err != nil {
		_ = b.trieFreeNode(child)
		return 0, err
	}
	if err := b.trieLinkChild(parent, child); err != nil {
		_ = b.trieFreeNode(child)
		return 0, err
	}
	return child, nil
}

// trieFindOrCreateChild finds a child by byte_val, creating an INTERM child if
// absent.  Mirrors briefs_trie_find_or_create_child (trie.c:262).
func (b *BrieFS) trieFindOrCreateChild(parent uint64, depth, byteVal uint8) (uint64, error) {
	child, err := b.trieFindChild(parent, byteVal)
	if err != nil {
		return 0, err
	}
	if !briefs.TrieRefIsNull(child) {
		return child, nil
	}
	return b.trieCreateChild(parent, depth, byteVal, briefs.NodeTypeInterm, 0)
}

// trieFindChildWithPrev finds a child by byte_val, returning the child and its
// previous sibling (0 if it is the first child).  Mirrors
// trie_find_child_with_prev (trie.c:127).
func (b *BrieFS) trieFindChildWithPrev(parent uint64, byteVal uint8) (child, prev uint64, found bool, err error) {
	_, pnode, err := b.trieRead(parent)
	if err != nil {
		return 0, 0, false, err
	}
	child, prev, err = trieScanSiblings(parent, pnode.FirstChild, byteVal, func(ref uint64) (*briefs.TrieSlot, error) {
		_, cnode, rerr := b.trieRead(ref)
		return cnode, rerr
	})
	return child, prev, !briefs.TrieRefIsNull(child), err
}

// trieUnlinkChild unlinks a child from the parent's sibling chain and decrements
// the parent's child_count.  Mirrors trie_unlink_child (trie.c:477).
func (b *BrieFS) trieUnlinkChild(parent, childPrev, child uint64) error {
	pbuf, pnode, err := b.trieRead(parent)
	if err != nil {
		return err
	}
	_, cnode, err := b.trieRead(child)
	if err != nil {
		return err
	}
	next := cnode.NextSibling
	if briefs.TrieRefIsNull(childPrev) {
		pnode.FirstChild = next
	} else {
		pvbuf, pnode2, err := b.trieRead(childPrev)
		if err != nil {
			return err
		}
		pnode2.NextSibling = next
		putSlot(pvbuf, uint(briefs.TrieRefSlot(childPrev)), pnode2)
		if err := b.saveBlock(briefs.TrieRefBlock(childPrev), pvbuf); err != nil {
			return err
		}
	}
	pnode.ChildCount--
	putSlot(pbuf, uint(briefs.TrieRefSlot(parent)), pnode)
	return b.saveBlock(briefs.TrieRefBlock(parent), pbuf)
}

// trieRelinkSibling repoints the link to @oldChild — the parent's FirstChild
// when it is the head, else the NextSibling of the node preceding it in the
// sibling chain — at @newRef, updating the parent slot @pnode in place (the
// caller commits the parent slot).  The chain walk is capped at
// briefs.TrieSiblingMax: on a corrupt/cyclic chain the relink is abandoned,
// as the kernel does (trie.c:597 breaks).
func (b *BrieFS) trieRelinkSibling(pnode *briefs.TrieSlot, oldChild, newRef uint64) error {
	if pnode.FirstChild == oldChild {
		pnode.FirstChild = newRef
		return nil
	}
	w := pnode.FirstChild
	visited := 0
	for !briefs.TrieRefIsNull(w) {
		visited++
		if visited > briefs.TrieSiblingMax {
			return nil
		}
		wbuf, wnode, err := b.trieRead(w)
		if err != nil {
			return nil
		}
		if wnode.NextSibling == oldChild {
			wnode.NextSibling = newRef
			putSlot(wbuf, uint(briefs.TrieRefSlot(w)), wnode)
			return b.saveBlock(briefs.TrieRefBlock(w), wbuf)
		}
		w = wnode.NextSibling
	}
	return nil
}

// commitLeafSlot re-parses the trie node's slot from its page buffer @buf
// and commits it as a leaf referencing @ino with node type @nodeType.
// trieStoreName rewrote the slot's name fields in the shared page buffer, so
// the slot is re-parsed before the writeback — committing the pre-store
// snapshot would clobber them.
func (b *BrieFS) commitLeafSlot(buf []byte, ref uint64, nodeType uint8, ino uint64, ftype uint8) error {
	node, err := briefs.ReadTrieSlot(buf, uint(briefs.TrieRefSlot(ref)))
	if err != nil {
		return err
	}
	node.NodeType = nodeType
	node.FType = ftype
	node.Inode = ino
	putSlot(buf, uint(briefs.TrieRefSlot(ref)), node)
	return b.saveBlock(briefs.TrieRefBlock(ref), buf)
}

// commitLeafNode stores @name on the trie node @ref (page buffer @buf) and
// then commits it as a leaf.  The name is stored BEFORE the LEAF bit +
// inode are committed: trieStoreName can fail (ENOSPC if the page's name
// heap is full of live names, EIO on a bad page), and committing the leaf
// first would leave a nameless leaf (LEAF + inode, NameLen 0) that
// TrieLookup can never match, orphaning the inode (generic/089).  On store
// failure the node's structural state is left as the caller built it.
func (b *BrieFS) commitLeafNode(buf []byte, ref uint64, nodeType uint8, name string, ino uint64, ftype uint8) error {
	if err := b.trieStoreName(ref, name); err != nil {
		return err
	}
	return b.commitLeafSlot(buf, ref, nodeType, ino, ftype)
}

// trieSplitLeaf splits a pure leaf at the given position.  Mirrors
// trie_split_leaf (trie.c:519).
func (b *BrieFS) trieSplitLeaf(cur, child uint64, pos int, bval uint8, name string, ino uint64, ftype uint8) (uint64, error) {
	nameLen := len(name)
	lbuf, lnode, err := b.trieRead(child)
	if err != nil {
		return 0, err
	}
	oldNameLen := int(lnode.NameLen) - 2

	if oldNameLen == pos+1 {
		// Old leaf is a prefix of the new name: promote it to INTERM|LEAF.
		lnode.NodeType = briefs.NodeTypeInterm | briefs.NodeStatusLeaf
		lnode.Depth = uint8(pos + 1)
		putSlot(lbuf, uint(briefs.TrieRefSlot(child)), lnode)
		if err := b.saveBlock(briefs.TrieRefBlock(child), lbuf); err != nil {
			return 0, err
		}
		return child, nil
	}

	oldSibling := lnode.NextSibling
	internal, err := b.trieCreateChild(cur, uint8(pos+1), bval, briefs.NodeTypeInterm, 0)
	if err != nil || briefs.TrieRefIsNull(internal) {
		return 0, syscall.ENOSPC
	}

	// Reparent: redirect cur's link to child -> internal.
	gbuf, gnode, err := b.trieRead(cur)
	if err != nil {
		return 0, err
	}
	if err := b.trieRelinkSibling(gnode, child, internal); err != nil {
		return 0, err
	}
	putSlot(gbuf, uint(briefs.TrieRefSlot(cur)), gnode)
	if err := b.saveBlock(briefs.TrieRefBlock(cur), gbuf); err != nil {
		return 0, err
	}

	// Link the old leaf as the internal node's child.
	ibuf, inode, err := b.trieRead(internal)
	if err == nil {
		inode.FirstChild = child
		inode.NextSibling = oldSibling
		inode.ChildCount = 1
		putSlot(ibuf, uint(briefs.TrieRefSlot(internal)), inode)
		if err := b.saveBlock(briefs.TrieRefBlock(internal), ibuf); err != nil {
			return 0, err
		}
	}

	// If split at the last byte, store the new name on the internal node.
	// On failure the split's structural change — a new INTERM reparenting
	// the old leaf — is valid trie state, so just return the error and let
	// the caller unwind the directory op (commitLeafNode, kernel
	// trie.c:587).
	if pos == nameLen-1 {
		ibuf2, _, err := b.trieRead(internal)
		if err == nil {
			if err := b.commitLeafNode(ibuf2, internal, briefs.NodeTypeInterm|briefs.NodeStatusLeaf, name, ino, ftype); err != nil {
				return 0, err
			}
		}
	}
	return internal, nil
}

// trieCreateRoot creates the root node of a directory trie.  Mirrors
// briefs_trie_create_root (trie.c).  During replay re-derivation the
// window's final JRN_INODE_FULL for this directory pins where its restore
// will re-point dir_trie_root: when the pin names a page, ADOPT it — claim
// the pinned slot and build the new root node in place, no zeroing — so
// the rebuilt trie lands exactly at the pinned ref (generic/392) without
// destroying nodes earlier replay records packed onto that page.  Falls
// back to the fresh-page path whenever the pinned page cannot serve.
func (b *BrieFS) trieCreateRoot(di *briefs.Inode) error {
	if b.inReplay {
		pin := b.replayPins[di.InodeNumber]
		if !briefs.TrieRefIsNull(pin) {
			adopted, err := b.trieAdoptRoot(pin)
			if err != nil {
				return err
			}
			if adopted {
				di.DirTrieRoot = pin
				return nil
			}
		}
	}
	ref, err := b.triePageInit(0, 0, briefs.NodeTypeInterm)
	if err != nil {
		return err
	}
	di.DirTrieRoot = ref
	return nil
}

// trieAdoptRoot claims the pinned slot on the crash-time trie page and
// builds the root node in place, WITHOUT zeroing the page.  Port of
// briefs_trie_adopt_root (trie_page.c).  The rest of the page — other
// nodes, the name heap, the free-slot map — is preserved: re-derivation
// packs nodes into other directories' pages with room, so a pop-and-zero
// of a pool block can destroy nodes earlier replay records placed there.
// Fails soft (adopted=false, nil error) whenever the pinned page cannot
// serve: unreadable, bad magic/version, or the pinned slot not free (the
// crash-time root node still present, or already adopted earlier in this
// replay) — the caller falls back to the fresh-page path.
func (b *BrieFS) trieAdoptRoot(pinRef uint64) (bool, error) {
	block := briefs.TrieRefBlock(pinRef)
	slot := pinRef & briefs.TrieSlotMask

	buf, err := b.loadBlock(block)
	if err != nil {
		return false, nil // unreadable: fall back to the fresh page
	}
	pg, err := briefs.ReadTriePage(buf)
	if err != nil {
		return false, nil // not a valid trie page: fall back
	}
	if pg.FreeSlots&(1<<slot) == 0 {
		return false, nil // slot in use: fall back
	}

	// Claim the slot, exactly as triePageInit claims slot 0.
	pg.FreeSlots &^= 1 << slot
	pg.LiveCount++
	putPage(buf, pg)

	// Root node in place: depth 0, no byte value, intermediate — the
	// same fields triePageInit's slot-0 root carries; a fresh TrieSlot
	// zeroes every child ref alongside them.
	putSlot(buf, uint(slot), &briefs.TrieSlot{
		Depth:    0,
		ByteVal:  0,
		NodeType: briefs.NodeTypeInterm,
	})

	if err := b.saveBlock(block, buf); err != nil {
		return false, err
	}
	// The page reaches the device through the same deferred-metadata
	// drain as every other replay trie page (flushCacheToDevice before
	// pass 3); later records that traverse into it read through the
	// shared replay block cache, which this saveBlock keeps coherent.
	b.addPartial(block)
	rlog("    trieAdoptRoot(replay) ino-pinned page=%d slot=%d", block, slot)
	return true, nil
}

// TrieInsert adds a name/inode entry to the directory trie.  Mirrors
// briefs_trie_insert (trie.c:605).  Returns syscall.EEXIST on a duplicate.
func (b *BrieFS) TrieInsert(di *briefs.Inode, name string, ino uint64, ftype uint8) error {
	nameLen := len(name)
	if nameLen > briefs.BrieFSMaxNameLen {
		return syscall.ENAMETOOLONG
	}
	if briefs.TrieRefIsNull(di.DirTrieRoot) {
		if err := b.trieCreateRoot(di); err != nil {
			return err
		}
	}
	cur := di.DirTrieRoot

	for pos := 0; pos < nameLen; pos++ {
		bval := name[pos]

		if pos == nameLen-1 {
			existing, err := b.trieFindChild(cur, bval)
			if err != nil {
				return err
			}
			if !briefs.TrieRefIsNull(existing) {
				cbuf, cnode, err := b.trieRead(existing)
				if err != nil {
					return err
				}
				if cnode.NodeType&briefs.NodeTypeInterm != 0 {
					if cnode.NodeType&briefs.NodeStatusLeaf != 0 {
						ename, _ := briefs.ReadTrieName(cbuf, cnode.NameLen, cnode.NameOffset)
						if len(ename) == nameLen && ename == name {
							return syscall.EEXIST
						}
					}
					// This existing INTERM node may have been
					// freed and re-allocated (zeroed,
					// NameOffset/NameLen == 0) since it last
					// held a leaf, so the name store may need a
					// fresh name-heap allocation and can fail
					// (ENOSPC, EIO); commitLeafNode propagates
					// that so the op fails cleanly instead of
					// leaving a nameless leaf (generic/089,
					// kernel trie.c:662).
					return b.commitLeafNode(cbuf, existing, cnode.NodeType|briefs.NodeStatusLeaf, name, ino, ftype)
				}
				// Existing pure leaf: check duplicate, then split.
				ename, _ := briefs.ReadTrieName(cbuf, cnode.NameLen, cnode.NameOffset)
				if len(ename) == nameLen && ename == name {
					return syscall.EEXIST
				}
				cur, err = b.trieSplitLeaf(cur, existing, pos, bval, name, ino, ftype)
				if err != nil {
					return err
				}
				continue
			}

			// No existing child: create a new pure leaf.
			newLeaf, err := b.trieCreateChild(cur, uint8(pos), bval, 0, nameLen)
			if err != nil || briefs.TrieRefIsNull(newLeaf) {
				return syscall.ENOSPC
			}
			lbuf, _, err := b.trieRead(newLeaf)
			if err != nil {
				_ = b.trieFreeNode(newLeaf)
				return err
			}
			// trieCreateChild pre-reserved name-heap space for this
			// node, so the store normally reuses that reservation;
			// but it can still fail (ENOSPC, EIO).  Free the freshly
			// created node and propagate the error — committing the
			// leaf first would orphan the inode (generic/089; see
			// commitLeafNode, kernel trie.c:720).
			if err := b.trieStoreName(newLeaf, name); err != nil {
				_ = b.trieFreeNode(newLeaf)
				return err
			}
			return b.commitLeafSlot(lbuf, newLeaf, 0, ino, ftype)
		}

		// Middle byte: find or create an INTERM child.
		child, err := b.trieFindOrCreateChild(cur, uint8(pos+1), bval)
		if err != nil || briefs.TrieRefIsNull(child) {
			return syscall.ENOSPC
		}
		_, cnode, err := b.trieRead(child)
		if err != nil {
			return err
		}
		if cnode.NodeType&briefs.NodeTypeInterm == 0 {
			cur, err = b.trieSplitLeaf(cur, child, pos, bval, name, ino, ftype)
			if err != nil {
				return err
			}
			continue
		}
		cur = child
	}
	return nil
}

// TrieUpdateEntry updates the inode and file type of an existing entry.  Mirrors
// briefs_trie_update_entry (trie.c:724).  Returns syscall.ENOENT if the name is
// not present as a leaf.
func (b *BrieFS) TrieUpdateEntry(di *briefs.Inode, name string, newIno uint64, newType uint8) error {
	nameLen := len(name)
	if briefs.TrieRefIsNull(di.DirTrieRoot) {
		return syscall.ENOENT
	}
	cur := di.DirTrieRoot
	for pos := 0; pos < nameLen; pos++ {
		child, err := b.trieFindChild(cur, name[pos])
		if err != nil || briefs.TrieRefIsNull(child) {
			return syscall.ENOENT
		}
		cbuf, cnode, err := b.trieRead(child)
		if err != nil {
			return err
		}
		if pos == nameLen-1 {
			if briefs.TrieIsLeaf(cnode.NodeType) {
				ename, _ := briefs.ReadTrieName(cbuf, cnode.NameLen, cnode.NameOffset)
				if len(ename) == nameLen && ename == name {
					cnode.Inode = newIno
					cnode.FType = newType
					putSlot(cbuf, uint(briefs.TrieRefSlot(child)), cnode)
					return b.saveBlock(briefs.TrieRefBlock(child), cbuf)
				}
			}
			return syscall.ENOENT
		}
		if cnode.NodeType&briefs.NodeTypeInterm == 0 {
			// Pure leaf where an INTERM is needed; caller must remove+insert.
			return syscall.ENOENT
		}
		cur = child
	}
	return syscall.ENOENT
}

// TrieRemove removes an entry from the directory trie, collapsing empty
// intermediate nodes afterward.  Mirrors briefs_trie_remove (trie.c:803).
// Freed nodes are freed immediately (the kernel defers to drop trie_lock; the
// FUSE bridge holds the global mu throughout).
func (b *BrieFS) TrieRemove(di *briefs.Inode, name string) error {
	nameLen := len(name)
	if briefs.TrieRefIsNull(di.DirTrieRoot) {
		return syscall.ENOENT
	}
	const ancestryLimit = 256
	ancestry := make([]uint64, 0, ancestryLimit+1)
	cur := di.DirTrieRoot
	anc := 0
	ancestry = append(ancestry, cur)
	anc++

	for pos := 0; pos < nameLen; pos++ {
		child, childPrev, found, err := b.trieFindChildWithPrev(cur, name[pos])
		if err != nil {
			return err
		}
		if !found {
			return syscall.ENOENT
		}

		if pos == nameLen-1 {
			cbuf, cnode, err := b.trieRead(child)
			if err != nil {
				return err
			}
			if cnode.NodeType&briefs.NodeTypeInterm != 0 && cnode.NodeType&briefs.NodeStatusLeaf == 0 {
				// Name is a prefix of longer entries but not itself an entry.
				return syscall.ENOENT
			}
			if cnode.NodeType&briefs.NodeTypeInterm != 0 {
				hasChildren := !briefs.TrieRefIsNull(cnode.FirstChild) || cnode.ChildCount != 0
				cnode.NodeType &^= briefs.NodeStatusLeaf
				putSlot(cbuf, uint(briefs.TrieRefSlot(child)), cnode)
				if hasChildren {
					return b.saveBlock(briefs.TrieRefBlock(child), cbuf)
				}
				if err := b.saveBlock(briefs.TrieRefBlock(child), cbuf); err != nil {
					return err
				}
				if err := b.trieUnlinkChild(cur, childPrev, child); err != nil {
					return err
				}
				if err := b.trieFreeNode(child); err != nil {
					return err
				}
				return b.collapseAncestry(di, ancestry, anc)
			}
			// Pure leaf: unlink and free.
			if err := b.trieUnlinkChild(cur, childPrev, child); err != nil {
				return err
			}
			if err := b.trieFreeNode(child); err != nil {
				return err
			}
			return b.collapseAncestry(di, ancestry, anc)
		}

		cur = child
		if anc < ancestryLimit {
			ancestry = append(ancestry, cur)
			anc++
		}
	}
	return syscall.ENOENT
}

// collapseAncestry walks the ancestry from the removed leaf's parent up to the
// root, freeing empty intermediate nodes, and frees the root if it becomes an
// empty intermediate.  Mirrors the collapse loop in briefs_trie_remove
// (trie.c:907-994).
func (b *BrieFS) collapseAncestry(di *briefs.Inode, ancestry []uint64, anc int) error {
	for i := anc - 1; i >= 1; i-- {
		check := ancestry[i]
		pblk := ancestry[i-1]
		_, cnode, err := b.trieRead(check)
		if err != nil {
			break
		}
		if cnode.NodeType&briefs.NodeTypeInterm == 0 ||
			cnode.NodeType&briefs.NodeStatusLeaf != 0 ||
			cnode.ChildCount != 0 ||
			!briefs.TrieRefIsNull(cnode.FirstChild) {
			break
		}
		// Unlink check from its parent pblk.
		pbuf, pnode, err := b.trieRead(pblk)
		if err != nil {
			break
		}
		// A relink write error here is tolerated (kernel trie.c:1042
		// breaks out the same way) — the node is freed regardless.
		_ = b.trieRelinkSibling(pnode, check, cnode.NextSibling)
		pnode.ChildCount--
		putSlot(pbuf, uint(briefs.TrieRefSlot(pblk)), pnode)
		if err := b.saveBlock(briefs.TrieRefBlock(pblk), pbuf); err != nil {
			return err
		}
		if err := b.trieFreeNode(check); err != nil {
			return err
		}
	}

	// If the root is now an empty intermediate, free it and clear the trie root.
	if !briefs.TrieRefIsNull(di.DirTrieRoot) {
		_, rnode, err := b.trieRead(di.DirTrieRoot)
		if err == nil {
			if rnode.NodeType&briefs.NodeTypeInterm != 0 &&
				rnode.NodeType&briefs.NodeStatusLeaf == 0 &&
				rnode.ChildCount == 0 &&
				briefs.TrieRefIsNull(rnode.FirstChild) {
				root := di.DirTrieRoot
				di.DirTrieRoot = 0
				return b.trieFreeNode(root)
			}
		}
	}
	return nil
}
