// Package kernel holds buffers: text, marks, transactions and the timeline.
// Write a Buffer from one goroutine. Snapshots are safe on any goroutine.
//
// The kernel does no I/O and reads no clock. Each Transaction carries the
// host's time, and a Store the host gives it receives every timeline node
// to persist. A Snapshot is a github.com/y3owk1n/fude/vim Text as it is, so
// the vim machine can edit a Buffer through a small host.
package kernel

import (
	"cmp"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strings"
	"time"

	"github.com/y3owk1n/fude/core/rope"
)

// Apply returns ErrStale when a transaction's base is not the current version.
var ErrStale = errors.New("kernel: stale base version")

// Version counts the transactions applied to a buffer in this session.
type Version uint64

// Origin is the client an edit came from.
type Origin string

// NodeID is a node's origin and that origin's sequence number. The zero
// NodeID is the root.
type NodeID struct {
	Origin Origin
	Seq    uint64
}

// Edit replaces [Start, End) with Text. Offsets are in the text before the
// transaction.
type Edit struct {
	Start, End int
	Text       string
}

// Transaction is an atomic set of sorted, non-overlapping edits.
type Transaction struct {
	Base    Version
	Origin  Origin
	Label   string
	Time    time.Time // the host's clock, since the kernel reads none
	Edits   []Edit
	Reverts NodeID // the node this undoes, for UndoOrigin
	// Forget makes the text after the edits the timeline's root. No node
	// keeps these edits or any before them, as a view that shows new text
	// in place of the old has nothing to undo. A buffer with a store
	// refuses it, since its log on disk would no longer match (B381).
	Forget bool
}

// Change is an applied transaction's edits and the text each replaced.
type Change struct {
	Edits   []Edit
	Removed []string
}

// Node is one timeline step. It holds one change, or several from a group.
// Treat it as read-only.
type Node struct {
	ID      NodeID
	Parent  NodeID
	Label   string
	Time    time.Time // when its first transaction was made
	Changes []Change
	Reverts NodeID `json:",omitzero"` // the node UndoOrigin undid with it
}

// Store receives every node as it is created.
type Store interface {
	Append(Node)
}

// Gravity decides whether a mark stays before or moves after text inserted at
// its position.
type Gravity int

const (
	Left  Gravity = iota // stays before text inserted at its position
	Right                // moves after text inserted at its position
)

// MarkID identifies a mark in its buffer.
type MarkID int

type mark struct {
	pos     int
	gravity Gravity
	dead    bool // deleted, its slot free for the next mark
}

// Snapshot is a buffer's text at one version. It never changes.
type Snapshot struct {
	text    rope.Rope
	version Version
}

// Version returns the version the snapshot was taken at.
func (s Snapshot) Version() Version { return s.version }

// Len returns the length of the text in bytes.
func (s Snapshot) Len() int { return s.text.Len() }

// Slice returns the bytes in [start, end).
func (s Snapshot) Slice(start, end int) string { return s.text.Slice(start, end) }

// AppendSlice appends the bytes in [start, end) to dst and returns it.
func (s Snapshot) AppendSlice(dst []byte, start, end int) []byte {
	return s.text.AppendSlice(dst, start, end)
}

// Chunks yields the bytes in [start, end) in the pieces the text holds them
// in, without a copy.
func (s Snapshot) Chunks(start, end int) iter.Seq[string] { return s.text.Chunks(start, end) }

// Lines returns the number of lines, one more than the newlines.
func (s Snapshot) Lines() int { return s.text.Lines() }

// LineStart returns where line n starts, counting from 0.
func (s Snapshot) LineStart(n int) int { return s.text.LineStart(n) }

// LineOf returns the line pos is on, counting from 0.
func (s Snapshot) LineOf(pos int) int { return s.text.LineOf(pos) }

// LineEnd returns the end of the line holding pos, before its newline.
func (s Snapshot) LineEnd(pos int) int { return s.text.LineEnd(pos) }

// Listener hears every change to a buffer's text as it is made, on the
// writing goroutine, with the text from before it. edits are sorted and
// apply to before.
type Listener interface {
	Changed(before Snapshot, edits []Edit)
}

// Buffer is text with marks and a timeline.
type Buffer struct {
	text    rope.Rope
	version Version
	store   Store
	hear    Listener
	nodes   []Node
	head    NodeID
	seq     map[Origin]uint64
	marks   []mark
	free    []MarkID          // the slots of deleted marks
	depth   map[Origin]int    // the groups each origin has open
	group   *Node             // the node being made, of one origin
	redo    map[NodeID]NodeID // the child each node was last undone from
	pos     map[NodeID]int    // where each node is in nodes

	log      []logged        // the newest edits, for Map
	reverted map[NodeID]bool // nodes UndoOrigin reverted, and the nodes that reverted them
}

// New returns a buffer holding text. store may be nil.
func New(text string, store Store) *Buffer {
	return &Buffer{text: rope.New(text), store: store, seq: map[Origin]uint64{}, depth: map[Origin]int{}, pos: map[NodeID]int{}}
}

// Load returns a buffer whose text is the text at node head. nodes must be in
// the order a Store received them. store may be nil.
func Load(text string, head NodeID, nodes []Node, store Store) (*Buffer, error) {
	b := New(text, store)
	seen := map[NodeID]bool{{}: true}
	for i, n := range nodes {
		if !seen[n.Parent] {
			return nil, fmt.Errorf("kernel: load node %v: parent %v not loaded before it", n.ID, n.Parent)
		}
		seen[n.ID] = true
		b.pos[n.ID] = i
		b.seq[n.ID.Origin] = max(b.seq[n.ID.Origin], n.ID.Seq)
		b.noteReverts(n)
	}
	if !seen[head] {
		return nil, fmt.Errorf("kernel: load: head %v is not a loaded node", head)
	}
	b.nodes = slices.Clone(nodes)
	b.head = head
	return b, nil
}

// Snapshot returns the current text.
func (b *Buffer) Snapshot() Snapshot { return Snapshot{b.text, b.version} }

// Head returns the timeline node the text is at.
func (b *Buffer) Head() NodeID { return b.head }

// Nodes returns the timeline in creation order.
func (b *Buffer) Nodes() []Node { return slices.Clone(b.nodes) }

// NodeCount is how many nodes Nodes returns, without copying them.
func (b *Buffer) NodeCount() int { return len(b.nodes) }

// Apply applies t at its base version, or returns ErrStale. Outside a group
// it makes one node.
func (b *Buffer) Apply(t Transaction) error {
	if t.Base != b.version {
		return fmt.Errorf("kernel: apply %q at version %d, buffer is at %d: %w", t.Label, t.Base, b.version, ErrStale)
	}
	if err := b.check(t.Edits); err != nil {
		return fmt.Errorf("kernel: apply %q: %w", t.Label, err)
	}
	if len(t.Edits) == 0 {
		return nil
	}
	if t.Forget && b.store != nil {
		return fmt.Errorf("kernel: apply %q: a buffer with a store keeps its timeline", t.Label)
	}
	if b.group != nil && b.group.ID.Origin != t.Origin {
		// A group never mixes origins, so another origin's change ends its node.
		b.commit()
	}
	c := b.edit(t.Edits)
	b.version++
	if t.Forget {
		b.nodes, b.head, b.group = nil, NodeID{}, nil
		clear(b.pos)
		clear(b.redo)
		clear(b.reverted)
		return nil
	}

	if b.group == nil {
		b.group = &Node{ID: b.next(t.Origin), Parent: b.head, Label: t.Label, Time: t.Time}
	}
	if t.Reverts != (NodeID{}) {
		b.group.Reverts = t.Reverts
	}
	b.group.Changes = append(b.group.Changes, c)
	if b.depth[t.Origin] == 0 {
		b.commit()
	}
	return nil
}

// Undo reverts the head node and moves the head to its parent. It returns
// where the reverted text starts, or false at the root.
func (b *Buffer) Undo() (int, bool) {
	b.close()
	i, ok := b.index(b.head)
	if !ok {
		return 0, false
	}
	n := b.nodes[i]
	start := -1
	for j := len(n.Changes) - 1; j >= 0; j-- {
		start = b.replay(inverse(n.Changes[j]), start)
	}
	if b.redo == nil {
		b.redo = map[NodeID]NodeID{}
	}
	b.redo[n.Parent] = n.ID
	b.head = n.Parent
	b.version++
	return start, true
}

// Redo reapplies the child of the head that was last undone, or the newest
// child. It returns where the reapplied text starts, or false at a leaf.
func (b *Buffer) Redo() (int, bool) {
	b.close()
	id, ok := b.redo[b.head]
	if !ok {
		for _, n := range b.nodes {
			if n.Parent == b.head {
				id, ok = n.ID, true
			}
		}
	}
	i, found := b.index(id)
	if !ok || !found {
		return 0, false
	}
	return b.forward(b.nodes[i]), true
}

// forward replays n, a child of the head, and makes it the head. It returns
// where the last change it made starts.
func (b *Buffer) forward(n Node) int {
	start := -1
	for _, c := range n.Changes {
		start = b.replay(c.Edits, start)
	}
	b.head = n.ID
	b.version++
	return start
}

// At returns the text at node id without moving to it, or false if there
// is no such node. The zero NodeID is the text before any edit.
func (b *Buffer) At(id NodeID) (Snapshot, bool) {
	up, down, ok := b.path(id)
	if !ok {
		return Snapshot{}, false
	}
	text := b.text
	if g := b.group; g != nil {
		// The open group's edits are in the text but on no node yet.
		for j := len(g.Changes) - 1; j >= 0; j-- {
			text = replace(text, inverse(g.Changes[j]), nil)
		}
	}
	for _, n := range up {
		for j := len(n.Changes) - 1; j >= 0; j-- {
			text = replace(text, inverse(n.Changes[j]), nil)
		}
	}
	for _, n := range down {
		for _, c := range n.Changes {
			text = replace(text, c.Edits, nil)
		}
	}
	return Snapshot{text, b.version}, true
}

// Goto moves the text to node id along the timeline, on any branch, without
// adding a node. It returns where the last change it made starts, or false
// if there is no such node.
func (b *Buffer) Goto(id NodeID) (int, bool) {
	b.close()
	up, down, ok := b.path(id)
	if !ok {
		return 0, false
	}
	start := 0
	for range up {
		start, _ = b.Undo()
	}
	for _, n := range down {
		start = b.forward(n)
	}
	return start, true
}

// path returns the nodes to undo from the head, newest first, and the nodes
// to then redo, oldest first, to reach id.
func (b *Buffer) path(id NodeID) (up, down []Node, ok bool) {
	chain := func(id NodeID) ([]Node, bool) {
		var out []Node
		for id != (NodeID{}) {
			i, found := b.index(id)
			if !found {
				return nil, false
			}
			out = append(out, b.nodes[i])
			id = b.nodes[i].Parent
		}
		return out, true
	}
	from, ok1 := chain(b.head)
	to, ok2 := chain(id)
	if !ok1 || !ok2 {
		return nil, nil, false
	}
	// Drop the ancestors both share, which end both chains.
	for len(from) > 0 && len(to) > 0 && from[len(from)-1].ID == to[len(to)-1].ID {
		from, to = from[:len(from)-1], to[:len(to)-1]
	}
	slices.Reverse(to)
	return from, to, true
}

// near is how close edits are for replace to splice them as one.
const near = 1024

// replace applies edits to text without touching marks, and puts the text
// each replaced in removed when it is not nil. Edits less than near apart
// are spliced as one piece of text, so many small ones build the rope once.
func replace(text rope.Rope, edits []Edit, removed []string) rope.Rope {
	old := text
	var buf []byte
	for i := len(edits) - 1; i >= 0; {
		j := i
		for j > 0 && edits[j].Start-edits[j-1].End < near {
			j--
		}
		from, to := edits[j].Start, edits[i].End
		if j == i {
			if removed != nil {
				removed[i] = old.Slice(from, to)
			}
			text = text.Replace(from, to, edits[i].Text)
			i--
			continue
		}
		buf = old.AppendSlice(buf[:0], from, to)
		var b strings.Builder
		b.Grow(len(buf))
		at := from
		for k := j; k <= i; k++ {
			e := edits[k]
			b.Write(buf[at-from : e.Start-from])
			b.WriteString(e.Text)
			if removed != nil {
				removed[k] = string(buf[e.Start-from : e.End-from])
			}
			at = e.End
		}
		text = text.Replace(from, to, b.String())
		i = j - 1
	}
	return text
}

// replay applies edits and returns the lowest position changed so far. start
// is the lowest position from earlier edits, or -1, and replay maps it
// through these edits first.
func (b *Buffer) replay(edits []Edit, start int) int {
	if start >= 0 {
		m := mark{pos: start, gravity: Left}
		for i := len(edits) - 1; i >= 0; i-- {
			m.pos = move(m, edits[i])
		}
		start = m.pos
	}
	b.edit(edits)
	if len(edits) > 0 && (start < 0 || edits[0].Start < start) {
		start = edits[0].Start
	}
	return start
}

// Listen makes l hear every later change to the text. A nil l stops it.
func (b *Buffer) Listen(l Listener) { b.hear = l }

// edit applies checked edits to the text and marks.
func (b *Buffer) edit(edits []Edit) Change {
	if b.hear != nil && len(edits) > 0 {
		b.hear.Changed(b.Snapshot(), edits)
	}
	if len(b.log) == logSize {
		// Keep every list of a version or none, as an undo logs several.
		cut := logSize / 2
		for cut < len(b.log) && b.log[cut].at == b.log[cut-1].at {
			cut++
		}
		b.log = slices.Delete(b.log, 0, cut)
	}
	b.log = append(b.log, logged{b.version, edits})
	c := Change{Edits: edits, Removed: make([]string, len(edits))}
	b.text = replace(b.text, edits, c.Removed)
	// A mark first moves through the edits that touch it, the last first.
	// Then it shifts by how much the edits before them grew the text.
	grew := make([]int, len(edits)+1)
	for i, e := range edits {
		grew[i+1] = grew[i] + len(e.Text) - (e.End - e.Start)
	}
	for m := range b.marks {
		if b.marks[m].dead {
			continue
		}
		k, _ := slices.BinarySearchFunc(edits, b.marks[m].pos+1, func(e Edit, p int) int { return cmp.Compare(e.Start, p) })
		for k--; k >= 0 && edits[k].End >= b.marks[m].pos; k-- {
			b.marks[m].pos = move(b.marks[m], edits[k])
		}
		b.marks[m].pos += grew[k+1]
	}
	return c
}

// inverse returns the edits that undo c, in offsets of the text after it.
func inverse(c Change) []Edit {
	inv := make([]Edit, len(c.Edits))
	shift := 0
	for i, e := range c.Edits {
		start := e.Start + shift
		inv[i] = Edit{Start: start, End: start + len(e.Text), Text: c.Removed[i]}
		shift += len(e.Text) - (e.End - e.Start)
	}
	return inv
}

func (b *Buffer) index(id NodeID) (int, bool) {
	i, ok := b.pos[id]
	return i, ok
}

// BeginGroup starts a group of o's transactions that becomes one node.
// Groups nest. A transaction of another origin applied inside it splits it.
func (b *Buffer) BeginGroup(o Origin) { b.depth[o]++ }

// EndGroup ends a group of o's and makes its node if anything was applied.
func (b *Buffer) EndGroup(o Origin) {
	if b.depth[o] == 0 {
		return
	}
	b.depth[o]--
	if b.depth[o] == 0 && b.group != nil && b.group.ID.Origin == o {
		b.commit()
	}
}

// SetMark places a mark at pos, clamped to the text.
func (b *Buffer) SetMark(pos int, g Gravity) MarkID {
	m := mark{pos: min(max(pos, 0), b.text.Len()), gravity: g}
	if n := len(b.free); n > 0 {
		id := b.free[n-1]
		b.free, b.marks[id] = b.free[:n-1], m
		return id
	}
	b.marks = append(b.marks, m)
	return MarkID(len(b.marks) - 1)
}

// DeleteMark stops a mark moving with edits. Its id may name a later mark.
func (b *Buffer) DeleteMark(id MarkID) {
	b.marks[id].dead = true
	b.free = append(b.free, id)
}

// MoveMark puts a mark at pos, clamped to the text.
func (b *Buffer) MoveMark(id MarkID, pos int) {
	b.marks[id].pos = min(max(pos, 0), b.text.Len())
}

// Mark returns a mark's current position.
func (b *Buffer) Mark(id MarkID) int { return b.marks[id].pos }

func (b *Buffer) check(edits []Edit) error {
	end := 0
	for _, e := range edits {
		if e.Start < end || e.End < e.Start || e.End > b.text.Len() {
			return fmt.Errorf("edit [%d, %d) is out of order or out of range [%d, %d]", e.Start, e.End, end, b.text.Len())
		}
		end = e.End
	}
	return nil
}

func (b *Buffer) next(o Origin) NodeID {
	b.seq[o]++
	return NodeID{o, b.seq[o]}
}

// close ends the open group, so the head node holds every edit in the text.
func (b *Buffer) close() {
	if b.group != nil {
		b.commit()
	}
}

func (b *Buffer) commit() {
	n := *b.group
	b.group = nil
	b.pos[n.ID] = len(b.nodes)
	b.nodes = append(b.nodes, n)
	b.head = n.ID
	b.noteReverts(n)
	if b.store != nil {
		b.store.Append(n)
	}
}

// move returns m's position after e. Marks on a replaced range's edge stay
// outside it, and marks inside go to their gravity's side.
func move(m mark, e Edit) int {
	switch {
	case m.pos < e.Start:
		return m.pos
	case m.pos > e.End:
		return m.pos + len(e.Text) - (e.End - e.Start)
	case m.pos == e.Start && e.End > e.Start:
		return e.Start
	case m.pos == e.End && e.End > e.Start:
		return e.Start + len(e.Text)
	case m.gravity == Left:
		return e.Start
	default:
		return e.Start + len(e.Text)
	}
}
