package lsp

import (
	"encoding/json"
	"strconv"
	"strings"

	"github.com/y3owk1n/fude/api"
	"github.com/y3owk1n/fude/internal/shell"
	"github.com/y3owk1n/fude/protocol/lsp"
)

// question is what a server asks the user, and the answers it takes.
type question struct {
	request, text string
	answers       []json.RawMessage
}

// said shows a message a server sent, but not one meant for its log. One
// that asks something waits for :lsp answer, so it takes no key typed
// meanwhile (B616).
func (m *Module) said(res *api.Result, s api.Scope) {
	var p struct {
		Type    int               `json:"type"`
		Message string            `json:"message"`
		Actions []json.RawMessage `json:"actions"`
	}
	json.Unmarshal([]byte(s.About["params"]), &p)
	text, request := s.About["server"]+": "+p.Message, s.About["request"]
	switch {
	case len(p.Actions) > 0:
		m.questions = append(m.questions, question{request, text, p.Actions})
		text += " (:lsp answer)"
	case request != "":
		res.Answers = []api.Answer{{Request: request}}
	case p.Type > 3:
		return
	}
	res.Message = text
}

// showed opens a web page a server asks to show in the browser, or a file in
// fude (B623). It opens nothing else, as an opener may run a program.
func (m *Module) showed(res *api.Result, s api.Scope) {
	var p struct {
		URI       string     `json:"uri"`
		External  bool       `json:"external"`
		Selection *lsp.Range `json:"selection"`
	}
	json.Unmarshal([]byte(s.About["params"]), &p)
	path, file := lsp.Path(p.URI)
	success := true
	switch {
	case strings.HasPrefix(p.URI, "https://") || strings.HasPrefix(p.URI, "http://"):
		res.Jobs = []api.Job{{ID: pageJob, Argv: shell.Opener(p.URI)}}
	case file && !p.External:
		res.Jump = &api.Jump{Path: path}
		if p.Selection != nil {
			res.Jump.Line, res.Jump.Column = p.Selection.Start.Line+1, p.Selection.Start.Character+1
			res.Jump.Encoding = s.About["encoding"]
		}
	default:
		success = false
		res.Error = s.About["server"] + " asked to open " + p.URI + ", which fude does not"
	}
	answer, _ := json.Marshal(map[string]bool{"success": success})
	res.Answers = []api.Answer{{Request: s.About["request"], Result: string(answer)}}
}

// ask lists the answers of the oldest question.
func (m *Module) ask(res *api.Result) {
	if len(m.questions) == 0 {
		res.Error = "no language server asks anything"
		return
	}
	q := m.questions[0]
	items := make([]string, len(q.answers))
	for i, raw := range q.answers {
		var a struct {
			Title string `json:"title"`
		}
		json.Unmarshal(raw, &a)
		items[i] = a.Title
	}
	res.Pick = &api.Pick{ID: answerPick, Title: q.text, Items: items}
}

// answer sends the answer picked. A question left without one stays.
func (m *Module) answer(res *api.Result, s api.Scope) {
	i, _ := strconv.Atoi(s.About["picked"])
	if s.About["ok"] != "true" || len(m.questions) == 0 || i < 0 || i >= len(m.questions[0].answers) {
		return
	}
	q := m.questions[0]
	m.questions = m.questions[1:]
	res.Answers = []api.Answer{{Request: q.request, Result: string(q.answers[i])}}
}
