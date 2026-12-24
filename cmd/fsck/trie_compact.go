package main

import (
	"fmt"
	"os"
	"sort"

	"github.com/ctdk/briefs-utils/briefs"
)

// compactTrieNode is an in-memory node used while rebuilding a directory trie.
type compactTrieNode struct {
	Depth    uint8
	ByteVal  uint8
	NodeType uint8
	FType    uint8
	Inode    uint64
	Name     string
	NameOff  uint16
	Parent   *compactTrieNode
	Children []*compactTrieNode
	Block    uint64
	Slot     uint
}

// compactTriePage is a freshly packed trie page under construction.
type compactTriePage struct {
	Block    uint64
	NextSlot uint
	NameOff  uint16
	Nodes    []*compactTrieNode
}

// compactDirectoryTries rebuilds every directory trie from the entries the
// verify pass collected (fs.dirEntries — no trie re-walk here; repair is
// gated on the verify walks having succeeded, so the cached lists are
// complete), packing nodes and names tightly into fresh pages and freeing
// any old pages that are no longer needed. This covers step 4 of the fsck
// repair roadmap.
func compactDirectoryTries(fs *fsckState, plan *repairPlan, blockSize uint64) error {
	if fs.dirEntries == nil {
		return fmt.Errorf("directory entries not collected (repair before verify)")
	}
	dataRegionStart := fs.dataRegionStart()
	allocBlock := allocDataBlock(plan, dataRegionStart)

	for _, d := range fs.dirs {
		entries := fs.dirEntries[d.ino]

		oldBlocks, err := collectDirectoryTrieBlocks(fs, d.trieRoot, blockSize)
		if err != nil {
			return fmt.Errorf("ino %d: collect old trie blocks: %w", d.ino, err)
		}

		root := buildCompactTrie(entries)
		pages, err := packCompactTrie(root, blockSize, allocBlock)
		if err != nil {
			return fmt.Errorf("ino %d: pack trie: %w", d.ino, err)
		}

		if err := writeCompactTriePages(fs.file, pages, blockSize); err != nil {
			return fmt.Errorf("ino %d: write compacted trie: %w", d.ino, err)
		}

		// Update directory inode with new trie root.
		dirIno, ok := plan.inodes[d.ino]
		if !ok {
			orig := fs.inodes[d.ino]
			if orig == nil {
				return fmt.Errorf("ino %d: directory inode missing from fsck state", d.ino)
			}
			clone := *orig
			dirIno = &clone
		}
		dirIno.DirTrieRoot = briefs.TrieMakeRef(root.Block, root.Slot)
		plan.inodes[d.ino] = dirIno

		// Free old trie blocks.
		for absBlk := range oldBlocks {
			if absBlk >= dataRegionStart && absBlk < fs.sb.JournalOffset {
				plan.dataAlloc.MarkFree(absBlk - dataRegionStart)
			}
		}
	}
	return nil
}

// buildCompactTrie builds a fresh prefix trie from a directory's entries.
func buildCompactTrie(entries []trieEntry) *compactTrieNode {
	root := &compactTrieNode{
		Depth:    0,
		NodeType: briefs.NodeTypeInterm,
	}
	for _, e := range entries {
		insertCompactTrieEntry(root, e.Name, e.Inode, e.FType)
	}
	return root
}

// insertCompactTrieEntry inserts one directory entry into the compact trie.
func insertCompactTrieEntry(root *compactTrieNode, name string, inode uint64, ftype uint8) {
	cur := root
	nameBytes := []byte(name)
	for i, b := range nameBytes {
		depth := uint8(i + 1)
		var child *compactTrieNode
		for _, c := range cur.Children {
			if c.ByteVal == b {
				child = c
				break
			}
		}
		if child == nil {
			child = &compactTrieNode{
				Depth:    depth,
				ByteVal:  b,
				NodeType: briefs.NodeTypeInterm,
				Parent:   cur,
			}
			cur.Children = append(cur.Children, child)
		}
		cur = child
	}
	cur.Name = name
	cur.Inode = inode
	cur.FType = ftype
	if cur.NodeType&briefs.NodeTypeInterm != 0 {
		cur.NodeType |= briefs.NodeStatusLeaf
	} else {
		cur.NodeType = briefs.NodeTypeInterm | briefs.NodeStatusLeaf
	}
}

// packCompactTrie assigns every trie node to a slot in a freshly allocated page,
// linking parents and children via absolute node references.
func packCompactTrie(root *compactTrieNode, blockSize uint64, allocBlock func() (uint64, error)) ([]*compactTriePage, error) {
	var pages []*compactTriePage

	// assignToPage gives @node the next slot of @p if the slot (and, for
	// a leaf, its name) fits without overlapping the names already at the
	// page end; one shared check for the existing-page scan and the fresh
	// first slot (2026-12-24 audit: the two paths had duplicated it).
	assignToPage := func(p *compactTriePage, node *compactTrieNode, nameLen, needed uint16) bool {
		if p.NextSlot >= briefs.TrieSlotsPerBlock {
			return false
		}
		slotEnd := uint16(briefs.TriePageHeaderSize + (p.NextSlot+1)*briefs.TrieSlotSize)
		// The slot must not overlap with existing names at the page end.
		if slotEnd > uint16(blockSize)-p.NameOff {
			return false
		}
		// For leaf nodes, the name must also fit without overlapping slots.
		if nameLen > 0 && p.NameOff+needed > uint16(blockSize)-slotEnd {
			return false
		}
		if nameLen > 0 {
			node.NameOff = p.NameOff + needed
			p.NameOff += needed
		}
		node.Block = p.Block
		node.Slot = p.NextSlot
		p.NextSlot++
		p.Nodes = append(p.Nodes, node)
		return true
	}

	assignNode := func(node *compactTrieNode) error {
		nameLen := uint16(len(node.Name))
		needed := nameLen + 2

		for _, p := range pages {
			if assignToPage(p, node, nameLen, needed) {
				return nil
			}
		}

		// Need a new page; its first slot must fit, and a leaf's name
		// must fit after it.
		block, err := allocBlock()
		if err != nil {
			return fmt.Errorf("allocate trie page: %w", err)
		}
		p := &compactTriePage{Block: block}
		slotEnd := uint16(briefs.TriePageHeaderSize + briefs.TrieSlotSize)
		if slotEnd > uint16(blockSize)-p.NameOff {
			return fmt.Errorf("trie slot does not fit in a fresh page")
		}
		if nameLen > 0 && p.NameOff+needed > uint16(blockSize)-slotEnd {
			return fmt.Errorf("name '%s' (%d bytes) too long for a trie page", node.Name, nameLen)
		}
		if !assignToPage(p, node, nameLen, needed) {
			return fmt.Errorf("trie slot does not fit in a fresh page")
		}
		pages = append(pages, p)
		return nil
	}

	var walk func(node *compactTrieNode) error
	walk = func(node *compactTrieNode) error {
		if err := assignNode(node); err != nil {
			return err
		}
		for _, child := range node.Children {
			if err := walk(child); err != nil {
				return err
			}
		}
		return nil
	}

	if err := walk(root); err != nil {
		return nil, err
	}

	// Sort children by byte value so sibling chains are deterministic.
	var sortChildren func(node *compactTrieNode)
	sortChildren = func(node *compactTrieNode) {
		sort.Slice(node.Children, func(i, j int) bool {
			return node.Children[i].ByteVal < node.Children[j].ByteVal
		})
		for _, c := range node.Children {
			sortChildren(c)
		}
	}
	sortChildren(root)

	return pages, nil
}

// writeCompactTriePages serializes freshly packed trie pages to disk via the
// shared briefs trie codec (page header + slots + name heap).
func writeCompactTriePages(file *os.File, pages []*compactTriePage, blockSize uint64) error {
	for _, p := range pages {
		buf := make([]byte, blockSize)

		freeSlots := ^uint64(0)
		for i := uint(0); i < p.NextSlot; i++ {
			freeSlots &^= 1 << i
		}
		pg := &briefs.TriePage{
			Magic:       briefs.MagicTriePage,
			Version:     briefs.TriePageVersion,
			LiveCount:   uint16(p.NextSlot),
			FreeNameOff: p.NameOff,
			FreeSlots:   freeSlots,
		}
		if err := briefs.WriteTriePage(buf, pg); err != nil {
			return fmt.Errorf("write trie page header: %w", err)
		}

		for _, node := range p.Nodes {
			var firstChild uint64
			if len(node.Children) > 0 {
				c := node.Children[0]
				firstChild = briefs.TrieMakeRef(c.Block, c.Slot)
			}

			var nextSibling uint64
			if node.Parent != nil {
				for i, sibling := range node.Parent.Children {
					if sibling == node && i+1 < len(node.Parent.Children) {
						next := node.Parent.Children[i+1]
						nextSibling = briefs.TrieMakeRef(next.Block, next.Slot)
						break
					}
				}
			}

			// WriteTrieName writes the 2-byte length prefix + name into the name
			// heap and returns the on-disk name_len (len(name)+2, or 0 for a
			// nameless intermediate node). The kernel reader derives the actual
			// name length as name_len - 2, so the +2 is load-bearing.
			nameLen, err := briefs.WriteTrieName(buf, node.NameOff, node.Name)
			if err != nil {
				return fmt.Errorf("write trie name: %w", err)
			}
			slot := briefs.TrieSlot{
				FirstChild:  firstChild,
				NextSibling: nextSibling,
				Inode:       node.Inode,
				NameLen:     nameLen,
				NameOffset:  node.NameOff,
				Depth:       node.Depth,
				NodeType:    node.NodeType,
				ByteVal:     node.ByteVal,
				FType:       node.FType,
				ChildCount:  uint16(len(node.Children)),
			}
			if err := briefs.WriteTrieSlot(buf, node.Slot, &slot); err != nil {
				return fmt.Errorf("write trie slot: %w", err)
			}
		}

		if _, err := file.WriteAt(buf, int64(p.Block*blockSize)); err != nil {
			return fmt.Errorf("write trie page %d: %w", p.Block, err)
		}
	}
	return nil
}
