package kernel

import (
	"slices"
	"strings"
)

// Part is what a range of the text held at a node, and where it was then.
type Part struct {
	ID         NodeID
	Start, End int
	Text       string
}

// Trace follows [start, end) back along the way to the head. It returns what
// the range held at each node that changed it, newest first, then what it
// held before them all. It stops at the change that wrote the whole range,
// and at one that reaches past it, which whole is false for.
//
// Text deleted right at the range's edge was not part of it. With lines set,
// the range is whole lines without the last line break, and text deleted at
// its edge was part of it when it held no line break.
func (b *Buffer) Trace(start, end int, lines bool) (parts []Part, whole bool) {
	p := Part{Start: start, End: end, Text: b.text.Slice(start, end)}
	id := b.head
	n, ok := Node{}, b.group != nil
	if ok {
		n = *b.group
	}
	for {
		if !ok {
			i, found := b.index(id)
			if !found {
				return append(parts, p), true
			}
			n = b.nodes[i]
		}
		before, how := p.before(net(n), lines)
		if how == touched && before.Text == "" && !lines {
			how = born
		}
		if how != untouched {
			p.ID = n.ID
			parts = append(parts, p)
		}
		if how == born || how == crossed {
			return parts, how == born
		}
		p, id, ok = before, n.Parent, false
	}
}

// Lost returns the text that changes took out of the buffer, newest first.
// That is what each node on the way to the head replaced, and what each node
// off that way wrote. A part's range is where the text was, before the node that
// replaced it or after the one that wrote it. ID is that node.
func (b *Buffer) Lost() []Part {
	kept := map[NodeID]bool{}
	for id := b.head; ; {
		i, ok := b.index(id)
		if !ok {
			break
		}
		kept[id] = true
		id = b.nodes[i].Parent
	}
	var out []Part
	for _, n := range slices.Backward(b.nodes) {
		c, shift := net(n), 0
		for i, e := range c.Edits {
			p := Part{ID: n.ID, Start: e.Start, End: e.End, Text: c.Removed[i]}
			if !kept[n.ID] {
				p = Part{ID: n.ID, Start: e.Start + shift, End: e.Start + shift + len(e.Text), Text: e.Text}
			}
			shift += len(e.Text) - (e.End - e.Start)
			if p.Text != "" {
				out = append(out, p)
			}
		}
	}
	return out
}

// How a change met a range.
type met int

const (
	untouched met = iota
	touched
	born    // it wrote the whole range
	crossed // it reaches past the range
)

// before returns p as it was before c.
func (p Part) before(c Change, lines bool) (Part, met) {
	var old strings.Builder
	how := untouched
	shift := 0    // how much the edits so far grew the text
	at := p.Start // how far old has read p
	start := -1
	for i, e := range c.Edits {
		from, to := e.Start+shift, e.Start+shift+len(e.Text)
		pure := c.Removed[i] == ""
		// A deletion at the edge.
		own := from == to && (from == p.Start || from == p.End) && lines && !strings.Contains(c.Removed[i], "\n")
		if from > p.End || from == p.End && !own {
			break
		}
		// A line break put in just before an empty line may have made it.
		made := to == p.Start && p.Start == p.End && pure && strings.HasPrefix(e.Text, "\n")
		if to < p.Start || to == p.Start && !own && !made {
			shift += len(e.Text) - (e.End - e.Start)
			continue
		}
		switch {
		case from <= p.Start && to >= p.End && pure && (from < p.Start || to > p.End || !lines || strings.Contains(e.Text, "\n")):
			return p, born
		case from < p.Start || to > p.End:
			return p, crossed
		}
		if start < 0 {
			start = p.Start - shift
		}
		how = touched
		old.WriteString(p.Text[at-p.Start : from-p.Start])
		old.WriteString(c.Removed[i])
		at = to
		shift += len(e.Text) - (e.End - e.Start)
	}
	if how == untouched {
		p.Start, p.End = p.Start-shift, p.End-shift
		return p, untouched
	}
	old.WriteString(p.Text[at-p.Start:])
	return Part{Start: start, End: start + old.Len(), Text: old.String()}, touched
}

// net returns n's changes as one, from the text before n to the text after.
func net(n Node) Change {
	if len(n.Changes) == 1 {
		return n.Changes[0]
	}
	var c Change
	for _, next := range n.Changes {
		// From the last, so the offsets of those before it hold.
		for i := len(next.Edits) - 1; i >= 0; i-- {
			c = c.then(next.Edits[i], next.Removed[i])
		}
	}
	for i := len(c.Edits) - 1; i >= 0; i-- {
		if c.Edits[i].Text == c.Removed[i] {
			c.Edits, c.Removed = slices.Delete(c.Edits, i, i+1), slices.Delete(c.Removed, i, i+1)
		}
	}
	return c
}

// then returns c with e, made after it, which replaced removed. Edits that
// touch become one.
func (c Change) then(e Edit, removed string) Change {
	lo, shift := 0, 0
	for ; lo < len(c.Edits); lo++ {
		x := c.Edits[lo]
		if x.Start+shift+len(x.Text) >= e.Start {
			break
		}
		shift += len(x.Text) - (x.End - x.Start)
	}
	all := Edit{Start: e.Start - shift, Text: e.Text}
	var old strings.Builder
	at, hi := e.Start, lo // how far old has read removed
	for ; hi < len(c.Edits); hi++ {
		x := c.Edits[hi]
		from, to := x.Start+shift, x.Start+shift+len(x.Text)
		if from > e.End {
			break
		}
		if from < e.Start {
			all.Start, all.Text = x.Start, x.Text[:e.Start-from]+all.Text
		}
		if to > e.End {
			all.Text += x.Text[e.End-from:]
		}
		if from > at {
			old.WriteString(removed[at-e.Start : from-e.Start])
		}
		old.WriteString(c.Removed[hi])
		at = max(at, to)
		shift += len(x.Text) - (x.End - x.Start)
	}
	if at < e.End {
		old.WriteString(removed[at-e.Start:])
	}
	all.End = all.Start + old.Len()
	return Change{slices.Replace(c.Edits, lo, hi, all), slices.Replace(c.Removed, lo, hi, old.String())}
}
