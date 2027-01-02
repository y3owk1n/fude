// Package vim is a vim grammar state machine. The host feeds it keys, and it
// reads and edits the host's text through Host.
//
// The machine owns modes, counts, operators, motions, text objects,
// registers, dot repeat, macros, search and the ex commands that edit text.
// The host owns the text, its undo history, files, windows and what shows
// on screen. The machine starts no goroutines, does no I/O and reads no
// clock. A host drives it from one goroutine with Feed. When Waiting
// reports keys that wait for more, the host calls Timeout after its delay.
//
// A host can keep its text in the kernel of github.com/y3owk1n/fude/core.
// The kernel's Snapshot is a Text as it is, and kernel.Edit(e) converts an
// Edit.
package vim

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Text is the host's text. Positions are byte offsets, and lines count from
// 0. A Text that also has AppendSlice, which is Slice into a buffer the
// caller reuses, lets a search read it without garbage. One with
// Chunks(start, end int) iter.Seq[string], which yields its text in the
// pieces it holds, lets a walk of a long line read it without a copy. One
// with LineEnd(pos int) int, which returns the end of the line holding pos
// before its newline, lets a motion find it without a scan of its own.
type Text interface {
	Len() int
	Slice(start, end int) string
	Lines() int
	LineStart(line int) int
	LineOf(pos int) int
}

// Edit replaces [Start, End) with Text.
type Edit struct {
	Start, End int
	Text       string
}

// ErrNoStep is what Host's Undo and Redo return at the end of the history.
var ErrNoStep = errors.New("no step to move to")

// Host owns the text, the cursor and the undo history. Edits between
// BeginGroup and EndGroup are one undo step, and groups nest. Undo and Redo
// return where the step's text starts and the cursor from before the step,
// or ErrNoStep when there is no step to move to. A host embeds Defaults for
// the methods it has no use for.
type Host interface {
	Text() Text
	Cursor() int
	SetCursor(pos int)
	// Apply makes edits, sorted and apart, at offsets in the text before
	// them. label is the keys of the command. It makes all of them, or none
	// and returns an error.
	Apply(edits []Edit, label string) error
	BeginGroup()
	EndGroup()
	// Unhandled gets what the machine leaves to the host: an ex line such as
	// ":w", and a <C-w> key with its count, such as "2<C-w>+". An error it
	// returns is the command's failure, which stops what ran it, such as a
	// macro or :g.
	Unhandled(keys string) error
	Undo() (start, cursor int, err error)
	Redo() (start, cursor int, err error)
	Clipboard() (string, error) // the system clipboard, the "+ and "* register
	SetClipboard(text string) error
	// SetMark keeps a mark that moves with edits, staying after text
	// inserted at it. Names are mark letters, or runes from OwnMarks up,
	// which the machine uses for its own marks. DeleteMark unsets one. A to
	// Z are file marks, one each across every text, which Mark finds only
	// in the text that holds it. ShowMark shows the text that holds file
	// mark name, and reports whether one does.
	SetMark(name rune, pos int)
	Mark(name rune) (int, bool)
	DeleteMark(name rune)
	ShowMark(name rune) bool
	// FileName is the name of the text's file, which the register % holds,
	// or "" for none.
	FileName() string
	// Viewport returns the first line shown, how many rows fit and how wide
	// they are, or math.MaxInt wide when lines do not wrap.
	Viewport() (top, height, width int)
	SetTop(top int)
	// Sideways returns the first screen column shown and how many columns
	// show, for a view whose lines do not wrap. It returns 0 columns when it
	// does not know. SetLeft makes left the first column shown.
	Sideways() (left, cols int)
	SetLeft(left int)
	// These keep the jumplist and changelist. PushJump records where a jump
	// leaves from. Jump and Change move n entries back, or forward when n is
	// negative, and report false at either end. A jump may change buffers.
	PushJump(pos int)
	Jump(n int) bool
	Change(n int) bool
	// Step moves n states later on the timeline in the order they were made,
	// across branches, or earlier when n is negative. It returns where the
	// last change it made starts, or false at either end.
	Step(n int) (int, bool)
	IndentWidth() int // the columns >, <, <C-t> and <C-d> shift by
	TabWidth() int    // the columns a tab shows as
	// Fold returns the first and last line of the closed fold that holds
	// line, or line twice outside one. j and k pass over a closed fold as
	// one line, and a linewise command takes all of it (B223).
	Fold(line int) (first, last int)
	// Match returns the start and end of the first word or tag at or after
	// pos on its line, such as an if, and of the one % goes to from it, such
	// as its end. It is false when a bracket comes first or nothing does
	// (B611).
	Match(pos int) (from, to [2]int, ok bool)
	// Function returns where the next function after pos starts, or with end
	// its last character, for ]m and ]M. With back it is the one before
	// (B612).
	Function(pos int, end, back bool) (int, bool)
	// Shown returns the inlines the window shows on the text from start to
	// end, which gj and gk count as the window draws them (B295).
	Shown(start, end int) []Inline
	// WordWrap reports whether the window's rows end after a space that
	// fits, as WordRows breaks them, which gj and gk count by.
	WordWrap() bool
	// Hang returns the columns the rows after the first of the line at
	// start begin with, as Hang gives them, which gj and gk count (B489).
	Hang(start int) int
	// RowFrom returns where a row of the line at start that the window
	// shows begins, at or before pos, or without wrap any cluster there,
	// and the display column it begins at, so gj and gk count from there in
	// place of the line's start.
	RowFrom(start, pos int) (from, col int)
	// Goal returns how far along its line pos is, in the host's own units
	// such as pixels, or false to keep the display column. j and k keep
	// that value and aim for it (B609). A host answers it for every pos
	// from 0 to Len, or for none.
	Goal(pos int) (int, bool)
	// AtGoal returns the cluster of the line at start nearest goal, as
	// Goal measures it, or start on an empty line.
	AtGoal(start, goal int) int
	// Editable returns why the text may not change, or nil. A key that
	// would start insert or replace mode returns that reason and stays in
	// normal mode (B302).
	Editable() error
}

// OwnMarks is the first of the mark names the machine keeps for itself,
// which a host never lists.
const OwnMarks = 0xF0000

// Defaults is the part of a Host a host may leave out by embedding it. It
// has no undo history, jumps, changes or system clipboard, ignores what
// reaches Unhandled, shows a tab as Tabstop columns, indents by as many and
// has no folds, sideways view, file name or other texts to show. A host
// then writes Text, Cursor, SetCursor, Apply, SetMark, Mark, DeleteMark,
// Viewport and SetTop.
type Defaults struct{}

func (Defaults) BeginGroup()                          {}
func (Defaults) EndGroup()                            {}
func (Defaults) Unhandled(string) error               { return nil }
func (Defaults) Undo() (int, int, error)              { return 0, 0, ErrNoStep }
func (Defaults) Redo() (int, int, error)              { return 0, 0, ErrNoStep }
func (Defaults) Step(int) (int, bool)                 { return 0, false }
func (Defaults) PushJump(int)                         {}
func (Defaults) Jump(int) bool                        { return false }
func (Defaults) Change(int) bool                      { return false }
func (Defaults) IndentWidth() int                     { return Tabstop }
func (Defaults) TabWidth() int                        { return Tabstop }
func (Defaults) Fold(line int) (int, int)             { return line, line }
func (Defaults) Sideways() (int, int)                 { return 0, 0 }
func (Defaults) FileName() string                     { return "" }
func (Defaults) SetLeft(int)                          {}
func (Defaults) Shown(int, int) []Inline              { return nil }
func (Defaults) WordWrap() bool                       { return false }
func (Defaults) Hang(int) int                         { return 0 }
func (Defaults) RowFrom(start, _ int) (int, int)      { return start, 0 }
func (Defaults) Goal(int) (int, bool)                 { return 0, false }
func (Defaults) AtGoal(start, _ int) int              { return start }
func (Defaults) Match(int) (from, to [2]int, ok bool) { return from, to, false }
func (Defaults) Function(int, bool, bool) (int, bool) { return 0, false }
func (Defaults) Editable() error                      { return nil }
func (Defaults) ShowMark(rune) bool                   { return false }
func (Defaults) Clipboard() (string, error)           { return "", errNoClipboard }
func (Defaults) SetClipboard(string) error            { return errNoClipboard }

var errNoClipboard = errors.New("there is no system clipboard")

// Mode is normal, insert, command line, visual or replace.
type Mode int

const (
	Normal Mode = iota
	Insert
	Cmdline
	Visual
	Replace
)

// Machine turns keys into cursor moves and edits.
type Machine struct {
	h       Host
	mode    Mode
	label   string
	line    string
	lineAt  int // the cursor in line, in bytes
	count   int
	op      string // d, c or y waiting for a motion
	opCount int
	times   int  // the count of the last operator that keeps its own
	reg     rune // the register named with ", or 0
	before  int  // the count typed before ", which the one after multiplies
	regs    map[rune]register
	shown   []Key // the keys of the command being typed, for Shown
	// pending is g, f, t, F, T, ", q, @ or a text object's i or a, or in
	// insert mode <C-r>, <C-v> or <C-k>. spell is the keys typed after <C-v>
	// or <C-k> so far.
	pending Key
	spell   string
	find    string // the last f, t, F or T and its character
	wrapped bool   // the motion just made went back over a line break, which an operator keeps
	force   string // v, V or <C-v> typed after an operator, which forces its motion's kind
	want    int    // the column j and k aim for
	wantSet bool

	// Dot repeat: the keys of the change being made and the last one.
	keys     []Key
	counted  bool // the key just fed was a count digit or a register prefix
	changed  bool
	dotCount int
	dotReg   rune
	dot      change

	// Macros.
	recording rune // the register being recorded into, or 0
	macro     []Key
	stroke    stroke   // the command being typed, for :macro
	strokes   []stroke // the commands typed before it, oldest first
	executed  rune     // the register @@ replays
	beep      bool     // a motion failed, which stops a running macro
	depth     int      // nested replays, to stop runaway recursion

	// Visual mode.
	visual     Key // v, V or <C-v>
	anchor     int // the end of the selection the cursor is not on
	lastVisual Key // the kind of the last selection, for gv

	anchorFirst bool
	blockInsert *blockInsert
	replaced    []string // what each key typed in replace mode overwrote

	// Command line and search.
	confirm *confirming // a :s c asking about its matches
	prompt  string      // :, / or ?
	// The command lines and searches entered, oldest first, by : and /, and
	// the one <Up> and <Down> recalled with the text typed before them.
	history    map[string][]string
	recalled   int
	recalling  bool
	recallFrom string
	back       Mode    // the mode a search returns to
	searchFrom int     // where the search being typed starts, which <C-g> and <C-t> move
	typed      []found // where the search being typed went for each pattern on the way to its own
	search     struct {
		pattern string
		forward bool
		offset  string // e, s or b with a count, or a count of lines, as /pat/e+1 gives
		typed   bool   // the pattern came from the keys, not the text as * takes it
	}
	hl                    bool                    // matches of the last search are highlighted
	res                   map[patternKey]*pattern // compiled patterns, as a search and a :s preview take turns
	ignoreCase, smartCase bool
	speller               *speller // spells the text patterns match, when the host folds it
	noWrapScan            bool     // searches stop at the ends of the text
	clipboard             bool     // commands without a register use the host's clipboard too
	flash                 [2]int   // what the last key yanked or put, empty when nothing
	flashes               [][2]int // the same at the multicursors
	flashPut              bool     // the last key put it, not yanked it
	expandTab             bool     // indents are spaces only
	textWidth             int      // the column typing past breaks the line at, or 0
	virtualEdit           string   // where the cursor may go past a line's end: block, all or onemore
	past, pastAt          int      // the columns past its line's end the cursor shows while it is at pastAt (B490)
	pad                   int      // the blanks the first text typed in insert mode goes after (B490)
	abbrevs               map[string]string
	asTyped               bool // insert mode types each key as it is (B323)
	wait                  *charWait
	lastRep               string // the previous replacement, for ~
	lastSub               struct{ pattern, rep, flags string }
	msg                   string

	// Insert mode.
	insStart   int  // where typing began, the limit of <C-w> and <C-u>
	insCount   int  // the count the insert began with, which <Esc> types the text that many times
	autoIndent bool // the line's indent came from autoindent and is untouched
	oneshot    bool // <C-o> is running one normal command
	armed      bool // that command has begun
	ended      int  // the line <C-o> was typed at the end of, or -1
	insFresh   bool // no change made since typing began or an arrow moved

	// U: the text of the line lineMark marks, from before its latest
	// changes, the cursor's column then, and the file the line is in.
	uLine, uFile string
	uCol         int

	// Keymaps.
	maps  Keymaps
	local *Keymaps // a kind of buffer's mappings, over maps
	held  []Key    // typed keys that start a longer mapping
	ahead int      // how many of held insert mode typed already (B229)

	objects map[string]func(Text, int, int) (int, int, bool) // text objects the host added
	ops     map[string]hostOperator                          // operators the host added
	cmds    map[string]func(Text, int, int) ([]Edit, string) // commands the host added
	keyed   map[Mode]map[string]keyedCommand                 // commands the host added by their keys

	selector func(Text, string, int, int) ([][2]int, error) // what :select asks
	multi    string                                         // the pattern <C-n> places cursors at (B232)
	multiAt  int                                            // where the match <C-n> selected last ends

	// Cursors (B392).
	cursors   []*context // lowest first
	free      []int      // the ids of removed cursors, for new ones
	ids       int        // the most ids given out at once
	written   map[rune]bool
	last      int  // how many marks from lastMark hold the cursors <C-l> removed
	follow    bool // motions move every cursor (B396)
	inner     int  // replays of ., macros and ex commands, whose keys are not commands of their own
	cascading bool // a command runs at the cursors
	// The command typed while cursors are placed: its keys, the state it
	// began in, the cursors where the cursor was, and what it did.
	stepping, grouped            bool
	step                         []Key
	from                         state
	with                         []*context
	edited, operated, went, once bool
}

// change is the last change, for dot repeat.
type change struct {
	count int
	reg   rune
	keys  []Key
}

// New returns a machine in normal mode.
func New(h Host) *Machine { return &Machine{h: h} }

// Mode returns the current mode.
func (m *Machine) Mode() Mode { return m.mode }

// Line returns the command line being typed, with its prompt.
func (m *Machine) Line() string { return m.prompt + m.line }

// SetLine replaces the command line being typed after its prompt, as
// completion does.
func (m *Machine) SetLine(s string) { m.line, m.lineAt = s, len(s) }

// Flash returns the text the last key yanked or put, at the cursor and at
// each multicursor, lowest first, and whether it put it. It returns none
// when the key did neither (B139).
func (m *Machine) Flash() (spans [][2]int, put bool) {
	if m.flash[1] > m.flash[0] {
		spans = append(spans, m.flash)
	}
	spans = append(spans, m.flashes...)
	slices.SortFunc(spans, func(a, b [2]int) int { return a[0] - b[0] })
	return spans, m.flashPut
}

// LineCursor returns where the cursor is in Line, in bytes.
func (m *Machine) LineCursor() int { return len(m.prompt) + m.lineAt }

// Message returns what the last key has to tell the user, or "".
func (m *Machine) Message() string { return m.msg }

// Recording returns the register a macro is being recorded into, or 0.
func (m *Machine) Recording() rune { return m.recording }

// Saved is the text a register holds, and whether it is whole lines or one
// line for each line of a block.
type Saved struct {
	Text            string
	Linewise, Block bool
}

// Registers returns what every register holds, by name, but the
// clipboard's, which Register reads.
func (m *Machine) Registers() map[rune]Saved {
	out := make(map[rune]Saved, len(m.regs))
	for name, r := range m.regs {
		out[name] = Saved{r.text, r.linewise, r.block}
	}
	for _, name := range "/%" {
		if r, ok, _ := m.fetch(name); ok {
			out[name] = Saved{Text: r.text}
		}
	}
	return out
}

// SetRegister puts s in register name, as a yank into it would. "+ and
// "* are the host's clipboard.
func (m *Machine) SetRegister(name rune, s Saved) error {
	if name == '+' || name == '*' {
		return m.h.SetClipboard(s.Text)
	}
	if m.regs == nil {
		m.regs = map[rune]register{}
	}
	m.regs[unicode.ToLower(name)] = register{s.Text, s.Linewise, s.Block}
	return nil
}

// SetSearch makes pattern the last search, which n finds, going forward or
// back, and highlights its matches.
func (m *Machine) SetSearch(pattern string, forward bool) {
	m.search.pattern, m.search.forward, m.search.offset, m.search.typed, m.hl = pattern, forward, "", false, true
}

// Search returns the last search's pattern, "" before any, and whether it
// went forward.
func (m *Machine) Search() (string, bool) { return m.search.pattern, m.search.forward }

// History returns the lines entered with prompt, : or /, oldest first.
func (m *Machine) History(prompt string) []string { return slices.Clone(m.history[prompt]) }

// SetHistory makes lines, oldest first, the lines entered with prompt.
func (m *Machine) SetHistory(prompt string, lines []string) {
	if m.history == nil {
		m.history = map[string][]string{}
	}
	m.history[prompt] = slices.Clone(lines)
}

// Register returns the text in register name, or false when it is empty,
// and the error reading the clipboard for "+ and "*.
func (m *Machine) Register(name rune) (string, bool, error) {
	r, ok, err := m.fetch(name)
	return r.text, ok && err == nil, err
}

// fetch returns register name, or false when it is empty. "+ and "* are the
// host's clipboard, linewise when its text ends in a line break.
func (m *Machine) fetch(name rune) (register, bool, error) {
	switch name {
	case '+', '*':
		text, err := m.h.Clipboard()
		return register{text: text, linewise: strings.HasSuffix(text, "\n")}, text != "", err
	case '/':
		return register{text: m.search.pattern}, m.search.pattern != "", nil
	case '%':
		name := m.h.FileName()
		return register{text: name}, name != "", nil
	}
	r, ok := m.regs[unicode.ToLower(name)]
	return r, ok, nil
}

// keep puts text in register name, one that only the machine writes. .
// holds the text last typed in insert mode and : the last command line.
func (m *Machine) keep(name rune, text string) {
	if m.regs == nil {
		m.regs = map[rune]register{}
	}
	m.regs[name] = register{text: text}
}

// Feed handles one key. It returns the host's error if an edit fails.
func (m *Machine) Feed(k Key) error {
	defer m.show(k)
	m.beep, m.msg, m.flash, m.flashes = false, "", [2]int{}, nil
	if where := m.virtualWhere(); m.mode == Normal && where != "all" && where != "onemore" {
		// The host's own edits, such as another client's, can leave the
		// cursor past the end of its line, which VirtualEdit may allow.
		m.h.SetCursor(clamp(m.h.Text(), m.h.Cursor()))
	}
	if m.recording != 0 {
		if k == "q" && m.idle() && len(m.held) == 0 {
			m.stopRecording()
			m.stroke = stroke{}
			return nil
		}
		m.macro = append(m.macro, k)
	}
	defer m.logKey(k, m.recording)
	return m.press(k)
}

// feed handles one key, from the user or a replay, and keeps the keys of the
// last change for dot repeat.
func (m *Machine) feed(k Key) error {
	if m.confirm != nil {
		return m.confirmKey(k)
	}
	user := m.inner == 0 && !m.cascading
	if user && !m.stepping && len(m.cursors) > 0 {
		m.beginStep()
	}
	if user && m.stepping {
		m.step = append(m.step, k)
	}
	if m.idle() {
		m.keys, m.changed = m.keys[:0], false
	}
	m.counted = false
	if a, ok := arrows[k]; ok && (m.mode == Normal || m.mode == Visual) && m.pending == "" {
		k = a
	}
	// A selection's own counts and registers replay where they were typed.
	selecting := m.mode == Visual
	var err error
	switch m.mode {
	case Insert, Replace:
		err = m.insert(k)
	case Cmdline:
		err = m.cmdline(k)
	default:
		err = m.normal(k)
	}
	if !m.counted || selecting {
		m.keys = append(m.keys, k)
	}
	if m.idle() && m.changed {
		m.dot = change{m.dotCount, m.dotReg, slices.Clone(m.keys)}
		m.changed = false
	}
	// <C-o> returns to insert mode once its command is done. A command that
	// enters insert mode ends <C-o>. A visual command returns to insert mode
	// when visual mode ends, and a command line once it is done.
	switch {
	case m.oneshot && m.mode != Normal:
		m.oneshot = m.mode == Visual || m.mode == Cmdline
	case m.oneshot && m.idle() && m.armed:
		m.pastEnd()
		m.oneshot, m.mode = false, Insert
		m.h.BeginGroup()
		m.insStart, m.insFresh = m.h.Cursor(), true
	case m.oneshot && m.idle():
		m.armed = true
	}
	if user && m.stepping && m.resting() {
		if e := m.endStep(); err == nil {
			err = e
		}
	}
	return err
}

// resting reports whether a command is done, which is when the machine is
// idle, or in insert or visual mode with no key awaited.
func (m *Machine) resting() bool {
	switch m.mode {
	case Insert, Replace:
		return m.pending == "" && m.wait == nil
	case Visual:
		return m.pending == "" && m.op == "" && m.count == 0 && m.reg == 0 && m.wait == nil
	}
	return m.idle()
}

// Shown returns the keys of the command being typed, or "" between
// commands (B38).
func (m *Machine) Shown() string {
	var b strings.Builder
	for _, k := range m.shown {
		b.WriteString(string(k))
	}
	return b.String()
}

// show keeps k for Shown while a command is being typed in normal or visual
// mode, and forgets the keys once it is done.
func (m *Machine) show(k Key) {
	typing := m.pending != "" || m.op != "" || m.count > 0 || m.reg != 0 || len(m.held) > 0 || m.wait != nil
	if !typing || m.mode == Insert || m.mode == Cmdline || m.mode == Replace {
		m.shown = nil
		return
	}
	m.shown = append(m.shown, k)
}

// Pending reports whether an operator waits for its target or r for its
// character, as a client shows with the cursor it shows in replace mode.
func (m *Machine) Pending() bool { return m.op != "" || m.pending == "r" }

// Idle reports whether the machine is in normal mode between commands, with
// no count, register or held key.
func (m *Machine) Idle() bool { return m.idle() && len(m.held) == 0 }

// idle reports whether the machine is between commands.
func (m *Machine) idle() bool {
	return m.mode == Normal && m.pending == "" && m.op == "" && m.count == 0 && m.reg == 0 && m.wait == nil && m.confirm == nil
}

// run feeds keys until one fails or a motion beeps, through the keymap when
// mapped is set.
func (m *Machine) run(keys []Key, mapped bool) error {
	if m.depth++; m.depth > 100 {
		m.depth--
		return errors.New("macro nested too deeply")
	}
	defer func() { m.depth-- }()
	for _, k := range keys {
		if k == "<Nop>" {
			continue
		}
		step := m.feed
		if mapped {
			step = m.press
		}
		if err := step(k); err != nil || m.beep {
			m.held = nil
			return err
		}
	}
	if mapped && len(m.held) > 0 {
		return m.flush()
	}
	return nil
}

// apply edits through the host and marks the command as a change. A command
// typed while cursors are placed opens the undo group its runs at them join.
func (m *Machine) apply(edits []Edit, label string) error {
	m.changed = true
	if m.stepping && !m.cascading {
		m.edited = true
		if !m.grouped {
			m.h.BeginGroup()
			m.grouped = true
		}
	}
	if len(edits) > 0 {
		m.stroke.edit = true
		m.keepLine(edits)
	}
	if err := m.h.Apply(edits, label); err != nil || len(edits) == 0 {
		return err
	}
	// [ and ] mark the start and end of the changed text, which in insert
	// mode starts where typing began. . marks the last change.
	shift, start := 0, edits[0].Start
	for _, e := range edits[:len(edits)-1] {
		shift += len(e.Text) - (e.End - e.Start)
	}
	last := edits[len(edits)-1]
	end := last.Start + shift + len(last.Text)
	if m.mode == Insert || m.mode == Replace {
		start = min(start, m.insStart)
	}
	m.changedText(start, end)
	m.h.SetMark('.', max(end-1, last.Start+shift))
	return nil
}

// keepLine keeps the line edits are about to change for U, when they change
// one line and no line break and U keeps another line or none. In insert
// mode only the first change does. Edits to more of the text that touch the
// line U keeps make it forget the line.
func (m *Machine) keepLine(edits []Edit) {
	t := m.h.Text()
	ls := LineStart(t, edits[0].Start)
	le := LineEnd(t, ls)
	one := edits[len(edits)-1].End <= le
	for _, e := range edits {
		one = one && !strings.Contains(e.Text, "\n")
	}
	at, kept := m.h.Mark(lineMark)
	kept = kept && m.uFile == m.h.FileName()
	if kept {
		at = LineStart(t, at)
	}
	switch {
	case !one && kept:
		end := LineEnd(t, at)
		for _, e := range edits {
			if e.Start <= end && e.End >= at {
				m.h.DeleteMark(lineMark)
				return
			}
		}
	case one && (!kept || at != ls) && (m.insFresh || m.mode != Insert && m.mode != Replace):
		m.h.SetMark(lineMark, ls)
		m.uLine, m.uCol, m.uFile = t.Slice(ls, le), 0, m.h.FileName()
		if c := m.h.Cursor(); c >= ls && c <= le {
			m.uCol = c - ls
		}
	}
	m.insFresh = false
}

// undoLine puts back the line U keeps as it was before its latest changes,
// and keeps its text now for the next U. It is a change, but not one . repeats.
// In another file it does nothing.
func (m *Machine) undoLine() error {
	at, ok := m.h.Mark(lineMark)
	if !ok || m.uFile != m.h.FileName() {
		m.beep = true
		return nil
	}
	t, c := m.h.Text(), m.h.Cursor()
	ls := LineStart(t, at)
	le := LineEnd(t, ls)
	text, col := m.uLine, m.uCol
	m.uLine = t.Slice(ls, le)
	if c >= ls && c <= le {
		m.uCol = c - ls
	}
	if err := m.apply([]Edit{{Start: ls, End: le, Text: text}}, "U"); err != nil {
		return err
	}
	m.changed = false
	m.h.SetCursor(clamp(m.h.Text(), ls+min(col, len(text))))
	return nil
}

// changedText sets the marks [ and ] on the text from start to end.
func (m *Machine) changedText(start, end int) {
	m.h.SetMark('[', start)
	m.h.SetMark(']', max(end-1, start))
}

// repeat replays the last change, with count in place of its own when set.
func (m *Machine) repeat(count int) error {
	d := m.dot
	if count > 0 {
		d.count = count
	}
	if d.reg >= '1' && d.reg < '9' {
		// "1p then . puts the delete before it, then the one before that.
		d.reg++
		m.dot.reg = d.reg
	}
	var keys []Key
	if d.reg != 0 {
		keys = append(keys, "\"", Key(string(d.reg)))
	}
	if d.count > 0 {
		keys = append(keys, Keys(strconv.Itoa(d.count))...)
	}
	m.inner++
	defer func() { m.inner-- }()
	return m.run(append(keys, d.keys...), false)
}

// execute replays the macro in register name n times.
func (m *Machine) execute(name rune, n int) error {
	if name == '@' {
		name = m.executed
	}
	r, ok, err := m.fetch(name)
	if !ok || err != nil {
		return err
	}
	m.executed = name
	m.inner++
	defer func() { m.inner-- }()
	if name == ':' {
		for range n {
			if err := m.ex(r.text); err != nil {
				return err
			}
		}
		return nil
	}
	for range n {
		if err := m.run(Keys(r.text), true); err != nil || m.beep {
			return err
		}
	}
	return nil
}

// stopRecording saves the recorded keys in the register.
func (m *Machine) stopRecording() {
	m.setMacro(m.recording, m.macro)
	m.recording, m.macro = 0, nil
}

// setMacro saves keys as text in register name, appending for an uppercase
// one.
func (m *Machine) setMacro(name rune, keys []Key) {
	r := register{text: macroText(keys)}
	if unicode.IsUpper(name) {
		name = unicode.ToLower(name)
		r.text = m.regs[name].text + r.text
	}
	if m.regs == nil {
		m.regs = map[rune]register{}
	}
	m.regs[name] = r
}

// macroText is keys as text that Keys reads back.
func macroText(keys []Key) string {
	var b strings.Builder
	for _, k := range keys {
		if k == "<" {
			k = "<lt>"
		}
		b.WriteString(string(k))
	}
	return b.String()
}

// Paste inserts s as typed text, with no key mapping applied. In normal mode
// it goes after the cursor and the mode stays normal.
func (m *Machine) Paste(s string) error {
	if m.mode == Cmdline {
		return m.paste(s)
	}
	return m.everywhere(func() error { return m.paste(s) })
}

// Complete replaces the back bytes before the cursor with text, at the
// cursor and at each multicursor, as choosing a completion does in insert
// mode (B393).
func (m *Machine) Complete(back int, text string) error {
	return m.everywhere(func() error {
		c := m.h.Cursor()
		start := max(c-back, 0)
		if err := m.apply([]Edit{{Start: start, End: c, Text: text}}, "completion"); err != nil {
			return err
		}
		m.h.SetCursor(start + len(text))
		return nil
	})
}

// paste is Paste at the cursor.
func (m *Machine) paste(s string) error {
	switch m.mode {
	case Insert, Replace, Cmdline:
		return m.typeText(s)
	}
	t, c := m.h.Text(), m.h.Cursor()
	at := next(t, c, LineEnd(t, c))
	if err := m.apply([]Edit{{Start: at, End: at, Text: s}}, "paste"); err != nil {
		return err
	}
	end := at + len(s)
	t = m.h.Text()
	m.h.SetCursor(prev(t, LineStart(t, end), end))
	return nil
}

// prefixes are the keys normal reads itself, before or as a command, as
// help shows them.
var prefixes = []Binding{
	{"normal", "{count}", "repeats the command that follows, or sets its n"},
	{"normal", `"{reg}`, "names the register the next command uses"},
	{"normal", "m{a-zA-Z}", "sets a mark at the cursor, A to Z a file mark that ' and ` find from any file"},
	{"normal", "q{reg}", "records keys into the register until q"},
	{"normal", "q=", "toggles multicursor follow, 1q= sets it on and 2q= off"},
	{"normal", "zq{motion}", "places a multicursor at each place the motion reaches"},
	{"normal", "@{reg}", "replays the register, n times"},
	{"visual", "@{reg}", "replays the register on each selected line, or in the selection"},
	{"normal", "<C-w>{key}", "runs a window command"},
}

func (m *Machine) normal(k Key) error {
	if m.wait != nil {
		return m.takeChar(k)
	}
	cmd := string(m.pending) + string(k)
	m.pending = ""
	if len(cmd) == 1 && cmd >= "0" && cmd <= "9" && (cmd != "0" || m.count > 0) {
		m.count = m.count*10 + int(cmd[0]-'0')
		// Dot repeats the motion's count of an operator that keeps its own.
		m.counted = !m.ops[m.op].counts
		return nil
	}
	if m.op != "" {
		// A host's operator or command whose keys start with the pending
		// operator's, such as ys or ds, takes the key after it.
		if _, ok := m.ops[m.op+cmd]; ok {
			m.op += cmd
			return nil
		}
		if kc, ok := m.keyed[Normal][m.op+cmd]; ok {
			keys, c := m.op+cmd, m.h.Cursor()
			m.op, m.opCount, m.count, m.reg = "", 0, 0, 0
			return m.runKeyed(kc, keys, region{start: c, end: c})
		}
	}
	if m.op != "" && (cmd == "v" || cmd == "V" || cmd == "<C-v>") {
		m.force = cmd
		return nil
	}
	if len(m.op) == 2 && cmd == m.op[1:] {
		// A doubled operator such as gqq, whose last key would otherwise
		// wait for more.
		return m.command(cmd)
	}
	if len(cmd) == 1 && strings.Contains("gftFT\"q@rm`'zZ[]", cmd) {
		m.pending = k
		m.counted = cmd == "\""
		return nil
	}
	if cmd[0] == '"' {
		if Key(cmd[1:]).isChar() {
			m.reg, _ = utf8.DecodeRuneInString(cmd[1:])
			m.before, m.count = m.count, 0
		}
		m.counted = true
		return nil
	}
	if cmd[0] == 'm' && len(cmd) == 2 && (unicode.IsLetter(rune(cmd[1])) || strings.ContainsRune("'`[]<>", rune(cmd[1]))) {
		name := rune(cmd[1])
		if name == '`' {
			name = '\''
		}
		m.h.SetMark(name, m.h.Cursor())
		return nil
	}
	if cmd == "q=" {
		m.follow = m.count == 1 || m.count != 2 && !m.follow
		m.count = 0
		return nil
	}
	if (cmd[0] == 'q' || cmd[0] == '@') && len(cmd) > 1 {
		count := max(m.count, 1)
		m.count = 0
		if !Key(cmd[1:]).isChar() {
			return nil
		}
		name, _ := utf8.DecodeRuneInString(cmd[1:])
		switch {
		case cmd[0] == 'q':
			m.recording, m.macro = name, nil
			return nil
		case m.mode == Visual && m.visual == "V":
			m.leaveVisual()
			return m.ex("'<,'>normal @" + string(name))
		}
		return m.execute(name, count)
	}
	if cmd == "<C-w>" {
		m.pending = k
		return nil
	}
	if strings.HasPrefix(cmd, "<C-w>") {
		if m.count > 0 {
			cmd = strconv.Itoa(m.count) + cmd
		}
		m.count, m.reg, m.op, m.opCount = 0, 0, "", 0
		return m.h.Unhandled(cmd)
	}
	if (m.op != "" || m.mode == Visual) && (cmd == "i" || cmd == "a") {
		m.pending = k
		return nil
	}
	if cmd == "/" || cmd == "?" {
		// The count, register and operator wait for the search to finish.
		m.enterLine(m.mode, cmd, "")
		return nil
	}
	return m.command(cmd)
}

// command runs a complete normal or visual mode command.
func (m *Machine) command(cmd string) error {
	k := Key(cmd)
	if m.before > 0 {
		m.count, m.before = m.before*max(m.count, 1), 0
	}
	if cmd == "zq" && m.op == "" {
		m.op, m.opCount, m.count = cmd, m.count, 0
		return nil
	}
	if m.op == "zq" {
		count := m.count
		if m.opCount > 0 {
			count = m.opCount * max(count, 1)
		}
		m.count, m.op, m.opCount, m.reg = 0, "", 0, 0
		return m.along(cmd, count)
	}
	if m.mode == Visual {
		count, reg := m.count, m.reg
		m.count, m.reg = 0, 0
		m.dotCount, m.dotReg = 0, 0
		return m.visualKey(cmd, count, reg)
	}
	if _, host := m.ops[cmd]; m.op == "" && (operators[cmd] != "" || host) {
		m.op, m.opCount, m.count = cmd, m.count, 0
		return nil
	}
	count, dot := m.count, 0
	if m.ops[m.op].counts {
		m.times, dot = m.opCount, m.opCount
	} else {
		if m.opCount > 0 {
			count = m.opCount * max(count, 1)
		}
		dot = count
	}
	op, reg := m.op, m.reg
	m.count, m.op, m.opCount, m.reg = 0, "", 0, 0
	m.dotCount, m.dotReg = dot, reg
	if op != "" {
		return m.operate(op, reg, cmd, count, op+cmd)
	}
	if a, ok := aliases[cmd]; ok {
		return m.operate(a.to[:1], reg, a.to[1:], count, cmd)
	}
	if ok, err := m.edit(cmd, count); ok {
		return err
	}
	if p, k, ok := m.motion(cmd, count, ""); ok {
		if k != failed {
			// After <C-o> the cursor stays where a motion puts it.
			m.ended = -1
		}
		switch {
		case k == failed:
			m.beep = true
		case m.oneshot && cmd == "$":
			// After <C-o>, $ leaves the cursor past the end, ready to type.
			m.h.SetCursor(LineEnd(m.h.Text(), p))
		case m.oneshot:
			m.h.SetCursor(p)
		default:
			if isJump(cmd) {
				m.jumpFrom(m.h.Cursor())
			}
			m.h.SetCursor(m.land(m.h.Text(), p))
		}
		// A motion that fails moves no multicursor (B396).
		m.went = k != failed && !absolute(cmd)
		return nil
	}
	if ok, err := m.scroll(cmd, count); ok {
		return err
	}
	m.wantSet = false

	t, c := m.h.Text(), m.h.Cursor()
	if name, ok := strings.CutPrefix(cmd, "<Plug>("); ok {
		return m.plug(strings.TrimSuffix(name, ")"), count, false)
	}
	key := cmd
	if k == "\t" {
		key = "<C-i>"
	}
	nk, ok := normals[key]
	if !ok {
		return nil
	}
	return nk.run(m, normalCall{t, c, LineStart(t, c), LineEnd(t, c), k, count, reg})
}

// normalCall is what a normal mode command gets: the text, the cursor, the
// start and end of its line, the key, the count typed (0 for none) and the
// register named.
type normalCall struct {
	t             Text
	c, start, end int
	k             Key
	count         int
	reg           rune
}

// n is the count, or 1 without one.
func (x normalCall) n() int { return max(x.count, 1) }

// normalKey is a normal mode command that is not an operator, a motion, an
// edit or a scroll.
type normalKey struct {
	help string
	run  func(m *Machine, x normalCall) error
}

// insertAt starts insert mode at where returns. i and a past a line's end
// type their text after blanks out to the cursor's column (B490).
func insertAt(where func(x normalCall) int) func(m *Machine, x normalCall) error {
	return func(m *Machine, x normalCall) error {
		pad := m.Past()
		if x.k == "a" && m.virtualWhere() == "all" && x.c == x.end {
			pad++
		}
		if err := m.startInsert(x.k, where(x)); err != nil {
			return err
		}
		if x.k == "i" || x.k == "a" {
			m.pad = pad
		}
		m.insCount = x.count
		return nil
	}
}

// visualMode starts the kind of visual mode its key names.
func visualMode(m *Machine, x normalCall) error {
	m.mode, m.visual, m.anchor = Visual, x.k, x.c
	return nil
}

// normals are the other normal mode commands, by their keys. <Tab> is <C-i>.
// init fills them because . and Q run keys, which come back to them.
var normals map[string]normalKey

func init() {
	normals = map[string]normalKey{
		"p": {"puts the register after the cursor, n times", func(m *Machine, x normalCall) error {
			return m.put(x.reg, true, x.n(), false, false)
		}},
		"P": {"puts the register before the cursor, n times", func(m *Machine, x normalCall) error {
			return m.put(x.reg, false, x.n(), false, false)
		}},
		"gp": {"puts the register after the cursor, n times, and moves just past it", func(m *Machine, x normalCall) error {
			return m.put(x.reg, true, x.n(), true, false)
		}},
		"gP": {"puts the register before the cursor, n times, and moves just past it", func(m *Machine, x normalCall) error {
			return m.put(x.reg, false, x.n(), true, false)
		}},
		"]p": {"puts the register after the cursor, its lines at the line's indent", func(m *Machine, x normalCall) error {
			return m.put(x.reg, true, x.n(), false, true)
		}},
		"[p": {"puts the register before the cursor, its lines at the line's indent", func(m *Machine, x normalCall) error {
			return m.put(x.reg, false, x.n(), false, true)
		}},
		"]P": {"puts the register before the cursor, its lines at the line's indent", func(m *Machine, x normalCall) error {
			return m.put(x.reg, false, x.n(), false, true)
		}},
		"[P": {"puts the register before the cursor, its lines at the line's indent", func(m *Machine, x normalCall) error {
			return m.put(x.reg, false, x.n(), false, true)
		}},
		"g&": {"repeats the last substitute on every line, with the last search and its flags", func(m *Machine, _ normalCall) error {
			return m.ex("%s//~/&")
		}},
		"ga": {"shows the number of the character under the cursor", func(m *Machine, x normalCall) error {
			m.msg = describe(x.t, x.c, x.end, func(r rune) string {
				s := fmt.Sprintf("%s is %d, hex %x, octal %o", string(r), r, r, r)
				if d, ok := digraphOf(r); ok {
					s += ", digraph " + d
				}
				return s
			})
			return nil
		}},
		"g<C-g>": {"counts the lines, words and bytes, and says which the cursor is on", func(m *Machine, x normalCall) error {
			m.msg = place(x.t, x.c)
			return nil
		}},
		"g8": {"shows the bytes of the character under the cursor", func(m *Machine, x normalCall) error {
			m.msg = describe(x.t, x.c, x.end, func(r rune) string { return fmt.Sprintf("% x", string(r)) })
			return nil
		}},
		"u": {"undoes n changes", func(m *Machine, x normalCall) error {
			return m.undo(true, x.n())
		}},
		"<C-r>": {"redoes n changes", func(m *Machine, x normalCall) error {
			return m.undo(false, x.n())
		}},
		"U": {"undoes the latest changes on the last line changed, or the U before", func(m *Machine, _ normalCall) error {
			return m.undoLine()
		}},
		".": {"repeats the last change, with n as its count", func(m *Machine, x normalCall) error {
			return m.repeat(x.count)
		}},
		"Q": {"toggles a multicursor, 1Q only adds one and 2Q only removes one", func(m *Machine, x normalCall) error {
			m.toggle(x.count)
			return nil
		}},
		"gQ": {"puts back the multicursors removed last", func(m *Machine, _ normalCall) error {
			m.once = true
			m.restore()
			return nil
		}},
		"g<C-a>": {"numbers the multicursors from n", func(m *Machine, x normalCall) error {
			return m.number(x.n())
		}},
		":": {"opens the command line, with n lines from the cursor's as its range", func(m *Machine, x normalCall) error {
			line := ""
			if x.count > 0 {
				line = ".,.+" + strconv.Itoa(min(x.count, x.t.Lines()-x.t.LineOf(x.c))-1)
			}
			m.enterLine(Normal, ":", line)
			return nil
		}},
		"<C-l>": {"hides the last search's highlight and removes the multicursors", func(m *Machine, _ normalCall) error {
			m.once, m.hl = true, false
			m.clearCursors()
			return nil
		}},
		"gn":    {"selects the next match of the last search", func(m *Machine, _ normalCall) error { return m.selectMatch(false) }},
		"gN":    {"selects the match of the last search before the cursor", func(m *Machine, _ normalCall) error { return m.selectMatch(true) }},
		"<C-n>": {"selects the word under the cursor, for multicursors at its matches", func(m *Machine, _ normalCall) error { return m.addCursor() }},
		"]e": {"moves the line n lines down", func(m *Machine, x normalCall) error {
			_, err := m.moveBy(x.start, x.start, max(x.count, 1), "]e")
			return err
		}},
		"[e": {"moves the line n lines up", func(m *Machine, x normalCall) error {
			_, err := m.moveBy(x.start, x.start, -max(x.count, 1), "[e")
			return err
		}},
		"[ ": {"adds n blank lines above the line, leaving the cursor on its text", func(m *Machine, x normalCall) error {
			return m.blankLines(x.start, x.n())
		}},
		"] ": {"adds n blank lines below the line", func(m *Machine, x normalCall) error {
			return m.blankLines(x.end+1, x.n())
		}},
		"gv": {"selects the last selection again", func(m *Machine, _ normalCall) error {
			m.reselect()
			return nil
		}},
		"gt": {"goes to the next tab page, or page n", func(m *Machine, x normalCall) error {
			if x.count > 0 {
				return m.h.Unhandled(":tabnext " + strconv.Itoa(x.count))
			}
			return m.h.Unhandled(":tabnext")
		}},
		"gT": {"goes to the tab page before, or n pages back", func(m *Machine, x normalCall) error {
			return m.h.Unhandled(":tabprevious " + strconv.Itoa(x.n()))
		}},
		"ZZ": {"writes the buffer if it is modified, and closes the window", func(m *Machine, _ normalCall) error {
			return m.h.Unhandled(":x")
		}},
		"ZQ": {"closes the window without writing", func(m *Machine, _ normalCall) error {
			return m.h.Unhandled(":q!")
		}},
		"<C-^>": {"shows the buffer shown before, or buffer n", func(m *Machine, x normalCall) error {
			if x.count > 0 {
				return m.h.Unhandled(":b " + strconv.Itoa(x.count))
			}
			return m.h.Unhandled(":b #")
		}},
		"<C-o>": {"goes back n places in the jump list", func(m *Machine, x normalCall) error {
			m.walk(m.h.Jump, x.n())
			return nil
		}},
		"<C-i>": {"goes forward n places in the jump list", func(m *Machine, x normalCall) error {
			m.walk(m.h.Jump, -x.n())
			return nil
		}},
		"g-": {"goes n states back in the text's history", func(m *Machine, x normalCall) error {
			return m.stepState(-x.n())
		}},
		"g+": {"goes n states forward in the text's history", func(m *Machine, x normalCall) error {
			return m.stepState(x.n())
		}},
		"g;": {"goes back n places in the change list", func(m *Machine, x normalCall) error {
			m.walk(m.h.Change, x.n())
			return nil
		}},
		"g,": {"goes forward n places in the change list", func(m *Machine, x normalCall) error {
			m.walk(m.h.Change, -x.n())
			return nil
		}},
		"&": {"repeats the last substitute on the line, with its flags", func(m *Machine, _ normalCall) error {
			return m.ex("&&")
		}},
		"v":        {"selects characters", visualMode},
		"V":        {"selects lines", visualMode},
		"<C-v>":    {"selects a block", visualMode},
		"i":        {"inserts before the cursor", insertAt(func(x normalCall) int { return x.c })},
		"<Insert>": {"inserts before the cursor", insertAt(func(x normalCall) int { return x.c })},
		"a":        {"inserts after the cursor", insertAt(func(x normalCall) int { return next(x.t, x.c, x.end) })},
		"I":        {"inserts before the line's first non-blank", insertAt(func(x normalCall) int { return firstNonBlank(x.t, x.start, x.end) })},
		"A":        {"inserts at the end of the line", insertAt(func(x normalCall) int { return x.end })},
		"gI":       {"inserts at the start of the line", insertAt(func(x normalCall) int { return x.start })},
		"gi": {"inserts where insert mode was last left", func(m *Machine, x normalCall) error {
			p, ok := m.h.Mark('^')
			if !ok {
				p = x.c
			}
			return m.startInsert(x.k, p)
		}},
		"o": {"opens a line below and inserts, n lines after <Esc>", func(m *Machine, x normalCall) error {
			if err := m.startInsert(x.k, x.end); err != nil {
				return err
			}
			m.insCount = x.count
			err := m.newline()
			m.insFresh = true
			return err
		}},
		"O": {"opens a line above and inserts, n lines after <Esc>", func(m *Machine, x normalCall) error {
			if err := m.startInsert(x.k, x.start); err != nil {
				return err
			}
			m.insCount = x.count
			err := m.openAbove()
			m.insFresh = true
			return err
		}},
	}
}

// stepState moves n states through the text's history, back for a
// negative n, and puts the cursor where the state changed.
func (m *Machine) stepState(n int) error {
	m.clearCursors()
	start, ok := m.h.Step(n)
	switch {
	case !ok && n < 0:
		return errors.New("already at the oldest change")
	case !ok:
		return errors.New("already at the newest change")
	}
	m.h.SetCursor(clamp(m.h.Text(), start))
	return nil
}

// undo moves n steps back, or forward for redo. The cursor goes back to
// where it was before the step if that is on the step's first line, and to
// that line's first non-blank otherwise.
func (m *Machine) undo(back bool, n int) error {
	step := m.h.Redo
	if back {
		step = m.h.Undo
	}
	for i := range n {
		start, cursor, err := step()
		switch {
		case errors.Is(err, ErrNoStep) && i > 0:
			return nil
		case errors.Is(err, ErrNoStep) && back:
			return errors.New("already at the oldest change")
		case errors.Is(err, ErrNoStep):
			return errors.New("already at the newest change")
		case err != nil:
			return err
		}
		t := m.h.Text()
		top := LineStart(t, start)
		p := firstNonBlank(t, top, LineEnd(t, top))
		if cursor >= top && cursor <= t.Len() && LineStart(t, cursor) == top {
			p = cursor
		}
		m.h.SetCursor(clamp(t, p))
	}
	return nil
}

// describe returns what show says of each character in the cluster at c,
// joined by " + ", or that there is none before end.
func describe(t Text, c, end int, show func(r rune) string) string {
	if c >= end {
		return "no character under the cursor"
	}
	var parts []string
	for _, r := range t.Slice(c, next(t, c, end)) {
		parts = append(parts, show(r))
	}
	return strings.Join(parts, " + ")
}
