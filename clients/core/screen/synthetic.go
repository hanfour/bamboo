// SPDX-License-Identifier: Apache-2.0

package screen

import (
	"sync"
	"time"

	"github.com/hanfour/bamboo/clients/core/rfb"
)

// Synthetic is a Backend with no display behind it. It is the test
// double for the host, and `bamboo screen serve --display test` uses
// it to try a viewer without touching a real desktop.
type Synthetic struct {
	mu      sync.Mutex
	w, h    int
	pix     []byte
	changes Changes
	cursor  *rfb.Cursor
	px, py  int
	buttons uint8
	clip    string
	grabs   int
	keys    []KeyEvent
	notify  chan struct{}
	clipCh  chan string
	stop    chan struct{}
	once    sync.Once
}

// KeyEvent is one recorded key press or release.
type KeyEvent struct {
	Down   bool
	Keysym uint32
}

// NewSynthetic returns a w x h display showing a test card.
func NewSynthetic(w, h int) *Synthetic {
	s := &Synthetic{notify: make(chan struct{}, 1), clipCh: make(chan string, 4), stop: make(chan struct{})}
	s.alloc(w, h)
	s.cursor = arrowCursor()
	return s
}

func (s *Synthetic) alloc(w, h int) {
	s.w, s.h = w, h
	s.pix = make([]byte, w*h*4)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			o := (y*w + x) * 4
			switch {
			case y < 48:
				s.pix[o], s.pix[o+1], s.pix[o+2] = 0x38, 0x2a, 0x1f
			case (x/64+y/64)%2 == 0:
				s.pix[o], s.pix[o+1], s.pix[o+2] = 0xf4, 0xf1, 0xee
			default:
				s.pix[o], s.pix[o+1], s.pix[o+2] = 0xe4, 0xdf, 0xd8
			}
			s.pix[o+3] = 0xff
		}
	}
}

func arrowCursor() *rfb.Cursor {
	const n = 12
	c := &rfb.Cursor{W: n, H: n, Pix: make([]byte, n*n*4)}
	for y := 0; y < n; y++ {
		for x := 0; x <= y && x < n-y/2; x++ {
			o := (y*n + x) * 4
			v := byte(0xff)
			if x == 0 || x == y {
				v = 0
			}
			c.Pix[o], c.Pix[o+1], c.Pix[o+2], c.Pix[o+3] = v, v, v, 0xff
		}
	}
	return c
}

func (s *Synthetic) signal() {
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

// Fill paints r in one colour, given as 0xRRGGBB.
func (s *Synthetic) Fill(r rfb.Rect, rgb uint32) {
	s.mu.Lock()
	r = r.Intersect(rfb.Rect{W: s.w, H: s.h})
	for y := r.Y; y < r.Y+r.H; y++ {
		for x := r.X; x < r.X+r.W; x++ {
			o := (y*s.w + x) * 4
			s.pix[o], s.pix[o+1], s.pix[o+2] = byte(rgb), byte(rgb>>8), byte(rgb>>16)
		}
	}
	if !r.Empty() {
		s.changes.Damage = append(s.changes.Damage, r)
	}
	s.mu.Unlock()
	s.signal()
}

// Scroll moves the content of r up by dy pixels (down when dy is
// negative) and fills the strip that opens with rgb, as a terminal
// does when a line is printed.
func (s *Synthetic) Scroll(r rfb.Rect, dy int, rgb uint32) {
	s.mu.Lock()
	r = r.Intersect(rfb.Rect{W: s.w, H: s.h})
	if r.Empty() || dy == 0 || dy >= r.H || -dy >= r.H {
		s.mu.Unlock()
		return
	}
	row := func(y int) []byte { return s.pix[(y*s.w+r.X)*4:][:r.W*4] }
	fill := func(y int) {
		p := row(y)
		for o := 0; o < len(p); o += 4 {
			p[o], p[o+1], p[o+2] = byte(rgb), byte(rgb>>8), byte(rgb>>16)
		}
	}
	if dy > 0 {
		for y := r.Y; y < r.Y+r.H-dy; y++ {
			copy(row(y), row(y+dy))
		}
		for y := r.Y + r.H - dy; y < r.Y+r.H; y++ {
			fill(y)
		}
	} else {
		for y := r.Y + r.H - 1; y >= r.Y-dy; y-- {
			copy(row(y), row(y+dy))
		}
		for y := r.Y; y < r.Y-dy; y++ {
			fill(y)
		}
	}
	s.changes.Damage = append(s.changes.Damage, r)
	s.mu.Unlock()
	s.signal()
}

// Move moves the content of r by dx, dy and fills what it leaves
// behind with rgb, as a dragged window does. It reports the old and
// the new place as two damaged areas.
func (s *Synthetic) Move(r rfb.Rect, dx, dy int, rgb uint32) {
	s.mu.Lock()
	full := rfb.Rect{W: s.w, H: s.h}
	to := rfb.Rect{X: r.X + dx, Y: r.Y + dy, W: r.W, H: r.H}
	if r.Intersect(full) != r || to.Intersect(full) != to {
		s.mu.Unlock()
		return
	}
	saved := make([]byte, r.W*r.H*4)
	for y := 0; y < r.H; y++ {
		row := s.pix[((r.Y+y)*s.w+r.X)*4:][:r.W*4]
		copy(saved[y*r.W*4:], row)
		for o := 0; o < len(row); o += 4 {
			row[o], row[o+1], row[o+2] = byte(rgb), byte(rgb>>8), byte(rgb>>16)
		}
	}
	for y := 0; y < r.H; y++ {
		copy(s.pix[((to.Y+y)*s.w+to.X)*4:], saved[y*r.W*4:(y+1)*r.W*4])
	}
	s.changes.Damage = append(s.changes.Damage, r, to)
	s.mu.Unlock()
	s.signal()
}

// Resize changes the desktop size and repaints the test card.
func (s *Synthetic) Resize(w, h int) {
	s.mu.Lock()
	s.alloc(w, h)
	s.changes.Resized = true
	s.mu.Unlock()
	s.signal()
}

// Animate repaints a moving block until Close, as a stand-in for
// video.
func (s *Synthetic) Animate(interval time.Duration) {
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		var seed uint32 = 1
		for i := 0; ; i++ {
			select {
			case <-s.stop:
				return
			case <-t.C:
			}
			s.mu.Lock()
			bw, bh := min(480, s.w), min(270, s.h-48)
			x0 := (i * 4) % max(1, s.w-bw+1)
			r := rfb.Rect{X: x0, Y: 48, W: bw, H: bh}
			for y := r.Y; y < r.Y+r.H; y++ {
				for x := r.X; x < r.X+r.W; x++ {
					seed = seed*1664525 + 1013904223
					o := (y*s.w + x) * 4
					s.pix[o] = byte(x + i*3)
					s.pix[o+1] = byte(y + int(seed>>28))
					s.pix[o+2] = byte(x + y - i)
				}
			}
			s.changes.Damage = append(s.changes.Damage, rfb.Rect{X: 0, Y: 48, W: s.w, H: bh})
			s.mu.Unlock()
			s.signal()
		}
	}()
}

// Keys returns the key events received so far.
func (s *Synthetic) Keys() []KeyEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]KeyEvent(nil), s.keys...)
}

// PointerState returns the last pointer position and button mask.
func (s *Synthetic) PointerState() (x, y int, buttons uint8) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.px, s.py, s.buttons
}

// ClipboardText returns the text last set by a viewer.
func (s *Synthetic) ClipboardText() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.clip
}

// CopyOnHost simulates a local copy on the display.
func (s *Synthetic) CopyOnHost(text string) {
	select {
	case s.clipCh <- text:
	default:
	}
}

// MoveHostPointer simulates the local user moving the mouse.
func (s *Synthetic) MoveHostPointer(x, y int) {
	s.mu.Lock()
	s.px, s.py = x, y
	s.mu.Unlock()
	s.signal()
}

// Grabs returns how many captures were made.
func (s *Synthetic) Grabs() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.grabs
}

// StopAnimation ends Animate without closing the display.
func (s *Synthetic) StopAnimation() {
	s.once.Do(func() { close(s.stop) })
}

// Size implements Backend.
func (s *Synthetic) Size() (int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w, s.h
}

// Notify implements Backend.
func (s *Synthetic) Notify() <-chan struct{} { return s.notify }

// Poll implements Backend.
func (s *Synthetic) Poll() Changes {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.changes
	s.changes = Changes{}
	return c
}

// Grab implements Backend.
func (s *Synthetic) Grab(r rfb.Rect) ([]byte, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.grabs++
	r = r.Intersect(rfb.Rect{W: s.w, H: s.h})
	out := make([]byte, r.W*r.H*4)
	for y := 0; y < r.H; y++ {
		copy(out[y*r.W*4:], s.pix[((r.Y+y)*s.w+r.X)*4:((r.Y+y)*s.w+r.X+r.W)*4])
	}
	return out, r.W * 4, nil
}

// Cursor implements Backend.
func (s *Synthetic) Cursor() *rfb.Cursor { return s.cursor }

// PointerPos implements Backend.
func (s *Synthetic) PointerPos() (int, int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.px, s.py, true
}

// Key implements Backend.
func (s *Synthetic) Key(down bool, keysym uint32) {
	s.mu.Lock()
	s.keys = append(s.keys, KeyEvent{Down: down, Keysym: keysym})
	s.mu.Unlock()
}

// Pointer implements Backend. A press paints a small mark, so a
// viewer shows that its click arrived.
func (s *Synthetic) Pointer(x, y int, buttons uint8) {
	s.mu.Lock()
	pressed := buttons&^s.buttons != 0
	s.px, s.py, s.buttons = x, y, buttons
	s.mu.Unlock()
	if pressed {
		s.Fill(rfb.Rect{X: x - 6, Y: y - 6, W: 12, H: 12}, 0x2f6f4f)
	}
}

// SetClipboard implements Backend.
func (s *Synthetic) SetClipboard(text string) {
	s.mu.Lock()
	s.clip = text
	s.mu.Unlock()
}

// Clipboard implements Backend.
func (s *Synthetic) Clipboard() <-chan string { return s.clipCh }

// Close implements Backend.
func (s *Synthetic) Close() error {
	s.once.Do(func() { close(s.stop) })
	return nil
}
