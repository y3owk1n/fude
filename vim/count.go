package vim

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// counts are how much text there is.
type counts struct{ lines, words, chars, bytes int }

func countText(s string) counts {
	return counts{strings.Count(s, "\n") + 1, len(strings.Fields(s)), utf8.RuneCountInString(s), len(s)}
}

// place says which line, word and byte of t the cursor c is on, and which
// character when they are not all one byte (B631).
func place(t Text, c int) string {
	all := countText(t.Slice(0, t.Len()))
	if all.bytes == 0 {
		return "the buffer is empty"
	}
	at := countText(t.Slice(0, next(t, c, LineEnd(t, c))))
	s := fmt.Sprintf("line %d of %d, word %d of %d, ", at.lines, all.lines, at.words, all.words)
	if all.chars != all.bytes {
		s += fmt.Sprintf("character %d of %d, ", at.chars, all.chars)
	}
	return s + fmt.Sprintf("byte %d of %d", c+1, all.bytes)
}

// countSelection is g<C-g> in visual mode. It says how much of the text is
// selected, and keeps it selected.
func countSelection(m *Machine, x visualCall) error {
	r, all := m.selection(), countText(x.t.Slice(0, x.t.Len()))
	var in counts
	if r.block {
		for ls := LineStart(x.t, r.start); ; ls = LineEnd(x.t, ls) + 1 {
			s, e := m.blockSpan(x.t, ls, r)
			n := countText(x.t.Slice(s, e))
			in = counts{in.lines + 1, in.words + n.words, in.chars + n.chars, in.bytes + n.bytes}
			if LineEnd(x.t, ls) >= r.end {
				break
			}
		}
	} else {
		// A selection of lines ends before the last one's break.
		end, last := r.end, max(r.end-1, r.start)
		if r.lines {
			end, last = min(r.end+1, x.t.Len()), r.end
		}
		in = countText(x.t.Slice(r.start, end))
		in.lines = x.t.LineOf(last) - x.t.LineOf(r.start) + 1
	}
	s := fmt.Sprintf("%d of %d lines, %d of %d words, ", in.lines, all.lines, in.words, all.words)
	if all.chars != all.bytes {
		s += fmt.Sprintf("%d of %d characters, ", in.chars, all.chars)
	}
	m.msg = s + fmt.Sprintf("%d of %d bytes selected", in.bytes, all.bytes)
	return nil
}
