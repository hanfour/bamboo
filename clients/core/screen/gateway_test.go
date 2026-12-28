// SPDX-License-Identifier: Apache-2.0

package screen

import (
	"context"
	"encoding/json"
	"image/jpeg"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/hanfour/bamboo/clients/core/rfb"
)

func serveGateway(t *testing.T, cfg GatewayConfig) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(NewGateway(cfg))
	t.Cleanup(srv.Close)
	return srv
}

func get(t *testing.T, url, host string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if host != "" {
		req.Host = host
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

// openWS logs in on the gateway's WebSocket and returns the answer
// and, when the login was accepted, the RFB byte stream.
func openWS(t *testing.T, srv *httptest.Server, query string, in login) (status, net.Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	c, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/ws"+query, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	t.Cleanup(func() { _ = c.CloseNow() })
	c.SetReadLimit(8 << 20)
	raw, _ := json.Marshal(in)
	if err := c.Write(ctx, websocket.MessageText, raw); err != nil {
		t.Fatal(err)
	}
	typ, msg, err := c.Read(ctx)
	if err != nil || typ != websocket.MessageText {
		t.Fatalf("status message: type %v, err %v", typ, err)
	}
	var st status
	if err := json.Unmarshal(msg, &st); err != nil {
		t.Fatal(err)
	}
	if !st.OK {
		return st, nil
	}
	return st, websocket.NetConn(ctx, c, websocket.MessageBinary)
}

func firstFrame(t *testing.T, conn net.Conn) *rfb.Client {
	t.Helper()
	c, err := rfb.NewClient(conn, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.SetEncodings(-1, rfb.EncTight, rfb.EncZRLE); err != nil {
		t.Fatal(err)
	}
	if err := c.Request(false); err != nil {
		t.Fatal(err)
	}
	b := c.Image().Bounds()
	for got := 0; got < b.Dx()*b.Dy(); {
		info, err := c.ReadUpdate()
		if err != nil {
			t.Fatal(err)
		}
		got += info.Area
	}
	return c
}

func TestGatewayServesViewerAndInfo(t *testing.T) {
	r := newRig(t, 320, 200, HostConfig{Name: "desk"})
	srv := serveGateway(t, GatewayConfig{Host: r.h, Name: "desk"})

	resp := get(t, srv.URL+"/", "")
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "app.js") {
		t.Fatalf("viewer page: status %d", resp.StatusCode)
	}
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'self'") {
		t.Errorf("Content-Security-Policy = %q", csp)
	}
	for _, f := range []string{"/app.js", "/rfb.js", "/inflate.js", "/keys.js", "/strings.js", "/audio.js", "/audio-worklet.js", "/style.css", "/icon.svg", "/manifest.webmanifest"} {
		if resp := get(t, srv.URL+f, ""); resp.StatusCode != http.StatusOK {
			t.Errorf("%s: status %d", f, resp.StatusCode)
		}
	}

	var info map[string]any
	if err := json.NewDecoder(get(t, srv.URL+"/api/info", "").Body).Decode(&info); err != nil {
		t.Fatal(err)
	}
	if info["sharing"] != true || info["library"] != false || info["width"] != float64(320) {
		t.Errorf("info = %v", info)
	}
}

func TestGatewayRefusesForeignHostHeader(t *testing.T) {
	srv := serveGateway(t, GatewayConfig{Hosts: []string{"desk"}})
	if resp := get(t, srv.URL+"/api/info", "evil.example"); resp.StatusCode != http.StatusForbidden {
		t.Errorf("foreign Host: status %d, want 403", resp.StatusCode)
	}
	if resp := get(t, srv.URL+"/api/info", "desk:54111"); resp.StatusCode != http.StatusOK {
		t.Errorf("configured Host: status %d, want 200", resp.StatusCode)
	}
}

func TestGatewayAllowDecidesWhoGetsIn(t *testing.T) {
	deny := serveGateway(t, GatewayConfig{Allow: func(netip.Addr) (string, bool) { return "", false }})
	if resp := get(t, deny.URL+"/", ""); resp.StatusCode != http.StatusForbidden {
		t.Errorf("denied client: status %d, want 403", resp.StatusCode)
	}
}

func TestGatewayRefusesCrossOriginWebSocket(t *testing.T) {
	r := newRig(t, 64, 64, HostConfig{})
	srv := serveGateway(t, GatewayConfig{Host: r.h})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/ws", &websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": {"http://evil.example"}},
	})
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err == nil {
		_ = c.CloseNow()
		t.Fatal("a page from another origin opened the screen socket")
	}
}

func TestGatewayLocalScreen(t *testing.T) {
	r := newRig(t, 320, 200, HostConfig{})
	srv := serveGateway(t, GatewayConfig{Host: r.h})
	st, conn := openWS(t, srv, "", login{})
	if !st.OK {
		t.Fatalf("status = %+v", st)
	}
	c := firstFrame(t, conn)
	img := c.Image()
	if img.Bounds().Dx() != 320 || img.Bounds().Dy() != 200 {
		t.Fatalf("size = %v", img.Bounds())
	}
	if err := c.Key(true, 'a'); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(r.b.Keys()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the key did not reach the screen")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestGatewayLocalPassword(t *testing.T) {
	r := newRig(t, 64, 64, HostConfig{Password: "hunter22"})
	srv := serveGateway(t, GatewayConfig{Host: r.h, Password: "hunter22"})
	if st, _ := openWS(t, srv, "", login{}); st.OK || st.Error != "auth" || st.Rejected {
		t.Errorf("no password: %+v", st)
	}
	if st, _ := openWS(t, srv, "", login{Password: "wrong"}); st.OK || st.Error != "auth" || !st.Rejected {
		t.Errorf("wrong password: %+v", st)
	}
	st, conn := openWS(t, srv, "", login{Password: "hunter22"})
	if !st.OK {
		t.Fatalf("right password: %+v", st)
	}
	firstFrame(t, conn)
}

func TestGatewayWithoutScreenDeniesLocal(t *testing.T) {
	srv := serveGateway(t, GatewayConfig{Peers: func() []Peer { return nil }})
	if st, _ := openWS(t, srv, "", login{}); st.Error != "denied" {
		t.Errorf("status = %+v", st)
	}
}

// remoteRig is a password-protected screen on a loopback port, and a
// library gateway that knows it as the peer "far".
func remoteRig(t *testing.T) (*rig, *httptest.Server) {
	t.Helper()
	r := newRig(t, 200, 120, HostConfig{Password: "s3cret"})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = ServeRFB(r.ctx, ln, r.h, nil) }()
	srv := serveGateway(t, GatewayConfig{
		Peers: func() []Peer {
			return []Peer{{ID: "p1", Name: "far", IP: "100.64.0.9"}, {ID: "p2", Name: "gone", IP: "100.64.0.10"}}
		},
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr != "100.64.0.9:5900" {
				return nil, &net.OpError{Op: "dial", Err: context.DeadlineExceeded}
			}
			return (&net.Dialer{}).DialContext(ctx, network, ln.Addr().String())
		},
	})
	return r, srv
}

func TestGatewayBridgesToPeer(t *testing.T) {
	r, srv := remoteRig(t)
	if st, _ := openWS(t, srv, "?peer=far", login{}); st.Error != "auth" || st.Rejected {
		t.Errorf("no password: %+v", st)
	}
	if st, _ := openWS(t, srv, "?peer=far", login{Password: "nope"}); st.Error != "auth" || !st.Rejected {
		t.Errorf("wrong password: %+v", st)
	}
	st, conn := openWS(t, srv, "?peer=100.64.0.9", login{Password: "s3cret"})
	if !st.OK {
		t.Fatalf("right password: %+v", st)
	}
	c := firstFrame(t, conn)
	if err := c.Pointer(7, 9, 1); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		x, y, b := r.b.PointerState()
		if x == 7 && y == 9 && b == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the pointer did not reach the peer's screen")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestGatewayBridgeLimits(t *testing.T) {
	_, srv := remoteRig(t)
	cases := map[string]string{
		"?peer=10.0.0.1":            "denied", // not a mesh device
		"?peer=far&port=22":         "denied", // not a screen port
		"?peer=far&port=notanumber": "denied",
		"?peer=gone":                "unreachable",
	}
	for q, want := range cases {
		if st, _ := openWS(t, srv, q, login{}); st.Error != want {
			t.Errorf("%s: %+v, want error %q", q, st, want)
		}
	}
}

func TestGatewayPeerList(t *testing.T) {
	_, srv := remoteRig(t)
	var peers []peerStatus
	if err := json.NewDecoder(get(t, srv.URL+"/api/peers", "").Body).Decode(&peers); err != nil {
		t.Fatal(err)
	}
	if len(peers) != 2 || peers[0].Screen != "vnc" || peers[1].Screen != "" {
		t.Errorf("peers = %+v", peers)
	}
}

func TestServeRFBAllowList(t *testing.T) {
	r := newRig(t, 64, 64, HostConfig{})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = ServeRFB(r.ctx, ln, r.h, func(netip.Addr) (string, bool) { return "", false }) }()
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if n, err := conn.Read(make([]byte, 12)); err == nil {
		t.Fatalf("a refused client was sent %d bytes of greeting", n)
	}
}

func TestGatewayThumbnails(t *testing.T) {
	r, srv := remoteRig(t)
	// The peer asks for a password, so there is no picture to show.
	if resp := get(t, srv.URL+"/api/thumb?peer=far", ""); resp.StatusCode != http.StatusNoContent {
		t.Errorf("protected screen: status %d, want 204", resp.StatusCode)
	}
	if resp := get(t, srv.URL+"/api/thumb?peer=10.9.9.9", ""); resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown device: status %d, want 404", resp.StatusCode)
	}

	open := newRig(t, 1280, 800, HostConfig{})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = ServeRFB(open.ctx, ln, open.h, nil) }()
	lib := serveGateway(t, GatewayConfig{
		Peers: func() []Peer { return []Peer{{ID: "o", Name: "open", IP: "100.64.0.20"}} },
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, ln.Addr().String())
		},
	})
	resp := get(t, lib.URL+"/api/thumb?peer=open", "")
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "image/jpeg" {
		t.Fatalf("open screen: status %d, type %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	img, err := jpeg.Decode(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if b := img.Bounds(); b.Dx() != 426 || b.Dy() != 266 {
		t.Errorf("thumbnail is %v, want 426x266 (a third of 1280x800)", b)
	}
	_ = r
}

func postFile(t *testing.T, url, body string, headers map[string]string) (int, fileResult) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out fileResult
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestGatewayReceivesFiles(t *testing.T) {
	r := newRig(t, 64, 64, HostConfig{Password: "pw"})
	dir := filepath.Join(t.TempDir(), "Downloads")
	srv := serveGateway(t, GatewayConfig{Host: r.h, Password: "pw", Files: dir})
	ok := map[string]string{fileHeader: "1", filePasswordHeader: "pw"}

	if code, _ := postFile(t, srv.URL+"/api/files?name=a.txt", "x", map[string]string{filePasswordHeader: "pw"}); code != http.StatusForbidden {
		t.Errorf("without the header: status %d, want 403", code)
	}
	if code, _ := postFile(t, srv.URL+"/api/files?name=a.txt", "x", map[string]string{fileHeader: "1"}); code != http.StatusUnauthorized {
		t.Errorf("without the password: status %d, want 401", code)
	}
	if code, _ := postFile(t, srv.URL+"/api/files?name=..", "x", ok); code != http.StatusBadRequest {
		t.Errorf("empty name: status %d, want 400", code)
	}

	code, out := postFile(t, srv.URL+"/api/files?name=report.pdf", "first", ok)
	if code != http.StatusOK || out.Name != "report.pdf" || out.Bytes != 5 {
		t.Fatalf("first upload: %d %+v", code, out)
	}
	// The same name again must not replace the first file.
	if _, out = postFile(t, srv.URL+"/api/files?name=report.pdf", "second", ok); out.Name != "report (1).pdf" {
		t.Errorf("second upload saved as %q", out.Name)
	}
	// A name with directories is reduced to its last part.
	if _, out = postFile(t, srv.URL+"/api/files?name=..%2F..%2Fetc%2F.bashrc", "third", ok); out.Name != "bashrc" {
		t.Errorf("path in name saved as %q", out.Name)
	}
	for name, want := range map[string]string{"report.pdf": "first", "report (1).pdf": "second", "bashrc": "third"} {
		got, err := os.ReadFile(filepath.Join(dir, name)) //nolint:gosec // test path
		if err != nil || string(got) != want {
			t.Errorf("%s: %q, %v", name, got, err)
		}
	}
	entries, _ := os.ReadDir(filepath.Dir(dir))
	if len(entries) != 1 {
		t.Errorf("files were written outside the folder: %v", entries)
	}

	// A link planted in the folder cannot lead a file out of it.
	outside := filepath.Join(t.TempDir(), "victim")
	if err := os.Symlink(outside, filepath.Join(dir, "link.txt")); err != nil {
		t.Fatal(err)
	}
	_, out = postFile(t, srv.URL+"/api/files?name=link.txt", "evil", ok)
	if _, err := os.Stat(outside); err == nil {
		t.Fatal("an upload followed a link out of the folder")
	}
	if out.Name != "link (1).txt" {
		t.Errorf("upload over a link saved as %q", out.Name)
	}
}

func TestGatewayFilesOffAndViewOnly(t *testing.T) {
	r := newRig(t, 64, 64, HostConfig{})
	off := serveGateway(t, GatewayConfig{Host: r.h})
	if code, _ := postFile(t, off.URL+"/api/files?name=a", "x", map[string]string{fileHeader: "1"}); code != http.StatusForbidden {
		t.Errorf("no folder: status %d, want 403", code)
	}
	v := newRig(t, 64, 64, HostConfig{ViewOnly: true})
	ro := serveGateway(t, GatewayConfig{Host: v.h, Files: t.TempDir()})
	if code, _ := postFile(t, ro.URL+"/api/files?name=a", "x", map[string]string{fileHeader: "1"}); code != http.StatusForbidden {
		t.Errorf("view-only: status %d, want 403", code)
	}
}

func TestGatewayForwardsFilesToPeer(t *testing.T) {
	r := newRig(t, 64, 64, HostConfig{})
	dir := t.TempDir()
	far := serveGateway(t, GatewayConfig{Host: r.h, Files: dir, Hosts: []string{"100.64.0.9"}})
	farAddr := strings.TrimPrefix(far.URL, "http://")
	lib := serveGateway(t, GatewayConfig{
		Peers: func() []Peer {
			return []Peer{{ID: "f", Name: "far", IP: "100.64.0.9"}, {ID: "v", Name: "plainvnc", IP: "100.64.0.10"}}
		},
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr != "100.64.0.9:54111" {
				return nil, &net.OpError{Op: "dial", Err: context.DeadlineExceeded}
			}
			return (&net.Dialer{}).DialContext(ctx, network, farAddr)
		},
	})
	h := map[string]string{fileHeader: "1"}
	code, out := postFile(t, lib.URL+"/api/files?peer=far&name=notes.txt", "hello over the mesh", h)
	if code != http.StatusOK || out.Name != "notes.txt" {
		t.Fatalf("forwarded upload: %d %+v", code, out)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "notes.txt")); string(got) != "hello over the mesh" { //nolint:gosec // test path
		t.Errorf("file on the peer holds %q", got)
	}
	if code, _ := postFile(t, lib.URL+"/api/files?peer=plainvnc&name=a", "x", h); code != http.StatusBadGateway {
		t.Errorf("peer without a gateway: status %d, want 502", code)
	}
	if code, _ := postFile(t, lib.URL+"/api/files?peer=10.1.1.1&name=a", "x", h); code != http.StatusNotFound {
		t.Errorf("unknown peer: status %d, want 404", code)
	}
}
