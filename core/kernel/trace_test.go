package kernel_test

import (
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/y3owk1n/fude/core/kernel"
)

// B636
func TestB636Trace(t *testing.T) {
	type edits = []kernel.Edit
	one := func(start, end int, text string) edits { return edits{{Start: start, End: end, Text: text}} }
	for _, c := range []struct {
		name, text string
		steps      [][]edits // each a node, of the changes in it
		lines      bool
		part       string // what the range holds now
		want       []string
		whole      bool
	}{
		{"edits elsewhere leave it alone", "a\nb\nc", [][]edits{{one(0, 1, "aaa")}, {one(4, 5, "B")}, {one(6, 7, "")}, {one(0, 0, "x\n")}}, true, "B", []string{"B", "b"}, true},
		{"typing over a word", "a one b", [][]edits{{one(2, 5, ""), one(2, 2, "t"), one(3, 3, "wo")}}, false, "two", []string{"two", "one"}, true},
		{"several edits of one change", "ab ab", [][]edits{{edits{{Start: 0, End: 1, Text: "xx"}, {Start: 3, End: 4, Text: "yy"}}}}, true, "xxb yyb", []string{"xxb yyb", "ab ab"}, true},
		{"the change that wrote it", "a\nc", [][]edits{{one(1, 1, "\n"), one(2, 2, "b")}, {one(3, 3, "b")}}, true, "bb", []string{"bb", "b"}, true},
		{"a change past its edge", "one\ntwo\nthree", [][]edits{{one(2, 5, "X")}}, false, "wo", []string{"wo"}, true},
		{"a change across its edge", "one\ntwo\nthree", [][]edits{{one(2, 5, "XY")}}, false, "Ywo", []string{"Ywo"}, false},
		{"text deleted at a line's end", "one two\nb", [][]edits{{one(3, 7, "")}}, true, "one", []string{"one", "one two"}, true},
		{"a line deleted at its edge", "one\ntwo\nb", [][]edits{{one(4, 8, "")}}, true, "one", []string{"one"}, true},
		{"a line emptied", "a\nb\nc", [][]edits{{one(2, 3, "")}}, true, "", []string{"", "b"}, true},
	} {
		b := kernel.New(c.text, nil)
		for _, node := range c.steps {
			b.BeginGroup("user")
			for _, e := range node {
				apply(t, b, e...)
			}
			b.EndGroup("user")
		}
		at := strings.Index(text(b), c.part)
		if c.part == "" {
			at = 2
		}
		parts, whole := b.Trace(at, at+len(c.part), c.lines)
		var got []string
		for _, p := range parts {
			got = append(got, p.Text)
			if s, ok := b.At(p.ID); !ok || s.Slice(p.Start, p.End) != p.Text {
				t.Errorf("%s: %q is not at %d in the text at %v", c.name, p.Text, p.Start, p.ID)
			}
		}
		if !slices.Equal(got, c.want) || whole != c.whole {
			t.Errorf("%s: got %q, %v, want %q, %v", c.name, got, whole, c.want, c.whole)
		}
	}

	// After random edits, each part is where Trace says it is.
	r := rand.New(rand.NewPCG(3, 4))
	for range 300 {
		b := kernel.New(strings.Repeat("ab\ncd\n", 6), nil)
		for range 12 {
			b.BeginGroup("user")
			for range r.IntN(4) + 1 {
				n := b.Snapshot().Len()
				start := r.IntN(n + 1)
				apply(t, b, kernel.Edit{Start: start, End: start + r.IntN(min(n-start, 3)+1), Text: "xy\nz"[:r.IntN(5)]})
			}
			b.EndGroup("user")
		}
		n := b.Snapshot().Len()
		start := r.IntN(n)
		end := start + r.IntN(n-start) + 1
		parts, _ := b.Trace(start, end, r.IntN(2) == 0)
		for _, p := range parts {
			if s, ok := b.At(p.ID); !ok || s.Slice(p.Start, p.End) != p.Text {
				t.Fatalf("%q is not at %d-%d in the text at %v", p.Text, p.Start, p.End, p.ID)
			}
		}
	}
}
