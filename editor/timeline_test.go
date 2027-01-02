package editor_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/y3owk1n/fude/editor"
	"github.com/y3owk1n/fude/editor/editortest"
	"github.com/y3owk1n/fude/modules/format"
	timelinemod "github.com/y3owk1n/fude/modules/timeline"
)

// B500: U keeps the line of the file changed last, so in another file it
// does nothing.
func TestB500UndoLineInAnotherFile(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	change(t, a, "abc\n")
	change(t, b, "xyz\n")
	e := open(t, a)
	if feed(e, "x:e "+b+"<CR>x:e #<CR>U"); text(e) != "bc" {
		t.Errorf("U in a after a change in b made %q", text(e))
	}
	if feed(e, ":e #<CR>U"); text(e) != "xyz" {
		t.Errorf("U back in b made %q", text(e))
	}
}

// B30
func TestB30UndoRedoBranches(t *testing.T) {
	cases := [][3]string{
		{"abcd", "llihello<Esc>u", "ab|cd"},
		{"abcd", "llihello<Esc>u<C-r>", "ab|hellocd"},
		{"a\nbcd\ne", "jlddu", "a\nb|cd\ne"},
		{"a\nbcd\ne", "jlddu<C-r>", "a\n|e"},
		{"abc", "lliX<Esc>uiY<Esc>u<C-r>", "ab|Yc"},
		{"abc", "lliX<Esc>iY<Esc>uu<C-r>", "ab|Xc"},
		{"a b c", "dwwdwuu", "|a b c"},
		{"a bc", "x:undo<CR>", "|a bc"},
		{"a bc", "xx:u<CR>:red<CR>", "|bc"},
	}
	run(t, cases)
}

// B35
func TestB35TimeOrder(t *testing.T) {
	run(t, [][3]string{
		{"x", "A1<Esc>uA2<Esc>g-", "x|1"},
		{"x", "A1<Esc>uA2<Esc>g-g-", "|x"},
		{"x", "A1<Esc>uA2<Esc>g-g-g+", "x|1"},
		{"x", "A1<Esc>uA2<Esc>g-g-g+g+", "x|2"},
	})
	e := open(t, filepath.Join(t.TempDir(), "f"))
	feed(e, "g-")
	if e.Message() != "already at the oldest change" {
		t.Errorf("g- with no history said %q", e.Message())
	}
}

// B33
func TestB33TimelineAcrossSessions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(path, []byte("one"), 0o644); err != nil {
		t.Fatal(err)
	}
	feed(open(t, path), "A two<Esc>:w<CR>A three<Esc>u:q<CR>")

	e := open(t, path)
	e.Use(timelinemod.New())
	feed(e, ":timeline<CR>")
	if lines := strings.Split(text(e), "\n"); len(lines) != 3 || !strings.HasPrefix(lines[1], "* 1") {
		t.Fatalf("the next session's :timeline listed %q, want three states at 1", lines)
	}
	feed(e, ":q<CR>u")
	if text(e) != "one" {
		t.Errorf("undo past the restart left %q, want one", text(e))
	}
}

// B635
func TestB635TimelineAcrossOutsideChanges(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	path := filepath.Join(t.TempDir(), "f")
	change(t, path, "one\ntwo\nthree\n")
	feed(open(t, path), "A mine<Esc>:w<CR>:q<CR>")
	const mine, theirs = "one mine\ntwo\nthree", "zero\none mine\ntwo\n3"
	listed := func(e *editor.Session) []string {
		t.Helper()
		feed(e, ":timeline<CR>")
		lines := strings.Split(text(e), "\n")
		feed(e, ":q<CR>")
		return lines
	}

	// Another program changes the file while fude is closed.
	change(t, path, theirs+"\n")
	e := open(t, path)
	e.Use(timelinemod.New())
	if text(e) != theirs || !strings.Contains(e.Message(), "changed outside fude") {
		t.Fatalf("opened %q and said %q, want the disk text and that it changed", text(e), e.Message())
	}
	if lines := listed(e); len(lines) != 3 || !strings.HasPrefix(lines[2], "* 2") || !strings.Contains(lines[2], "changed outside fude") {
		t.Errorf(":timeline listed %q, want the outside change as state 2", lines)
	}
	if feed(e, "u"); text(e) != mine {
		t.Errorf("undoing the outside change left %q, want %q", text(e), mine)
	}
	if feed(e, "u"); text(e) != "one\ntwo\nthree" {
		t.Errorf("undoing the change before it left %q", text(e))
	}
	feed(e, "<C-r><C-r>")

	// Going back and forth between texts fude knows adds no state, in a
	// session and between two.
	for range 2 {
		for _, want := range []string{mine, theirs} {
			editortest.Quiet(t, e)
			change(t, path, want+"\n")
			if e.Focus(); text(e) != want {
				t.Fatalf("focus left %q, want %q", text(e), want)
			}
		}
	}
	feed(e, ":q<CR>")
	change(t, path, mine+"\n")
	e = open(t, path)
	e.Use(timelinemod.New())
	if lines := listed(e); text(e) != mine || len(lines) != 3 || !strings.HasPrefix(lines[1], "* 1") {
		t.Errorf("back at a known text, :timeline listed %q, want three states at 1", lines)
	}

	// Changes a crash left unsaved outlive an outside change.
	feed(e, "A lost<Esc>")
	editortest.Quiet(t, e)
	change(t, path, "new\n")
	e = open(t, path)
	e.Use(timelinemod.New())
	if feed(e, ":recover<CR>"); text(e) != "one mine lost\ntwo\nthree" {
		t.Errorf(":recover after an outside change left %q", text(e))
	}

	// A text over 1MB has no copy, so its timeline goes.
	feed(e, "o")
	e.Paste(strings.Repeat("x", 1<<20))
	feed(e, "<Esc>:w<CR>:q<CR>")
	change(t, path, "small\n")
	e = open(t, path)
	editortest.Quiet(t, e)
	if left, err := os.ReadDir(filepath.Join(state, "fude", "timeline")); err != nil || len(left) != 0 {
		t.Errorf("after a change to a file over 1MB, fude keeps %v, %v, want nothing", left, err)
	}
	if feed(e, "u"); text(e) != "small" {
		t.Errorf("undo left %q, want nothing to undo", text(e))
	}
}

// B198
func TestB198TimelineLogCut(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	path := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(path, []byte("one"), 0o644); err != nil {
		t.Fatal(err)
	}
	e := open(t, path)
	for range 15 {
		feed(e, "o")
		e.Paste(strings.Repeat("x", 100<<10))
		feed(e, "<Esc>")
	}
	feed(e, "A last<Esc>:w<CR>")
	want := text(e)
	feed(e, "u")
	before := text(e)
	feed(e, "<C-r>:q<CR>")
	logs, err := filepath.Glob(filepath.Join(state, "fude", "timeline", "*.log"))
	if err != nil || len(logs) != 1 {
		t.Fatalf("the timeline logs are %q, %v", logs, err)
	}
	info, err := os.Stat(logs[0])
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() > 1<<20 {
		t.Fatalf("after closing, the log is %d bytes, want at most 1MB", info.Size())
	}
	e = open(t, path)
	if text(e) != want || e.Message() != "" {
		t.Fatalf("reopening said %q", e.Message())
	}
	if feed(e, "u"); text(e) != before {
		t.Errorf("undo after reopening left %d bytes, want %d", len(text(e)), len(before))
	}

	// A session that ends at its last save without :q, as a crash would,
	// cuts nothing, so the next open cuts the log.
	path = filepath.Join(t.TempDir(), "g")
	if err := os.WriteFile(path, []byte("one"), 0o644); err != nil {
		t.Fatal(err)
	}
	e = open(t, path)
	for range 15 {
		feed(e, "o")
		e.Paste(strings.Repeat("x", 100<<10))
		feed(e, "<Esc>")
	}
	feed(e, "A last<Esc>:w<CR>")
	want = text(e)
	feed(e, "u")
	before = text(e)
	feed(e, "<C-r>")
	editortest.Quiet(t, e)
	if e = open(t, path); text(e) != want || e.Message() != "" {
		t.Fatalf("reopening after a crash said %q", e.Message())
	}
	logs, err = filepath.Glob(filepath.Join(state, "fude", "timeline", "*.log"))
	if err != nil || len(logs) != 2 {
		t.Fatalf("the timeline logs are %q, %v", logs, err)
	}
	for _, log := range logs {
		if info, err := os.Stat(log); err != nil || info.Size() > 1<<20 {
			t.Fatalf("after reopening, %s is %v bytes (%v), want at most 1MB", log, info.Size(), err)
		}
	}
	if feed(e, "u"); text(e) != before {
		t.Errorf("undo after the cut left %d bytes, want %d", len(text(e)), len(before))
	}
}

// B382
func TestB382TimelineLogsGo(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	dir := filepath.Join(state, "fude", "timeline")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Each log's age in days and its size. One goes 30 days after its last
	// write, and the oldest go while all take over 50MB.
	logs := []struct {
		name string
		days int
		size int64
		kept bool
	}{
		{"month", 31, 10, false}, {"week", 7, 30 << 20, false}, {"day", 1, 30 << 20, true}, {"today", 0, 10, true},
	}
	for _, l := range logs {
		for _, ext := range []string{".log", ".gz"} {
			path := filepath.Join(dir, l.name+ext)
			change(t, path, "")
			if err := os.Truncate(path, l.size/2); err != nil {
				t.Fatal(err)
			}
			at := time.Now().Add(-time.Duration(l.days) * 24 * time.Hour)
			if err := os.Chtimes(path, at, at); err != nil {
				t.Fatal(err)
			}
		}
	}
	e := open(t, filepath.Join(t.TempDir(), "f"))
	e.Load()
	gone := func(name string) bool {
		_, err := os.Stat(filepath.Join(dir, name))
		return errors.Is(err, fs.ErrNotExist)
	}
	editortest.Settle(t, e, func() bool {
		return gone("month.log") && gone("month.gz") && gone("week.log") && gone("week.gz")
	})
	for _, l := range logs {
		if l.kept && (gone(l.name+".log") || gone(l.name+".gz")) {
			t.Errorf("the log written %d days ago went", l.days)
		}
	}
}

// B34
func TestB34Recovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(path, []byte("one"), 0o644); err != nil {
		t.Fatal(err)
	}
	// The session ends without :q, as a crash would.
	e := open(t, path)
	feed(e, "A two<Esc>:w<CR>A three<Esc>")
	editortest.Quiet(t, e)

	e = open(t, path)
	e.Use(timelinemod.New())
	if !strings.Contains(e.Message(), ":recover") || text(e) != "one two" {
		t.Fatalf("after a crash, opening said %q with %q", e.Message(), text(e))
	}
	feed(e, ":recover<CR>")
	if text(e) != "one two three" {
		t.Errorf(":recover left %q", text(e))
	}

	// Declining keeps the change on the timeline as a branch.
	e = open(t, path)
	e.Use(timelinemod.New())
	feed(e, ":timeline<CR>")
	if lines := strings.Split(text(e), "\n"); len(lines) != 3 || !strings.HasPrefix(lines[1], "* 1") {
		t.Errorf("without :recover, :timeline listed %q, want the unsaved state kept", lines)
	}

	// A formatter that answers after its buffer closed changes nothing, so
	// there is nothing to recover. up writes nothing, which would empty the
	// buffer. Its timeout is long, so a slow machine never stops it first.
	path = filepath.Join(t.TempDir(), "g.txt")
	change(t, path, "one\n")
	editortest.FakeProgram(t, "up")
	config(t, "format_timeout = 60000\n[filetype.txt]\nformat = [\"up\"]\n")
	e = withCommands(start(t, path))
	e.Use(format.New())
	feed(e, ":format<CR>:bd!<CR>")
	editortest.Quiet(t, e)
	if e = start(t, path); strings.Contains(e.Message(), ":recover") {
		t.Errorf("after a formatter answered a closed buffer, opening said %q", e.Message())
	}
}

// run opens a file holding each case's text, feeds its keys and compares the
// text with | at the cursor.
