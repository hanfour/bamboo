// SPDX-License-Identifier: Apache-2.0

//go:build linux

package screen

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hanfour/bamboo/clients/core/rfb"
)

// swayRig is a private headless sway with a host and one viewer on
// it.
type swayRig struct {
	t      *testing.T
	env    []string
	socket string
	b      Backend
	c      *rfb.Client
	host   *Host
	// done is closed when the host loop ends; hostErr is its result.
	done    chan struct{}
	hostErr error
	sway    *exec.Cmd
}

// startSway runs sway on a headless output of the given size and
// returns the environment its clients need. The test is skipped where
// sway is not installed.
func startSway(t *testing.T, size string) (env []string, socket string, cmd *exec.Cmd) {
	t.Helper()
	bin, err := exec.LookPath("sway")
	if err != nil {
		t.Skip("sway is not installed")
	}
	// A unix socket path is short; the usual temporary directory of
	// a test can be too deep.
	dir, err := os.MkdirTemp("", "bamboo-sway")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	conf := filepath.Join(dir, "config")
	text := "output HEADLESS-1 mode " + size + "\noutput * bg #1a2b3c solid_color\ndefault_border none\n"
	if err := os.WriteFile(conf, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case "WAYLAND_DISPLAY", "DISPLAY", "SWAYSOCK", "XDG_RUNTIME_DIR", "WLR_BACKENDS", "LC_ALL":
		default:
			env = append(env, kv)
		}
	}
	env = append(env, "XDG_RUNTIME_DIR="+dir, "LC_ALL=C.UTF-8")
	cmd = exec.Command(bin, "-c", conf)
	cmd.Env = append(append([]string(nil), env...),
		"WLR_BACKENDS=headless", "WLR_RENDERER=pixman", "WLR_LIBINPUT_NO_DEVICES=1", "LIBSEAT_BACKEND=noop")
	var log bytes.Buffer
	cmd.Stderr = &log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	deadline := time.Now().Add(10 * time.Second)
	for {
		socks, _ := filepath.Glob(filepath.Join(dir, "wayland-*"))
		ipc, _ := filepath.Glob(filepath.Join(dir, "sway-ipc.*.sock"))
		for _, s := range socks {
			if !strings.HasSuffix(s, ".lock") && len(ipc) > 0 {
				env = append(env, "WAYLAND_DISPLAY="+filepath.Base(s), "SWAYSOCK="+ipc[0])
				return env, s, cmd
			}
		}
		if time.Now().After(deadline) {
			t.Skipf("sway did not start: %s", log.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func newSwayRig(t *testing.T, size string) *swayRig {
	t.Helper()
	env, socket, sway := startSway(t, size)
	b, err := OpenDisplay("wayland:"+socket, "")
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	r := &swayRig{t: t, env: env, socket: socket, b: b, sway: sway, done: make(chan struct{})}
	r.host = NewHost(b, HostConfig{Name: "sway"})
	go func() { r.hostErr = r.host.Run(ctx); close(r.done) }()
	t.Cleanup(func() { stop(); <-r.done; _ = b.Close() })

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err == nil {
			_ = r.host.ServeConn(ctx, conn, "test")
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
	r.c = c
	return r
}

// run runs a client of the compositor and returns its output. The
// test is skipped where the program is not installed.
func (r *swayRig) run(stdin string, name string, args ...string) []byte {
	r.t.Helper()
	bin, err := exec.LookPath(name)
	if err != nil {
		r.t.Skipf("%s is not installed", name)
	}
	cmd := exec.Command(bin, args...)
	cmd.Env = r.env
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		r.t.Fatalf("%s %v: %v: %s", name, args, err, stderr.String())
	}
	return out
}

// terminal starts foot running script and waits for its window. The
// window covers the whole output and has the keyboard.
func (r *swayRig) terminal(script string) {
	r.t.Helper()
	bin, err := exec.LookPath("foot")
	if err != nil {
		r.t.Skip("foot is not installed")
	}
	cmd := exec.Command(bin, "sh", "-c", script)
	cmd.Env = r.env
	if err := cmd.Start(); err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	deadline := time.Now().Add(10 * time.Second)
	for !bytes.Contains(r.run("", "swaymsg", "-t", "get_tree"), []byte(`"app_id": "foot"`)) {
		if time.Now().After(deadline) {
			r.t.Fatal("the terminal window did not appear")
		}
		time.Sleep(50 * time.Millisecond)
	}
	// Let the terminal draw and start the script.
	time.Sleep(500 * time.Millisecond)
}

// grim captures the output with the reference tool, pointer
// included, as BGRX.
func (r *swayRig) grim() (pix []byte, w, h int) {
	r.t.Helper()
	out := r.run("", "grim", "-c", "-t", "ppm", "-")
	// The header is three lines: "P6", the size, the largest value.
	parts := bytes.SplitN(out, []byte("\n"), 4)
	if len(parts) != 4 || string(parts[0]) != "P6" || string(parts[2]) != "255" {
		r.t.Fatalf("grim output is not a PPM: %q", out[:min(len(out), 20)])
	}
	if _, err := fmt.Sscan(string(parts[1]), &w, &h); err != nil || len(parts[3]) != w*h*3 {
		r.t.Fatalf("grim output: size %q, %d bytes of pixels", parts[1], len(parts[3]))
	}
	rgb := parts[3]
	pix = make([]byte, w*h*4)
	for i := 0; i < w*h; i++ {
		pix[i*4], pix[i*4+1], pix[i*4+2] = rgb[i*3+2], rgb[i*3+1], rgb[i*3]
	}
	return pix, w, h
}

// awaitFile waits until the file holds what want accepts.
func awaitFile(t *testing.T, path string, want func(string) bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		got, _ := os.ReadFile(path)
		if want(string(got)) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s holds %q", filepath.Base(path), got)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (r *swayRig) typeKeys(syms ...uint32) {
	for _, ks := range syms {
		if err := r.c.Key(true, ks); err != nil {
			r.t.Fatal(err)
		}
		if err := r.c.Key(false, ks); err != nil {
			r.t.Fatal(err)
		}
	}
}

func TestWaylandCaptureMatchesGrim(t *testing.T) {
	r := newSwayRig(t, "800x600")
	if r.c.W != 800 || r.c.H != 600 {
		t.Fatalf("size %dx%d", r.c.W, r.c.H)
	}
	r.terminal("printf 'bamboo \\033[41m red \\033[42m green \\033[0m\\n'; sleep 60")
	// Put the pointer on the picture so both captures include it.
	if err := r.c.Pointer(300, 200, 0); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	update(t, r.c, false)
	want, w, h := r.grim()
	if w != r.c.W || h != r.c.H {
		t.Fatalf("grim captured %dx%d", w, h)
	}
	if at, ok := sameRGB(r.c.Pix, want); !ok {
		t.Fatalf("capture differs from grim at pixel %d,%d", at%w, at/w)
	}
	// The picture is not one flat colour: the terminal drew text.
	colours := map[[3]byte]bool{}
	for i := 0; i < len(want); i += 4 {
		colours[[3]byte{want[i], want[i+1], want[i+2]}] = true
	}
	if len(colours) < 4 {
		t.Fatalf("the reference picture has only %d colours", len(colours))
	}
	if uid, _, ok := r.b.(SessionOwner).Owner(); !ok || uid != os.Getuid() {
		t.Fatalf("owner = %d, %v", uid, ok)
	}
}

func TestWaylandDamageDrivesIncrementalUpdates(t *testing.T) {
	r := newSwayRig(t, "800x600")
	r.terminal("cat")
	update(t, r.c, false)
	// One character in the terminal changes one small area.
	r.typeKeys('x')
	var info rfb.UpdateInfo
	for i := 0; info.Area == 0; i++ {
		if i == 5 {
			t.Fatal("no update followed the change")
		}
		info = update(t, r.c, true)
	}
	if info.Area > 4*rfb.TileSize*rfb.TileSize {
		t.Fatalf("update redrew %d pixels for one typed character", info.Area)
	}
	time.Sleep(200 * time.Millisecond)
	want, w, _ := r.grim()
	// Whatever is still on its way arrives with the next request.
	for i := 0; ; i++ {
		at, ok := sameRGB(r.c.Pix, want)
		if ok {
			break
		}
		if i == 5 {
			t.Fatalf("picture differs from grim at pixel %d,%d", at%w, at/w)
		}
		_ = r.c.Pointer(10+i, 500, 0)
		update(t, r.c, true)
		time.Sleep(100 * time.Millisecond)
		want, _, _ = r.grim()
	}
}

func TestWaylandPointerButtonsAndWheel(t *testing.T) {
	r := newSwayRig(t, "640x480")
	out := filepath.Join(t.TempDir(), "mouse.txt")
	// The terminal reports mouse buttons with pixel positions.
	r.terminal("stty raw -echo; printf '\\033[?1000h\\033[?1016h'; cat > " + out)
	update(t, r.c, false)
	steps := []struct {
		x, y    int
		buttons uint8
	}{
		{321, 123, 0}, {321, 123, 1}, {321, 123, 0}, // left click
		{100, 200, 4}, {100, 200, 0}, // right click
		{100, 200, 8}, {100, 200, 0}, // wheel up
		{100, 200, 16}, {100, 200, 0}, // wheel down
	}
	for _, s := range steps {
		if err := r.c.Pointer(s.x, s.y, s.buttons); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{
		// The terminal counts pixels from one.
		"\x1b[<0;322;124M", "\x1b[<0;322;124m",
		"\x1b[<2;101;201M", "\x1b[<2;101;201m",
		"\x1b[<64;101;201M", "\x1b[<65;101;201M",
	}
	awaitFile(t, out, func(got string) bool {
		at := 0
		for _, w := range want {
			i := strings.Index(got[at:], w)
			if i < 0 {
				return false
			}
			at += i + len(w)
		}
		return true
	})
	if x, y, ok := r.b.PointerPos(); !ok || x != 100 || y != 200 {
		t.Fatalf("pointer position %d,%d %v", x, y, ok)
	}
}

func TestWaylandKeyboardTypesWhatTheViewerMeans(t *testing.T) {
	r := newSwayRig(t, "640x480")
	out := filepath.Join(t.TempDir(), "typed.txt")
	r.terminal("cat > " + out)
	update(t, r.c, false)

	// Lower case and digits come from unshifted keys.
	want := "hello42"
	for _, ch := range want {
		r.typeKeys(uint32(ch))
	}
	// A viewer with Caps Lock sends capitals without Shift.
	r.typeKeys('O', 'K')
	want += "OK"
	// A viewer holding Shift sends the shifted symbol.
	_ = r.c.Key(true, ksShiftL)
	r.typeKeys('!', '@', 'Q')
	_ = r.c.Key(false, ksShiftL)
	want += "!@Q"
	// Shift is held but the symbol sits on an unshifted key of the
	// host's layout, as happens when the two keyboards differ.
	_ = r.c.Key(true, ksShiftL)
	r.typeKeys('/')
	_ = r.c.Key(false, ksShiftL)
	want += "/"
	// Symbols the layout does not have at all.
	r.typeKeys(0x01000000+'漢', 0x20ac, 0x01000000+0x1f600) // 漢, EuroSign, an emoji
	want += "漢€\U0001F600"
	r.typeKeys(' ', 0xff09, 'z', 0xff08, 0xff0d) // space, Tab, z, BackSpace, Return
	want += " \t\n"
	_ = r.c.Key(true, 0xffe3)
	r.typeKeys('d') // Ctrl-D ends cat
	_ = r.c.Key(false, 0xffe3)
	awaitFile(t, out, func(got string) bool { return got == want })
}

func TestWaylandControlCInterrupts(t *testing.T) {
	r := newSwayRig(t, "640x480")
	out := filepath.Join(t.TempDir(), "sig.txt")
	r.terminal("trap 'echo interrupted > " + out + "; exit 0' INT; while :; do sleep 0.1; done")
	update(t, r.c, false)
	_ = r.c.Key(true, 0xffe3)
	r.typeKeys('c')
	_ = r.c.Key(false, 0xffe3)
	awaitFile(t, out, func(got string) bool { return got == "interrupted\n" })
}

func TestWaylandClipboard(t *testing.T) {
	if _, err := exec.LookPath("wl-paste"); err != nil {
		t.Skip("wl-clipboard is not installed")
	}
	r := newSwayRig(t, "320x240")
	update(t, r.c, false)
	const fromViewer = "viewer 剪貼簿 → host"
	if err := r.c.SendClipboard(fromViewer); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		cmd := exec.Command("wl-paste", "--no-newline")
		cmd.Env = r.env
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
	// wl-copy stays behind to serve the selection; --foreground
	// keeps it a child that can be stopped.
	cp := exec.Command("wl-copy", "--foreground")
	cp.Env = r.env
	cp.Stdin = strings.NewReader(fromHost)
	if err := cp.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cp.Process.Kill(); _ = cp.Wait() })
	deadline = time.Now().Add(10 * time.Second)
	for i := 0; r.c.Clipboard != fromHost; i++ {
		if time.Now().After(deadline) {
			t.Fatalf("viewer clipboard = %q", r.c.Clipboard)
		}
		// Move the pointer so an update is always on its way.
		_ = r.c.Pointer(20+i%50, 20, 0)
		update(t, r.c, true)
	}
}

func TestWaylandResizeAndCompositorExit(t *testing.T) {
	r := newSwayRig(t, "800x600")
	update(t, r.c, false)
	r.run("", "swaymsg", "output", "HEADLESS-1", "mode", "1024x768")
	deadline := time.Now().Add(10 * time.Second)
	for i := 0; r.c.W != 1024 || r.c.H != 768; i++ {
		if time.Now().After(deadline) {
			t.Fatalf("viewer still sees %dx%d", r.c.W, r.c.H)
		}
		_ = r.c.Pointer(20+i%50, 20, 0)
		update(t, r.c, true)
	}
	if w, h := r.b.Size(); w != 1024 || h != 768 {
		t.Fatalf("backend size %dx%d", w, h)
	}
	time.Sleep(300 * time.Millisecond)
	update(t, r.c, false)
	// The last pointer move may have landed between two frames of
	// the compositor, where its damage answers no request. The
	// backend looks again shortly after, and each request for the
	// whole picture is answered from a new capture, so the picture
	// becomes exact within a few tries.
	deadline = time.Now().Add(6 * time.Second)
	for {
		want, w, _ := r.grim()
		at, ok := sameRGB(r.c.Pix, want)
		if ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after the resize the capture differs from grim at pixel %d,%d", at%w, at/w)
		}
		time.Sleep(300 * time.Millisecond)
		update(t, r.c, false)
	}

	// When the compositor goes away the host loop ends with an
	// error, which is what makes the caller look for a display again.
	_ = r.sway.Process.Kill()
	go func() {
		// The viewer keeps asking, as a real one does.
		for r.c.Request(true) == nil {
			time.Sleep(50 * time.Millisecond)
		}
	}()
	select {
	case <-r.done:
		if r.hostErr == nil {
			t.Fatal("the host loop ended without an error")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the host loop did not end when the compositor exited")
	}
}

func TestWaylandIdleCaptureStopsAndRestarts(t *testing.T) {
	_, socket, _ := startSway(t, "320x240")
	b, err := openWayland(socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	wb := b.(*wayland)
	full := rfb.Rect{W: 320, H: 240}
	if _, _, err := b.Grab(full); err != nil {
		t.Fatal(err)
	}
	waitRunning := func(want bool) {
		t.Helper()
		deadline := time.Now().Add(wlIdleAfter + 5*time.Second)
		for {
			wb.mu.Lock()
			running := wb.running
			wb.mu.Unlock()
			if running == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("capture running = %v", running)
			}
			// Changes on the output are what make frames arrive.
			b.Pointer(int(time.Now().UnixMilli()/50%300), 100, 0)
			time.Sleep(50 * time.Millisecond)
		}
	}
	waitRunning(false)
	// The first Grab after a pause has nothing fresh and says so.
	if _, _, err := b.Grab(full); !errors.Is(err, ErrRetry) {
		t.Fatalf("Grab while paused: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		<-b.Notify()
		if _, _, err := b.Grab(full); err == nil {
			break
		} else if !errors.Is(err, ErrRetry) || time.Now().After(deadline) {
			t.Fatalf("Grab after the restart: %v", err)
		}
	}
	if ch := b.Poll(); len(ch.Damage) != 1 || ch.Damage[0] != full {
		t.Fatalf("damage after the restart = %v", ch.Damage)
	}
}

func TestXwaylandIsRecognised(t *testing.T) {
	if _, err := exec.LookPath("Xwayland"); err != nil {
		t.Skip("Xwayland is not installed")
	}
	env, _, _ := startSway(t, "320x240")
	r := &swayRig{t: t, env: env}
	// A program started by the compositor has the DISPLAY of its X
	// server.
	out := filepath.Join(t.TempDir(), "display.txt")
	r.run("", "swaymsg", "exec", "echo $DISPLAY > "+out)
	awaitFile(t, out, func(got string) bool { return strings.HasSuffix(got, "\n") })
	raw, _ := os.ReadFile(out)
	display := strings.TrimSpace(string(raw))
	if display == "" {
		t.Skip("this sway runs no X server")
	}
	b, err := openX11(display, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()
	if !isXwayland(b) {
		t.Fatalf("the X server at %s inside sway was not recognised as Xwayland", display)
	}

	xvfb, err := openX11(startXvfb(t, "320x240"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = xvfb.Close() }()
	if isXwayland(xvfb) {
		t.Fatal("Xvfb was taken for Xwayland")
	}
}

func TestWaylandFullGrabChecksThePicture(t *testing.T) {
	_, socket, _ := startSway(t, "320x240")
	b, err := openWayland(socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	wb := b.(*wayland)
	full := rfb.Rect{W: 320, H: 240}
	pix, _, err := b.Grab(full)
	if err != nil {
		t.Fatal(err)
	}
	truth := append([]byte(nil), pix...)
	b.Poll()
	// Spoil a few rows of the picture, as if the compositor had
	// changed them without saying so, and let the picture age.
	wb.mu.Lock()
	for i := 100 * 320 * 4; i < 103*320*4; i++ {
		wb.front[i] ^= 0xff
	}
	wb.lastFrame = time.Now().Add(-2 * wlStaleAfter)
	wb.mu.Unlock()
	if _, _, err := b.Grab(full); err != nil {
		t.Fatal(err)
	}
	var dmg []rfb.Rect
	deadline := time.Now().Add(5 * time.Second)
	for len(dmg) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the spoiled rows were not reported as damage")
		}
		<-b.Notify()
		dmg = b.Poll().Damage
	}
	want := rfb.Rect{Y: 96, W: 320, H: wlDiffBand}
	if len(dmg) != 1 || dmg[0] != want {
		t.Fatalf("damage = %v, want %v", dmg, want)
	}
	pix, _, err = b.Grab(full)
	if err != nil {
		t.Fatal(err)
	}
	if at, ok := sameRGB(pix, truth); !ok {
		t.Fatalf("the picture was not repaired at pixel %d,%d", at%320, at/320)
	}

	// A check may be asked for at any moment, also while a frame is
	// arriving; the compositor must never see a frame used twice.
	for i := 0; i < 400; i++ {
		b.Pointer(i%300, 50+i%100, 0)
		wb.refresh(nil)
		if i%8 == 0 {
			time.Sleep(time.Millisecond)
		}
		b.Poll()
	}
	if err := wb.c.roundTrip(); err != nil {
		t.Fatalf("the compositor ended the connection: %v", err)
	}
}

// fakeCompositor answers the registry with the given globals and
// nothing else, like a compositor without the wlroots protocols.
func fakeCompositor(t *testing.T, globals ...string) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "bamboo-wl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "wayland-9")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		event := func(obj uint32, opcode uint16, m *wlMsg) {
			out := make([]byte, 8, 8+len(m.buf))
			binary.LittleEndian.PutUint32(out, obj)
			binary.LittleEndian.PutUint32(out[4:], uint32(8+len(m.buf))<<16|uint32(opcode))
			_, _ = conn.Write(append(out, m.buf...))
		}
		head := make([]byte, 8)
		for {
			if _, err := io.ReadFull(conn, head); err != nil {
				return
			}
			obj := binary.LittleEndian.Uint32(head)
			word := binary.LittleEndian.Uint32(head[4:])
			body := make([]byte, int(word>>16)-8)
			if len(body) > 0 {
				if _, err := io.ReadFull(conn, body); err != nil {
					return
				}
			}
			if obj != wlDisplayID {
				continue
			}
			id := binary.LittleEndian.Uint32(body)
			switch word & 0xffff {
			case 0: // sync
				event(id, 0, new(wlMsg).uint(0))
			case 1: // get_registry
				for i, g := range globals {
					event(id, 0, new(wlMsg).uint(uint32(i+1)).str(g).uint(1))
				}
			}
		}
	}()
	return path
}

func TestWaylandCompositorWithoutWlrootsProtocols(t *testing.T) {
	// What GNOME and KDE offer, as far as this backend looks.
	path := fakeCompositor(t, "wl_compositor", "wl_shm", "wl_seat", "wl_output", "xdg_wm_base")
	_, err := OpenDisplay("wayland:"+path, "")
	if !errors.Is(err, ErrNoDisplay) {
		t.Fatalf("err = %v, want ErrNoDisplay", err)
	}
	if !strings.Contains(err.Error(), "not supported yet") || !strings.Contains(err.Error(), "PipeWire") {
		t.Fatalf("the error does not say the compositor is unsupported: %v", err)
	}
	if _, err := OpenDisplay("wayland:"+filepath.Join(filepath.Dir(path), "missing"), ""); !errors.Is(err, ErrNoDisplay) {
		t.Fatalf("missing socket: %v", err)
	}
}

func TestWaylandSocketIsFoundFromTheEnvironment(t *testing.T) {
	path := fakeCompositor(t)
	t.Setenv("XDG_RUNTIME_DIR", filepath.Dir(path))
	t.Setenv("WAYLAND_DISPLAY", filepath.Base(path))
	found := findWaylandSockets()
	if len(found) == 0 || found[0] != path {
		t.Fatalf("found %v, want %s first", found, path)
	}
	// A child with the session's environment is how a service that
	// has none of its own finds the socket.
	t.Setenv("WAYLAND_DISPLAY", "")
	child := exec.Command("sleep", "30")
	child.Env = []string{"XDG_RUNTIME_DIR=" + filepath.Dir(path), "WAYLAND_DISPLAY=" + filepath.Base(path)}
	if err := child.Start(); err != nil {
		t.Skip("sleep is not available")
	}
	t.Cleanup(func() { _ = child.Process.Kill(); _ = child.Wait() })
	time.Sleep(100 * time.Millisecond)
	ok := false
	for _, s := range findWaylandSockets() {
		ok = ok || s == path
	}
	if !ok {
		t.Fatalf("the socket of another process's session was not found in %v", findWaylandSockets())
	}
}

func TestWaylandKeymap(t *testing.T) {
	text := wlKeymapText(map[uint32]int{0x20ac: wlDynFirst})
	for _, want := range []string{
		"<K30> = 38;",                   // evdev 30 is the A key
		"key <K30> { [ 0x61, 0x41 ] };", // a, A
		"key <K2> { [ 0x31, 0x21 ] };",  // 1, !
		"key <K28> { [ 0xff0d ] };",     // Return
		fmt.Sprintf("key <K%d> { [ 0x20ac ] };", wlDynFirst),
		"modifier_map Mod4 { <K125>, <K126> };",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("keymap lacks %q", want)
		}
	}
	in := &wlInput{held: map[uint32]int{}, dyn: map[uint32]int{}}
	if code, ok := in.codeFor('a'); !ok || code != 30 {
		t.Fatalf("a -> %d %v", code, ok)
	}
	in.mods = wlModShift
	if code, ok := in.codeFor('A'); !ok || code != 30 {
		t.Fatalf("A with Shift -> %d %v", code, ok)
	}
	if code, ok := in.codeFor(0xff0d); !ok || code != 28 {
		t.Fatalf("Return with Shift -> %d %v", code, ok)
	}
	if m := wlModifier(0xffeb); m != wlModSuper {
		t.Fatalf("Super_L -> %#x", m)
	}
}

func TestWaylandPixelFormats(t *testing.T) {
	want := []byte{0x33, 0x22, 0x11, 0xff}
	cases := map[uint32][]byte{
		wlFmtXRGB8888: {0x33, 0x22, 0x11, 0xff},
		wlFmtXBGR8888: {0x11, 0x22, 0x33, 0x00},
	}
	// Ten bits a channel: the eight-bit value in the top bits.
	word := func(hi, mid, lo uint32) []byte {
		return binary.LittleEndian.AppendUint32(nil, hi<<22|mid<<12|lo<<2)
	}
	cases[wlFmtXRGB2101010] = word(0x11, 0x22, 0x33)
	cases[wlFmtXBGR2101010] = word(0x33, 0x22, 0x11)
	for format, src := range cases {
		got := make([]byte, 4)
		wlConvertRow(got, src, 1, format)
		if !wlFormatOK(format) || !bytes.Equal(got[:3], want[:3]) {
			t.Errorf("format %#x: got % x, want % x", format, got, want)
		}
	}
	if wlFormatOK(0x20203852) { // R8
		t.Error("an 8-bit format was accepted")
	}
}

func TestWaylandSharesOneOutputOfSeveral(t *testing.T) {
	env, socket, _ := startSway(t, "640x480")
	r := &swayRig{t: t, env: env, socket: socket}
	r.run("", "swaymsg", "create_output")
	r.run("", "swaymsg", "output", "HEADLESS-2", "mode", "800x600", "bg", "#c02040", "solid_color")
	time.Sleep(500 * time.Millisecond)

	open := func(which string) Backend {
		t.Helper()
		b, err := OpenDisplay("wayland:"+socket, "")
		if err != nil {
			t.Fatal(err)
		}
		if which == "" {
			t.Cleanup(func() { _ = b.Close() })
			return b
		}
		one, err := OneMonitor(b, which)
		if err != nil {
			_ = b.Close()
			t.Fatalf("monitor %q: %v", which, err)
		}
		t.Cleanup(func() { _ = one.Close() })
		return one
	}
	colour := func(b Backend) [3]byte {
		t.Helper()
		for i := 0; i < 100; i++ {
			pix, _, err := b.Grab(rfb.Rect{X: 300, Y: 300, W: 1, H: 1})
			if err == nil {
				return [3]byte{pix[2], pix[1], pix[0]}
			}
			if !errors.Is(err, ErrRetry) {
				t.Fatal(err)
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatal("no picture arrived")
		return [3]byte{}
	}
	first, second := [3]byte{0x1a, 0x2b, 0x3c}, [3]byte{0xc0, 0x20, 0x40}

	// With no wish, the largest output.
	if b := open(""); sizeOf(b) != [2]int{800, 600} || colour(b) != second {
		t.Errorf("no wish gave %v %v, want the larger output", sizeOf(b), colour(b))
	}
	for which, want := range map[string]struct {
		size   [2]int
		colour [3]byte
	}{
		"1":          {[2]int{640, 480}, first},
		"primary":    {[2]int{640, 480}, first},
		"HEADLESS-1": {[2]int{640, 480}, first},
		"2":          {[2]int{800, 600}, second},
		"HEADLESS-2": {[2]int{800, 600}, second},
	} {
		b := open(which)
		if sizeOf(b) != want.size || colour(b) != want.colour {
			t.Errorf("monitor %q gave %v %v, want %v %v", which, sizeOf(b), colour(b), want.size, want.colour)
		}
	}

	b, err := OpenDisplay("wayland:"+socket, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()
	_, err = OneMonitor(b, "DP-9")
	if err == nil || !strings.Contains(err.Error(), "1 (HEADLESS-1), 2 (HEADLESS-2)") {
		t.Errorf("an unknown monitor gave %v, want the list of monitors", err)
	}
}

func sizeOf(b Backend) [2]int {
	w, h := b.Size()
	return [2]int{w, h}
}
