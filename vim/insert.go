package vim

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

func (m *Machine) insert(k Key) error {
	t, c := m.h.Text(), m.h.Cursor()
	if k != "<Up>" && k != "<Down>" {
		m.wantSet = false
	}
	if !k.isChar() {
		m.pad = 0
	}
	switch m.pending {
	case "<C-v>":
		return m.literal(k)
	case "<C-k>":
		return m.digraph(k)
	case "<C-g>":
		m.pending = ""
		if k == "u" {
			m.h.EndGroup()
			m.h.BeginGroup()
		}
		return nil
	}
	if m.pending == "<C-r>" {
		if k == "<C-r>" || k == "<C-o>" || k == "<C-p>" {
			// These ask for the text as it is, which <C-r> types already.
			return nil
		}
		m.pending = ""
		name, _ := utf8.DecodeRuneInString(string(k))
		if !k.isChar() {
			return nil
		}
		r, ok, err := m.fetch(name)
		if err != nil || !ok {
			return err
		}
		return m.typeText(r.text)
	}
	if name, ok := strings.CutPrefix(string(k), "<Plug>("); ok {
		// A host's command, as a mapping in insert mode runs it.
		return m.plug(strings.TrimSuffix(name, ")"), 0, true)
	}
	// A key the host added runs before the key's own work, and with no
	// edits lets the key do it (B323).
	kc, hooked := m.keyed[Insert][string(k)]
	hooked = hooked && m.mode == Insert && !m.asTyped
	if hooked && !k.isChar() {
		if done, err := m.typedKeyed(kc, t, c); done {
			return err
		}
	}
	if r, _ := utf8.DecodeRuneInString(string(k)); k == "<CR>" || k == "<Esc>" || k == "<C-]>" || k.isChar() && !isWord(r) {
		if err := m.abbreviate(); err != nil || k == "<C-]>" {
			return err
		}
		t, c = m.h.Text(), m.h.Cursor()
	}
	if ik, ok := inserts[string(k)]; ok {
		return ik.run(m, t, c, k)
	}
	if k.isChar() {
		if err := m.closeIndent(t, c, string(k)); err != nil {
			return err
		}
		t, c = m.h.Text(), m.h.Cursor()
		if hooked {
			if done, err := m.typedKeyed(kc, t, c); done {
				return err
			}
		}
		if k == "\t" && m.expandTab {
			iw := m.h.IndentWidth()
			return m.typeText(strings.Repeat(" ", iw-column(t, LineStart(t, c), c, m.h.TabWidth())%iw))
		}
		if err := m.typeText(string(k)); err != nil {
			return err
		}
		return m.wrapTyped()
	}
	return nil
}

// abbreviate replaces the word before the cursor with its abbreviation's
// text, when the word starts the line, the insert, or follows a character
// that is not part of a word.
func (m *Machine) abbreviate() error {
	if len(m.abbrevs) == 0 || m.mode != Insert {
		return nil
	}
	t, c := m.h.Text(), m.h.Cursor()
	ls := LineStart(t, c)
	before := t.Slice(ls, c)
	start := len(before)
	for start > 0 {
		r, n := utf8.DecodeLastRuneInString(before[:start])
		if !isWord(r) {
			break
		}
		start -= n
	}
	at := ls + start
	text, ok := m.abbrevs[before[start:]]
	if !ok || start == len(before) || at != ls && at < min(m.insStart, c) {
		return nil
	}
	if err := m.apply([]Edit{{Start: at, End: c, Text: text}}, m.label); err != nil {
		return err
	}
	m.h.SetCursor(at + len(text))
	return nil
}

// wrapTyped breaks the line once what is typed goes past text_width, at
// the last blank where the line before it fits. The new line takes the
// line's leader: its indent and a comment's marker, or blanks under a list
// item's.
func (m *Machine) wrapTyped() error {
	if m.textWidth <= 0 || m.mode != Insert {
		return nil
	}
	t, c := m.h.Text(), m.h.Cursor()
	ls, tab := LineStart(t, c), m.h.TabWidth()
	if column(t, ls, c, tab) <= m.textWidth {
		return nil
	}
	line := t.Slice(ls, c)
	lead, next := leader(line, tab)
	at := -1
	for i := len(lead); i < len(line); i++ {
		if (line[i] == ' ' || line[i] == '\t') && column(t, ls, ls+i, tab) <= m.textWidth {
			at = i
		}
	}
	if at < 0 {
		return nil
	}
	s, e := at, at
	for s > len(lead) && (line[s-1] == ' ' || line[s-1] == '\t') {
		s--
	}
	for e < len(line) && (line[e] == ' ' || line[e] == '\t') {
		e++
	}
	if s <= len(lead) {
		return nil
	}
	text := "\n" + next
	if err := m.apply([]Edit{{Start: ls + s, End: ls + e, Text: text}}, m.label); err != nil {
		return err
	}
	m.h.SetCursor(c - (e - s) + len(text))
	return nil
}

// leaders are the comment markers a broken line goes on with, and lists
// the markers of a list item, whose next lines go under its text.
var (
	leaders = []string{"///", "//!", "//", "#", "--", ";", "%", ">"}
	lists   = regexp.MustCompile(`^([-*+]|[0-9]+[.)])[ \t]+`)
)

// leader returns the start of line that a line broken from it repeats, and
// what the next line starts with in its place.
func leader(line string, tab int) (string, string) {
	indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
	rest := line[len(indent):]
	for _, l := range leaders {
		if strings.HasPrefix(rest, l) {
			after := rest[len(l):]
			l += after[:len(after)-len(strings.TrimLeft(after, " \t"))]
			return indent + l, indent + l
		}
	}
	if item := lists.FindString(rest); item != "" {
		return indent + item, indent + strings.Repeat(" ", textWidth(item, 0, tab))
	}
	return indent, indent
}

// typedKeyed runs the host's command for a key typed at c. Its edits go in
// as typed text does, with the cursor after the first one's text. It
// reports whether there were any.
func (m *Machine) typedKeyed(kc keyedCommand, t Text, c int) (bool, error) {
	edits := kc.run(t, c, c, false, nil)
	if len(edits) == 0 {
		return false, nil
	}
	m.autoIndent = false
	if err := m.apply(edits, m.label); err != nil {
		return true, err
	}
	m.h.SetCursor(edits[0].Start + len(edits[0].Text))
	return true, nil
}

// insertKey is an insert mode key that does more than type itself.
type insertKey struct {
	help string
	run  func(m *Machine, t Text, c int, k Key) error
}

// inserts are those keys. They work in replace mode too.
var inserts = map[string]insertKey{
	"<Esc>": {"leaves insert mode, typing the text n times when n started it", leaveInsert},
	"<C-c>": {"leaves insert mode, typing the text once", leaveInsert},
	"<C-v>": {"types the next key as it is, or the character a number names", waitKey},
	"<C-k>": {"types the character the next two keys name", waitKey},
	"<C-g>": {"with u after it, starts a new undo step", waitKey},
	"<C-a>": {"types the text last typed in insert mode", func(m *Machine, _ Text, _ int, _ Key) error {
		return m.typeLast()
	}},
	"<C-@>": {"types the text last typed in insert mode and leaves insert mode", func(m *Machine, t Text, c int, k Key) error {
		if err := m.typeLast(); err != nil {
			return err
		}
		return leaveInsert(m, t, c, k)
	}},
	"<C-e>": {"types the character below the cursor", copyKey},
	"<C-y>": {"types the character above the cursor", copyKey},
	"<Insert>": {"switches between insert and replace mode", func(m *Machine, _ Text, _ int, _ Key) error {
		if m.mode == Insert {
			m.mode, m.replaced = Replace, nil
		} else {
			m.mode = Insert
		}
		return nil
	}},
	"<CR>":  {"breaks the line", func(m *Machine, _ Text, _ int, _ Key) error { return m.newline() }},
	"<BS>":  {"deletes the character before the cursor", backspaceKey},
	"<C-h>": {"deletes the character before the cursor", backspaceKey},
	"<C-w>": {"deletes the word before the cursor", eraseBack},
	"<C-u>": {"deletes what was typed on the line, or the line before the cursor", eraseBack},
	"<C-r>": {"types the register named next", func(m *Machine, _ Text, _ int, k Key) error {
		m.pending = k
		return nil
	}},
	"<C-o>": {"runs one normal mode command, then comes back", func(m *Machine, _ Text, _ int, _ Key) error {
		m.h.EndGroup()
		m.mode, m.oneshot, m.armed, m.ended = Normal, true, false, m.endedLine()
		return nil
	}},
	"<C-t>": {"indents the line", indentKey},
	"<C-d>": {"outdents the line", indentKey},
	"<Del>": {"deletes the character under the cursor, or joins the next line", func(m *Machine, t Text, c int, _ Key) error {
		end := next(t, c, LineEnd(t, c))
		if end == c && c < t.Len() {
			end = c + 1 // the line break, which joins the next line
		}
		return m.apply([]Edit{{Start: c, End: end}}, m.label)
	}},
	"<Left>":    {"moves left", moveKey},
	"<Right>":   {"moves right", moveKey},
	"<Up>":      {"moves up a line", moveKey},
	"<Down>":    {"moves down a line", moveKey},
	"<Home>":    {"goes to the start of the line", moveKey},
	"<End>":     {"goes to the end of the line", moveKey},
	"<S-Left>":  {"goes to the start of the word before the cursor", moveKey},
	"<C-Left>":  {"goes to the start of the word of non-blanks before the cursor", moveKey},
	"<S-Right>": {"goes to the start of the next word", moveKey},
	"<C-Right>": {"goes to the start of the next word of non-blanks", moveKey},
	"<C-Home>":  {"goes to the start of the text", moveKey},
	"<C-End>":   {"goes to the end of the text", moveKey},
}

// backspaceKey is <BS> and <C-h>, which put back what replace mode typed
// over.
func backspaceKey(m *Machine, t Text, c int, _ Key) error {
	if m.mode == Replace {
		return m.unreplace()
	}
	return m.erase(m.backspace(t, c))
}

// eraseBack is <C-w> and <C-u>, which start a new undo step first.
func eraseBack(m *Machine, t Text, c int, k Key) error {
	m.h.EndGroup()
	m.h.BeginGroup()
	p := wordBefore(t, c, m.insStart)
	if k == "<C-u>" {
		p = lineBefore(t, c, m.insStart)
	}
	m.insStart = min(m.insStart, p)
	return m.erase(p)
}

// endedLine is the line whose end the cursor is at, or -1.
func (m *Machine) endedLine() int {
	if t, c := m.h.Text(), m.h.Cursor(); c == LineEnd(t, c) {
		return t.LineOf(c)
	}
	return -1
}

// pastEnd moves the cursor off the last character of the line <C-o> was
// typed at the end of, back to that end.
func (m *Machine) pastEnd() {
	t, c := m.h.Text(), m.h.Cursor()
	if end := LineEnd(t, c); m.ended == t.LineOf(c) && next(t, c, end) == end {
		m.h.SetCursor(end)
	}
}

// indentKey is <C-t> and <C-d>.
func indentKey(m *Machine, _ Text, _ int, k Key) error {
	return m.indentLine(k == "<C-t>")
}

// moveKey is the arrow keys, <Home> and <End>. A move splits the undo step.
func moveKey(m *Machine, t Text, c int, k Key) error {
	n := m.insertMove(t, c, k)
	if n != c {
		m.h.EndGroup()
		m.h.BeginGroup()
		m.h.SetCursor(n)
		m.insStart, m.insFresh = n, true
	}
	return nil
}

// insertMove returns where an arrow key, <Home> or <End> moves the cursor
// from c in insert mode. <Up> and <Down> keep the column, or go to the end
// of a shorter line.
func (m *Machine) insertMove(t Text, c int, k Key) int {
	start := LineStart(t, c)
	switch k {
	case "<Left>":
		return prev(t, start, c)
	case "<Right>":
		return next(t, c, LineEnd(t, c))
	case "<Home>":
		return start
	case "<End>":
		return LineEnd(t, c)
	case "<S-Left>", "<C-Left>":
		return wordBack(t, c, 1, k == "<C-Left>")
	case "<S-Right>", "<C-Right>":
		return wordForward(t, c, 1, k == "<C-Right>", false)
	case "<C-Home>":
		return 0
	case "<C-End>":
		return t.Len()
	}
	line := up(t, start, 1)
	if k == "<Down>" {
		line = down(t, start, 1)
	}
	if line == start {
		return c
	}
	p, end := m.toLine(t, c, line), LineEnd(t, line)
	reach, ok := m.h.Goal(end)
	if !ok {
		reach = column(t, line, end, m.h.TabWidth())
	}
	if reach > m.want {
		return p
	}
	return end
}

// startInsert starts insert mode at pos for the key k, or returns why the
// text may not change (B302).
func (m *Machine) startInsert(k Key, pos int) error {
	if err := m.h.Editable(); err != nil {
		return err
	}
	m.mode = Insert
	m.label = string(k)
	m.h.BeginGroup()
	m.h.SetCursor(pos)
	m.insStart, m.autoIndent, m.insFresh = pos, false, true
	return nil
}

// typeText inserts text the user typed or pasted.
func (m *Machine) typeText(s string) error {
	if m.mode == Cmdline {
		m.typeLine(s)
		return nil
	}
	m.autoIndent = false
	return m.insertText(s)
}

func (m *Machine) insertText(s string) error {
	if m.mode == Replace {
		return m.overwrite(s)
	}
	c := m.h.Cursor()
	s, m.pad = strings.Repeat(" ", m.pad)+s, 0
	if err := m.apply([]Edit{{Start: c, End: c, Text: s}}, m.label); err != nil {
		return err
	}
	m.h.SetCursor(c + len(s))
	return nil
}

// erase deletes from p to the cursor.
func (m *Machine) erase(p int) error {
	c := m.h.Cursor()
	if p >= c {
		return nil
	}
	if err := m.apply([]Edit{{Start: p, End: c}}, m.label); err != nil {
		return err
	}
	m.h.SetCursor(p)
	return nil
}

// backspace returns where <BS> deletes back to. In leading blanks it removes
// one indent width, as smarttab does, and at a line start it joins the lines.
func (m *Machine) backspace(t Text, c int) int {
	tab := m.h.TabWidth()
	ls := LineStart(t, c)
	if c == ls {
		return max(c-1, 0)
	}
	if strings.TrimLeft(t.Slice(ls, c), " \t") == "" {
		iw := m.h.IndentWidth()
		target := (column(t, ls, c, tab) - 1) / iw * iw
		p := c
		for p > ls && column(t, ls, p, tab) > target {
			p = prev(t, ls, p)
		}
		return p
	}
	return prev(t, ls, c)
}

// wordBefore returns where <C-w> deletes back to: the start of the word
// before c, past any blanks, stopping once at where typing began.
func wordBefore(t Text, c, start int) int {
	ls := LineStart(t, c)
	if c == ls {
		return max(c-1, 0)
	}
	p := c
	for p > ls && class(t, prev(t, ls, p), false) == 0 {
		p = prev(t, ls, p)
	}
	if p > ls {
		k := class(t, prev(t, ls, p), false)
		for p > ls && class(t, prev(t, ls, p), false) == k {
			p = prev(t, ls, p)
		}
	}
	if c > start && p < start && start >= ls {
		p = start
	}
	return p
}

// lineBefore returns where <C-u> deletes back to: where typing began on this
// line, or else the indent, or else the line start.
func lineBefore(t Text, c, start int) int {
	ls := LineStart(t, c)
	switch fnb := firstNonBlank(t, ls, LineEnd(t, ls)); {
	case c > start && start >= ls:
		return start
	case c > fnb:
		return fnb
	case c > ls:
		return ls
	}
	return max(c-1, 0)
}

// newline breaks the line at the cursor. The new line copies the indent of
// the current one, and an indent nothing was typed after goes away, as
// autoindent does. After an opening bracket the new line gets one more
// level, and the bracket's closing one, when it comes next, goes a line
// further down (B202, B211).
func (m *Machine) newline() error {
	if m.mode == Replace {
		return m.overwrite("\n")
	}
	t, c := m.h.Text(), m.h.Cursor()
	ls, le := LineStart(t, c), LineEnd(t, c)
	indent := t.Slice(ls, min(firstNonBlank(t, ls, le), c))
	if err := m.dropIndent(); err != nil {
		return err
	}
	before := strings.TrimRight(t.Slice(ls, c), " \t")
	if closing, ok := brackets[before[max(len(before)-1, 0):]]; ok {
		inner := m.indentText(textWidth(indent, 0, m.h.TabWidth()) + m.h.IndentWidth())
		text := "\n" + inner
		if strings.HasPrefix(strings.TrimLeft(t.Slice(c, le), " \t"), closing) {
			text += "\n" + indent
		}
		if err := m.insertText(text); err != nil {
			return err
		}
		m.h.SetCursor(c + 1 + len(inner))
		m.autoIndent = true
		return nil
	}
	if err := m.insertText("\n" + indent); err != nil {
		return err
	}
	m.autoIndent = indent != ""
	return nil
}

// openAbove opens a line above the cursor's for O, with the same indent, or a
// level more above a closing bracket (B211).
func (m *Machine) openAbove() error {
	t, c := m.h.Text(), m.h.Cursor()
	fnb := firstNonBlank(t, c, LineEnd(t, c))
	indent := t.Slice(c, fnb)
	if strings.Contains(")]}", t.Slice(fnb, min(fnb+1, t.Len()))) && fnb < t.Len() {
		indent = m.indentText(textWidth(indent, 0, m.h.TabWidth()) + m.h.IndentWidth())
	}
	if err := m.apply([]Edit{{Start: c, End: c, Text: indent + "\n"}}, m.label); err != nil {
		return err
	}
	m.h.SetCursor(c + len(indent))
	m.autoIndent = indent != ""
	return nil
}

// brackets are the closing brackets by their opening ones.
var brackets = map[string]string{"(": ")", "[": "]", "{": "}"}

// closeIndent gives the cursor's line the indent of the line its opening
// bracket is on when s is a closing bracket typed on a line of blanks
// (B211).
func (m *Machine) closeIndent(t Text, c int, s string) error {
	k := strings.Index(")]}", s)
	ls := LineStart(t, c)
	if k < 0 || m.mode != Insert || strings.TrimLeft(t.Slice(ls, c), " \t") != "" {
		return nil
	}
	open := outer(t, ls, 1, "([{"[k], s[0])
	if open < 0 {
		return nil
	}
	ols := LineStart(t, open)
	indent := t.Slice(ols, firstNonBlank(t, ols, LineEnd(t, ols)))
	if indent == t.Slice(ls, c) {
		return nil
	}
	if err := m.apply([]Edit{{Start: ls, End: c, Text: indent}}, m.label); err != nil {
		return err
	}
	m.h.SetCursor(ls + len(indent))
	m.autoIndent = false
	return nil
}

// dropIndent removes an autoindent nothing was typed after.
func (m *Machine) dropIndent() error {
	if !m.autoIndent {
		return nil
	}
	m.autoIndent = false
	t, c := m.h.Text(), m.h.Cursor()
	ls, le := LineStart(t, c), LineEnd(t, c)
	if c != le || ls == le || strings.TrimLeft(t.Slice(ls, le), " \t") != "" {
		return nil
	}
	if err := m.apply([]Edit{{Start: ls, End: le}}, m.label); err != nil {
		return err
	}
	m.h.SetCursor(ls)
	return nil
}

// indentLine shifts the cursor's line one indent width in for <C-t>, or out for
// <C-d>, keeping the cursor on the same text.
func (m *Machine) indentLine(in bool) error {
	t, c := m.h.Text(), m.h.Cursor()
	ls := LineStart(t, c)
	ind := firstNonBlank(t, ls, LineEnd(t, ls))
	w := column(t, ls, ind, m.h.TabWidth())
	if in {
		w += m.h.IndentWidth()
	} else {
		w = max(w-m.h.IndentWidth(), 0)
	}
	s := m.indentText(w)
	if err := m.apply([]Edit{{Start: ls, End: ind, Text: s}}, m.label); err != nil {
		return err
	}
	if c >= ind {
		m.h.SetCursor(c + len(s) - (ind - ls))
	} else {
		m.h.SetCursor(ls + len(s))
	}
	return nil
}

// leaveInsert is <Esc> and <C-c>, which go back to normal mode. After a
// count, as 3ix, <Esc> types what was typed n times in all, and after o
// and O on lines of their own.
func leaveInsert(m *Machine, _ Text, _ int, k Key) error {
	if n := m.insCount; n > 1 && k == "<Esc>" && m.blockInsert == nil {
		m.insCount = 0
		t, c := m.h.Text(), m.h.Cursor()
		typed := t.Slice(min(m.insStart, c), c)
		if m.mode == Replace {
			for _, r := range strings.Repeat(typed, n-1) {
				if err := m.overwrite(string(r)); err != nil {
					return err
				}
			}
			typed = ""
		}
		if m.label == "o" || m.label == "O" {
			typed = "\n" + t.Slice(LineStart(t, c), c)
		}
		if typed != "" && c >= m.insStart {
			more := strings.Repeat(typed, n-1)
			if err := m.apply([]Edit{{Start: c, End: c, Text: more}}, m.label); err != nil {
				return err
			}
			m.h.SetCursor(c + len(more))
		}
	}
	m.insCount = 0
	if b := m.blockInsert; b != nil {
		m.blockInsert = nil
		if err := m.finishBlock(b); err != nil {
			return err
		}
		m.h.EndGroup()
		m.mode = Normal
		m.h.SetCursor(clamp(m.h.Text(), b.home))
		return nil
	}
	if err := m.dropIndent(); err != nil {
		return err
	}
	t, c := m.h.Text(), m.h.Cursor()
	m.h.EndGroup()
	m.mode = Normal
	m.h.SetMark('^', c)
	if c >= m.insStart {
		m.keep('.', t.Slice(m.insStart, c))
	}
	m.h.SetCursor(prev(t, LineStart(t, c), c))
	return nil
}

// waitKey is <C-v> and <C-k>, which wait for the keys that name what to
// type.
func waitKey(m *Machine, _ Text, _ int, k Key) error {
	m.pending, m.spell = k, ""
	return nil
}

// typeLast types the register ., the text last typed in insert mode.
func (m *Machine) typeLast() error {
	r, ok, _ := m.fetch('.')
	if !ok {
		return nil
	}
	return m.typeText(r.text)
}

// copyKey is <C-e> and <C-y>, which type the character at the cursor's
// column on the line below or above, or beep when it has none.
func copyKey(m *Machine, t Text, c int, k Key) error {
	tab, ls := m.h.TabWidth(), LineStart(t, c)
	from := ls
	switch {
	case k == "<C-e>" && LineEnd(t, c) < t.Len():
		from = LineEnd(t, c) + 1
	case k == "<C-y>" && ls > 0:
		from = LineStart(t, ls-1)
	default:
		m.beep = true
		return nil
	}
	col := column(t, ls, c, tab)
	if column(t, from, LineEnd(t, from), tab) <= col {
		m.beep = true
		return nil
	}
	p := atColumn(t, from, col, tab)
	return m.typeText(t.Slice(p, next(t, p, LineEnd(t, from))))
}

// numberForms are the letters that start a number after <C-v>, with its
// base and how many digits it takes at most.
var numberForms = map[string][2]int{"o": {8, 3}, "O": {8, 3}, "x": {16, 2}, "X": {16, 2}, "u": {16, 4}, "U": {16, 8}}

// literal takes a key after <C-v>. A number names a character: up to 3
// decimal digits, or a letter of numberForms and its digits. A key that
// ends a number early types after it. Any other key types the character
// it sends, as <CR> types a carriage return.
func (m *Machine) literal(k Key) error {
	if m.spell == "" {
		if _, ok := numberForms[string(k)]; ok || len(k) == 1 && k[0] >= '0' && k[0] <= '9' {
			m.spell = string(k)
			if ok {
				return nil
			}
			return m.digitsDone("", 10, 3, "")
		}
		m.pending = ""
		return m.typeText(keyText(k))
	}
	prefix, base, most := "", 10, 3
	if f, ok := numberForms[m.spell[:1]]; ok {
		prefix, base, most = m.spell[:1], f[0], f[1]
	}
	if _, err := strconv.ParseUint(string(k), base, 8); len(k) == 1 && err == nil {
		m.spell += string(k)
		return m.digitsDone(prefix, base, most, "")
	}
	return m.digitsDone(prefix, base, 0, k)
}

// digitsDone types the character the digits after <C-v> name once there
// are most of them, or else waits for more. A key that ends them early
// types after them.
func (m *Machine) digitsDone(prefix string, base, most int, after Key) error {
	digits := m.spell[len(prefix):]
	if after == "" && len(digits) < most {
		return nil
	}
	m.pending, m.spell = "", ""
	text := prefix
	if digits != "" {
		n, err := strconv.ParseUint(digits, base, 32)
		if err != nil {
			return fmt.Errorf("character %s: %w", digits, err)
		}
		text = string(rune(n))
	}
	if err := m.typeText(text); err != nil {
		return err
	}
	switch {
	case after == "":
		return nil
	case m.mode == Cmdline:
		return m.cmdline(after)
	}
	return m.insert(after)
}

// keyText returns the character a key sends, or its name for a key that
// sends none, such as <Up>.
func keyText(k Key) string {
	switch {
	case k.isChar():
		return string(k)
	case k == "<CR>":
		return "\r"
	case k == "<Esc>":
		return "\x1b"
	case k == "<BS>":
		return "\b"
	case k == "<Del>":
		return "\x7f"
	case k == "<C-@>":
		return "\x00"
	case len(k) == 5 && strings.HasPrefix(string(k), "<C-") && strings.Contains("abcdefghijklmnopqrstuvwxyz[\\]^_", string(k[3])):
		return string(rune(k[3] & 0x1f))
	}
	return string(k)
}

// digraph takes a key after <C-k>: the first of two, or the second, which
// types the character the two name in either order, or else itself.
// <Esc> types nothing, and another named key its name.
func (m *Machine) digraph(k Key) error {
	if !k.isChar() {
		m.pending, m.spell = "", ""
		if k == "<Esc>" {
			return nil
		}
		return m.typeText(string(k))
	}
	if m.spell == "" {
		m.spell = string(k)
		return nil
	}
	first := m.spell
	m.pending, m.spell = "", ""
	r, ok := digraphs[first+string(k)]
	if !ok {
		r, ok = digraphs[string(k)+first]
	}
	if !ok {
		return m.typeText(string(k))
	}
	return m.typeText(string(r))
}
