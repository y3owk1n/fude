// Package timeline is a buffer's timeline log on disk. It is the kernel's
// Store, which keeps every node as it is made, so the timeline outlives
// the process (B33, B34, B198).
package timeline

import (
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/y3owk1n/fude/core/kernel"
	"github.com/y3owk1n/fude/internal/fsys"
	"github.com/y3owk1n/fude/internal/trace"
)

// record is one line of a log. The log starts with a base record, then
// holds a node record for every timeline node as it is made, a save record
// at every write, and a close record when the file is closed cleanly.
type record struct {
	Kind string        `json:"kind"`           // base, node, save or close
	Node *kernel.Node  `json:"node,omitempty"` // for node
	Head kernel.NodeID `json:"head"`           // for save and close
	Hash string        `json:"hash,omitempty"` // of the text, for base and save
	// text returns the text of a base or save record. The writer hashes it
	// and keeps a copy.
	text func() kernel.Snapshot
}

// Log is one buffer's log. It is the kernel's Store, so the kernel hands it
// every node as the node is made. A goroutine of its own writes the records,
// so the editor loop never waits on the disk (D19).
type Log struct {
	path string

	mu       sync.Mutex
	wrote    sync.Cond                // signalled when the writer stops
	queue    []record                 // for the writer
	writing  bool                     // a writer runs
	err      error                    // the first write that failed, which stops the log
	reported bool                     // Failed returned err
	saved    record                   // the last base or save record, which the next open matches
	base     *record                  // the record a new log starts with, held until the first change
	hashes   map[kernel.NodeID]string // of the text at the start and at each save
}

// Cap is the size over which a clean close cuts a log, as opening the file
// reads the whole log (N26). fude keeps no copy of a longer text.
const Cap = 1 << 20

// Room is how much all the logs and copies may take. The oldest go first
// (B382).
const Room = 50 << 20

// Loaded is what a log holds for text that still matches it.
type Loaded struct {
	Nodes   []kernel.Node
	Head    kernel.NodeID   // the node the text is at
	Saves   []kernel.NodeID // the head at each write
	Unsaved kernel.NodeID   // the newest node made after the last write, if the file was not closed cleanly
	Text    string          // the text at Head
	Outside bool            // the file changed since the last write, so the caller writes a save
	hashes  map[kernel.NodeID]string
	last    string // the hash of the last write, or of the start
	based   bool   // the log starts with its base record
}

// find returns the last state in hashes whose text has the hash sum.
func find(hashes map[kernel.NodeID]string, sum string) (kernel.NodeID, bool) {
	var at kernel.NodeID
	found := false
	for id, h := range hashes {
		if h == sum && (!found || id.Seq > at.Seq) {
			at, found = id, true
		}
	}
	return at, found
}

// Open reads the log at path for a file whose text is text, and returns the
// timeline. Head is the state whose text it is. When fude never saved that
// text, the file changed outside fude, and Head is the last save, from the
// copy kept beside the log (B635). With no copy, or a text over Cap, Open
// deletes the log and starts a new one from the text. It leaves the copy, which
// Windows does not delete while another fude writes it. The next write replaces
// it, or Prune deletes it. fude writes the new log at the first change, so a
// file that is only read gets no log. The text of a file with no log is hashed
// only then.
func Open(path, text string) (*Log, Loaded, error) {
	l := newLog(path)
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		l.hold(text)
		return l, Loaded{Text: text}, nil
	}
	sum := hash(text)
	at := time.Now()
	loaded, err := read(path)
	if err != nil {
		return nil, Loaded{}, err
	}
	loaded.Text = text
	ok := loaded.based
	if ok && loaded.last != sum {
		loaded.Outside = true
		if id, known := find(loaded.hashes, sum); known {
			loaded.Head = id
		} else {
			loaded.Text, ok = readCopy(path, loaded.last)
			ok = ok && len(text) <= Cap
		}
	}
	if !ok {
		// Rename the log before deleting it. Windows keeps a deleted file's
		// name taken while another fude has the file open (B382).
		aside := path + "." + strconv.FormatInt(time.Now().UnixNano(), 10)
		switch err := os.Rename(path, aside); {
		case err == nil:
			if err := os.Remove(aside); err != nil {
				return nil, Loaded{}, fmt.Errorf("delete timeline log %s: %w", aside, err)
			}
			trace.Record("file", fmt.Sprintf("deleted %q, as the text no longer matches it", path), 0)
		case !errors.Is(err, fs.ErrNotExist):
			return nil, Loaded{}, fmt.Errorf("delete timeline log %s: %w", path, err)
		}
		l.hold(text)
		return l, Loaded{Text: text}, nil
	}
	trace.Record("file", fmt.Sprintf("read %q, %d nodes", path, len(loaded.Nodes)), time.Since(at))
	l.hashes = loaded.hashes
	if loaded.Outside {
		return l, loaded, nil
	}
	l.saved = record{Kind: "base", Head: loaded.Head, Hash: sum}
	if len(loaded.Saves) > 0 {
		l.saved.Kind = "save"
	}
	// A session that ended without closing the file did not cut its log, so
	// opening cuts it, unless it holds changes for :recover (N26).
	info, err := os.Stat(path)
	if err != nil {
		return nil, Loaded{}, fmt.Errorf("read timeline log %s: %w", path, err)
	}
	if info.Size() <= Cap || loaded.Unsaved != (kernel.NodeID{}) {
		return l, loaded, nil
	}
	// On Windows the cut fails while another fude writes the log. The file
	// then opens with the log uncut.
	at = time.Now()
	err = l.cut(loaded.Nodes, loaded.Head, loaded.Saves)
	trace.Since("file", fmt.Sprintf("cut %q, %d bytes", path, info.Size()), at, err)
	if err != nil {
		if rerr := os.Remove(path + ".new"); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
			return nil, Loaded{}, fmt.Errorf("cut timeline log %s: %w", path, rerr)
		}
		return l, loaded, nil
	}
	if loaded, err = read(path); err != nil {
		return nil, Loaded{}, err
	}
	loaded.Text, l.hashes = text, loaded.hashes
	return l, loaded, nil
}

// At returns the state fude saved text at, or false if it never did.
func (l *Log) At(text string) (kernel.NodeID, bool) {
	sum := hash(text)
	l.mu.Lock()
	defer l.mu.Unlock()
	return find(l.hashes, sum)
}

// copyPath is where the copy of the last saved text is, for the log at path.
func copyPath(path string) string { return strings.TrimSuffix(path, ".log") + ".gz" }

// writeCopy keeps t, compressed, beside the log at path, so a change made
// outside fude can join the timeline (B635). A text over Cap has no copy.
func writeCopy(path string, t kernel.Snapshot) error {
	if t.Len() > Cap {
		if err := os.Remove(copyPath(path)); !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	for c := range t.Chunks(0, t.Len()) {
		if _, err := io.WriteString(z, c); err != nil {
			return err
		}
	}
	if err := z.Close(); err != nil {
		return err
	}
	return os.WriteFile(copyPath(path), b.Bytes(), 0o600)
}

// readCopy returns the copy beside the log at path, or false when there is
// none whose hash is want.
func readCopy(path, want string) (string, bool) {
	data, err := fsys.ReadFile(copyPath(path))
	if errors.Is(err, fs.ErrNotExist) {
		return "", false
	}
	var text []byte
	if err == nil {
		var z *gzip.Reader
		if z, err = gzip.NewReader(bytes.NewReader(data)); err == nil {
			text, err = io.ReadAll(io.LimitReader(z, Cap+1))
		}
	}
	if err != nil {
		// A crash can cut a copy short.
		trace.Record("file", fmt.Sprintf("read %q: %v", copyPath(path), err), 0)
		return "", false
	}
	return string(text), hash(string(text)) == want
}

// Prune deletes the logs in dir last written before old, then the oldest
// until the rest fit in room, each with its copy. The newest always stays. It
// also deletes the logs renamed for deleting that a fude stopped before it
// deleted (B382).
func Prune(dir string, old time.Time, room int64) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("prune timeline logs in %s: %w", dir, err)
	}
	type file struct {
		name string
		at   time.Time // zero for a copy with no log
		size int64     // of the log and its copy
	}
	files := map[string]*file{}
	var gone []string
	for _, en := range entries {
		name, ext, _ := strings.Cut(en.Name(), ".")
		if nanos, ok := strings.CutPrefix(ext, "log."); ok {
			// .log.new is a log being cut.
			if _, err := strconv.ParseInt(nanos, 10, 64); err == nil {
				gone = append(gone, en.Name())
			}
			continue
		}
		if ext != "log" && ext != "gz" {
			continue
		}
		info, err := en.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("prune timeline logs in %s: %w", dir, err)
		}
		f := files[name]
		if f == nil {
			f = &file{name: name}
			files[name] = f
		}
		f.size += info.Size()
		if ext == "log" {
			f.at = info.ModTime()
		}
	}
	newest := slices.SortedFunc(maps.Values(files), func(a, b *file) int { return b.at.Compare(a.at) })
	total := int64(0)
	for i, f := range newest {
		if total += f.size; f.at.Before(old) || i > 0 && total > room {
			gone = append(gone, f.name+".log", f.name+".gz")
		}
	}
	for _, name := range gone {
		// Another fude may have pruned it first.
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("prune timeline logs in %s: %w", dir, err)
		}
	}
	return nil
}

// hash is the SHA-256 of text, in hex.
func hash(text string) string {
	// A chunk at a time, as converting a long text whole would copy it.
	h, buf := sha256.New(), make([]byte, 64<<10)
	for len(text) > 0 {
		n := copy(buf, text)
		h.Write(buf[:n])
		text = text[n:]
	}
	return hex.EncodeToString(h.Sum(nil))
}

// hashOf is hash for a snapshot of the text.
func hashOf(t kernel.Snapshot) string {
	const chunk = 64 << 10
	h, buf := sha256.New(), make([]byte, 0, chunk)
	for at := 0; at < t.Len(); at += chunk {
		buf = t.AppendSlice(buf[:0], at, min(at+chunk, t.Len()))
		h.Write(buf)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Append writes a node to the log.
func (l *Log) Append(n kernel.Node) { l.write(record{Kind: "node", Node: &n}) }

// Saved records a write of t at head.
func (l *Log) Saved(head kernel.NodeID, t kernel.Snapshot) {
	l.write(record{Kind: "save", Head: head, text: func() kernel.Snapshot { return t }})
}

// newLog returns the log at path, which nothing has written yet.
func newLog(path string) *Log {
	l := &Log{path: path, hashes: map[kernel.NodeID]string{}}
	l.wrote.L = &l.mu
	return l
}

// hold keeps the record a new log of text starts with until the first
// change.
func (l *Log) hold(text string) {
	l.base = &record{Kind: "base", text: func() kernel.Snapshot { return kernel.New(text, nil).Snapshot() }}
	l.saved = record{Kind: "base"}
}

// write queues r for the writer, and starts one when none runs.
func (l *Log) write(r record) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.err != nil {
		return
	}
	if l.base != nil {
		if r.Kind == "close" {
			return
		}
		l.queue, l.base = append(l.queue, *l.base), nil
	}
	// A save's hash comes from the writer, which sets it on l.saved too.
	if r.Kind == "base" || r.Kind == "save" {
		l.saved, l.saved.text = r, nil
	}
	l.queue = append(l.queue, r)
	if !l.writing {
		l.writing = true
		go l.drain()
	}
}

// drain writes what is queued, a batch at a time, until nothing is.
func (l *Log) drain() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for len(l.queue) > 0 && l.err == nil {
		batch := l.queue
		l.queue = nil
		l.mu.Unlock()
		var lines []byte
		var err error
		var last func() kernel.Snapshot // the newest text written, to copy
		for i := range batch {
			if r := &batch[i]; r.text != nil {
				text := r.text
				r.Hash, r.text = hashOf(text()), nil
				// Another fude may have started the log since this one opened
				// the file.
				if _, serr := os.Stat(l.path); r.Kind == "base" && serr == nil {
					continue
				}
				last = text
			}
			line, merr := json.Marshal(batch[i])
			err = cmp.Or(err, merr)
			lines = append(append(lines, line...), '\n')
		}
		if err == nil {
			err = l.append(lines)
		}
		if err == nil && last != nil {
			// The log works without its copy.
			if cerr := writeCopy(l.path, last()); cerr != nil {
				trace.Record("file", fmt.Sprintf("copy the text of %q: %v", l.path, cerr), 0)
			}
		}
		l.mu.Lock()
		if err != nil {
			l.err = fmt.Errorf("timeline log %s: %w", l.path, err)
		}
		for _, r := range batch {
			if r.Hash == "" {
				continue
			}
			l.hashes[r.Head] = r.Hash
			if l.saved.Kind == r.Kind && l.saved.Head == r.Head {
				l.saved.Hash = r.Hash
			}
		}
	}
	l.queue, l.writing = nil, false
	l.wrote.Broadcast()
}

// append writes lines at the end of the log and closes the file. No fude
// then holds a log open between writes, so on Windows another fude can
// replace it (B198).
func (l *Log) append(lines []byte) error {
	if err := os.MkdirAll(filepath.Dir(l.path), 0o700); err != nil {
		return err
	}
	f, err := fsys.Append(l.path, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(lines)
	return errors.Join(err, f.Close())
}

// Busy reports whether records wait to be written.
func (l *Log) Busy() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.writing
}

// wait returns once the writer has written everything queued.
func (l *Log) wait() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for l.writing {
		l.wrote.Wait()
	}
}

// Close records a clean close at t's head and releases the file. With cut,
// a log over Cap whose text is at its last save is then cut to the newest
// nodes on the way to the head that fit in Cap (B198).
func (l *Log) Close(t *kernel.Buffer, saves []kernel.NodeID, cut bool) {
	head := t.Head()
	l.end(head)
	if l.base != nil {
		return
	}
	// end waited for the writer, so nothing else reads or writes the fields now.
	if !cut || l.err != nil || head != l.saved.Head {
		return
	}
	info, err := os.Stat(l.path)
	if err != nil {
		l.err = fmt.Errorf("timeline log %s: %w", l.path, err)
		return
	}
	if info.Size() > Cap {
		at := time.Now()
		l.err = l.cut(t.Nodes(), head, saves)
		trace.Since("file", fmt.Sprintf("cut %q, %d bytes", l.path, info.Size()), at, l.err)
	}
}

// end writes the close record at head and waits for the writer.
func (l *Log) end(head kernel.NodeID) {
	l.write(record{Kind: "close", Head: head})
	l.wait()
}

// cut rewrites the log with the nodes on the way to head, from the newest,
// until the next one would take it past Cap. The oldest node kept starts
// from the log's start. It drops older nodes and the branches off that way.
func (l *Log) cut(nodes []kernel.Node, head kernel.NodeID, saves []kernel.NodeID) error {
	byID := make(map[kernel.NodeID]kernel.Node, len(nodes))
	for _, n := range nodes {
		byID[n.ID] = n
	}
	var kept []kernel.Node // newest first
	keep := map[kernel.NodeID]bool{}
	for id, size := head, 0; id != (kernel.NodeID{}); {
		n := byID[id]
		line, err := json.Marshal(record{Kind: "node", Node: &n})
		if err != nil {
			return fmt.Errorf("cut timeline log %s: %w", l.path, err)
		}
		// The head always stays, so undo reverts the newest change.
		if size += len(line); size > Cap && len(kept) > 0 {
			break
		}
		kept, keep[id] = append(kept, n), true
		id = n.Parent
	}
	var start kernel.NodeID // the state the cut log starts from
	if len(kept) > 0 {
		start = kept[len(kept)-1].Parent
		kept[len(kept)-1].Parent = kernel.NodeID{}
	}
	cut := newLog(l.path + ".new")
	if err := os.Remove(cut.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("cut timeline log %s: %w", l.path, err)
	}
	cut.write(record{Kind: "base", Hash: l.hashes[start]})
	for i := len(kept) - 1; i >= 0; i-- {
		cut.write(record{Kind: "node", Node: &kept[i]})
	}
	// The last save is l.saved, which carries the hash the next open matches.
	if l.saved.Kind == "save" {
		saves = saves[:len(saves)-1]
	}
	for _, s := range saves {
		if keep[s] {
			cut.write(record{Kind: "save", Head: s, Hash: l.hashes[s]})
		}
	}
	cut.write(l.saved)
	cut.end(head)
	if cut.err != nil {
		return cut.err
	}
	if err := os.Rename(cut.path, l.path); err != nil {
		return fmt.Errorf("cut timeline log %s: %w", l.path, err)
	}
	return nil
}

// Failed returns a write error the first time it is asked, so the caller
// reports it once.
func (l *Log) Failed() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.err == nil || l.reported {
		return nil
	}
	l.reported = true
	return l.err
}

// read parses the log at path.
func read(path string) (Loaded, error) {
	f, err := fsys.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Loaded{}, nil
	}
	if err != nil {
		return Loaded{}, fmt.Errorf("read timeline log %s: %w", path, err)
	}
	defer f.Close()
	l := Loaded{hashes: map[kernel.NodeID]string{}}
	closed, first := false, true
	s := bufio.NewScanner(f)
	s.Buffer(nil, 1<<30)
	for s.Scan() {
		var r record
		if err := json.Unmarshal(s.Bytes(), &r); err != nil {
			// A line cut short by a crash ends the log.
			break
		}
		// Another fude may have deleted the log while this file was open, and
		// what was written since has no start.
		if first {
			l.based, first = r.Kind == "base", false
		}
		switch r.Kind {
		case "base", "save":
			l.last, closed = r.Hash, false
			if r.Hash != "" {
				l.hashes[r.Head] = r.Hash
			}
			l.Head, l.Unsaved = r.Head, kernel.NodeID{}
			if r.Kind == "save" {
				l.Saves = append(l.Saves, r.Head)
			}
		case "node":
			l.Nodes = append(l.Nodes, *r.Node)
			l.Unsaved, closed = r.Node.ID, false
		case "close":
			closed = true
		}
	}
	if err := s.Err(); err != nil {
		return Loaded{}, fmt.Errorf("read timeline log %s: %w", path, err)
	}
	if closed {
		l.Unsaved = kernel.NodeID{}
	}
	return l, nil
}
