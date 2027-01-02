package timeline_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/y3owk1n/fude/editor/editortest"
	"github.com/y3owk1n/fude/modules/timeline"
)

func TestMain(m *testing.M) { os.Exit(editortest.Main(m)) }

// B31
func TestB31Timeline(t *testing.T) {
	e := editortest.Open(t, filepath.Join(t.TempDir(), "f"))
	e.Use(timeline.New())
	editortest.Feed(e, "ione<Esc>uitwo<Esc>:timeline<CR>")
	lines := strings.Split(editortest.Text(e), "\n")
	if len(lines) != 3 || !strings.HasPrefix(lines[0], "  0") || !strings.HasPrefix(lines[1], "  1") ||
		!strings.HasPrefix(lines[2], "* 2") || !strings.HasSuffix(lines[2], "(from 0)") {
		t.Fatalf(":timeline listed %q", lines)
	}
	editortest.Feed(e, ":q<CR>:restore 1<CR>")
	if editortest.Text(e) != "one" {
		t.Fatalf(":restore 1 left %q, want one", editortest.Text(e))
	}
	editortest.Feed(e, ":timeline<CR>")
	lines = strings.Split(editortest.Text(e), "\n")
	if len(lines) != 4 || !strings.HasPrefix(lines[3], "* 3") || !strings.HasSuffix(lines[3], "restore 1") {
		t.Errorf("after :restore, :timeline listed %q, want a new state 3 and state 2 kept", lines)
	}
	// Outside one, :restore with no number says so, as the window's keys do.
	if editortest.Feed(e, ":q<CR>:restore<CR>"); e.Message() != "not in a timeline" {
		t.Errorf(":restore outside a timeline said %q", e.Message())
	}
	editortest.Feed(e, ":timeline<CR>")
	// In a timeline window, :restore takes the state on the cursor's line.
	editortest.Feed(e, "3G:restore<CR>:q<CR>")
	if editortest.Text(e) != "two" {
		t.Errorf(":restore on the line of state 2 left %q, want two", editortest.Text(e))
	}
	// A command that stands for an operator, as x for dl, shows as typed.
	editortest.Feed(e, "x:timeline<CR>")
	if lines = strings.Split(editortest.Text(e), "\n"); !strings.HasSuffix(lines[len(lines)-1], " x") {
		t.Errorf("after x, :timeline listed %q", lines)
	}

	// In the window, ] moves the text a state later, <CR> restores the
	// state on top of the newest, and d diffs it against now.
	path := filepath.Join(t.TempDir(), "g")
	e = editortest.Open(t, path)
	e.Use(timeline.New())
	source := func() string {
		for _, v := range e.Windows() {
			if v.Name == path {
				return v.Text.Slice(0, v.Text.Len())
			}
		}
		return ""
	}
	editortest.Feed(e, "ione<Esc>uitwo<Esc>:timeline<CR>]")
	if source() != "one" {
		t.Fatalf("] left %q, want state 1", source())
	}
	editortest.Feed(e, "<CR>")
	lines = strings.Split(editortest.Text(e), "\n")
	if source() != "one" || len(lines) != 4 || !strings.HasPrefix(lines[3], "* 3") {
		t.Fatalf("<CR> left %q and listed %q, want state 1 restored as state 3", source(), lines)
	}
	editortest.Feed(e, "ggd")
	if want := "@@ -1 +1 @@\n-\n+one"; editortest.Text(e) != want {
		t.Errorf("d on state 0 showed %q, want %q", editortest.Text(e), want)
	}
}

// B32
func TestB32Diff(t *testing.T) {
	e := editortest.Open(t, filepath.Join(t.TempDir(), "f"))
	e.Use(timeline.New())
	editortest.Feed(e, "ia<CR>one<CR>c<Esc>uia<CR>two<CR>c<Esc>:diff 1<CR>")
	if want := "@@ -1 +1 @@\n a\n-one\n+two\n c"; editortest.Text(e) != want {
		t.Errorf(":diff 1 showed %q, want %q", editortest.Text(e), want)
	}
}

// B35
func TestB35EarlierLater(t *testing.T) {
	for _, c := range [][3]string{
		{"x", "A1<Esc>A2<Esc>A3<Esc>:earlier 2<CR>", "x|1"},
		{"x", "A1<Esc>A2<Esc>A3<Esc>:earlier 2<CR>:later<CR>", "x1|2"},
		{"x", "A1<Esc>A2<Esc>A3<Esc>:earlier 2<CR>uA9<Esc>g-", "x12|3"},
		{"x", "A1<Esc>A2<Esc>A3<Esc>:earlier 2<CR>uA9<Esc>g-g-", "x1|2"},
		{"x", "A1<Esc>:w<CR>A2<Esc>:earlier 1f<CR>", "x|1"},
		{"x", "A1<Esc>:w<CR>A2<Esc>:earlier 1f<CR>:earlier 1f<CR>", "|x"},
		{"x", "A1<Esc>:w<CR>A2<Esc>:earlier 2f<CR>:later 1f<CR>", "x|1"},
		{"x", "A1<Esc>:w<CR>A2<Esc>:earlier 2f<CR>:later 2f<CR>", "x1|2"},
	} {
		path := filepath.Join(t.TempDir(), "f")
		editortest.Change(t, path, c[0])
		e := editortest.Open(t, path)
		e.Use(timeline.New())
		editortest.Feed(e, c[1])
		got := editortest.Text(e)
		if got = got[:e.Cursor()] + "|" + got[e.Cursor():]; got != c[2] {
			t.Errorf("%q on %q: got %q, want %q", c[1], c[0], got, c[2])
		}
	}
}

// B637
func TestB637UndoPart(t *testing.T) {
	const text = "a1\na2\n\nb1\nb2"
	for _, c := range [][2]string{
		// Edits elsewhere stay, and gz again goes further back.
		{"AX<Esc>AY<Esc>GAZ<Esc>gggzz", "a1X\na2\n\nb1\nb2Z"},
		{"AX<Esc>AY<Esc>GAZ<Esc>gggzzgzz", "a1\na2\n\nb1\nb2Z"},
		{"AX<Esc>AY<Esc>GAZ<Esc>gggzz.", "a1\na2\n\nb1\nb2Z"},
		{"AX<Esc>AY<Esc>AW<Esc>GAZ<Esc>gg2gzz", "a1X\na2\n\nb1\nb2Z"},
		{"AX<Esc>jAY<Esc>GAZ<Esc>gggzipgzip", text + "Z"},
		{"AX<Esc>jAY<Esc>GAZ<Esc>gggzj", "a1X\na2\n\nb1\nb2Z"},
		{"AX<Esc>jAY<Esc>GAZ<Esc>ggVjgz", "a1X\na2\n\nb1\nb2Z"},
		// u takes gz back, and a later edit is what gz undoes next.
		{"AX<Esc>AY<Esc>gzzu", "a1XY\na2\n\nb1\nb2"},
		{"AX<Esc>AY<Esc>gzzAW<Esc>gzz", "a1X\na2\n\nb1\nb2"},
		{"AX<Esc>AY<Esc>gzzAW<Esc>gzzgzz", text},
		// A version typed twice does not turn gz around.
		{"AX<Esc>xAX<Esc>AY<Esc>gzzgzzgzzgzz", text},
		// Text put back after a delete has no older version, so it stays.
		{"ddp", "a2\na1\n\nb1\nb2"},
		{"ddpgzz", "a2\na1\n\nb1\nb2"},
	} {
		path := filepath.Join(t.TempDir(), "f")
		editortest.Change(t, path, text+"\n")
		e := editortest.Open(t, path)
		e.Use(timeline.New())
		editortest.Feed(e, c[0])
		if got := editortest.Text(e); got != c[1] {
			t.Errorf("%q made %q, want %q, and said %q", c[0], got, c[1], e.Message())
		}
	}
}

// B638
func TestB638TimelineOfLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	editortest.Change(t, path, "one\ntwo\nthree\n")
	e := editortest.Open(t, path)
	e.Use(timeline.New())
	// States 1 and 4 change line 2, and the others lines around it.
	editortest.Feed(e, "jAa<Esc>ggOzero<Esc>GAc<Esc>3G0cwnew<Esc>GAd<Esc>:3timeline<CR>")
	lines := strings.Split(editortest.Text(e), "\n")
	if len(lines) != 3 || !strings.HasPrefix(lines[0], "  0") || !strings.HasPrefix(lines[1], "  1") || !strings.HasPrefix(lines[2], "* 4") {
		t.Fatalf(":3timeline listed %q, want states 0, 1 and 4", lines)
	}
	editortest.Feed(e, "ggd")
	if want := "@@ -1 +1 @@\n-two\n+new"; editortest.Text(e) != want {
		t.Errorf("d on state 0 showed %q, want %q", editortest.Text(e), want)
	}
	// <CR> restores only those lines, as a new state.
	editortest.Feed(e, ":q<CR>2G<CR>")
	if lines = strings.Split(editortest.Text(e), "\n"); len(lines) != 4 || !strings.HasPrefix(lines[3], "* 6") || !strings.HasSuffix(lines[3], "restore 1") {
		t.Errorf("after <CR> the window lists %q, want a new state 6", lines)
	}
	if editortest.Feed(e, ":q<CR>"); editortest.Text(e) != "zero\none\ntwoa\nthreecd" {
		t.Errorf("<CR> on state 1 left %q", editortest.Text(e))
	}
	// A selection is a range too, and the whole timeline is still there.
	if editortest.Feed(e, "ggVj:timeline<CR>"); len(strings.Split(editortest.Text(e), "\n")) != 2 {
		t.Errorf("a selection's timeline listed %q, want states 0 and 2", editortest.Text(e))
	}
	if editortest.Feed(e, ":q<CR>:timeline<CR>"); len(strings.Split(editortest.Text(e), "\n")) != 7 {
		t.Errorf(":timeline listed %q, want 7 states", editortest.Text(e))
	}
}

// B639
func TestB639PickDeleted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f.txt")
	editortest.Change(t, path, "first line\nsecond line\nthird line\n")
	e := editortest.Open(t, path)
	e.Use(timeline.New())
	e.SetSize(100, 24)
	editortest.Feed(e, ":pick deleted<CR>")
	if e.Message() != "no deleted text" {
		t.Errorf("with nothing deleted, :pick deleted said %q", e.Message())
	}
	// Two lines go, a word of them comes back as part of a moved line, and a
	// line typed is undone. Short text is left out.
	editortest.Feed(e, "ggdjonever mind<Esc>uGcwab<Esc>xx:pick deleted<CR>")
	var rows []string
	editortest.Settle(t, e, func() bool {
		f, _ := e.Menu()
		rows = nil
		for _, it := range f.Items {
			rows = append(rows, it.Label)
		}
		return len(rows) > 0
	})
	if len(rows) != 3 || !strings.Contains(rows[0], "third") || !strings.Contains(rows[1], "never mind") || !strings.Contains(rows[2], "first line  (2 lines)") {
		t.Fatalf(":pick deleted listed %q, want the newest first", rows)
	}
	editortest.Feed(e, "first")
	editortest.Settle(t, e, func() bool {
		f, _ := e.Menu()
		return strings.Contains(f.Doc, "first line\nsecond line")
	})
	editortest.Feed(e, "<CR>")
	editortest.Settle(t, e, func() bool { return strings.Contains(editortest.Text(e), "second") })
	if got := editortest.Text(e); got != "aline\nfirst line\nsecond line" {
		t.Errorf("picking the lines made %q", got)
	}
	if editortest.Feed(e, "u"); editortest.Text(e) != "aline" {
		t.Errorf("u after it left %q", editortest.Text(e))
	}
}
