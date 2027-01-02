package editor

import (
	"fmt"
	"slices"
	"strconv"
	"unicode/utf8"

	"github.com/y3owk1n/fude/api"
	"github.com/y3owk1n/fude/api/diff"
	"github.com/y3owk1n/fude/core/kernel"
	"github.com/y3owk1n/fude/frontend/wire"
	"github.com/y3owk1n/fude/vim"
)

// states returns the buffer's timeline in the order it was made: the text
// before any edit, then every node.
func states(b *buffer) []kernel.NodeID {
	ids := []kernel.NodeID{{}}
	for _, n := range b.text.Nodes() {
		ids = append(ids, n.ID)
	}
	return ids
}

// goTo moves b to node id and returns where the last change there starts,
// for the cursor.
func goTo(b *buffer, id kernel.NodeID) (int, bool) {
	start, ok := b.text.Goto(id)
	if !ok {
		return 0, false
	}
	b.head = b.text.Head()
	t := b.text.Snapshot()
	start = min(start, t.Len())
	// Stay off the end of a line that has text, as normal mode does.
	if ls := vim.LineStart(t, start); start == vim.LineEnd(t, start) && start > ls {
		_, n := utf8.DecodeLastRuneInString(t.Slice(ls, start))
		start -= n
	}
	return start, true
}

// step moves n states later in the order they were made, or earlier when n
// is negative, as g+ and g- do.
func (e *Session) step(n int) (int, bool) {
	ids := states(e.win.buf)
	i := slices.Index(ids, e.win.buf.text.Head()) + n
	if i < 0 || i >= len(ids) || n == 0 {
		return 0, false
	}
	return goTo(e.win.buf, ids[i])
}

// scratchKeys are the keys of a window fude wrote to show something, such
// as :messages or a diff, which [keymap.scratch] changes (B142, B212).
var scratchKeys = map[string]string{"q": ":close<CR>"}

// scrub moves src to state id. It moves the cursor of each window showing src
// to where the last change there starts.
func (e *Session) scrub(src *buffer, id kernel.NodeID) {
	start, _ := goTo(src, id)
	for _, w := range e.windows() {
		if w.buf == src {
			src.text.MoveMark(w.cursor, start)
		}
	}
}

// replace returns one edit that turns old into new, keeping the text they
// start and end with.
func replace(old, new string) kernel.Edit {
	pre, suf := 0, 0
	for pre < len(old) && pre < len(new) && old[pre] == new[pre] {
		pre++
	}
	for suf < len(old)-pre && suf < len(new)-pre && old[len(old)-1-suf] == new[len(new)-1-suf] {
		suf++
	}
	return kernel.Edit{Start: pre, End: len(old) - suf, Text: new[pre : len(new)-suf]}
}

// lineEdits turn old into new line by line, so marks and the history of the
// lines that stay hold (B636).
func lineEdits(old, new string) []kernel.Edit { return kernelEditsOf(diff.Edits(old, new)) }

// kernelEditsOf are a module's edits as the kernel takes them.
func kernelEditsOf(edits []api.Edit) []kernel.Edit {
	var out []kernel.Edit
	for _, ed := range edits {
		out = append(out, kernel.Edit{Start: ed.Start, End: ed.End, Text: ed.Text})
	}
	return out
}

// outside is the label of a change another program made to a file (B635).
const outside = "changed outside fude"

// panel shows p in a read-only window titled p.Title, in a split below or
// a float in the middle of the screen, or in place of what the window of
// that title shows, keeping its cursor's line and the focus where they
// are. It reports whether it did (B186, B318).
func (e *Session) panel(owner api.Module, p api.Panel) bool {
	if i := slices.IndexFunc(e.windows(), func(w *window) bool { return w.buf.title == p.Title }); i >= 0 {
		b := e.windows()[i].buf
		if err := e.refill(b, p.Text, styled(p.Spans)); err != nil {
			e.message = err.Error()
			return false
		}
		b.foot, b.footSpans = p.Foot, styled(p.FootSpans)
		return true
	}
	if p.Update {
		return false
	}
	// A panel that opens while a finder shows opens beside the window the
	// finder came from, and the finder keeps the keys.
	if e.finder != nil {
		in := e.win
		e.win = in.from
		defer func() { e.win = in }()
	}
	e.scratch(p.Title, p.Text, e.placement(owner, p.Where, p.Lock, "below"), !p.Unnumbered)
	e.win.locked = p.Lock
	b := e.win.buf
	b.panelKind = p.Kind
	b.keys = e.panelKeys(b, p.Keys)
	b.foot, b.footSpans = p.Foot, styled(p.FootSpans)
	e.style(b, styled(p.Spans))
	e.setCursor(min(max(p.Cursor, 0), b.text.Snapshot().Len()))
	if b.ft = p.Filetype; b.ft == "" {
		return true
	}
	if said := e.syntaxFor(b); said != "" {
		e.message = said
	}
	return true
}

// panelAt moves the focus to the window of the panel titled title, with
// line at its top and the cursor on it (B334).
func (e *Session) panelAt(title string, line int) {
	if e.finder != nil {
		return
	}
	i := slices.IndexFunc(e.windows(), func(w *window) bool { return w.buf.title == title })
	if i < 0 {
		return
	}
	e.win = e.windows()[i]
	t := e.win.buf.text.Snapshot()
	at := t.LineStart(min(line, t.Lines()-1))
	e.setCursor(at)
	e.win.buf.text.MoveMark(e.win.top, at)
}

// panelKeys are a panel's own keys, under those config.toml sets for its
// kind, or nil for a panel with none (B291).
func (e *Session) panelKeys(b *buffer, keys map[string]string) *vim.Keymaps {
	if len(keys) == 0 {
		return nil
	}
	km := &vim.Keymaps{}
	for from, to := range keys {
		km.Map(vim.Normal, from, to)
	}
	if l := e.locals[b.kind()]; l != nil {
		l.Each(vim.Normal, func(from, to string) { km.Map(vim.Normal, from, to) })
	}
	return km
}

// localKeys are b's own keys when it is a panel with some, or else those
// of its kind.
func (e *Session) localKeys(b *buffer) *vim.Keymaps {
	if b.keys != nil {
		return b.keys
	}
	return e.locals[b.kind()]
}

// scratch shows text in a new read-only window titled title, placed where
// says.
func (e *Session) scratch(title, text, where string, numbered bool) {
	b, _, err := e.openBuffer(e.newID(numbered), "")
	if err != nil {
		e.message = err.Error()
		return
	}
	if err := b.text.Apply(kernel.Transaction{Edits: []kernel.Edit{{Text: text}}}); err != nil {
		e.message = err.Error()
		return
	}
	b.saved = b.text.Head()
	b.title, b.file.readonly, b.shown = title, true, true
	e.bufs = append(e.bufs, b)
	e.openIn(b, where)
}

// panelStyles names the decorations that style a panel's text.
type panelStyles struct{ b *buffer }

// style puts spans on b, a panel, in place of the styles it had (B276).
func (e *Session) style(b *buffer, spans []wire.Span) {
	for _, d := range e.decos[panelStyles{b}] {
		d.remove()
	}
	delete(e.decos, panelStyles{b})
	var ds []decoration
	for _, s := range spans {
		if s.Start < s.End {
			ds = append(ds, decoration{buf: b, start: b.text.SetMark(s.Start, kernel.Left), end: b.text.SetMark(s.End, kernel.Right), style: s.Name})
		}
	}
	if len(ds) > 0 {
		e.decos[panelStyles{b}] = ds
	}
}

// stateList is b's states as a module reads them (B328).
func (b *buffer) stateList() []api.State {
	head := b.text.Head()
	index := map[kernel.NodeID]int{{}: 0}
	out := []api.State{{Current: head == (kernel.NodeID{}), Label: "the text before any change"}}
	for _, n := range b.text.Nodes() {
		parent, ok := index[n.Parent]
		if !ok {
			parent = -1
		}
		index[n.ID] = len(out)
		out = append(out, api.State{
			Time: n.Time, Label: n.Label, Parent: parent, Current: n.ID == head,
			Saved: slices.Contains(b.saves, n.ID), Unsaved: n.ID == b.unsaved && b.unsaved != (kernel.NodeID{}),
		})
	}
	return out
}

// stateText is the text of b's state i (B328).
func (b *buffer) stateText(i int) (string, bool) {
	ids := states(b)
	if i < 0 || i >= len(ids) {
		return "", false
	}
	t, ok := b.text.At(ids[i])
	if !ok {
		return "", false
	}
	return t.Slice(0, t.Len()), true
}

// trace follows a range of b's text back through its states (B636).
func (b *buffer) trace(start, end int, lines bool) ([]api.Part, bool) {
	if start < 0 || end < start || end > b.text.Snapshot().Len() {
		return nil, true
	}
	parts, whole := b.text.Trace(start, end, lines)
	return b.parts(parts), whole
}

// parts are b's parts as a module reads them.
func (b *buffer) parts(parts []kernel.Part) []api.Part {
	at := map[kernel.NodeID]int{}
	for i, id := range states(b) {
		at[id] = i
	}
	out := make([]api.Part, len(parts))
	for i, p := range parts {
		state, ok := at[p.ID]
		if !ok {
			// The state the open undo group makes.
			state = len(at)
		}
		out[i] = api.Part{State: state, Start: p.Start, End: p.End, Text: p.Text}
	}
	return out
}

// travel moves b's text as tr asks: to a state, or with New making a
// state's text the newest state, on top of the newest (B31, B328).
func (e *Session) travel(b *buffer, tr api.Travel) {
	ids := states(b)
	if tr.To < 0 || tr.To >= len(ids) {
		e.message = fmt.Sprintf("no such state: %d", tr.To)
		return
	}
	if !tr.New {
		e.scrub(b, ids[tr.To])
		// Going to the change a session left unsaved recovers it (B34).
		if ids[tr.To] == b.unsaved {
			b.unsaved = kernel.NodeID{}
		}
		return
	}
	if err := e.mayEdit(); err != nil {
		e.message = err.Error()
		return
	}
	edits, what := kernelEditsOf(tr.Edits), fmt.Sprintf("part of state %d", tr.To)
	if len(edits) == 0 {
		e.scrub(b, ids[len(ids)-1])
		target, _ := b.text.At(ids[tr.To])
		now := b.text.Snapshot()
		edits, what = lineEdits(now.Slice(0, now.Len()), target.Slice(0, target.Len())), fmt.Sprintf("state %d", tr.To)
		if len(edits) == 0 {
			e.message = fmt.Sprintf("the text is already state %d", tr.To)
			return
		}
	}
	t := kernel.Transaction{
		Base: b.text.Snapshot().Version(), Origin: e.origin, Label: "restore " + strconv.Itoa(tr.To), Time: e.now(),
		Edits: edits,
	}
	if err := b.text.Apply(t); err != nil {
		e.message = err.Error()
		return
	}
	b.head = b.text.Head()
	b.pushChange(edits[0].Start)
	e.message = fmt.Sprintf("restored %s as a new state", what)
}
