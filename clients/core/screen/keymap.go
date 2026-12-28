// SPDX-License-Identifier: Apache-2.0

package screen

// Keysyms the input code refers to by name.
const (
	ksShiftL      = 0xffe1
	ksShiftR      = 0xffe2
	ksLevel3Shift = 0xfe03
	ksModeSwitch  = 0xff7e
)

// keymap is an X keyboard mapping: for every keycode, the keysym each
// modifier level produces.
type keymap struct {
	min  int
	per  int
	syms []uint32
}

// keyHit is where a keysym lives.
type keyHit struct {
	code int
	// level is 0 for the plain key, 1 with Shift, 2 with the level-3
	// modifier (AltGr), 3 with both.
	level int
	// shiftMatters is true when Shift changes what the key produces,
	// so the Shift state has to be right for this keysym to come out.
	shiftMatters bool
}

// column returns the core-protocol column of a level. With XKB, the
// first group's third and fourth levels are exported in columns 4
// and 5; columns 2 and 3 belong to the second group.
func levelColumn(level int) int {
	if level < 2 {
		return level
	}
	return level + 2
}

func (m *keymap) at(code, col int) uint32 {
	i := (code-m.min)*m.per + col
	if col >= m.per || i < 0 || i >= len(m.syms) {
		return 0
	}
	return m.syms[i]
}

// find locates keysym, preferring the lowest level and then the
// lowest keycode.
func (m *keymap) find(keysym uint32) (keyHit, bool) {
	if keysym == 0 || m.per == 0 {
		return keyHit{}, false
	}
	n := len(m.syms) / m.per
	for level := 0; level < 4; level++ {
		col := levelColumn(level)
		if col >= m.per {
			break
		}
		for k := 0; k < n; k++ {
			if m.syms[k*m.per+col] != keysym {
				continue
			}
			code := m.min + k
			base := levelColumn(level &^ 1)
			lo, hi := m.at(code, base), m.at(code, base+1)
			// A key with one symbol on it, such as Return or F1,
			// gives that symbol whatever Shift does.
			return keyHit{code: code, level: level, shiftMatters: hi != 0 && hi != lo}, true
		}
	}
	return keyHit{}, false
}

// spare returns keycodes that produce nothing, highest first. They
// are used to type symbols the layout does not have.
func (m *keymap) spare(limit int) []int {
	var out []int
	if m.per == 0 {
		return out
	}
	n := len(m.syms) / m.per
	for k := n - 1; k >= 0 && len(out) < limit; k-- {
		empty := true
		for c := 0; c < m.per; c++ {
			if m.syms[k*m.per+c] != 0 {
				empty = false
				break
			}
		}
		if empty {
			out = append(out, m.min+k)
		}
	}
	return out
}

// buttonForBit maps a bit of the RFB button mask to an X button.
// Bits 0-2 are left, middle and right; 3 and 4 scroll up and down;
// 5 and 6 scroll left and right; 7 is the back button.
func buttonForBit(bit int) byte {
	return byte(bit + 1)
}
