# modules

fude's built-in features, each a module over [`api`](../api) that
`cmd/fude` adds with `editor.Use`. A distribution picks the ones it wants,
and a program that embeds the editor does the same.

| Module | What it does |
|---|---|
| [`autopairs`](autopairs) | a bracket or quote typed comes with its closing one |
| [`blame`](blame) | `:blame` shows who changed the cursor's line |
| [`bufferline`](bufferline) | what the top row lists, the open buffers with files |
| [`buffers`](buffers) | `:buffer`, `:bnext`, `:bprevious`, `:update`, `:bdelete` and `:enew`, and `<C-w>^` for the buffer before in a split |
| [`colours`](colours) | text that names a colour shows on it, and a server's colours |
| [`comment`](comment) | `gc` comments and uncomments |
| [`completion`](completion) | buffer words, paths and user snippets complete in insert mode |
| [`debug`](debug) | `:debug`, breakpoints, stepping, the panel and evaluation |
| [`editorconfig`](editorconfig) | `.editorconfig` files set a file's indentation |
| [`explorer`](explorer) | `-`, an explorer's keys, its notes and icons, `:w` renaming, deleting and creating its entries, and `:pwd` |
| [`files`](files) | `:pick files` and `:pick buffers` |
| [`flash`](flash) | text just yanked, put, undone or redone shows for a moment |
| [`fold`](fold) | `zc`, `zo`, `za`, `zR` and `zM` fold by the grammar's folds query or by indent, `zf` folds a motion's lines, `zj` and `zk` move between folds, and `<Plug>(fold.cycle)` and `<Plug>(fold.cycle_all)` cycle them |
| [`format`](format) | `gq`, `=`, `:format` and `format_on_save` |
| [`git`](git) | git signs, hunks, `gh`, `gH`, `:gitdiff`, an explorer's git status and the branch on the status line |
| [`grammars`](grammars) | `:grammar` lists, installs and updates the grammars |
| [`grep`](grep) | `:pick grep`, a live search of the files' lines |
| [`guides`](guides) | a faint line marks each indent level in a line's leading blanks |
| [`help`](help) | `:help` shows help at an entry, and `<CR>` follows a name |
| [`hints`](hints) | the keys that may follow the command being typed, after `hints.delay` |
| [`history`](history) | `q:`, `q/` and `q?` list the command lines or searches to edit and run one |
| [`inlay`](inlay) | a language server's inlay hints |
| [`jump`](jump) | `s` jumps to text in view by its label |
| [`lens`](lens) | a language server's code lenses above their lines, and `grx` runs one |
| [`links`](links) | `gx` opens the link or file under the cursor, `gf` the file, and `<C-w>f` the file in a split |
| [`lists`](lists) | `:buffers`, `:marks`, `:jumps`, `:changes`, `:registers` and `:messages` |
| [`lsp`](lsp) | diagnostics, servers' messages, hover, definitions, references, symbols, rename, code actions, call and type hierarchies and the `:lsp` panel |
| [`markdown`](markdown) | a markdown file draws as it reads, with `markdown.enabled` on |
| [`pick`](pick) | `:pick help`, `:pick keymaps` and `:pick commands` |
| [`pins`](pins) | `:pin`, `<Leader>a`, `<Leader>1` to `<Leader>9` and `:pin list`, a short list of files for each working directory, with each pin on the status line |
| [`places`](places) | the last list of places in a window, `]q` and the other steps, `:copen`, `:cclose`, `:cdo` and `:cfdo` |
| [`plug`](plug) | `:plug name` runs `<Plug>(name)` |
| [`recent`](recent) | keeps the files windows show, for `:pick recent` and the start screen |
| [`references`](references) | the references to the symbol under the cursor light up once it rests |
| [`review`](review) | `:review` lists the proposals clients made, to accept or reject each |
| [`session`](session) | keeps the working directory's session as fude quits, and restores it |
| [`sessions`](sessions) | `:who`, `:kick` and `:follow` |
| [`shell`](shell) | `:!`, `:{range}!` and `:r !` run a command in the shell, and `:r file` puts a file's text below the line |
| [`spell`](spell) | `spell.enabled`, `]s`, `[s`, `z=` and `zg` |
| [`start`](start) | the start screen of fude started with no file |
| [`sticky`](sticky) | the first lines of the functions and classes a window's top is in stay pinned over it |
| [`surround`](surround) | `ys`, `yss`, `ds`, `cs` and `S` in visual mode surround text |
| [`window`](window) | `<Plug>(window.*)` move to the window that way, or to tmux's pane, and `:split`, `:vsplit`, `:new`, `:vnew`, `:only`, `:resize` and `:vertical resize` |
| [`terminal`](terminal) | `:terminal` runs a command, or the shell, in a window below |
| [`theme`](theme) | `:theme` switches the colours, and `:center` centers the windows |
| [`timeline`](timeline) | `:timeline`, `:earlier`, `:later`, `:restore`, `:diff` and `:recover` |
| [`task`](task) | `:task` and `:pick tasks` run a project's tasks in a terminal |

A module imports `api`, `protocol` and `internal`, never the editor, and
`just module-imports` checks that. What a module may ask of the editor is
in `api`'s README, and the editor keeps what the modules build on: the
language server lifecycle and document sync, completion and signature
help.

Each module's tests sit beside it and drive a headless editor through
[`editor/editortest`](../editor/editortest), so `go test ./modules/spell`
proves spell's behaviours on their own.

## License

[MIT](../LICENSE)
