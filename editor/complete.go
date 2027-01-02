package editor

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/y3owk1n/fude/api"
	"github.com/y3owk1n/fude/core/kernel"
	"github.com/y3owk1n/fude/frontend/wire"
	"github.com/y3owk1n/fude/internal/fuzzy"
	"github.com/y3owk1n/fude/protocol/lsp"
	"github.com/y3owk1n/fude/vim"
)

// completion is what completes in insert mode: the menu showing, whether
// <C-x> began a completion key, and the menu waiting for items.
type completion struct {
	menu    *menu
	ctrlX   bool
	waiting *waiting // the menu waiting for items that come later (B336)
}

// waiting is a menu that shows once the servers and the Completers whose
// items come in a callback have answered (B336).
type waiting struct {
	keys    string
	t       kernel.Snapshot
	start   int
	sources []string
	items   map[string][]item
	later   map[api.Module]string // the sources yet to answer, by their module
	servers bool                  // the servers have yet to answer
	only    bool                  // the menu shows only the items of the source yet to answer
}

// completer is what a module registered as a source of completion (B336).
type completer struct {
	p    api.Module
	id   uint32
	keys string
}

// completionOrder is the sources completion_sources names, in its order,
// or every source while it is unset or empty (B206, B336).
func (e *Session) completionOrder() []string {
	if len(e.cfg.Sources) > 0 {
		return e.cfg.Sources
	}
	return e.knownSources()
}

// knownSources are lsp and the sources modules registered: lsp, snippet,
// path and buffer first, then the others by name.
func (e *Session) knownSources() []string {
	known := []string{"lsp"}
	for _, name := range []string{"snippet", "path", "buffer"} {
		if _, ok := e.completionSources[name]; ok {
			known = append(known, name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(e.completionSources)) {
		if !slices.Contains(known, name) {
			known = append(known, name)
		}
	}
	return known
}

// checkSources returns an error naming the first of names that is no source.
func (e *Session) checkSources(names []string) error {
	known := e.knownSources()
	if bad := slices.IndexFunc(names, func(s string) bool { return !slices.Contains(known, s) }); bad >= 0 {
		return fmt.Errorf("completion_sources takes %s, not %q", strings.Join(known, ","), names[bad])
	}
	return nil
}

// menu is the completions shown while typing, which <C-n> and <C-p> step
// through, each replacing the word before the cursor (B64).
type menu struct {
	items  []string          // what each puts in the text
	labels []string          // what the menu shows of each
	docs   []string          // each one's detail and documentation, as markdown
	stops  [][]lsp.Stop      // each one's snippet stops, nil for plain text
	raws   []json.RawMessage // each as its server sent it, to resolve
	from   []*server         // the server each came from, nil for the other sources
	asked  map[int]bool      // the items resolve was asked for
	on     *buffer           // the buffer it completes in
	t      kernel.Snapshot   // the text the items are for
	kept   bool              // it closed with the item in the text, whose other edits are to come
	shown  []wire.Item       // each as a frontend lays its row out (B560)
	start  kernel.MarkID
	typed  string // the word it replaced, the menu's last stop
	sel    int    // the item in the text, or len(items) for typed
}

// key handles a key while completing in insert mode, and reports whether
// it took it. <C-x> and a key after it ask for completions, and so do
// <C-n> and <C-p> with no menu. While the menu shows, <C-n>, <C-p>, <C-y>
// and <C-e> work it. Any other key keeps the item and goes on to type.
func (c *completion) key(e *Session, k vim.Key) bool {
	if e.vim.Mode() != vim.Insert {
		c.ctrlX = false
		if c.menu != nil {
			e.closeMenu()
		}
		return false
	}
	if k == "<C-s>" && len(e.win.buf.servers) > 0 {
		if f := e.floatAt(aboveCursor); f != nil {
			e.closeFloat(f)
		} else {
			e.signature(false)
		}
		return true
	}
	if c.ctrlX {
		c.ctrlX = false
		switch k {
		case "<C-o>", "<C-n>", "<C-p>", "<C-l>", "<C-f>":
			e.complete("<C-x>" + string(k))
			return true
		}
	}
	if k == "<C-x>" {
		c.ctrlX = true
		return true
	}
	m := c.menu
	if m == nil {
		if k == "<C-n>" || k == "<C-p>" {
			e.complete(string(k))
			return true
		}
		return false
	}
	switch k {
	case "<C-n>":
		e.choose((m.sel + 1) % (len(m.items) + 1))
	case "<C-p>":
		e.choose((m.sel + len(m.items)) % (len(m.items) + 1))
	case "<C-e>":
		e.choose(len(m.items))
		e.closeMenu()
	case "<C-y>":
		e.closeMenu()
	default:
		// <Tab> on a snippet starts it, at its first stop.
		return e.closeMenu() && k == "\t"
	}
	return true
}

// complete lists completions for the word before the cursor as one menu,
// from the sources completion_sources names, in its order, each text
// once: the current buffer's servers, the entries of the directory a path
// before the cursor names, snippets and the words of the open buffers.
// keys are what asked, which the sources hear, none for autocomplete.
// <C-n>, <C-p> and <C-x> with <C-n>, <C-p> or <C-l> ask the buffer
// source alone, and <C-x><C-f> the path source (B64, B206, B440).
func (e *Session) complete(keys string) {
	sources := e.completionOrder()
	switch keys {
	case "<C-n>", "<C-p>", "<C-x><C-n>", "<C-x><C-p>", "<C-x><C-l>":
		sources = []string{"buffer"}
	case "<C-x><C-f>":
		sources = []string{"path"}
	}
	b := e.win.buf
	t, c := b.text.Snapshot(), e.Cursor()
	start := c
	for start > 0 && isWord(t.Slice(start-1, start)[0]) {
		start--
	}
	e.completion.waiting = nil
	w := &waiting{keys: keys, t: t, start: start, sources: sources, items: map[string][]item{}, later: map[api.Module]string{}}
	for _, name := range sources {
		cp, ok := e.completionSources[name]
		if !ok {
			continue
		}
		scope := e.scope(cp.p, b, t)
		scope.About["keys"] = keys
		_, res, err := e.run(cp.p, cp.id, scope, c)
		got := res.Completion
		switch {
		case err != nil || got == nil:
		case got.Only && got.Later:
			e.completion.waiting = &waiting{keys: keys, sources: []string{name}, items: map[string][]item{}, later: map[api.Module]string{cp.p: name}, only: true}
			return
		case got.Only:
			e.offer(keys, t, got.Start, []string{name}, map[string][]item{name: items(got.Items)})
			return
		case got.Later:
			w.later[cp.p] = name
		default:
			w.items[name] = items(got.Items)
		}
	}
	e.completion.waiting = w
	if !slices.Contains(sources, "lsp") || len(b.servers) == 0 {
		e.fill(w)
		return
	}
	uri := lsp.URI(b.file.path)
	w.servers = ask(b.servers, "textDocument/completion", func(s *server, enc string) any {
		return map[string]any{"textDocument": map[string]any{"uri": uri}, "position": lsp.Point(t, c, enc), "context": trigger(s, t, c, keys)}
	}, func(rs []reply) {
		ft := e.filetype(b)
		for _, r := range rs {
			// The answer is a list, or a list inside an object.
			var got []json.RawMessage
			if json.Unmarshal(r.res, &got) != nil {
				var list struct {
					Items []json.RawMessage `json:"items"`
				}
				json.Unmarshal(r.res, &list)
				got = list.Items
			}
			for _, raw := range got {
				it := readItem(raw, ft)
				it.raw, it.from, it.start = raw, r.s, start
				if it.at != nil {
					if at := lsp.Offset(t, it.at.Start, r.s.client.Encoding()); at <= c {
						it.start = at
					}
				}
				w.items["lsp"] = append(w.items["lsp"], it)
			}
		}
		w.items["lsp"] = ranked(w.items["lsp"], t, c)
		w.servers = false
		e.fill(w)
	})
	e.fill(w)
}

// trigger tells s what asked for the completion at c of t, a character s
// names or else keys or a word being typed.
func trigger(s *server, t kernel.Snapshot, c int, keys string) map[string]any {
	if p, ok := completionOptions(s); ok && keys == "" && c > 0 {
		if ch := t.Slice(c-1, c); slices.Contains(p.TriggerCharacters, ch) {
			return map[string]any{"triggerKind": 2, "triggerCharacter": ch}
		}
	}
	return map[string]any{"triggerKind": 1}
}

// ranked returns the items whose letters the text each replaces before c of
// t has in order, those that start with it first, in the order their
// servers give (B624).
func ranked(in []item, t kernel.Snapshot, c int) []item {
	starts := map[bool][]item{}
	for _, it := range in {
		typed, by := fuzzy.Lower(t.Slice(it.start, c)), it.filter
		if typed == "" || fuzzy.Positions(typed, by) != nil {
			does := strings.HasPrefix(fuzzy.Lower(by), typed)
			starts[does] = append(starts[does], it)
		}
	}
	for _, its := range starts {
		slices.SortStableFunc(its, func(a, b item) int {
			return strings.Compare(cmp.Or(a.sort, a.label), cmp.Or(b.sort, b.label))
		})
	}
	return append(starts[true], starts[false]...)
}

// fill shows w's menu once every source has answered, unless a newer
// completion replaced w.
func (e *Session) fill(w *waiting) {
	if e.completion.waiting != w || w.servers || len(w.later) > 0 {
		return
	}
	e.completion.waiting = nil
	e.offer(w.keys, w.t, w.start, w.sources, w.items)
}

// offer shows the menu of items, by source, that replace the text from
// start to the cursor in t, or a server's from its own start, in the order
// of sources and without a second item of the same text, unless servers
// say how the two differ. An answer about text since changed is dropped.
// It puts the first item in the text, or the one a server picks, or the
// last for keys that search back. For autocomplete, with no keys, it only
// shows them, and says nothing when there are none.
func (e *Session) offer(keys string, t kernel.Snapshot, start int, sources []string, items map[string][]item) {
	b, cur := e.win.buf, e.Cursor()
	if e.vim.Mode() != vim.Insert || b.text.Snapshot().Version() != t.Version() || cur < start {
		return
	}
	first, from := 0, start
	for _, it := range items["lsp"] {
		start = min(start, it.start)
	}
	m := &menu{asked: map[int]bool{}, on: b, t: t, typed: t.Slice(start, cur)}
	seen := map[string]bool{}
	indent, unit := e.snippetIndent(b, t, start)
	vars := e.snippetVars(b, start)
	for _, source := range sources {
		for _, it := range items[source] {
			var stops []lsp.Stop
			if it.snippet {
				it.text, stops = lsp.ExpandSnippet(it.text, indent, unit, vars)
			}
			if source != "lsp" {
				it.start = from
			}
			// The items all replace the text from start, so one that starts
			// later begins with what is between.
			before := t.Slice(start, it.start)
			it.text = before + it.text
			for i := range stops {
				stops[i].Start, stops[i].End = stops[i].Start+len(before), stops[i].End+len(before)
			}
			same := it.text
			if it.note != "" {
				same += "\n" + it.label + it.note
			}
			if seen[same] || it.text == m.typed && !it.edits {
				continue
			}
			seen[it.text], seen[same] = true, true
			if it.picked && first == 0 {
				first = len(m.items)
			}
			// A longer note, such as a generic function's type, would take a
			// second row.
			note := it.note
			if r := []rune(note); len(r) > noteWidth {
				note = string(r[:noteWidth-1]) + "…"
			}
			label, shown := it.label, wire.Item{Label: it.label, Detail: note, Kind: it.kind}
			switch {
			case source != "lsp":
				label += "  [" + source + "]"
				shown.Detail, shown.Kind = source, cmp.Or(it.kind, source)
			case note != "":
				label += "  " + note
			}
			m.items, m.labels, m.docs, m.shown = append(m.items, it.text), append(m.labels, label), append(m.docs, it.doc), append(m.shown, shown)
			m.raws, m.from, m.stops = append(m.raws, it.raw), append(m.from, it.from), append(m.stops, stops)
		}
	}
	if len(m.items) == 0 {
		if keys != "" {
			e.message = "no completions"
		}
		return
	}
	if e.completion.menu != nil {
		e.closeMenu()
	}
	m.start, m.sel = b.text.SetMark(start, kernel.Left), len(m.items)
	e.completion.menu = m
	switch keys {
	case "":
		e.showMenu()
	case "<C-p>", "<C-x><C-p>", "<C-x><C-l>":
		e.choose(len(m.items) - 1)
	default:
		e.choose(first)
	}
}

// items are a Completer's items as the menu takes them (B336).
func items(in []api.CompletionItem) []item {
	out := make([]item, len(in))
	for i, it := range in {
		out[i] = item{label: it.Label, text: it.Text, doc: it.Doc, snippet: it.Snippet}
	}
	return out
}

// choose puts item i of the menu in the text, or the typed word for the
// menu's last stop, and shows the menu with it selected.
func (e *Session) choose(i int) {
	m := e.completion.menu
	b := e.win.buf
	start := b.text.Mark(m.start)
	old := m.typed
	if m.sel < len(m.items) {
		old = m.items[m.sel]
	}
	text := m.typed
	if i < len(m.items) {
		text = m.items[i]
	}
	// The cursor is after old, and the multicursors after the same (B393).
	e.setCursor(start + len(old))
	if err := e.vim.Complete(len(old), text); err != nil {
		e.message = err.Error()
		return
	}
	m.sel = i
	e.showMenu()
}

// item is what fude uses of a completion item, and for a server's, the
// item as it came and the server, to resolve it.
type item struct {
	label, text, doc string
	kind             string // what it is, as wire.Item names it
	snippet          bool   // text is a snippet's body (B207)

	// What only a server says (B624).
	note         string     // dim after the label, such as the module it is from
	filter, sort string     // what it matches by, and sorts by, its label when empty
	at           *lsp.Range // the text it replaces, nil for the word typed
	start        int        // where that text starts
	picked       bool       // the server would pick it
	edits        bool       // it makes edits elsewhere too
	raw          json.RawMessage
	from         *server
}

// noteWidth is the most characters of an item's note the menu shows.
const noteWidth = 40

// kinds name the kinds of completion item a server sends by number, as
// wire.Item names them.
var kinds = map[int]string{
	1: "text", 2: "method", 3: "function", 4: "function", 5: "field", 6: "variable", 7: "type",
	8: "type", 9: "module", 10: "field", 12: "constant", 13: "type", 14: "keyword", 15: "snippet",
	17: "file", 19: "folder", 21: "constant", 22: "type",
}

// readItem reads a completion item. Its doc is its detail as code of
// filetype, then its documentation.
func readItem(raw json.RawMessage, filetype string) item {
	var it struct {
		Label         string          `json:"label"`
		InsertText    string          `json:"insertText"`
		Detail        string          `json:"detail"`
		Format        int             `json:"insertTextFormat"`
		Kind          int             `json:"kind"`
		Documentation json.RawMessage `json:"documentation"`
		FilterText    string          `json:"filterText"`
		SortText      string          `json:"sortText"`
		Preselect     bool            `json:"preselect"`
		Tags          []int           `json:"tags"`
		Edits         []textEdit      `json:"additionalTextEdits"`
		LabelDetails  struct {
			Detail      string `json:"detail"`
			Description string `json:"description"`
		} `json:"labelDetails"`
		TextEdit struct {
			NewText string     `json:"newText"`
			Range   *lsp.Range `json:"range"`
			Insert  *lsp.Range `json:"insert"`
		} `json:"textEdit"`
	}
	json.Unmarshal(raw, &it)
	doc := markupText(it.Documentation)
	if it.Detail != "" {
		doc = "```" + filetype + "\n" + it.Detail + "\n```\n" + doc
	}
	note := it.LabelDetails.Description
	// Tag 1 is a deprecated name, the only tag there is.
	if slices.Contains(it.Tags, 1) {
		note = strings.TrimSpace(note + " deprecated")
	}
	return item{
		label: it.Label + it.LabelDetails.Detail, text: cmp.Or(it.TextEdit.NewText, it.InsertText, it.Label), doc: strings.TrimSpace(doc),
		// Format 2 is a snippet.
		snippet: it.Format == 2, kind: kinds[it.Kind], note: note, filter: cmp.Or(it.FilterText, it.Label), sort: it.SortText,
		at: cmp.Or(it.TextEdit.Insert, it.TextEdit.Range), picked: it.Preselect, edits: len(it.Edits) > 0,
	}
}

// showMenu shows the menu's labels at the cursor, the item in the text
// selected, with its documentation beside it (B68).
func (e *Session) showMenu() {
	m := e.completion.menu
	e.menu.doc, e.menu.docSpans = "", nil
	if i := m.sel; i < len(m.items) && m.docs[i] != "" {
		e.menu.doc, e.menu.docSpans = e.markdown(m.docs[i])
	} else if i < len(m.items) {
		e.resolve(m, i)
	}
	var spans []wire.Span
	var shown strings.Builder
	for j, l := range m.labels {
		if j == m.sel {
			spans = append(spans, wire.Span{Start: shown.Len(), End: shown.Len() + len(l), Name: "menu.selected"})
		}
		shown.WriteString(l + "\n")
	}
	e.menu.text, e.menu.spans = strings.TrimSuffix(shown.String(), "\n"), spans
	e.menu.items, e.menu.selected = m.shown, m.sel
	if m.sel == len(m.items) {
		e.menu.selected = -1
	}
}

// resolve asks the server once for what item i of m came without: its
// documentation, which shows if the item is still selected, and the edits it
// makes elsewhere, made if the item was kept.
func (e *Session) resolve(m *menu, i int) {
	s := m.from[i]
	if s == nil || m.asked[i] {
		return
	}
	m.asked[i] = true
	if p, ok := completionOptions(s); !ok || !p.ResolveProvider {
		return
	}
	ft := e.filetype(e.win.buf)
	s.client.Request("completionItem/resolve", func(string) any { return m.raws[i] }, func(res json.RawMessage) {
		if res == nil {
			return
		}
		m.raws[i] = res
		if m.kept && m.sel == i {
			e.editElsewhere(m)
		}
		if m.docs[i] = readItem(res, ft).doc; e.completion.menu == m && m.sel == i {
			e.showMenu()
		}
	})
}

// editElsewhere makes the edits the item kept from m makes away from the
// cursor, such as the import of what it names, and reports whether it has
// any. They are for the text when the servers were asked, so they move
// through what was typed since, and join the insert's undo step (B613).
func (e *Session) editElsewhere(m *menu) bool {
	s := m.from[m.sel]
	var it struct {
		Edits []textEdit `json:"additionalTextEdits"`
	}
	if s == nil || json.Unmarshal(m.raws[m.sel], &it) != nil || len(it.Edits) == 0 {
		return false
	}
	if e.win.buf != m.on {
		return true
	}
	var edits []vim.Edit
	for _, ed := range kernelEdits(m.t, it.Edits, s.client.Encoding()) {
		start, ok := m.on.text.Map(ed.Start, m.t.Version(), kernel.Left)
		end := start
		if ok && ed.End > ed.Start {
			end, ok = m.on.text.Map(ed.End, m.t.Version(), kernel.Left)
		}
		if !ok {
			e.message = "the text changed where " + m.labels[m.sel] + " makes an edit, so it made none there"
			return true
		}
		edits = append(edits, vim.Edit{Start: start, End: end, Text: ed.Text})
	}
	if err := (host{e}).Apply(edits, "completion"); err != nil {
		e.message = err.Error()
	}
	return true
}

// autocomplete asks for completions after k typed a word character, a
// character a Completer names in its keys, as / for paths, or one a server
// names as a trigger, while autocomplete is on (B67, B206, B336).
func (e *Session) autocomplete(k vim.Key) {
	if !e.cfg.Autocomplete || e.vim.Mode() != vim.Insert || utf8.RuneCountInString(string(k)) != 1 {
		return
	}
	server := slices.ContainsFunc(e.win.buf.servers, func(s *server) bool {
		p, ok := completionOptions(s)
		return ok && (isWord(k[0]) || slices.Contains(p.TriggerCharacters, string(k)))
	})
	local := false
	for _, name := range e.completionOrder() {
		if cp, ok := e.completionSources[name]; ok && (isWord(k[0]) || strings.Contains(cp.keys, string(k))) {
			local = true
		}
	}
	if server || local {
		e.complete("")
	}
}

// signatureHelp asks for the signature after k is typed in insert mode,
// when k is one of a server's trigger characters or a signature already
// shows. Out of insert mode, no signature shows (B203).
func (e *Session) signatureHelp(k vim.Key) {
	if e.vim.Mode() != vim.Insert {
		e.showSignature("", nil)
		return
	}
	if e.floatAt(aboveCursor) != nil || slices.ContainsFunc(e.win.buf.servers, func(s *server) bool {
		var p struct {
			TriggerCharacters   []string `json:"triggerCharacters"`
			RetriggerCharacters []string `json:"retriggerCharacters"`
		}
		json.Unmarshal(s.client.Capability("signatureHelpProvider"), &p)
		return slices.Contains(p.TriggerCharacters, string(k)) || slices.Contains(p.RetriggerCharacters, string(k))
	}) {
		e.signature(true)
	}
}

// completion is what a server says of its completion.
type completionOpts struct {
	TriggerCharacters []string `json:"triggerCharacters"`
	ResolveProvider   bool     `json:"resolveProvider"`
}

// completionOptions returns what s said of its completion, or false when it
// offers none.
func completionOptions(s *server) (completionOpts, bool) {
	var p completionOpts
	return p, json.Unmarshal(s.client.Capability("completionProvider"), &p) == nil
}

// closeMenu stops completing and keeps what is in the text. A snippet
// kept starts, and closeMenu reports that it did (B207).
func (e *Session) closeMenu() bool {
	m := e.completion.menu
	if m.sel < len(m.items) && !e.editElsewhere(m) {
		// The server may give them only once the item is resolved.
		m.kept = true
		e.resolve(m, m.sel)
	}
	start := e.win.buf.text.Mark(m.start)
	e.win.buf.text.DeleteMark(m.start)
	e.completion.menu, e.menu.text, e.menu.spans, e.menu.doc, e.menu.docSpans, e.menu.items = nil, "", nil, "", nil, nil
	if m.sel < len(m.items) && m.stops[m.sel] != nil {
		e.startSnippet(start, m.items[m.sel], m.stops[m.sel])
		return true
	}
	return false
}
