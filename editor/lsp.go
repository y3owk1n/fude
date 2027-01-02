package editor

import (
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/y3owk1n/fude/api"
	"github.com/y3owk1n/fude/core/kernel"
	"github.com/y3owk1n/fude/frontend/wire"
	"github.com/y3owk1n/fude/internal/keep"
	"github.com/y3owk1n/fude/internal/paths"
	"github.com/y3owk1n/fude/internal/root"
	"github.com/y3owk1n/fude/internal/trace"
	"github.com/y3owk1n/fude/protocol/lsp"
	"github.com/y3owk1n/fude/vim"
)

// server is a running language server and the buffers attached to it.
type server struct {
	client    *lsp.Client
	name      string // the name config.toml gives it
	command   []string
	root      string
	fill      func(string) string // fills in the placeholders of its table (B527)
	restarted bool                // it crashed once, and the next crash leaves it off
	closing   bool                // fude asked it to exit
	bufs      []*buffer
	versions  map[*buffer]int      // the changes it has heard of each, since it opened
	pulls     map[*buffer]bool     // the buffers whose diagnostics it was asked for, true to ask again (B470)
	watchers  map[string][]watcher // by registration, the globs of the files it hears of changes to (B475)
	work      map[string]*work     // by token, what it reports doing (B161)
}

// work is a piece of work a server reports progress on (B161).
type work struct {
	title, message string
	percent        *int
}

// progressed records the progress s reports on a piece of work, until the
// work ends (B161).
func (s *server) progressed(params json.RawMessage) {
	var p struct {
		Token json.RawMessage `json:"token"`
		Value struct {
			Kind, Title, Message string
			Percentage           *int
		} `json:"value"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		logLine(fmt.Sprintf("progress from %s: %v", s.name, err))
		return
	}
	token, v := string(p.Token), p.Value
	switch v.Kind {
	case "begin":
		s.work[token] = &work{v.Title, v.Message, v.Percentage}
	case "report":
		if w := s.work[token]; w != nil {
			w.message = cmp.Or(v.Message, w.message)
			if v.Percentage != nil {
				w.percent = v.Percentage
			}
		}
	case "end":
		delete(s.work, token)
	}
}

// doing says what s is working on, the same piece of work each frame when
// it reports several, or is "" once it is ready (B161).
func (s *server) doing() string {
	if s.client.Encoding() == "" {
		return "starting"
	}
	if len(s.work) == 0 {
		return ""
	}
	w := s.work[slices.Min(slices.Collect(maps.Keys(s.work)))]
	text := strings.TrimSpace(w.title + " " + w.message)
	if w.percent != nil {
		text += fmt.Sprintf(" %d%%", *w.percent)
	}
	return text
}

// attach connects b to each language server its filetype names, and
// returns why any could not start (B60, B169).
func (e *Session) attach(b *buffer) error {
	var failed []string
	for _, name := range e.serverNames(b) {
		if err := e.attachTo(b, name); err != nil {
			failed = append(failed, err.Error())
		}
	}
	e.syncKeys()
	if len(failed) > 0 {
		return errors.New(strings.Join(failed, "  "))
	}
	return nil
}

// attachTo connects b to the language server name when it is for b and not
// attached yet, starting one for b's project root when none runs (B167,
// B169).
func (e *Session) attachTo(b *buffer, name string) error {
	if e.down[name] == disabled || e.down[name] == notInstalled || b.file.path == "" || b.title != "" ||
		slices.ContainsFunc(b.servers, func(s *server) bool { return s.name == name }) {
		return nil
	}
	abs, err := filepath.Abs(b.file.path)
	if err != nil {
		return err
	}
	c := e.cfg.LSP[name]
	dir, found := root.Of(abs, c.roots)
	switch {
	case found:
	case c.Fallback == "cwd":
		dir = e.wd
	case c.Fallback == "home":
		if dir, err = os.UserHomeDir(); err != nil {
			return fmt.Errorf("start %s: find the home directory: %w", name, err)
		}
	}
	if !found && c.Workspace || len(c.Files) > 0 && !slices.ContainsFunc(c.Files, func(p string) bool { return matchEnd(p, abs) }) ||
		len(c.requires) > 0 && !root.Between(abs, dir, c.requires) || root.Between(abs, dir, c.excludes) {
		return nil
	}
	key := name + "\x00" + dir
	s := e.servers[key]
	if s == nil {
		fill, err := placeholders(name, dir, c)
		if err != nil {
			return fmt.Errorf("start %s: %w", name, err)
		}
		s = &server{name: name, command: commandFor(name, c, fill), root: dir, fill: fill, versions: map[*buffer]int{}, pulls: map[*buffer]bool{}}
		if err := e.start(s); err != nil {
			e.serversChanged(name)
			e.down[name] = err.Error()
			// A program missing from PATH stays missing, so files opened
			// later do not try again.
			if errors.Is(err, exec.ErrNotFound) {
				e.down[name] = notInstalled
			}
			return err
		}
		e.servers[key] = s
		delete(e.down, name)
	}
	s.bufs, s.versions[b] = append(s.bufs, b), 0
	// A server attached again after :lsp restart keeps its place.
	names := e.serverNames(b)
	b.servers = append(b.servers, s)
	slices.SortStableFunc(b.servers, func(x, y *server) int {
		return cmp.Compare(slices.Index(names, x.name), slices.Index(names, y.name))
	})
	s.client.Open(lsp.URI(b.file.path), e.languageID(e.filetype(b)), b.text.Snapshot())
	e.askDiagnostics(s, b)
	e.askTokens(b)
	return nil
}

// serverNames are the language servers of b's filetype, in order.
func (e *Editor) serverNames(b *buffer) []string {
	return e.cfg.Filetype[e.filetype(b)].LSP
}

// placeholder is a placeholder that takes an argument: {env:NAME},
// {env:NAME:-default} and {find:path} (B527).
var placeholder = regexp.MustCompile(`\{(env|find):([^{}]*)\}`)

// placeholders returns what fills in the strings of a server's table c for
// name at dir, its root: {root}, {root_uri}, {root_name}, {pid}, {cache},
// a folder of fude's cache for the server and project made when c names
// it, {env:NAME:-default}, {find:path}, the nearest path from dir up, and a
// leading ~/ (B527).
func placeholders(name, dir string, c serverConfig) (func(string) string, error) {
	cacheDir, err := keep.Dir("XDG_CACHE_HOME", ".cache")
	if err != nil {
		return nil, fmt.Errorf("find the cache directory: %w", err)
	}
	sum := sha256.Sum256([]byte(paths.Key(dir)))
	cache := filepath.Join(cacheDir, "fude", "lsp", name, fmt.Sprintf("%s-%x", filepath.Base(dir), sum[:4]))
	// fmt.Sprint shows every string in c.
	text := fmt.Sprint(c)
	if strings.Contains(text, "{cache}") {
		if err := os.MkdirAll(cache, 0o700); err != nil {
			return nil, fmt.Errorf("make %s: %w", cache, err)
		}
	}
	var home string
	if strings.Contains(text, "~/") {
		if home, err = os.UserHomeDir(); err != nil {
			return nil, fmt.Errorf("find the home directory: %w", err)
		}
	}
	plain := strings.NewReplacer("{root}", dir, "{root_uri}", lsp.URI(dir), "{root_name}", filepath.Base(dir), "{cache}", cache, "{pid}", strconv.Itoa(os.Getpid()))
	return func(s string) string {
		// The plain ones go first, so a default may hold one.
		s = placeholder.ReplaceAllStringFunc(plain.Replace(s), func(p string) string {
			m := placeholder.FindStringSubmatch(p)
			if m[1] == "find" {
				return nearest(dir, m[2])
			}
			name, fallback, _ := strings.Cut(m[2], ":-")
			return cmp.Or(os.Getenv(name), fallback)
		})
		if rest, ok := strings.CutPrefix(s, "~/"); ok {
			s = filepath.Join(home, rest)
		}
		return s
	}, nil
}

// nearest returns rel joined to the nearest folder from dir up that holds
// it, or "" when none does.
func nearest(dir, rel string) string {
	for {
		if _, err := os.Stat(filepath.Join(dir, rel)); err == nil {
			return filepath.Join(dir, rel)
		}
		up := filepath.Dir(dir)
		if up == dir {
			return ""
		}
		dir = up
	}
}

// commandFor returns the first of c's commands, or name alone, whose
// program is found, with fill's placeholders filled in, or the first when
// none is (B536).
func commandFor(name string, c serverConfig, fill func(string) string) []string {
	candidates := c.commands
	if len(candidates) == 0 {
		candidates = [][]string{{name}}
	}
	var first []string
	for _, words := range candidates {
		out := make([]string, len(words))
		for i, w := range words {
			out[i] = fill(w)
		}
		if _, err := exec.LookPath(out[0]); err == nil {
			return out
		}
		if first == nil {
			first = out
		}
	}
	return first
}

// filled returns v with fill's placeholders filled into its strings (B527).
func filled(v any, fill func(string) string) any {
	switch v := v.(type) {
	case string:
		return fill(v)
	case map[string]any:
		// An unset table stays unset, not {}.
		if v == nil {
			return v
		}
		out := make(map[string]any, len(v))
		for k, x := range v {
			out[k] = filled(x, fill)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, x := range v {
			out[i] = filled(x, fill)
		}
		return out
	}
	return v
}

// matchEnd reports whether pattern matches the file at abs: its name, or
// with a slash in pattern, as many of the path's last parts (B169).
func matchEnd(pattern, abs string) bool {
	parts := strings.Split(abs, string(filepath.Separator))
	n := strings.Count(pattern, "/") + 1
	ok, _ := filepath.Match(pattern, strings.Join(parts[max(len(parts)-n, 0):], "/"))
	return ok
}

// languageID is the protocol's name for filetype ft: its language_id, or
// else ft except for these three (B530).
func (e *Editor) languageID(ft string) string {
	return cmp.Or(e.cfg.Filetype[ft].LanguageID, map[string]string{"bash": "shellscript", "tsx": "typescriptreact", "objc": "objective-c"}[ft], ft)
}

// detach disconnects b from its language servers.
func (e *Session) detach(b *buffer) {
	for _, s := range b.servers {
		s.client.Notify("textDocument/didClose", map[string]any{"textDocument": map[string]any{"uri": lsp.URI(b.file.path)}})
		s.bufs = slices.DeleteFunc(s.bufs, func(o *buffer) bool { return o == b })
		delete(s.versions, b)
		e.emit("lsp.detached", s.name, b)
	}
	b.servers = nil
}

func (e *Session) start(s *server) error {
	cfg := e.cfg.LSP[s.name]
	var env []string
	for _, k := range slices.Sorted(maps.Keys(cfg.Env)) {
		env = append(env, k+"="+s.fill(cfg.Env[k]))
	}
	sv := lsp.Server{
		Name: s.name, Command: s.command, Env: env, Connect: s.fill(cfg.Connect), Root: s.root,
		Options: filled(cfg.InitOptions, s.fill), Capabilities: filled(cfg.Capabilities, s.fill).(map[string]any),
	}
	c, err := lsp.Start(sv, e.queue, logLine,
		func(text string, took time.Duration) { trace.Record("lsp", text, took) },
		func(method string, params json.RawMessage) { e.notified(s, method, params) },
		func(method string, params json.RawMessage) any { return e.served(s, method, params) },
		func(err error) { e.exited(s, err) })
	if err != nil {
		return err
	}
	trace.Record("lsp", "started "+s.name+" in "+s.root, 0)
	e.serversChanged(s.name)
	// A restarted server starts with none of its old process's work or
	// watchers.
	s.client, s.work, s.watchers = c, map[string]*work{}, map[string][]watcher{}
	if len(cfg.Settings) > 0 {
		c.Notify("workspace/didChangeConfiguration", map[string]any{"settings": filled(cfg.Settings, s.fill)})
	}
	return nil
}

// exited restarts a server that stopped without being asked to, once. Its
// buffers open in the new one. After a second crash it stays off (B63).
func (e *Session) exited(s *server, err error) {
	if err != nil {
		trace.Record("lsp", s.name+" exited: "+err.Error(), 0)
	} else {
		trace.Record("lsp", s.name+" exited", 0)
	}
	if s.closing {
		return
	}
	if s.restarted {
		e.message = fmt.Sprintf("language server %s exited again (%v), so it stays off", s.name, err)
		e.down[s.name] = "crashed twice"
		e.stop(s)
		return
	}
	s.restarted = true
	if err := e.start(s); err != nil {
		e.message = err.Error()
		e.stop(s)
		return
	}
	for _, b := range s.bufs {
		s.versions[b] = 0
		s.client.Open(lsp.URI(b.file.path), e.languageID(e.filetype(b)), b.text.Snapshot())
	}
	e.message = fmt.Sprintf("language server %s exited (%v) and was restarted", s.name, err)
}

// stop detaches every buffer from s and forgets it.
func (e *Session) stop(s *server) {
	e.serversChanged(s.name)
	for _, b := range s.bufs {
		b.servers = slices.DeleteFunc(b.servers, func(o *server) bool { return o == s })
		e.emit("lsp.detached", s.name, b)
	}
	e.syncKeys()
	for k, o := range e.servers {
		if o == s {
			delete(e.servers, k)
		}
	}
}

// notified handles a notification from s. The modules hear the diagnostics
// it publishes for a buffer (B61, B292).
func (e *Session) notified(s *server, method string, params json.RawMessage) {
	switch method {
	case "$/progress":
		s.progressed(params)
		return
	case "initialized":
		e.serversChanged(s.name)
		for _, b := range s.bufs {
			e.emit("lsp.attached", s.name, b)
			e.askDiagnostics(s, b)
			e.askTokens(b)
		}
		return
	}
	if method == "window/showMessage" {
		e.told(s, "lsp.message", method, params, "")
		return
	}
	if method != "textDocument/publishDiagnostics" {
		e.told(s, "lsp.notified", method, params, "")
		return
	}
	var p struct {
		URI string `json:"uri"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		logLine(fmt.Sprintf("diagnostics from %s: %v", s.name, err))
		return
	}
	// A server may write a URI differently, as file:///c%3A/x for
	// file:///C:/x, so the paths are what match.
	path, ok := lsp.Path(p.URI)
	if i := slices.IndexFunc(s.bufs, func(b *buffer) bool { return ok && b.is(path) }); i >= 0 {
		e.published(s, s.bufs[i], params, false)
	}
}

// told tells the modules subscribed to name, lsp.notified or lsp.requested,
// of a message s sent that fude does not act on itself, or lsp.message of
// one for the user (B616), with the id an answer to a request names, and
// returns how many it told (B532).
func (e *Session) told(s *server, name, method string, params json.RawMessage, id string) int {
	b := e.win.buf
	if len(s.bufs) > 0 {
		b = s.bufs[0]
	}
	extra := api.Context{"server": s.name, "encoding": s.client.Encoding(), "method": method, "params": string(params)}
	if id != "" {
		extra["request"] = id
	}
	told := 0
	for _, l := range e.listeners {
		if slices.Contains(l.p.Subscribed(), name) {
			l.put(event{name: name, detail: s.name, buf: b, extra: extra, from: e}, nil)
			told++
		}
	}
	return told
}

// published tells every module subscribed to lsp.published of the
// diagnostics s published for b, or answered when asked for them, as the
// server sent them, each an event of its own (B292).
func (e *Editor) published(s *server, b *buffer, params json.RawMessage, asked bool) {
	for _, l := range e.listeners {
		if slices.Contains(l.p.Subscribed(), "lsp.published") {
			l.put(event{name: "lsp.published", detail: s.name, buf: b, extra: api.Context{"server": s.name, "encoding": s.client.Encoding(), "params": string(params), "asked": strconv.FormatBool(asked)}}, nil)
		}
	}
}

// syncKeys maps the attached keys while the current buffer has a language
// server, the bound keys while the current window is bound and a
// filetype's keys in a buffer of it, and removes them otherwise, so gr and
// d wait for nothing they cannot run (B588).
func (e *Session) syncKeys() {
	attached, bound, ft := len(e.win.buf.servers) > 0, e.win.bound, e.filetype(e.win.buf)
	wasAttached, wasBound, wasFt := e.lspKeys, e.boundKeys, e.keyFiletype
	if attached == wasAttached && bound == wasBound && ft == wasFt {
		return
	}
	e.lspKeys, e.boundKeys, e.keyFiletype = attached, bound, ft
	for _, k := range e.plugKeys {
		if k.attached && attached != wasAttached || k.bound && bound != wasBound || k.filetype != "" && ft != wasFt {
			e.mapKey(k, true)
		}
	}
}

// reply is a server's answer to a request, nil when it answered with an
// error.
type reply struct {
	s   *server
	res json.RawMessage
}

// offers reports whether s offers method, such as textDocument/hover. A
// server that has not started yet may.
func (s *server) offers(method string) bool {
	provider := strings.TrimPrefix(method, "textDocument/") + "Provider"
	// The capabilities that are not named after their methods.
	switch method {
	case "workspace/symbol":
		provider = "workspaceSymbolProvider"
	case "textDocument/formatting":
		provider = "documentFormattingProvider"
	case "textDocument/rangeFormatting":
		provider = "documentRangeFormattingProvider"
	case "textDocument/documentColor":
		provider = "colorProvider"
	case "textDocument/prepareCallHierarchy":
		provider = "callHierarchyProvider"
	case "textDocument/prepareTypeHierarchy":
		provider = "typeHierarchyProvider"
	}
	return s.client.Encoding() == "" || s.client.Supports(provider)
}

// ask sends method to each of servers that offers it, with the params build
// makes for that server in its encoding, and passes answer their replies in
// the servers' order once every one has come. build runs off the editor
// loop. It reports whether any server was asked (B169).
func ask(servers []*server, method string, build func(s *server, enc string) any, answer func([]reply)) bool {
	var to []*server
	for _, s := range servers {
		if s.offers(method) {
			to = append(to, s)
		}
	}
	replies, left := make([]reply, len(to)), len(to)
	for i, s := range to {
		s.client.Request(method, func(enc string) any { return build(s, enc) }, func(res json.RawMessage) {
			replies[i] = reply{s, res}
			if left--; left == 0 {
				answer(replies)
			}
		})
	}
	return len(to) > 0
}

// first returns the first of servers that offers method, or nil.
func first(servers []*server, method string) *server {
	if i := slices.IndexFunc(servers, func(s *server) bool { return s.offers(method) }); i >= 0 {
		return servers[i]
	}
	return nil
}

// workspaceEdit applies a server's workspace edit, each file's edits as one
// transaction, and returns how many files changed and what went wrong. A
// file with no buffer opens in one and is not written. from is the buffer
// that asked, if any, whose edits must apply to t, the text it asked about.
// Another buffer's must apply to the version the server names, when it
// names one.
func (e *Session) workspaceEdit(s *server, from *buffer, t kernel.Snapshot, res json.RawMessage, label string) (int, []string) {
	if err := e.mayEdit(); err != nil {
		return 0, []string{err.Error()}
	}
	files, err := workspaceFiles(res)
	if err != nil {
		return 0, []string{err.Error()}
	}
	enc, changed := s.client.Encoding(), 0
	var problems []string
	for uri, f := range files {
		path, ok := lsp.Path(uri)
		if !ok {
			problems = append(problems, uri+" names no file")
			continue
		}
		if err := e.outside(path); err != nil {
			problems = append(problems, err.Error())
			continue
		}
		i := slices.IndexFunc(e.bufs, func(b *buffer) bool { return b.is(path) })
		if i < 0 {
			if _, err := e.add(path); err != nil {
				problems = append(problems, err.Error())
				continue
			}
			i = len(e.bufs) - 1
		}
		b := e.bufs[i]
		base := b.text.Snapshot()
		if b == from {
			base = t
		}
		stale := fmt.Sprintf("%s changed since the server answered, so it was left alone", b.name())
		if f.version != nil && slices.Contains(b.servers, s) && b != from && *f.version != s.versions[b] {
			problems = append(problems, stale)
			continue
		}
		tx := kernel.Transaction{Base: base.Version(), Origin: e.origin, Label: label, Time: e.now(), Edits: kernelEdits(base, f.edits, enc)}
		if err := b.text.Apply(tx); err != nil {
			if errors.Is(err, kernel.ErrStale) {
				err = errors.New(stale)
			}
			problems = append(problems, err.Error())
			continue
		}
		b.head = b.text.Head()
		changed++
	}
	return changed, problems
}

// served answers a request from s. workspace/applyEdit applies its edit, as
// a code action's command asks, and workspace/configuration gets the
// sections of s's settings that the request names (B168). A refresh is an
// lsp.refresh event, and workspace/diagnostic/refresh and
// workspace/semanticTokens/refresh ask for its buffers' diagnostics and
// tokens again (B470, B471). client/registerCapability keeps the files it
// watches (B475). Other requests get an empty answer, as fude offers
// nothing else.
func (e *Session) served(s *server, method string, params json.RawMessage) any {
	if method == "workspace/configuration" {
		var p struct {
			Items []struct {
				Section string `json:"section"`
			} `json:"items"`
		}
		json.Unmarshal(params, &p)
		out := make([]any, len(p.Items))
		for i, it := range p.Items {
			out[i] = section(filled(e.cfg.LSP[s.name].Settings, s.fill).(map[string]any), it.Section)
		}
		return out
	}
	switch method {
	case "client/registerCapability":
		s.register(params)
		return nil
	case "client/unregisterCapability":
		s.unregister(params)
		return nil
	}
	// A server that asks to be asked again, as for its code lenses, tells
	// the modules of its buffers (B463).
	if what, ok := strings.CutSuffix(strings.TrimPrefix(method, "workspace/"), "/refresh"); ok {
		for _, b := range s.bufs {
			switch what {
			case "diagnostic":
				e.askDiagnostics(s, b)
			case "semanticTokens":
				e.askTokens(b)
			}
			e.emit("lsp.refresh", what, b)
		}
		return nil
	}
	if method != "workspace/applyEdit" {
		if answer, ok := e.cfg.LSP[s.name].Answers[method]; ok {
			return filled(answer, s.fill)
		}
		// A module that hears the request answers it, and with none
		// listening the answer is empty (B532).
		e.asked++
		id, name := strconv.Itoa(e.asked), "lsp.requested"
		if method == "window/showMessageRequest" || method == "window/showDocument" {
			name = "lsp.message"
		}
		if e.told(s, name, method, params, id) > 0 {
			e.waiting[id] = s.client.Later()
		}
		return nil
	}
	var p struct {
		Edit json.RawMessage `json:"edit"`
	}
	json.Unmarshal(params, &p)
	_, problems := e.workspaceEdit(s, nil, kernel.Snapshot{}, p.Edit, "code action")
	if len(problems) > 0 {
		e.message = strings.Join(problems, "  ")
	}
	return map[string]any{"applied": len(problems) == 0}
}

// section returns the part of settings that a dotted name such as
// "gopls.ui" names, all of it for "", or nil when there is none.
func section(settings map[string]any, name string) any {
	if name == "" {
		return settings
	}
	var v any = settings
	for k := range strings.SplitSeq(name, ".") {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[k]
	}
	return v
}

// textEdit is an edit as the protocol sends it.
type textEdit struct {
	Range   lsp.Range `json:"range"`
	NewText string    `json:"newText"`
}

// fileEdits are a workspace edit's edits of one file, and the version of
// the file they are for when the server names one.
type fileEdits struct {
	edits   []textEdit
	version *int
}

// workspaceFiles reads a workspace edit's changes and document changes, by
// the URI of the file each edits. A file it creates has no edits of its
// own, and opens as a buffer not yet written (B617).
func workspaceFiles(raw json.RawMessage) (map[string]fileEdits, error) {
	var w struct {
		Changes         map[string][]textEdit `json:"changes"`
		DocumentChanges []struct {
			Kind         string `json:"kind"`
			URI          string `json:"uri"`
			TextDocument struct {
				URI     string `json:"uri"`
				Version *int   `json:"version"`
			} `json:"textDocument"`
			Edits []textEdit `json:"edits"`
		} `json:"documentChanges"`
	}
	if err := json.Unmarshal(raw, &w); err != nil {
		return nil, fmt.Errorf("workspace edit: %w", err)
	}
	files := map[string]fileEdits{}
	for uri, edits := range w.Changes {
		files[uri] = fileEdits{edits: edits}
	}
	for _, d := range w.DocumentChanges {
		switch d.Kind {
		case "create":
			files[d.URI] = fileEdits{}
			continue
		case "rename", "delete":
			return nil, fmt.Errorf("the edit would %s a file, so none of it was made", d.Kind)
		}
		files[d.TextDocument.URI] = fileEdits{d.Edits, d.TextDocument.Version}
	}
	return files, nil
}

// kernelEdits turns es, counted in encoding enc, into edits of t sorted by
// where they start.
func kernelEdits(t kernel.Snapshot, es []textEdit, enc string) []kernel.Edit {
	out := make([]kernel.Edit, 0, len(es))
	for _, ed := range es {
		out = append(out, kernel.Edit{Start: lsp.Offset(t, ed.Range.Start, enc), End: lsp.Offset(t, ed.Range.End, enc), Text: ed.NewText})
	}
	slices.SortStableFunc(out, func(x, y kernel.Edit) int { return cmp.Compare(x.Start, y.Start) })
	return out
}

// signature asks the server for the signature of the call at the cursor. It
// shows above the cursor's line, with the parameter being typed in bold,
// and under a rule that parameter's documentation and the function's. The
// first server that offers signatures answers. When a typed key asked, it
// gives no message if there is none (B66, B203, N22).
func (e *Session) signature(typed bool) {
	b := e.win.buf
	s := first(b.servers, "textDocument/signatureHelp")
	if s == nil {
		if !typed {
			e.message = "no language server offers signature help"
		}
		return
	}
	t, c, uri := b.text.Snapshot(), e.Cursor(), lsp.URI(b.file.path)
	s.client.Request("textDocument/signatureHelp", func(enc string) any {
		return map[string]any{"textDocument": map[string]any{"uri": uri}, "position": lsp.Point(t, c, enc)}
	}, func(res json.RawMessage) {
		// Insert mode may have ended while the server answered.
		if e.vim.Mode() != vim.Insert {
			return
		}
		var help signatures
		json.Unmarshal(res, &help)
		if len(help.Signatures) == 0 {
			e.showSignature("", nil)
			if !typed {
				e.message = "no signature help"
			}
			return
		}
		help.Active = max(min(help.Active, len(help.Signatures)-1), 0)
		// The one picked stays while the call is the same.
		if old := e.signatures; old.picked && slices.EqualFunc(old.Signatures, help.Signatures, func(a, b signature) bool { return a.Label == b.Label }) {
			help.Active, help.picked = old.Active, true
		}
		e.signatures = help
		e.drawSignature()
	})
}

// signatures are what a server says of a call, one for each overload.
type signatures struct {
	Signatures []signature `json:"signatures"`
	Active     int         `json:"activeSignature"`
	Parameter  int         `json:"activeParameter"`
	picked     bool        // <C-s> went to the active one
}

type signature struct {
	Label         string          `json:"label"`
	Documentation json.RawMessage `json:"documentation"`
	Parameters    []struct {
		Label         json.RawMessage `json:"label"`
		Documentation json.RawMessage `json:"documentation"`
	} `json:"parameters"`
	Parameter *int `json:"activeParameter"`
}

// nextSignature shows the call's next overload, or closes the signature
// after the last (B625).
func (e *Session) nextSignature() {
	h := &e.signatures
	if h.Active++; h.Active >= len(h.Signatures) {
		e.showSignature("", nil)
		return
	}
	h.picked = true
	e.drawSignature()
}

// drawSignature shows the active signature, with its place among the
// overloads when there are more.
func (e *Session) drawSignature() {
	help := e.signatures
	sig := help.Signatures[help.Active]
	active := help.Parameter
	if sig.Parameter != nil {
		active = *sig.Parameter
	}
	var spans []wire.Span
	var docs []string
	if active >= 0 && active < len(sig.Parameters) {
		if d := markupText(sig.Parameters[active].Documentation); d != "" {
			docs = append(docs, d)
		}
		// A parameter's label is its text in the signature, or where it is.
		var name string
		var at [2]int
		if json.Unmarshal(sig.Parameters[active].Label, &name) == nil {
			if i := strings.Index(sig.Label, name); i >= 0 {
				at = [2]int{i, i + len(name)}
			}
		} else {
			json.Unmarshal(sig.Parameters[active].Label, &at)
		}
		if at[0] < at[1] && at[1] <= len(sig.Label) {
			spans = []wire.Span{{Start: at[0], End: at[1], Name: "markup.strong"}}
		}
	}
	if d := markupText(sig.Documentation); d != "" {
		docs = append(docs, d)
	}
	text := sig.Label
	if n := len(help.Signatures); n > 1 {
		text += fmt.Sprintf("  %d/%d", help.Active+1, n)
	}
	if len(docs) > 0 {
		md, mdSpans := e.markdown("---\n" + strings.Join(docs, "\n\n"))
		for _, sp := range mdSpans {
			sp.Start, sp.End = sp.Start+len(text)+1, sp.End+len(text)+1
			spans = append(spans, sp)
		}
		text += "\n" + md
	}
	e.showSignature(text, spans)
}

// markupText is the text of markup with a value or of a plain string, as
// servers send hover and documentation, or "" for anything else.
func markupText(raw json.RawMessage) string {
	var plain string
	if json.Unmarshal(raw, &plain) == nil {
		return plain
	}
	var markup struct {
		Value string `json:"value"`
	}
	if json.Unmarshal(raw, &markup) != nil {
		return ""
	}
	return markup.Value
}
