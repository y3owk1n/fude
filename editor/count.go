package editor

import (
	"fmt"
	"slices"

	"github.com/y3owk1n/fude/core/kernel"
	"github.com/y3owk1n/fude/vim"
)

// countLimit is the most bytes of text the matches are counted in, as a
// count reads all of it between two keys.
const countLimit = 512 << 10

// counted is where the matches of a search start in a version of a
// buffer's text.
type counted struct {
	buf           *buffer
	version       kernel.Version
	pattern       string
	ignore, smart bool
}

// searchCount says which match of the last search the cursor of w, which
// shows t, is on and how many there are, as "3/12", or "" away from a
// match (B629).
func (e *Session) searchCount(w *window, t kernel.Snapshot) string {
	src, c := e.vim.Searched(), w.pos()
	if src == "" || e.vim.Mode() != vim.Normal || t.Len() > countLimit {
		return ""
	}
	at := slices.IndexFunc(e.vim.Matches(t, c, c), func(m [2]int) bool { return m[0] <= c && c < m[1] })
	if at < 0 {
		return ""
	}
	if now := (counted{w.buf, t.Version(), src, w.opts.IgnoreCase, w.opts.SmartCase}); e.counted != now {
		e.counted, e.matches = now, e.vim.Matches(t, 0, t.Len())
	}
	i, _ := slices.BinarySearchFunc(e.matches, c, func(m [2]int, c int) int {
		if m[1] <= c {
			return -1
		}
		return 1
	})
	return fmt.Sprintf("%d/%d", i+1, len(e.matches))
}
