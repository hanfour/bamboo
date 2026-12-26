// SPDX-License-Identifier: Apache-2.0

//go:build linux

package screen

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hanfour/bamboo/clients/core/rfb"
	"github.com/jezek/xgb"
	"github.com/jezek/xgb/damage"
	"github.com/jezek/xgb/randr"
	"github.com/jezek/xgb/shm"
	"github.com/jezek/xgb/xfixes"
	"github.com/jezek/xgb/xproto"
	"github.com/jezek/xgb/xtest"
	"golang.org/x/sys/unix"
)

const (
	// Without the DAMAGE extension the screen is compared this often.
	pollWithoutDamage = 50 * time.Millisecond
	// A property larger than this would need the incremental
	// transfer protocol; such clipboard contents are not shared.
	maxX11Clipboard = 200 << 10
	maxSpareKeys    = 8
)

type x11 struct {
	conn *xgb.Conn
	// xauth is the cookie file the display was opened with.
	xauth string
	root  xproto.Window

	// mu guards the pending flags and the size.
	mu         sync.Mutex
	w, h       int
	pendDamage bool
	pendResize bool
	pendCursor bool
	notify     chan struct{}

	hasDamage bool
	dmg       damage.Damage
	region    xfixes.Region
	hasFixes  bool
	hasTest   bool

	// The capture state is used by the capture goroutine only.
	seg     shm.Seg
	segData []byte
	segSize int
	useSHM  bool

	// imu guards the input state.
	imu      sync.Mutex
	km       keymap
	shifts   map[uint32]bool // Shift keysyms the viewers hold
	held     map[uint32]int  // keysym -> keycode that was pressed for it
	spare    []int
	dyn      map[uint32]int
	dynOrder []uint32
	buttons  uint8

	// cmu guards the clipboard state.
	cmu      sync.Mutex
	clipWin  xproto.Window
	clipText string
	clipCh   chan string
	atoms    map[string]xproto.Atom

	closed chan struct{}
	once   sync.Once
}

// OpenDisplay opens a display for sharing. An empty display means
// "find the local desktop": an X server, or a Wayland compositor
// built on wlroots. A name such as ":0" is an X11 display, with
// xauthority as its cookie file, which may be empty. "wayland" is
// the first Wayland compositor found, and "wayland:NAME" the one
// whose socket has that name or path.
func OpenDisplay(display, xauthority string) (Backend, error) {
	if display == "wayland" {
		return openWayland("")
	}
	if target, ok := strings.CutPrefix(display, "wayland:"); ok {
		return openWayland(target)
	}
	if display != "" {
		return openX11(display, xauthority)
	}

	// Started from inside a Wayland session, that session is the
	// one meant. Its X server shows only the X11 applications.
	inWayland := os.Getenv("WAYLAND_DISPLAY") != ""
	var wlErr error
	tryWayland := func() Backend {
		b, err := openWayland("")
		if err != nil {
			wlErr = err
			return nil
		}
		return b
	}
	if inWayland {
		if b := tryWayland(); b != nil {
			return b, nil
		}
	}
	var x11Err error
	for _, d := range findDisplays(!inWayland) {
		b, err := openX11(d.display, d.xauthority)
		if err != nil {
			x11Err = err
			continue
		}
		if isXwayland(b) {
			_ = b.Close()
			continue
		}
		return b, nil
	}
	if !inWayland {
		if b := tryWayland(); b != nil {
			return b, nil
		}
	}
	switch {
	case !errors.Is(wlErr, errNoWayland) && x11Err != nil:
		return nil, fmt.Errorf("%w (X11: %v)", wlErr, x11Err)
	case !errors.Is(wlErr, errNoWayland):
		// A compositor is there and cannot be shared; say why.
		return nil, wlErr
	case x11Err != nil:
		return nil, fmt.Errorf("%w: %v", ErrNoDisplay, x11Err)
	}
	return nil, fmt.Errorf("%w: no X server or Wayland compositor is running", ErrNoDisplay)
}

// isXwayland reports whether b is the X server a Wayland compositor
// runs for its X11 applications. Such a server shows only those
// applications, on an otherwise black screen. The processes of the
// session usually give it away through their environment; asking the
// server also covers a session whose processes cannot be read.
func isXwayland(b Backend) bool {
	x, ok := b.(*x11)
	if !ok {
		return false
	}
	const name = "XWAYLAND"
	reply, err := xproto.QueryExtension(x.conn, uint16(len(name)), name).Reply()
	return err == nil && reply.Present
}

var quietXGB sync.Once

func openX11(display, xauthority string) (Backend, error) {
	// The library prints connection chatter on its own logger.
	quietXGB.Do(func() { xgb.Logger.SetOutput(io.Discard) })
	if xauthority != "" {
		// xgb reads the cookie file named by the environment.
		if err := os.Setenv("XAUTHORITY", xauthority); err != nil {
			return nil, err
		}
	}
	conn, err := xgb.NewConnDisplay(display)
	if err != nil {
		return nil, fmt.Errorf("screen: open display %s: %w", display, err)
	}
	b := &x11{
		conn:   conn,
		notify: make(chan struct{}, 1),
		shifts: map[uint32]bool{},
		held:   map[uint32]int{},
		dyn:    map[uint32]int{},
		clipCh: make(chan string, 4),
		atoms:  map[string]xproto.Atom{},
		closed: make(chan struct{}),
	}
	b.xauth = xauthority
	if err := b.init(display); err != nil {
		conn.Close()
		return nil, err
	}
	go b.events()
	if !b.hasDamage {
		go b.pollTicker()
	}
	return b, nil
}

func (b *x11) init(display string) error {
	setup := xproto.Setup(b.conn)
	scr := setup.DefaultScreen(b.conn)
	b.root = scr.Root
	b.w, b.h = int(scr.WidthInPixels), int(scr.HeightInPixels)

	bpp := 0
	for _, f := range setup.PixmapFormats {
		if f.Depth == scr.RootDepth {
			bpp = int(f.BitsPerPixel)
		}
	}
	var red uint32
	for _, d := range scr.AllowedDepths {
		for _, v := range d.Visuals {
			if v.VisualId == scr.RootVisual {
				red = v.RedMask
			}
		}
	}
	if bpp != 32 || setup.ImageByteOrder != xproto.ImageOrderLSBFirst || red != 0xff0000 {
		return fmt.Errorf("screen: display %s is not a 24-bit little-endian true-colour display (depth %d, %d bits per pixel)",
			display, scr.RootDepth, bpp)
	}

	if initExt(b.conn, "XFIXES", xfixes.Init) == nil {
		if _, err := xfixes.QueryVersion(b.conn, 5, 0).Reply(); err == nil {
			b.hasFixes = true
			xfixes.SelectCursorInput(b.conn, b.root, xfixes.CursorNotifyMaskDisplayCursor)
		}
	}
	if b.hasFixes && initExt(b.conn, "DAMAGE", damage.Init) == nil {
		if _, err := damage.QueryVersion(b.conn, 1, 1).Reply(); err == nil {
			dmg, err1 := damage.NewDamageId(b.conn)
			region, err2 := xfixes.NewRegionId(b.conn)
			if err1 == nil && err2 == nil &&
				damage.CreateChecked(b.conn, dmg, xproto.Drawable(b.root), damage.ReportLevelNonEmpty).Check() == nil &&
				xfixes.CreateRegionChecked(b.conn, region, nil).Check() == nil {
				b.dmg, b.region, b.hasDamage = dmg, region, true
			}
		}
	}
	if initExt(b.conn, "XTEST", xtest.Init) == nil {
		b.hasTest = true
	}
	if initExt(b.conn, "RANDR", randr.Init) == nil {
		randr.SelectInput(b.conn, b.root, randr.NotifyMaskScreenChange)
	}
	xproto.ChangeWindowAttributes(b.conn, b.root, xproto.CwEventMask, []uint32{xproto.EventMaskStructureNotify})

	if initExt(b.conn, "MIT-SHM", shm.Init) == nil {
		if _, err := shm.QueryVersion(b.conn).Reply(); err == nil {
			b.useSHM = true
		}
	}
	b.loadKeymap()
	b.initClipboard()
	b.pendDamage, b.pendCursor = true, true
	return nil
}

func (b *x11) signal() {
	select {
	case b.notify <- struct{}{}:
	default:
	}
}

func (b *x11) pollTicker() {
	t := time.NewTicker(pollWithoutDamage)
	defer t.Stop()
	for {
		select {
		case <-b.closed:
			return
		case <-t.C:
			b.mu.Lock()
			b.pendDamage = true
			b.mu.Unlock()
			b.signal()
		}
	}
}

func (b *x11) events() {
	for {
		ev, err := b.conn.WaitForEvent()
		if ev == nil && err == nil {
			// The connection is gone.
			b.once.Do(func() { close(b.closed) })
			return
		}
		switch e := ev.(type) {
		case damage.NotifyEvent:
			b.mu.Lock()
			b.pendDamage = true
			b.mu.Unlock()
			b.signal()
		case xfixes.CursorNotifyEvent:
			b.mu.Lock()
			b.pendCursor = true
			b.mu.Unlock()
			b.signal()
		case randr.ScreenChangeNotifyEvent:
			b.sizeChanged()
		case xproto.ConfigureNotifyEvent:
			if e.Window == b.root {
				b.sizeChanged()
			}
		case xproto.MappingNotifyEvent:
			if e.Request != xproto.MappingPointer {
				b.loadKeymap()
			}
		case xfixes.SelectionNotifyEvent:
			b.selectionOwnerChanged(e)
		case xproto.SelectionNotifyEvent:
			b.selectionArrived(e)
		case xproto.SelectionRequestEvent:
			b.selectionRequested(e)
		case xproto.SelectionClearEvent:
			// Another client took the clipboard; nothing to keep.
		}
	}
}

func (b *x11) sizeChanged() {
	geo, err := xproto.GetGeometry(b.conn, xproto.Drawable(b.root)).Reply()
	if err != nil {
		return
	}
	b.mu.Lock()
	if int(geo.Width) != b.w || int(geo.Height) != b.h {
		b.w, b.h = int(geo.Width), int(geo.Height)
		b.pendResize = true
	}
	b.mu.Unlock()
	b.signal()
}

// Size implements Backend.
func (b *x11) Size() (int, int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.w, b.h
}

// Notify implements Backend.
func (b *x11) Notify() <-chan struct{} { return b.notify }

// Poll implements Backend.
func (b *x11) Poll() Changes {
	b.mu.Lock()
	dmg, resized, cursor := b.pendDamage, b.pendResize, b.pendCursor
	b.pendDamage, b.pendResize, b.pendCursor = false, false, false
	w, h := b.w, b.h
	b.mu.Unlock()

	ch := Changes{Resized: resized, Cursor: cursor}
	if !dmg {
		return ch
	}
	full := rfb.Rect{W: w, H: h}
	if !b.hasDamage {
		ch.Damage = []rfb.Rect{full}
		return ch
	}
	// Move the accumulated damage into our region and read it. Damage
	// that arrives after this is reported by a new event, so the
	// capture that follows cannot miss it.
	damage.Subtract(b.conn, b.dmg, 0, b.region)
	reply, err := xfixes.FetchRegion(b.conn, b.region).Reply()
	if err != nil {
		ch.Damage = []rfb.Rect{full}
		return ch
	}
	for _, r := range reply.Rectangles {
		ch.Damage = append(ch.Damage, rfb.Rect{X: int(r.X), Y: int(r.Y), W: int(r.Width), H: int(r.Height)})
	}
	return ch
}

// attachSegment makes a shared-memory segment of at least size bytes
// that the X server writes captures into.
func (b *x11) attachSegment(size int) error {
	if b.segData != nil && b.segSize >= size {
		return nil
	}
	b.dropSegment()
	id, err := unix.SysvShmGet(unix.IPC_PRIVATE, size, unix.IPC_CREAT|0o600)
	if err != nil {
		return err
	}
	// Mark it for removal now: it lives until both sides detach, and
	// cannot leak if this process dies.
	defer func() { _, _ = unix.SysvShmCtl(id, unix.IPC_RMID, nil) }()
	data, err := unix.SysvShmAttach(id, 0, 0)
	if err != nil {
		return err
	}
	seg, err := shm.NewSegId(b.conn)
	if err != nil {
		_ = unix.SysvShmDetach(data)
		return err
	}
	if err := shm.AttachChecked(b.conn, seg, uint32(id), false).Check(); err != nil {
		// The X server runs as another user and may not open a
		// segment that is private to us. Hand ownership to that user
		// rather than opening the segment to everyone.
		if uid, ok := b.serverUID(); ok {
			var ds unix.SysvShmDesc
			if _, e := unix.SysvShmCtl(id, unix.IPC_STAT, &ds); e == nil {
				ds.Perm.Uid = uid
				if _, e := unix.SysvShmCtl(id, unix.IPC_SET, &ds); e == nil {
					err = shm.AttachChecked(b.conn, seg, uint32(id), false).Check()
				}
			}
		}
		if err != nil {
			_ = unix.SysvShmDetach(data)
			return err
		}
	}
	b.seg, b.segData, b.segSize = seg, data, size
	return nil
}

// Owner implements SessionOwner: the user of the desktop session,
// taken from the owner of its cookie file, else of the X server.
func (b *x11) Owner() (uid, gid int, ok bool) {
	var st unix.Stat_t
	if b.xauth != "" && unix.Stat(b.xauth, &st) == nil && st.Uid != 0 {
		return int(st.Uid), int(st.Gid), true
	}
	matches, _ := filepath.Glob("/tmp/.X11-unix/X*")
	for _, m := range matches {
		if unix.Stat(m, &st) == nil && st.Uid != 0 {
			return int(st.Uid), int(st.Gid), true
		}
	}
	return 0, 0, false
}

// serverUID returns the user the X server runs as, read from the
// owner of its socket.
func (b *x11) serverUID() (uint32, bool) {
	matches, _ := filepath.Glob("/tmp/.X11-unix/X*")
	for _, m := range matches {
		var st unix.Stat_t
		if unix.Stat(m, &st) == nil && st.Uid != uint32(os.Geteuid()) {
			return st.Uid, true
		}
	}
	return 0, false
}

func (b *x11) dropSegment() {
	if b.segData == nil {
		return
	}
	shm.Detach(b.conn, b.seg)
	_ = unix.SysvShmDetach(b.segData)
	b.segData, b.segSize = nil, 0
}

// Grab implements Backend.
func (b *x11) Grab(r rfb.Rect) ([]byte, int, error) {
	w, h := b.Size()
	if r.X < 0 || r.Y < 0 || r.X+r.W > w || r.Y+r.H > h || r.Empty() {
		return nil, 0, ErrRetry
	}
	size := r.W * r.H * 4
	if b.useSHM {
		if err := b.attachSegment(size); err != nil {
			// Shared memory does not work with this server; fall
			// back to sending pixels over the socket.
			b.useSHM = false
		}
	}
	if b.useSHM {
		_, err := shm.GetImage(b.conn, xproto.Drawable(b.root), int16(r.X), int16(r.Y), uint16(r.W), uint16(r.H),
			0xffffffff, xproto.ImageFormatZPixmap, b.seg, 0).Reply()
		if err != nil {
			return nil, 0, b.grabFailed(err)
		}
		return b.segData[:size], r.W * 4, nil
	}
	reply, err := xproto.GetImage(b.conn, xproto.ImageFormatZPixmap, xproto.Drawable(b.root),
		int16(r.X), int16(r.Y), uint16(r.W), uint16(r.H), 0xffffffff).Reply()
	if err != nil {
		return nil, 0, b.grabFailed(err)
	}
	if len(reply.Data) < size {
		return nil, 0, ErrRetry
	}
	return reply.Data[:size], r.W * 4, nil
}

// grabFailed sorts a capture error. A capture that raced with a
// resize is retried; a dead connection ends the host.
func (b *x11) grabFailed(err error) error {
	select {
	case <-b.closed:
		return fmt.Errorf("screen: display connection lost: %w", err)
	default:
	}
	b.sizeChanged()
	return ErrRetry
}

// Cursor implements Backend.
func (b *x11) Cursor() *rfb.Cursor {
	if !b.hasFixes {
		return nil
	}
	img, err := xfixes.GetCursorImage(b.conn).Reply()
	if err != nil || img.Width == 0 || img.Height == 0 {
		return nil
	}
	n := int(img.Width) * int(img.Height)
	if len(img.CursorImage) < n {
		return nil
	}
	c := &rfb.Cursor{W: int(img.Width), H: int(img.Height), HotX: int(img.Xhot), HotY: int(img.Yhot), Pix: make([]byte, n*4)}
	for i := 0; i < n; i++ {
		// The server sends premultiplied ARGB.
		p := img.CursorImage[i]
		a := p >> 24
		r, g, bl := p>>16&0xff, p>>8&0xff, p&0xff
		if a > 0 && a < 255 {
			r, g, bl = min(255, r*255/a), min(255, g*255/a), min(255, bl*255/a)
		}
		c.Pix[i*4], c.Pix[i*4+1], c.Pix[i*4+2], c.Pix[i*4+3] = byte(bl), byte(g), byte(r), byte(a)
	}
	return c
}

// PointerPos implements Backend.
func (b *x11) PointerPos() (int, int, bool) {
	p, err := xproto.QueryPointer(b.conn, b.root).Reply()
	if err != nil {
		return 0, 0, false
	}
	return int(p.RootX), int(p.RootY), true
}

func (b *x11) loadKeymap() {
	setup := xproto.Setup(b.conn)
	minKC, maxKC := int(setup.MinKeycode), int(setup.MaxKeycode)
	reply, err := xproto.GetKeyboardMapping(b.conn, xproto.Keycode(minKC), byte(maxKC-minKC+1)).Reply()
	if err != nil {
		return
	}
	syms := make([]uint32, len(reply.Keysyms))
	for i, s := range reply.Keysyms {
		syms[i] = uint32(s)
	}
	b.imu.Lock()
	b.km = keymap{min: minKC, per: int(reply.KeysymsPerKeycode), syms: syms}
	if b.spare == nil {
		b.spare = b.km.spare(maxSpareKeys)
	}
	b.imu.Unlock()
}

func (b *x11) fake(kind byte, detail byte, x, y int) {
	xtest.FakeInput(b.conn, kind, detail, 0, b.root, int16(x), int16(y), 0)
}

// bind makes a spare keycode produce keysym, for symbols the layout
// lacks. The least recently bound keycode that is not held is reused.
// Callers hold imu.
func (b *x11) bind(keysym uint32) (int, bool) {
	if code, ok := b.dyn[keysym]; ok {
		return code, true
	}
	if len(b.spare) == 0 {
		return 0, false
	}
	var code int
	if len(b.dynOrder) < len(b.spare) {
		code = b.spare[len(b.dynOrder)]
	} else {
		picked := -1
		for i, old := range b.dynOrder {
			if _, down := b.held[old]; !down {
				picked = i
				break
			}
		}
		if picked < 0 {
			return 0, false
		}
		old := b.dynOrder[picked]
		code = b.dyn[old]
		delete(b.dyn, old)
		b.dynOrder = append(b.dynOrder[:picked], b.dynOrder[picked+1:]...)
	}
	syms := make([]xproto.Keysym, b.km.per)
	syms[0] = xproto.Keysym(keysym)
	if b.km.per > 1 {
		syms[1] = xproto.Keysym(keysym)
	}
	if err := xproto.ChangeKeyboardMappingChecked(b.conn, 1, xproto.Keycode(code), byte(b.km.per), syms).Check(); err != nil {
		return 0, false
	}
	b.dyn[keysym] = code
	b.dynOrder = append(b.dynOrder, keysym)
	return code, true
}

// Key implements Backend.
func (b *x11) Key(down bool, keysym uint32) {
	if !b.hasTest {
		return
	}
	b.imu.Lock()
	defer b.imu.Unlock()
	if !down {
		if code, ok := b.held[keysym]; ok {
			delete(b.held, keysym)
			b.fake(xproto.KeyRelease, byte(code), 0, 0)
		}
		if keysym == ksShiftL || keysym == ksShiftR {
			delete(b.shifts, keysym)
		}
		return
	}
	if code, ok := b.held[keysym]; ok {
		// Auto-repeat from the viewer. A fresh press also restarts
		// the server's own repeat timer, so the two do not add up.
		b.fake(xproto.KeyRelease, byte(code), 0, 0)
		b.fake(xproto.KeyPress, byte(code), 0, 0)
		return
	}
	if code, ok := b.dyn[keysym]; ok {
		b.held[keysym] = code
		b.fake(xproto.KeyPress, byte(code), 0, 0)
		return
	}
	hit, ok := b.km.find(keysym)
	if !ok {
		code, bound := b.bind(keysym)
		if !bound {
			return
		}
		b.held[keysym] = code
		b.fake(xproto.KeyPress, byte(code), 0, 0)
		return
	}
	if keysym == ksShiftL || keysym == ksShiftR {
		b.shifts[keysym] = true
	}

	// The viewer sends the symbol it wants. Make the modifier state
	// agree with where that symbol sits on this keyboard, press the
	// key, and put the modifiers back.
	var undo []func()
	wantShift := hit.level&1 == 1
	if hit.shiftMatters && wantShift != (len(b.shifts) > 0) {
		if wantShift {
			if sh, ok := b.km.find(ksShiftL); ok {
				b.fake(xproto.KeyPress, byte(sh.code), 0, 0)
				undo = append(undo, func() { b.fake(xproto.KeyRelease, byte(sh.code), 0, 0) })
			}
		} else {
			for ks := range b.shifts {
				if code, ok := b.held[ks]; ok {
					b.fake(xproto.KeyRelease, byte(code), 0, 0)
					undo = append(undo, func() { b.fake(xproto.KeyPress, byte(code), 0, 0) })
				}
			}
		}
	}
	if hit.level >= 2 {
		l3, ok := b.km.find(ksLevel3Shift)
		if !ok {
			l3, ok = b.km.find(ksModeSwitch)
		}
		if ok {
			b.fake(xproto.KeyPress, byte(l3.code), 0, 0)
			undo = append(undo, func() { b.fake(xproto.KeyRelease, byte(l3.code), 0, 0) })
		}
	}
	b.held[keysym] = hit.code
	b.fake(xproto.KeyPress, byte(hit.code), 0, 0)
	if len(undo) > 0 {
		// The symbol is fixed at press time, so the key can go up at
		// once and the borrowed modifiers with it. The viewer's
		// release then finds nothing held, which is fine.
		b.fake(xproto.KeyRelease, byte(hit.code), 0, 0)
		delete(b.held, keysym)
		for i := len(undo) - 1; i >= 0; i-- {
			undo[i]()
		}
	}
}

// Pointer implements Backend.
func (b *x11) Pointer(x, y int, buttons uint8) {
	if !b.hasTest {
		return
	}
	w, h := b.Size()
	x, y = max(0, min(x, w-1)), max(0, min(y, h-1))
	b.imu.Lock()
	defer b.imu.Unlock()
	b.fake(xproto.MotionNotify, 0, x, y)
	changed := buttons ^ b.buttons
	for bit := 0; bit < 8; bit++ {
		if changed&(1<<bit) == 0 {
			continue
		}
		kind := byte(xproto.ButtonRelease)
		if buttons&(1<<bit) != 0 {
			kind = xproto.ButtonPress
		}
		b.fake(kind, buttonForBit(bit), 0, 0)
	}
	b.buttons = buttons
}

func (b *x11) atom(name string) xproto.Atom {
	b.cmu.Lock()
	a, ok := b.atoms[name]
	b.cmu.Unlock()
	if ok {
		return a
	}
	reply, err := xproto.InternAtom(b.conn, false, uint16(len(name)), name).Reply()
	if err != nil {
		return 0
	}
	b.cmu.Lock()
	b.atoms[name] = reply.Atom
	b.cmu.Unlock()
	return reply.Atom
}

func (b *x11) initClipboard() {
	win, err := xproto.NewWindowId(b.conn)
	if err != nil {
		return
	}
	// An unmapped 1x1 window owns the selection and receives the
	// replies.
	if err := xproto.CreateWindowChecked(b.conn, 0, win, b.root, -1, -1, 1, 1, 0,
		xproto.WindowClassInputOnly, 0, 0, nil).Check(); err != nil {
		return
	}
	b.clipWin = win
	if b.hasFixes {
		xfixes.SelectSelectionInput(b.conn, win, b.atom("CLIPBOARD"), xfixes.SelectionEventMaskSetSelectionOwner)
	}
}

// SetClipboard implements Backend.
func (b *x11) SetClipboard(text string) {
	if b.clipWin == 0 || len(text) > maxX11Clipboard {
		return
	}
	b.cmu.Lock()
	b.clipText = text
	b.cmu.Unlock()
	xproto.SetSelectionOwner(b.conn, b.clipWin, b.atom("CLIPBOARD"), xproto.TimeCurrentTime)
}

// Clipboard implements Backend.
func (b *x11) Clipboard() <-chan string { return b.clipCh }

func (b *x11) selectionOwnerChanged(e xfixes.SelectionNotifyEvent) {
	if e.Owner == b.clipWin || e.Owner == 0 || b.clipWin == 0 {
		return
	}
	xproto.ConvertSelection(b.conn, b.clipWin, e.Selection, b.atom("UTF8_STRING"), b.atom("BAMBOO_CLIP"), e.SelectionTimestamp)
}

func (b *x11) selectionArrived(e xproto.SelectionNotifyEvent) {
	if e.Property == 0 || e.Requestor != b.clipWin {
		return
	}
	reply, err := xproto.GetProperty(b.conn, true, b.clipWin, e.Property, xproto.GetPropertyTypeAny, 0, maxX11Clipboard/4+1).Reply()
	if err != nil || reply.Format != 8 || reply.BytesAfter != 0 || reply.Type == b.atom("INCR") {
		return
	}
	text := string(reply.Value)
	select {
	case b.clipCh <- text:
	default:
	}
}

func (b *x11) selectionRequested(e xproto.SelectionRequestEvent) {
	b.cmu.Lock()
	text := b.clipText
	b.cmu.Unlock()
	prop := e.Property
	if prop == 0 {
		prop = e.Target
	}
	targets, utf8, str := b.atom("TARGETS"), b.atom("UTF8_STRING"), b.atom("STRING")
	plain := b.atom("text/plain;charset=utf-8")
	switch e.Target {
	case targets:
		data := make([]byte, 0, 16)
		for _, a := range []xproto.Atom{targets, utf8, plain, str} {
			data = append(data, byte(a), byte(a>>8), byte(a>>16), byte(a>>24))
		}
		xproto.ChangeProperty(b.conn, xproto.PropModeReplace, e.Requestor, prop, xproto.AtomAtom, 32, 4, data)
	case utf8, plain, str:
		xproto.ChangeProperty(b.conn, xproto.PropModeReplace, e.Requestor, prop, e.Target, 8, uint32(len(text)), []byte(text))
	default:
		prop = 0
	}
	ev := xproto.SelectionNotifyEvent{Time: e.Time, Requestor: e.Requestor, Selection: e.Selection, Target: e.Target, Property: prop}
	xproto.SendEvent(b.conn, false, e.Requestor, 0, string(ev.Bytes()))
}

// Close implements Backend.
func (b *x11) Close() error {
	b.imu.Lock()
	for ks, code := range b.held {
		b.fake(xproto.KeyRelease, byte(code), 0, 0)
		delete(b.held, ks)
	}
	// Give borrowed keycodes back to the layout.
	for _, code := range b.dyn {
		xproto.ChangeKeyboardMapping(b.conn, 1, xproto.Keycode(code), byte(b.km.per), make([]xproto.Keysym, b.km.per))
	}
	b.imu.Unlock()
	b.dropSegment()
	b.conn.Close()
	return nil
}

type foundDisplay struct {
	display    string
	xauthority string
}

// findDisplays lists the X servers on this machine, the one named by
// the environment first when fromEnv is set. A service started by
// systemd has no DISPLAY of its own, so the cookie file is taken
// from a process that is already part of the desktop session. An X
// server inside a Wayland session is left out: it shows only the X11
// applications, on an otherwise black screen.
func findDisplays(fromEnv bool) []foundDisplay {
	var out []foundDisplay
	own := os.Getenv("DISPLAY")
	if own != "" && fromEnv {
		out = append(out, foundDisplay{display: own, xauthority: os.Getenv("XAUTHORITY")})
	}
	sockets, _ := filepath.Glob("/tmp/.X11-unix/X*")
	sort.Strings(sockets)
	for _, s := range sockets {
		d := ":" + strings.TrimPrefix(filepath.Base(s), "X")
		if d == own {
			continue
		}
		xauth, isWayland := sessionEnv(d)
		if isWayland {
			continue
		}
		out = append(out, foundDisplay{display: d, xauthority: xauth})
	}
	return out
}

// sessionEnv looks through the processes this user may inspect for
// one whose DISPLAY is display, and returns its XAUTHORITY and
// whether it belongs to a Wayland session.
func sessionEnv(display string) (xauthority string, wayland bool) {
	procs, _ := filepath.Glob("/proc/[0-9]*/environ")
	for _, p := range procs {
		raw, err := os.ReadFile(p) //nolint:gosec // G304: a /proc path built from a glob
		if err != nil {
			continue
		}
		env := map[string]string{}
		for _, kv := range strings.Split(string(raw), "\x00") {
			if k, v, ok := strings.Cut(kv, "="); ok {
				env[k] = v
			}
		}
		if env["DISPLAY"] != display {
			continue
		}
		if env["XDG_SESSION_TYPE"] == "wayland" || env["WAYLAND_DISPLAY"] != "" {
			wayland = true
		}
		if xauthority == "" && env["XAUTHORITY"] != "" {
			if _, err := os.Stat(env["XAUTHORITY"]); err == nil {
				xauthority = env["XAUTHORITY"]
			}
		}
	}
	return xauthority, wayland
}

// Gone is closed when the connection to the X server is lost.
func (b *x11) Gone() <-chan struct{} { return b.closed }
