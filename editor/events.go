package editor

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/y3owk1n/fude/api"
	"github.com/y3owk1n/fude/core/kernel"
	"github.com/y3owk1n/fude/internal/trace"
	"github.com/y3owk1n/fude/plugin"
)

// event is something a plugin may subscribe to, about a buffer. detail is
// what the event's name carries after a space, such as the new mode. An
// event with no name is a callback the plugin asked for, run by its id.
type event struct {
	name, detail string
	buf          *buffer
	id           uint32
	extra        api.Context // what a callback's context adds, such as a job's output
	start, end   int         // the range buffer.changed covers, in the text after it
	save         *saving     // the write that waits for this event, or nil (B282)
	from         *Session    // the session whose call asked for this callback or made this event, or nil
}

// listener holds the events one plugin has yet to hear, which it hears one at
// a time, off the editor loop. An event of a name and buffer it has yet to
// hear replaces the older one, so a plugin that falls behind hears the newest
// state only (B57). Only the loop touches it.
type listener struct {
	e        *Session // what its callbacks read as when no session asked for them
	p        api.Module
	pending  []event
	handling bool // its plugin has an event whose answer has yet to apply
	// ctx ends when the plugin unloads, which stops its jobs.
	ctx     context.Context
	stop    context.CancelFunc
	streams map[uint32]*stream // by id, its stream jobs that run
}

// answers are what plugins made of the events they heard, until the next
// turn applies them.
type answers struct {
	mu     sync.Mutex
	got    []*answer
	queued bool // a turn is queued
}

// answer is what l's plugin made of ev, which read t while the open buffers
// were at the versions seen.
type answer struct {
	l     *listener
	ev    event
	scope api.Scope // what the plugin reads
	t     kernel.Snapshot
	seen  map[int]kernel.Version
	res   api.Result
	err   error
}

// round is the events of one turn. Most handlers take less time than starting
// a goroutine, so one goroutine runs them all unless they are slow.
type round struct {
	asked []*answer
	next  atomic.Int32 // the first of asked no goroutine took
}

// patience is how long a goroutine works on a round before another one starts
// on it.
const patience = time.Millisecond

// stream is a stream job that runs. It holds what ends the job and, for a
// fed one, where the text sent to it goes (B385).
type stream struct {
	ctx  context.Context
	stop context.CancelFunc
	feed chan string
	last chan struct{} // closed once the text sent last is handed over, nil before any
}

// send hands text to the stream's Work after what was sent before it,
// without the loop waiting for Work to take it.
func (s *stream) send(text string) {
	prev, done := s.last, make(chan struct{})
	s.last = done
	go func() {
		defer close(done)
		if prev != nil {
			select {
			case <-prev:
			case <-s.ctx.Done():
				return
			}
		}
		select {
		case s.feed <- text:
		case <-s.ctx.Done():
		}
	}()
}

// emit tells every plugin subscribed to name of b.
func (ed *Editor) emit(name, detail string, b *buffer) {
	ed.emitTo(event{name: name, detail: detail, buf: b})
}

// emit tells every plugin subscribed to name of b. The plugin hears it as
// this session's (B332).
func (e *Session) emit(name, detail string, b *buffer) {
	e.emitTo(event{name: name, detail: detail, buf: b, from: e})
}

// emitTo tells every plugin subscribed to ev's name of it, and returns how
// many it told.
func (ed *Editor) emitTo(ev event) int {
	told := 0
	for _, l := range ed.listeners {
		if !slices.Contains(l.p.Subscribed(), ev.name) {
			continue
		}
		l.put(ev, func(ev, _ event) event { return ev })
		told++
	}
	return told
}

// Idle reports whether no module or plugin work is under way: no event or
// callback waits for one or runs in it, no plugin load, job, timer or
// request one started has yet come back to the loop, nor the end of a
// program that closing its buffer stopped, and no timeline log has records
// to write. A terminal or a language server that keeps running does not
// count. A test waits for it before it checks that something did
// not happen, or before it opens a file again as after a crash.
func (ed *Editor) Idle() bool {
	if len(ed.queue) > 0 || ed.working > 0 {
		return false
	}
	for _, b := range ed.bufs {
		if b.log != nil && b.log.Busy() {
			return false
		}
	}
	for _, l := range ed.listeners {
		if l.handling || len(l.pending) > 0 {
			return false
		}
	}
	return true
}

// add puts ev, such as a callback, last in what l's plugin has yet to hear.
func (l *listener) add(ev event) { l.put(ev, nil) }

// detailed are the events whose detail says which thing happened, not the
// newest state, so one never stands for another.
var detailed = []string{"lsp.attached", "lsp.detached", "lsp.refresh", "option.set"}

// put adds ev to what l's plugin has yet to hear, and queues a turn. With
// merge, a waiting event of the same name about the same buffer is replaced
// by what merge returns for ev and it.
func (l *listener) put(ev event, merge func(ev, old event) event) {
	same := func(o event) bool {
		return o.name == ev.name && o.buf == ev.buf && (o.detail == ev.detail || !slices.Contains(detailed, ev.name))
	}
	if i := slices.IndexFunc(l.pending, same); merge != nil && i >= 0 {
		l.pending[i] = merge(ev, l.pending[i])
	} else {
		l.pending = append(l.pending, ev)
	}
	l.e.queueTurn()
}

// changed tells every plugin subscribed to buffer.changed of edits to b,
// with the range they cover in the text after them. An older change the
// plugin has yet to hear of moves through edits, and the range covers both
// (B183).
func (ed *Editor) changed(b *buffer, edits []kernel.Edit) {
	if len(edits) == 0 {
		return
	}
	start, end := edits[0].Start, moved(edits, edits[len(edits)-1].End)
	for _, l := range ed.listeners {
		if !slices.Contains(l.p.Subscribed(), "buffer.changed") {
			continue
		}
		l.put(event{name: "buffer.changed", buf: b, start: start, end: end}, func(ev, old event) event {
			ev.start, ev.end = min(ev.start, moved(edits, old.start)), max(ev.end, moved(edits, old.end))
			return ev
		})
	}
}

// moved returns where pos, in the text before edits, is after them. A
// position inside an edit's range goes to the end of its new text.
func moved(edits []kernel.Edit, pos int) int {
	d := 0
	for _, e := range edits {
		switch {
		case pos < e.Start:
			return pos + d
		case pos <= e.End:
			return e.Start + d + len(e.Text)
		}
		d += len(e.Text) - (e.End - e.Start)
	}
	return pos + d
}

// listen returns p's listener, making it the first time.
func (e *Session) listen(p api.Module) *listener {
	if l := e.listeners[p]; l != nil {
		return l
	}
	l := &listener{e: e, p: p, streams: map[uint32]*stream{}}
	l.ctx, l.stop = context.WithCancel(context.Background())
	e.listeners[p] = l
	return l
}

// queueTurn queues a turn, unless one is queued already.
func (ed *Editor) queueTurn() {
	ed.answers.mu.Lock()
	queued := ed.answers.queued
	ed.answers.queued = true
	ed.answers.mu.Unlock()
	if queued {
		return
	}
	select {
	case ed.queue <- ed.due:
	default:
		// Only the loop empties the queue, so it must not wait here for room.
		go func() { ed.queue <- ed.due }()
	}
}

// turn applies the answers that came since the last turn. When none did, it
// hands each plugin that is free its next event. One turn serves every
// plugin, so the loop does not wake for each plugin that hears of a key.
func (ed *Editor) turn() {
	ed.answers.mu.Lock()
	got := ed.answers.got
	ed.answers.got, ed.answers.queued = nil, false
	ed.answers.mu.Unlock()
	ed.still = true
	if len(got) == 0 {
		ed.handOut()
		return
	}
	for _, a := range got {
		// An unloaded plugin's answer is dropped.
		if a.l.handling = false; ed.listeners[a.l.p] != a.l {
			continue
		}
		e := a.l.asker(a.ev)
		if a.err == nil && a.ev.save == nil && e.same(a.l.p, a.res) {
			e.notice()
			continue
		}
		ed.still = false
		e.handled(a.l.p, a.ev, a.err, a.t, a.seen, a.res)
	}
	// The next events wait for a turn of their own, so a key typed by then
	// calls a plugin that is not in the middle of one.
	for _, l := range ed.listeners {
		if len(l.pending) > 0 {
			ed.queueTurn()
			return
		}
	}
}

// handOut hands each plugin that is free its next event, with the text and
// all else it reads as they are now. The plugins share the parts of the scope
// that are the same for all of them.
func (ed *Editor) handOut() {
	type about struct {
		e *Session
		b *buffer
	}
	scopes := map[about]api.Scope{}
	var seen map[int]kernel.Version
	r := &round{}
	for _, l := range ed.listeners {
		if l.handling {
			continue
		}
		// Drop what is about a buffer closed since, but that it closed
		// (B331).
		for len(l.pending) > 0 && !slices.Contains(ed.bufs, l.pending[0].buf) && l.pending[0].name != "buffer.closed" {
			l.pending = l.pending[1:]
		}
		if len(l.pending) == 0 {
			continue
		}
		ev := l.pending[0]
		l.pending, l.handling = l.pending[1:], true
		// A callback reads as the session that asked for it (B247).
		e := l.asker(ev)
		t := ev.buf.text.Snapshot()
		shared, ok := scopes[about{e, ev.buf}]
		if !ok {
			shared = e.sharedScope(ev.buf, t)
			scopes[about{e, ev.buf}] = shared
		}
		if seen == nil {
			seen = e.versions()
		}
		scope := e.scopeFor(l.p, ev.buf, shared)
		e.hinted(l.p, &scope)
		if len(ev.extra) > 0 {
			scope.About = maps.Clone(scope.About)
			maps.Copy(scope.About, ev.extra)
		}
		r.asked = append(r.asked, &answer{l: l, ev: ev, scope: scope, t: t, seen: seen})
	}
	if len(r.asked) > 0 {
		go ed.work(r)
	}
}

// work runs the handlers of r that no goroutine took, then queues a turn to
// apply the answers. While a handler is slow, another goroutine runs the ones
// after it.
func (ed *Editor) work(r *round) {
	if int(r.next.Load()) < len(r.asked) {
		defer time.AfterFunc(patience, func() { ed.work(r) }).Stop()
	}
	for {
		i := int(r.next.Add(1)) - 1
		if i >= len(r.asked) {
			break
		}
		ed.hear(r.asked[i])
	}
	ed.queueTurn()
}

// hear runs the plugin's handler for a's event.
func (ed *Editor) hear(a *answer) {
	p, name, scope := a.l.p, a.ev.name, a.scope
	if a.ev.detail != "" {
		name += " " + a.ev.detail
	}
	if a.ev.name == "buffer.changed" {
		name += fmt.Sprintf(" %d %d", a.ev.start, a.ev.end)
	}
	at := time.Now()
	if a.ev.name == "" {
		a.res, a.err = p.Callback(context.Background(), a.ev.id, scope)
		trace.Since(kind(p), fmt.Sprintf("%s ran callback #%d", p.Name(), a.ev.id), at, a.err)
	} else {
		a.res, a.err = p.Event(context.Background(), name, scope)
		trace.Since(kind(p), p.Name()+" heard "+name, at, a.err)
	}
	scope.Done()
	ed.answers.mu.Lock()
	ed.answers.got = append(ed.answers.got, a)
	ed.answers.mu.Unlock()
}

// Still reports, once, whether the work Queue gave last changed nothing a
// frontend shows, so its frame can be skipped.
func (ed *Editor) Still() bool {
	still := ed.still
	ed.still = false
	return still
}

// same reports whether res, an answer of p's, would change nothing. A module
// that hears each move of the cursor usually answers with the guides or pins
// the window already has.
func (e *Session) same(p api.Module, res api.Result) bool {
	// What a plugin wrote shows in the buffers open on it (B587).
	if _, ok := p.(*plugin.Plugin); ok {
		return false
	}
	for _, s := range e.sessions {
		for _, w := range s.windows() {
			if starts, ok := res.Pins[w.id]; ok && (w.pins.buf != w.buf || !slices.Equal(starts, w.pins.starts)) {
				return false
			}
			if lines, ok := res.Guides[w.id]; ok && (w.guides.buf != w.buf || !maps.EqualFunc(lines, w.guides.lines, slices.Equal)) {
				return false
			}
		}
	}
	res.Pins, res.Guides = nil, nil
	for id, s := range res.SessionLeft {
		if on, err := e.buffer(id); err != nil || e.ownLeft[p][on] != s {
			return false
		}
	}
	res.SessionLeft = nil
	return reflect.ValueOf(res).IsZero()
}

// versions is the version of each open buffer's text, by id.
func (e *Session) versions() map[int]kernel.Version {
	out := make(map[int]kernel.Version, len(e.bufs))
	for _, b := range e.bufs {
		out[b.id] = b.text.Snapshot().Version()
	}
	return out
}

// asker is the session that asked for the callback ev, while it is still
// here, or else the one l began in (B247).
func (l *listener) asker(ev event) *Session {
	if ev.from != nil && slices.Contains(l.e.sessions, ev.from) {
		return ev.from
	}
	return l.e
}

// handled does what p asked for when it heard ev at t, with the other
// buffers at the versions seen. Its edits and decorations apply only to
// the text it read, and an event about the newer text follows when it
// changed since. Nothing applies to a closed buffer. A result for a write
// that ran out of waiting is dropped (B282).
func (e *Session) handled(p api.Module, ev event, err error, t kernel.Snapshot, seen map[int]kernel.Version, res api.Result) {
	b := ev.buf
	// Drop the edits to another buffer that changed after the event read it
	// (B342).
	res.Edits = slices.DeleteFunc(slices.Clone(res.Edits), func(ed api.Edit) bool {
		o := slices.IndexFunc(e.bufs, func(o *buffer) bool { return o.id == ed.Buffer && o != b })
		return o >= 0 && e.bufs[o].text.Snapshot().Version() != seen[ed.Buffer]
	})
	if s := ev.save; s != nil {
		if s.done {
			return
		}
		e.inSave = s
		defer func() {
			e.inSave = nil
			s.handledOne(e)
		}()
	}
	switch {
	case !slices.Contains(e.modules, p):
	case err != nil:
		e.unload(p, err)
	case !slices.Contains(e.bufs, b):
		// Of what a closed buffer's event asks, only what is not about the
		// buffer applies (B331).
		e.decorate(p, b, api.Result{Tabs: res.Tabs, Log: res.Log, Message: res.Message})
	case b.text.Snapshot().Version() == t.Version():
		e.result(p, b, t, res)
		// The keys it queued, such as the finder's, keep its message.
		msg := e.message
		e.feedLater()
		e.message = cmp.Or(e.message, msg)
	default:
		e.result(p, b, t, stale(res, b.text, t.Version()))
	}
}

// stale returns what of res applies when the text changed after res read
// it at version from. Its edits, what it selected, its pins and guides, and
// a jump on that text go. Its decorations on that text move with the edits
// made since, as their marks would have. A decoration whose text an edit
// replaced goes too (B153, B291, B379).
func stale(res api.Result, text *kernel.Buffer, from kernel.Version) api.Result {
	res.Edits, res.Selected, res.Apply, res.Pins, res.Guides = nil, nil, nil, nil, nil
	var decorate []api.Decoration
	for _, d := range res.Decorate {
		if d.Buffer == 0 {
			// A fold's start stays at its line's start, as decorate sets it.
			g := kernel.Right
			if d.Fold {
				g = kernel.Left
			}
			start, ok1 := text.Map(d.Start, from, g)
			end, ok2 := text.Map(d.End, from, kernel.Left)
			if !ok1 || !ok2 {
				continue
			}
			d.Start, d.End = start, end
		}
		decorate = append(decorate, d)
	}
	res.Decorate = decorate
	if res.Jump != nil && res.Jump.Path == "" && res.Jump.Buffer == 0 {
		res.Jump = nil
	}
	return res
}
