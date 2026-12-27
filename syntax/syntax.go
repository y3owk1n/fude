// Package syntax parses buffers with tree-sitter off the editor loop and
// finds the highlight captures of the text on screen.
package syntax

import (
	"cmp"
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"iter"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	ts "github.com/tree-sitter/go-tree-sitter"
)

// language is a grammar and its queries.
type language struct {
	lang                            *ts.Language
	highlights, objects, injections string
	folds                           string // where the grammar folds, as @fold captures (B591)
	comment                         string // %s stands for the commented text
}

// Comment returns how filetype comments a line, such as "// %s", or false
// when fude knows no comment syntax for it.
func Comment(filetype string) (string, bool) {
	g := registry[filetype]
	return g.comment, g.comment != ""
}

// Object is a text object a grammar gives: the capture it selects, or ""
// for one that selects syntax nodes, and what it selects.
type Object struct {
	Capture, Help string
}

// Objects are the text objects a grammar gives, by their keys. aa also
// takes a comma.
var Objects = map[string]Object{
	"af": {"function.outer", "a function"}, "if": {"function.inner", "the body of a function"},
	"ac": {"class.outer", "a class"}, "ic": {"class.inner", "the body of a class"},
	"aa": {"parameter.inner", "an argument and its comma"}, "ia": {"parameter.inner", "an argument"},
	"an": {"", "the syntax node that holds the selection, or its parent"},
	"in": {"", "the child of the node an came from, or the first child"},
	"]n": {"", "the next syntax node beside the selection"},
	"[n": {"", "the syntax node before the selection"},
}

// chunk is the most text a parse reads at once.
const chunk = 1 << 10

// Text is the text of a buffer as syntax reads it. Lines count from 0.
// core's Snapshot satisfies it as is.
type Text interface {
	Len() int
	Slice(start, end int) string
	Lines() int
	LineStart(line int) int
	LineOf(pos int) int
}

// appendSlice appends t's bytes in [start, end) to dst and returns it,
// without garbage when t has AppendSlice.
func appendSlice(dst []byte, t Text, start, end int) []byte {
	if a, ok := t.(interface {
		AppendSlice(dst []byte, start, end int) []byte
	}); ok {
		return a.AppendSlice(dst, start, end)
	}
	return append(dst, t.Slice(start, end)...)
}

// Edit replaces the bytes from Start to End with Text.
type Edit struct {
	Start, End int
	Text       string
}

// Span is the range a highlight capture covers, named as the query names it,
// such as keyword or function.builtin.
type Span struct {
	Start, End int
	Name       string
}

// Buffer is one buffer's syntax. It parses the buffer on its own goroutine.
// Its methods run on the editor loop, and its results come back through the
// loop's queue.
type Buffer struct {
	queue  chan<- func()
	parsed func()

	// The editor loop's side.
	seq int      // changes heard
	log []change // changes since the text the worker last read
	// The worker's last results. Changed moves them through each change, so
	// no read replays the changes.
	spans   []Span   // in paint order, later spans drawing over earlier ones
	regions []Region // of other languages, inner ones after the regions holding them
	tree    *ts.Tree // a clone of the worker's tree
	lang    *ts.Language
	objects *ts.Query
	cursor  *ts.QueryCursor
	closed  bool
	held    int // how many of Nodes' lookups read objects and are not yet freed, under mu
	asked   request
	missing func(filetype string, err error) // told once of each injected language that did not load
	trace   func(text string, took time.Duration)
	wanted  map[string]bool
	// climb is where an last climbed to and the nodes it climbed from, so in
	// can go back down. It lasts until the text changes.
	climb struct {
		seq  int
		at   span
		from []span
	}

	// Shared with the worker.
	mu    sync.Mutex
	req   request
	edits []pending // heard since the worker last took them
	wake  chan struct{}
	quit  chan struct{}
}

// change is the edits of one change. tree is the same edits, last first,
// for a tree, and none when the change makes more than many, as a tree is
// then parsed again whole.
type change struct {
	seq   int
	edits []Edit
	tree  []ts.InputEdit
}

// many is how many edits a change makes before a tree is parsed again
// whole, which is faster than moving it through each.
const many = 1000

// pending is an edit the worker has yet to make to its tree, from the
// change numbered seq, or with whole the tree to drop.
type pending struct {
	seq   int
	tree  ts.InputEdit
	whole bool
}

// request asks for the spans of the parts of text that views show, each
// with a margin, by view.
type request struct {
	text   Text
	seq    int
	ranges map[any]span
}

// New returns the syntax of a buffer of filetype, which sends its results to
// queue, or false when fude has no grammar for it. parsed runs on the loop
// after each new parse lands, and missing once for each language the buffer
// injects that has no grammar fude could build, or with why it failed to
// load. trace hears each parse and highlight and how long it took, on the
// buffer's goroutine. A query in dir/<filetype>/ replaces the shipped one of
// the same name.
func New(filetype, dir string, queue chan<- func(), parsed func(), missing func(filetype string, err error), trace func(text string, took time.Duration)) (*Buffer, bool, error) {
	l, ok, err := lookup(filetype)
	if !ok || err != nil {
		return nil, false, err
	}
	q, err := query(l.lang, dir, filetype, "highlights", l.highlights)
	if err != nil {
		return nil, false, err
	}
	objects, err := query(l.lang, dir, filetype, "textobjects", l.objects)
	if err != nil {
		q.Close()
		return nil, false, err
	}
	inj, err := query(l.lang, dir, filetype, "injections", l.injections)
	if err != nil {
		q.Close()
		objects.Close()
		return nil, false, err
	}
	p := ts.NewParser()
	if err := p.SetLanguage(l.lang); err != nil {
		p.Close()
		q.Close()
		objects.Close()
		inj.Close()
		return nil, false, fmt.Errorf("grammar for %s: %w", filetype, err)
	}
	h := &Buffer{
		queue: queue, parsed: parsed, missing: missing, trace: trace, wanted: map[string]bool{}, lang: l.lang, objects: objects, cursor: ts.NewQueryCursor(),
		wake: make(chan struct{}, 1), quit: make(chan struct{}),
	}
	go h.run(filetype, p, q, inj, newInjector(dir))
	return h, true, nil
}

// Folds returns the folds query of filetype's grammar, from dir when the
// file is there, or false when it has none (B591).
func Folds(filetype, dir string) (string, bool, error) {
	l, ok, err := lookup(filetype)
	if !ok || err != nil {
		return "", false, err
	}
	src := l.folds
	if dir != "" {
		b, err := os.ReadFile(filepath.Join(dir, filetype, "folds.scm"))
		switch {
		case err == nil:
			src = string(b)
		case !errors.Is(err, fs.ErrNotExist):
			return "", false, fmt.Errorf("read query: %w", err)
		}
	}
	return src, src != "", nil
}

// query compiles the query name of filetype from dir when the file is
// there, and from shipped otherwise.
func query(lang *ts.Language, dir, filetype, name, shipped string) (*ts.Query, error) {
	path, src := filepath.Join(filetype, name+".scm"), shipped
	if dir != "" {
		p := filepath.Join(dir, path)
		b, err := os.ReadFile(p)
		switch {
		case err == nil:
			path, src = p, string(b)
		case !errors.Is(err, fs.ErrNotExist):
			return nil, fmt.Errorf("read query: %w", err)
		}
	}
	// A grammar's repo may write its highlights and injections for another
	// editor, and those only add colour, so a pattern of theirs fude cannot
	// evaluate is left out (B46, B166). Any other query refuses it.
	settings, strict := []string{"priority"}, true
	switch name {
	case "injections":
		settings, strict = injectionSettings, false
	case "highlights":
		strict = false
	}
	q, err := compileQuery(lang, src, settings, strict)
	if err != nil {
		return nil, fmt.Errorf("%s %w", path, err)
	}
	return q, nil
}

// compileQuery compiles the query src, which may make the settings named.
// A predicate fude does not evaluate, which is any outside the eq?, match?
// and any-of? families, fails the query when strict, and else leaves its
// pattern out. Its errors name the line in src.
func compileQuery(lang *ts.Language, src string, settings []string, strict bool) (*ts.Query, error) {
	q, qerr := ts.NewQuery(lang, plainLuaMatches(src))
	if qerr != nil {
		return nil, fmt.Errorf("line %d: %s", qerr.Row+1, qerr.Message)
	}
	for i := range q.PatternCount() {
		unknown := unknownPredicate(q, i, settings)
		switch {
		case unknown == "":
		case strict:
			line := strings.Count(src[:q.StartByteForPattern(i)], "\n") + 1
			q.Close()
			return nil, fmt.Errorf("line %d: fude does not evaluate #%s", line, unknown)
		default:
			q.DisablePattern(i)
		}
	}
	return q, nil
}

// unknownPredicate names the first predicate of pattern i that fude does not
// evaluate, a setting outside settings among them, or is "".
func unknownPredicate(q *ts.Query, i uint, settings []string) string {
	switch {
	case len(q.GeneralPredicates(i)) > 0:
		return q.GeneralPredicates(i)[0].Operator
	// A #set! "priority" orders highlights in other editors, and means
	// nothing to fude.
	case slices.ContainsFunc(q.PropertySettings(i), func(p ts.QueryProperty) bool { return !slices.Contains(settings, p.Key) }):
		return "set!"
	// fude keeps no locals, so #is-not? local always holds (D28).
	case slices.ContainsFunc(q.PropertyPredicates(i), func(p ts.PropertyPredicate) bool { return p.Positive || p.Property.Key != "local" }):
		if q.PropertyPredicates(i)[0].Positive {
			return "is?"
		}
		return "is-not?"
	}
	return ""
}

// plainLuaMatches rewrites each #lua-match? in src whose pattern means the
// same as a regular expression to #match? (D28).
func plainLuaMatches(src string) string {
	return luaMatch.ReplaceAllStringFunc(src, func(m string) string {
		if pat := luaMatch.FindStringSubmatch(m)[2]; plainLua(pat) {
			return strings.Replace(m, "#lua-match?", "#match?", 1)
		}
		return m
	})
}

// luaMatch finds a #lua-match? predicate, with its capture and pattern.
var luaMatch = regexp.MustCompile(`#lua-match\? +(@[\w.]+) +"((?:[^"\\]|\\.)*)"`)

// plainLua reports whether the Lua pattern pat means the same as a regular
// expression: it has no % item, and no - outside a set, which in Lua repeats
// lazily (D28).
func plainLua(pat string) bool {
	set := false
	for _, c := range pat {
		switch {
		case c == '%':
			return false
		case c == '[':
			set = true
		case c == ']':
			set = false
		case c == '-' && !set:
			return false
		}
	}
	return true
}

// Close stops the buffer's goroutine, which frees its tree-sitter state, and
// frees the editor loop's.
func (h *Buffer) Close() {
	close(h.quit)
	h.mu.Lock()
	h.closed = true
	if h.held == 0 {
		h.objects.Close()
	}
	h.mu.Unlock()
	h.cursor.Close()
	if h.tree != nil {
		h.tree.Close()
	}
}

// Changed takes a change to the text, with the text from before it.
func (h *Buffer) Changed(before Text, edits []Edit) {
	h.seq++
	c := change{seq: h.seq, edits: edits}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(edits) > many {
		h.edits = append(h.edits, pending{seq: h.seq, whole: true})
	}
	// Last first, so each edit's positions hold when it is made.
	for i := len(edits) - 1; i >= 0 && len(edits) <= many; i-- {
		e := edits[i]
		start := point(before, e.Start)
		in := ts.InputEdit{
			StartByte: uint(e.Start), OldEndByte: uint(e.End), NewEndByte: uint(e.Start + len(e.Text)),
			StartPosition: start, OldEndPosition: point(before, e.End), NewEndPosition: after(start, e.Text),
		}
		c.tree = append(c.tree, in)
		h.edits = append(h.edits, pending{seq: h.seq, tree: in})
	}
	h.log = append(h.log, c)
	h.tree = c.move(h.spans, h.regions, h.tree)
}

// move moves spans, regions and tree through c and returns the tree. When
// c makes more than many edits it frees the tree off the loop and returns
// nil. tree may be nil.
func (c change) move(spans []Span, regions []Region, tree *ts.Tree) *ts.Tree {
	grew := make([]int, len(c.edits)+1)
	for i, e := range c.edits {
		grew[i+1] = grew[i] + len(e.Text) - (e.End - e.Start)
	}
	for i, s := range spans {
		spans[i].Start, spans[i].End = through(c.edits, grew, s.Start, true), through(c.edits, grew, s.End, false)
	}
	for i, r := range regions {
		regions[i].Start, regions[i].End = through(c.edits, grew, r.Start, true), through(c.edits, grew, r.End, false)
	}
	if tree != nil && len(c.edits) > many {
		go tree.Close()
		return nil
	}
	if tree != nil {
		for i := range c.tree {
			tree.Edit(&c.tree[i])
		}
	}
	return tree
}

// Show returns the spans that colour [from, to) of t, the text now, which
// view shows. When t has changed, or the range has moved past view's last
// request, it asks the worker for new spans. The request holds view's range
// and those of the other views that showed t since. Until the spans come,
// it returns the old ones moved through the edits made since. It appends
// them to out.
func (h *Buffer) Show(out []Span, t Text, view any, from, to int) []Span {
	a := &h.asked
	if a.text == nil || a.seq != h.seq {
		*a = request{t, h.seq, map[any]span{}}
	}
	if r, ok := a.ranges[view]; !ok || from < r.start || to > r.end {
		n := to - from
		a.ranges[view] = span{max(from-n, 0), min(to+n, t.Len())}
		h.mu.Lock()
		h.req = request{t, a.seq, maps.Clone(a.ranges)}
		h.mu.Unlock()
		select {
		case h.wake <- struct{}{}:
		default:
		}
	}
	for _, s := range h.spans {
		if s.Start < s.End && s.End > from && s.Start < to {
			out = append(out, s)
		}
	}
	return out
}

// Keep drops the ranges of the views not in views, which no longer show
// the text, so the worker stops highlighting a closed window's part of it.
func (h *Buffer) Keep(views []any) {
	for v := range h.asked.ranges {
		if !slices.Contains(views, v) {
			delete(h.asked.ranges, v)
		}
	}
}

// Refresh makes the next Show ask for spans again, as for a grammar of an
// injected language that came since the last (B166).
func (h *Buffer) Refresh() { h.asked = request{} }

// LanguageAt returns the filetype of the injected region at pos in the text
// now, the innermost when they nest, or "" outside them (B44, B166).
func (h *Buffer) LanguageAt(pos int) string { return LanguageIn(h.Regions(), pos) }

// Regions returns where text of other languages sits in the text now, inner
// regions after the regions holding them. The copy is safe on any goroutine.
func (h *Buffer) Regions() []Region { return slices.Clone(h.regions) }

// LanguageIn returns the filetype of the innermost of regions that holds
// pos, or "" for none.
func LanguageIn(regions []Region, pos int) string {
	lang := ""
	for _, r := range regions {
		if r.Start <= pos && pos < r.End {
			lang = r.Lang
		}
	}
	return lang
}

// take keeps the spans, regions and tree found for the text after change
// seq, and tells of the injected languages with no grammar.
func (h *Buffer) take(seq int, spans []Span, regions []Region, missing []problem, tree *ts.Tree) {
	if h.closed {
		tree.Close()
		return
	}
	for _, p := range missing {
		if !h.wanted[p.filetype] && h.missing != nil {
			h.wanted[p.filetype] = true
			h.missing(p.filetype, p.err)
		}
	}
	// Freeing the old tree of a large file takes up to half a millisecond,
	// and only this held it, so it frees off the loop.
	if h.tree != nil {
		go h.tree.Close()
	}
	i := 0
	for i < len(h.log) && h.log[i].seq <= seq {
		i++
	}
	h.log = h.log[i:]
	for _, c := range h.log {
		tree = c.move(spans, regions, tree)
	}
	h.spans, h.regions, h.tree = spans, regions, tree
	h.parsed()
}

// run parses the filetype's text and highlights each newest request until
// Close, with the regions of other languages that inj marks.
func (h *Buffer) run(filetype string, p *ts.Parser, q, inj *ts.Query, in *injector) {
	// The goroutine keeps its thread until it returns. The thread's lower
	// priority then never passes to another goroutine, and Go ends the thread
	// with the goroutine.
	runtime.LockOSThread()
	if err := background(); err != nil {
		h.trace(fmt.Sprintf("parse thread kept its priority: %v", err), 0)
	}
	defer p.Close()
	defer q.Close()
	defer inj.Close()
	defer in.close()
	c := ts.NewQueryCursor()
	defer c.Close()
	var tree *ts.Tree
	defer func() {
		if tree != nil {
			tree.Close()
		}
	}()
	var text []byte
	parsed := -1
	var took time.Duration // how long the last parse after edits took
	// next takes the newest request, and the edits up to its text and no
	// further, so the tree stays that text. It returns how many edits it took.
	next := func() (request, int) {
		h.mu.Lock()
		r := h.req
		n := 0
		for n < len(h.edits) && h.edits[n].seq <= r.seq {
			n++
		}
		edits := slices.Clone(h.edits[:n])
		h.edits = slices.Delete(h.edits, 0, n)
		h.mu.Unlock()
		for i := range edits {
			switch {
			case tree != nil && edits[i].whole:
				tree.Close()
				tree = nil
			case tree != nil:
				tree.Edit(&edits[i].tree)
			}
		}
		return r, n
	}
	for {
		select {
		case <-h.quit:
			return
		case <-h.wake:
		}
		r, edits := next()
		if tree != nil && r.seq != parsed {
			// While edits keep coming, as from a paste of keys or a macro, wait
			// until none has come for as long as the last parse took. A stream of
			// edits then parses once, not after every frame. A request with no
			// new edit, such as a scroll's, does not restart the wait.
			quiet := time.NewTimer(took)
		wait:
			for {
				select {
				case <-h.quit:
					return
				case <-h.wake:
					var n int
					if r, n = next(); n > 0 {
						edits += n
						quiet.Reset(took)
					}
				case <-quiet.C:
					break wait
				}
			}
		}
		if r.seq != parsed || tree == nil {
			// The worker copies the text once a parse. Moving its copy through
			// each edit would move up to the file's size an edit.
			text = appendSlice(text[:0], r.text, 0, r.text.Len())
			// A parse runs to the end even when a newer request comes, since a
			// stopped parse would start over. Only Close stops one. Reset does
			// not clear a parser stopped as it balances its tree, so its next
			// parse resumes the freed tree and aborts.
			stop := func(ts.ParseState) bool {
				select {
				case <-h.quit:
					return true
				default:
					return false
				}
			}
			// The binding copies each chunk the callback returns, and a reparse
			// reads a little at many places, so chunks stay small.
			at := time.Now()
			parse := p.ParseWithOptions(func(i int, _ ts.Point) []byte { return text[i:min(i+chunk, len(text))] }, tree,
				&ts.ParseOptions{ProgressCallback: stop})
			if parse == nil {
				return
			}
			// Only a parse after edits sets the wait, as the first reads the
			// whole text and takes far longer.
			if tree != nil {
				tree.Close()
				took = time.Since(at)
			}
			tree, parsed = parse, r.seq
			h.trace(fmt.Sprintf("parsed %s, %d bytes after %d edits", filetype, len(text), edits), time.Since(at))
		}
		at := time.Now()
		var spans []Span
		var regions []Region
		ranges := merge(r.ranges)
		for _, rg := range ranges {
			spans = highlight(spans, c, q, tree, text, rg.start, rg.end)
			inner, rs := in.spans(inj, tree, text, rg.start, rg.end, injectionLevels)
			spans, regions = append(spans, inner...), append(regions, rs...)
		}
		h.trace(fmt.Sprintf("highlighted %d ranges of %s, %d spans", len(ranges), filetype, len(spans)), time.Since(at))
		missing := in.missing
		in.missing = nil
		clone := tree.Clone()
		select {
		case h.queue <- func() { h.take(r.seq, spans, regions, missing, clone) }:
		case <-h.quit:
			clone.Close()
			return
		}
	}
}

// Object returns the range of t, the text now, that the text object name
// selects from [start, end), the selection or the character under the
// cursor. It queries the last parse, moved through the edits made since. It
// is false before the first parse, or when there is no such object. name is
// a key of Objects.
func (h *Buffer) Object(t Text, name string, start, end int) (int, int, bool) {
	if h.tree == nil {
		return 0, 0, false
	}
	if Objects[name].Capture == "" {
		return h.node(h.tree.RootNode(), name, span{start, end})
	}
	want, _ := h.objects.CaptureIndexForName(Objects[name].Capture)
	// A selection of more than one character that is just what a capture
	// selects takes the next larger one, so a count or a second af grows it.
	grow := utf8.RuneCountInString(t.Slice(start, end)) > 1
	h.cursor.SetByteRange(uint(start), uint(max(end, start+1)))
	var best span
	size := -1 // of the capture best came from, or -1 for none
	matches := h.cursor.Matches(h.objects, h.tree.RootNode(), nil)
	for m := matches.Next(); m != nil; m = matches.Next() {
		// A capture that repeats in one match, such as a struct's fields,
		// selects from the first to the last.
		s, e, n := -1, 0, (*ts.Node)(nil)
		for _, c := range m.Captures {
			if c.Index != uint32(want) {
				continue
			}
			if s < 0 {
				s, n = int(c.Node.StartByte()), &c.Node
			}
			e = int(c.Node.EndByte())
		}
		if s < 0 || s > start || end > e || start >= e || size >= 0 && e-s >= size {
			continue
		}
		r := trim(t, span{s, e})
		if name == "aa" {
			r.start, r.end = withComma(n, r.start, r.end)
		}
		if grow && r == (span{start, end}) {
			continue
		}
		best, size = r, e-s
	}
	return best.start, best.end, size >= 0
}

// Select returns the range of every node a capture of the query src names
// within [start, end) of t, the text now. It queries the last parse, moved
// through the edits made since.
func (h *Buffer) Select(t Text, src string, start, end int) ([][2]int, error) {
	if h.tree == nil {
		return nil, errors.New("the file is not parsed yet")
	}
	q, err := compileQuery(h.lang, src, []string{"priority"}, true)
	if err != nil {
		return nil, fmt.Errorf("query %w", err)
	}
	defer q.Close()
	if len(q.CaptureNames()) == 0 {
		return nil, errors.New("the query captures nothing")
	}
	c := ts.NewQueryCursor()
	defer c.Close()
	var out [][2]int
	for hit := range captures(c, q, h.tree, []byte(t.Slice(0, t.Len())), start, end) {
		if s, e := int(hit.Node.StartByte()), int(hit.Node.EndByte()); start <= s && e <= end {
			out = append(out, [2]int{s, e})
		}
	}
	return out, nil
}

// Nodes returns two lookups and the func that frees them, over the last
// parse moved through the edits made since. at finds the named node that
// holds pos, or its up'th named parent (B189). context finds where each
// function and class that holds pos starts, the outermost first, as the
// grammar's text objects say (B217). They read a copy of the tree, so one
// other goroutine may use them until they are freed.
func (h *Buffer) Nodes() (at func(pos, up int) (kind string, start, end int, ok bool), context func(pos int) []int, free func()) {
	if h.tree == nil {
		return func(int, int) (string, int, int, bool) { return "", 0, 0, false }, func(int) []int { return nil }, func() {}
	}
	tree := h.tree.Clone()
	h.mu.Lock()
	h.held++
	h.mu.Unlock()
	fn, okFn := h.objects.CaptureIndexForName("function.outer")
	class, okClass := h.objects.CaptureIndexForName("class.outer")
	context = func(pos int) []int {
		c := ts.NewQueryCursor()
		defer c.Close()
		c.SetByteRange(uint(pos), uint(pos+1))
		var starts []int
		matches := c.Matches(h.objects, tree.RootNode(), nil)
		for m := matches.Next(); m != nil; m = matches.Next() {
			for _, cp := range m.Captures {
				if !(okFn && cp.Index == uint32(fn) || okClass && cp.Index == uint32(class)) {
					continue
				}
				if s, e := int(cp.Node.StartByte()), int(cp.Node.EndByte()); s <= pos && pos < e {
					starts = append(starts, s)
				}
			}
		}
		slices.Sort(starts)
		return slices.Compact(starts)
	}
	free = func() {
		tree.Close()
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.held--; h.held == 0 && h.closed {
			h.objects.Close()
		}
	}
	at = func(pos, up int) (string, int, int, bool) {
		n := tree.RootNode().NamedDescendantForByteRange(uint(pos), uint(pos))
		for ; n != nil && up > 0; up-- {
			for n = n.Parent(); n != nil && !n.IsNamed(); n = n.Parent() {
			}
		}
		if n == nil {
			return "", 0, 0, false
		}
		return n.Kind(), int(n.StartByte()), int(n.EndByte()), true
	}
	return at, context, free
}

// span is a range of bytes.
type span struct{ start, end int }

// merge returns ranges in order, with those that overlap made one.
func merge(ranges map[any]span) []span {
	out := slices.SortedFunc(maps.Values(ranges), func(a, b span) int { return a.start - b.start })
	n := 0
	for _, s := range out {
		if n > 0 && s.start <= out[n-1].end {
			out[n-1].end = max(out[n-1].end, s.end)
			continue
		}
		out[n] = s
		n++
	}
	return out[:n]
}

// trim drops the blanks and newline a grammar may end a node with.
func trim(t Text, s span) span {
	for s.end > s.start && strings.Contains(" \t\n", t.Slice(s.end-1, s.end)) {
		s.end--
	}
	return s
}

// node runs an, in, ]n or [n on sel. an
// selects the node that holds sel, or its parent when sel is that node. in
// goes back to the child an came from, or to the first child. ]n and [n
// select the next and previous node beside it.
func (h *Buffer) node(root *ts.Node, name string, sel span) (int, int, bool) {
	of := func(n *ts.Node) span { return span{int(n.StartByte()), int(n.EndByte())} }
	n := root.NamedDescendantForByteRange(uint(sel.start), uint(sel.end))
	if n == nil {
		return 0, 0, false
	}
	// up climbs past parents with n's range, and down past such children.
	up := func(n *ts.Node) *ts.Node {
		for p := n.Parent(); p != nil && of(p) == of(n); p = n.Parent() {
			n = p
		}
		return n
	}
	down := func(n *ts.Node) *ts.Node {
		for {
			var same *ts.Node
			for i := uint(0); i < n.NamedChildCount() && same == nil; i++ {
				if c := n.NamedChild(i); of(c) == of(n) {
					same = c
				}
			}
			if same == nil {
				return n
			}
			n = same
		}
	}
	var to span
	switch name {
	case "an":
		if of(n) != sel {
			to = of(n)
			break
		}
		n = up(n)
		p := n.Parent()
		if p == nil {
			return 0, 0, false
		}
		if h.climb.seq != h.seq || h.climb.at != of(n) {
			h.climb.from = nil
		}
		h.climb.from = append(h.climb.from, of(n))
		h.climb.seq, h.climb.at = h.seq, of(p)
		to = of(p)
	case "in":
		n = down(n)
		switch {
		case of(n) != sel:
			to = of(n)
			if c := inside(n, sel, of); c != nil {
				to = of(c)
			}
		case h.climb.seq == h.seq && h.climb.at == sel && len(h.climb.from) > 0:
			last := len(h.climb.from) - 1
			to, h.climb.from = h.climb.from[last], h.climb.from[:last]
			h.climb.at = to
		default:
			h.climb.from = nil
			to = of(n)
			for i := uint(0); i < n.NamedChildCount(); i++ {
				if c := of(n.NamedChild(i)); c.start < c.end {
					to = c
					break
				}
			}
		}
	case "]n", "[n":
		n = up(n)
		p := n.Parent()
		if p == nil {
			return 0, 0, false
		}
		i, count, step := 0, int(p.NamedChildCount()), 1
		if name == "[n" {
			step = -1
		}
		for i < count && p.NamedChild(uint(i)).Id() != n.Id() {
			i++
		}
		for {
			if i += step; i < 0 || i >= count {
				return 0, 0, false
			}
			if to = of(p.NamedChild(uint(i))); to.start < to.end {
				break
			}
		}
	}
	return to.start, to.end, true
}

// inside returns the first node under n that lies within sel, or nil.
func inside(n *ts.Node, sel span, of func(*ts.Node) span) *ts.Node {
	for i := uint(0); i < n.NamedChildCount(); i++ {
		c := n.NamedChild(i)
		r := of(c)
		switch {
		case r.start == r.end:
		case sel.start <= r.start && r.end <= sel.end:
			return c
		case r.start < sel.end && sel.start < r.end:
			if d := inside(c, sel, of); d != nil {
				return d
			}
		}
	}
	return nil
}

// withComma widens a parameter to the comma and blanks after it, or when it
// is last, to the end of the one before it.
func withComma(n *ts.Node, start, end int) (int, int) {
	if next := n.NextSibling(); next != nil && next.Kind() == "," {
		if after := next.NextNamedSibling(); after != nil {
			return start, int(after.StartByte())
		}
		return start, int(next.EndByte())
	}
	if prev := n.PrevSibling(); prev != nil && prev.Kind() == "," {
		if before := prev.PrevNamedSibling(); before != nil {
			return int(before.EndByte()), end
		}
		return int(prev.StartByte()), end
	}
	return start, end
}

// Highlight returns the highlight captures of text in filetype's language,
// in paint order, or none when fude has no grammar for it. It parses on the
// caller's goroutine, so text should be short, such as code in a hover. A
// query in dir/<filetype>/ replaces the shipped one, as for buffers.
func Highlight(filetype, dir, text string) ([]Span, error) {
	l, ok, err := lookup(filetype)
	if !ok || err != nil {
		return nil, err
	}
	q, err := query(l.lang, dir, filetype, "highlights", l.highlights)
	if err != nil {
		return nil, err
	}
	defer q.Close()
	p := ts.NewParser()
	defer p.Close()
	if err := p.SetLanguage(l.lang); err != nil {
		return nil, fmt.Errorf("grammar for %s: %w", filetype, err)
	}
	inj, err := query(l.lang, dir, filetype, "injections", l.injections)
	if err != nil {
		return nil, err
	}
	defer inj.Close()
	tree := p.Parse([]byte(text), nil)
	defer tree.Close()
	c := ts.NewQueryCursor()
	defer c.Close()
	in := newInjector(dir)
	defer in.close()
	spans := highlight(nil, c, q, tree, []byte(text), 0, len(text))
	inner, _ := in.spans(inj, tree, []byte(text), 0, len(text), injectionLevels)
	return append(spans, inner...), nil
}

// Query parses text as filetype and returns what queries capture. queries
// has one query for each language, by filetype. The query of filetype runs
// on the text's tree, and that of an injected region's language on the
// region's tree, as for markdown's inline text. The captures come in order
// of their starts, the longer first. There are none when fude has no
// grammar for filetype (B297).
func Query(filetype, dir, text string, queries map[string]string) ([]Span, error) {
	l, ok, err := lookup(filetype)
	if !ok || err != nil {
		return nil, err
	}
	compiled := map[string]*ts.Query{}
	defer func() {
		for _, q := range compiled {
			q.Close()
		}
	}()
	compile := func(lang *ts.Language, ft string) (*ts.Query, error) {
		src, ok := queries[ft]
		if !ok {
			return nil, nil
		}
		q, err := compileQuery(lang, src, []string{"priority"}, true)
		if err != nil {
			return nil, fmt.Errorf("query for %s: %w", ft, err)
		}
		compiled[ft] = q
		return q, nil
	}
	p := ts.NewParser()
	defer p.Close()
	if err := p.SetLanguage(l.lang); err != nil {
		return nil, fmt.Errorf("grammar for %s: %w", filetype, err)
	}
	inj, err := query(l.lang, dir, filetype, "injections", l.injections)
	if err != nil {
		return nil, err
	}
	defer inj.Close()
	src := []byte(text)
	tree := p.Parse(src, nil)
	defer tree.Close()
	in := newInjector(dir)
	defer in.close()
	var out []Span
	run := func(q *ts.Query, t *ts.Tree) {
		out = highlight(out, in.cursor, q, t, src, 0, len(src))
	}
	q, err := compile(l.lang, filetype)
	if err != nil {
		return nil, err
	}
	if q != nil {
		run(q, tree)
	}
	in.each(inj, tree, src, 0, len(src), injectionLevels, func(r region, il *injected, t *ts.Tree) {
		q, ok := compiled[r.lang]
		if !ok && err == nil {
			q, err = compile(il.lang, r.lang)
		}
		if q != nil {
			run(q, t)
		}
	})
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(out, func(a, b Span) int { return cmp.Or(cmp.Compare(a.Start, b.Start), cmp.Compare(b.End, a.End)) })
	return out, nil
}

// captures yields the captures of q in tree within [from, to), each with
// its pattern's index, through the cursor c. It walks matches, since the
// binding's capture iterator leaks a C allocation on every capture.
func captures(c *ts.QueryCursor, q *ts.Query, tree *ts.Tree, text []byte, from, to int) iter.Seq2[ts.QueryCapture, uint] {
	return func(yield func(ts.QueryCapture, uint) bool) {
		c.SetByteRange(uint(from), uint(to))
		ms := c.Matches(q, tree.RootNode(), text)
		for m := ms.Next(); m != nil; m = ms.Next() {
			for _, hit := range m.Captures {
				if int(hit.Node.EndByte()) <= from || int(hit.Node.StartByte()) >= to {
					continue
				}
				if !yield(hit, m.PatternIndex) {
					return
				}
			}
		}
	}
}

// highlight appends to out the captures in [from, to) in paint order, as
// tree-sitter's own highlighter picks them. A capture on a node inside
// another paints after it, and of the captures on one node only the last
// pattern's is kept.
func highlight(out []Span, c *ts.QueryCursor, q *ts.Query, tree *ts.Tree, text []byte, from, to int) []Span {
	type capture struct {
		Span
		pattern uint
	}
	names := q.CaptureNames()
	var cs []capture
	for hit, pattern := range captures(c, q, tree, text, from, to) {
		name := names[hit.Index]
		// Other editors' spell and conceal captures, and the _ ones a
		// predicate reads, colour nothing, so they never hide one that does.
		if strings.HasPrefix(name, "_") || name == "spell" || name == "nospell" || name == "conceal" {
			continue
		}
		cs = append(cs, capture{Span{int(hit.Node.StartByte()), int(hit.Node.EndByte()), name}, pattern})
	}
	slices.SortStableFunc(cs, func(a, b capture) int {
		return cmp.Or(cmp.Compare(a.Start, b.Start), cmp.Compare(b.End, a.End), cmp.Compare(a.pattern, b.pattern))
	})
	out = slices.Grow(out, len(cs))
	for i, c := range cs {
		// Of the captures on one node, only the last pattern's counts.
		if i+1 < len(cs) && cs[i+1].Start == c.Start && cs[i+1].End == c.End {
			continue
		}
		out = append(out, c.Span)
	}
	return out
}

// point returns pos as a tree-sitter row and byte column in t.
func point(t Text, pos int) ts.Point {
	row := t.LineOf(pos)
	return ts.Point{Row: uint(row), Column: uint(pos - t.LineStart(row))}
}

// after returns where text ends when it is inserted at start.
func after(start ts.Point, text string) ts.Point {
	if i := strings.LastIndexByte(text, '\n'); i >= 0 {
		return ts.Point{Row: start.Row + uint(strings.Count(text, "\n")), Column: uint(len(text) - i - 1)}
	}
	return ts.Point{Row: start.Row, Column: start.Column + uint(len(text))}
}

// through moves pos through a change's sorted edits, which grew the text
// by grew[i] before the i-th. Text inserted at pos goes before it when
// right is set. It looks only at the edits about pos, and moves it by how
// much the edits before them grew the text.
func through(edits []Edit, grew []int, pos int, right bool) int {
	k, _ := slices.BinarySearchFunc(edits, pos+1, func(e Edit, p int) int { return cmp.Compare(e.Start, p) })
	for i := k - 1; i >= 0; i-- {
		e := edits[i]
		switch {
		case pos > e.End:
			return pos + grew[i+1]
		case pos == e.End && (e.Start < e.End || right):
			pos += len(e.Text) - (e.End - e.Start)
		case pos > e.Start:
			pos = e.Start
		}
	}
	return pos
}
