package scionic

import (
	"encoding/binary"
	"math/bits"
)

// The classic tree over a list.
//
// A file is a list of chunks and a folder is a list of entries. This file
// turns a list into the one hash that its owner is known by, shows a part of
// a list together with the nodes that stand for the rest, and checks such a
// showing.
//
// The rule, in full:
//
//   - a leaf stands for one item of the list: the caller hashes the item with
//     the tree's [HashAlg], and says how many bytes of file content it holds;
//   - a fork joins two halves: its hash covers each half's hash, its size and
//     the number of its items, and in a folder's tree the first name of its
//     right half; its size is the two sizes added;
//   - a list of more than one item is halved at the largest power of two that
//     is less than its length.
//
// So the shape of a tree follows from the number of its items alone, and the
// hash on top covers that number: a list cannot be passed off as a longer or
// a shorter one. Nothing is padded and nothing is repeated, and a place
// beyond the count does not exist. Forks are hashed from a mark of their
// own, so a fork cannot be shown as a leaf.

// MaxListItems is the most items a list may hold. It bounds how deep any
// walk goes.
const MaxListItems uint64 = 1 << 40

const (
	fileForkMark   = 0x01
	folderForkMark = 0x03
)

// listKind is what a list is a list of.
type listKind uint8

const (
	// fileTree: a file's chunks, in the file's order.
	fileTree listKind = iota
	// folderTree: a folder's entries, sorted by name. Its forks record names.
	folderTree
)

// Node is a node of a list's tree: its hash, and the bytes of file content
// under it.
type Node struct {
	Hash Hash
	Size uint64
}

// emptyListNode is what an empty list has in place of a tree for alg.
func emptyListNode(alg HashAlg) Node {
	return Node{Hash: ZeroHash(alg), Size: 0}
}

// leaf is one item of a list as its tree sees it: the item's leaf, and for a
// folder's list the entry's name. A file's list has no names.
type leaf struct {
	node Node
	name string
}

// carried is a node sent in place of the items under it. In a folder's tree
// it comes with the first name under it, which the fork above it hashes as
// the first name of its right half.
//
// One carried node is in no right half: the one that begins with the list's
// first item. No hash covers a name for it, so it has none, and a checker
// takes none. That way every byte of a branch is covered by the hash it is
// held against.
type carried struct {
	node      Node
	firstName string
}

// shown is what a branch shows, once it is rebuilt: the node on top of the
// list, to hold against the hash and size the list is known by, and how many
// bytes of file content come before the first opened item.
type shown struct {
	top    Node
	offset uint64
}

// split is where a list of width items is halved: the largest power of two
// below it. The width is 2 at least.
func split(width uint64) uint64 {
	return 1 << (bits.Len64(width-1) - 1)
}

// fork joins two halves using alg. leftItems and rightItems say how many items
// of the list are under each.
func fork(alg HashAlg, kind listKind, left Node, leftItems uint64, right Node, rightItems uint64, rightFirstName string) (Node, error) {
	if !alg.Valid() {
		return Node{}, invalid("an unknown hash algorithm")
	}
	if left.Hash.Alg() != alg || right.Hash.Alg() != alg {
		return Node{}, invalid("a node uses another hash algorithm than its list")
	}
	size := left.Size + right.Size
	if size < left.Size {
		return Node{}, sizeOverflow("list size")
	}
	d := alg.DigestLen()
	fixed := 33 + 2*d
	var room [33 + 2*MaxDigestBytes + MaxNameBytes]byte
	message := room[:fixed]
	message[0] = fileForkMark
	if kind == folderTree {
		message[0] = folderForkMark
	}
	copy(message[1:1+d], left.Hash.rawBytes())
	binary.BigEndian.PutUint64(message[1+d:9+d], left.Size)
	binary.BigEndian.PutUint64(message[9+d:17+d], leftItems)
	copy(message[17+d:17+2*d], right.Hash.rawBytes())
	binary.BigEndian.PutUint64(message[17+2*d:25+2*d], right.Size)
	binary.BigEndian.PutUint64(message[25+2*d:33+2*d], rightItems)
	if kind == folderTree {
		message = append(message, rightFirstName...)
	}
	return Node{Hash: HashOf(alg, message), Size: size}, nil
}

// checkList: a whole list has to be short enough, every leaf has to use alg,
// and a folder's has to be sorted by name with no name twice.
func checkList(alg HashAlg, kind listKind, leaves []leaf) error {
	if !alg.Valid() {
		return invalid("an unknown hash algorithm")
	}
	if uint64(len(leaves)) > MaxListItems {
		return invalid("a list holds more items than the format allows")
	}
	for at := range leaves {
		if leaves[at].node.Hash.Alg() != alg {
			return invalid("a leaf uses another hash algorithm than its list")
		}
	}
	if kind == folderTree && !namesAscend(leaves) {
		return invalid("a folder's entries are not sorted by name, or a name is there twice")
	}
	return nil
}

func namesAscend(leaves []leaf) bool {
	for at := 1; at < len(leaves); at++ {
		if leaves[at-1].name >= leaves[at].name {
			return false
		}
	}
	return true
}

// topOf is the node on top of a whole list. An empty list gives emptyListNode(alg).
func topOf(alg HashAlg, kind listKind, leaves []leaf) (Node, error) {
	if err := checkList(alg, kind, leaves); err != nil {
		return Node{}, err
	}
	// Two whole trees of one width are joined as soon as they stand side by
	// side, so the stack holds one tree for each 1 bit of the count so far.
	// Each is kept with the place of its first item and its width.
	type standing struct {
		node         Node
		first, width int
	}
	var stack []standing
	for index := range leaves {
		right := standing{leaves[index].node, index, 1}
		for len(stack) > 0 {
			left := stack[len(stack)-1]
			if left.width != right.width {
				break
			}
			stack = stack[:len(stack)-1]
			joined, err := fork(alg, kind, left.node, uint64(left.width), right.node, uint64(right.width), leaves[right.first].name)
			if err != nil {
				return Node{}, err
			}
			right = standing{joined, left.first, left.width * 2}
		}
		stack = append(stack, right)
	}
	if len(stack) == 0 {
		return emptyListNode(alg), nil
	}
	// What is left joins from the right: each is the left half of all after
	// it.
	top := stack[len(stack)-1]
	for at := len(stack) - 2; at >= 0; at-- {
		left := stack[at]
		joined, err := fork(alg, kind, left.node, uint64(left.width), top.node, uint64(top.width), leaves[top.first].name)
		if err != nil {
			return Node{}, err
		}
		top = standing{joined, left.first, left.width + top.width}
	}
	return top.node, nil
}

// listTree is a list's tree kept whole, for showing parts of it. It keeps
// its own copy of the leaves, and of the names in a folder's list.
type listTree struct {
	alg    HashAlg
	kind   listKind
	leaves []Node
	// names are a folder's names, in the list's order. A file's list has
	// none.
	names []string
	// levels[j] holds, in order, the nodes over 2^(j+1) items each.
	levels [][]Node
}

func buildListTree(alg HashAlg, kind listKind, leaves []leaf) (*listTree, error) {
	if err := checkList(alg, kind, leaves); err != nil {
		return nil, err
	}
	return listTreeOf(alg, kind, leaves)
}

// listTreeOf is the tree of a list as it is given, whatever order its names
// are in. The library builds no tree this way: a list is checked first. An
// author is free to hash any list, though, so the tests build such trees to
// see that nothing of them can be shown that a search would not find.
func listTreeOf(alg HashAlg, kind listKind, leaves []leaf) (*listTree, error) {
	if !alg.Valid() {
		return nil, invalid("an unknown hash algorithm")
	}
	for at := range leaves {
		if leaves[at].node.Hash.Alg() != alg {
			return nil, invalid("a leaf uses another hash algorithm than its list")
		}
	}
	tree := &listTree{alg: alg, kind: kind, leaves: make([]Node, len(leaves))}
	for at := range leaves {
		tree.leaves[at] = leaves[at].node
	}
	if kind == folderTree {
		tree.names = make([]string, len(leaves))
		for at := range leaves {
			tree.names[at] = leaves[at].name
		}
	}
	below := tree.leaves
	belowWidth := 1
	for len(below) >= 2 {
		level := make([]Node, len(below)/2)
		for pair := range level {
			name := leaves[(pair*2+1)*belowWidth].name
			items := uint64(belowWidth)
			joined, err := fork(alg, kind, below[pair*2], items, below[pair*2+1], items, name)
			if err != nil {
				return nil, err
			}
			level[pair] = joined
		}
		tree.levels = append(tree.levels, level)
		below = level
		belowWidth *= 2
	}
	return tree, nil
}

// name is the name of the entry at index. A file's list has none.
func (t *listTree) name(index int) string {
	if t.kind == folderTree {
		return t.names[index]
	}
	return ""
}

// count is how many items the list holds.
func (t *listTree) count() uint64 {
	return uint64(len(t.leaves))
}

// estimatedBytes is an approximate in-memory footprint of the list tree.
func (t *listTree) estimatedBytes() uint64 {
	// Node is Hash (65 bytes padded to 72) + Size (8 bytes) = 80 bytes.
	const nodeBytes = 80
	total := uint64(len(t.leaves)) * nodeBytes
	total = addSaturating(total, uint64(len(t.names))*16)
	for _, level := range t.levels {
		total = addSaturating(total, 24)
		total = addSaturating(total, uint64(len(level))*nodeBytes)
	}
	return total
}

// top is the node on top of the list.
func (t *listTree) top() (Node, error) {
	if len(t.leaves) == 0 {
		return emptyListNode(t.alg), nil
	}
	return t.node(0, len(t.leaves))
}

// node is the node over the width items that start at offset. Every node a
// walk from the top asks for either has a width that is a power of two and
// starts at a multiple of it, and is kept, or it lies on the list's right
// edge and is joined from such nodes.
func (t *listTree) node(offset, width int) (Node, error) {
	if width&(width-1) == 0 {
		level := bits.TrailingZeros(uint(width))
		if level == 0 {
			return t.leaves[offset], nil
		}
		return t.levels[level-1][offset>>level], nil
	}
	leftWidth := int(split(uint64(width)))
	left, err := t.node(offset, leftWidth)
	if err != nil {
		return Node{}, err
	}
	right, err := t.node(offset+leftWidth, width-leftWidth)
	if err != nil {
		return Node{}, err
	}
	return fork(t.alg, t.kind, left, uint64(leftWidth), right, uint64(width-leftWidth), t.name(offset+leftWidth))
}

// open gives the nodes to send with items start up to, not including, end:
// one for each branch of items that is left out, in the order a checker meets
// them.
func (t *listTree) open(start, end uint64) ([]carried, error) {
	if start >= end || end > t.count() {
		return nil, invalid("the items to open are outside the list")
	}
	var nodes []carried
	if err := t.collect(0, len(t.leaves), int(start), int(end), &nodes); err != nil {
		return nil, err
	}
	return nodes, nil
}

func (t *listTree) collect(offset, width, start, end int, nodes *[]carried) error {
	after := offset + width
	if after <= start || end <= offset {
		over, err := t.node(offset, width)
		if err != nil {
			return err
		}
		// The node that begins the list is in no right half, and so has no
		// name that a fork hashes.
		firstName := ""
		if offset != 0 {
			firstName = t.name(offset)
		}
		*nodes = append(*nodes, carried{node: over, firstName: firstName})
		return nil
	}
	if start <= offset && after <= end {
		return nil
	}
	leftWidth := int(split(uint64(width)))
	if err := t.collect(offset, leftWidth, start, end, nodes); err != nil {
		return err
	}
	return t.collect(offset+leftWidth, width-leftWidth, start, end, nodes)
}

// checkBranch rebuilds the top of a list of count items from the opened
// items, which start at item start, and the nodes carried for the rest.
//
// The caller holds the result against the hash and the size that the list is
// known by. In a folder's list every opened entry must also be where the
// fork names send its name, so that an entry is never shown at a place where
// a search for its name would not find it.
func checkBranch(alg HashAlg, kind listKind, count, start uint64, opened []leaf, nodes []carried) (shown, error) {
	return runWalk(alg, kind, count, start, opened, nodes, "", false)
}

// checkLookup rebuilds the top of a folder's list from the one entry at the
// place where name can be, and says whether that entry has the name. Each
// fork sends the name left when it sorts before the fork's name and right
// otherwise, so for one folder and one name there is one place, and one
// answer.
func checkLookup(alg HashAlg, count, index uint64, entry leaf, name string, nodes []carried) (shown, bool, error) {
	result, err := runWalk(alg, folderTree, count, index, []leaf{entry}, nodes, name, true)
	if err != nil {
		return shown{}, false, err
	}
	return result, entry.name == name, nil
}

type listWalk struct {
	alg       HashAlg
	kind      listKind
	start     uint64
	end       uint64
	opened    []leaf
	carried   []carried
	next      int
	before    uint64
	lookup    string
	hasLookup bool
}

func runWalk(alg HashAlg, kind listKind, count, start uint64, opened []leaf, nodes []carried, lookup string, hasLookup bool) (shown, error) {
	if !alg.Valid() {
		return shown{}, invalid("an unknown hash algorithm")
	}
	if count > MaxListItems {
		return shown{}, invalid("a list holds more items than the format allows")
	}
	length := uint64(len(opened))
	end := start + length
	if length == 0 || end < start || end > count {
		return shown{}, invalid("the opened items are outside the list")
	}
	for at := range opened {
		if opened[at].node.Hash.Alg() != alg {
			return shown{}, invalid("an opened leaf uses another hash algorithm")
		}
	}
	for at := range nodes {
		if nodes[at].node.Hash.Alg() != alg {
			return shown{}, invalid("a carried node uses another hash algorithm")
		}
	}
	switch kind {
	case fileTree:
		for at := range nodes {
			if nodes[at].firstName != "" {
				return shown{}, invalid("a node of a file's tree carries a name")
			}
		}
	case folderTree:
		if !namesAscend(opened) {
			return shown{}, invalid("opened entries are not sorted by name, or a name is there twice")
		}
	}
	w := listWalk{
		alg:       alg,
		kind:      kind,
		start:     start,
		end:       end,
		opened:    opened,
		carried:   nodes,
		lookup:    lookup,
		hasLookup: hasLookup,
	}
	top, _, err := w.node(0, count)
	if err != nil {
		return shown{}, err
	}
	if w.next != len(w.carried) {
		return shown{}, invalid("a branch carries more nodes than it needs")
	}
	return shown{top: top, offset: w.before}, nil
}

func (w *listWalk) item(index uint64) *leaf {
	return &w.opened[index-w.start]
}

// node is the node over the width items that start at offset, and the first
// name under it. No more than 41 calls are ever nested, because the list
// holds at most 2^40 items.
func (w *listWalk) node(offset, width uint64) (Node, string, error) {
	after := offset + width
	if after <= w.start || w.end <= offset {
		if w.next == len(w.carried) {
			return Node{}, "", invalid("a branch carries fewer nodes than it needs")
		}
		over := &w.carried[w.next]
		w.next++
		// In a folder's tree, the node that begins the list has no name, and
		// every other carried node has one: see carried.
		if w.kind == folderTree && (offset == 0) != (over.firstName == "") {
			if offset == 0 {
				return Node{}, "", invalid("the carried node that begins a folder's list has a name")
			}
			return Node{}, "", invalid("a carried node of a folder's tree has no name")
		}
		if after <= w.start {
			before := w.before + over.node.Size
			if before < w.before {
				return Node{}, "", sizeOverflow("list size")
			}
			w.before = before
		}
		return over.node, over.firstName, nil
	}
	if width == 1 {
		item := w.item(offset)
		return item.node, item.name, nil
	}
	middle := offset + split(width)
	left, firstName, err := w.node(offset, middle-offset)
	if err != nil {
		return Node{}, "", err
	}
	right, forkName, err := w.node(middle, after-middle)
	if err != nil {
		return Node{}, "", err
	}
	if w.kind == folderTree {
		if err := w.checkNames(offset, middle, after, forkName); err != nil {
			return Node{}, "", err
		}
	}
	joined, err := fork(w.alg, w.kind, left, middle-offset, right, after-middle, forkName)
	if err != nil {
		return Node{}, "", err
	}
	return joined, firstName, nil
}

// checkNames, at a fork of a folder's tree: every opened entry on its left
// sorts before the fork's name, and every opened entry on its right sorts
// after it, except the right half's own first entry, which has that name. A
// name that is looked up takes the same turn as the entry it is shown.
func (w *listWalk) checkNames(offset, middle, after uint64, forkName string) error {
	leftEnd := min(w.end, middle)
	if max(w.start, offset) < leftEnd && w.item(leftEnd-1).name >= forkName {
		return invalid("an entry is left of a fork whose name it does not sort before")
	}
	rightStart := max(w.start, middle)
	if rightStart > middle && rightStart < min(w.end, after) && w.item(rightStart).name <= forkName {
		return invalid("an entry is right of a fork whose name it does not sort after")
	}
	if w.hasLookup {
		nameGoesLeft := w.lookup < forkName
		entryIsLeft := w.start < middle
		if nameGoesLeft != entryIsLeft {
			return invalid("the opened entry is not where the name would be")
		}
	}
	return nil
}
