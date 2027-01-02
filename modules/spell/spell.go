// Package spell underlines the words its word list lacks, and goes to,
// fixes and adds them (B259, B260, B634).
package spell

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/y3owk1n/fude/api"
	"github.com/y3owk1n/fude/internal/trace"
)

// prose are the filetypes spell checks whole, but for their code and links
// (B259). A file of no filetype is prose.
var prose = map[string]bool{"": true, "markdown": true, "text": true, "gitcommit": true}

// endings are what a word may end in past a word of the list, as plurals and
// contractions, which lists such as macOS's leave out (B259).
var endings = []struct{ cut, add string }{
	{"'s", ""},
	{"s", ""},
	{"es", ""},
	{"ies", "y"},
	{"n't", ""},
	{"'t", ""},
	{"'re", ""},
	{"'ll", ""},
	{"'ve", ""},
	{"'d", ""},
	{"'m", ""},
}

// rows is more lines than a window shows. Spell underlines that many from
// the top of the window.
const rows = 200

// read is the id of the job that reads the word list.
const read = 1

// What spell registers, by the ids its calls run them by.
const (
	next uint32 = iota + 1
	prev
	suggest
	good
	undoGood
)

// Module is spell.
type Module struct {
	mu    sync.Mutex
	own   string           // the file of the user's own words
	known map[string]bool  // the words of the list and the user's, nil until read
	list  string           // the word list read, being read, or failed to be
	tops  map[string]int   // by buffer, where the window's text starts, as last heard
	shown map[string][]int // by buffer, the ids of the words underlined
	ids   int
	asked question // the word z= asked about
	picks uint32
}

// question is a word z= lists others for, where it was and what it listed.
type question struct {
	id         uint32
	start, end int
	word       string
	items      []string
}

// New returns spell, which reads its word list once spell is on. own is
// the file of the user's own words, which zg adds to.
func New(own string) *Module {
	return &Module{own: own, tops: map[string]int{}, shown: map[string][]int{}}
}

func (m *Module) Name() string { return "spell" }

func (m *Module) Subscribed() []string {
	return []string{"buffer.opened", "window.moved", "buffer.changed", "buffer.closed", "option.set", "config.reloaded"}
}

func (m *Module) Registered() []api.Registration {
	return []api.Registration{
		{Kind: api.Plug, Name: "next", Keys: "]s", Help: "goes to the next misspelled word, n words on with a count", ID: next},
		{Kind: api.Plug, Name: "prev", Keys: "[s", Help: "goes to the misspelled word before, n words back with a count", ID: prev},
		{Kind: api.Plug, Name: "suggest", Keys: "z=", Help: "lists words for the one under the cursor, and the one chosen replaces it, or the nth at once with a count", ID: suggest},
		{Kind: api.Plug, Name: "good", Keys: "zg", Help: "adds the word under the cursor to your words", ID: good},
		{Kind: api.Plug, Name: "undo_good", Keys: "zug", Help: "takes the word under the cursor out of your words", ID: undoGood},
		{Kind: api.Option, Name: "enabled", Default: "false", Window: true, Help: "underlines words the word list lacks, in prose and in comments and strings"},
		{Kind: api.Option, Name: "words", Default: systemWords(), Help: "the word list spell checks against, one word a line"},
	}
}

// Init starts reading the word list when spell is on, and its callback
// underlines what the window shows.
func (m *Module) Init(_ context.Context, s api.Scope) (api.Result, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if on, _ := s.Option("spell.enabled"); on != "true" {
		return api.Result{}, nil
	}
	return m.read(s), nil
}

// Call runs ]s, [s, z=, zg or zug at the cursor.
func (m *Module) Call(_ context.Context, id uint32, s api.Scope, args ...int) (api.Result, error) {
	if !m.mu.TryLock() {
		return api.Result{}, fmt.Errorf("spell %w", api.ErrBusy)
	}
	defer m.mu.Unlock()
	if on, _ := s.Option("spell.enabled"); on != "true" {
		return api.Result{Error: "spell is off, and :set spell.enabled true turns it on"}, nil
	}
	if m.known == nil {
		res := m.read(s)
		res.Message = "spell is reading its word list"
		return res, nil
	}
	switch id {
	case next, prev:
		return m.step(s, args[0], max(args[1], 1), id == prev), nil
	case suggest:
		return m.suggest(s, args[0], args[1]), nil
	case undoGood:
		return m.remove(s, args[0]), nil
	}
	return m.add(s, args[0]), nil
}

// Event underlines the typos the window shows when it moves or the text
// changes.
func (m *Module) Event(_ context.Context, name string, s api.Scope) (api.Result, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	buf := s.About["buffer"]
	switch event, detail, _ := strings.Cut(name, " "); {
	case event == "buffer.closed":
		delete(m.tops, buf)
		delete(m.shown, buf)
		return api.Result{}, nil
	case event == "option.set" && detail != "spell.enabled" && detail != "spell.words":
		return api.Result{}, nil
	}
	if on, _ := s.Option("spell.enabled"); on != "true" {
		return m.clear(buf), nil
	}
	// still is a window.moved that did not scroll, which underlines nothing new.
	still := false
	if event, detail, _ := strings.Cut(name, " "); event == "window.moved" {
		_, top, _ := strings.Cut(detail, " ")
		at, _ := strconv.Atoi(top)
		still = at == m.tops[buf] && m.shown[buf] != nil
		m.tops[buf] = at
	}
	switch path, _ := s.Option("spell.words"); {
	case m.known == nil || path != m.list:
		return m.read(s), nil
	case still:
		return api.Result{}, nil
	}
	return m.underline(s), nil
}

// Callback takes the word list once it is read, or the word z= chose.
func (m *Module) Callback(_ context.Context, id uint32, s api.Scope) (api.Result, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case id == read && s.About["error"] != "":
		// A list that fails to read says so once, and spell then finds
		// nothing.
		return api.Result{Error: s.About["error"]}, nil
	case id == read:
		return m.underline(s), nil
	case id != m.asked.id || s.About["ok"] != "true":
		return api.Result{}, nil
	}
	q := m.asked
	i, _ := strconv.Atoi(s.About["picked"])
	if q.end > s.Text.Len() || s.Text.Slice(q.start, q.end) != q.word || i < 0 || i >= len(q.items) {
		return api.Result{Error: "the text changed, so " + q.word + " stays"}, nil
	}
	return api.Result{Edits: []api.Edit{{Start: q.start, End: q.end, Text: q.items[i]}}}, nil
}

// Work reads the word list, the only job spell asks for.
func (m *Module) Work(_ context.Context, j api.Job) (string, error) {
	known, err := words(j.Argv[1], m.own)
	if err != nil {
		return "", err
	}
	m.mu.Lock()
	m.known = known
	m.mu.Unlock()
	return "", nil
}

func (m *Module) Close(context.Context) error { return nil }

// read starts reading the word list spell.words names, once for each
// list it names, so :set spell.words reads the new one (B39).
func (m *Module) read(s api.Scope) api.Result {
	path, _ := s.Option("spell.words")
	if path == m.list {
		return api.Result{}
	}
	m.list = path
	return api.Result{Jobs: []api.Job{{ID: read, Argv: []string{"read", path}}}}
}

// clear takes the underlines off buffer buf.
func (m *Module) clear(buf string) api.Result {
	res := api.Result{Undecorate: m.shown[buf]}
	delete(m.shown, buf)
	return res
}

// underline underlines the typos in the lines of the window, from its top.
func (m *Module) underline(s api.Scope) api.Result {
	buf := s.About["buffer"]
	res := m.clear(buf)
	m.shown[buf] = []int{}
	for _, r := range s.Ahead(m.tops[buf], rows) {
		for _, w := range typos(s, r[0], r[1], m.known) {
			if w[0] == r[0] && s.Cut(r[0]) || w[1] == r[1] && s.Cut(r[1]) {
				continue
			}
			m.ids++
			res.Decorate = append(res.Decorate, api.Decoration{ID: m.ids, Start: w[0], End: w[1], Style: "spell.bad"})
			m.shown[buf] = append(m.shown[buf], m.ids)
		}
	}
	return res
}

// step goes to the nth typo after the cursor, or with back before it,
// wrapping at the ends of the text (B260).
func (m *Module) step(s api.Scope, cursor, n int, back bool) api.Result {
	found := typos(s, 0, s.Text.Len(), m.known)
	if len(found) == 0 {
		return api.Result{Error: "no misspelled words"}
	}
	// before is how many start before the cursor, and upTo how many start at
	// it too.
	before, _ := slices.BinarySearchFunc(found, cursor, func(w [2]int, c int) int { return w[0] - c })
	upTo, _ := slices.BinarySearchFunc(found, cursor+1, func(w [2]int, c int) int { return w[0] - c })
	i := upTo + n - 1
	if back {
		i = before - n
	}
	return api.Result{Jump: &api.Jump{Pos: found[(i%len(found)+len(found))%len(found)][0]}}
}

// suggest lists the words of the list closest to the one under the cursor,
// and the one chosen takes its place, as z= does (B260). The nth takes it
// at once, unless n is 0 (B634).
func (m *Module) suggest(s api.Scope, cursor, n int) api.Result {
	start, end, ok := wordAt(s.Text, cursor)
	if !ok {
		return api.Result{Error: "no word under the cursor"}
	}
	word := s.Text.Slice(start, end)
	lower := strings.ToLower(word)
	type near struct {
		word string
		d    int
	}
	var nears []near
	for w := range m.known {
		if d := distance(lower, strings.ToLower(w), 2); d <= 2 && w != word {
			nears = append(nears, near{w, d})
		}
	}
	slices.SortFunc(nears, func(a, b near) int { return cmp.Or(a.d-b.d, strings.Compare(a.word, b.word)) })
	var items []string
	for _, n := range nears[:min(len(nears), 9)] {
		w := n.word
		// A word that starts with a capital keeps it.
		if r, _ := utf8.DecodeRuneInString(word); unicode.IsUpper(r) {
			w = strings.ToUpper(w[:1]) + w[1:]
		}
		if !slices.Contains(items, w) {
			items = append(items, w)
		}
	}
	if len(items) == 0 {
		return api.Result{Error: "no words close to " + word}
	}
	if n > len(items) {
		return api.Result{Error: fmt.Sprintf("z= has only %d words for %s", len(items), word)}
	}
	if n > 0 {
		return api.Result{Edits: []api.Edit{{Start: start, End: end, Text: items[n-1]}}}
	}
	m.picks++
	m.asked = question{read + m.picks, start, end, word, items}
	return api.Result{Pick: &api.Pick{ID: m.asked.id, Prompt: "spelling of " + word, Items: items}}
}

// add adds the word under the cursor to the user's own words, so spell no
// longer finds it, as zg does (B260).
func (m *Module) add(s api.Scope, cursor int) api.Result {
	start, end, ok := wordAt(s.Text, cursor)
	if !ok {
		return api.Result{Error: "no word under the cursor"}
	}
	word, path := s.Text.Slice(start, end), m.own
	at := time.Now()
	err := os.MkdirAll(filepath.Dir(path), 0o755)
	var f *os.File
	if err == nil {
		f, err = os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	}
	if err == nil {
		_, err = fmt.Fprintln(f, word)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
	}
	trace.Since("file", fmt.Sprintf("added %q to %q", word, path), at, err)
	if err != nil {
		return api.Result{Error: fmt.Sprintf("add %s to your words: %v", word, err)}
	}
	m.known[word] = true
	res := m.underline(s)
	res.Message = "added " + word + " to " + path
	return res
}

// remove takes the word under the cursor out of the user's own words, and
// reads the words again, as the word list may have it too (B634).
func (m *Module) remove(s api.Scope, cursor int) api.Result {
	start, end, ok := wordAt(s.Text, cursor)
	if !ok {
		return api.Result{Error: "no word under the cursor"}
	}
	word := s.Text.Slice(start, end)
	text, err := os.ReadFile(m.own)
	if err != nil && !os.IsNotExist(err) {
		return api.Result{Error: fmt.Sprintf("read your words: %v", err)}
	}
	lines := strings.SplitAfter(string(text), "\n")
	kept := slices.DeleteFunc(slices.Clone(lines), func(l string) bool { return strings.TrimSpace(l) == word })
	if len(kept) == len(lines) {
		return api.Result{Error: word + " is not one of your words"}
	}
	at := time.Now()
	err = os.WriteFile(m.own, []byte(strings.Join(kept, "")), 0o644)
	trace.Since("file", fmt.Sprintf("took %q out of %q", word, m.own), at, err)
	if err != nil {
		return api.Result{Error: fmt.Sprintf("take %s out of your words: %v", word, err)}
	}
	m.list = ""
	res := m.read(s)
	res.Message = "took " + word + " out of " + m.own
	return res
}

// typos returns, as [start, end), the words of s's text in [from, to) that
// known lacks. In prose it checks all but the code and links the
// highlights mark, and elsewhere only the comments and strings (B259).
func typos(s api.Scope, from, to int, known map[string]bool) [][2]int {
	var hl []api.Span
	if s.Spans != nil {
		hl = s.Spans(from, to)
	}
	covered := func(a, b int, names ...string) bool {
		return slices.ContainsFunc(hl, func(sp api.Span) bool {
			return sp.Start <= a && sp.End >= b && slices.ContainsFunc(names, func(n string) bool { return strings.HasPrefix(sp.Name, n) })
		})
	}
	text := s.Text.Slice(from, to)
	var out [][2]int
	for _, w := range find(text) {
		a, b := from+w[0], from+w[1]
		checked := covered(a, b, "comment", "string")
		if prose[s.About["filetype"]] {
			checked = !covered(a, b, "markup.raw", "markup.link.url")
		}
		if checked && !knows(known, text[w[0]:w[1]]) {
			out = append(out, [2]int{a, b})
		}
	}
	return out
}

// knows says whether known has word, as it is or in lower case, or without
// one of its endings.
func knows(known map[string]bool, word string) bool {
	for _, w := range []string{word, strings.ToLower(word)} {
		if known[w] {
			return true
		}
		for _, end := range endings {
			if base, ok := strings.CutSuffix(w, end.cut); ok && base != "" && known[base+end.add] {
				return true
			}
		}
	}
	return false
}

// find returns where the words of s that spell checks are, as [start, end)
// in s: runs of letters with apostrophes inside them. A word with a capital
// after its first letter, or a digit or one of _ . / @ \ beside it, is a
// name or a path, and is not checked, nor is one letter alone.
func find(s string) [][2]int {
	var out [][2]int
	name := func(r rune) bool { return unicode.IsDigit(r) || strings.ContainsRune("_./@\\", r) }
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		if !unicode.IsLetter(r) {
			i += n
			continue
		}
		start, capital := i, false
		for i < len(s) {
			r, n := utf8.DecodeRuneInString(s[i:])
			if r == '\'' && i+n < len(s) {
				if next, _ := utf8.DecodeRuneInString(s[i+n:]); unicode.IsLetter(next) {
					i += n
					continue
				}
			}
			if !unicode.IsLetter(r) {
				break
			}
			capital = capital || i > start && unicode.IsUpper(r)
			i += n
		}
		before, _ := utf8.DecodeLastRuneInString(s[:start])
		after, _ := utf8.DecodeRuneInString(s[i:])
		if !capital && utf8.RuneCountInString(s[start:i]) > 1 && !name(before) && !name(after) {
			out = append(out, [2]int{start, i})
		}
	}
	return out
}

// wordAt returns where the word at pos of t is, as find finds words, or
// false when pos is in none.
func wordAt(t api.Text, pos int) (int, int, bool) {
	n := t.LineOf(pos)
	start, end := t.LineStart(n), t.Len()
	if n+1 < t.Lines() {
		end = t.LineStart(n+1) - 1
	}
	for _, w := range find(t.Slice(start, end)) {
		if start+w[0] <= pos && pos < start+w[1] {
			return start + w[0], start + w[1], true
		}
	}
	return 0, 0, false
}

// distance returns how many rune insertions, deletions and changes turn a
// into b, or most+1 once that is past most.
func distance(a, b string, most int) int {
	ra, rb := []rune(a), []rune(b)
	if d := len(ra) - len(rb); d > most || -d > most {
		return most + 1
	}
	prev := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur := make([]int, len(rb)+1)
		cur[0] = i
		low := cur[0]
		for j := 1; j <= len(rb); j++ {
			change := 1
			if ra[i-1] == rb[j-1] {
				change = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+change)
			low = min(low, cur[j])
		}
		if low > most {
			return most + 1
		}
		prev = cur
	}
	return prev[len(rb)]
}

// words reads the words of the list at path and of the user's own file
// own, one a line. A missing own file has no words.
func words(path, own string) (map[string]bool, error) {
	known := map[string]bool{}
	load := func(path string) error {
		at := time.Now()
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		lines, n := bufio.NewScanner(f), 0
		for lines.Scan() {
			if w := strings.TrimSpace(lines.Text()); w != "" {
				known[w] = true
				n++
			}
		}
		trace.Since("file", fmt.Sprintf("read %q, %d words", path, n), at, lines.Err())
		return lines.Err()
	}
	if path == "" {
		return nil, errors.New("spell has no word list, so spell_words should name one")
	}
	if err := load(path); err != nil {
		return nil, fmt.Errorf("spell has no word list, so spell_words should name one: %w", err)
	}
	if err := load(own); err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("read your words: %w", err)
	}
	return known, nil
}

// systemWords is the word list the system has, of which Windows has none.
func systemWords() string {
	if runtime.GOOS == "windows" {
		return ""
	}
	return "/usr/share/dict/words"
}
