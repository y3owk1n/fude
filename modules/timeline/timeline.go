// Package timeline is what lists, moves through and restores the states of
// a buffer's text: :timeline and its window's keys, :earlier, :later,
// :restore, :diff and :recover (B31, B32, B34, B35). gz puts part of the
// text back to what it held before (B637), :timeline with a range lists the
// states that changed those lines (B638), and :pick deleted puts back text
// that was deleted (B639).
package timeline

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/y3owk1n/fude/api"
	"github.com/y3owk1n/fude/api/diff"
)

// What timeline registers, by the ids Call runs them by.
const (
	list uint32 = iota + 1
	earlierCmd
	laterCmd
	restoreCmd
	diffCmd
	recoverCmd
	earlierKey
	laterKey
	diffKey
	restoreKey
	relist
	undoPart
	deleted
)

// title is the timeline window's.
const title = "[timeline]"

// keys are the timeline window's own keys, which [keymap.timeline] changes
// (B142).
var keys = map[string]string{
	"[": "<Plug>(timeline.earlier)", "]": "<Plug>(timeline.later)", "d": "<Plug>(timeline.diff)", "<CR>": "<Plug>(timeline.restore)",
	"q": ":close<CR>",
}

// Module is timeline. It keeps what the timeline window lists.
type Module struct {
	mu    sync.Mutex
	src   int        // the buffer
	rows  []int      // the state on each line
	parts []api.Part // what the lines held at each state, for a range of them
	lost  []string   // the texts :pick deleted lists
}

// New returns timeline.
func New() *Module { return &Module{} }

func (m *Module) Name() string { return "timeline" }

func (m *Module) Subscribed() []string { return nil }

func (m *Module) Registered() []api.Registration {
	return []api.Registration{
		{Kind: api.Command, Name: "timeline", Help: "lists every state of the buffer's text, or with a range those that changed its lines", ID: list},
		{Kind: api.Command, Name: "earlier", Help: "goes n states back. n may be a time such as 5m, or a count of writes such as 1f", ID: earlierCmd},
		{Kind: api.Command, Name: "later", Help: "goes n states forward. n may be a time such as 5m, or a count of writes such as 1f", ID: laterCmd},
		{Kind: api.Command, Name: "restore", Help: "makes the text of state n the newest. In a timeline, n is the state under the cursor", ID: restoreCmd},
		{Kind: api.Command, Name: "diff", Help: "shows the lines that differ between states n and m, or n and now", ID: diffCmd},
		{Kind: api.Command, Name: "recover", Help: "goes to the newest unsaved change from a session that did not close", ID: recoverCmd},
		{Kind: api.Plug, Name: "earlier", Help: "moves the text a state back", ID: earlierKey},
		{Kind: api.Plug, Name: "later", Help: "moves the text a state forward", ID: laterKey},
		{Kind: api.Plug, Name: "diff", Help: "shows how the state under the cursor differs from now", ID: diffKey},
		{Kind: api.Plug, Name: "restore", Help: "makes the state under the cursor the newest", ID: restoreKey},
		{Kind: api.Source, Name: "deleted", Help: "the text deleted from the buffer, and puts the one picked", ID: deleted},
		{Kind: api.Operator, Name: "gz", Counts: true, Help: "puts the text a motion or object covers back to what it was before it last changed", ID: undoPart},
		{Kind: api.Plug, Name: "list", Help: "lists the timeline again, with the cursor on the state the text is at", ID: relist},
	}
}

func (m *Module) Init(context.Context, api.Scope) (api.Result, error) { return api.Result{}, nil }

// Call runs a command or a key of the timeline window.
func (m *Module) Call(_ context.Context, id uint32, s api.Scope, args ...int) (api.Result, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	arg := strings.TrimSpace(s.About["args"])
	b := m.source(s)
	switch id {
	case deleted:
		return m.pick(s, b), nil
	case undoPart:
		n, _ := strconv.Atoi(s.About["count"])
		return back(s, b, args[0], args[1], args[2] == 1, n), nil
	case list:
		if s.About["ranged"] == "true" && s.About["title"] == "" {
			first, _ := strconv.Atoi(s.About["first"])
			last, _ := strconv.Atoi(s.About["last"])
			m.src = b
			return m.listPart(s, lineRange(s.Text, first, last)), nil
		}
		m.src, m.parts = b, nil
		return api.Result{Show: m.panel(s.States(b))}, nil
	case relist:
		if m.parts != nil {
			return m.listPart(s, [2]int{m.parts[0].Start, m.parts[0].End}), nil
		}
		states := s.States(m.src)
		at := slices.IndexFunc(states, func(st api.State) bool { return st.Current })
		return api.Result{Show: m.panel(states), Jump: &api.Jump{Line: at + 1}}, nil
	case earlierCmd, laterCmd:
		return travel(s, b, arg, id == laterCmd), nil
	case recoverCmd:
		if i := slices.IndexFunc(s.States(b), func(st api.State) bool { return st.Unsaved }); i >= 0 {
			return api.Result{Travel: &api.Travel{Buffer: b, To: i}}, nil
		}
		return api.Result{Error: "nothing to recover"}, nil
	}
	if id == restoreKey || id == diffKey || id == earlierKey || id == laterKey {
		arg = ""
	}
	i, err := m.state(s, b, arg, args[0])
	if err != nil {
		return api.Result{Error: err.Error()}, nil
	}
	if arg == "" && m.parts != nil {
		return m.part(s, id, i), nil
	}
	switch id {
	case restoreCmd:
		return api.Result{Travel: &api.Travel{Buffer: b, To: i, New: true}}, nil
	case restoreKey:
		return api.Result{Travel: &api.Travel{Buffer: b, To: i, New: true}, Keys: "<Plug>(timeline.list)"}, nil
	case earlierKey, laterKey:
		j := i - 1
		if id == laterKey {
			j = i + 1
		}
		if j < 0 || j >= len(s.States(b)) {
			return api.Result{}, nil
		}
		return api.Result{Travel: &api.Travel{Buffer: b, To: j}, Keys: "<Plug>(timeline.list)"}, nil
	}
	// diff: state i against the one the text is at, or the state after it.
	states := s.States(b)
	j := slices.IndexFunc(states, func(st api.State) bool { return st.Current })
	if _, to, ok := strings.Cut(arg, " "); ok && id == diffCmd {
		if j, err = m.state(s, b, strings.TrimSpace(to), args[0]); err != nil {
			return api.Result{Error: err.Error()}, nil
		}
	}
	x, _ := s.StateText(b, i)
	y, _ := s.StateText(b, j)
	return compare(fmt.Sprintf("[diff %d %d]", i, j), x, y), nil
}

// compare shows the lines that differ between x and y in a window titled
// title.
func compare(title, x, y string) api.Result {
	text := diff.Unified(diff.Lines(strings.Split(x, "\n"), strings.Split(y, "\n")), 3)
	return api.Result{Show: &api.Panel{Unnumbered: true, Title: title, Text: text, Spans: colours(text)}}
}

// lineRange is the lines from the one at first to the one at last, without
// the last line break.
func lineRange(t api.Text, first, last int) [2]int {
	end := t.Len()
	if n := t.LineOf(last) + 1; n < t.Lines() {
		end = t.LineStart(n) - 1
	}
	return [2]int{t.LineStart(t.LineOf(first)), end}
}

// listPart lists the states that changed the lines in r.
func (m *Module) listPart(s api.Scope, r [2]int) api.Result {
	m.parts, _ = s.Trace(m.src, r[0], r[1], true)
	states := s.States(m.src)
	var rows []int
	for _, p := range slices.Backward(m.parts) {
		rows = append(rows, p.State)
	}
	return api.Result{Show: m.show(states, rows, len(rows)-1), Jump: &api.Jump{Line: len(rows)}}
}

// part runs a key of the timeline window on what the listed lines held at
// state i.
func (m *Module) part(s api.Scope, id uint32, i int) api.Result {
	now := m.parts[0]
	was := m.parts[slices.IndexFunc(m.parts, func(p api.Part) bool { return p.State == i })]
	switch id {
	case earlierKey, laterKey:
		return api.Result{Error: "this lists some lines, :timeline with no range moves the text"}
	case diffKey, diffCmd:
		return compare(fmt.Sprintf("[diff %d %d]", i, now.State), was.Text, now.Text)
	}
	t := s.Buffers[m.src].Text
	switch {
	case t == nil || now.End > t.Len() || t.Slice(now.Start, now.End) != now.Text:
		return api.Result{Error: "the text changed since, list its timeline again"}
	case was.Text == now.Text:
		return api.Result{Error: fmt.Sprintf("the lines are already as in state %d", i)}
	}
	edits := shifted(diff.Edits(now.Text, was.Text), now.Start)
	m.parts[0].End = now.Start + len(was.Text)
	return api.Result{Travel: &api.Travel{Buffer: m.src, To: i, New: true, Edits: edits}, Keys: "<Plug>(timeline.list)"}
}

// shifted moves edits by n.
func shifted(edits []api.Edit, n int) []api.Edit {
	for i := range edits {
		edits[i].Start, edits[i].End = edits[i].Start+n, edits[i].End+n
	}
	return edits
}

// back puts [start, end) of buffer b back to what it held n versions before.
func back(s api.Scope, b, start, end int, lines bool, n int) api.Result {
	states := s.States(b)
	parts, whole := s.Trace(b, start, end, lines)
	now := s.Text.Slice(start, end)
	// A version gz put back counts as the one it put back, so gz again goes
	// further. was holds which, oldest first as the parts are newest first.
	was := make([]int, len(parts))
	for i := len(parts) - 1; i >= 0; i-- {
		was[i] = i
		if st := parts[i].State; i+1 == len(parts) || st >= len(states) || !undid(states[st].Label) {
			continue
		}
		for j := was[i+1] + 1; j < len(parts); j++ {
			if parts[j].Text == parts[i].Text {
				was[i] = was[j]
				break
			}
		}
	}
	to, text := 0, now
	for range n {
		next := was[to] + 1
		for next < len(parts) && parts[next].Text == text {
			next = was[next] + 1
		}
		if next >= len(parts) {
			break
		}
		to, text = next, parts[next].Text
	}
	switch {
	case to > 0:
	case whole:
		return api.Result{Error: "no older version of this text"}
	default:
		return api.Result{Error: "its last change reaches past this text, cover more"}
	}
	return api.Result{Edits: shifted(diff.Edits(now, text), start)}
}

// lostMost is how many texts :pick deleted lists.
const lostMost = 1000

// pick lists the text deleted from buffer b, newest first. It leaves out text
// of fewer than 4 characters besides blanks, and text the buffer still holds.
func (m *Module) pick(s api.Scope, b int) api.Result {
	states := s.States(b)
	now := s.Text.Slice(0, s.Text.Len())
	seen, labels := map[string]bool{}, map[string]int{}
	pk := &api.Pick{ID: deleted, Title: "deleted text", Query: s.About["args"]}
	m.lost = nil
	for _, p := range s.Lost(b) {
		body := strings.TrimSpace(p.Text)
		if seen[body] || len([]rune(strings.Join(strings.Fields(body), ""))) < 4 || strings.Contains(now, body) {
			continue
		}
		seen[body] = true
		first, _, _ := strings.Cut(body, "\n")
		label := states[p.State].Time.Format("15:04:05") + "  " + first
		if n := strings.Count(body, "\n"); n > 0 {
			label += fmt.Sprintf("  (%d lines)", n+1)
		}
		if labels[label]++; labels[label] > 1 {
			label += fmt.Sprintf("  #%d", labels[label])
		}
		m.lost = append(m.lost, p.Text)
		pk.Items, pk.Texts = append(pk.Items, label), append(pk.Texts, strings.Trim(p.Text, "\n"))
		if len(m.lost) == lostMost {
			break
		}
	}
	if len(m.lost) == 0 {
		return api.Result{Error: "no deleted text"}
	}
	return api.Result{Pick: pk}
}

// undid reports whether gz made the state label names.
func undid(label string) bool {
	for _, mode := range []string{"V", "v", "<C-v>"} {
		label = strings.TrimPrefix(label, mode)
	}
	return strings.HasPrefix(label, "gz")
}

// source is the buffer a call is about, or the one the timeline lists for
// a call from a window fude wrote, such as the timeline's or a diff's.
func (m *Module) source(s api.Scope) int {
	if s.About["title"] != "" && m.src != 0 {
		return m.src
	}
	b, _ := strconv.Atoi(s.About["buffer"])
	return b
}

// state resolves a state's number from arg, or from the line under the
// cursor in the timeline window when arg is "".
func (m *Module) state(s api.Scope, b int, arg string, cursor int) (int, error) {
	first, _, _ := strings.Cut(arg, " ")
	if first == "" {
		if s.About["title"] != title {
			return 0, errors.New("not in a timeline")
		}
		return m.rows[min(s.Text.LineOf(cursor), len(m.rows)-1)], nil
	}
	i, err := strconv.Atoi(first)
	if err != nil || i < 0 || i >= len(s.States(b)) {
		return 0, fmt.Errorf("no such state: %s", first)
	}
	return i, nil
}

// panel lists every state of the text.
func (m *Module) panel(states []api.State) *api.Panel {
	rows := make([]int, len(states))
	for i := range rows {
		rows[i] = i
	}
	return m.show(states, rows, slices.IndexFunc(states, func(st api.State) bool { return st.Current }))
}

// show lists the states in rows, one a line with its number, time and the
// command that made it. * marks the one on line at, and in a list of every
// state (from N) one that does not follow the one before it.
func (m *Module) show(states []api.State, rows []int, at int) *api.Panel {
	m.rows = rows
	lines := make([]string, len(rows))
	for n, i := range rows {
		mark, st := " ", states[i]
		if n == at {
			mark = "*"
		}
		if i == 0 {
			lines[n] = mark + " 0            the text before any change"
			continue
		}
		lines[n] = fmt.Sprintf("%s %d  %s  %s", mark, i, st.Time.Format("15:04:05"), st.Label)
		if st.Parent != i-1 && len(rows) == len(states) {
			lines[n] += fmt.Sprintf("  (from %d)", st.Parent)
		}
	}
	return &api.Panel{Unnumbered: true, Title: title, Text: strings.Join(lines, "\n"), Keys: keys}
}

// travel runs :earlier or :later. The argument is a count of states, a time
// such as 10s, 5m, 2h or 1d, or a count of writes such as 1f.
func travel(s api.Scope, b int, arg string, later bool) api.Result {
	states := s.States(b)
	cur := slices.IndexFunc(states, func(st api.State) bool { return st.Current })
	if arg == "" {
		arg = "1"
	}
	unit := arg[len(arg)-1]
	n, err := strconv.Atoi(strings.TrimRight(arg, "smhdf"))
	if err != nil || n < 0 {
		return api.Result{Error: "bad count: " + arg}
	}
	target := cur
	switch unit {
	case 's', 'm', 'h', 'd':
		d := time.Duration(n) * map[byte]time.Duration{'s': time.Second, 'm': time.Minute, 'h': time.Hour, 'd': 24 * time.Hour}[unit]
		when := states[cur].Time
		if later {
			// The first state made at least d after this one, or the newest.
			target = len(states) - 1
			for i := cur + 1; i < len(states); i++ {
				if !states[i].Time.Before(when.Add(d)) {
					target = i
					break
				}
			}
		} else {
			// The last state made at least d before this one, or the first.
			target = 0
			for i := 1; i <= cur; i++ {
				if !states[i].Time.After(when.Add(-d)) {
					target = i
				}
			}
		}
	case 'f':
		target = writes(states, cur, n, later)
	default:
		target = cur - n
		if later {
			target = cur + n
		}
	}
	return api.Result{Travel: &api.Travel{Buffer: b, To: max(0, min(target, len(states)-1))}}
}

// writes returns the state n writes back from cur, or forward when later
// is set. Going back from changes made since the last write counts that
// write as the first. Past the newest write it is the newest state.
func writes(states []api.State, cur, n int, later bool) int {
	var saved []int
	for i, st := range states {
		if st.Saved {
			saved = append(saved, i)
		}
	}
	if later {
		i, _ := slices.BinarySearch(saved, cur+1)
		if i+n-1 < len(saved) {
			return saved[i+n-1]
		}
		return len(states) - 1
	}
	i, _ := slices.BinarySearch(saved, cur)
	if i-n < 0 {
		return 0
	}
	return saved[i-n]
}

// colours colours a diff's lines: a removed line in the diff.minus style,
// an added one in diff.plus and a hunk's header dim (B222).
func colours(text string) []api.Span {
	var spans []api.Span
	at := 0
	for line := range strings.Lines(text) {
		body := strings.TrimSuffix(line, "\n")
		style := ""
		switch {
		case strings.HasPrefix(body, "@@"):
			style = "comment"
		case strings.HasPrefix(body, "-"):
			style = "diff.minus"
		case strings.HasPrefix(body, "+"):
			style = "diff.plus"
		}
		if style != "" && body != "" {
			spans = append(spans, api.Span{Start: at, End: at + len(body), Name: style})
		}
		at += len(line)
	}
	return spans
}

func (m *Module) Event(context.Context, string, api.Scope) (api.Result, error) {
	return api.Result{}, nil
}

// Callback puts the deleted text picked, as p does. Text that was whole lines
// goes on lines of its own.
func (m *Module) Callback(_ context.Context, id uint32, s api.Scope) (api.Result, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	i, _ := strconv.Atoi(s.About["picked"])
	if id != deleted || s.About["ok"] != "true" || i < 0 || i >= len(m.lost) {
		return api.Result{}, nil
	}
	text := m.lost[i]
	lines := strings.HasPrefix(text, "\n") || strings.HasSuffix(text, "\n")
	if lines {
		text = strings.TrimSuffix(strings.TrimPrefix(text, "\n"), "\n") + "\n"
	}
	return api.Result{Registers: []api.RegisterText{{Name: "\"", Text: text, Linewise: lines}}, Ex: []string{"normal! p"}}, nil
}

func (m *Module) Work(context.Context, api.Job) (string, error) { return "", nil }

func (m *Module) Close(context.Context) error { return nil }
