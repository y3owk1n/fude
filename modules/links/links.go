// Package links follows what is under the cursor: gx opens a link or a
// file with the system's opener, gf opens a file in fude and <C-w>f opens it
// in a split. In markdown, each takes a link's destination from anywhere on
// the link (B301).
package links

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/y3owk1n/fude/api"
	"github.com/y3owk1n/fude/internal/home"
	"github.com/y3owk1n/fude/internal/shell"
	splits "github.com/y3owk1n/fude/internal/split"
	"github.com/y3owk1n/fude/protocol/lsp"
)

// What links registers, by the ids its calls run them by.
const (
	open uint32 = iota + 1
	edit
	editSplit
)

// askLinks is the request for the file's links. Jobs have the ids below it.
const askLinks uint32 = 1 << 31

// linkQuery finds a markdown link and its destination, in the inline text.
var linkQuery = map[string]string{"markdown_inline": `
(inline_link (link_destination) @to) @link
(image (link_destination) @to) @link
(uri_autolink) @link`}

// Module is links. It keeps what each job it ran opens, for its message.
type Module struct {
	mu     sync.Mutex
	jobs   uint32
	opened map[uint32]string // by job, what it opens
	cursor int               // where gx asked the language server for links
}

// New returns links.
func New() *Module { return &Module{opened: map[uint32]string{}} }

func (m *Module) Name() string { return "links" }

func (m *Module) Subscribed() []string { return nil }

func (m *Module) Registered() []api.Registration {
	return []api.Registration{
		{Kind: api.Plug, Name: "open", Keys: "gx", Help: "opens the link or file under the cursor with the system's opener", ID: open, Host: true},
		{Kind: api.Plug, Name: "file", Keys: "gf", Help: "opens the file under the cursor, at the line after a colon", ID: edit},
		{Kind: api.Plug, Name: "file_split", Keys: "<C-w>f", Help: "opens the file under the cursor in a split", ID: editSplit},
	}
}

func (m *Module) Init(context.Context, api.Scope) (api.Result, error) { return api.Result{}, nil }

// Call runs gx, gf or <C-w>f at the cursor.
func (m *Module) Call(_ context.Context, id uint32, s api.Scope, args ...int) (api.Result, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if id == open && s.About["servers"] != "" {
		m.cursor = args[0]
		return api.Result{Requests: []api.Request{{ID: askLinks, Method: "textDocument/documentLink", Pos: -1, End: -1}}}, nil
	}
	target := under(s, args[0])
	if id == open {
		return m.launch(s, target), nil
	}
	if target == "" {
		return api.Result{Error: "no link or file under the cursor"}, nil
	}
	path, line := split(target)
	found, ok := find(s, path)
	if !ok {
		return api.Result{Error: "no file named " + path}, nil
	}
	j := &api.Jump{Path: found}
	if id == editSplit {
		j.Where = splits.Way(s, false)
	}
	if line > 0 {
		j.Line, j.Column = line, 1
	}
	return api.Result{Jump: j}, nil
}

// launch opens target with the system's opener.
func (m *Module) launch(s api.Scope, target string) api.Result {
	if target == "" {
		return api.Result{Error: "no link or file under the cursor"}
	}
	if !strings.Contains(target, "://") && !strings.HasPrefix(target, "mailto:") {
		path, _ := split(target)
		found, ok := find(s, path)
		if !ok {
			return api.Result{Error: "no file named " + path}
		}
		target = found
	}
	m.jobs++
	m.opened[m.jobs] = target
	return api.Result{Jobs: []api.Job{{ID: m.jobs, Argv: shell.Opener(target)}}}
}

// linked returns what the language server links the text at pos to, such as
// an import to its documentation, or else what is under it (B618).
func linked(s api.Scope, pos int) string {
	var links []struct {
		Range  lsp.Range `json:"range"`
		Target string    `json:"target"`
	}
	json.Unmarshal([]byte(s.About["output"]), &links)
	for _, l := range links {
		start, end := lsp.Offset(s.Text, l.Range.Start, s.About["encoding"]), lsp.Offset(s.Text, l.Range.End, s.About["encoding"])
		if start <= pos && pos < end && l.Target != "" {
			if path, ok := lsp.Path(l.Target); ok {
				return path
			}
			return l.Target
		}
	}
	return under(s, pos)
}

func (m *Module) Event(context.Context, string, api.Scope) (api.Result, error) {
	return api.Result{}, nil
}

// Callback opens the link the language server answered, or says what the
// opener did.
func (m *Module) Callback(_ context.Context, id uint32, s api.Scope) (api.Result, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if id == askLinks {
		return m.launch(s, linked(s, min(m.cursor, s.Text.Len()))), nil
	}
	target, ok := m.opened[id]
	delete(m.opened, id)
	switch {
	case !ok:
		return api.Result{}, nil
	case s.About["error"] != "":
		return api.Result{Error: s.About["error"]}, nil
	}
	return api.Result{Message: "opened " + target}, nil
}

// Work runs the opener.
func (m *Module) Work(ctx context.Context, j api.Job) (string, error) {
	out, err := exec.CommandContext(ctx, j.Argv[0], j.Argv[1:]...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%s: %w: %s", strings.Join(j.Argv, " "), err, strings.TrimSpace(string(out)))
	}
	return "", nil
}

func (m *Module) Close(context.Context) error { return nil }

// under returns the link or path at pos. On a markdown link it is the
// link's destination. Elsewhere it is the run of text around pos up to a
// blank, without the brackets and marks around it.
func under(s api.Scope, pos int) string {
	spans, _ := s.Query(linkQuery)
	for i, sp := range spans {
		if sp.Name != "link" || pos < sp.Start || pos >= sp.End {
			continue
		}
		for _, to := range spans[i+1:] {
			if to.Name == "to" && to.Start >= sp.Start && to.End <= sp.End {
				return s.Text.Slice(to.Start, to.End)
			}
		}
		return strings.Trim(s.Text.Slice(sp.Start, sp.End), "<>")
	}
	t := s.Text
	start, end := t.LineStart(t.LineOf(pos)), t.Len()
	if l := t.LineOf(pos); l+1 < t.Lines() {
		end = t.LineStart(l+1) - 1
	}
	line := t.Slice(start, end)
	at := pos - start
	if at >= len(line) || isBlank(line[at]) {
		return ""
	}
	from, to := at, at
	for from > 0 && !isBlank(line[from-1]) {
		from--
	}
	for to < len(line) && !isBlank(line[to]) {
		to++
	}
	return strings.Trim(line[from:to], "<>()[]{}\"'`,;.!?")
}

func isBlank(c byte) bool { return c == ' ' || c == '\t' }

// split cuts a :line off the end of target, and returns the path and the
// line, or 0 for none.
func split(target string) (string, int) {
	// The colon of a Windows path's drive, as in C:, splits nothing.
	vol := filepath.VolumeName(target)
	path, rest, ok := strings.Cut(target[len(vol):], ":")
	if !ok {
		return target, 0
	}
	path = vol + path
	n, _, _ := strings.Cut(rest, ":")
	line, err := strconv.Atoi(n)
	if err != nil {
		return target, 0
	}
	return path, line
}

// find returns path as a file that is there: as it is when absolute or
// under ~/, else in the folder of the buffer s is about, else in the
// working directory.
func find(s api.Scope, path string) (string, bool) {
	path, err := home.Expand(path)
	if err != nil {
		return "", false
	}
	tries := []string{path}
	if !filepath.IsAbs(path) {
		tries = []string{filepath.Join(filepath.Dir(s.About["path"]), path), path}
	}
	for _, p := range tries {
		if _, err := os.Stat(p); err == nil {
			abs, err := filepath.Abs(p)
			return abs, err == nil
		}
	}
	return "", false
}
