package syntax

import (
	"slices"

	ts "github.com/tree-sitter/go-tree-sitter"
)

// What % steps through: the words a block such as an if or a loop opens
// with, has between and ends with, and the nodes a tag opens and closes with
// (B611).
var (
	openWords  = []string{"if", "unless", "while", "until", "for", "select", "case", "function", "def", "class", "module", "begin", "do", "struct", "macro", "try", "#if", "#ifdef", "#ifndef"}
	midWords   = []string{"else", "elseif", "elif", "elsif", "when", "rescue", "ensure", "catch", "finally", "#else", "#elif", "#elifdef", "#elifndef"}
	endWords   = []string{"end", "fi", "done", "esac", "#endif"}
	openTags   = []string{"start_tag", "jsx_opening_element", "STag"}
	closeTags  = []string{"end_tag", "jsx_closing_element", "ETag"}
	tagsInside = []string{"<", ">", "</", "tag_name", "Name"}
)

// Match returns the start and end of the first word or tag at or after pos on
// its line, and of the one that matches it, as % goes to it. An if goes to
// its else, that to the next and the last to the if. It is false when a
// bracket comes first. It reads the last parse, moved through the edits made
// since.
func (h *Buffer) Match(t Text, pos int) (from, to [2]int, ok bool) {
	if h.tree == nil {
		return from, to, false
	}
	line := t.Len()
	if l := t.LineOf(pos); l+1 < t.Lines() {
		line = t.LineStart(l + 1)
	}
	root := h.tree.RootNode()
	for pos < line {
		n := root.DescendantForByteRange(uint(pos), uint(pos))
		if n == nil {
			return from, to, false
		}
		if n.ChildCount() > 0 || int(n.EndByte()) <= pos {
			pos++ // between two tokens
			continue
		}
		switch k := n.Kind(); {
		case slices.Contains([]string{"(", ")", "[", "]", "{", "}"}, k):
			return from, to, false
		case slices.Contains(openWords, k), slices.Contains(midWords, k), slices.Contains(endWords, k):
			if to := nextWord(n); to != nil {
				return ends(n), ends(to), true
			}
		case slices.Contains(tagsInside, k):
			if tag, to := tags(n); to != nil {
				return ends(tag), ends(to), true
			}
		}
		pos = int(n.EndByte())
	}
	return from, to, false
}

// ends are where n starts and ends.
func ends(n *ts.Node) [2]int { return [2]int{int(n.StartByte()), int(n.EndByte())} }

// nextWord returns the word after word in the largest block it is a word of,
// or the block's first after its last, or nil.
func nextWord(word *ts.Node) *ts.Node {
	var words []*ts.Node
	for n := word.Parent(); n != nil; n = n.Parent() {
		if w := blockWords(n); slices.ContainsFunc(w, func(n *ts.Node) bool { return n.Equals(*word) }) {
			words = w
		}
	}
	if words == nil {
		return nil
	}
	i := slices.IndexFunc(words, func(n *ts.Node) bool { return n.Equals(*word) })
	return words[(i+1)%len(words)]
}

// blockWords returns the words of the block n is, in order, or nil when it is
// not one that a word opens and another ends.
func blockWords(n *ts.Node) []*ts.Node {
	var words []*ts.Node
	for i := uint(0); i < n.ChildCount() && words == nil; i++ {
		if c := n.Child(i); !c.IsNamed() && slices.Contains(openWords, c.Kind()) {
			words = append(words, c)
		}
	}
	last := n
	for last.ChildCount() > 0 {
		last = last.Child(last.ChildCount() - 1)
	}
	if words == nil || last.IsNamed() || !slices.Contains(endWords, last.Kind()) {
		return nil
	}
	return append(middles(words, n), last)
}

// middles adds the words between the first and the last of the block n to
// words. Each is n's own, or opens a clause in it.
func middles(words []*ts.Node, n *ts.Node) []*ts.Node {
	for i := uint(0); i < n.ChildCount(); i++ {
		c := n.Child(i)
		if first := c.Child(0); first != nil && !first.IsNamed() && slices.Contains(midWords, first.Kind()) {
			words = middles(words, c)
		} else if !c.IsNamed() && slices.Contains(midWords, c.Kind()) {
			words = append(words, c)
		}
	}
	return words
}

// tags returns the tag n is in, and the one that closes or opens its element,
// or nil.
func tags(n *ts.Node) (tag, other *ts.Node) {
	tag = n.Parent()
	for tag != nil && !slices.Contains(openTags, tag.Kind()) && !slices.Contains(closeTags, tag.Kind()) {
		if tag.Kind() == "element" || tag.Kind() == "jsx_element" {
			return nil, nil
		}
		tag = tag.Parent()
	}
	if tag == nil || tag.Parent() == nil {
		return nil, nil
	}
	e := tag.Parent()
	first, last := e.Child(0), e.Child(e.ChildCount()-1)
	if !slices.Contains(openTags, first.Kind()) || !slices.Contains(closeTags, last.Kind()) {
		return nil, nil
	}
	if tag.Equals(*first) {
		return tag, last
	}
	return tag, first
}

// Function returns where the first function that starts after pos starts, or
// with end where the first that ends after it ends, on its last character.
// With back it is the last one before pos.
func (h *Buffer) Function(t Text, pos int, end, back bool) (int, bool) {
	if h.tree == nil {
		return 0, false
	}
	want, ok := h.objects.CaptureIndexForName("function.outer")
	if !ok {
		return 0, false
	}
	if back {
		h.cursor.SetByteRange(0, uint(pos+1))
	} else {
		h.cursor.SetByteRange(uint(pos), uint(t.Len()))
	}
	best, found := 0, false
	matches := h.cursor.Matches(h.objects, h.tree.RootNode(), nil)
	for m := matches.Next(); m != nil; m = matches.Next() {
		for _, c := range m.Captures {
			if c.Index != uint32(want) {
				continue
			}
			f := trim(t, span{int(c.Node.StartByte()), int(c.Node.EndByte())})
			at := f.start
			if end {
				at = max(f.end-1, f.start)
			}
			if at != pos && back == (at < pos) && (!found || back == (at > best)) {
				best, found = at, true
			}
		}
	}
	return best, found
}
