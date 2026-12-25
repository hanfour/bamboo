// SPDX-License-Identifier: Apache-2.0

//go:build linux

package screen

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hanfour/bamboo/clients/core/rfb"
)

// startXvfb runs a private X server and returns its display name. The
// test is skipped where Xvfb is not installed.
func startXvfb(t *testing.T, size string) string {
	t.Helper()
	bin, err := exec.LookPath("Xvfb")
	if err != nil {
		t.Skip("Xvfb is not installed")
	}
	for n := 90; n < 140; n++ {
		display := fmt.Sprintf(":%d", n)
		if _, err := os.Stat(fmt.Sprintf("/tmp/.X11-unix/X%d", n)); err == nil {
			continue
		}
		cmd := exec.Command(bin, display, "-screen", "0", size+"x24", "-nolisten", "tcp", "-ac")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			// A killed server leaves its socket and lock behind, and
			// enough of those use up the numbers tried above.
			_ = os.Remove(fmt.Sprintf("/tmp/.X11-unix/X%d", n))
			_ = os.Remove(fmt.Sprintf("/tmp/.X%d-lock", n))
		})
		for i := 0; i < 100; i++ {
			if _, err := os.Stat(fmt.Sprintf("/tmp/.X11-unix/X%d", n)); err == nil {
				return display
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("Xvfb did not start")
	}
	t.Fatal("no free display number")
	return ""
}

func xrun(t *testing.T, display, name string, args ...string) string {
	t.Helper()
	bin, err := exec.LookPath(name)
	if err != nil {
		t.Skipf("%s is not installed", name)
	}
	cmd := exec.Command(bin, args...)
	cmd.Env = append(os.Environ(), "DISPLAY="+display)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v: %s", name, args, err, out)
	}
	return string(out)
}

type x11Rig struct {
	t       *testing.T
	display string
	c       *rfb.Client
	host    *Host
}

func newX11Rig(t *testing.T, size string) *x11Rig {
	t.Helper()
	display := startXvfb(t, size)
	b, err := OpenDisplay(display, "")
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	h := NewHost(b, HostConfig{Name: "xvfb"})
	done := make(chan struct{})
	go func() { _ = h.Run(ctx); close(done) }()
	t.Cleanup(func() { stop(); <-done; _ = b.Close() })

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err == nil {
			_ = h.ServeConn(ctx, conn, "test")
		}
	}()
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(60 * time.Second))
	c, err := rfb.NewClient(conn, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.SetEncodings(-1); err != nil {
		t.Fatal(err)
	}
	return &x11Rig{t: t, display: display, c: c, host: h}
}

// settle reads updates until the screen satisfies cond.
func (r *x11Rig) settle(cond func() bool, msg string) {
	r.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	first := true
	for {
		// Poke the display so an update is always on its way.
		if !first {
			xrun(r.t, r.display, "xsetroot", "-solid", fmt.Sprintf("#%06x", time.Now().UnixNano()&0xffffff))
		}
		update(r.t, r.c, !first)
		first = false
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			r.t.Fatal(msg)
		}
	}
}

func (r *x11Rig) pixel(x, y int) uint32 {
	o := (y*r.c.W + x) * 4
	return uint32(r.c.Pix[o+2])<<16 | uint32(r.c.Pix[o+1])<<8 | uint32(r.c.Pix[o])
}

func TestX11CaptureMatchesTheDisplay(t *testing.T) {
	r := newX11Rig(t, "800x600")
	if r.c.W != 800 || r.c.H != 600 {
		t.Fatalf("size %dx%d", r.c.W, r.c.H)
	}
	xrun(t, r.display, "xsetroot", "-solid", "#1a2b3c")
	update(t, r.c, false)
	if r.pixel(5, 5) != 0x1a2b3c || r.pixel(799, 599) != 0x1a2b3c {
		t.Fatalf("first frame pixels = %06x %06x", r.pixel(5, 5), r.pixel(799, 599))
	}
	xrun(t, r.display, "xsetroot", "-solid", "#c0ffee")
	// The change is the next thing the display reports; an update
	// that carries only the cursor may come first.
	for i := 0; r.pixel(400, 300) != 0xc0ffee; i++ {
		if i == 5 {
			t.Fatalf("after the change pixel = %06x", r.pixel(400, 300))
		}
		update(t, r.c, true)
	}
	if r.c.Cursor == nil {
		t.Fatal("no cursor image from the X server")
	}
}

func TestX11PointerAndButtons(t *testing.T) {
	r := newX11Rig(t, "640x480")
	update(t, r.c, false)
	if err := r.c.Pointer(321, 123, 0); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		out := xrun(t, r.display, "xdotool", "getmouselocation")
		if strings.Contains(out, "x:321 y:123") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("pointer is at %q", out)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// typeKeys sends each keysym as a press and release, with Shift held
// the way a real keyboard would for the given characters.
func (r *x11Rig) typeKeys(syms ...uint32) {
	for _, ks := range syms {
		if err := r.c.Key(true, ks); err != nil {
			r.t.Fatal(err)
		}
		if err := r.c.Key(false, ks); err != nil {
			r.t.Fatal(err)
		}
	}
}

func TestX11KeyboardTypesWhatTheViewerMeans(t *testing.T) {
	if _, err := exec.LookPath("xterm"); err != nil {
		t.Skip("xterm is not installed")
	}
	r := newX11Rig(t, "640x480")
	out := filepath.Join(t.TempDir(), "typed.txt")
	term := exec.Command("xterm", "-u8", "-geometry", "80x24+0+0", "-e", "sh", "-c", "cat > "+out)
	term.Env = append(os.Environ(), "DISPLAY="+r.display, "LC_ALL=C.UTF-8")
	if err := term.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = term.Process.Kill(); _ = term.Wait() })
	// Wait for the window, then put the pointer over it for focus.
	deadline := time.Now().Add(10 * time.Second)
	for {
		cmd := exec.Command("xdotool", "search", "--class", "xterm")
		cmd.Env = append(os.Environ(), "DISPLAY="+r.display)
		if o, err := cmd.Output(); err == nil && len(bytes.TrimSpace(o)) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Skip("xterm window did not appear (xdotool missing?)")
		}
		time.Sleep(50 * time.Millisecond)
	}
	update(t, r.c, false)
	_ = r.c.Pointer(100, 100, 0)
	time.Sleep(300 * time.Millisecond)

	// Lower case and digits come from unshifted keys.
	want := "hello42"
	for _, ch := range want {
		r.typeKeys(uint32(ch))
	}
	// A viewer with Caps Lock sends capitals without Shift; the host
	// must add Shift itself.
	r.typeKeys('O', 'K')
	want += "OK"
	// A viewer holding Shift sends the shifted symbol.
	_ = r.c.Key(true, ksShiftL)
	r.typeKeys('!', '@')
	_ = r.c.Key(false, ksShiftL)
	want += "!@"
	// Shift is held but the symbol sits on an unshifted key of this
	// layout, as happens when the two keyboards differ.
	_ = r.c.Key(true, ksShiftL)
	r.typeKeys('/')
	_ = r.c.Key(false, ksShiftL)
	want += "/"
	// Symbols the layout does not have at all.
	r.typeKeys(0x01000000+'漢', 0x20ac) // 漢 as Unicode keysym, EuroSign
	want += "漢€"
	r.typeKeys(0xff0d) // Return
	want += "\n"
	r.typeKeys(0xffe3) // settle: a lone Control press
	_ = r.c.Key(true, 0xffe3)
	r.typeKeys('d') // Ctrl-D ends cat
	_ = r.c.Key(false, 0xffe3)

	deadline = time.Now().Add(10 * time.Second)
	for {
		got, _ := os.ReadFile(out)
		if string(got) == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("typed %q, want %q", got, want)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestX11Clipboard(t *testing.T) {
	if _, err := exec.LookPath("xclip"); err != nil {
		t.Skip("xclip is not installed")
	}
	r := newX11Rig(t, "320x240")
	update(t, r.c, false)
	const fromViewer = "viewer 剪貼簿 → host"
	if err := r.c.SendClipboard(fromViewer); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		cmd := exec.Command("xclip", "-o", "-selection", "clipboard")
		cmd.Env = append(os.Environ(), "DISPLAY="+r.display)
		got, _ := cmd.Output()
		if string(got) == fromViewer {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("host clipboard = %q", got)
		}
		time.Sleep(50 * time.Millisecond)
	}

	const fromHost = "host 剪貼簿 → viewer"
	cmd := exec.Command("xclip", "-i", "-selection", "clipboard")
	cmd.Env = append(os.Environ(), "DISPLAY="+r.display)
	cmd.Stdin = strings.NewReader(fromHost)
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	r.settle(func() bool { return r.c.Clipboard == fromHost }, "viewer never received the host clipboard")
}

func TestX11DraggedWindowIsCopied(t *testing.T) {
	for _, tool := range []string{"xterm", "xdotool"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed", tool)
		}
	}
	r := newX11Rig(t, "1024x768")
	xrun(t, r.display, "xsetroot", "-solid", "#224466")
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	term := exec.CommandContext(ctx, "xterm", "-geometry", "60x20+100+100", "-e", "sh", "-c",
		"for i in $(seq 1 40); do echo line $i of some text that fills the row $((i*7919)); done; sleep 60")
	term.Env = append(os.Environ(), "DISPLAY="+r.display)
	if err := term.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { stop(); _ = term.Wait() }()

	var id string
	for i := 0; id == ""; i++ {
		if i == 50 {
			t.Fatal("the terminal window never appeared")
		}
		time.Sleep(100 * time.Millisecond)
		search := exec.Command("xdotool", "search", "--onlyvisible", "--class", "xterm")
		search.Env = append(os.Environ(), "DISPLAY="+r.display)
		out, _ := search.Output()
		id = strings.TrimSpace(strings.Split(string(out), "\n")[0])
	}
	time.Sleep(500 * time.Millisecond) // let the text be drawn

	truth, err := OpenDisplay(r.display, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = truth.Close() }()
	exact := func() bool {
		pix, stride, err := truth.Grab(rfb.Rect{W: 1024, H: 768})
		if err != nil {
			t.Fatal(err)
		}
		for y := 0; y < 768; y++ {
			for x := 0; x < 1024; x++ {
				a, b := pix[y*stride+x*4:], r.c.Pix[(y*1024+x)*4:]
				if a[0] != b[0] || a[1] != b[1] || a[2] != b[2] {
					return false
				}
			}
		}
		return true
	}
	if err := r.c.SetEncodings(-1, rfb.EncTight, rfb.EncCopyRect); err != nil {
		t.Fatal(err)
	}
	update(t, r.c, false)
	copies := 0
	follow := func(msg string) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for !exact() {
			if time.Now().After(deadline) {
				t.Fatal(msg)
			}
			copies += update(t, r.c, true).Copies
		}
	}
	follow("first picture never matched the display")
	for _, to := range [][2]string{{"180", "140"}, {"90", "260"}, {"300", "250"}, {"310", "40"}} {
		xrun(t, r.display, "xdotool", "windowmove", "--sync", id, to[0], to[1])
		follow("after moving the window to " + to[0] + "," + to[1] + " the picture differs")
	}
	t.Logf("4 window moves, %d sent as copies", copies)
	if copies < 3 {
		t.Fatalf("only %d of 4 window moves were sent as copies", copies)
	}
}

func TestX11ListsItsMonitor(t *testing.T) {
	// Xvfb has one monitor and ignores xrandr --setmonitor, so this
	// only checks that the list is read; the cropping is tested
	// with a made-up layout in monitor_test.go.
	display := startXvfb(t, "1024x400")
	b, err := OpenDisplay(display, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()
	list, err := b.(MonitorLister).Monitors()
	if err != nil || len(list) != 1 || list[0].Name == "" || list[0].Rect != (rfb.Rect{W: 1024, H: 400}) {
		t.Fatalf("monitors = %+v, %v", list, err)
	}
	one, err := OneMonitor(b, list[0].Name)
	if err != nil {
		t.Fatal(err)
	}
	if w, h := one.Size(); w != 1024 || h != 400 {
		t.Fatalf("size %dx%d", w, h)
	}
	if _, err := OneMonitor(b, "2"); err == nil || !strings.Contains(err.Error(), "1 ("+list[0].Name+")") {
		t.Fatalf("a missing monitor gave %v", err)
	}
}

func TestX11HostEndsWhenTheServerExits(t *testing.T) {
	bin, err := exec.LookPath("Xvfb")
	if err != nil {
		t.Skip("Xvfb is not installed")
	}
	// Started here, not with startXvfb: this test stops the server.
	var display string
	var srv *exec.Cmd
	for n := 140; n < 160 && display == ""; n++ {
		if _, err := os.Stat(fmt.Sprintf("/tmp/.X11-unix/X%d", n)); err == nil {
			continue
		}
		srv = exec.Command(bin, fmt.Sprintf(":%d", n), "-screen", "0", "320x240x24", "-nolisten", "tcp", "-ac")
		if err := srv.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = srv.Process.Kill()
			_ = srv.Wait()
			_ = os.Remove(fmt.Sprintf("/tmp/.X11-unix/X%d", n))
			_ = os.Remove(fmt.Sprintf("/tmp/.X%d-lock", n))
		})
		for i := 0; i < 100 && display == ""; i++ {
			if _, err := os.Stat(fmt.Sprintf("/tmp/.X11-unix/X%d", n)); err == nil {
				display = fmt.Sprintf(":%d", n)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	if display == "" {
		t.Fatal("no X server could be started")
	}
	b, err := OpenDisplay(display, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()
	h := NewHost(b, HostConfig{})
	done := make(chan error, 1)
	go func() { done <- h.Run(context.Background()) }()
	time.Sleep(200 * time.Millisecond)

	// Nobody is watching, so nothing is being captured; the host
	// must still notice.
	_ = srv.Process.Kill()
	select {
	case err := <-done:
		if !errors.Is(err, ErrDisplayGone) {
			t.Fatalf("Run ended with %v, want ErrDisplayGone", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the host kept running after the X server exited")
	}
}
