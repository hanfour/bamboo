// SPDX-License-Identifier: Apache-2.0

package screen

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/hanfour/bamboo/clients/core/rfb"
)

type rig struct {
	t    *testing.T
	b    *Synthetic
	h    *Host
	ctx  context.Context
	stop context.CancelFunc
}

func newRig(t *testing.T, w, h int, cfg HostConfig) *rig {
	t.Helper()
	b := NewSynthetic(w, h)
	ctx, stop := context.WithCancel(context.Background())
	r := &rig{t: t, b: b, h: NewHost(b, cfg), ctx: ctx, stop: stop}
	done := make(chan struct{})
	go func() { _ = r.h.Run(ctx); close(done) }()
	t.Cleanup(func() { stop(); <-done; _ = b.Close() })
	return r
}

// view connects a client over loopback TCP, as a real viewer would.
func (r *rig) view(quality int, encs ...int32) (*rfb.Client, net.Conn) {
	r.t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		r.t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		conn, err := ln.Accept()
		if err == nil {
			_ = r.h.ServeConn(r.ctx, conn, "test")
		}
	}()
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	var cred *rfb.Credentials
	if r.h.cfg.Password != "" {
		cred = &rfb.Credentials{Password: r.h.cfg.Password}
	}
	c, err := rfb.NewClient(conn, cred)
	if err != nil {
		r.t.Fatal(err)
	}
	if err := c.SetEncodings(quality, encs...); err != nil {
		r.t.Fatal(err)
	}
	return c, conn
}

func (r *rig) screen() []byte {
	w, h := r.b.Size()
	pix, _, _ := r.b.Grab(rfb.Rect{W: w, H: h})
	return pix
}

// sameRGB compares two BGRX buffers, ignoring the unused byte.
func sameRGB(a, b []byte) (int, bool) {
	if len(a) != len(b) {
		return -1, false
	}
	for i := 0; i+3 < len(a); i += 4 {
		if a[i] != b[i] || a[i+1] != b[i+1] || a[i+2] != b[i+2] {
			return i / 4, false
		}
	}
	return 0, true
}

func update(t *testing.T, c *rfb.Client, incremental bool) rfb.UpdateInfo {
	t.Helper()
	if err := c.Request(incremental); err != nil {
		t.Fatal(err)
	}
	info, err := c.ReadUpdate()
	if err != nil {
		t.Fatal(err)
	}
	return info
}

func TestFirstFrameIsExact(t *testing.T) {
	for _, enc := range []int32{rfb.EncRaw, rfb.EncZRLE, rfb.EncTight} {
		t.Run(fmt.Sprint(enc), func(t *testing.T) {
			r := newRig(t, 300, 200, HostConfig{Name: "card"})
			c, _ := r.view(-1, enc)
			if c.Name != "card" || c.W != 300 || c.H != 200 {
				t.Fatalf("init %q %dx%d", c.Name, c.W, c.H)
			}
			update(t, c, false)
			if at, ok := sameRGB(c.Pix, r.screen()); !ok {
				t.Fatalf("first frame differs at pixel %d", at)
			}
			if c.Cursor == nil || c.Cursor.W != 12 {
				t.Fatalf("no cursor image: %+v", c.Cursor)
			}
		})
	}
}

func TestIncrementalUpdateCarriesOnlyTheChange(t *testing.T) {
	r := newRig(t, 640, 384, HostConfig{})
	c, _ := r.view(-1)
	update(t, c, false)
	r.b.Fill(rfb.Rect{X: 200, Y: 100, W: 30, H: 20}, 0xcc3311)
	info := update(t, c, true)
	if at, ok := sameRGB(c.Pix, r.screen()); !ok {
		t.Fatalf("differs at pixel %d", at)
	}
	// The change sits inside one 64-pixel tile row of two tiles at most.
	if info.Area == 0 || info.Area > 2*rfb.TileSize*rfb.TileSize {
		t.Fatalf("update redrew %d pixels for a 30x20 change", info.Area)
	}
}

func TestLossyVideoSharpensWhenStill(t *testing.T) {
	r := newRig(t, 640, 384, HostConfig{})
	c, _ := r.view(6)
	update(t, c, false)
	r.b.Animate(5 * time.Millisecond)
	jpegs := 0
	for i := 0; i < 10; i++ {
		jpegs += update(t, c, true).JPEG
	}
	if jpegs == 0 {
		t.Fatal("moving photo content was not sent as JPEG")
	}
	r.b.StopAnimation()
	// Drain until the picture has been still long enough to be sent
	// again without loss.
	deadline := time.Now().Add(10 * time.Second)
	for {
		update(t, c, true)
		if _, ok := sameRGB(c.Pix, r.screen()); ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("picture never became exact after the motion stopped")
		}
	}
}

func TestInputReachesBackendAndIsReleasedOnDisconnect(t *testing.T) {
	r := newRig(t, 200, 200, HostConfig{})
	c, conn := r.view(-1)
	update(t, c, false)
	if err := c.Key(true, 0xffe1); err != nil { // Shift down, never released
		t.Fatal(err)
	}
	if err := c.Pointer(50, 60, 1); err != nil {
		t.Fatal(err)
	}
	update(t, c, true) // the click paints a mark
	if x, y, b := r.b.PointerState(); x != 50 || y != 60 || b != 1 {
		t.Fatalf("pointer = %d,%d buttons %d", x, y, b)
	}
	_ = conn.Close()
	waitFor(t, func() bool {
		keys := r.b.Keys()
		_, _, b := r.b.PointerState()
		return len(keys) == 2 && !keys[1].Down && keys[1].Keysym == 0xffe1 && b == 0
	}, "held key and button were not released")
}

func TestViewOnlyHost(t *testing.T) {
	r := newRig(t, 200, 200, HostConfig{ViewOnly: true})
	c, _ := r.view(-1)
	update(t, c, false)
	_ = c.Key(true, 0x61)
	_ = c.Pointer(10, 10, 1)
	_ = c.SendClipboard("nope")
	r.b.Fill(rfb.Rect{W: 10, H: 10}, 0x123456)
	update(t, c, true) // input ahead of this request has been read
	if len(r.b.Keys()) != 0 || r.b.ClipboardText() != "" {
		t.Fatal("view-only host accepted input")
	}
	if _, _, b := r.b.PointerState(); b != 0 {
		t.Fatal("view-only host accepted a click")
	}
}

func TestResizeFollows(t *testing.T) {
	r := newRig(t, 320, 200, HostConfig{})
	c, _ := r.view(-1)
	update(t, c, false)
	r.b.Resize(500, 300)
	info := update(t, c, true)
	if !info.Resized || c.W != 500 || c.H != 300 {
		t.Fatalf("resize not announced: %+v %dx%d", info, c.W, c.H)
	}
	update(t, c, false)
	if at, ok := sameRGB(c.Pix, r.screen()); !ok {
		t.Fatalf("after resize differs at pixel %d", at)
	}
}

func TestClipboardBothWays(t *testing.T) {
	r := newRig(t, 100, 100, HostConfig{})
	c, _ := r.view(-1)
	update(t, c, false)
	if err := c.SendClipboard("viewer → host ✓"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return r.b.ClipboardText() == "viewer → host ✓" }, "host clipboard not set")

	r.b.CopyOnHost("host → viewer ✓")
	// The announcement, the client's request and the text arrive
	// between updates.
	deadline := time.Now().Add(5 * time.Second)
	for c.Clipboard != "host → viewer ✓" {
		if time.Now().After(deadline) {
			t.Fatalf("viewer clipboard = %q", c.Clipboard)
		}
		r.b.Fill(rfb.Rect{W: 4, H: 4}, uint32(time.Now().UnixNano()))
		update(t, c, true)
	}
}

func TestHostPointerIsReported(t *testing.T) {
	r := newRig(t, 200, 200, HostConfig{})
	c, _ := r.view(-1)
	update(t, c, false)
	r.b.MoveHostPointer(123, 45)
	update(t, c, true)
	if c.HostPointer == nil || *c.HostPointer != [2]int{123, 45} {
		t.Fatalf("host pointer = %v", c.HostPointer)
	}
}

func TestTwoViewersAndIdleCapture(t *testing.T) {
	r := newRig(t, 256, 256, HostConfig{})
	a, connA := r.view(-1)
	b, connB := r.view(-1, rfb.EncZRLE)
	update(t, a, false)
	update(t, b, false)
	r.b.Fill(rfb.Rect{X: 70, Y: 70, W: 100, H: 100}, 0x00aa55)
	update(t, a, true)
	update(t, b, true)
	want := r.screen()
	for name, c := range map[string]*rfb.Client{"a": a, "b": b} {
		if at, ok := sameRGB(c.Pix, want); !ok {
			t.Fatalf("viewer %s differs at pixel %d", name, at)
		}
	}
	if r.h.Viewers() != 2 {
		t.Fatalf("viewers = %d", r.h.Viewers())
	}
	_ = connA.Close()
	_ = connB.Close()
	waitFor(t, func() bool { return r.h.Viewers() == 0 }, "viewers did not leave")
	// With nobody watching, changes must not cost a capture.
	before := r.b.Grabs()
	for i := 0; i < 5; i++ {
		r.b.Fill(rfb.Rect{W: 50, H: 50}, uint32(i))
		time.Sleep(30 * time.Millisecond)
	}
	if got := r.b.Grabs(); got != before {
		t.Fatalf("%d captures were made with no viewer", got-before)
	}
}

func TestPasswordProtectedHost(t *testing.T) {
	r := newRig(t, 64, 64, HostConfig{Password: "hunter22"})
	c, _ := r.view(-1)
	update(t, c, false)
	if !bytes.Equal(c.Pix[:3], r.screen()[:3]) {
		t.Fatal("no picture after login")
	}
}

func waitFor(t *testing.T, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal(msg)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
