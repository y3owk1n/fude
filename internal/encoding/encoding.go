// Package encoding reads and writes the encodings files come in besides
// plain UTF-8.
package encoding

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// Encoding is how a file holds its text.
type Encoding string

// UTF8 is a file's text as it is. Each other one is named as messages name
// it.
const (
	UTF8    Encoding = ""
	UTF8BOM Encoding = "UTF-8 with a byte order mark"
	UTF16LE Encoding = "UTF-16"
	UTF16BE Encoding = "big-endian UTF-16"
	Latin1  Encoding = "Latin-1"
)

// marks are the bytes that start a file of each encoding that has them.
var marks = map[Encoding]string{UTF8BOM: "\xef\xbb\xbf", UTF16LE: "\xff\xfe", UTF16BE: "\xfe\xff"}

// ErrLacks is a text with a character its encoding does not have.
var ErrLacks = errors.New("has no")

// Decode returns the text of a file's bytes b and their encoding, or false
// when they are in none. Only bytes that Encode gives back as they were
// are text.
func Decode(b string) (string, Encoding, bool) {
	for enc, mark := range marks {
		rest, ok := strings.CutPrefix(b, mark)
		switch {
		case !ok:
		case enc == UTF8BOM:
			return rest, enc, utf8.ValidString(rest)
		default:
			units := make([]uint16, len(rest)/2)
			for i := range units {
				units[i] = order(enc).Uint16([]byte(rest[2*i : 2*i+2]))
			}
			text := string(utf16.Decode(units))
			back, err := enc.Encode(text)
			return text, enc, err == nil && back == b
		}
	}
	if utf8.ValidString(b) {
		return b, UTF8, true
	}
	// Any bytes are Latin-1, so those with a NUL are taken for a binary
	// file, and those with a whole UTF-8 character for broken UTF-8.
	runes := make([]rune, 0, len(b))
	for i := 0; i < len(b); i++ {
		if _, n := utf8.DecodeRuneInString(b[i:]); b[i] == 0 || n > 1 {
			return b, UTF8, false
		}
		runes = append(runes, rune(b[i]))
	}
	return string(runes), Latin1, true
}

// Encode returns the bytes of a file that holds text, or ErrLacks.
func (enc Encoding) Encode(text string) (string, error) {
	out := []byte(marks[enc])
	switch enc {
	case UTF8, UTF8BOM:
		return string(out) + text, nil
	case Latin1:
		for _, r := range text {
			if r > 0xff {
				return "", fmt.Errorf("%s %w %q", enc, ErrLacks, r)
			}
			out = append(out, byte(r))
		}
		return string(out), nil
	}
	for _, u := range utf16.Encode([]rune(text)) {
		out = order(enc).AppendUint16(out, u)
	}
	return string(out), nil
}

// As returns a buffer's text as the file at path holds its own, with its
// encoding, line endings and final newline, for git to compare the two.
func As(path, text string) (string, error) {
	disk, err := os.ReadFile(path)
	if err != nil {
		return text, nil
	}
	old, enc, _ := Decode(string(disk))
	if strings.HasSuffix(old, "\n") {
		text += "\n"
	}
	if strings.Contains(old, "\r\n") {
		text = strings.ReplaceAll(text, "\n", "\r\n")
	}
	return enc.Encode(text)
}

// order is a UTF-16 encoding's byte order.
func order(enc Encoding) interface {
	binary.ByteOrder
	binary.AppendByteOrder
} {
	if enc == UTF16BE {
		return binary.BigEndian
	}
	return binary.LittleEndian
}
