package editor

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"github.com/y3owk1n/fude/core/kernel"
	"github.com/y3owk1n/fude/internal/encoding"
	"github.com/y3owk1n/fude/internal/fsys"
)

// file is a path and the on-disk format of its text, which a write keeps.
type file struct {
	path     string
	crlf     bool // every line ended in \r\n
	eol      bool // the text ended in a newline
	isNew    bool
	readonly bool // in no encoding fude reads
	encoding encoding.Encoding
	image    bool // a PNG, JPEG or GIF, whose text is a line naming it (B304)

	// The file's modification time and size when fude last read or wrote it.
	mod    time.Time
	size   int64
	warned bool // fude warned that the file changed on disk since then
}

// read returns the file at path and its text. The text has \n line endings
// and no final newline.
func read(path string) (file, string, error) {
	f := file{path: path, eol: true}
	text, err := slurp(path)
	if errors.Is(err, fs.ErrNotExist) {
		f.isNew = true
		return f, "", nil
	}
	if err != nil {
		return f, "", fmt.Errorf("open %s: %w", path, err)
	}
	f.note()
	f, text = f.decode(text)
	return f, text, nil
}

// decode returns the text a file's bytes hold, and f with their format.
func (f file) decode(text string) (file, string) {
	var ok bool
	if text, f.encoding, ok = encoding.Decode(text); !ok {
		f.readonly = true
		// An image file reads as a line that names it, and shows the image
		// below (B304).
		if cfg, format, err := image.DecodeConfig(strings.NewReader(text)); err == nil {
			f.image = true
			text = fmt.Sprintf("%s, %d by %d pixels", strings.ToUpper(format), cfg.Width, cfg.Height)
		}
		return f, text
	}
	if n := strings.Count(text, "\n"); n > 0 && strings.Count(text, "\r\n") == n {
		f.crlf = true
		text = strings.ReplaceAll(text, "\r\n", "\n")
	}
	if text != "" {
		f.eol = strings.HasSuffix(text, "\n")
		text = strings.TrimSuffix(text, "\n")
	}
	return f, text
}

// slurp reads the file at path into a string without copying it. Nothing
// else holds the bytes, so they never change.
func slurp(path string) (string, error) {
	b, err := os.ReadFile(path)
	return unsafe.String(unsafe.SliceData(b), len(b)), err
}

// write stores t at the file's path through a temp file and a rename, so a
// failed write leaves the old file unchanged. It returns the bytes written.
// The text goes in the encoding the file came in (B626).
func (f *file) write(t kernel.Snapshot) (int, error) {
	path := f.path
	if p, err := filepath.EvalSymlinks(path); err == nil {
		path = p
	}
	mode := fs.FileMode(0o644)
	if fi, err := os.Stat(path); err == nil {
		mode = fi.Mode().Perm()
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".fude-*")
	if _, serr := os.Stat(filepath.Dir(path)); err != nil && errors.Is(serr, fs.ErrNotExist) {
		return 0, fmt.Errorf("write %s: the folder %s does not exist", f.path, filepath.Dir(path))
	}
	if err != nil {
		return 0, fmt.Errorf("write %s: %w", f.path, err)
	}
	defer os.Remove(tmp.Name())
	// It writes a chunk at a time, since the whole text would be a copy of
	// the file. In another encoding than UTF-8 it is one chunk.
	chunk := 1 << 20
	if f.encoding != encoding.UTF8 {
		chunk = max(t.Len(), 1)
	}
	n, buf := 0, make([]byte, 0, chunk+1)
	for at := 0; ; at += chunk {
		end := min(at+chunk, t.Len())
		buf = t.AppendSlice(buf[:0], at, end)
		if end == t.Len() && f.eol {
			buf = append(buf, '\n')
		}
		out := buf
		if f.crlf {
			out = bytes.ReplaceAll(buf, []byte("\n"), []byte("\r\n"))
		}
		if f.encoding != encoding.UTF8 {
			s, err := f.encoding.Encode(string(out))
			if err != nil {
				tmp.Close()
				return 0, fmt.Errorf("write %s: %w", f.path, err)
			}
			out = []byte(s)
		}
		var w int
		w, err = tmp.Write(out)
		n += w
		if err != nil || end == t.Len() {
			break
		}
	}
	err = errors.Join(err, tmp.Chmod(mode), tmp.Sync(), tmp.Close())
	if err == nil {
		err = fsys.Replace(tmp.Name(), path)
	}
	if err != nil {
		return 0, fmt.Errorf("write %s: %w", f.path, err)
	}
	f.note()
	return n, nil
}

// note records the file's modification time and size on disk.
func (f *file) note() {
	if fi, err := os.Stat(f.path); err == nil {
		f.mod, f.size, f.warned = fi.ModTime(), fi.Size(), false
	}
}

// changed reports whether the file on disk changed since fude last read or
// wrote it.
func (f *file) changed() bool {
	fi, err := os.Stat(f.path)
	return f.path != "" && err == nil && (!fi.ModTime().Equal(f.mod) || fi.Size() != f.size)
}

// under returns path from dir, and whether path is inside dir.
func under(dir, path string) (string, bool) {
	rel, err := filepath.Rel(dir, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return rel, true
}
