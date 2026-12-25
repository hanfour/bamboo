// SPDX-License-Identifier: Apache-2.0

//go:build linux

package screen

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hanfour/bamboo/clients/core/rfb"
	"golang.org/x/sys/unix"
)

// The Wayland backend works with compositors built on wlroots (sway,
// Hyprland, labwc, river and others). It uses their protocols:
//
//	zwlr_screencopy_manager_v1        the picture, with damage
//	zwlr_virtual_pointer_manager_v1   pointer, buttons, wheel
//	zwp_virtual_keyboard_manager_v1   keys
//	zwlr_data_control_manager_v1      clipboard
//
// The request and event numbers in these files follow the protocol
// descriptions published with wlroots (wlr-protocols and
// virtual-keyboard-unstable-v1, both under the MIT licence) and
// wayland.xml. GNOME and KDE do not offer these protocols; they need
// the desktop portal and PipeWire, which is a different backend.

const (
	// The capture stops when nobody has asked for the picture for
	// this long, and starts again on the next Poll or Grab.
	wlIdleAfter = 3 * time.Second
	// A capture the compositor refused is tried again after this
	// long. It refuses while the output is switched off.
	wlRetryAfter = 250 * time.Millisecond
	// A capture that waits for damage is answered at the next change
	// of the output. A change that lands between one frame and the
	// request for the next is counted by the compositor but does not
	// answer the request. So when the output has been quiet this
	// long after a frame, it is fetched once more and compared.
	wlSettle = 100 * time.Millisecond
	// A whole-screen Grab of a picture older than this fetches and
	// compares as well, in case the compositor did not report a
	// change at all.
	wlStaleAfter = time.Second
	// The comparison works on bands of this many rows.
	wlDiffBand = 32
	// More damage rectangles than this are merged into one.
	wlMaxDamage = 64
	// How long the compositor may take to answer while opening.
	wlOpenTimeout = 5 * time.Second
	wlMaxSide     = 16384
)

// Pixel formats as wl_shm numbers them. The two below 2 are
// historical; the others are DRM four-character codes.
const (
	wlFmtARGB8888    = 0
	wlFmtXRGB8888    = 1
	wlFmtXBGR8888    = 0x34324258
	wlFmtABGR8888    = 0x34324241
	wlFmtXRGB2101010 = 0x30335258
	wlFmtARGB2101010 = 0x30335241
	wlFmtXBGR2101010 = 0x30334258
	wlFmtABGR2101010 = 0x30334241
)

// errNoWayland means there is no compositor to try, as opposed to
// one that was found and cannot be shared.
var errNoWayland = errors.New("no Wayland compositor is running")

type wlGlobal struct {
	name, version uint32
}

type wlOutput struct {
	wlGlobal
	id   uint32
	w, h int
	// label is the compositor's name for the output, such as
	// "DP-1"; older compositors do not tell it.
	label string
}

// wlBuffer is the shared memory the compositor copies frames into.
type wlBuffer struct {
	id           uint32
	data         []byte
	w, h, stride int
	format       uint32
}

type wayland struct {
	c    *wlConn
	path string
	// want names the output to share: its number from 1, its name,
	// or "primary". Empty takes the largest.
	want string

	shm, seat   uint32
	output      wlOutput
	copyMgr     uint32
	copyVersion uint32
	in          wlInput
	clip        *wlClip
	notify      chan struct{}

	// mu guards everything below except buf.
	mu         sync.Mutex
	w, h       int
	front      []byte // the latest picture, BGRX
	have       bool   // front holds a complete frame
	pend       []rfb.Rect
	pendResize bool
	running    bool // a capture is on its way or scheduled
	cur        *wlFrame
	lastUse    time.Time
	lastFrame  time.Time
	grab       []byte

	// buf belongs to the read goroutine.
	buf wlBuffer
}

// wlFrame is one capture in progress.
type wlFrame struct {
	b          *wayland
	id         uint32
	withDamage bool
	// diff marks a whole frame that is compared with the picture
	// to find what changed.
	diff bool
	// dead marks a frame that is finished or was given up; further
	// events are ignored. Guarded by the backend's mu.
	dead       bool
	format     uint32
	w, h       int
	stride     int
	haveFormat bool
	copied     bool
	yInvert    bool
	damage     []rfb.Rect
}

func wlFormatOK(format uint32) bool {
	switch format {
	case wlFmtARGB8888, wlFmtXRGB8888, wlFmtXBGR8888, wlFmtABGR8888,
		wlFmtXRGB2101010, wlFmtARGB2101010, wlFmtXBGR2101010, wlFmtABGR2101010:
		return true
	}
	return false
}

// wlConvertRow writes n pixels of src, in the given format, to dst
// as BGRX.
func wlConvertRow(dst, src []byte, n int, format uint32) {
	switch format {
	case wlFmtARGB8888, wlFmtXRGB8888:
		copy(dst[:n*4], src[:n*4])
	case wlFmtXBGR8888, wlFmtABGR8888:
		for i := 0; i < n; i++ {
			d, s := dst[i*4:i*4+4], src[i*4:i*4+4]
			d[0], d[1], d[2], d[3] = s[2], s[1], s[0], 0xff
		}
	default:
		// Ten bits a channel, in one little-endian word.
		redFirst := format == wlFmtXBGR2101010 || format == wlFmtABGR2101010
		for i := 0; i < n; i++ {
			d := dst[i*4 : i*4+4]
			v := binary.LittleEndian.Uint32(src[i*4:])
			lo, mid, hi := byte(v>>2), byte(v>>12), byte(v>>22) //nolint:gosec // G115: the top eight of ten bits
			if redFirst {
				lo, hi = hi, lo
			}
			d[0], d[1], d[2], d[3] = lo, mid, hi, 0xff
		}
	}
}

// openWayland opens a wlroots compositor. target is a socket path, a
// socket name such as "wayland-1", or empty for the first compositor
// found that can be shared.
func openWayland(target string) (Backend, error) {
	var sockets []string
	switch {
	case strings.Contains(target, "/"):
		sockets = []string{target}
	default:
		for _, s := range findWaylandSockets() {
			if target == "" || filepath.Base(s) == target {
				sockets = append(sockets, s)
			}
		}
	}
	if len(sockets) == 0 {
		if target != "" {
			return nil, fmt.Errorf("%w: no Wayland socket named %q was found", ErrNoDisplay, target)
		}
		return nil, fmt.Errorf("%w: %w", ErrNoDisplay, errNoWayland)
	}
	var last error
	for _, s := range sockets {
		b, err := openWaylandSocket(s, "")
		if err == nil {
			return b, nil
		}
		// An unsupported compositor is the more useful thing to
		// report than a stale socket beside it.
		if last == nil || errors.Is(err, ErrNoDisplay) {
			last = err
		}
	}
	if !errors.Is(last, ErrNoDisplay) {
		last = fmt.Errorf("%w: %w", ErrNoDisplay, last)
	}
	return nil, last
}

// findWaylandSockets lists the compositor sockets on this machine,
// the one named by the environment first. A service started by
// systemd has no WAYLAND_DISPLAY of its own, so the sockets are taken
// from the processes of the desktop session, and from the runtime
// directories of logged-in users.
func findWaylandSockets() []string {
	var out []string
	seen := map[string]bool{}
	// add takes a socket named the way WAYLAND_DISPLAY names it. With
	// owner set, the socket must belong to that user: a process may
	// point at its own user's compositor and at nothing else.
	add := func(runtimeDir, name string, owner int64) {
		if name == "" {
			return
		}
		path := name
		if !filepath.IsAbs(path) {
			if runtimeDir == "" {
				return
			}
			path = filepath.Join(runtimeDir, name)
		}
		path = filepath.Clean(path)
		if seen[path] {
			return
		}
		var st unix.Stat_t
		if unix.Stat(path, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFSOCK {
			return
		}
		if owner >= 0 && int64(st.Uid) != owner {
			return
		}
		seen[path] = true
		out = append(out, path)
	}
	add(os.Getenv("XDG_RUNTIME_DIR"), os.Getenv("WAYLAND_DISPLAY"), -1)

	procs, _ := filepath.Glob("/proc/[0-9]*/environ")
	sort.Strings(procs)
	for _, p := range procs {
		raw, err := os.ReadFile(p) //nolint:gosec // G304: a /proc path built from a glob
		if err != nil {
			continue
		}
		var dir, name string
		for _, kv := range strings.Split(string(raw), "\x00") {
			if v, ok := strings.CutPrefix(kv, "XDG_RUNTIME_DIR="); ok {
				dir = v
			} else if v, ok := strings.CutPrefix(kv, "WAYLAND_DISPLAY="); ok {
				name = v
			}
		}
		var st unix.Stat_t
		if name == "" || unix.Stat(filepath.Dir(p), &st) != nil {
			continue
		}
		add(dir, name, int64(st.Uid))
	}
	// A compositor whose clients all hide their environment is
	// still found in the runtime directory of its user.
	globbed, _ := filepath.Glob("/run/user/*/wayland-*")
	sort.Strings(globbed)
	for _, p := range globbed {
		if !strings.HasSuffix(p, ".lock") {
			add("", p, -1)
		}
	}
	return out
}

func openWaylandSocket(path, output string) (Backend, error) {
	c, err := wlDial(path)
	if err != nil {
		return nil, fmt.Errorf("screen: open Wayland socket %s: %w", path, err)
	}
	b := &wayland{c: c, path: path, want: output, notify: make(chan struct{}, 1)}
	b.in = wlInput{c: c, start: time.Now(), held: map[uint32]int{}, dyn: map[uint32]int{}}
	ready := make(chan error, 1)
	go func() {
		c.read()
		// The buffer is unmapped only here, where nothing can be
		// reading it any more.
		b.dropBuffer()
		b.signal()
	}()
	go func() { ready <- b.init() }()
	select {
	case err = <-ready:
	case <-time.After(wlOpenTimeout):
		err = fmt.Errorf("screen: the Wayland compositor at %s did not answer", path)
	}
	if err != nil {
		c.fail(err)
		return nil, err
	}
	return b, nil
}

// init binds the globals and waits for the first frame.
func (b *wayland) init() error {
	c := b.c
	// gmu guards what the registry handler shares with this
	// function: the handler runs on the read goroutine.
	var gmu sync.Mutex
	listed := map[string][]wlGlobal{}
	var outputName uint32
	chosen := false
	var outputs []*wlOutput
	registry := c.newID(nil)
	c.setHandler(registry, func(opcode uint16, a *wlArgs) {
		gmu.Lock()
		defer gmu.Unlock()
		switch opcode {
		case 0: // global(name, interface, version)
			name, iface, version := a.uint(), a.str(), a.uint()
			listed[iface] = append(listed[iface], wlGlobal{name, version})
		case 1: // global_remove(name)
			if chosen && a.uint() == outputName {
				c.fail(errors.New("screen: the shared Wayland output was removed"))
			}
		}
	})
	c.send(wlDisplayID, 1, new(wlMsg).uint(registry)) // get_registry
	if err := c.roundTrip(); err != nil {
		return err
	}
	gmu.Lock()
	globals := map[string][]wlGlobal{}
	for iface, g := range listed {
		globals[iface] = append([]wlGlobal(nil), g...)
	}
	gmu.Unlock()
	first := func(iface string) (wlGlobal, bool) {
		if g := globals[iface]; len(g) > 0 {
			return g[0], true
		}
		return wlGlobal{}, false
	}
	copyMgr, okCopy := first("zwlr_screencopy_manager_v1")
	shm, okShm := first("wl_shm")
	if !okCopy || !okShm || len(globals["wl_output"]) == 0 {
		if !okCopy {
			return fmt.Errorf("%w: the Wayland compositor at %s is not supported yet: it does not offer the wlroots screen capture protocol (zwlr_screencopy_manager_v1). GNOME and KDE need the desktop portal and PipeWire, which this version does not use; sway, Hyprland and other wlroots compositors work",
				ErrNoDisplay, b.path)
		}
		return fmt.Errorf("%w: the Wayland compositor at %s has no output to share", ErrNoDisplay, b.path)
	}
	b.copyVersion = min(copyMgr.version, 3)
	b.copyMgr = c.bind(registry, copyMgr.name, "zwlr_screencopy_manager_v1", b.copyVersion, nil)
	b.shm = c.bind(registry, shm.name, "wl_shm", 1, nil)
	for _, g := range globals["wl_output"] {
		o := &wlOutput{wlGlobal: g}
		// Version 4 adds the output's name.
		o.id = c.bind(registry, g.name, "wl_output", min(g.version, 4), func(opcode uint16, a *wlArgs) {
			switch opcode {
			case 1: // mode(flags, width, height, refresh)
				flags, w, h := a.uint(), a.int(), a.int()
				if flags&1 != 0 { // current
					gmu.Lock()
					o.w, o.h = int(w), int(h)
					gmu.Unlock()
				}
			case 4: // name(name)
				label := a.str()
				gmu.Lock()
				o.label = label
				gmu.Unlock()
			}
		})
		outputs = append(outputs, o)
	}
	if seat, ok := first("wl_seat"); ok {
		b.seat = c.bind(registry, seat.name, "wl_seat", 1, nil)
	}
	if err := c.roundTrip(); err != nil {
		return err
	}
	gmu.Lock()
	best, err := pickOutput(outputs, b.want)
	if err != nil {
		gmu.Unlock()
		return err
	}
	b.output = *best
	outputName, chosen = best.name, true
	gmu.Unlock()

	b.in.mu.Lock()
	if g, ok := first("zwlr_virtual_pointer_manager_v1"); ok {
		version := min(g.version, 2)
		mgr := c.bind(registry, g.name, "zwlr_virtual_pointer_manager_v1", version, nil)
		b.in.pointer = c.newID(nil)
		if version >= 2 {
			// Tied to the output, so positions are fractions of
			// the shared output and not of the whole layout.
			c.send(mgr, 2, new(wlMsg).uint(b.seat).uint(b.output.id).uint(b.in.pointer))
		} else {
			c.send(mgr, 0, new(wlMsg).uint(b.seat).uint(b.in.pointer))
		}
	}
	if g, ok := first("zwp_virtual_keyboard_manager_v1"); ok && b.seat != 0 {
		mgr := c.bind(registry, g.name, "zwp_virtual_keyboard_manager_v1", 1, nil)
		b.in.kbd = c.newID(nil)
		c.send(mgr, 0, new(wlMsg).uint(b.seat).uint(b.in.kbd)) // create_virtual_keyboard
		if err := b.in.uploadKeymap(); err != nil {
			b.in.mu.Unlock()
			return fmt.Errorf("screen: keymap: %w", err)
		}
	}
	b.in.mu.Unlock()
	if b.seat != 0 {
		for _, iface := range []string{"zwlr_data_control_manager_v1", "ext_data_control_manager_v1"} {
			if g, ok := first(iface); ok {
				mgr := c.bind(registry, g.name, iface, 1, nil)
				b.clip = newWLClip(c, mgr, b.seat)
				break
			}
		}
	}

	// The first frame tells the size and shows that capture works.
	b.mu.Lock()
	b.running = true
	b.lastUse = time.Now()
	b.mu.Unlock()
	b.requestFrame(false)
	deadline := time.Now().Add(wlOpenTimeout)
	for {
		b.mu.Lock()
		have := b.have
		b.mu.Unlock()
		if have {
			return nil
		}
		select {
		case <-c.closed:
			return c.Err()
		case <-b.notify:
		case <-time.After(time.Until(deadline)):
			return fmt.Errorf("screen: the Wayland compositor at %s gave no picture of its output", b.path)
		}
	}
}

func (b *wayland) signal() {
	select {
	case b.notify <- struct{}{}:
	default:
	}
}

// requestFrame asks for one capture. With withDamage the compositor
// answers when the output next changes and says where; without, it
// answers at once with the whole picture.
func (b *wayland) requestFrame(withDamage bool) {
	b.startFrame(&wlFrame{b: b, withDamage: withDamage && b.copyVersion >= 2})
}

func (b *wayland) startFrame(f *wlFrame) {
	f.id = b.c.newID(nil)
	b.mu.Lock()
	b.cur = f
	b.mu.Unlock()
	b.c.setHandler(f.id, f.event)
	// capture_output(frame, overlay_cursor, output). The pointer is
	// drawn into the picture; these protocols give no other way to
	// learn its shape.
	b.c.send(b.copyMgr, 0, new(wlMsg).uint(f.id).int(1).uint(b.output.id))
}

func (f *wlFrame) event(opcode uint16, a *wlArgs) {
	f.b.mu.Lock()
	dead := f.dead
	if opcode == 2 || opcode == 3 {
		// Finished one way or the other. Marking it here keeps
		// refresh from giving up a frame that is being taken in.
		f.dead = true
	}
	f.b.mu.Unlock()
	if dead {
		return
	}
	switch opcode {
	case 0: // buffer(format, width, height, stride): a format on offer
		format, w, h, stride := a.uint(), int(a.uint()), int(a.uint()), int(a.uint())
		if !f.haveFormat && wlFormatOK(format) {
			f.format, f.w, f.h, f.stride, f.haveFormat = format, w, h, stride, true
		}
		if f.b.copyVersion < 3 {
			f.copy()
		}
	case 6: // buffer_done: all formats were listed
		f.copy()
	case 1: // flags(flags)
		f.yInvert = a.uint()&1 != 0
	case 4: // damage(x, y, width, height)
		f.damage = append(f.damage, rfb.Rect{X: int(a.uint()), Y: int(a.uint()), W: int(a.uint()), H: int(a.uint())})
	case 2: // ready
		f.b.frameReady(f)
	case 3: // failed
		f.b.frameFailed(f)
	}
}

// copy hands the compositor a buffer to fill.
func (f *wlFrame) copy() {
	if f.copied {
		return
	}
	f.copied = true
	b := f.b
	if !f.haveFormat {
		b.c.fail(errors.New("screen: the Wayland compositor offers no 32-bit RGB shared-memory picture"))
		return
	}
	if err := b.ensureBuffer(f); err != nil {
		b.c.fail(fmt.Errorf("screen: capture buffer: %w", err))
		return
	}
	if f.withDamage {
		b.c.send(f.id, 2, new(wlMsg).uint(b.buf.id)) // copy_with_damage
	} else {
		b.c.send(f.id, 0, new(wlMsg).uint(b.buf.id)) // copy
	}
}

// ensureBuffer makes buf fit the frame. It runs on the read
// goroutine.
func (b *wayland) ensureBuffer(f *wlFrame) error {
	if b.buf.data != nil && b.buf.w == f.w && b.buf.h == f.h && b.buf.stride == f.stride && b.buf.format == f.format {
		return nil
	}
	if f.w <= 0 || f.h <= 0 || f.w > wlMaxSide || f.h > wlMaxSide || f.stride < f.w*4 || f.stride > wlMaxSide*8 {
		return fmt.Errorf("unusable size %dx%d, stride %d", f.w, f.h, f.stride)
	}
	b.dropBuffer()
	size := f.stride * f.h
	fd, err := unix.MemfdCreate("bamboo-screen", unix.MFD_CLOEXEC)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()
	if err := unix.Ftruncate(fd, int64(size)); err != nil {
		return err
	}
	data, err := unix.Mmap(fd, 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		return err
	}
	c := b.c
	pool, id := c.newID(nil), c.newID(nil)
	c.send(b.shm, 0, new(wlMsg).uint(pool).fd(fd).int(int32(size))) //nolint:gosec // G115: bounded above
	// create_buffer(id, offset, width, height, stride, format)
	c.send(pool, 0, new(wlMsg).uint(id).int(0).int(int32(f.w)).int(int32(f.h)).int(int32(f.stride)).uint(f.format)) //nolint:gosec // G115: bounded above
	c.send(pool, 1, nil)                                                                                            // destroy; the buffer keeps the memory
	b.buf = wlBuffer{id: id, data: data, w: f.w, h: f.h, stride: f.stride, format: f.format}
	return nil
}

func (b *wayland) dropBuffer() {
	if b.buf.data == nil {
		return
	}
	if b.c.Err() == nil {
		b.c.send(b.buf.id, 0, nil) // wl_buffer.destroy
	}
	_ = unix.Munmap(b.buf.data)
	b.buf = wlBuffer{}
}

// frameReady takes a finished capture into the picture.
func (b *wayland) frameReady(f *wlFrame) {
	b.c.send(f.id, 1, nil) // destroy
	buf := &b.buf
	full := rfb.Rect{W: buf.w, H: buf.h}

	b.mu.Lock()
	if buf.w != b.w || buf.h != b.h || b.front == nil {
		if b.front != nil {
			b.pendResize = true
		}
		b.w, b.h = buf.w, buf.h
		b.front = make([]byte, buf.w*buf.h*4)
		b.have = false
	}
	rects := f.damage
	settled := false
	switch {
	case !b.have:
		rects = []rfb.Rect{full}
	case f.diff || !f.withDamage || (len(rects) == 1 && rects[0] == full):
		// A whole frame. That includes damage said to cover the
		// screen: wlroots reports that for the first change after
		// every capture made without damage, whatever changed.
		rects = b.diffBands(f.yInvert)
		settled = f.diff && len(rects) == 0
	}
	for _, r := range rects {
		r = r.Intersect(full)
		if r.Empty() {
			continue
		}
		for y := r.Y; y < r.Y+r.H; y++ {
			sy := y
			if f.yInvert {
				sy = buf.h - 1 - y
			}
			wlConvertRow(b.front[(y*b.w+r.X)*4:], buf.data[sy*buf.stride+r.X*4:], r.W, buf.format)
		}
		b.pend = append(b.pend, r)
	}
	if len(b.pend) > wlMaxDamage {
		b.pend = []rfb.Rect{bounding(b.pend)}
	}
	b.have = true
	b.lastFrame = time.Now()
	more := time.Since(b.lastUse) < wlIdleAfter
	if !more {
		// Nobody is looking. The next Poll or Grab starts again
		// from a whole frame.
		b.running = false
		b.have = false
		b.pend = nil
	}
	b.mu.Unlock()

	b.signal()
	if !more {
		return
	}
	next := &wlFrame{b: b, withDamage: b.copyVersion >= 2}
	b.startFrame(next)
	if next.withDamage && !settled {
		time.AfterFunc(wlSettle, func() { b.refresh(next) })
	}
}

// diffBands compares the buffer with the picture and returns the
// bands of rows that differ. Callers hold mu and are on the read
// goroutine.
func (b *wayland) diffBands(yInvert bool) []rfb.Rect {
	buf := &b.buf
	row := make([]byte, b.w*4)
	var out []rfb.Rect
	for y0 := 0; y0 < b.h; y0 += wlDiffBand {
		y1 := min(y0+wlDiffBand, b.h)
		changed := false
		for y := y0; y < y1 && !changed; y++ {
			sy := y
			if yInvert {
				sy = buf.h - 1 - y
			}
			wlConvertRow(row, buf.data[sy*buf.stride:], b.w, buf.format)
			changed = !bytes.Equal(row, b.front[y*b.w*4:(y+1)*b.w*4])
		}
		if !changed {
			continue
		}
		if n := len(out); n > 0 && out[n-1].Y+out[n-1].H == y0 {
			out[n-1].H += y1 - y0
		} else {
			out = append(out, rfb.Rect{Y: y0, W: b.w, H: y1 - y0})
		}
	}
	return out
}

// refresh replaces the capture that waits for damage with one that
// fetches the output now and compares it with the picture. With only
// set, it does so only if that capture is still the one waiting.
func (b *wayland) refresh(only *wlFrame) {
	b.mu.Lock()
	f := b.cur
	if f == nil || !f.withDamage || f.dead || (only != nil && f != only) || b.c.Err() != nil {
		b.mu.Unlock()
		return
	}
	f.dead = true
	b.lastFrame = time.Now()
	b.mu.Unlock()
	b.c.send(f.id, 1, nil) // destroy
	b.startFrame(&wlFrame{b: b, diff: true})
}

// frameFailed handles a capture the compositor could not make, which
// happens while the output is switched off or changing mode.
func (b *wayland) frameFailed(f *wlFrame) {
	b.c.send(f.id, 1, nil) // destroy
	b.mu.Lock()
	more := time.Since(b.lastUse) < wlIdleAfter
	if !more {
		b.running = false
	}
	b.have = false
	b.mu.Unlock()
	if more {
		time.AfterFunc(wlRetryAfter, func() {
			if b.c.Err() == nil {
				b.requestFrame(false)
			}
		})
	}
}

// used notes that the host wants the picture and restarts a capture
// that stopped for lack of interest. Callers hold mu.
func (b *wayland) used() {
	b.lastUse = time.Now()
	if !b.running && b.c.Err() == nil {
		b.running = true
		// Sent from another goroutine so that mu is never held
		// during a write to the compositor.
		go b.requestFrame(false)
	}
}

// Size implements Backend.
func (b *wayland) Size() (int, int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.w, b.h
}

// Notify implements Backend.
func (b *wayland) Notify() <-chan struct{} { return b.notify }

// Poll implements Backend.
func (b *wayland) Poll() Changes {
	b.mu.Lock()
	defer b.mu.Unlock()
	ch := Changes{Damage: b.pend, Resized: b.pendResize}
	b.pend, b.pendResize = nil, false
	if b.c.Err() != nil {
		// Make the host call Grab, which reports the lost
		// connection.
		ch.Damage = []rfb.Rect{{W: b.w, H: b.h}}
		return ch
	}
	b.used()
	return ch
}

// Grab implements Backend.
func (b *wayland) Grab(r rfb.Rect) ([]byte, int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.c.Err(); err != nil {
		return nil, 0, fmt.Errorf("screen: Wayland connection lost: %w", err)
	}
	b.used()
	if !b.have || r.X < 0 || r.Y < 0 || r.X+r.W > b.w || r.Y+r.H > b.h || r.Empty() {
		return nil, 0, ErrRetry
	}
	if r.W == b.w && r.H == b.h && time.Since(b.lastFrame) > wlStaleAfter {
		// The host is checking the whole screen; check that the
		// picture is still true. What differs is reported as
		// damage by the next Poll.
		b.lastFrame = time.Now()
		go b.refresh(nil)
	}
	size := r.W * r.H * 4
	if cap(b.grab) < size {
		b.grab = make([]byte, size)
	}
	out := b.grab[:size]
	for y := 0; y < r.H; y++ {
		o := ((r.Y+y)*b.w + r.X) * 4
		copy(out[y*r.W*4:(y+1)*r.W*4], b.front[o:])
	}
	return out, r.W * 4, nil
}

// Cursor implements Backend. The pointer is part of the captured
// picture, so there is no separate image.
func (b *wayland) Cursor() *rfb.Cursor { return nil }

// PointerPos implements Backend. A Wayland client cannot ask where
// the pointer is; this is where a viewer last put it.
func (b *wayland) PointerPos() (int, int, bool) {
	b.in.mu.Lock()
	defer b.in.mu.Unlock()
	return b.in.x, b.in.y, b.in.moved
}

// Key implements Backend.
func (b *wayland) Key(down bool, keysym uint32) { b.in.key(down, keysym) }

// Pointer implements Backend.
func (b *wayland) Pointer(x, y int, buttons uint8) {
	w, h := b.Size()
	x, y = max(0, min(x, w-1)), max(0, min(y, h-1))
	b.in.pointerTo(x, y, w, h, buttons)
}

// SetClipboard implements Backend.
func (b *wayland) SetClipboard(text string) {
	if b.clip != nil {
		b.clip.set(text)
	}
}

// Clipboard implements Backend.
func (b *wayland) Clipboard() <-chan string {
	if b.clip == nil {
		return nil
	}
	return b.clip.ch
}

// Owner implements SessionOwner: the user the compositor's socket
// belongs to.
func (b *wayland) Owner() (uid, gid int, ok bool) {
	var st unix.Stat_t
	if unix.Stat(b.path, &st) != nil {
		return 0, 0, false
	}
	return int(st.Uid), int(st.Gid), true
}

// Close implements Backend.
func (b *wayland) Close() error {
	if b.c.Err() == nil {
		b.in.release()
		// Let the releases reach the compositor before the socket
		// closes.
		select {
		case <-b.c.sync():
		case <-b.c.closed:
		case <-time.After(time.Second):
		}
	}
	b.c.fail(errors.New("closed"))
	return nil
}

// Gone is closed when the connection to the compositor is lost.
func (b *wayland) Gone() <-chan struct{} { return b.c.closed }

// pickOutput chooses the output to share. Without a wish it is the
// largest, the first one among equals. A wish is the output's number
// in the compositor's order, counting from 1, its name, or "primary",
// which Wayland does not have and is taken as the first.
func pickOutput(outputs []*wlOutput, want string) (*wlOutput, error) {
	if want == "" {
		best := outputs[0]
		for _, o := range outputs[1:] {
			if o.w*o.h > best.w*best.h {
				best = o
			}
		}
		return best, nil
	}
	n, _ := strconv.Atoi(want)
	names := make([]string, len(outputs))
	for i, o := range outputs {
		if i+1 == n || (o.label != "" && o.label == want) || (want == "primary" && i == 0) {
			return o, nil
		}
		names[i] = strconv.Itoa(i + 1)
		if o.label != "" {
			names[i] += " (" + o.label + ")"
		}
	}
	return nil, fmt.Errorf("screen: no monitor %q; this desktop has: %s", want, strings.Join(names, ", "))
}

// PickMonitor implements MonitorPicker. Each output of a compositor is
// captured on its own, so one monitor is shared by capturing only
// that output, on a connection of its own.
func (b *wayland) PickMonitor(which string) (Backend, error) {
	return openWaylandSocket(b.path, which)
}
