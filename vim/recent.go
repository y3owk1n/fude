package vim

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// stroke is a command's keys as the user typed them, and whether it changed
// the text.
type stroke struct {
	keys []Key
	edit bool
}

// recentMost is how many commands the machine keeps for :macro.
const recentMost = 1000

// logKey adds k to the command being typed, and the command to strokes once
// it is done. The keys that start and stop a recording are left out, as a
// macro holding them would record over itself.
func (m *Machine) logKey(k Key, recording rune) {
	m.stroke.keys = append(m.stroke.keys, k)
	if !m.Idle() {
		return
	}
	if m.recording == recording {
		if len(m.strokes) == recentMost {
			m.strokes = slices.Delete(m.strokes, 0, recentMost/2)
		}
		m.strokes = append(m.strokes, m.stroke)
	}
	m.stroke = stroke{}
}

// exMacro is :macro, which puts the keys of the last n changes, with the
// motions between them, in a register.
func (m *Machine) exMacro(x exCall) error {
	name, count, _ := strings.Cut(x.arg, " ")
	r, size := utf8.DecodeRuneInString(name)
	n, err := 1, error(nil)
	if count = strings.TrimSpace(count); count != "" {
		n, err = strconv.Atoi(count)
	}
	if size == 0 || size != len(name) || !strings.ContainsRune(macroRegisters, r) || err != nil || n < 1 {
		return errors.New(":macro takes a register from a to z and a count of changes")
	}
	first, last, found := 0, 0, 0
	for i := len(m.strokes) - 1; i >= 0 && found < n; i-- {
		if !m.strokes[i].edit {
			continue
		}
		if found++; found == 1 {
			last = i
		}
		first = i
	}
	switch {
	case found == 0:
		return errors.New("no changes typed yet")
	case found < n:
		return fmt.Errorf("only %d changes typed", found)
	}
	var keys []Key
	for _, c := range m.strokes[first : last+1] {
		keys = append(keys, c.keys...)
	}
	m.setMacro(r, keys)
	m.msg = fmt.Sprintf("@%c runs %s", r, macroText(keys))
	return nil
}

// macroRegisters are the registers a macro can go in.
const macroRegisters = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
