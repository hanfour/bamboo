// SPDX-License-Identifier: Apache-2.0

//go:build linux

package screen

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// Input goes through two wlroots protocols: zwlr_virtual_pointer_v1
// and zwp_virtual_keyboard_v1.
//
// A virtual keyboard sends key codes, and the compositor turns them
// into symbols with a keymap the client uploads. The viewer sends
// symbols. The keymap used here is a US layout on the usual key
// codes, so that shortcuts bound in the compositor and programs that
// look at key codes see what a real keyboard would send, plus a range
// of spare codes. A symbol the US layout lacks, or has on the other
// Shift level than the viewer's Shift state, is given a spare code
// that produces it at every level, and the keymap is uploaded again.

const (
	// Spare key codes, as evdev codes. The X protocol stops at 255,
	// which is evdev 247; programs under Xwayland see the same keys.
	wlDynFirst = 128
	wlDynLast  = 247

	// Modifier bits as the core keyboard protocol numbers them.
	wlModShift   = 1 << 0
	wlModControl = 1 << 2
	wlModAlt     = 1 << 3
	wlModSuper   = 1 << 6

	// Linux input button codes.
	btnLeft   = 0x110
	btnRight  = 0x111
	btnMiddle = 0x112
	btnSide   = 0x113

	// One wheel notch, in the pointer protocol's axis units.
	wlWheelStep = 15
)

// wlKeyPos is where the US layout has a symbol.
type wlKeyPos struct {
	code  int
	level int
	// two is true for a key with different symbols on its two levels.
	two bool
}

// wlUSKey is one key of the static part of the keymap.
type wlUSKey struct {
	code        int
	base, shift uint32
}

var wlUSKeys = buildUSKeys()

var wlUSIndex = func() map[uint32]wlKeyPos {
	m := map[uint32]wlKeyPos{}
	for _, k := range wlUSKeys {
		two := k.shift != 0 && k.shift != k.base
		if _, dup := m[k.base]; !dup {
			m[k.base] = wlKeyPos{code: k.code, two: two}
		}
		if two {
			if _, dup := m[k.shift]; !dup {
				m[k.shift] = wlKeyPos{code: k.code, level: 1, two: true}
			}
		}
	}
	return m
}()

func buildUSKeys() []wlUSKey {
	var out []wlUSKey
	row := func(first int, base, shift string) {
		for i := range base {
			out = append(out, wlUSKey{code: first + i, base: uint32(base[i]), shift: uint32(shift[i])})
		}
	}
	one := func(code int, sym uint32) { out = append(out, wlUSKey{code: code, base: sym}) }

	one(1, 0xff1b) // Escape
	row(2, "1234567890-=", "!@#$%^&*()_+")
	one(14, 0xff08)                                // BackSpace
	out = append(out, wlUSKey{15, 0xff09, 0xfe20}) // Tab, ISO_Left_Tab
	row(16, "qwertyuiop[]", "QWERTYUIOP{}")
	one(28, 0xff0d) // Return
	one(29, 0xffe3) // Control_L
	row(30, "asdfghjkl;'`", "ASDFGHJKL:\"~")
	one(42, 0xffe1) // Shift_L
	row(43, "\\zxcvbnm,./", "|ZXCVBNM<>?")
	one(54, 0xffe2) // Shift_R
	one(55, 0xffaa) // KP_Multiply
	one(56, 0xffe9) // Alt_L
	one(57, ' ')
	one(58, 0xffe5) // Caps_Lock
	for i := 0; i < 10; i++ {
		one(59+i, uint32(0xffbe+i)) // F1 to F10
	}
	one(69, 0xff7f) // Num_Lock
	one(70, 0xff14) // Scroll_Lock
	// The keypad with Num Lock on.
	for i, sym := range []uint32{0xffb7, 0xffb8, 0xffb9, 0xffad, 0xffb4, 0xffb5, 0xffb6, 0xffab, 0xffb1, 0xffb2, 0xffb3, 0xffb0, 0xffae} {
		one(71+i, sym)
	}
	one(87, 0xffc8)  // F11
	one(88, 0xffc9)  // F12
	one(96, 0xff8d)  // KP_Enter
	one(97, 0xffe4)  // Control_R
	one(98, 0xffaf)  // KP_Divide
	one(99, 0xff61)  // Print
	one(100, 0xffea) // Alt_R
	one(102, 0xff50) // Home
	one(103, 0xff52) // Up
	one(104, 0xff55) // Prior
	one(105, 0xff51) // Left
	one(106, 0xff53) // Right
	one(107, 0xff57) // End
	one(108, 0xff54) // Down
	one(109, 0xff56) // Next
	one(110, 0xff63) // Insert
	one(111, 0xffff) // Delete
	one(119, 0xff13) // Pause
	one(125, 0xffeb) // Super_L
	one(126, 0xffec) // Super_R
	one(127, 0xff67) // Menu
	return out
}

// wlModifier returns the modifier bit a keysym holds down. Caps Lock,
// Num Lock and AltGr are left out on purpose: the viewer has already
// applied them to the symbols it sends.
func wlModifier(keysym uint32) uint32 {
	switch keysym {
	case ksShiftL, ksShiftR:
		return wlModShift
	case 0xffe3, 0xffe4: // Control
		return wlModControl
	case 0xffe9, 0xffea, 0xffe7, 0xffe8: // Alt, Meta
		return wlModAlt
	case 0xffeb, 0xffec, 0xffed, 0xffee: // Super, Hyper
		return wlModSuper
	}
	return 0
}

// wlKeymapText writes the XKB keymap: the US keys plus dyn, the
// symbols currently bound to spare codes.
func wlKeymapText(dyn map[uint32]int) string {
	var sb strings.Builder
	sb.WriteString("xkb_keymap {\nxkb_keycodes \"bamboo\" {\nminimum = 8;\nmaximum = 255;\n")
	for code := 1; code <= wlDynLast; code++ {
		// XKB key codes are evdev codes plus 8.
		fmt.Fprintf(&sb, "<K%d> = %d;\n", code, code+8)
	}
	sb.WriteString("};\nxkb_types \"bamboo\" { include \"complete\" };\n")
	sb.WriteString("xkb_compatibility \"bamboo\" { include \"complete\" };\n")
	sb.WriteString("xkb_symbols \"bamboo\" {\n")
	for _, k := range wlUSKeys {
		if k.shift != 0 && k.shift != k.base {
			fmt.Fprintf(&sb, "key <K%d> { [ 0x%x, 0x%x ] };\n", k.code, k.base, k.shift)
		} else {
			fmt.Fprintf(&sb, "key <K%d> { [ 0x%x ] };\n", k.code, k.base)
		}
	}
	for code := wlDynFirst; code <= wlDynLast; code++ {
		for sym, c := range dyn {
			if c == code {
				fmt.Fprintf(&sb, "key <K%d> { [ 0x%x ] };\n", code, sym)
			}
		}
	}
	sb.WriteString("modifier_map Shift { <K42>, <K54> };\n")
	sb.WriteString("modifier_map Lock { <K58> };\n")
	sb.WriteString("modifier_map Control { <K29>, <K97> };\n")
	sb.WriteString("modifier_map Mod1 { <K56>, <K100> };\n")
	sb.WriteString("modifier_map Mod2 { <K69> };\n")
	sb.WriteString("modifier_map Mod4 { <K125>, <K126> };\n")
	sb.WriteString("};\n};\n")
	return sb.String()
}

// wlInput is the virtual pointer and keyboard of a wayland backend.
type wlInput struct {
	c     *wlConn
	start time.Time

	mu      sync.Mutex
	pointer uint32 // zwlr_virtual_pointer_v1, 0 when not offered
	kbd     uint32 // zwp_virtual_keyboard_v1, 0 when not offered

	x, y    int
	moved   bool
	buttons uint8

	held     map[uint32]int // keysym -> evdev code pressed for it
	dyn      map[uint32]int // keysym -> spare evdev code
	dynOrder []uint32       // least recently used first
	mods     uint32
}

func (in *wlInput) now() uint32 {
	return uint32(time.Since(in.start).Milliseconds()) //nolint:gosec // G115: protocol timestamps wrap
}

// uploadKeymap gives the compositor the current keymap. Callers hold
// mu.
func (in *wlInput) uploadKeymap() error {
	text := wlKeymapText(in.dyn) + "\x00"
	fd, err := unix.MemfdCreate("bamboo-keymap", unix.MFD_CLOEXEC)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()
	if _, err := unix.Write(fd, []byte(text)); err != nil {
		return err
	}
	// keymap(format = xkb_v1, fd, size)
	in.c.send(in.kbd, 0, new(wlMsg).uint(1).fd(fd).uint(uint32(len(text)))) //nolint:gosec // G115: a few kilobytes
	return nil
}

// spareFor returns a spare key code that produces keysym, binding
// one if needed. The least recently used binding that is not held
// down is replaced when all are taken. Callers hold mu.
func (in *wlInput) spareFor(keysym uint32) (int, bool) {
	if code, ok := in.dyn[keysym]; ok {
		for i, ks := range in.dynOrder {
			if ks == keysym {
				in.dynOrder = append(append(in.dynOrder[:i:i], in.dynOrder[i+1:]...), keysym)
				break
			}
		}
		return code, true
	}
	code := wlDynFirst + len(in.dynOrder)
	if code > wlDynLast {
		picked := -1
		for i, old := range in.dynOrder {
			if _, down := in.held[old]; !down {
				picked = i
				break
			}
		}
		if picked < 0 {
			return 0, false
		}
		old := in.dynOrder[picked]
		code = in.dyn[old]
		delete(in.dyn, old)
		in.dynOrder = append(in.dynOrder[:picked], in.dynOrder[picked+1:]...)
	}
	in.dyn[keysym] = code
	in.dynOrder = append(in.dynOrder, keysym)
	if err := in.uploadKeymap(); err != nil {
		delete(in.dyn, keysym)
		in.dynOrder = in.dynOrder[:len(in.dynOrder)-1]
		return 0, false
	}
	return code, true
}

// codeFor picks the key to press for keysym. Callers hold mu.
func (in *wlInput) codeFor(keysym uint32) (int, bool) {
	if pos, ok := wlUSIndex[keysym]; ok {
		shift := in.mods&wlModShift != 0
		if !pos.two || (pos.level == 1) == shift {
			return pos.code, true
		}
	}
	return in.spareFor(keysym)
}

func (in *wlInput) sendMods() {
	// modifiers(depressed, latched, locked, group)
	in.c.send(in.kbd, 2, new(wlMsg).uint(in.mods).uint(0).uint(0).uint(0))
}

func (in *wlInput) sendKey(code int, down bool) {
	state := uint32(0)
	if down {
		state = 1
	}
	in.c.send(in.kbd, 1, new(wlMsg).uint(in.now()).uint(uint32(code)).uint(state)) //nolint:gosec // G115: code is below 248
}

// heldMods is the modifier state the held keys add up to. Callers
// hold mu.
func (in *wlInput) heldMods() uint32 {
	var mods uint32
	for ks := range in.held {
		mods |= wlModifier(ks)
	}
	return mods
}

func (in *wlInput) key(down bool, keysym uint32) {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.kbd == 0 || keysym == 0 {
		return
	}
	if !down {
		code, ok := in.held[keysym]
		if !ok {
			return
		}
		delete(in.held, keysym)
		in.sendKey(code, false)
	} else {
		if _, ok := in.held[keysym]; ok {
			// Auto-repeat from the viewer. Wayland clients repeat
			// a held key themselves.
			return
		}
		code, ok := in.codeFor(keysym)
		if !ok {
			return
		}
		in.held[keysym] = code
		in.sendKey(code, true)
	}
	// The compositor does not derive modifiers from the keys of a
	// virtual keyboard; they are reported separately.
	if mods := in.heldMods(); mods != in.mods {
		in.mods = mods
		in.sendMods()
	}
}

func (in *wlInput) pointerTo(x, y, w, h int, buttons uint8) {
	in.mu.Lock()
	defer in.mu.Unlock()
	in.x, in.y, in.moved = x, y, true
	if in.pointer == 0 || w <= 0 || h <= 0 {
		return
	}
	t := in.now()
	// motion_absolute(time, x, y, x_extent, y_extent)
	in.c.send(in.pointer, 1, new(wlMsg).uint(t).uint(uint32(x)).uint(uint32(y)).uint(uint32(w)).uint(uint32(h))) //nolint:gosec // G115: clamped to the screen
	in.c.send(in.pointer, 4, nil)                                                                                // frame
	changed := buttons ^ in.buttons
	in.buttons = buttons
	for bit := 0; bit < 8; bit++ {
		if changed&(1<<bit) == 0 {
			continue
		}
		down := buttons&(1<<bit) != 0
		switch bit {
		case 0, 1, 2, 7:
			code := map[int]uint32{0: btnLeft, 1: btnMiddle, 2: btnRight, 7: btnSide}[bit]
			state := uint32(0)
			if down {
				state = 1
			}
			in.c.send(in.pointer, 2, new(wlMsg).uint(t).uint(code).uint(state)) // button
		default:
			// Bits 3 and 4 are one notch up and down, 5 and 6 left
			// and right. The notch is the press; the release that
			// follows means nothing.
			if !down {
				continue
			}
			axis := uint32(0) // vertical
			if bit >= 5 {
				axis = 1
			}
			dir := int32(1)
			if bit == 3 || bit == 5 {
				dir = -1
			}
			in.c.send(in.pointer, 5, new(wlMsg).uint(0)) // axis_source(wheel)
			// axis_discrete(time, axis, value, discrete)
			in.c.send(in.pointer, 7, new(wlMsg).uint(t).uint(axis).fixed(dir*wlWheelStep).int(dir))
		}
		in.c.send(in.pointer, 4, nil) // frame
	}
}

// release lets go of every key and button still held.
func (in *wlInput) release() {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.kbd != 0 {
		for ks, code := range in.held {
			in.sendKey(code, false)
			delete(in.held, ks)
		}
		if in.mods != 0 {
			in.mods = 0
			in.sendMods()
		}
	}
	if in.pointer != 0 {
		for bit, code := range map[int]uint32{0: btnLeft, 1: btnMiddle, 2: btnRight, 7: btnSide} {
			if in.buttons&(1<<bit) != 0 {
				in.c.send(in.pointer, 2, new(wlMsg).uint(in.now()).uint(code).uint(0))
				in.c.send(in.pointer, 4, nil)
			}
		}
		in.buttons = 0
	}
}
