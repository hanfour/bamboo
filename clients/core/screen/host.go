// SPDX-License-Identifier: Apache-2.0

package screen

import (
	"bytes"
	"context"
	"encoding/binary"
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
	// hashes and scratch are reused by detectScroll.
	hashes  []uint64
	votes   []int32
	scratch []byte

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
	var scroll *scrolled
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
		if scroll == nil && !anyTile(changed, r) {
			// The viewer's copy of r is as the frame has it only
			// if nothing in r changed earlier in this capture.
			before := changed.Clone()
			if cp, after := h.detectScroll(r, pix, stride, changed); cp != nil {
				after.Or(before)
				scroll = &scrolled{copy: cp, after: after}
				continue
			}
		}
		if scroll == nil {
			diffInto(h.fb, r, pix, stride, changed)
			continue
		}
		// Regions after the move change the picture the same way
		// for viewers with and without the copy.
		later := rfb.NewTileSet(h.fb.W, h.fb.H)
		diffInto(h.fb, r, pix, stride, later)
		changed.Or(later)
		scroll.after.Or(later)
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
		s.damage(changed, scroll, cursor != nil)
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

// scrolled is a capture in which part of the picture moved.
type scrolled struct {
	copy *rfb.Copy
	// after are the tiles still wrong once a viewer has done the
	// copy. A viewer that cannot copy is sent the plain changes.
	after *rfb.TileSet
}

const (
	// A scroll is looked for only in areas at least this large; small
	// changes are cheap to send as they are.
	scrollMinW, scrollMinH = 128, 96
	// scrollMinRows is the number of rows that must agree on one
	// distance.
	scrollMinRows = 32
	// A row that occurs more often than this in the old picture is
	// too common to tell a distance by.
	scrollMaxRepeat = 24
)

// rowHash hashes one row of 4-byte pixels.
func rowHash(row []byte) uint64 {
	h := uint64(1469598103934665603)
	for len(row) >= 8 {
		h = (h ^ binary.LittleEndian.Uint64(row)) * 1099511628211
		h ^= h >> 29
		row = row[8:]
	}
	for _, b := range row {
		h = (h ^ uint64(b)) * 1099511628211
	}
	return h
}

// detectScroll looks for a vertical move of the content of r between
// the frame and the new pixels: text scrolling in a window. When it
// finds one that leaves clearly less to send, it applies the move and
// the new pixels to the frame, adds the plainly changed tiles to
// changed, and returns the move with the tiles a copying viewer still
// needs. Otherwise it returns nil and touches nothing.
func (h *Host) detectScroll(r rfb.Rect, pix []byte, stride int, changed *rfb.TileSet) (*rfb.Copy, *rfb.TileSet) {
	if r.W < scrollMinW || r.H < scrollMinH {
		return nil, nil
	}
	fb := h.fb
	n := r.W * 4
	if cap(h.hashes) < 2*r.H {
		h.hashes = make([]uint64, 2*r.H)
	}
	oldH, newH := h.hashes[:r.H], h.hashes[r.H:2*r.H]
	same := 0
	for y := 0; y < r.H; y++ {
		oldH[y] = rowHash(fb.Pix[(r.Y+y)*fb.Stride+r.X*4:][:n])
		newH[y] = rowHash(pix[y*stride:][:n])
		if oldH[y] == newH[y] {
			same++
		}
	}
	if r.H-same < scrollMinRows {
		return nil, nil // little changed; nothing to gain
	}
	// Each changed row votes for every distance at which the old
	// picture holds it. A row of text is several equal pixel rows, so
	// a row is found at a few distances, but only the true distance
	// collects a vote from every row. Rows found all over (blank
	// space) decide nothing and are left out.
	where := make(map[uint64][]int32, r.H)
	for y, v := range oldH {
		if l := where[v]; len(l) <= scrollMaxRepeat {
			where[v] = append(l, int32(y))
		}
	}
	if cap(h.votes) < 2*r.H {
		h.votes = make([]int32, 2*r.H)
	}
	votes := h.votes[:2*r.H]
	clear(votes)
	for y, v := range newH {
		if v == oldH[y] {
			continue
		}
		if l := where[v]; len(l) <= scrollMaxRepeat {
			for _, oy := range l {
				votes[int(oy)-y+r.H]++
			}
		}
	}
	best, bestVotes := 0, 0
	for i, v := range votes {
		dy := i - r.H
		if int(v) > bestVotes || (int(v) == bestVotes && v > 0 && abs(dy) < abs(best)) {
			best, bestVotes = dy, int(v)
		}
	}
	if best == 0 || bestVotes < scrollMinRows {
		return nil, nil
	}
	// The rows that moved: from the first to the last that agrees.
	first, last := -1, -1
	for y := 0; y < r.H; y++ {
		if oy := y + best; oy >= 0 && oy < r.H && newH[y] == oldH[oy] && newH[y] != oldH[y] {
			if first < 0 {
				first = y
			}
			last = y
		}
	}
	cp := &rfb.Copy{
		Dst:  rfb.Rect{X: r.X, Y: r.Y + first, W: r.W, H: last - first + 1},
		SrcX: r.X, SrcY: r.Y + first + best,
	}

	// Keep the old pixels of r to learn what a viewer without the
	// copy must be sent.
	if cap(h.scratch) < n*r.H {
		h.scratch = make([]byte, n*r.H)
	}
	old := rfb.Frame{Pix: h.scratch[:n*r.H], Stride: n, W: r.W, H: r.H}
	for y := 0; y < r.H; y++ {
		copy(old.Pix[y*n:(y+1)*n], fb.Pix[(r.Y+y)*fb.Stride+r.X*4:])
	}
	plain := rfb.NewTileSet(r.W, r.H)
	diffInto(old, rfb.Rect{W: r.W, H: r.H}, pix, stride, plain)

	// Apply the move to the frame, then the new pixels; what differs
	// after the move is what remains to send.
	// Rows are moved in the order that never reads one already
	// written.
	for i := 0; i < cp.Dst.H; i++ {
		y := i
		if best < 0 {
			y = cp.Dst.H - 1 - i
		}
		copy(fb.Pix[(cp.Dst.Y+y)*fb.Stride+r.X*4:][:n], fb.Pix[(cp.SrcY+y)*fb.Stride+r.X*4:][:n])
	}
	after := rfb.NewTileSet(fb.W, fb.H)
	diffInto(fb, r, pix, stride, after)

	tx0, ty0 := r.X/rfb.TileSize, r.Y/rfb.TileSize
	plainCount := plain.Count()
	if after.Count()*10 > plainCount*6 {
		// Not worth a copy. The frame already holds the new pixels.
		cp, after = nil, nil
	}
	for ty := 0; ty*rfb.TileSize < r.H; ty++ {
		for tx := 0; tx*rfb.TileSize < r.W; tx++ {
			if plain.Has(tx, ty) {
				changed.Set(tx0+tx, ty0+ty)
			}
		}
	}
	return cp, after
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// anyTile reports whether a tile of t that touches r is set.
func anyTile(t *rfb.TileSet, r rfb.Rect) bool {
	const ts = rfb.TileSize
	for ty := r.Y / ts; ty*ts < r.Y+r.H; ty++ {
		for tx := r.X / ts; tx*ts < r.X+r.W; tx++ {
			if t.Has(tx, ty) {
				return true
			}
		}
	}
	return false
}

// canCopy reports whether this viewer's picture is fit to be moved:
// it must show the source as the frame had it.
func (s *session) canCopy(cp *rfb.Copy) bool {
	if s.copy != nil || s.resized || !s.c.CopyRect() {
		return false
	}
	return !anyTile(s.dirty, rfb.Rect{X: cp.SrcX, Y: cp.SrcY, W: cp.Dst.W, H: cp.Dst.H}) && !anyTile(s.dirty, cp.Dst)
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
	copy        *rfb.Copy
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
	s.copy = nil
	s.resized = true
	s.mu.Unlock()
	s.signal()
}

// damage records a capture. It signals even when nothing changed: a
// new viewer waits for the first capture made after it connected.
func (s *session) damage(changed *rfb.TileSet, scroll *scrolled, cursor bool) {
	s.mu.Lock()
	if scroll != nil && s.canCopy(scroll.copy) {
		cp := *scroll.copy
		s.copy = &cp
		s.dirty.Or(scroll.after)
		// Pixels that were approximate stay approximate where they
		// land, and are sharpened there later.
		if anyTile(s.lossy, rfb.Rect{X: cp.SrcX, Y: cp.SrcY, W: cp.Dst.W, H: cp.Dst.H}) {
			s.lossy.SetRect(cp.Dst)
			s.lastLossy = time.Now()
		}
	} else {
		s.dirty.Or(changed)
	}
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
	if s.resized || s.cursorDirty || s.ptr != nil || s.copy != nil || !s.dirty.Empty() {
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
		s.copy = nil
	}
	u.Copy, s.copy = s.copy, nil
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
