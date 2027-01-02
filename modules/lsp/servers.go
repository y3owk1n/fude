package lsp

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/y3owk1n/fude/api"
)

// panelTitle is the title of the panel of language servers.
const panelTitle = "[language servers]"

// serverActions are what :lsp takes after it.
var serverActions = []string{"answer", "disable", "enable", "restart", "stop"}

// panelKeys are the keys of the panel of language servers, which
// [keymap.lsp] changes. Each acts on the server under the cursor (B159).
var panelKeys = map[string]string{
	"r": "<Plug>(lsp.restart)", "s": "<Plug>(lsp.stop)", "d": "<Plug>(lsp.disable)", "e": "<Plug>(lsp.enable)",
	"q": "<Plug>(float.close)", "<Esc>": "<Plug>(float.close)",
}

// serverCall runs :lsp, which opens the panel or acts on the named server
// or the current file's servers, and the panel's keys (B159, B160).
func (m *Module) serverCall(res *api.Result, s api.Scope, id uint32, cursor int) {
	switch id {
	case lspCmd:
		if arg, ok := s.About["complete"]; ok {
			res.Complete = serverActions
			if do, _, ok := strings.Cut(arg, " "); ok {
				res.Complete = nil
				if do == "answer" {
					return
				}
				for _, sv := range s.Servers() {
					res.Complete = append(res.Complete, do+" "+sv.Name)
				}
			}
			return
		}
		do, name, _ := strings.Cut(strings.TrimSpace(s.About["args"]), " ")
		name = strings.TrimSpace(name)
		if do == "" {
			p, names, _ := panel(s)
			if len(names) == 0 {
				res.Error = "no language servers are set in config.toml"
				return
			}
			res.Show = p
			return
		}
		if do == "answer" {
			m.ask(res)
			return
		}
		for _, sv := range s.Servers() {
			if name == sv.Name || name == "" && slices.Contains(sv.Filetypes, s.About["filetype"]) {
				res.Servers = append(res.Servers, api.ServerAction{Name: sv.Name, Do: do})
			}
		}
		if len(res.Servers) == 0 {
			res.Error = "no language server is set for this file"
			if name != "" {
				res.Error = "no language server is called " + name
			}
		}
	default:
		if s.About["title"] != panelTitle {
			res.Error = "not in the language servers panel"
			return
		}
		_, names, starts := panel(s)
		if len(names) > 0 {
			res.Servers = []api.ServerAction{{Name: names[serverAt(starts, s.Text.LineOf(cursor))], Do: map[uint32]string{restartKey: "restart", stopKey: "stop", disableKey: "disable", enableKey: "enable"}[id]}}
		}
	}
}

// serverAt is the index of the server whose part of the panel holds line:
// the last that starts at or above it.
func serverAt(starts []int, line int) int {
	at := 0
	for i, start := range starts {
		if start <= line {
			at = i
		}
	}
	return at
}

// panel is the panel of the language servers config.toml sets, with a part
// for each: its state, version, filetypes, roots and files, as wide as the
// screen allows up to 64 columns. It returns the servers' names and the
// line each part starts on.
func panel(s api.Scope) (*api.Panel, []string, []int) {
	columns, _ := strconv.Atoi(s.About["columns"])
	inner := min(64, max(columns-4, 24)) - 4
	var b strings.Builder
	var spans []api.Span
	add := func(text, style string) {
		if style != "" {
			spans = append(spans, api.Span{Start: b.Len(), End: b.Len() + len(text), Name: style})
		}
		b.WriteString(text)
	}
	// A field's value wraps under itself.
	room := inner - 11
	field := func(label, value string) {
		r := []rune(value)
		for i := 0; i == 0 || i < len(r); i += room {
			b.WriteString("\n    ")
			add(fmt.Sprintf("%-7s", label), "comment")
			b.WriteString(string(r[i:min(i+room, len(r))]))
			label = ""
		}
	}
	home, _ := os.UserHomeDir()
	p := &api.Panel{Unnumbered: true, Title: panelTitle, Where: "float", Keys: panelKeys}
	var names []string
	var starts []int
	for i, sv := range s.Servers() {
		if i > 0 {
			b.WriteString("\n\n")
		}
		starts = append(starts, strings.Count(b.String(), "\n"))
		names = append(names, sv.Name)
		style := map[string]string{"starting": "lsp.starting", "running": "lsp.running", "failed": "lsp.error"}[sv.State]
		if style == "" {
			style = "comment"
		}
		dot := "○ "
		if len(sv.Roots) > 0 {
			dot = "● "
		}
		add(dot, style)
		add(sv.Name, "markup.strong")
		title := 2 + utf8.RuneCountInString(sv.Name)
		if v := []rune(sv.Version); len(v) > 0 {
			// The state needs room, so a long version, such as clangd's, ends in an ellipsis.
			if fit := inner - title - len(sv.State) - 2; len(v) > fit {
				v = append(v[:max(fit-1, 0)], '…')
			}
			add(" "+string(v), "comment")
			title += 1 + len(v)
		}
		b.WriteString(strings.Repeat(" ", max(inner-title-len(sv.State), 1)))
		add(sv.State, style)
		field("for", strings.Join(sv.Filetypes, ", ")+" files")
		if sv.Why != "" {
			field("why", sv.Why)
		}
		for _, r := range sv.Roots {
			root := r.Path
			if rest, ok := strings.CutPrefix(root, home+string(filepath.Separator)); home != "" && ok {
				root = "~" + string(filepath.Separator) + rest
			}
			// A long root keeps its end, where it names its folder.
			if r := []rune(root); len(r) > room {
				root = "…" + string(r[len(r)-room+1:])
			}
			field("root", root)
			var files []string
			for k, path := range r.Files {
				f := filepath.Base(path)
				if more := fmt.Sprintf("  +%d", len(r.Files)-k); utf8.RuneCountInString(strings.Join(append(files, f), "  "))+len(more) > room {
					files = append(files, strings.TrimSpace(more))
					break
				}
				files = append(files, f)
			}
			field("files", strings.Join(files, "  "))
		}
	}
	p.Text, p.Spans = b.String(), spans
	// The keys stay at the foot of the panel as its text scrolls.
	var foot strings.Builder
	for i, k := range []string{"r", "restart", "s", "stop", "d", "disable", "e", "enable", "q", "close"} {
		style, word := "markup.strong", k+" "
		if i%2 == 1 {
			style, word = "comment", k+"  "
		}
		p.FootSpans = append(p.FootSpans, api.Span{Start: foot.Len(), End: foot.Len() + len(strings.TrimSpace(word)), Name: style})
		foot.WriteString(word)
	}
	p.Foot = strings.TrimRight(foot.String(), " ")
	return p, names, starts
}
