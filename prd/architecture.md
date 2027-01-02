# Architecture

## Layers

```
clients   terminal UI | GPU UI | web UI | remote fude | agent
            | keys, mouse, Requests       ^ frames, events
modules   statusline | picker | syntax | lsp | plugins (wasm)
            | Requests, via api/          ^ events
editor    the loop | event queues | budgets | files | timeline log
            |    keys --> vim machine --> edits        (vim/, embeddable)
            | Transactions                ^ changes
kernel    buffers | marks | transactions | timeline    (core/, embeddable)
            |
storage   rope (persistent, structural sharing)        (core/)
```

Each layer talks only to the one below it, and listens to events from it.
The vim machine sits beside the editor, not below it. The editor feeds it
keys and text, and applies the edits it returns. It never sees the kernel.

Step 6 puts an RPC boundary between clients and modules. Until then the
terminal client calls the module API in-process, behind the same interface.

## Packages

```
core/            Go module: stdlib only, no cgo
  rope/          persistent rope
  kernel/        buffers, marks, transactions, timeline
vim/             Go module: the vim grammar, no dependency on core/
                 Command, keys, keymap trie, modes, registers, resolution,
                 built-in operators and targets, ex parsing, regex
api/             Go module: fude's module API, stdlib only
  diff/          line diffs, for the editor and its modules
editor/          the editor loop, config, event queues, budgets, the vim host
  editortest/    drives a headless editor in tests, a module's or any program's
syntax/          Go module: tree-sitter parsing, highlights, tree targets,
                 the only cgo, no dependency on fude's other packages
plugin/          Go module: the wazero host and its ABI, plugintest for
                 plugin tests, depends only on api/
protocol/        Go module: stdlib only, no dependency on fude's other packages
  lsp/           language server client
  dap/           debug adapter client
  framing/       the Content-Length frames both use
frontend/        Go module: what any frontend builds on, with no cgo, and of
                 fude's packages only core/ and vim/ (D64)
  wire/          what fude and its clients send over the socket: replica
                 edits and the frames a frontend draws
  client/        what a frontend draws a session through, and a client over
                 the socket with replicas of buffers
  theme/         the themes' colours and each highlight name's style
  compose/       a window drawn into a grid of styled cells
  share/         a share's certificate, share string and address
  relay/         passes a share's connections between its host and guests
  clipboard/     the system clipboard, through pbcopy, wl-copy or xclip
tui/             terminal client
gui/             native window on macOS, through AppKit with purego (D65)
web/             a browser on the same machine, over local HTTP (D79)
internal/        packages only fude's own packages may import
  keep/          the XDG directories, files written whole and the recent files
  pty/           a program in a pseudo-terminal, for :terminal
  timeline/      a buffer's timeline log on disk
  tomlerr/       where in a TOML file a decoding error is
  trace/         what fude did, for fude tail
modules/         Go packages over api/ and protocol/ that cmd/fude adds with
                 editor.Use
  blame/         :blame
  colours/       text that names a colour, and a server's colours
  comment/       gc
  debug/         :debug, breakpoints, stepping and the debug panel
  diff/          diff mode: :diffthis, ]c, do and dp, and its rows of fill
  editorconfig/  .editorconfig files set a file's indentation
  fold/          zc, zo, za, zR and zM, folds by the grammar's folds query
                 or by indent, and cycling them
  format/        gq, :format and format_on_save
  git/           git signs, hunks, gh, gH and :gitdiff
  grep/          :pick grep, a live search of the files' lines
  inlay/         a language server's inlay hints
  lens/          a language server's code lenses, and grx
  references/    the references to the symbol under the cursor, lit
  lsp/           diagnostics, hover, definitions, references, symbols,
                 rename, code actions and call and type hierarchies
  spell/         spell, ]s, [s, z= and zg
  task/          :task and :pick tasks, a project's tasks in a terminal
distribution/    the modules fude runs, which cmd/fude and the speed promises share
cmd/fude/        main, a module of its own for go install (D37)
```

Modules import `api/`, never `core/` or `vim/` directly. `frontend/client`
is not one of the editor's modules: it runs in a client's process and keeps its replicas in kernels
of its own. Only `editor/`
holds a kernel and a vim machine, and it holds the machine through a small
grammar interface (`Feed`, `Timeout`, `Registry`), so a distribution can
swap in another grammar. The kernel budget in `prd/product.md`
counts `core/`.

## The kernel as a library

`core/` is a Go module of its own, so another program (a TUI text field, a
collaborative server, a code tool) can import it without pulling in
tree-sitter, wazero or a terminal. Its exported API is a public boundary
with semver, and its behaviours are tested through that API.

To stay reusable the kernel holds mechanism, never policy:

- **No goroutines.** The kernel is a data structure. Writes come from one
  goroutine the host chooses. Snapshots are safe to read from any goroutine.
- **No I/O.** It never touches a file, a path or a clock it was not given.
  Loading text, saving files and persisting the timeline go through
  interfaces the host implements.
- **No editor concepts.** It knows text, marks, transactions and history.
  Commands, modes, keys, windows, registers, syntax and files are above it.
  A transaction's origin and label are opaque values the host supplies.
- **No dependencies.** Standard library only, enforced in CI.

The kernel's surface:

```go
func New(text string, store Store) *Buffer
func Load(text string, head NodeID, nodes []Node, store Store) (*Buffer, error)

func (b *Buffer) Snapshot() Snapshot
func (b *Buffer) Apply(t Transaction) error // ErrStale unless at its base
func (b *Buffer) BeginGroup(o Origin) // another origin's transaction splits it
func (b *Buffer) EndGroup(o Origin)
func (b *Buffer) Undo() (start int, ok bool)
func (b *Buffer) Redo() (start int, ok bool)
func (b *Buffer) Goto(id NodeID) (start int, ok bool) // any node, any branch
func (b *Buffer) At(id NodeID) (Snapshot, bool)        // the text at a node
func (b *Buffer) Head() NodeID
func (b *Buffer) Nodes() []Node
func (b *Buffer) SetMark(pos int, g Gravity) MarkID
func (b *Buffer) MoveMark(id MarkID, pos int)
func (b *Buffer) DeleteMark(id MarkID) // its id may name a later mark
func (b *Buffer) Map(pos int, from Version) (int, bool)
func (b *Buffer) Since(from Version) ([][]Edit, bool) // the edits after from (B115)
func (b *Buffer) UndoOrigin(o Origin, label string, at time.Time) (int, error)
func (b *Buffer) Listen(l Listener) // hears every change, with the text before it
func (b *Buffer) Mark(id MarkID) int

type Store interface{ Append(Node) }
type Listener interface{ Changed(before Snapshot, edits []Edit) }
```

A transaction carries the host's time, since the kernel reads no clock.
The host restores a state or diffs two. It reads both texts with `At` and
applies or compares them.

The kernel calls its store synchronously on the writing goroutine. fude's
store appends one line to the timeline log per node and reports its own
errors, since the edit is already applied. fude writes a new
log at the file's first change, so a file that is only read gets no log. The
text of a file with no log is hashed only then.

## The grammar as a library

`vim/` is a second Go module. A program that wants Neovim's editing model
over its own text (a TUI text field, a REPL, another editor) imports it
without `core/`. fude is one host of it.

The machine is a state machine with no goroutines, no I/O and no clock. The
host feeds it keys, and it reads and acts through interfaces the host
implements:

```go
type Text interface { // read-only, core's Snapshot satisfies it as is
    Len() int
    Slice(start, end int) string
    Lines() int
    LineStart(line int) int // lines count from 0
    LineOf(pos int) int
}

type Host interface {
    Text() Text
    Cursor() int
    SetCursor(pos int)
    Apply(edits []Edit, label string) error
    BeginGroup()
    EndGroup()
    Unhandled(keys string) error // ex lines and <C-w> keys vim does not own, and why one failed
    Undo() (start, cursor int, err error) // ErrNoStep at the end
    Redo() (start, cursor int, err error)
    Step(n int) (start int, ok bool) // g- and g+, in time order
    SetMark(name rune, pos int)      // marks move with edits
    Mark(name rune) (int, bool)
    DeleteMark(name rune)
    Viewport() (top, height, width int)
    SetTop(top int)
    PushJump(pos int) // jumps may cross buffers, so the host keeps the lists
    Jump(n int) bool
    Change(n int) bool
    IndentWidth() int // the buffer's setting, so filetypes can differ
    TabWidth() int    // the columns a tab shows as, the buffer's setting (B237)
    Clipboard() (string, error) // the system clipboard, "+ and "* (B36)
    SetClipboard(text string) error
    Fold(line int) (first, last int) // the closed fold holding line (B223)
    Match(pos int) (from, to [2]int, ok bool)     // the word or tag at pos and the one % goes to (B611)
    Function(pos int, end, back bool) (int, bool) // where the next function starts or ends (B612)
    Shown(start, end int) []Inline   // what draws there that is not text, for gj and gk (B295)
    Editable() error                 // why the text may not change, before insert mode (B302)
    Goal(pos int) (int, bool)        // how far along its line pos is, in the host's units, for j and k (B609)
    AtGoal(start, goal int) int      // the cluster of that line nearest goal
}

// Defaults is the part of Host a host may leave out: no history, jumps,
// changes or clipboard, and Unhandled ignored. Embedding it leaves Text,
// Cursor, SetCursor, Apply, SetMark, Mark, DeleteMark, Viewport and SetTop
// to write.
type Defaults struct{}

func New(h Host) *Machine
func (m *Machine) Feed(key Key) error
func (m *Machine) Paste(text string) error
func (m *Machine) Map(mode Mode, from, to string)
func (m *Machine) Idle() bool // normal mode, between commands
func (m *Machine) Waiting() bool
func (m *Machine) Timeout() error
func (m *Machine) Object(name string, find func(t Text, start, end int) (int, int, bool))
func (m *Machine) Operator(name string, apply func(t Text, start, end int, lines bool) []Edit)
func (m *Machine) Selector(find func(t Text, query string, start, end int) ([][2]int, error))
func (m *Machine) Command(name string, run func(t Text, pos, count int) []Edit) // the key <Plug>(name)
func (m *Machine) Cursors() []int // the multicursors, besides the cursor keys move
func (m *Machine) ForgetCursors() // removes them for good, as the host's text becomes another
func (m *Machine) Pending() bool   // an operator waits for its target, or r for its character
func (m *Machine) Fold(fold func(s string) (string, [][2]int)) // how patterns spell the text (B608)
```

`Object`, `Operator` and `Command` with a nil function remove what they
added under name, as a plugin reload does for a plugin it drops (B191).
After an operator, an object's text from a line's start to a later line's
start, or to one past the text's end, is those whole lines, as `gc`'s
comment block is (B44).

Multicursors (B392) are marks through `Host.SetMark`, so edits anywhere
move them. Each has its own context: its registers, its column for `j`
and `k`, its visual anchor, where its insert started, and its marks
`[ ] < > . ^`. The machine runs a command at the cursor first. A command
ends when the machine is idle again, in insert mode after each key, and
in visual mode after each command. The machine then runs the same keys,
as mappings resolved them, at each multicursor with that one's context
swapped in. What a command did decides whether it runs again. One that
edited text, ran an operator or entered insert or visual mode does,
unless it ran an ex command. A motion does with follow on, unless it
jumps. Anything else runs once. The command and its runs at the
multicursors are one undo group. While they run, the machine ignores the
host's groups, jumps and clipboard writes, so `u` takes all of it back
and the jumplist stays the cursor's. `:select` and `<C-n>` place
multicursors with their own selections, so they need no code of their
own.

`vim/` owns the grammar, modes, registers, dot repeat, macros, search and
the edit-producing ex commands. It keeps its multicursors as marks
through `Host.SetMark`, so another window's edits move them (B23). The
host owns files, windows, history
storage, the clipboard and everything shown on screen. `:w` and `<C-w>v`
reach the host through `Unhandled`, and an error it returns stops what ran
them, such as a macro or `:g`, as a failed command of the machine's own
does. The editor's commands return their errors to it, and a module's
command fails with its result's `Error` (D57).

Tree targets are not part of `vim/`. `editor/` adds `af`, `if` and the rest
from `syntax/` with `Machine.Object`, and `gc` with `Machine.Operator`, the
way a plugin will.

A host whose keys type only ASCII sets `Machine.Fold`, and every pattern
then matches the text as the fold spells it, such as 深圳 as `ShenZhen`
(B608). A pattern the user typed with a non-ASCII character matches the
text as it is. The machine folds the text a line at a time and keeps each line
it folded, keyed by its text. So a search and the highlights after it
fold a line once, and an edit folds again only the lines it changed. The
regexp runs on the spelling, and each match maps back to the host's
offsets. The literal search reads the text, not its spelling, so with a
fold every pattern goes through the regexp (D80).

`vim/` may use small pure-Go dependencies for Unicode segmentation and
display width. It never imports `core/`, and `core/` never imports it.

## Extension

A module is a Go package compiled into a distribution. A plugin is a wasm
file loaded at runtime. Both get the same API: what a built-in module can
do, a plugin can do through the ABI, gated by capability.

Both are an `api.Module`. `cmd/fude` passes each built-in module to
`editor.Use` before `Load`, and the editor runs it as it runs a plugin. A
call reads a `Scope` and returns a `Result`, and its events and callbacks
run off the loop. Built-in modules live in `modules/` and import only
`api/` and `protocol/` (D49). `:blame` is the first (B220).

| Extension point | Adds | Runs |
|---|---|---|
| Operator | a verb, composes with every target | input path, budgeted |
| Target | a motion or text object, composes with every operator | input path, budgeted |
| Ex command | `:name args` | input path, budgeted |
| Keymap binding | keys to a command, an ex line, or a plugin function | input path, budgeted |
| Event handler | reacts to an event | off the input path |
| Decoration | highlight, virtual text, sign on a range | rendered by clients |
| UI element | statusline segment, floating window, picker source | rendered by clients |
| Completion source | items for insert-mode completion | off the input path |
| Client | anything over RPC (step 6) | its own process |

A module marks a registration host-only, and fude refuses a guest that
runs it (B244). A plugin that changes what sessions share declares
`process`, and fude refuses a guest the whole plugin (B246).

A call on the input path that runs over budget cancels the command, stops
the plugin, and tells the user (B51). The keystroke never waits longer than
the budget. A plugin runs one call at a time. A key whose plugin is busy
with an event handler waits at most half its budget, then runs in what is
left. So a key typed while a short handler runs still works. After half
its budget, the key says the plugin is busy (B57). `fude tail` shows the
wait.
The editor times a Go module's calls and traces them. It cannot stop one
as it stops a plugin, so a module keeps its calls on the input path short.

A user who wants a different grammar builds a distribution without
`vim/`. A plugin cannot replace the grammar, because the input path
must stay inside the latency budget.

## Concurrency

The editor loop in `editor/` is the one goroutine that writes to the
kernel. It reads input, runs the grammar, resolves commands and applies
transactions. Everything else works on
snapshots. A snapshot is a rope root and a version, and a persistent rope
makes it free.

Background work (parsing, LSP, plugins, persistence, rendering) takes a
snapshot, works off the loop, and posts its result back to the loop's queue
tagged with the version it read. A result for an old version is mapped
through the edits since, or dropped. The loop handles a waiting key before
queued work, and draws one frame after all the queued work that is ready.
A key that comes while queued work runs waits only for that func, and the
frame it draws shows both.

## Text and positions

The rope holds UTF-8 bytes. `internal/encoding` turns a file in another
encoding into them and back (B626). A position is a byte offset. Each
rope node caches its byte count, newline count and UTF-16 code unit
count, so line, column and LSP position conversions are O(log n).

Grapheme clusters and display width are computed where they are needed,
around the cursor and on the visible lines. They are never stored.

## Command

A command names an edit for a client to send over the socket.

```go
type Command struct {
    Count    int    // 0 means no count
    Register string // "" means the unnamed register
    Op       string // "delete", "change", "comment", ..., "" moves the cursor
    Target   Target
    Text     string // typed after a change
}

type Target struct {
    Name string // "word", "find", "inner_quote", "a_function", "lines", ...
    Arg  string // the character for find and till
}
```

The server turns a command into the keys it names and feeds them to the
client's session, so a command does what typing them does (B70). `change`
on `inner_quote` with `Text: "hello"` is `ci"`, then the text pasted as
typed (B8), then `<Esc>`. An operator on `lines` is the operator doubled.
`editor/rpc.go` lists every name with its keys: the built-in operators,
the motions and text objects, and the syntax objects such as
`a_function`. A name in neither can name what a plugin registered, as
`plugin.key`: `kit.gs` is the operator the plugin kit registered as `gs`.
A name with no keys is refused.

### Rules

- **Dot repeat** replays the last command whose operator changes text,
  resolved at the current cursor. Moves and yanks are never repeated. After
  a visual operator, `.` applies to a region of the same size at the cursor,
  as in Neovim.
- **Macros** are key text in a register. `@x` feeds the text through the
  grammar. `:reg x` shows the text and editing it changes the macro (B17).
  A macro can hold anything keys can do, including `:w` and `<C-w>v`.
- **Ex edits** such as `:3,5d` and `:s/a/b/g` run in the machine. Ex
  commands that do not edit text (`:w`, `:q`, `:e`) reach the host's
  `Unhandled`.
- **Insert** keeps the text typed before `<Esc>`, so `.` reinserts it.

### Request

Clients send a command inside a request.

```go
type Request struct {
    Buffer   int     // 0 for the session's current buffer
    At       *int    // a byte offset to act at instead of the cursor
    Base     Version // the version At is in
    Proposal bool    // show as ghost text, apply only on accept (B71)
    Command  Command
}
```

The anchor lives on the request, so it never reaches dot repeat or a
macro. A request with `At` acts there and leaves every cursor where it was
(B75). `At` maps from `Base` through the edits since, and a request whose
position an edit since replaced is refused (B76).

## Keys

Keys are written in Vim notation: `d3w`, `<C-w>v`, `<Esc>`, `<CR>`,
`<Space>`. One parser reads them in config keymaps, macro text, `:reg`
output and the RPC `keys` call.

The machine keeps a keymap trie for each of normal, visual and insert mode.
A mapping runs keys, so an ex line is keys ending in `<CR>`. Plugin
functions come with plugins. The machine never maps the keys a mapping
runs. An operator waiting for its target, and a command waiting for its
characters, such as `f`'s or `ds`'s, take keys unmapped. While typed keys
start a longer mapping, `Feed` holds them and `Waiting` reports true. The
machine reads no clock, so the host waits its key timeout and calls
`Timeout` if no key comes first. A macro replays its keys through the
keymap, and dot repeat replays the keys the mapping ran.

A kind of buffer, such as an explorer, has a `vim.Keymaps` of its own, which
the editor lays over the machine's with `Machine.UseLocal` before each key.
The machine walks both tries: a local mapping runs as soon as its keys are
typed (N17), and otherwise the longer mapping runs, the local one on a tie,
as Neovim's `<buffer>` mappings win. A buffer's actions, such as a
explorer's open and split, are `<Plug>` commands its keymap maps keys to,
so a config table can move or drop each one. `""` in a table unmaps, which
for a local key lets the global mapping through, and `<Nop>` maps a key to
nothing. The finder's keymap is an insert mode one, so the machine runs a
`<Plug>` key in insert mode too. Its open action closes the finder after
the key, as closing feeds the machine `<Esc>` (B142).

A key closes a float that shows and keeps it for that key. When the key
runs `<Plug>(lsp.hover)`, hover moves the cursor into the float it closed
instead of asking the server again, so a remapped hover key enters a float
as `K` does (B142).

The terminal sends the arrows, `<Home>`, `<End>`, `<Del>`, `<PageUp>` and
`<PageDown>`. In normal and visual mode the machine reads each as the
command it stands for before anything else sees it (B132). The command
line keeps a cursor, which `Machine.LineCursor` reports, and a history of
`:` lines and one of searches for the session, which no file keeps (B133).
`<C-r>` waits for a register's name or `<C-w>`, as it does in insert mode
(B135).

`Machine.UseClipboard` turns on the `clipboard` option. `store` then writes
the host's clipboard after the default registers, and a put without a
register reads the clipboard and compares it with the unnamed register
(B137).

`Machine.Flash` reports what the last key yanked or put, and whether it
put it. The editor's `Undo` and `Redo` take what the kernel's listener
last heard changed, as the text is after it. The editor emits each as
`text.touched` with its kind and range (B313). `modules/flash` shows that
text as a decoration for `flash.time` milliseconds, through a timer, and
a change to its buffer clears it at once (B139).

`modules/start` is the start screen (B225). `cmd/fude` calls `Welcome`
for fude started with no file, which emits `editor.started` (B319). The
module reads the recent files and whether a session is kept through
`internal/keep`, and shows a `Screen` panel in place of the empty buffer.
`<CR>` returns the key its line starts with as `Keys`, which run as
typed (B320). Its `s` runs `modules/session`'s `<Plug>(session.restore)`
(B226).

`modules/surround` is `ys`, `yss`, `ds`, `cs` and `S` in visual mode
(B219). `ys` is an operator with `Chars` 1. Its name starts with `y`, so
the machine reads it after `y`. `ds`, `cs` and `S` are keys with `Chars`.
The machine reads them as its own commands, so `d` and `c` never wait for
a mapping. The machine collects the characters,
so dot repeats them. The module finds the pair through `Scope.Object`,
the machine's own `a(` and `2i"` (B322).

`modules/autopairs` pairs brackets and quotes (B202). Its keys are
`Typed`. The editor adds them with `Machine.Keyed` in insert mode, and the
machine runs each before the typed key's own work. A call with no edits
lets the key do what it does, so `<BS>` outside a pair deletes as usual. The finder
feeds its query with `Machine.Prompt` on, which runs none of them (B323).

`modules/hints` is the key hints (B172). The editor emits `keys.pending`
with the command being typed whenever it changes. A module that hears it
gets the hints in `Scope.Hints`, with each mapping's text and each group's
name. The editor reads them on the loop as it builds the event's scope. The module waits
`hints.delay` with a timer and shows a `Float` marked `Keys`. While that
float shows, the editor keeps the command waiting for its next key instead
of `key_timeout`, and `<Esc>` and `<BS>` act on it. The editor closes it
itself once no command is being typed (B326).

`modules/session` keeps the working directory's session (B226). The
editor sends `editor.quitting` on the loop, before the listeners stop. The
module reads `Scope.Session` then and writes it through `internal/keep`. The session is JSON in the
format `:restart` keeps. `<Plug>(session.restore)` reads it back, and its
result's `Restore` opens the files and builds the windows (B325).

`modules/pick` is `:pick help`, `:pick keymaps` and `:pick commands`
(B215, B266). A call reads the registry through `Scope.Keys`,
`Scope.Commands` and `Scope.HelpTags`. Only a call has them, since the
registry changes on the loop. A picked command or tag goes back as a
`Cmdline`, which types it as it is, with `<CR>` in `Keys` to run it. A
picked key goes back in `Keys` (B324).

`modules/jump` runs `s` (B218). Its `<Plug>(jump.start)` returns a result
with `Capture`, so each key typed next goes to its call with `key` in
`About`, before any overlay, until a result without it (B316). It finds
the text typed between the window's `top` and `bottom`, highlights each
match, and covers the character after it with its label (B315). A label
or `<CR>` returns a `Jump`, and the editor adds it to the jumplist.

`modules/bufferline` says what the top row lists (B258). It hears the
buffers open, close and change names, and on `config.reloaded` and
`option.set`, and
returns `Tabs`, each a buffer and the name it shows. The editor draws the
row from them each frame. It lights the current window's buffer, marks a
modified one, and leaves out what a guest may not show (B331).

`modules/pins` is `:pin` and its keys (B356). It keeps the host's pins
for each working directory in fude's state directory through
`internal/keep`, under the hash of the directory a session uses. A
guest's pins live in memory under its session's id, from `About` (B361). It
hears `window.moved` and keeps a pinned file's cursor as a line and
column, which a jump opens at (B357). Its status segments are its
session's own, and a change to the pins sets them on every pinned buffer
by id (B359). `:pin list` opens a `Scratch` of kind `pins`, and the
module's `Write` reads the buffer's lines as the new list (B358). It
hears `explorer.moved` for files that are not open (B360).

`modules/sticky` pins the lines of B217. It hears `window.moved`,
`window.opened`, `buffer.changed`, `syntax.updated` and `option.set`,
finds the functions and classes over each window's top through
`Scope.Context`, and returns `Pins` by window id for every window on the
event's buffer. The editor keeps a window's pins with the buffer they
were for, and draws those that still start a line above its top, with
their numbers, highlights and replacements. A result read from text that
has changed since pins nothing (B379).

`modules/guides` works out the guides of B153. On the same events and `buffer.opened`, it
reads the buffer's indent and tab widths from `About` and returns
`Guides` by window id: for each line from a window's height above the
window to one below it, the display columns of its guides. The editor
keeps them with the buffer they were for and puts them in the window's
frame as they are, and the client draws them on the line's blank cells
(B380).

`modules/window` is `<Plug>(window.*)`. `Scope.Window` says whether a
window is next to the current one that way, and the result's `Window`
moves to it, as `<C-w>h`, `<C-w>j`, `<C-w>k` and `<C-w>l` do. With no
window that way and `$TMUX` set, a job runs
`tmux select-pane -t $TMUX_PANE` with `-L`, `-D`, `-U` or `-R`. With
`$REX_BLOCK` set and no `$TMUX`, it runs `rex focus --wrap -s $REX_SESSION` with
the direction. tmux goes first, as its pane is the nearer one and
select-pane wraps at the edge. A guest's call runs neither, and `fude
--gui` unsets `$TMUX` and `$REX_BLOCK` as it starts (B244, B330). tmux's own
bindings decide which keys reach fude, so its `vim-tmux-navigator` pattern
has to name `fude`, and its check has to leave out `fude tail` and `fude
relay`, which share the name but read no keys (B140).

tcell reads both 0x08 and 0x7f as backspace. A terminal sends 0x7f for
backspace and 0x08 for `Ctrl+h`, and tmux passes both on as they are, so
the terminal client reads the tty through a wrapper that turns 0x08 into
`Ctrl+h` in the kitty keyboard protocol before tcell parses it (B141).

## Windows

A window shows one buffer and acts on it. It owns a cursor mark, a
top-line mark and a jumplist. The kernel only holds their marks, so another
window's edits move them (B23). Each buffer keeps its own changelist.

Every window a result opens goes through `placement` and `openIn` in
`editor/place.go` (D55). `placement` picks the first of a modifier's
place, `[open]` for the module that asked, the result's `Where` and the
kind's own, and a locked result skips the first two. `openIn` splits
beside the layout window under the current one, shows the buffer here,
or opens a float. `:window float help` is a result whose `Ex` runs `help`
with `Place` set. `Place` sets `Session.placing` until the next key, so a
result that comes later through a job's callback still finds it. `move` takes a window out of the layout
or the floats and puts it in a float, or beside the whole layout.

A zoomed window stays in the layout, and `layout` gives it all the room
after placing every window, so the others keep their sizes for when it is
not (B370). `Windows` sends it alone, and a change to the layout or the
focus leaving it unzooms.

A hidden window leaves the layout and keeps its buffer, cursor and the
`slot` it had: the window beside it, the split's direction, its side and
the size it asked for. It shows again there, or below the current window
once that neighbour is gone, and a hidden float goes back over the window
it opened from (B364).

A split shares its space equally until a window in it asks for a size,
with `<C-w>+` or `:resize` and the others (B193). The node that holds it in
the split keeps that size, in rows or columns, while every other node of
the split keeps its least. The rest share what is left, so a terminal that
shrinks shrinks the windows without a size first. `<C-w>=` drops every
size.

`modules/window` is `:split`, `:vsplit`, `:new`, `:vnew`, `:only`,
`:resize` and `:vertical resize`. `:split file` asks for a `Jump` of the
current buffer with `Split`, then `Ex` of `edit file`. Its `Paths` makes
the editor expand the file and refuse a guest's outside the project before
the call, as for `:e`. `:new` is a `Scratch` with `Split`. `:resize` asks
for a `WindowAction`: `height` for n, `taller` for +n or -n, and `height`
of 0 for as tall as it can be. Its plugs, mapped to `<C-w>+`, `-`, `>`,
`<`, `_` and `|`, size a window with the same actions and the count. `:close` stays in the editor, as `:quit`
does, because every panel's `q` runs it. The other `<C-w>` keys stay
there too (B91, B193).

A `WindowAction` of `bind` binds a window, which then does not wrap.
After each key, `level` in `editor/bound.go` puts every other bound
window's top line, cursor's line and first column level with the
current one's, counting the rows decorations draw between lines. A window
leveled to a row drawn above its top line hides the rows above that one,
until its top line moves. The diff module binds the windows in diff mode,
and draws its rows of fill as `Insert` decorations with `Lines`, which
show on the cursor's line too, so the rows the two windows count stay the
same (B523).

The window layout (splits) is outside the kernel. Until step 6 it lives in
`editor/`, and the terminal client draws what `Editor.Windows` returns. With
remote clients, each client gets its own windows (D16).
After an undo, the window that undid puts its cursor at the start of the
changed text, as Neovim does. Other windows only see their marks move.

## Registers

Registers belong to the vim machine and are shared by every window.
Unnamed, `"a` to `"z` with uppercase append, `"0` to `"9`, `"-`, `".`,
`":`, `"/`, `"%`, `"_`, `"+` and `"*` behave as in Neovim. `"+` and `"*`
go through the host's clipboard. fude's uses the OS clipboard command when
there is one, and OSC 52 in a terminal without one, such as over SSH.

## Transactions and the timeline

A transaction is a sorted list of non-overlapping edits, each a range and
new text relative to its base version. It also carries its id, which is its
origin and a sequence number counted per origin, and a label. The origin
is the client the edit came from, such as the terminal client or an agent.
A plugin's edit carries the origin of the client whose action or buffer ran
it, so a plugin's `gsip` undoes with plain `u`. The label names the author
(keys, a plugin, an agent) and the command's key text, which `:timeline`
shows (B31). `modules/timeline` is `:timeline`, `:earlier`, `:later`,
`:restore`, `:diff` and `:recover`. It reads a buffer's states through
`Scope.States` and their text through `Scope.StateText`. Its result's
`Travel` moves the text to a state, or with `New` restores one on top of
the newest, and the editor moves the windows' cursors. The timeline
window's keys travel, then list it again through `<Plug>(timeline.list)`.
`g-` and `g+` stay the vim machine's, through `Host.Step` (B328). The ids and the base
version are what step 6 and any later CRDT build on, so they exist from
step 1 even with one client.

The kernel applies a transaction only at its base version. `Map(pos, from)`
says where a position in an older version is now, or that an edit since
replaced it (B108). It reads a log of the last 4096 edit lists the kernel
made, so a position older than those maps to nothing. A request made
against an older version resolves at its mapped position, and is refused
when the position no longer exists (B76).

`UndoOrigin(o)` reverts origin `o`'s newest change still in the text. When
that change is the head node, it is a plain `Undo`, so redo keeps working.
Otherwise it reverts the change as one edit, from the text after it back to
the text before it. It moves that edit through the changes others made since
and applies it as a new node of `o`'s. It refuses when one of those changes
overlaps it (B109). The new node's `Reverts` names the change it undid, so
a timeline loaded again passes over both.

The kernel keeps a transaction log beside the timeline. A command such as
`dw` resolves to different edits at a different version, so the log stores
the resolved edits and the label, never only the command.

The vim machine may open a group through its host. Edits in an open group
apply and render immediately, and closing the group makes one timeline
node. Insert mode is one group (B7). `<Left>`, `<Right>`, `<C-w>`, `<C-u>`
and `<C-g>u` in insert mode close it and open a new one, as in Neovim.

A timeline node holds its parent, time, transaction id, label, edits, the
inverse edits and a rope root. The host supplies the time. Roots share
structure, so every node costs only the rope nodes its edits touched.

Undo only reverts the undoer's own transactions. When the undoer's last
transaction is the head, undo moves the head to its parent, and the next
edit starts a new branch (B30). When another origin has edited since, undo
appends a new node with the inverse edits, mapped through the later ones
(B77). With one client the first case is the only one, so this is plain
Neovim undo.

### Persistence

The kernel hands each new node to its `Store`. fude's store keeps an
append-only log per file under the timeline directory, one JSON record per
line. A `base` record holds a hash of the text the log starts from. Each node
gets a `node` record. Every write adds a `save` record with the head and a
text hash, and a clean close adds a `close` record. On open:

- If the disk text matches the last save, or the base, the timeline loads
  (B33).
- If nodes follow that save and no close does, fude offers them back with
  `:recover` (B34). This replaces swap files.
- If the disk text matches an earlier save, the timeline loads at that save.
- If it matches none, another program changed the file. The timeline loads at
  the last save, from the compressed copy of that text kept beside the log,
  and the change is applied as a node, line by line (B635). With no copy, or
  a text over 1MB, fude deletes the log and starts a new one.

## Events

The kernel reports only changes, through its listener. `editor/` turns
that into `buffer.changed` and emits the rest by name: `buffer.opened`,
`buffer.saved`, `buffer.closed`, `window.moved` when a key moves the cursor
or scrolls the window, `mode.changed`, `syntax.updated` when a parse lands,
`lsp.diagnostics`, `lsp.attached` once a server is ready for a buffer
(B284), `editor.focused` when the terminal gets the focus back
(B277), `buffer.shown` when the current window shows another buffer
(B314), `tabpage.changed` when a tab page opens, closes, moves or shows
(B545), `lsp.changed` when a language server's state changes (B317),
`lsp.refresh` with what a server asks to be asked for again, such as
`codeLens` for `workspace/codeLens/refresh` (B463), `lsp.notified` and
`lsp.requested` with a server's message fude does not handle (B532),
`lsp.message` with one for the user (B616),
`editor.started` when fude starts with no file (B319), `config.reloaded`
after `:config reload` and `option.set` with the name `:set` set (B331), `keys.pending`
when the command being typed changes (B326), `editor.quitting`
as it quits, on the loop (B325),
`explorer.read` when an explorer reads its directory, as it opens,
reads it again or the terminal gets the focus back (B126), `buffer.saving`
before a write, which waits for its handlers and
their callbacks or `format_timeout` (B282), `cwd.changed` after `:cd`,
`buffer.renamed` with the old path after an explorer renames a buffer's
file, and a plugin's own events, named `plugin.event`, which it emits with
`emit`. After each key and each module's result, the editor compares the
windows, the current window, the search, the macro being recorded, the
selection and the theme with what the modules last heard. It emits
`window.opened`, `window.closed`, `window.focused`, `search.changed`,
`macro.recorded`, `selection.changed` and `theme.changed` for what
changed (B346).

Each plugin that subscribes has its own list of events to hear, and
emitting only adds to that list, so it never blocks. An event of a name
and buffer already on the list replaces the one there. The editor loop
runs a turn for all the plugins at once. A turn hands every plugin that is
not busy its next event, with the buffer's text at that moment. One
goroutine runs the handlers of a turn one after another, as most take less
time than starting a goroutine. After a millisecond, another goroutine starts
on the handlers that are left, so a slow plugin delays the others by about a
millisecond.
A plugin that falls behind hears the newest state once, never the stale
ones in between (B57). The plugins of a turn share the parts of the scope
that describe the buffer and its windows. A later turn applies the answers
that came. Answers and new events never share a turn, so a key typed
between the two does not call a plugin that is handling an event. What a
handler asks for applies only if the text has not changed since. When the
text has changed, the event about the newer text follows.

Many modules hear each move of the cursor, and most answer with what the
window already shows. `Still` tells the frontend that the last queued work
changed nothing that shows, and the frontend then draws no frame for it.

## Decorations

A decoration is a mark range owned by a plugin, by a buffer for its
diagnostics, or by a session for its proposals, carrying a style.
It moves with edits like any mark, and goes when its owner unloads (B55).
Clients render them and know nothing about where they came from. Virtual
text and signs come with the behaviours that need them.

A decoration marked `Insert` draws its note in its style at its start,
among the text, as an inlay hint does (B216). One marked `Cover` draws its
note over its range, on the cursor's line too, padded to the range's
columns (B315). One styled `colour
#rrggbb` draws its range on that colour (B208, B209).

A module's decoration marked `Replace`, or a plugin's from `replace`,
draws its note in place of its range, which stays in the text (B295). The editor builds each window's
list of what draws in its lines and is not text: inlay hints, proposals'
text and replacements, leaving out replacements on the cursor's line and
a selection's. That list is `Window.Ghosts`. `vim.Rows`, `vim.Column` and
`vim.ColumnStart` take it as `[]vim.Inline`, so the editor's wrap and
scrolling, `gj` and `gk` through `Host.Shown`, and the client's drawing
count the same columns. The text's own columns, for indents, tabs and
block selections, leave it out.

A module's decoration with `Lines` draws them as rows of their own below
its line, or above it with `Above` (B299). The editor's list for a window
holds them by line as `Window.Virtual`, and its row count for a line adds
them, so scrolling and the client's drawing count the same rows. They
hold no text, so `gj` and `gk` pass over them. A line that shows its text
as it is draws none, but an `Insert` decoration's rows are ghost text,
which the cursor's line draws too, so a suggestion of several lines is one
decoration (B384). A decoration marked `Block` makes its lines show
their text together. While the cursor or a selection is on one, the list
leaves out the replacements and rows of them all (B300).

A module's decoration with `Image` names an image file (B303). The
editor loads it once, on a goroutine of its own, decodes it with the
standard library and keeps it as PNG with an id. The id starts from the
process id, so two fude processes in one terminal window do not share
ids. A client tells its session the pixels of a cell with `SetCell`, and
the image's rows are virtual rows that carry its id, the row and its
columns.

A decoration marked `Line`, or a plugin's from `shade`, shades its lines'
rows to the window's edge in its style's ground, as `Window.Grounds` gives
them by line (B296). It draws under the text's colours, and in place of
the cursor line's shade.
The debugger's stopped line uses it.

Marks live in a slice, which the kernel walks on every edit, and a deleted
mark frees its slot for the next one. Syntax highlights are not marks. The
syntax goroutine sends spans, and the frame moves them through the edits
since (B43). If decorations ever number in the tens of thousands, marks move
to a tree ordered by position that shifts lazily, as Neovim's marktree
does.

## One keystroke

```
key -> client -> grammar (keymap trie, mode state)
    -> edits when a command completes -> Transaction
    -> kernel applies -> timeline node -> event "buffer.changed"
    -> client renders from the new snapshot and current decorations
    -> modules react off the loop (reparse, lsp didChange, plugins)
```

Highlighting from the previous parse is mapped through the new edits, so
the frame never waits for a reparse (B43).

## Rendering

A line longer than its window wraps onto the rows below at the first
cluster that does not fit, as Neovim's `wrap` does. `vim.Rows` gives where
each row of a line starts. The editor scrolls the window by those rows and
the client draws them, so the two agree. With `wrap` off, which `:set`
changes per window, a line takes one row, and the window scrolls sideways
the least it must to show the cursor's column, as Neovim's `sidescroll` of
1 does. Rows past the end of the text show `~` (B37).

A frame draws only the lines that changed. For each line, the client keeps
what it drew the line from: the window's place and selection, and the
line's text, styles, cursor-line shade, matches, brackets, cursors,
proposals, note and indent. When a line draws from the same as in the
last frame, it keeps its rows. The gutter, the status line and the
cursor's line draw in every frame. The cursor's line draws so the client
knows where the cursor is. While a box,
the command line or a message is over the windows, and in the frame after
it, every line draws (B197).

`:set` changes the options of the current window, and the ones the
session's next windows start with, as Neovim's `:set` sets both the local
and the global value. It takes the names and values `config.toml` uses
(N4). `:set name value` sets one, `:set name` shows it, and `:set` alone
lists every option and setting. It never writes `config.toml`. `scroll_off` keeps that
many lines in view above and below the cursor's, at most half the window
(B116). `cursor_line` shades the cursor's line in a dark grey and shows
its number in bold (B117). `list` shows a tab as `>` and blanks, a
trailing space as `-` and a no-break space as `+`, in grey, as Neovim's
default `listchars` does (B118). A buffer with diagnostics shows a sign
column, two columns left of the line numbers, with the letter of each
line's worst diagnostic in its colour, as Neovim's `signcolumn=auto` shows
`vim.diagnostic`'s signs (B119). `ignore_case` and `smart_case` reach the
machine through `Machine.IgnoreCase`, so `/`, `:s` and their highlights
ignore case, and a pattern with an uppercase letter matches case with
`smart_case` (B120). With the cursor on a bracket, or just after one in
insert mode, the bracket and its match show bold and underlined, as
Neovim's matchparen shows them in a terminal. `vim.Pair` looks for the
match only within the window's lines, so a frame never scans the file
(B121). `expand_tab` reaches the machine through `Machine.ExpandTab`, so
indents are spaces only and `<Tab>` types spaces to the next
`indent_width` column (B122, N10).

A file in a git repository shows in the sign column how it differs from
git's index, as gitsigns.nvim does by default: `┃` on added lines in green
and changed ones in blue, `▁` in red under the line before deleted lines,
`▔` over the first line when the first lines went, and `~` on a change
that also deleted lines. fude reads the index's copy with `git show` off
the editor loop when it opens the file and when the terminal gets focus
back. When a frame finds the text changed, fude diffs it with that copy,
also off the loop and one diff at a time. A buffer diffs at most every
100ms, so typing in a long file copies its text a few times a second and
not once a key, and its signs trail the text by up to that. The diff
skips the lines both copies start and end with, so it reads only the
lines between. A diagnostic's sign wins on its
line, as Neovim puts diagnostics over gitsigns' signs. Without git on
the PATH, fude runs nothing and shows no git signs (B123).

A hunk is a run of changed lines from that diff: where it starts in the
text, how many lines it has there, and the index's lines it replaced. The
signs come from the hunks. `]h`, `[h`, `gH` and the preview diff the text
with the base again on the loop, so they act on the text as it is and not
on signs a diff off the loop has yet to update. A deletion's hunk starts
on the line its sign is on (B138).
`number` puts line numbers in a gutter at least 4 columns wide, and
`relative_number` numbers lines from the cursor's. With both, the cursor's
line shows its own number on the left, as in Neovim (B39).

A window's status line starts, in the current window, with the mode in
its colour, then the buffer's name with its directory dim, a dot when it
is modified, the git branch and the counts of errors and warnings. On the
right are the plugins' segments, the keys of a command being typed, the
filetype and the ruler, which the line drops first when it is too narrow.
`Window` carries the counts, and the modules' segments for the left, such
as the branch `modules/git` sets with `StatusLeft`. The editor keeps `Window.Ruler` in
Neovim's form, `line,col`, then `-vcol` when the screen column differs,
then `All`, `Top`, `Bot` or how far down the window is (B38), and the
client shows it as `line:col` with the screen column (B147).

Before the filetype goes the buffer's language server. fude asks servers
for `$/progress` in `initialize`, and keeps each piece of work a server
begins until it ends. `Window.Progress` is "starting" until the server
answers `initialize`, then the title, message and percentage of the work
it began first, or "" when it has none. While a frame shows progress, the
client draws a spinner and draws again every 80ms, so an idle editor runs
no timer (B161).

The client draws the command line in a box with a rounded border, a fifth
of the way down the screen and at most 60 columns wide, and the
completion menu under it, so the editor gives that `Menu` no place of
its own (B148). The last message is a toast in the top right corner,
drawn while `Message` returns it, so it goes with the next key as before
(B149). A yes or no question is not a message. The editor asks every one
through `confirm`, and `Confirm` returns it until `y` or `n` answers. The
client draws it in a box in the middle of the screen over dimmed windows
(B362). The RPC state carries it as `confirm`. `confirm` emits
`confirm.asked`, and the answer emits `confirm.answered` before it runs. A
module's `Confirm` with an ID goes through the same `confirm`, and its
answer reaches the owner as a callback with `yes` in `About`, as a `Pick`'s
does (B363). With both off the last row, `SetSize` gives the windows the whole
screen.

Every box is a `panel`: a rounded border on the editor's ground, cleared
inside to the same ground. A box-drawing line sits in the middle of its
cell, so a filled inside would leave a seam of the other colour between
the line and the fill, which a terminal cannot avoid. A row a
`menu.selected` span starts takes the raised colour, and the border cell
beside it becomes an accent bar. A `markup.rule` row joins the border with
`├` and `┤` (B150).

Setting a theme also builds its tint: every ground 35% of the way to black
and every colour of text 55% of the way to the tinted ground. A frame with
the command line or the finder open draws the windows in the tint, then
the box in the theme's own colours on the tinted ground, so nothing draws
twice and no seam shows (B151).

A `:s` being typed shows in the current window. `Machine.Preview` reads the
command line as a `:s` and returns the edits it would make on the visible
lines only, from the same code `:s` applies, so `:%s` on a large file costs
one screen. The editor shows them as search matches until a replacement is
typed, then as a struck-out `sub.old` decoration with a `sub.new` ghost
after it. Neovim's `inccommand` changes the text and undoes it, which here
would write every keystroke to the timeline log. The machine keeps up to 16
compiled patterns, as the search highlight and the preview take turns
(B154).

`:cd` makes every buffer's path absolute before it changes the working
directory, so a buffer opened by a relative name keeps naming its file,
and its language server URI stays right. `:e!` and the reload on focus
share `revert`, which puts the file's text in as one `reload` node, so `u`
brings the changes back (B155).

`:sort`, `:join` and `:retab` change only text, so the machine runs them
with its ranges. `:r` reads files, so the editor runs it.
`Machine.LineRange` reads the range an editor command starts with, and
returns it as a `vim.Range`.
`modules/shell` registers `:!`. It runs the command in `$SHELL -c` as a
job, with the range's lines on stdin when it has one, and keeps those
lines' text. Its output replaces them only while they are as it read
them. `:r !cmd` runs `:!` with a bang, which puts the output below the
line. `:r file` is `modules/shell`'s too. Its `Paths` makes the editor
expand the file's name and refuse a guest's outside the project, and the
module reads the file and puts its text below the line (B156).

Every message reaches a client through `Message`, so `Message` puts each
one into the session's history the first time it returns it. Code that
sets a message does nothing more. `modules/lists` is `:buffers`,
`:marks`, `:jumps`, `:changes`, `:registers` and `:messages`. It reads them
through `Scope`, in a call. `:marks`, `:jumps` and `:changes` return
`Places` with `Lines` of their own, which open list windows of places,
like the one `grr` opens (B157, B329). The newest one
is the editor's last list, an `api.Places` with the place last gone to in
`At`, which `Scope.Places` reads, in an event too. A result's `Places`,
or the finder's `<C-q>`, replaces it, and the editor emits `places.set`,
with `show` when the list asks for a window. `modules/places` reads each
list's places and shows the list in a panel of kind `list`. It keeps the
places of each list it showed by the panel's title, so `<CR>` in an older
list goes to its own. Its name is `list`, so its plugs stay
`<Plug>(list.next)` and the others. `]q` and the `:c` commands step
through the last list after its window closes. Each answers with a `Jump`
to the place and the list again with its new `At`. `:cdo` and `:cfdo` ask for `Each`, which the editor runs: it
marks every place first, so the marks keep them as the command edits,
then visits each and runs the command there (B194, B257, B347, N25). `<C-q>` in a finder sends its matches to
a list, a grep match as a place at its line and column, a file at its
start (B195). The places of `:pick diagnostics` and `:pick symbols` go
the same way (B196, B214).

`modules/buffers` is `:buffer`, `:bnext`, `:bprevious`, `:bdelete` and
`:enew`. `:b` finds a buffer in `Scope.Buffers` by its number, by text its
name holds, or as `#`, the current window's `Alt`, and shows it with a
`Jump` by `Buffer`. `:bn` and `:bp` step through the buffers of no kind
the session may show. `:bd` asks for `Close`, and `:bd!` for `Drop`. When
a buffer closes, the editor moves each window on it to the buffer it
showed before, or else to the next being edited. `:enew` is an empty
`Scratch`. `:update` runs `:write`, or `:write!` with a bang, when the
buffer is modified. `<C-^>` is `:b #` (B89, B155).

The client keeps a cell grid, diffs it against the previous frame, and
writes only the changed cells in one write. It wraps each frame in
synchronized output where the terminal supports it.

## Explorers

`:e dir`, `fude dir` and `-` open a directory as an explorer: a buffer of
its entries' names in the order `os.ReadDir` gives them, directories with a
trailing `/`, as Neovim's built-in `dir` plugin lists them. The buffer's
name is the directory with a trailing `/`, and it has no file. Its windows
show no line numbers and always keep a sign column, as Neovim's directory
ftplugin sets them. A directory already listed shows its buffer as it was
left, and `<C-l>` reads it again.

The editor reads a directory into an explorer, as it reads a file into a
buffer. What an explorer does is `modules/explorer`'s. Its plugs come with their keys as `Keys`, and the
explorer's own with `In` set to `explorer`, under `[keymap.explorer]`. An
entry opens through a `Jump`, which may `Split` the window, and an explorer
counts as a window on a file there. `<C-l>` is `:e!`, which reads a
explorer's directory again (B327).

`-` is mapped in normal mode to `<Plug>(explorer.up)`, in place of the `-`
motion, as Neovim does by default: it lists the directory holding the
current file or explorer, `N-` goes up N levels, and `1-` lists the working
directory. The module opens each explorer, by `-`, `_` or an entry, with
the cursor on the entry that leads to the current file or explorer. It sets
the `Jump`'s line for that. An explorer takes oil.nvim's
keys, while the machine is between commands: `<CR>` opens the entry under
the cursor, `<C-s>` and `<C-h>` open it in a split beside or below, and
`_` lists the working directory. `R` stays replace mode, as an explorer is
text to edit (B124).

An explorer is text to edit, as oil.nvim's buffers are. Reading an explorer
puts two marks on each entry. Text inserted at the start mark goes before
it, and text inserted at the end mark goes after it. A line added beside
an entry is then a line of its own. `:w` reads the edits as changes:
- An entry's line is the one its marks are on. A different name there
  renames the entry.
- `dd` makes an entry's marks meet, and the entry is deleted. `cc` makes
  them meet too, but leaves them on one line no other entry has, and that
  line keeps the entry.
- A line no entry has creates a file, or a directory when it ends in `/`.
- A name both deleted and created is a line that moved, which changes
  nothing.
fude asks first, with the number of files in each directory it would
delete. If a new name exists already, it changes nothing. On `y` it
renames each entry to a temporary name and then to its new one, so two
entries can swap names. Then it deletes, with what a directory holds, and
creates. Open buffers of renamed files follow them, and fude reads the
explorer again (B125).

`modules/explorer` registers a `Write` for the kind `explorer`, which the
editor calls on the loop for `:w`. The call reads the entries' marks
through `Scope.Entries` and returns a `Confirm` with the question and the
paths it would change. The editor checks those paths for a guest (B245)
and asks. On `y` it calls again with `confirmed` in `About`. The module
changes the directory and returns the renames as `Moved`. The editor then
reads the explorer again and runs what follows the write, such as `:wq`'s
quit (B327).

An explorer in a git repository shows each entry's git status as a sign,
which `modules/git` puts there. A call about an explorer names its
directory as `explorer`. On `explorer.read`, the module runs, as a job,
`git rev-parse --show-prefix` in the directory, because git names paths
from the repository's root. Then it runs `git --no-optional-locks status
--porcelain -z -- .`. That flag stops git from taking the index lock, so a
git command run in a terminal at the same time does not fail. A change
below a directory marks the directory. The module signs each entry's line
with a decoration, so a sign moves with its line (B126).

An explorer shows a note after some names: where a symlink points, or a
mark for an executable or special file. `modules/explorer` puts each note
there as a decoration. On `explorer.read` it reads every entry's note with
`lstat`, off the loop, and decorates every line. It keeps the notes by
name until the explorer is read again. After an edit it decorates only
the lines the edit changed, from the notes it kept. A directory of 5000 entries shows its
notes and icons 17ms after it opens (B127).

With `icons` on, an explorer's icons take two columns at the right of the
gutter, not inline before the name as Neovim's virtual text puts them.
The text then starts at the same column on every row, so the cursor,
wrapping and sideways scrolling need no change. The module decorates
each line with an `Icon` decoration, whose sign the editor draws in that
column. The icons are a table of names and extensions in
`modules/explorer`, from mini.icons. The module decorates the lines again
when `icons` is set or the config is read again (B128, B337).

## EditorConfig

The editorconfig module reads a file's `.editorconfig` files once, as it
opens, from its folder up to the first with `root = true`. Each section's
glob becomes a regular expression, with a group for each `{n1..n2}`
checked after the match. It sets what they give on the buffer (B283). The
buffer keeps what modules set, `indentWidth` and `tabWidth` look there
before config.toml, and `fit` applies `expand_tab` over the window's
options as it applies a filetype's (B238).

## Formatting on save

With `format_on_save`, `write` formats before `writeOut` writes. A
filetype's formatters run off the loop, each in its root's folder or the
file's. The text goes through each from stdin to stdout. fude leaves out
a formatter whose program is not on PATH or whose required root is
missing. With `format_first`, only the first one left runs (B171). Their output
becomes one edit for each run of changed lines, from the line diff the
timeline uses, so marks on the lines kept stay. When no formatter is left, fude asks the
first language server that formats. `gq`, `:format` and saving
share `formatWith` and `reformat`, which applies the edits as one node and
drops them when the text changed meanwhile. A timer writes the text as it
is after `format_timeout`, so a formatter or server that hangs cannot hold
the write (B136). `:format` and `gq` run the same formatting without the
write, and keep only the edits inside their lines (B65, B234).

## Command line completion

The machine keeps the command line, and `editor/` completes it, since only
the editor knows the commands, files, options and buffers. Keys reach the
completion before the machine while a `:` line is typed. `Machine.SetLine`
puts a completion in the line, and `vim.ExNames` lists the machine's own
commands. The menu offers one full name for each command, so `:w` gained
`:write`. The word being completed is the command's name, after any range
such as `'<,'>`, or its argument after the first space. For `:set` it is
the argument's last word. A path completes in the directory typed so far.
Reading a directory of 10,000 entries takes 10ms and matching them 1.5ms,
so the menu that shows while typing completes a path off the loop. It
shows the result only if the line has not changed by then. `<Tab>`
completes at once. Each command line reads a directory once and keeps its entries. The menu is a `Menu` the
editor places above the command line, under the word, at most 10 rows
tall (B131).

## Finder

`:pick files` opens a float whose buffer is the query, in insert mode, so every
insert key edits it. Keys reach the finder before anything else: `<CR>`,
`<C-n>` and `<C-p>` are its own, and the rest go to the machine. When the machine leaves insert mode, by `<Esc>` or a mapping to
it, the finder closes. The editor places the box in the middle of the
screen, at most 80 columns and 20 rows, through `Menu`'s `X`, `Y`, `W`
and `H`, and the terminal draws it there.

`modules/files` is `:pick files` and `:pick buffers`. In a repository the
files come from `git ls-files -z --cached`, then the untracked ones from
`git ls-files -z --others --exclude-standard`, which walks every folder.
On Chromium's 511,910 files the first takes 75ms and the second 1.1s.
Elsewhere they come from a walk of the working directory that skips
`.git` and unreadable directories. The module opens the finder with no
items and lists the files in a stream job, off the loop. It emits the
tracked files, and its callback fills the finder with them in a `Pick`
marked `Update`, then again with every file at the job's end. `<C-g>` tells the pick's callback
`all`, and the module lists the files again (B321).

Matching uses fzy's algorithm, as `matchfuzzy()` does, so the ranking is
the same. A dynamic program over the query and the path scores each
matched letter by what comes before it:
- 1.0 after the letter matched before it
- 0.9 after `/`, and at the start
- 0.8 after `-`, `_` or a space
- 0.7 for a capital after a lower case letter
- 0.6 after `.`
Each letter skipped costs a little. Scores are whole thousandths, so no
rounding splits a tie, and a tie keeps git's order. A byte search drops
a path that lacks the query's letters in order before any scoring. The
program scores each letter only from where it first fits, after the
letters before it, to where it last fits, before the letters after it.
It works out a letter's bonus only where that letter is. A list of 8,192
paths or more splits across the cores, and each core sorts its share.
The box reads the matches, and merges the shares, only as far as the
rows it shows and the rows it gives a frontend. Matching runs off the
loop, one match at a time, and a match for a query since typed over
stops early. A query that grows searches only the last matches, kept in
git's order, so a query typed a letter at a time ranks as it does typed
at once. A query cut back to one it grew from shows that one's matches
again, with no search. 4,000 paths take 0.4ms for one letter, 125,000
take 3ms, and Chromium's 509,413 take 14ms. The box shows the last
matches until the new ones come (B129).

The marks come from the same dynamic program kept whole over each
letter's places, for the visible rows only: from the last letter back, each takes the last place that
leads to the best score, or the place a run of letters needs, as fzy's
`match_positions` and `matchfuzzypos()` do. Scoring keeps two rows, and
both share the function that fills one (B152).

On a screen of 60 columns or more, the list takes two fifths of the width
and a preview box the rest, up to 160 columns in all. `Menu.DocW` is the
preview box's width. The preview is the start of the selected file, cut to
the box, with tabs as 4 spaces. `syntax.Highlight` colours it by the
file's extension, which takes over a millisecond, so fude reads and
highlights it off the loop, one at a time, when the selection changes. The
old preview shows until the new one comes (B130).

`:pick grep` opens the same finder in grep mode. Each change to the query runs
`rg --fixed-strings --smart-case` off the loop, or `git grep -F` with `-i`
for a query without capitals when `rg` is not installed. One search runs
at a time, as matching does. fude reads at most 1000 lines of its output
and kills it after them. A match is `path:line:column:text`, and the
preview starts a third of its rows above the match's line (B134).

## Paths

```
$XDG_CONFIG_HOME/fude/config.toml   settings, keymaps, plugin list
$XDG_CONFIG_HOME/fude/plugins/      .wasm files
$XDG_CONFIG_HOME/fude/plugins.lock  the commit each repo's plugin is pinned at
$XDG_CONFIG_HOME/fude/queries/      tree-sitter queries that override shipped ones
$XDG_STATE_HOME/fude/timeline/      timeline logs, keyed by file path
$XDG_STATE_HOME/fude/tasks          the folders whose start tasks the user allowed
$XDG_DATA_HOME/fude/grammars/       grammars and their queries, loaded at runtime
$XDG_DATA_HOME/fude/plugins/        installed plugins, by repo and commit
```

Without the variables, these are `~/.config`, `~/.local/state`,
`~/.local/share` and `~/.cache`. On Windows the config directory is
`%APPDATA%`, which roams with the user, and the others are
`%LOCALAPPDATA%`. A variable that is set wins on every system.

## Config

`editor.Start` reads `config.toml` once (D27, D31). It holds:

```toml
indent_width = 0     # columns >, <, <C-t> and <C-d> shift by, 0 for the tab width
tab_width = 8        # columns a tab shows as (B237)
key_timeout = 1000   # milliseconds a mapping prefix waits (B84)
large_file = 2       # megabytes over which syntax and LSP stay off (B83)
center = false       # start with the windows centered, as :center toggles (B199)
terminal_height = 33 # percent of the screen a terminal or task window opens at (B205)
split_below = true   # false opens :split above (N16)
split_right = true   # false opens :vsplit left (N16)
autocomplete = false # show completions while typing, in insert mode and a command line (B67, B131)
completion_sources = ["lsp", "snippet", "path", "buffer"] # where completions come from, in order (B206)
socket = "/run/user/1000/fude.sock" # where clients attach, instead of one path per process (B97)
number = false       # line numbers, which :set number changes per window (B39)
relative_number = false # numbers from the cursor's line (B39)
wrap = true          # long lines go on the rows below, else the window scrolls sideways (B37)
scroll_off = 0       # lines kept in view above and below the cursor's (B116)
cursor_line = false  # shade the cursor's line (B117)
list = false         # show tabs, trailing spaces and no-break spaces (B118)
ignore_case = false  # searches ignore case (B120)
smart_case = false   # with ignore_case, an uppercase letter matches case (B120)
expand_tab = false   # indent with spaces only (B122)
format_on_save = false # format before :w writes (B136)
format_timeout = 1000  # milliseconds a format may take (B136, B234)
clipboard = false    # yanks, deletes and puts use the system clipboard (B137)
sign_column = false  # keep the sign column when there are no signs (B143)
color_column = 0     # the column of the text to shade, and how wide :center is (B200)
icons = false        # nerd font icons in explorers and diagnostic signs (B128)

leader = "<Space>"   # what <Leader> in a mapping stands for (B144)
theme = "dark"       # dark, light, or a base16 scheme such as "~/.config/stylix/palette.json" (B145, B146)

[keymap.normal]      # and [keymap.visual], [keymap.insert]. Keys map to keys.
"<Leader>w" = ":w<CR>"
"-" = ""             # "" drops a mapping, fude's own too, and "<Nop>" does nothing (B142)

[keymap.groups]      # names of the keys mappings start with, for key hints (B172)
"<Leader>s" = "search"

[module.autopairs]   # where a module's options start, which :set takes as autopairs.enabled (B377)
enabled = true       # a bracket or quote typed comes with its closing one (B202)

[keymap.explorer]     # or any kind of buffer's, fude's or a module's such as [keymap.pins]: its own keys (B142, D53)
"<C-h>" = ""
"<C-v>" = "<Plug>(explorer.vsplit)"

[filetype.go]        # overrides for buffers of that filetype (B94)
indent_width = 4
expand_tab = false   # and wrap, color_column, while a window shows its files (B94)
format = ["goimports", "gofumpt"]   # formatters, run in turn by format_on_save (B136)
format_first = false # true runs only the first that applies (B171)
format_on_save = true # over the top-level one, for this filetype (B136)
lsp = ["gopls", "golangci_lint_ls"]   # its language servers, by name, in order (B167, B169)
language_id = "go"   # what its servers hear the files are written in, the filetype unset (B530)

[formatter.prettierd]   # a formatter, all optional (B136, B171)
command = ["prettierd", "{path}"]   # reads stdin, writes stdout; its name when unset
root = [".prettierrc", "package.json"]   # it runs where the first is found
workspace_required = false   # true runs it only under a root file

[lsp.gopls]          # a language server, all optional (B167)
command = ["gopls"]  # its name when unset, or a list of commands, the first found running (B536)
connect = ""         # a host:port to connect to in place of running command (B538)
files = ["*.go"]     # the files it is for, by name or the end of the path (B169)
workspace_required = false   # true starts it only under a root file (B169)
root = ["go.work", "go.mod", ".git"]   # marks a project's root, most wanted first, names, patterns, groups or tables (B528, B533)
requires = []        # files one of which must be from the file up to the root (B534)
excludes = []        # files none of which may be (B534)
fallback = ""        # the root with no root file: cwd, home, or the file's folder (B535)
capabilities = {}    # over what fude tells the server it can do, false removing (B537)
init_options = {}    # sent with initialize (B168)
env = { GOFLAGS = "-tags=integration" }   # variables it runs with (B529)
answers = {}         # answers to its requests fude does not answer, by method (B531)

[lsp.gopls.settings.gopls]   # what workspace/configuration answers, by section (B168)
gofumpt = true

[filetype.toml]
files = ["*.toml.tmpl"]   # more files of the filetype, by name (B164)

[[plugin]]           # one table per plugin, loaded after the first frame
path = "plugins/wordcount.wasm"   # a .wasm or a folder to build, relative to $XDG_CONFIG_HOME/fude
capabilities = ["buffer.read", "ui", "process"]
programs = ["git"]   # what process may run (B48)

[[plugin]]
repo = "github.com/y3owk1n/fude-org"   # installs from the repo (B596)
version = "v0.4.0"   # a tag, branch or commit, the newest release it loads when unset
capabilities = ["buffer.read", "ui"]
```

fude shows an error with its line, and the settings after it keep their
defaults (B93). `editor/` keeps the settings and gives the machine the
indent width through `Host.IndentWidth`.

## Plugin ABI

Core wasm on wazero (D8). A plugin carries its manifest in a custom
section named `fude` (D77), and exports `memory`, `alloc(n) -> ptr`,
`call(id, a, b, c) -> i64`, which runs what it registered, `on_event(ptr,
len)` when it subscribes to events, `callback(id)` when it asks for a
timer, and `_initialize`, `init` or both.
fude runs `_initialize`, where a compiler such as TinyGo puts the program's
setup, then `init`, together under the init budget, and either may register
and subscribe (D35). `on_event` gets the event's name, and for some events
a space and a detail. For `mode.changed` the detail is the new mode. For
`window.moved` it is the cursor and the window's top, as `cursor top` (B182).
For `buffer.changed` it is where the change starts and ends in the text
after it, as `start end`. Changes the plugin hears of as one come as one
range that covers them all, with an older one moved through the edits
after it (B183). `on_event` reads the text of the buffer the event is
about. It runs off the input path
under a budget of 100ms. A plugin imports host functions from the module `fude`, gated by capability:

| Capability | Grants |
|---|---|
| `buffer.read` | read the text, where its lines start, its syntax nodes, and every open buffer's text |
| `buffer.write` | edit the text |
| `ui` | decorations, signs, notes after a line, statusline segments, floating windows, read-only windows, lists to pick from and questions, moving the cursor, opening project files |
| `fs.read` | read and list files, and their sizes and times, under the project root and the declared paths |
| `fs.write` | write, rename and delete files and create folders under the project root and the declared paths |
| `process` | spawn a declared program |
| `net` | get http and https URLs on declared hosts |
| `lsp` | send requests and notifications to the buffer's language servers, and answer their requests |
| `keys` | run keys as typed, which may run any command |
| `grammar` | build and load the grammar the plugin names, native code outside the sandbox (D71) |

Each call reads a `plugin.Scope` that the editor loop builds before the
call. It holds the text of the buffer the call is about, its `context`,
and a snapshot of every open buffer. A call off the loop reads text that
does not change under it. When the buffer has syntax, the scope also has a
copy of its last tree, moved through the edits since, for `Node`. Each
call that takes a scope frees the copy when it ends, since the original
may be freed off the loop once a newer parse lands (B189).
The plugin passes text as a pointer and length into its memory. The host returns text by calling the
plugin's `alloc` and writing there, and returns the `i64` `ptr<<32|len`. A
negative result is an error: -1 when the plugin did not declare the
capability, -2 for a range outside the text, -3 when its memory could not
take the result, -4 for a file outside the project and the plugin's
`paths` or one that cannot be read or written, -5 for a program the plugin may not run or one that failed, -6 for a
host it may not reach or a request that failed.

| Function | Capability | Does |
|---|---|---|
| `log(ptr, len)` | none | adds a line to fude's log |
| `now() -> i64` | none | the time of day, in nanoseconds since 1970, as a plugin has no clock of its own (B386) |
| `zone() -> i32` | none | how many seconds the local time is ahead of UTC, as a plugin has no time zones (B386) |
| `setting(ptr, len) -> i64` | none | the value of the plugin's setting by its name, as text, or -2 for a name it has none of (B178) |
| `context(ptr, len) -> i64` | none | the value of what the call is about by its name, or -2 for a name it has none of. Every call has `buffer`, `path` and `filetype`, of the buffer it is about, and `mode` (B176) |
| `text_len() -> i32` | `buffer.read` | the length of the text |
| `text(start, end) -> i64` | `buffer.read` | the text in `[start, end)` |
| `lines() -> i32` | `buffer.read` | how many lines the text has |
| `len_of(id) -> i32` | `buffer.read` | the length of the text of the buffer `id` |
| `text_of(id, start, end) -> i64` | `buffer.read` | the text of the buffer `id` in `[start, end)` |
| `line_of(pos) -> i32` | `buffer.read` | the line that holds `pos`, from 0 |
| `line_start(line) -> i32` | `buffer.read` | where `line` starts |
| `register(ptr, len) -> i32` | none, in init only, and `buffer.read` for a `Typed` key, a `Completer` or a `Write` | adds the JSON `api.Registration` at `ptr`, of any kind and with any field a module's has, which `call` runs by its `ID`. A `Typed` key hears each key typed before it does its own work, so a plugin without `buffer.read` would learn what is typed (D51) |
| `subscribe(ptr, len) -> i32` | none, in `init` only | hears the event named through `on_event` |
| `read(ptr, len) -> i64` | each field's | reads the field of the call's `api.Scope` that the JSON `{"Name": name, "Args": [...]}` at `ptr` names, and returns a JSON list. For a func, the list holds what it returns when called with `Args`, an error as its text. For any other field, the list holds the field. It returns -2 for a name the scope does not have, or for arguments the func does not take or fails on. A plugin reads `Text` through `text` and the other text functions, and never reads `Free` (D51) |
| `result(ptr, len) -> i32` | each field's | asks for what the JSON `api.Result` at `ptr` holds, as a module's call returns it. fude applies it once the call returns. Its lists add to those the call asked for before, and its other fields replace theirs. fude takes none of it when a field needs a capability the plugin did not declare (D51) |
| `read_file(ptr, len) -> i64` | `fs.read` | the file at the path, relative to the project, the directory fude started in, or under the plugin's `paths`. fude refuses a path that leads outside them, through `..` or a link (B47, B585) |
| `list_dir(ptr, len) -> i64` | `fs.read` | the entries of the folder at the path, where `read_file` reads, each name followed by `/` for a folder and ended by a NUL byte (B586) |
| `stat(ptr, len) -> i64` | `fs.read` | what is at the path, where `read_file` reads: `d` for a folder or `f`, its size and when it last changed in nanoseconds since 1970, separated by spaces, or nothing when nothing is there (B586) |
| `write_file(ptr, len, data, data_len) -> i32` | `fs.write` | writes the text at `data` to the file at the path, in the project or under the plugin's `paths`, through a file beside it that takes its place. fude refuses a file open in a buffer with changes not written, and reloads a buffer open on it without changes (B587) |
| `make_dir(ptr, len) -> i32` | `fs.write` | creates the folder at the path, where `write_file` writes, and the folders above it (B587) |
| `rename(ptr, len, to, to_len) -> i32` | `fs.write` | moves the file or folder at the path to the one at `to`, both where `write_file` writes, and a buffer open on it follows (B587) |
| `remove(ptr, len) -> i32` | `fs.write` | deletes the file at the path, where `write_file` writes, and refuses a folder (B587) |
| `run(ptr, len) -> i64` | `process` | what the program prints, run with its arguments, NUL-separated, in the project. It must be in the plugin's `programs`, and the call's budget stops it (B48) |
| `http_get(ptr, len) -> i64` | `net` | the body of the http or https URL, up to 16MB. Its host, and any host a redirect leads to, must be in the plugin's `hosts`, and the call's budget stops the request (B49) |

`register` takes an `api.Registration`, whose id fude runs it by through
`call(id, a, b, c)`. Kind 0 is an ex command and kind 3 a key in normal
mode, both called with `(cursor, count)`. Kind 4 is a key in insert mode,
called with `(cursor, 0)`. The cursor then goes after the text of its
first edit, as typing that text would leave it (B177, B179). An ex command's `context` has
`args`, the text typed after its name, `bang`, `true` when `!` followed the
name, `first` and `last`, where its range's first and last lines start,
and `ranged`, `true` when it was given a range. Without one, the range is
the cursor's line (B175). Kind 1 is an operator, called
with `(start, end, linewise)`. Kind 2 is a text object, called with
`(start, end)` and returning `start<<32|end`, or a negative number for
none. fude adds them to the machine as its own: operators and objects with
`Machine.Operator` and `Machine.Object`, and a key by mapping it to
`<Plug>(plugin.keys)` and adding that with `Machine.Command`. So they compose with every built-in,
and macros and dot repeat replay them (B52, B54). A call that fails unloads
the plugin, and using what it added then says the plugin is unloaded.

A plugin declares its capabilities in `config.toml`, for `process` the
programs it may run as `programs = ["git"]`, and for `net` the hosts it may
reach as `hosts = ["api.github.com"]`. For `fs.read` and `fs.write`,
`paths = ["~/notes"]` adds folders outside the project (B585). A call outside the
declared capabilities returns -1, and fude logs it to
`$XDG_STATE_HOME/fude/log` (B50). Its table's `options`, such as
`options = { depth = 3 }`, start the options it defines (B178, B377).

The edits a call asks for apply as one transaction once the call returns,
after its decorations, so its edits move them. A call that traps or runs
past its budget leaves no edit and no decoration (B53), and starts no
timer and no job.

Timers and jobs come back through the plugin's listener, as events do, so
the plugin handles one at a time. The editor counts the plugin loads, jobs, timers and requests under way, and each
listener knows whether it holds an event, so `Session.Idle` says when
none is left. A test waits for it before it checks that something did
not happen. A timer's
callback runs once, after its delay. A job is a program or a get with no
budget, which `Plugin.Work` runs through the same checks as `run` and
`http_get`, at most 8 at once for a plugin. fude runs a stream job's
callback with each line its program prints, as it prints it, and once more
at its end with `done` true (B339). The callback is about the current
buffer, or the one under the finder, whose query is no buffer the
listener knows (B291). A `Fed` stream job's program keeps
its stdin open. The editor keeps each running stream job on its
listener. It hands the text of each `Send` to the job's `Work` on
`Job.Feed`, from a goroutine that waits for the one before. So the text
keeps its order, and the loop never waits on a program that does not
read. A `Send` with
`Stop` cancels the job's own context. A plugin's fed programs take none of
its 8 job slots but 8 of their own, and one more fails at once, as a slot
may never free (B385). Its callback reads `output`,
and `error` when it failed, from its `context`. Each callback runs under
the event budget, about the buffer the call that asked was about, and not
at all once that buffer closes. Unloading the plugin cancels its
listener's context, which stops its jobs (B180, B181).

Tables in `plugin/` name the capability each field of `api.Result` and
`api.Scope` needs, and fude panics at start when a field has no entry. Some fields
need more than their capability. A
job's program must be in `programs` and a URL's host in `hosts`. A
terminal runs through the shell, so the shell must be in `programs`. An
image decoration's file must be in the project and its address on a
declared host. A `Jump`'s path must be in the project. `Set` of an option
that is not a buffer's own needs `keys`, as `Ex` does, because a plugin
could set any setting with it, as typing `:set` does. Each name in `Emit`
is the plugin's own event, which fude names after it. A plugin's stream job
runs a program, since a plugin's calls take turns and its own code cannot
run as a job (D51).

Each plugin gets its own wazero runtime, so each has its own memory limit,
64MB (`WithMemoryLimitPages` is per runtime). Each runtime's compilation
cache uses the same folder, `$XDG_CACHE_HOME/fude/wasm`, so a plugin
compiles once across runs. A plugin compiles before its init budget
starts, which covers only its code. Plugins compile and run
`init` on their own goroutines, started after the first frame (B56).

Calls into one plugin take turns. Every call carries a context with its
budget: 200ms for `init`, 100ms for an event, and 16ms, one frame, for an
operator, target or command on the input path. With
`WithCloseOnContextDone`, wazero stops the plugin at its next loop back-edge
after the deadline. Compiled code is never preempted mid-loop, so host
functions never block. A stopped or trapped instance is closed and its state
is lost. fude unloads it and tells the user which plugin (B51, B53). It can
be instantiated again from the compiled module without recompiling.

`:plugin reload` reads the `[[plugin]]` tables of config.toml again,
closes every plugin and takes out what it added: its commands, keys,
decorations, segments, help and key hints. Then it loads the plugins as at
startup, each from its file, so a rebuilt `.wasm` runs at once.
`Editor.setup` holds first what each session's machine gets before the
plugins. A reload keeps that part, and the plugins add theirs again as
they register (B191).

Plugins are written in Go with `sdk/`, a module of its own that imports
only `api/` of fude's (D36, D51). The package registers Go functions from the
plugin's `init` functions, which TinyGo runs in `_initialize`. It keeps
them in a table, and its `call` export runs them by id. It also exports
`on_event`, and `alloc`, which keeps the buffer it hands fude in a package
variable until the plugin has read it. `sdk.Register` and `sdk.Do` send an `api.Registration` and an
`api.Result` as JSON through `register` and `result`. The sdk's other
helpers, such as `Edit` and `Decorate`, call them.
`sdk/fude.json` is the TinyGo target
plugins build for. It is `wasm-unknown`, which imports no WASI, with the
conservative collector and a 64KB stack, as the target's own collector
never frees memory. `fude plugin
new` writes a plugin that requires the sdk of fude's release, or the newest
for a build that is not one, so a release tags `sdk/vX.Y.Z` beside
`vX.Y.Z`. `fude plugin build` builds a plugin with that target and without debug
info, which would make it twenty times its size, finding it through `go list -m` in the plugin's
module (B173).

The manifest is `fude.toml` in the plugin's folder, which `fude plugin
new` writes with a release workflow (B602):

```toml
name = "wordcount"
capabilities = ["buffer.read", "ui"]
programs = []        # what it asks to run, which fude plugin add grants
hosts = []
```

`fude plugin build` checks it, then appends it to the `.wasm` TinyGo
wrote as JSON in a custom section named `fude`, with `sdk` set to the
version `go list -m` gives the sdk, empty under a `replace`. A custom
section is valid anywhere in a module, so it goes last. `plugin.Manifest`
reads it by walking the module's sections, ids and LEB128 sizes, without
a runtime, so the installer checks a download before it compiles it.
`plugin.Load` refuses a `.wasm` with none, and one whose sdk is older
than `plugin.OldestSDK` or newer than the running fude, as
`debug.ReadBuildInfo` gives `cmd/fude`'s version (B603). A build that is
no release has no upper bound. `OldestSDK` moves only with a change that
breaks the ABI. The plugin's name is the manifest's, and
`Plugin.Capabilities` holds the grants the manifest lists too, so every
check of a capability, the grammar's and a guest's too, reads what the
plugin may use (B604).

`plugin/plugintest` runs a plugin in `go test` without fude (B192). It
loads the `.wasm` with `plugin.Load`, as fude does, and calls it with a
scope over a string, the only open buffer. A test gets the call's
`plugin.Result`, and `Apply` makes the edits it asks for. Timers, jobs,
requests and picks stay in the result, and the test runs their callback
itself with `Callback`. `plugin/` is a Go module that requires wazero
and `api/` (D45), so a plugin's own module can require it (D37).

Test plugins are written with the sdk, each a folder in `plugin/testdata`.
`just wasm` builds each with `fude plugin build`, and the `.wasm` it builds
sits beside the source, so tests never need TinyGo.

## Installing plugins

`internal/install` installs a repo's plugin and keeps the lock, for the
editor and for `fude plugin add`, `install` and `update` (D76). It runs
git and http off the editor loop, and the editor applies what it returns
on the loop through `Queue`.

`plugins.lock` is TOML beside config.toml, one `[[plugin]]` per repo,
keyed by the repo, since fude learns the manifest's name only once it
has the `.wasm`:

```toml
[[plugin]]
repo = "github.com/y3owk1n/fude-org"
version = "v0.4.0"
commit = "3f9c..."
sha256 = "b1e0..."   # only for a .wasm from a release, as a build differs by machine
```

The installed `.wasm` is
`$XDG_DATA_HOME/fude/plugins/<repo>/<commit>.wasm`, written through a
file beside it and a rename, so a file there is never partial. At startup a table
whose lock entry has its file installed loads at once, with no network.
A table whose `version` is set and differs from the lock's installs
again, and one with no `version` keeps what the lock pins.

A repo of the form `host/owner/name` is `https://host/owner/name`, and
anything else is a git URL as git takes it. To resolve a version, `git
ls-remote --tags --refs` lists the tags, and the `vX.Y.Z` ones, newest
first, are the releases. With no `version`, the installer walks the
releases, and with a tag it takes that one. For a release it gets
`<url>/releases/download/<tag>/<name>.wasm`, with `<name>` the repo's
last part, and reads its manifest. It takes the first whose sdk fude
loads (B603), and with a sha256 locked, it refuses a download that does
not match. A 404 means the release has no `.wasm`. On a 404, and always for a
branch or a commit, git fetches the commit alone at depth 1 into a
temporary folder, as a grammar build does, and `plugin.Build` builds
it. A built plugin has no sha256 in the lock, so another machine builds
the same commit.

`:plugin update` resolves each repo again, skips a pinned tag or
commit, and installs what is newer than the lock. Before it writes the
lock it compares the new manifest's capabilities with the table's, and
keeps the old version when the table does not grant one. Each install
or update writes the lock through a rename, drops the entries of repos
config.toml no longer lists, and removes the installed files the lock
no longer names.

A folder in `path` builds off the loop with `plugin.Build` when its
`.wasm` is missing or older than a `.go` file, `go.mod`, `go.sum` or
`fude.toml` in it, then loads. The editor counts installs and builds
under way with the plugin loads, so `Session.Idle` waits for them, and
keeps each plugin's state for `:plugin`: installing, building, not
installed, failed with why, or disabled this session (B599, B600).
The editor keeps the plugins `:plugin enable` and `disable` chose, by
their source, so `:plugin reload` keeps a disabled one out.

The install test serves a bare git repo from `net/http/cgi` running
`git http-backend`, and the release asset from the same server, a
checked-in testdata `.wasm`. The test needs git, as the grammar tests
do, but neither TinyGo nor the network.

## Syntax

tree-sitter through cgo, with the official `go-tree-sitter` binding (D32).
`syntax/` is a Go module of its own (D43). It reads text through its own
`Text` and `Edit`, which core's snapshot and edits satisfy, and imports no
fude package. `editor/` imports it directly.

Each highlighted buffer has one goroutine that owns its parser, its tree
and a copy of its text. The kernel's listener hands every change to the
buffer's `syntax.Buffer` on the editor loop, which queues it for the goroutine
as a tree edit and a text edit. Each frame asks for the captures of each
window on the buffer, plus a margin. One request holds every window's
range, keyed by the window, so two windows on far apart parts of a file
do not take turns replacing each other's request. The goroutine merges
ranges that overlap, then takes the newest request and the edits
up to it, parses incrementally and sends the spans back through the
editor's queue. Until they arrive, the frame moves the old spans through the
edits made since, so a keystroke never waits for a parse (B43). A parse
runs to the end even when a newer request comes, since a stopped parse
starts over. On a large file, keys that come faster than the first parse
would stop it each time, and the buffer would never get colours. Only
closing the buffer stops a parse, through the progress callback of
`ParseWithOptions`. A parser stopped as it balances its tree cannot parse
again, because `ts_parser_reset` leaves it set to resume a tree it freed.
The binding has no finalizers, so the goroutine closes its parser, tree,
query and cursor when the buffer closes.

The binding routes each of tree-sitter's allocations through a call into
Go. Those calls cost a fifth of a parse. `syntax/` sets tree-sitter's
allocator back to C's malloc at init. Both use the same C heap, so memory
allocated before the switch frees safely.

Captures paint as tree-sitter's own highlighter picks them (B46). A capture
on a node inside another wins, and of the captures on one node only the last
pattern's counts. A frontend colours them from fude's theme, in
`frontend/theme`: a set of named colours for each of dark and light,
from which every style derives, starting with the text's colours on the
ground (B145, D33). The terminal client turns its colours and styles into
tcell's. A base16 scheme fills the same set: base00 to base03
are the grounds and faint text, base04 and base05 muted and plain text, and
base08 to base0E errors, numbers, warnings, strings, hints, functions and
keywords. `editor/` reads the scheme, as config, with one pattern that
takes both stylix's JSON and Tinted Theming's YAML, so no YAML parser comes
in (B146). `:theme` sets the editor's theme for every client. Each client
compares the theme with the one it draws in before each frame and builds
the new styles when they differ (B158). The editor keeps the styles
modules define, for every client. A frame carries them with a count of the
times they changed. A client builds its styles again when the count
changes, and a module's style replaces the theme's of the same name
(B345).

Help is markdown in one buffer: an index, the guide, then the reference
(D34). Its headings nest under one title, so a guide page's own headings
show two levels lower there than in its file. The guide's pages are files in `editor/guide`, embedded in the
binary, whose names order them and give their tags. fude builds the
reference from the tables that run it, so it cannot fall behind them.
The files of `editor/reference` explain entries at length, a file for each
section of the reference with the section's title, such as `motions.md`
and `options.md`, and each explanation under a heading of the name `:h`
finds the entry by. Help puts
each explanation under its entry. An explanation's examples are blocks
fenced as `keys`, each line the text before, the keys and the text after,
as `vim/testdata/grammar.txt` writes them, and a test runs every one in
the editor, the guide's too (B162). A module's registration may carry
its own explanation as `Doc`, and a registration of kind `Page` adds a
guide page (B375, B376). An `Option` registration is an entry of OPTIONS,
or of SETTINGS when windows share it. The editor keeps those options'
values by `owner.name`, and a window's own in its options' `Modules`
(B377). `editor.HelpGaps` lists each entry
with no explanation and each explanation with no entry, with the modules
a distribution adds, and `cmd/fude`'s test fails on any. Each ex command, key, `<Plug>` command and text object
is an entry
in a table that holds its handler and a line of help: `vim.Commands` and
`vim.Bindings` for the machine's, `commands`, `plugs`, `hostOperators`
and `syntax.Objects` for the editor's. Options and settings carry their
help in a `help` tag beside their `toml` tag. The mappings come from the
keymaps in use, so the user's own show too. The keys `normal` reads
itself, such as `"{reg}` and `m{a-z}`, are the one list written beside
the code instead of in a table (B162). The editor builds help's text, and
`modules/help` shows it. `:help` reads it and the entry's line through
`Scope.HelpAt`, and shows a panel with `Line` set, which puts the entry at
the top of the window with the focus there. `<Plug>(help.follow)` does the
same for the name under the cursor (B334). `fude man` renders help as
three man pages: the reference in fude(1), the options and settings in
fude-config(5), and the guide in fude-guide(7). It renders them from an
editor with the default config, so they do not depend on whoever builds
them. A guide page's headings, paragraphs, lists and code become roff
(B163).

Each language is a grammar and its queries, from the grammar's own repo
(D28):

- `highlights.scm`, `injections.scm` and `locals.scm` as the repo ships
  them, with tree-sitter's standard capture names.
- `textobjects.scm`, which fude writes, with `@function.outer`,
  `@function.inner`, `@parameter.inner`, `@class.outer` and `@class.inner`.
  `aa` is a parameter with the comma and blanks after it, or the comma
  before it when it is last.

A text object reads a tree on the editor loop, so it never waits for a
parse. The worker hands the loop a clone of each tree it parses, and an
object queries that clone moved through the edits made since. It picks the
smallest capture that holds the cursor, without the blanks a grammar puts
at a node's end (B40). `an`, `in`, `]n` and `[n` are objects too, run on
the visual selection, and pick nodes as Neovim's tree selection does (B45).

`gc` toggles comments on whole lines as Neovim's does, in the comment syntax
`syntax/` gives for the language at the cursor, such as `// %s` for Go
(B44).

A language's `injections.scm` marks text of another language inside it, as
markdown marks a fenced block's code and HTML a `<script>`. After each
parse the worker runs it over the requested range and parses each region
it marks with a parser of its own, never the buffer's, which keeps its
tree for the next incremental parse. A region is the content node's range
less its named children's, unless `injection.include-children` says to
keep them. Anonymous children stay. Markdown's block grammar makes its `*`
and backticks children of the inline text, and its inline grammar needs
them.
`injection.combined` parses one pattern's regions of a language as one
document. `SetIncludedRanges` keeps the region's bytes where they
are in the whole text, so its spans need no moving. They paint over the
buffer's own, and the region's own injections run in turn, three levels
deep. A language name such as `py` becomes a filetype as a file's
extension would. The worker hands the loop the regions with the spans, so
`gc` finds the language at the cursor. An injected language with no
grammar fude could build starts a build, and every buffer asks for its
spans again once it is built. Highlights and injections queries are lenient: a
pattern with a predicate fude does not evaluate, such as JavaScript's
`#offset!` or Objective-C's `#has-ancestor?`, drops out, and the rest of
the query stays (B46, B166). A query `:select` takes is strict.

A module passes `Scope.Query` one query for each language it reads, by
filetype, such as one for `markdown` and one for `markdown_inline` (B297). `syntax.Query` parses the whole text on the
module's goroutine, runs the buffer's language's query on its tree, and
walks the injected regions as the worker does, running each region's
language's query on that region's tree. Its queries are strict, as
`:select`'s are. `Scope.Folds` runs the grammar's `folds.scm` the same
way, fude's own for a grammar first, as with text objects (B591).

Queries use only the predicates the binding evaluates: the `eq?`,
`match?` and `any-of?` families. A query that uses any other fails to load
with its file and line, with three exceptions. `#is-not? local` always holds,
because fude keeps no locals. A plain `#lua-match?` becomes `#match?` in
the source before it compiles, and `#set! "priority"` is ignored (D28). A
file at
`$XDG_CONFIG_HOME/fude/queries/<lang>/<name>.scm` replaces the shipped
query of that name (B41). Indentation follows brackets (B211), so there
are no indent queries. Folds follow a grammar's folds query, and indent
for a grammar with none (B224, B591).

Every grammar, Go's too, comes from a registry in
`syntax/grammar.go`, each a repo, a pinned commit, the directories of its
sources and queries, and a comment syntax. The first file of a language
whose grammar is not built starts a build off the loop: git fetches the
pinned commit alone into a temporary directory, the highlights query is
copied out, and `tree-sitter build` writes the library to
`$XDG_DATA_HOME/fude/grammars/<filetype>/<commit>.so`, last and through a
rename, so a library there means a whole build. `lookup` loads each
library once with dlopen, and fude never closes it. It takes a lock,
because the finder's preview highlights off the loop. The text objects of a built
grammar are fude's, embedded beside Go's. Every buffer of the language
gets its syntax when the build ends, and a failed build is not tried
again that session except by `:grammar install` (D29, B165).
`modules/grammars` is `:grammar`. It lists `Scope.Grammars` and returns
`Build` with the filetypes to build. The editor builds them off the loop,
since only it may use `syntax`'s cgo, and refuses a guest's build (B333).

## LSP

`[filetype.<name>] lsp` names a filetype's servers, and `[lsp.<name>]`
sets one's command and root markers. Placeholders such as `{root}`,
`{cache}` and `{env:NAME}` in a table fill in for the server's root, a
cache folder fude makes for it and the environment (B527). Root groups,
`requires`, `excludes`, `fallback`, command candidates, `capabilities`
and `connect` cover what servers need to start (B533 to B538), and a
module registers the client commands a server names for the editor
(B539). A server's message fude does not
handle goes to the modules as `lsp.notified` or `lsp.requested`, and a
request no module hears gets the table's `answers`, or an empty answer
(B531, B532, D62). fude starts one server per name and
project root, after the first frame, for the buffers open then and any
opened later. A buffer has each server its filetype names whose `files`
match it. A request goes to every one of them that declared the provider
for it, and fude waits for all their answers before it shows them. When a
server exits before it answers, fude counts its answer as empty (B169). The root is the nearest
folder above the file holding the
first marker found, or else the file's folder. fude sends it as the
server's `rootUri` and its only workspace folder (B167). It talks to it over stdio with JSON-RPC
from the standard library, through `protocol/lsp/`. It reads text through
its own `Text` and `Edit`, and `protocol/` is a Go module of its own (D44).

fude offers the server `utf-8`, then `utf-16`, in `positionEncodings`.
rust-analyzer and clangd take `utf-8`. gopls and most others answer
`utf-16`. A position converts by scanning its line from the rope's line
start and counting 2 for each rune above U+FFFF, which costs the line's
length. Changes go out as incremental `didChange` notifications, in order.
The kernel's listener gives a change's edits sorted, against the text before
it, so they go out last first and each range stays a range of that text
(B60).

Editing never waits on a server. A writer goroutine owns the server's
stdin and sends from a queue that never blocks the loop. It holds
everything until `initialize` returns and the encoding is known. A reader goroutine
takes its stdout, another drains its stderr into fude's log, and another
waits for it to exit and tells the loop. A server that exits without being
asked is restarted once and its documents opened again. After a second
crash it stays off, and fude says so (B63). fude answers
`workspace/configuration` with the sections of the server's settings that
the request names. It answers `workspace/applyEdit` by applying the edit.
Every other request from a server gets an empty answer. fude also sends a
server's settings in `workspace/didChangeConfiguration` once the server
has started (B168).

Diagnostics are decorations the buffer owns, so they move with edits until
the server publishes new ones. They show inline the way Neovim shows them
by default: an underline in the colour of their severity, over the text's
other colours, with no virtual text. `]d` and `[d` jump to the next and
previous diagnostic, going round the ends, add the jump to the jumplist and
show its message (B61).

A server that offers `diagnosticProvider` is asked with
`textDocument/diagnostic` once it starts and after each `didChange`, one
request a buffer at a time, and a change while one waits asks again when
it is answered. A full report goes to the modules as `lsp.published` does,
so pulled and published diagnostics draw the same way, and an unchanged
one keeps what shows. `workspace/diagnostic/refresh` asks again for each
of the server's buffers (B470).

A server's semantic tokens are not decorations, which every frame walks
all of, but highlights the buffer keeps by where they start, from the
first server that offers `semanticTokensProvider`. fude asks for
`textDocument/semanticTokens/full` once the server starts and after each
change, one request at a time, and drops an answer for text that changed
since for the next one. A change moves the tokens after it and drops
those it made longer or shorter, so they stay on their text until the
answer. A frame finds the window's tokens by binary search and draws them
after the syntax's spans, so they paint over them. Each token type is
named as Neovim links its `@lsp.type` group, function as `function`,
method as `function.method` and parameter as `variable.parameter`, and
the theme colours a dotted name it lacks as the name before its last dot.
A name the theme has no colour for, such as `variable`, leaves the
syntax's colour. fude asks for whole documents, not deltas, and draws no
modifiers (B471).

A request carries an id the loop keeps with the code that handles the
answer, and the answer comes back through the editor's queue, so a key that
asks a server returns at once. `<C-]>` jumps to the first location the
definition answer names, opening its file when no buffer has it. `K` shows
the hover text in a float at the cursor, rendered from markdown.
The next key closes the float and then acts as usual. `K` while it shows
moves the cursor into the float, a read-only window outside the layout,
where keys move and scroll as in any window. `q`, `:q`, `:close` and any
`<C-w>` key leave it, and another ex command leaves it and runs in the
window under it. Both keys exist in
every buffer, as in Neovim, and say so when no server is attached (B62).

Hover shows in a float, a window over the layout at the cursor of the
window it opened from (D55). The editor keeps the floats and places each
one. Hover goes below the cursor's line, or above it when there is more
room there, at most 80 columns and 20 rows. Signature help goes above it,
at most 10 rows. A float in the middle of the screen, as the `:lsp` panel
is, sits a fifth of the way down. Each float goes to the
client as a `wire.Window` with its `Float`, and the client draws it in a
bordered box over the layout. A float's line wraps after the last space
that fits, or at its edge when one word is wider, as Neovim's
`'linebreak'` wraps. `vim.WordRows` breaks the rows, and the vim host's
`WordWrap` makes `gj` and `gk` count the same rows. A float's buffer is its
own, outside the session's buffers, and closes with it.

fude renders the markdown language servers write, not all of markdown.
Fenced code takes its language's highlights through `syntax.Highlight`.
Inline code, bold, italic, headings and links lose their markers and keep
their styles as spans, and a line of `---` draws as a rule across the
float's box. A full markdown grammar comes only if servers start sending more.

The editor filters and orders the items, since a server may send all it
has and leave that to the client (B624). It matches the word typed
against each item's `filterText`, puts those that start with it first,
and keeps `sortText`'s order for the rest.

Completion works as Neovim's does with the same items. In insert mode,
`<C-x><C-o>` asks the server, and the other sources `completion_sources`
names, what may go at the cursor (N8). When the answer comes, fude puts
the first item in place of the word before the cursor and shows every
item's label in a menu at the cursor. `<C-n>` and `<C-p>` step through the
items and the typed word, putting each in the text. `<C-y>` keeps the item
and `<C-e>` puts the typed word back. Any other key keeps the item and
goes on to type. An item puts in its `textEdit`, else its `insertText`,
else its label, and a snippet goes in with its placeholders (B207). Each
step is an edit inside the insert's undo group, so the whole insert stays
one undo step (B64).

`<C-n>` and `<C-p>` with no menu, and `<C-x>` with `<C-n>`, `<C-p>` or
`<C-l>`, ask the `buffer` source alone, and `<C-x><C-f>` the `path`
source, with the keys as `keys` in the call's `About`. The source lists
words, or for `<C-x><C-l>` lines after their indent, in the order
Neovim's search finds them: from the cursor to the buffer's end, then
from its start, then the other buffers. For a key that searches back it
lists the other buffers first, and the editor puts in the last item, the
nearest before the cursor. Each goes in through `vim.Machine.Complete`,
so every multicursor gets it (B440 to B443).

A second box beside the menu shows the selected item's `detail` as code of
the buffer's filetype, then its `documentation` rendered from markdown as
hover is. Neovim's `'completeopt'` `popup` shows the same. The box goes
right of the menu, or left when there is more room there. When an item
came without either, fude sends it back once with `completionItem/resolve`
if the server offers that, and shows the answer if the item is still
selected (B68).

With `autocomplete` on, as with Neovim's `'autocomplete'`, typing a word
character or one of the server's trigger characters asks for completions
too. That menu puts nothing in the text until `<C-n>` or `<C-p>`, and the
next typed key closes it and asks again. fude drops an answer for text that
changed after the request. The items come from every source
`completion_sources` names, as `<C-x><C-o>`'s do (N8).

`gq` is an operator `modules/format` registers. With no formatter that applies, it
asks for `rangeFormatting` of the target's lines when the server offers it. Otherwise it asks for
`formatting` of the document, as gopls offers only that, and keeps the
edits that fall inside the lines. The answer applies as one transaction on
the text the request saw, so it is one timeline node. fude drops an answer
for text that has changed since, and says so (B65).

While the first of a buffer's servers that offers
`linkedEditingRangeProvider` is attached, each key that moves the cursor
or changes the text asks it for `textDocument/linkedEditingRange` at the
cursor, once the key is done. An answer for text that changed since is
dropped. Each range it names becomes two marks, the start's on the left
of text put there and the end's on the right, so text typed at either
edge joins the range, and the frame draws them as `lsp.linked`. After
each key in insert mode, the range the cursor is in gives its text to
every other range that differs, through the vim host as a snippet's
places are kept equal, so the edits join the insert's undo step. A range
whose text is no longer a word, `^[\w-]*$`, ends the link. Multicursors
would type in each range too, but they stay in normal mode, where `x` or
`dd` would act at every range, and a move would leave them behind (B473).

In insert mode, each key that moves the cursor or changes the text asks
the first server offering `inlineCompletionProvider` for
`textDocument/inlineCompletion`, automatic, once the key is done. One
request waits at a time, and an answer for a cursor or text that changed
since asks again where they are now, so a burst of keys costs two
requests and no timer. The first item's text, a snippet expanded as a
completion's is, goes from the start of its range, or the cursor, and
marks keep where it goes. After each key fude shows the part past what
was typed since that start as a decoration of an owner of its own, drawn
as the supermaven plugin draws its suggestion: in `comment`, the first
line inserted at the cursor, or over the rest of the line when the first
line holds it, and the other lines as rows below. A suggestion the typed
text leaves behind is dropped. `<Tab>` takes it as an overlay after the
completion menu's and a snippet's, so they keep `<Tab>`, and only while a
suggestion shows, so a plugin's `<Tab>` still gets the key otherwise.
The text replaces its range and what was typed since through the vim
host, inside the insert's undo step, and the item's command goes to the
server with `workspace/executeCommand` (B474).

A key typed in insert mode that is the `firstTriggerCharacter` or one
of the `moreTriggerCharacter` of the first server offering
`documentOnTypeFormattingProvider`, with `<CR>` as a line break, asks it
for `textDocument/onTypeFormatting` at the cursor once the key is done,
so the server has heard of the character. The edits apply as one
transaction of the session's origin on the text the request saw, and are
dropped when it changed since. The kernel joins a transaction of an
origin whose group is open to that group, so while insert mode lasts the
edits are part of its undo step (B472).

fude runs no file watcher (N53). It tells servers of the files it changes
itself and of an open file it finds changed when the terminal gives it
focus. `client/registerCapability` for `workspace/didChangeWatchedFiles`
keeps each registration's watchers on the server, by its id, until
`client/unregisterCapability` names it or the server restarts. A glob
becomes a regexp, `*` and `?` within a part of the path, `**` across
parts, `{a,b}` and `[...]`, matched against the file's absolute path with
forward slashes, or for a pattern relative to a folder against its path
under that folder. A write sends `didChangeWatchedFiles`, created for a
new file and changed otherwise, to each server with a watcher of that
kind that matches. A `Write`'s `Confirm` names the files it renames,
creates and deletes, as the explorer's does. Once the user answers yes,
fude sends `workspace/willRenameFiles` to each server whose
`fileOperations.willRename` filters match a renamed file, applies the
edits each answers with as a workspace edit, and runs the write once
every one has answered, so the rename waits for the servers while editing
does not. After the write, servers hear `didRenameFiles`,
`didCreateFiles` and `didDeleteFiles` by their filters, and
`didChangeWatchedFiles` with a rename as its old file deleted and its new
one created (B475).

`grr`, `gri`, `grt` and `gO` are mapped while the current buffer has a
server and removed when it has none (N3). `Machine.Unmap` also removes the
prefixes only they used, so `gr` waits for nothing in a buffer without one
(B114). While a server is attached, `gr` waits `key_timeout` for the next
key, as in Neovim. When an answer names one place, fude jumps there, as
`<C-]>` does. When it names several, and always for references, fude opens
a list window of `path:line:col: text` lines, with paths relative to the
working directory.
`gO` lists the document's symbols, nested ones indented. `<CR>` on a line
jumps to its place in another window and keeps the list (B66).

`grn` opens the command line as `:rename <word>`, with the word under the
cursor, the way Neovim prompts with it. `:rename new` asks the server to
rename the symbol under the cursor, which is where `grn` was pressed. Its workspace edit applies one
transaction per file, opening a buffer for a file that has none and
writing nothing, as Neovim does. Edits to the buffer that asked must fit
the text it asked about, and edits to another buffer the version the
server names, or fude leaves that file alone and says so. A command runs
inside the machine's handling of the key that ran it, so keys it wants
typed, such as `:rename`, wait in a queue until that key is done.

`gra` asks for the code actions at the cursor, sending the diagnostics on
its line, and shows them numbered in a float. A number and `<CR>` take one,
as Neovim's prompt does, and any other key cancels. An action's edit
applies as rename's does, and its command goes to the server with
`workspace/executeCommand`. An action with neither but `data` is resolved
first when the server can. A server request such as `workspace/applyEdit`,
which gopls sends to finish a command, reaches the editor loop, which
answers it. While a server is attached, insert `<C-s>` shows the signature
being typed in a float, with its active parameter bold, and then each of
its other signatures (B66, B625).

## Terminal

A terminal is a buffer whose `term` holds a program running in a
pseudo-terminal (D38). `modules/terminal` is `:terminal`, a `Terminal`
with no name. With no command it is a shell the session keeps by number,
which the editor shows, or hides with `hide` while its window is current
(B205). With a command it is a terminal of its own (B335). A result's
`Terminals` opens each one it lists, and one marked `Hidden` starts with
its window hidden, as a start task does (B605). `modules/task` reads the
start tasks off the loop as fude starts, and keeps the folders whose start
tasks the user allowed in `$XDG_STATE_HOME/fude/tasks`, a line each of the
folder and the sha256 of its start tasks' names and commands. `:pick
terminals` lists the terminal buffers from `Scope.Buffers` and shows one
again with a `Terminal` of its `Buffer`. Closing a window whose program
runs hides it, so the program goes on (B231). A `Terminal` with `Close`,
as each shell is, closes its windows and buffer once its program ends, and
any other keeps its last screen as text. Either way, fude closes the
pseudo-terminal and drops the emulator, with its 4MB parse buffer, as the
program ends. An ended terminal's buffer closes with its last window. A
window deletes its marks as it shows another buffer or closes, so a
buffer keeps no marks for windows gone. Three goroutines serve it. One reads the program's
output and hands each chunk to the editor loop, which writes it into the
emulator, so the emulator and the screen it keeps are only ever touched
on the loop. One copies what the emulator answers and encodes, such as
keys, to the program. One waits for the program to end and tells the
loop. In terminal mode, `Feed` sends keys to the emulator before
anything else sees them, and the window carries the screen's cells, which
the client draws as they are, every frame, outside B197's line keys.
Leaving terminal mode replaces the buffer's kernel text with the
scrollback and screen as text, marks the windows on it afresh, and makes
it read-only. The layout tells each terminal its window's size, and
closing the buffer ends the program (B205).

## Server split (step 6)

One server holds the kernel and its modules and applies every client's
keys and requests in arrival order on the editor loop. A thin client keeps
no text of its own, and a replica keeps a copy it rebases on the server's
order (D24). Either way the server's buffer is the one history, so two
clients converge (B73).

`editor.Editor` is the shared state: buffers, plugins, language servers and
decorations. `editor.Session` is one client: its windows, vim machine,
message and float. The terminal is the first session, and `Attach` adds
another. Every session's machine gets the built-in operators, the config
keymaps and the plugin keys, including a session that attaches later. A
session's edits carry its origin, so a kernel group never mixes two
clients' edits and `u` reverts only the session's own changes with
`UndoOrigin` (B77).

Clients attach over a unix socket: the `socket` setting, or else
`fude.<pid>.sock` in `XDG_RUNTIME_DIR` or the temporary directory. fude
listens on no network address unless `fude share` asks it to (D40). A client on another machine forwards the
socket over SSH, as `ssh -L /tmp/fude.sock:/run/user/1000/fude.sock host`,
and dials the local end, so SSH encrypts and authenticates it (B97). fude
leaves alone a socket that another fude answers and listens at the socket
named by its process instead, as without the setting, so a second fude in
another pane says nothing. It replaces a socket that no one answers, which
a crashed fude left. Each call is a line of JSON,
`{"id", "method", "params"}`, and each reply is a line with the `id` and a
`result` or an `error`. `keys` types keys as one complete input, so keys
held for a longer mapping run at once. `request` runs a request, and
`state` changes nothing. `propose` takes `edits` and answers with the
`ids` of the proposals they make (B387). `open` takes `paths` and edits each, the
first one last so that it shows (B351). `session` takes a `name`. The
connection's later calls then act on the session with that origin, or
else that name, or on the first session when the name is empty. The
connection's own session still ends when the connection closes (B352). `pull` and `push` are a
replica's, below, and return results of their own. Every other result is the session's state: its buffer,
the buffer's name, version and text, the cursor, the mode, the message and
the session's proposals on the buffer.
Between replies the server sends
`{"method": "changed", "params": {"buffer", "version"}}` when the text of
the buffer a client shows changes, whoever changed it, so a client knows to
read `state` and redraw (B78). A newer notice replaces one the client has
yet to read, so it hears the newest version and not every step. It also
sends `{"method": "proposal", "params": {"id", "state"}}` when one of the
client's proposals is `accepted`, `rejected` or `stale`. These notices
queue, none replacing another, so the client hears each (B389).

The protocol is fude's own and carries state, not cells: buffer text and
edits, windows, decorations, modes and proposals. A terminal client renders
its own cells from that state, and an agent reads text and positions
straight from it. Neovim's UI protocol does not fit, because it shares one
screen and one cursor between every client, and real Neovim GUIs also call
much of Neovim's Lua and Vimscript API (D25).

A request with `Proposal` runs its keys on a copy of the buffer's text and
keeps the one edit they make as a decoration the proposing session owns:
marks around the text it replaces, and its new text. `propose` keeps each
of its edits as one such decoration, after checking every edit's version,
range and overlap, so fude proposes a change whole or not at all (B387). A window draws the new
text as ghost text after the range, which it shows struck out, and the
buffer's text does not change (B71). The copy shares the buffer's syntax,
so `a_function` and the other syntax objects work in a proposal. `format`
cannot be proposed, as its edit waits for the language server. The marks move with edits, and an
edit inside the range marks the proposal stale (B74). `:accept [n]` applies
it as one transaction of the proposer's origin, which makes one node
(B72), and refuses a stale one. With several numbers it applies each in
turn inside one group of the proposer's origin on each buffer, as `push`
does, so a later proposal's marks have moved past the earlier ones, and
one whose range an earlier one changed has gone stale and stays (B388).
A module reads the proposals through `Scope.Proposals` and hears
`proposals.changed`, and `modules/review` shows them with `:review`,
accepting and rejecting through `:accept` and `:reject` (B390, B391). `:reject [n]` drops it, and nothing enters the
timeline. Both default to the newest proposal on the current buffer. A
client accepts or rejects with `keys`, and its state lists its proposals on
its buffer with their ids. A proposal outlives the client that made it,
and goes when its buffer closes.

### Trace

`fude tail` shows what a running fude does, as it happens (B174). Code
in any package of the root module, modules included, records an event
with `trace.Record(src, text, took)` from `internal/trace/`, or with
`trace.Since(src, text, at, err)`, which times it and adds the error.
The sources are a key and its mode, a command line, a message the user
saw, a frame drawn or sent, an image loaded, a parse or highlight, and a
grammar build. Language servers and debug adapters add their messages
and answers. Modules and plugins add each call and event, and a plugin
adds each file it read, program it ran and URL it got. Each file fude
or a module reads, writes, renames, creates or deletes adds a line. Jobs
add a line when they start and end, terminals when their program starts
and ends, clients each call and notice, a share each guest that comes
and goes, and fude's log each line. A job's text carries its id, and so
does the callback it runs. The lines an attached session makes for keys,
command lines, messages and terminals start with its origin, such as
`client1:`. The local session's lines have none. `trace.Record` is safe
on any goroutine. It takes a mutex, stamps the time and a sequence
number, and keeps the event in a ring of the last 4096. With no tail watching that is
all it does. It does no I/O, and it adds about 40µs to key latency at p99.
A library in a module of its own, such as `syntax/`, `plugin/` or
`protocol/`, takes a trace func from its host instead.

A client's `tail` call gets an empty reply, then the kept events and each
new one as `{"method": "event", "params": {"seq", "at", "src", "text",
"took"}}`. The server writes them off the editor loop until the client
leaves. A tail that falls 4096 events behind loses events instead of
slowing fude, and the gap in `seq` says how many. `fude tail [--json]` dials the
socket B352 finds. It prints each event as the
time, the source, what happened and how long it took, or as JSON.

### Replicas

`client.Replica` keeps a copy of one buffer in a `kernel.Buffer` of its
own. `Edit` applies edits to the copy at once, so they show without a
round trip, and keeps them as pending. `Begin` and `End` group `Edit`
calls into one node, as an insert is. `Sync` pulls the server's edits
since the version the copy last heard, then pushes the pending nodes one
at a time. Inside a group it does nothing, as the group is not a node
yet.

- `pull {buffer, version}` returns `{buffer, version, edits}`, the edit
  lists from `Since`, or `{buffer, version, text}` when the version is
  left out or the server no longer has the edits. Both carry `indent`,
  the buffer's indent width from the server's `config.toml`. It shows the buffer in
  the client's window, so the client hears `changed` for it.
- `push {buffer, version, changes}` applies the changes, each a list of
  edits, one after another as one node of the client's origin when
  `version` is the buffer's, and returns `{applied: true, version}`. Otherwise it returns `{applied: false,
  version}` and changes nothing, and the client pulls and pushes again.

To take the server's edits, the replica first undoes its pending edits.
That leaves the server's text as the replica last heard it. It applies the
server's edits, then applies each pending edit again where `Map` moves it
from the version it was made at. The log from that version holds the edit
itself and its undo, which cancel, and the server's edits. Each pending
edit keeps the text it replaced. When another client changed that text
first, the replica drops the edit, and `Sync` returns it. A replica so far behind that the server
no longer has the edits takes the server's whole text, which drops every
pending edit inside it.

`client.Editor` runs the vim grammar on a replica, with its cursor and
marks as marks in the copy, so they move when `Sync` rebases. Keys edit the
copy with no round trip, and an insert is one group. `u`, `<C-r>` and the
keys the grammar leaves to its host, such as `:w`, sync and then run in
the client's session on the server, so undo reverts the client's own
changes from the one timeline (B77, B98). The jumplist and changelist are
the client's own, as marks in the copy, and `g-` and `g+` run on the
server, as the timeline is there (B99). `"+` and `"*` are the clipboard of
the client's machine (B36), and `>` and `<` shift by the server's indent
width for the buffer (B94). The grammar's cases in
`vim/testdata/grammar.txt` run through it too (B110).

## Sharing (step 7)

Step 7 lets another person edit in a running fude. It comes in phases,
each usable on its own: attach (D39), guests and `fude share` (D40), the
relay (D41), then presence, a guest's own keymaps and options, read-only
and follow, and attaching through a replica.

### Attach

`fude attach` dials the socket and calls `attach`. The server makes a
session for the connection with `Attach`, and the connection then carries
a stream each way. The client sends `keys`, `paste`, `size` and `focus`
notices, the keys as a list in key notation. One goroutine per connection
makes a frame on the loop after each notice, and every 50ms to catch other
sessions' edits, new parses and servers' answers. Making the
frame changes what another session shows only when that session follows the
client's, so the other frontends draw no frame for it. The goroutine sends the frame as a `frame` notice when it differs from the last one
sent. Each frame counts
the notices fude has handled, so a frame follows every notice and the
client knows which of its keys it shows. Because one goroutine sends,
each frame's edits arrive in order. Closing the connection makes the
session leave (B240).

A frame holds what `tui` reads of a session: the windows without their
text, the float, the command line and its cursor, the mode, message,
selection, other cursors, theme, signature help, `:s` preview,
the macro being recorded and the text to put on the client's clipboard.
Each window names its buffer and version. A buffer's text comes once, then
as the edits since the version the client holds, the lists `Since` gives
and `pull` returns. A client that falls too far behind gets the whole
text again.

A frontend reads a session through one interface, `client.Session`. Its
methods are the ones `tui` calls today, such as `Windows`, `Menu`,
`Feed` and `SetSize`. `*editor.Session` implements it, and so does
`client.Attached`, which applies frames as they come and sends input as
the user types. `client` imports no frontend and no editor (D63).

A frame carries the layout of the tab page that shows as a tree of
`wire.Split`, each window at a leaf by its id (B541), and the pages the
top row shows as `wire.Page`s. A module reads the pages from
`Scope.Pages` and names those the row lists in `Result.TabLine`, as
`modules/tabline` does (B544, B545). Each window's `X`, `Y`, `W` and `H` are where the
layout puts its text. A frontend that draws its own splits calls `Place`
with each window's place in cells of its grid. The editor then takes
that window's rows and columns from it, and `<C-w>hjkl` measures from it
(B542). `Attached` sends a `place` notice only when a window's place
changes. A float's `Float` and a menu's `Anchor` say where it goes, so a
frontend may draw it as a popover of its own (B543). The speed
harness measures the attached path on the local socket as it measures
the local one.

A session other than the first keeps its clipboard to itself: a copy
sets the text it puts and hands it to its client, which writes it with
its machine's clipboard program or OSC 52, and a put reads that text
(B241). Only the first session reads and writes the system clipboard.

### Guests

Whether a session is a guest, and whether it is read-only, is fixed when
the session is made. The server checks each limit in one place:

- Commands: `ex`, the `<Plug>` dispatch and fude's own operators refuse,
  for a guest, the commands B244 names, so a key mapped to one is refused
  too. A code
  action that runs a command is refused where it is taken.
- Paths: one check, under the project after `EvalSymlinks` with `under`,
  runs where a buffer opens, where a file is written, read or listed, and
  where an explorer applies its changes (B245). A guest cannot show a
  buffer whose path fails that check, even one already open.
- Plugins: a plugin's key, command, operator or object checks the
  plugin's grants before it runs for a guest (B246).
- Read-only: each place a session changes a shared buffer's text calls
  `mayEdit` first. Those places are `host.Apply`, `:accept`, `:e!`,
  formatting, a language server's edits, `:restore` and requests. Keys,
  completion, snippets and plugins' commands go through `host.Apply`.
  Replica pushes will call it once a guest can push (B247).

### Share and join

`fude share [address]` makes a self-signed certificate for the share
and listens with TLS 1.3. Its first message is the share string, and it
puts `fude join` and the string on the clipboard. The string is the
addresses joined by `,`, the certificate's SHA-256 fingerprint and a
128-bit secret, joined by `/`, the last two in unpadded base64url.
When the host names no address to listen on, the string lists every
global unicast IPv4 address of the machine. `fude join string` dials them all at once,
each with `InsecureSkipVerify` and a `VerifyConnection` that compares
the fingerprint. It keeps the first whose handshake passes, closes the
rest, then sends the secret and `$USER` as its first line. The host's fude asks whether to let the
guest in, and on yes the connection goes on as an attach does, to a
guest session. The secret then no longer works, and `:share` makes a new
one. One join waits for the host's answer at a time. `modules/sessions`
is `:who`, `:kick` and `:follow`. It reads the sessions through
`Scope.Sessions`, and its result's `Kick` and `Follow` name one, which the
editor ends or follows. The editor refuses a guest's `Kick` (B332).
`:who` lists the guests and `:kick name` ends one. Quitting fude ends the share and every
guest session, and `:restart` starts fude again without sharing.

### Relay

`fude relay [address]` takes connections whose first line names a room
and whether they share or join. It answers each with one line, `{}` or
an error. A share holds the room's one place, and a later share for the
room takes the place from it. A join to a held place takes it, the relay
sends the share a second `{}`, and the relay copies bytes between the
two until either closes. It never terminates the TLS, so it cannot read
what it copies. The host holds a new place each time a guest takes one.
A share string names the relay and a random room instead of an address,
as `relay/room/fingerprint/secret`, when `fude share --relay host` made it.

### Presence

Each session has a name and a colour, a number fixed when it begins.
`Windows` gives each window the other sessions whose current window shows
its buffer, with their names, colours, cursors and selections. `tui`
maps the number to one of six of the theme's accents, so each client
draws the others in its own theme. The attach call and a guest's first
line carry the client's name.

### A guest's own config

`fude join` reads `config.toml` on its own machine. Its first line
carries the file's keymaps, leader and window options, which the guest's
session takes in place of the host's (B254). The client keeps the theme
and draws in it. It reads a base16 file on its own machine, so nothing
of the theme reaches the host.

### Read-only joins and following

`fude join --read-only` sets `read_only` in its first line, the host's
question names it, and the session is `ReadOnly` (B247, B255). `:follow
name` stores the session it follows. `Windows` first rebuilds the
session's window tree as a copy of the other's. It keeps each window
that copied one of the other's last time, and makes the rest anew. Each
window takes its counterpart's buffer, top, left column and cursor. Then
it scrolls as its own rows need to show the cursor, so each frame and
draw shows what the other shows. `Feed` and `Paste` end following, since keys
typed at the other's cursor would edit there (B256).

### Later phases

- Attaching through a replica, so keys need no round trip on a slow link
  (D24, B98).

## Debugging (step 8)

`protocol/dap/` is the client, shaped as `protocol/lsp/` is: an outbox a goroutine writes,
a reader that queues each response and event on the loop, and a pending
map only the loop touches. Both read and write frames through
`protocol/framing/`. A command with `{port}` listens on that port, which fude
dials until the process ends or five seconds pass. Others speak on
stdio.

A session sends `initialize`, then `launch` or `attach`. It answers the
`initialized` event, which Delve sends before it answers `launch`, with
`setBreakpoints` for each file, `setExceptionBreakpoints` with no
filters and `configurationDone`, so the launch's answer is never waited
on. `stopped` names the thread that later commands act on, or `threads`
gives the first. `runInTerminal` and `startDebugging` from the adapter
get a refusal, so launch settings use the adapter's own console. A
session ends on `terminated`, `exited` or the adapter's process ending,
and each clears the stopped line, the thread and the panel. `:debug stop`
sends `disconnect` and ends the process if it still runs a second later.

Breakpoints are kernel marks in their buffers. The stopped line is a
decoration with its own owner, and a sign. The panel is a scratch buffer
of the kind `debug`, whose `<CR>` acts on the frame or variable of its
line. `:debug` is refused for a guest (B244).


## Libraries (step 9)

Step 9 makes each part readable alone and the libraries publishable. The
libraries already stand alone: `core`, `vim`, `syntax`, `protocol`,
`plugin`, `sdk` and `api` import nothing above them. The work is in
`editor/`, which stays one package, since splitting it would make
`Session` export an API the size of the package. It comes in three
phases, each unit a commit that keeps every behaviour.

1. The editor's internals. An overlay is what takes a key before the vim
   machine: the finder, the command line's menu, the completion menu, a
   code action pick, a module's call that captured the keys, a question
   and a snippet session.
   One interface and a fixed priority list spell out the order `feed`
   had by hand, and each overlay owns its state. The pure parts leave the
   editor: `frontend/share` holds certificates, tokens and the TLS
   config, `internal/timeline` the log's record format and
   `internal/keep` the recent files and writing a file whole, each with tests. The
   editor's tests split by feature.
2. The LSP features as a module. `Registration.Attached` maps a key only
   while a language server is attached to the buffer, as the editor's own
   LSP keys are, so vim's `gd` keeps working without one. `Result.Apply`
   applies a workspace edit across files with the editor's version
   checks. `modules/lsp` then holds hover, the goto family, references,
   symbols, rename, code actions, call and type hierarchies and the
   diagnostics display. The editor
   keeps the server lifecycle, document sync and completion. The `:lsp`
   panel is the module's. `Scope.Servers` reads the servers' state, and
   `Result.Servers` restarts, stops, disables or enables one. On
   `lsp.changed` the module shows the panel again with `Update`, so a
   closed panel stays closed. The panel shows in a float with a `Foot`
   of its keys. The module finds the server under the cursor from the
   line each server's part starts on (B317, B318). The completion
   engine and its language server source stay, because a module's `Call`
   is busy while it handles `buffer.changed`, which is when completion
   fires. `modules/completion` is the other sources, buffer words, paths
   and user snippets. It hears no events, so its calls are never busy.
   Each source is a `Completer`, which the editor asks in the order
   `completion_sources` gives, on the loop. One call costs about 3µs, so
   the three add under 10µs to a key. A path's source answers `Only` and
   `Later` and reads the directory as a job, and the menu waits for its
   callback. The editor expands snippets and merges, orders and dedupes the
   items. The fzy matcher moved to `internal/fuzzy` for it (B336).
3. Tests beside the libraries. The tests that use only `syntax`,
   `protocol`, `plugin` or `api` move beside them, so `go test` in each
   proves its behaviours. One headless test per module moves beside
   it. `editor`, `tui`, `client`, `wire` and `modules` get READMEs.

Not in step 9: rewriting `vim` or `core`, replacing tcell or wazero, or
splitting `editor` into packages for its own sake.
