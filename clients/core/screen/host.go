// SPDX-License-Identifier: Apache-2.0

package screen

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hanfour/bamboo/clients/core/rfb"
)

const (
	defaultMaxFPS = 60
	// A full comparison this often catches changes the display did
	// not report.
	safetyScan = 2 * time.Second
	// Tiles sent as JPEG are sent again without loss once the picture
	// has been still this long.
	refreshDelay = 350 * time.Millisecond
	// One refresh update covers at most this many tiles, so input
	// stays responsive while a large area sharpens.
	refreshTiles = 96
	// Below this Tight quality level the viewer is assumed to be
	// short of bandwidth and gets no lossless pass.
	refreshMinQuality = 4
	pointerPoll       = 40 * time.Millisecond
	handshakeTimeout  = 20 * time.Second
	writeTimeout      = 30 * time.Second
	// Damage with more rectangles than this is captured as one
	// bounding box.
	maxGrabRects = 8
)

// HostConfig describes how a display is shared.
type HostConfig struct {
	// Name is the desktop name viewers show.
	Name string
	// Password, when set, is asked of every viewer.
	Password string
	// ViewOnly ignores keyboard, pointer and clipboard input.
	ViewOnly bool
	// MaxFPS caps the capture rate. Zero means 60.
	MaxFPS int
	// Logger receives session start and end. Nil means slog.Default.
	Logger *slog.Logger
}

// Host shares one Backend with any number of viewers.
type Host struct {
	b   Backend
	cfg HostConfig
	log *slog.Logger

	// mu guards fb. The capture loop writes; sessions read while they
	// encode.
	mu    sync.RWMutex
	fb    rfb.Frame
	stale bool

	smu      sync.Mutex
	sessions map[*session]struct{}
	cursor   *rfb.Cursor
	px, py   int

	wake chan struct{}
}

// NewHost prepares a host for b. Run must be started for viewers to
// see anything.
func NewHost(b Backend, cfg HostConfig) *Host {
	if cfg.MaxFPS <= 0 {
		cfg.MaxFPS = defaultMaxFPS
	}
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	h := &Host{b: b, cfg: cfg, log: log, sessions: map[*session]struct{}{}, wake: make(chan struct{}, 1), stale: true}
	w, hgt := b.Size()
	h.fb = newFrame(w, hgt)
	return h
}

func newFrame(w, h int) rfb.Frame {
	return rfb.Frame{Pix: make([]byte, w*h*4), Stride: w * 4, W: w, H: h}
}

// Viewers returns how many viewers are connected.
func (h *Host) Viewers() int {
	h.smu.Lock()
	defer h.smu.Unlock()
	return len(h.sessions)
}

// Size returns the shared desktop's size.
func (h *Host) Size() (int, int) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.fb.W, h.fb.H
}

func (h *Host) poke() {
	select {
	case h.wake <- struct{}{}:
	default:
	}
}

func (h *Host) snapshot() []*session {
	h.smu.Lock()
	defer h.smu.Unlock()
	out := make([]*session, 0, len(h.sessions))
	for s := range h.sessions {
		out = append(out, s)
	}
	return out
}

// Run captures the display until ctx ends. Nothing is captured while
// no viewer is waiting for a frame.
func (h *Host) Run(ctx context.Context) error {
	if ch := h.b.Clipboard(); ch != nil && !h.cfg.ViewOnly {
		go h.pumpClipboard(ctx, ch)
	}
	interval := time.Second / time.Duration(h.cfg.MaxFPS)
	tick := time.NewTicker(pointerPoll)
	defer tick.Stop()
	var last, lastFull time.Time
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-h.b.Notify():
		case <-h.wake:
		case <-tick.C:
			sessions := h.snapshot()
			if len(sessions) == 0 {
				continue
			}
			h.pollPointer(sessions)
			if time.Since(lastFull) < safetyScan {
				continue
			}
			h.stale = true
		}
		sessions := h.snapshot()
		if len(sessions) == 0 {
			// The next viewer starts from a fresh capture.
			h.stale = true
			continue
		}
		hungry := false
		for _, s := range sessions {
			hungry = hungry || s.hungry.Load()
		}
		if !hungry {
			continue
		}
		if d := interval - time.Since(last); d > 0 {
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(d):
			}
		}
		last = time.Now()
		if h.stale {
			lastFull = last
		}
		if err := h.capture(sessions); err != nil {
			return err
		}
	}
}

func (h *Host) capture(sessions []*session) error {
	ch := h.b.Poll()
	h.mu.Lock()
	if ch.Resized {
		w, hgt := h.b.Size()
		if w != h.fb.W || hgt != h.fb.H {
			h.fb = newFrame(w, hgt)
			h.stale = true
			for _, s := range sessions {
				s.resize(w, hgt)
			}
		}
	}
	full := rfb.Rect{W: h.fb.W, H: h.fb.H}
	var regions []rfb.Rect
	switch {
	case h.stale:
		regions = []rfb.Rect{full}
	case len(ch.Damage) > maxGrabRects:
		regions = []rfb.Rect{bounding(ch.Damage)}
	default:
		regions = ch.Damage
	}
	h.stale = false
	changed := rfb.NewTileSet(h.fb.W, h.fb.H)
	for _, r := range regions {
		r = alignToTiles(r).Intersect(full)
		if r.Empty() {
			continue
		}
		pix, stride, err := h.b.Grab(r)
		if errors.Is(err, ErrRetry) {
			h.stale = true
			break
		}
		if err != nil {
			h.mu.Unlock()
			return err
		}
		diffInto(h.fb, r, pix, stride, changed)
	}
	h.mu.Unlock()

	var cursor *rfb.Cursor
	if ch.Cursor || h.currentCursor() == nil {
		if cursor = h.b.Cursor(); cursor != nil {
			h.smu.Lock()
			h.cursor = cursor
			h.smu.Unlock()
		}
	}
	for _, s := range sessions {
		s.damage(changed, cursor != nil)
	}
	return nil
}

func (h *Host) currentCursor() *rfb.Cursor {
	h.smu.Lock()
	defer h.smu.Unlock()
	return h.cursor
}

func (h *Host) pollPointer(sessions []*session) {
	x, y, ok := h.b.PointerPos()
	if !ok {
		return
	}
	h.smu.Lock()
	moved := x != h.px || y != h.py
	h.px, h.py = x, y
	h.smu.Unlock()
	if !moved {
		return
	}
	for _, s := range sessions {
		s.pointerMoved(x, y)
	}
}

func (h *Host) pumpClipboard(ctx context.Context, ch <-chan string) {
	for {
		select {
		case <-ctx.Done():
			return
		case text, ok := <-ch:
			if !ok {
				return
			}
			for _, s := range h.snapshot() {
				_ = s.c.SetClipboard(text)
			}
		}
	}
}

func bounding(rs []rfb.Rect) rfb.Rect {
	b := rs[0]
	for _, r := range rs[1:] {
		x0, y0 := min(b.X, r.X), min(b.Y, r.Y)
		x1, y1 := max(b.X+b.W, r.X+r.W), max(b.Y+b.H, r.Y+r.H)
		b = rfb.Rect{X: x0, Y: y0, W: x1 - x0, H: y1 - y0}
	}
	return b
}

func alignToTiles(r rfb.Rect) rfb.Rect {
	const t = rfb.TileSize
	x0, y0 := max(r.X, 0)/t*t, max(r.Y, 0)/t*t
	x1, y1 := (r.X+r.W+t-1)/t*t, (r.Y+r.H+t-1)/t*t
	return rfb.Rect{X: x0, Y: y0, W: x1 - x0, H: y1 - y0}
}

// diffInto compares the capture of r with fb tile by tile, copies the
// tiles that differ into fb and marks them in changed. r is aligned
// to the tile grid.
func diffInto(fb rfb.Frame, r rfb.Rect, pix []byte, stride int, changed *rfb.TileSet) {
	const t = rfb.TileSize
	for ty := r.Y; ty < r.Y+r.H; ty += t {
		th := min(t, r.Y+r.H-ty)
		for tx := r.X; tx < r.X+r.W; tx += t {
			n := min(t, r.X+r.W-tx) * 4
			for y := 0; y < th; y++ {
				src := pix[(ty-r.Y+y)*stride+(tx-r.X)*4:]
				dst := fb.Pix[(ty+y)*fb.Stride+tx*4:]
				if bytes.Equal(src[:n], dst[:n]) {
					continue
				}
				// Rows above y are equal already.
				for ; y < th; y++ {
					src := pix[(ty-r.Y+y)*stride+(tx-r.X)*4:]
					copy(fb.Pix[(ty+y)*fb.Stride+tx*4:], src[:n])
				}
				changed.Set(tx/t, ty/t)
			}
		}
	}
}

// timedWriter bounds every write, so a viewer that stopped reading
// cannot hold a session or the clipboard pump forever.
type timedWriter struct{ net.Conn }

func (t timedWriter) Write(p []byte) (int, error) {
	_ = t.SetWriteDeadline(time.Now().Add(writeTimeout))
	return t.Conn.Write(p)
}

// session is one viewer of a host.
type session struct {
	h   *Host
	c   *rfb.Conn
	who string

	mu          sync.Mutex
	dirty       *rfb.TileSet
	lossy       *rfb.TileSet
	lastLossy   time.Time
	resized     bool
	cursorDirty bool
	ptr         *[2]int
	lastInput   time.Time
	pressed     map[uint32]struct{}
	buttons     uint8

	hungry atomic.Bool
	notify chan struct{}
}

func (s *session) signal() {
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

func (s *session) resize(w, h int) {
	s.mu.Lock()
	s.dirty = rfb.NewTileSet(w, h)
	s.dirty.SetAll()
	s.lossy = rfb.NewTileSet(w, h)
	s.resized = true
	s.mu.Unlock()
	s.signal()
}

// damage records a capture. It signals even when nothing changed: a
// new viewer waits for the first capture made after it connected.
func (s *session) damage(changed *rfb.TileSet, cursor bool) {
	s.mu.Lock()
	s.dirty.Or(changed)
	s.cursorDirty = s.cursorDirty || cursor
	s.mu.Unlock()
	s.signal()
}

func (s *session) pointerMoved(x, y int) {
	s.mu.Lock()
	// Motion this viewer caused is not echoed back to it.
	if time.Since(s.lastInput) > 300*time.Millisecond {
		s.ptr = &[2]int{x, y}
		s.mu.Unlock()
		s.signal()
		return
	}
	s.mu.Unlock()
}

// Key implements rfb.Handler.
func (s *session) Key(down bool, keysym uint32) {
	s.mu.Lock()
	if down {
		s.pressed[keysym] = struct{}{}
	} else {
		delete(s.pressed, keysym)
	}
	s.lastInput = time.Now()
	s.mu.Unlock()
	s.h.b.Key(down, keysym)
}

// Pointer implements rfb.Handler.
func (s *session) Pointer(x, y int, buttons uint8) {
	s.mu.Lock()
	s.buttons = buttons
	s.lastInput = time.Now()
	s.mu.Unlock()
	s.h.b.Pointer(x, y, buttons)
}

// CutText implements rfb.Handler.
func (s *session) CutText(text string) {
	s.h.b.SetClipboard(text)
}

// releaseInput lets go of whatever the viewer still held down, so a
// dropped connection does not leave a key repeating on the host.
func (s *session) releaseInput() {
	s.mu.Lock()
	keys := make([]uint32, 0, len(s.pressed))
	for k := range s.pressed {
		keys = append(keys, k)
	}
	s.pressed = map[uint32]struct{}{}
	held := s.buttons != 0
	s.buttons = 0
	s.mu.Unlock()
	for _, k := range keys {
		s.h.b.Key(false, k)
	}
	if held {
		if x, y, ok := s.h.b.PointerPos(); ok {
			s.h.b.Pointer(x, y, 0)
		}
	}
}

// work reports whether an update can be sent now, and when a lossless
// refresh becomes due.
func (s *session) work() (ready bool, refreshIn time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.resized || s.cursorDirty || s.ptr != nil || !s.dirty.Empty() {
		return true, 0
	}
	if s.lossy.Empty() {
		return false, 0
	}
	wait := refreshDelay - time.Since(s.lastLossy)
	if wait <= 0 {
		return true, 0
	}
	return false, wait
}

// send writes one update. It holds the framebuffer only while
// encoding, never while the bytes go to the network.
func (s *session) send(full bool) error {
	h := s.h
	h.mu.RLock()
	u := rfb.Update{Frame: h.fb, Encoded: h.mu.RUnlock}
	s.mu.Lock()
	if full {
		s.dirty.SetAll()
	}
	var sent *rfb.TileSet
	switch {
	case s.resized:
		s.resized = false
		u.Resized = true
	case !s.dirty.Empty():
		sent = s.dirty
		s.dirty = rfb.NewTileSet(h.fb.W, h.fb.H)
		u.Dirty = sent
	case !s.lossy.Empty() && time.Since(s.lastLossy) >= refreshDelay:
		u.Dirty = s.lossy.Take(refreshTiles)
		u.Lossless = true
	}
	if s.cursorDirty {
		s.cursorDirty = false
		u.Cursor = h.currentCursor()
	}
	u.Pointer, s.ptr = s.ptr, nil
	s.mu.Unlock()

	st, err := s.c.WriteUpdate(u)
	if err != nil {
		return err
	}
	s.mu.Lock()
	if sent != nil && sent.W == s.lossy.W && sent.H == s.lossy.H {
		s.lossy.AndNot(sent)
		if st.Lossy != nil {
			if s.c.QualityLevel() >= refreshMinQuality {
				s.lossy.Or(st.Lossy)
			}
			s.lastLossy = time.Now()
		}
	}
	s.mu.Unlock()
	return nil
}

// ServeConn runs one viewer on conn until it disconnects or ctx ends.
// who names the viewer in the log. The caller has already decided
// that this peer may view the screen.
func (h *Host) ServeConn(ctx context.Context, conn net.Conn, who string) error {
	return h.serve(ctx, conn, who, h.cfg.Password)
}

// serve is ServeConn with the password the viewer must give. The
// gateway checks the password itself and passes none.
func (h *Host) serve(ctx context.Context, conn net.Conn, who, password string) error {
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(handshakeTimeout))
	w, hgt := h.Size()
	c, err := rfb.Accept(timedWriter{conn}, rfb.Config{Name: h.cfg.Name, Password: password, ViewOnly: h.cfg.ViewOnly}, w, hgt)
	if err != nil {
		h.log.Info("screen viewer rejected", "peer", who, "err", err)
		return err
	}
	_ = conn.SetDeadline(time.Time{})

	s := &session{h: h, c: c, who: who, notify: make(chan struct{}, 1), pressed: map[uint32]struct{}{}}
	// Registration and the size it starts from are taken under the
	// framebuffer lock, so a resize cannot fall in between.
	h.mu.RLock()
	s.dirty = rfb.NewTileSet(h.fb.W, h.fb.H)
	s.dirty.SetAll()
	s.lossy = rfb.NewTileSet(h.fb.W, h.fb.H)
	s.resized = h.fb.W != w || h.fb.H != hgt
	s.cursorDirty = true
	h.smu.Lock()
	h.sessions[s] = struct{}{}
	n := len(h.sessions)
	h.smu.Unlock()
	h.mu.RUnlock()
	h.log.Info("screen viewer connected", "peer", who, "viewers", n, "view_only", h.cfg.ViewOnly)
	start := time.Now()
	defer func() {
		h.smu.Lock()
		delete(h.sessions, s)
		h.smu.Unlock()
		s.releaseInput()
		h.log.Info("screen viewer disconnected", "peer", who, "seconds", int(time.Since(start).Seconds()))
	}()

	readErr := make(chan error, 1)
	go func() { readErr <- c.Serve(s) }()
	// The first frame must come from a capture made after this viewer
	// arrived.
	fresh := false

	for {
		pending, full := c.Peek()
		ready, refreshIn := s.work()
		if pending && fresh && (full || ready) {
			s.hungry.Store(false)
			_, full = c.Take()
			if err := s.send(full); err != nil {
				if errors.Is(err, rfb.ErrResize) {
					h.log.Info("screen viewer cannot follow a resize", "peer", who)
				}
				return err
			}
			continue
		}
		// Ask for a capture once per wait, not on every wake-up.
		if pending && !s.hungry.Swap(true) {
			h.poke()
		}
		var timer <-chan time.Time
		if pending && refreshIn > 0 {
			timer = time.After(refreshIn)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-readErr:
			return err
		case <-c.Ready():
		case <-s.notify:
			fresh = true
		case <-timer:
		}
	}
}
