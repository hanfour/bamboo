// SPDX-License-Identifier: Apache-2.0

package screen

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/hanfour/bamboo/clients/core/rfb"
)

// twoScreens is a test desktop of two monitors side by side.
type twoScreens struct {
	*Synthetic
	mu      sync.Mutex
	layout  []Monitor
	pointer [2]int
}

func (s *twoScreens) Monitors() ([]Monitor, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Monitor(nil), s.layout...), nil
}

func (s *twoScreens) Pointer(x, y int, buttons uint8) {
	s.mu.Lock()
	s.pointer = [2]int{x, y}
	s.mu.Unlock()
	s.Synthetic.Pointer(x, y, buttons)
}

func (s *twoScreens) PointerPos() (int, int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pointer[0], s.pointer[1], true
}

func TestOneMonitorShowsOnlyThatMonitor(t *testing.T) {
	desk := &twoScreens{Synthetic: NewSynthetic(1024, 384), layout: []Monitor{
		{Name: "left", Rect: rfb.Rect{W: 512, H: 384}, Primary: true},
		{Name: "right", Rect: rfb.Rect{X: 512, W: 512, H: 384}},
	}}
	desk.Fill(rfb.Rect{W: 512, H: 384}, 0x111111)
	desk.Fill(rfb.Rect{X: 512, W: 512, H: 384}, 0x222222)

	if _, err := OneMonitor(NewSynthetic(64, 64), "1"); err == nil {
		t.Fatal("a display without a monitor list was accepted")
	}
	if _, err := OneMonitor(desk, "middle"); err == nil {
		t.Fatal("an unknown monitor was accepted")
	}
	for which, wantX := range map[string]int{"1": 0, "left": 0, "primary": 0, "2": 512, "right": 512} {
		b, err := OneMonitor(desk, which)
		if err != nil {
			t.Fatal(err)
		}
		if w, h := b.Size(); w != 512 || h != 384 {
			t.Fatalf("%s: size %dx%d", which, w, h)
		}
		b.Pointer(10, 20, 0)
		if desk.pointer != [2]int{wantX + 10, 20} {
			t.Fatalf("%s: pointer went to %v", which, desk.pointer)
		}
		if x, y, ok := b.PointerPos(); !ok || x != 10 || y != 20 {
			t.Fatalf("%s: PointerPos = %d,%d %v", which, x, y, ok)
		}
	}

	right, _ := OneMonitor(desk, "right")
	desk.Pointer(100, 100, 0)
	if _, _, ok := right.PointerPos(); ok {
		t.Fatal("a pointer on the other monitor was reported as on this one")
	}
	if _, _, err := right.Grab(rfb.Rect{X: 500, W: 64, H: 64}); !errors.Is(err, ErrRetry) {
		t.Fatalf("a grab past the monitor gave %v", err)
	}

	ctx, stop := context.WithCancel(context.Background())
	r := &rig{t: t, b: desk.Synthetic, h: NewHost(right, HostConfig{}), ctx: ctx, stop: stop}
	done := make(chan struct{})
	go func() { _ = r.h.Run(ctx); close(done) }()
	t.Cleanup(func() { stop(); <-done })
	c, _ := r.view(-1)
	update(t, c, false)
	if c.W != 512 || c.H != 384 {
		t.Fatalf("viewer sees %dx%d", c.W, c.H)
	}
	px := func(x, y int) uint32 {
		o := (y*c.W + x) * 4
		return uint32(c.Pix[o+2])<<16 | uint32(c.Pix[o+1])<<8 | uint32(c.Pix[o])
	}
	if px(0, 0) != 0x222222 || px(511, 383) != 0x222222 {
		t.Fatalf("first picture pixels %06x %06x", px(0, 0), px(511, 383))
	}
	// A change that straddles both monitors: the viewer gets its
	// right part, at the right place.
	desk.Fill(rfb.Rect{X: 480, Y: 64, W: 96, H: 64}, 0xcc0000)
	for i := 0; px(10, 70) != 0xcc0000; i++ {
		if i == 10 {
			t.Fatalf("the change never arrived; pixel %06x", px(10, 70))
		}
		update(t, c, true)
	}
	if px(63, 127) != 0xcc0000 || px(64, 127) != 0x222222 || px(10, 63) != 0x222222 {
		t.Fatalf("the change landed wrong: %06x %06x %06x", px(63, 127), px(64, 127), px(10, 63))
	}

	// The monitor is unplugged: the whole desktop is shown.
	desk.mu.Lock()
	desk.layout = desk.layout[:1]
	desk.mu.Unlock()
	desk.Resize(1024, 384)
	for i := 0; c.W != 1024; i++ {
		if i == 10 {
			t.Fatalf("after the monitor went the viewer sees %dx%d", c.W, c.H)
		}
		update(t, c, i > 0)
	}
}
