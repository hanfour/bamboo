// SPDX-License-Identifier: Apache-2.0

package screen

import (
	"bytes"
	"context"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/hanfour/bamboo/clients/core/rfb"
)

//go:embed web
var webFiles embed.FS

const (
	// RFBPort is the TCP port of the screen: the VNC default, so
	// "vnc://device" works in any viewer without a port.
	RFBPort = 5900
	// WebPort is the TCP port of the web viewer.
	WebPort = 54111

	probeTimeout  = 700 * time.Millisecond
	probeCacheFor = 8 * time.Second
	thumbCacheFor = 20 * time.Second
	thumbTimeout  = 6 * time.Second
	thumbWidth    = 480
	dialTimeout   = 8 * time.Second
	loginTimeout  = 15 * time.Second
	// Remote screens are reached on the VNC port range only, so the
	// bridge cannot be used to reach other services.
	minRemotePort = 5900
	maxRemotePort = 5999
)

// Peer is a mesh device as the viewer lists it.
type Peer struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	IP   string `json:"ip"`
	OS   string `json:"os,omitempty"`
}

// GatewayConfig describes one web endpoint.
//
// A device runs up to two of them. The one on the mesh address shows
// this device's own screen to peers; its Host is set and Peers is nil.
// The one on the loopback address is the local user's viewer; Peers
// lists the devices it may connect to.
type GatewayConfig struct {
	// Host is this device's screen. Nil when it is not shared.
	Host *Host
	// Password protects Host. It is the same password a VNC client
	// is asked for.
	Password string
	// Peers returns the mesh devices the viewer may connect to. Nil
	// disables connecting to other devices.
	Peers func() []Peer
	// Allow decides whether the client at addr may use this endpoint
	// and names it for the log. Nil admits loopback clients only.
	Allow func(addr netip.Addr) (who string, ok bool)
	// Hosts are the names browsers may use for this endpoint, without
	// a port. Requests with another Host header are refused, which
	// stops a hostile web page from reaching the endpoint through
	// DNS rebinding. Loopback names are always accepted.
	Hosts []string
	// Name is this device's name.
	Name string
	// Files is the directory that receives files viewers send to
	// this device's screen. Empty refuses them.
	Files string
	// FilesOwner, when set, is the user and group given to received
	// files.
	FilesOwner *[2]int
	// Audio is the sound of Host's desktop. Nil sends none.
	Audio *AudioSource
	// Dial reaches other devices. Nil means a plain TCP dial.
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
	// Logger receives connection events. Nil means slog.Default.
	Logger *slog.Logger
}

// Gateway serves the web viewer and bridges it to RFB.
type Gateway struct {
	cfg GatewayConfig
	log *slog.Logger
	mux *http.ServeMux

	mu     sync.Mutex
	probes map[string]probe
	thumbs map[string]thumb

	tickets tickets
}

// thumb is a cached small picture of a device's screen. jpeg is nil
// when the device would not show one without a login.
type thumb struct {
	at   time.Time
	jpeg []byte
}

type probe struct {
	at   time.Time
	kind string
}

// NewGateway returns the HTTP handler for cfg.
func NewGateway(cfg GatewayConfig) *Gateway {
	g := &Gateway{cfg: cfg, log: cfg.Logger, mux: http.NewServeMux(), probes: map[string]probe{}, thumbs: map[string]thumb{}}
	if g.log == nil {
		g.log = slog.Default()
	}
	if g.cfg.Dial == nil {
		g.cfg.Dial = (&net.Dialer{}).DialContext
	}
	static, err := fs.Sub(webFiles, "web")
	if err != nil {
		panic(err) // the directory is embedded at build time
	}
	g.mux.Handle("GET /", http.FileServerFS(static))
	g.mux.HandleFunc("GET /api/info", g.info)
	g.mux.HandleFunc("GET /api/peers", g.peers)
	g.mux.HandleFunc("GET /api/thumb", g.thumb)
	g.mux.HandleFunc("GET /ws", g.ws)
	g.mux.HandleFunc("POST /api/files", g.files)
	g.mux.HandleFunc("GET /api/files/list", g.listFiles)
	g.mux.HandleFunc("POST /api/files/ticket", g.ticketFile)
	g.mux.HandleFunc("GET /api/files/get", g.getFile)
	g.mux.HandleFunc("GET /audio", g.audio)
	return g
}

// ServeHTTP implements http.Handler.
func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	who, ok := g.admit(r)
	if !ok {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	h := w.Header()
	h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' blob: data:; style-src 'self' 'unsafe-inline'; connect-src 'self'; frame-ancestors 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-cache")
	g.mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), whoKey{}, who)))
}

type whoKey struct{}

func remoteAddr(r *http.Request) (netip.Addr, bool) {
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}, false
	}
	return ap.Addr().Unmap(), true
}

func hostOnly(hostport string) string {
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		return h
	}
	return strings.Trim(hostport, "[]")
}

func (g *Gateway) admit(r *http.Request) (string, bool) {
	addr, ok := remoteAddr(r)
	if !ok {
		return "", false
	}
	host := strings.ToLower(hostOnly(r.Host))
	known := host == "localhost" || host == "127.0.0.1" || host == "::1"
	for _, h := range g.cfg.Hosts {
		known = known || strings.EqualFold(h, host)
	}
	if !known {
		return "", false
	}
	if g.cfg.Allow == nil {
		return "local", addr.IsLoopback()
	}
	return g.cfg.Allow(addr)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func (g *Gateway) info(w http.ResponseWriter, _ *http.Request) {
	out := map[string]any{
		"name":     g.cfg.Name,
		"library":  g.cfg.Peers != nil,
		"sharing":  g.cfg.Host != nil,
		"password": g.cfg.Host != nil && g.cfg.Password != "",
	}
	if g.cfg.Host != nil {
		cw, ch := g.cfg.Host.Size()
		out["width"], out["height"] = cw, ch
		out["viewOnly"] = g.cfg.Host.cfg.ViewOnly
		out["viewers"] = g.cfg.Host.Viewers()
		out["files"] = g.cfg.Files != "" && !g.cfg.Host.cfg.ViewOnly
		out["audio"] = g.cfg.Audio != nil
	}
	writeJSON(w, out)
}

type peerStatus struct {
	Peer
	// Screen is "bamboo", "mac", "vnc" or "" when nothing answers on
	// the screen port.
	Screen string `json:"screen"`
}

func (g *Gateway) peers(w http.ResponseWriter, r *http.Request) {
	if g.cfg.Peers == nil {
		writeJSON(w, []peerStatus{})
		return
	}
	list := g.cfg.Peers()
	out := make([]peerStatus, len(list))
	var wg sync.WaitGroup
	for i, p := range list {
		out[i].Peer = p
		wg.Add(1)
		go func() {
			defer wg.Done()
			out[i].Screen = g.probe(r.Context(), p.IP)
		}()
	}
	wg.Wait()
	writeJSON(w, out)
}

// probe reports what answers on a device's screen port. The RFB
// greeting tells the servers apart.
func (g *Gateway) probe(ctx context.Context, ip string) string {
	g.mu.Lock()
	p, ok := g.probes[ip]
	g.mu.Unlock()
	if ok && time.Since(p.at) < probeCacheFor {
		return p.kind
	}
	kind := ""
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	conn, err := g.cfg.Dial(ctx, "tcp", net.JoinHostPort(ip, strconv.Itoa(RFBPort)))
	if err == nil {
		_ = conn.SetDeadline(time.Now().Add(probeTimeout))
		var banner [12]byte
		if _, err := io.ReadFull(conn, banner[:]); err == nil && strings.HasPrefix(string(banner[:]), "RFB ") {
			switch string(banner[:11]) {
			case "RFB 003.889":
				kind = "mac"
			default:
				kind = "vnc"
			}
		}
		_ = conn.Close()
	}
	g.mu.Lock()
	g.probes[ip] = probe{at: time.Now(), kind: kind}
	g.mu.Unlock()
	return kind
}

// thumb serves a small picture of a peer's screen for the library.
// Devices that ask for a login have none: the answer is 204.
func (g *Gateway) thumb(w http.ResponseWriter, r *http.Request) {
	target, ok := g.resolve(r.URL.Query().Get("peer"))
	if !ok {
		http.Error(w, "not a device on this mesh", http.StatusNotFound)
		return
	}
	g.mu.Lock()
	t, ok := g.thumbs[target.IP]
	g.mu.Unlock()
	if !ok || time.Since(t.at) > thumbCacheFor {
		t = thumb{at: time.Now(), jpeg: g.takeThumb(r.Context(), target.IP)}
		g.mu.Lock()
		g.thumbs[target.IP] = t
		g.mu.Unlock()
	}
	if t.jpeg == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "private, no-store")
	_, _ = w.Write(t.jpeg)
}

func (g *Gateway) takeThumb(ctx context.Context, ip string) []byte {
	ctx, cancel := context.WithTimeout(ctx, thumbTimeout)
	defer cancel()
	conn, err := g.cfg.Dial(ctx, "tcp", net.JoinHostPort(ip, strconv.Itoa(RFBPort)))
	if err != nil {
		return nil
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(thumbTimeout))
	c, err := rfb.NewClient(conn, nil)
	if err != nil {
		return nil
	}
	if err := c.SetEncodings(4, rfb.EncTight, rfb.EncZRLE, rfb.EncRaw); err != nil {
		return nil
	}
	img, err := c.Capture()
	if err != nil {
		return nil
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, shrink(img, thumbWidth), &jpeg.Options{Quality: 72}); err != nil {
		return nil
	}
	return buf.Bytes()
}

// shrink scales img down to at most maxW pixels wide by averaging
// whole blocks of pixels.
func shrink(img *image.RGBA, maxW int) *image.RGBA {
	b := img.Bounds()
	f := (b.Dx() + maxW - 1) / maxW
	if f <= 1 {
		return img
	}
	w, h := b.Dx()/f, b.Dy()/f
	out := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			var sum [3]int
			for j := 0; j < f; j++ {
				row := img.Pix[(y*f+j)*img.Stride+x*f*4:]
				for i := 0; i < f; i++ {
					sum[0] += int(row[i*4])
					sum[1] += int(row[i*4+1])
					sum[2] += int(row[i*4+2])
				}
			}
			o := out.Pix[y*out.Stride+x*4:]
			o[0], o[1], o[2], o[3] = byte(sum[0]/(f*f)), byte(sum[1]/(f*f)), byte(sum[2]/(f*f)), 255
		}
	}
	return out
}

// fileHeader must be present on an upload. A web page of another
// origin cannot set it without a preflight this server never grants.
const fileHeader = "X-Bamboo-Screens"

// filePasswordHeader carries the screen password with an upload.
const filePasswordHeader = "X-Bamboo-Screen-Password" //nolint:gosec // G101: a header name, not a secret

// maxFileBytes bounds one received file.
const maxFileBytes = 8 << 30

type fileResult struct {
	Name  string `json:"name,omitempty"`
	Bytes int64  `json:"bytes,omitempty"`
	Error string `json:"error,omitempty"`
}

// files receives one file for this device, or passes it on to the
// peer named in the query.
func (g *Gateway) files(w http.ResponseWriter, r *http.Request) {
	fail := func(code int, msg string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(fileResult{Error: msg})
	}
	if r.Header.Get(fileHeader) == "" {
		fail(http.StatusForbidden, "missing "+fileHeader+" header")
		return
	}
	if peer := r.URL.Query().Get("peer"); peer != "" {
		g.forwardFile(w, r, peer, fail)
		return
	}
	if g.cfg.Host == nil || g.cfg.Files == "" || g.cfg.Host.cfg.ViewOnly {
		fail(http.StatusForbidden, "this device does not accept files")
		return
	}
	if g.cfg.Password != "" && subtle.ConstantTimeCompare([]byte(r.Header.Get(filePasswordHeader)), []byte(g.cfg.Password)) != 1 {
		fail(http.StatusUnauthorized, "password required")
		return
	}
	name := safeFileName(r.URL.Query().Get("name"))
	if name == "" {
		fail(http.StatusBadRequest, "the file needs a name")
		return
	}
	who, _ := r.Context().Value(whoKey{}).(string)
	saved, n, err := g.saveFile(name, http.MaxBytesReader(w, r.Body, maxFileBytes))
	if err != nil {
		g.log.Warn("screen file refused", "peer", who, "name", name, "err", err)
		fail(http.StatusInternalServerError, "could not save the file")
		return
	}
	g.log.Info("screen file received", "peer", who, "name", saved, "bytes", n)
	writeJSON(w, fileResult{Name: saved, Bytes: n})
}

// safeFileName reduces what a viewer sent to a plain file name: no
// directories, no leading dot, no control characters.
func safeFileName(name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	if i := strings.LastIndexByte(name, '/'); i >= 0 {
		name = name[i+1:]
	}
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, name)
	name = strings.TrimLeft(strings.TrimSpace(name), ".")
	if len(name) > 200 {
		name = name[len(name)-200:]
	}
	return name
}

// saveFile writes body under a name that does not exist yet in the
// files directory, and never follows a link out of it.
func (g *Gateway) saveFile(name string, body io.Reader) (string, int64, error) {
	if err := os.MkdirAll(g.cfg.Files, 0o700); err != nil {
		return "", 0, err
	}
	own := func(path string) {
		if o := g.cfg.FilesOwner; o != nil {
			_ = os.Lchown(path, o[0], o[1])
		}
	}
	own(g.cfg.Files)
	root, err := os.OpenRoot(g.cfg.Files)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = root.Close() }()
	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)
	var f *os.File
	saved := name
	for i := 1; ; i++ {
		f, err = root.OpenFile(saved, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrExist) || i > 999 {
			return "", 0, err
		}
		saved = fmt.Sprintf("%s (%d)%s", base, i, ext)
	}
	n, err := io.Copy(f, body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = root.Remove(saved)
		return "", 0, err
	}
	own(filepath.Join(g.cfg.Files, saved))
	return saved, n, nil
}

// forwardFile passes an upload from the local viewer on to a peer's
// own gateway.
func (g *Gateway) forwardFile(w http.ResponseWriter, r *http.Request, peer string, fail func(int, string)) {
	target, ok := g.resolve(peer)
	if !ok {
		fail(http.StatusNotFound, "not a device on this mesh")
		return
	}
	u := url.URL{Scheme: "http", Host: net.JoinHostPort(target.IP, strconv.Itoa(WebPort)), Path: "/api/files"}
	u.RawQuery = url.Values{"name": {r.URL.Query().Get("name")}}.Encode()
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, u.String(), r.Body)
	if err != nil {
		fail(http.StatusBadRequest, "bad request")
		return
	}
	req.ContentLength = r.ContentLength
	req.Header.Set(fileHeader, "1")
	if pw := r.Header.Get(filePasswordHeader); pw != "" {
		req.Header.Set(filePasswordHeader, pw)
	}
	client := &http.Client{Transport: &http.Transport{DialContext: g.cfg.Dial, DisableKeepAlives: true}}
	resp, err := client.Do(req)
	if err != nil {
		fail(http.StatusBadGateway, "this device does not accept files")
		return
	}
	defer func() { _ = resp.Body.Close() }()
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		fail(http.StatusBadGateway, "this device does not accept files")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, io.LimitReader(resp.Body, 4096))
}

// login is the first message of a viewer WebSocket.
type login struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// status is the gateway's answer to login.
type status struct {
	OK bool `json:"ok"`
	// Error is "auth" when a login is needed or was refused, else
	// "unreachable" or "denied". The sound endpoint also answers
	// "noaudio".
	Error string `json:"error,omitempty"`
	// NeedUsername is set when the device wants a user name too.
	NeedUsername bool   `json:"needUsername,omitempty"`
	Rejected     bool   `json:"rejected,omitempty"`
	Detail       string `json:"detail,omitempty"`
}

func (g *Gateway) ws(w http.ResponseWriter, r *http.Request) {
	who, _ := r.Context().Value(whoKey{}).(string)
	// Accept refuses a cross-origin handshake: the Origin header must
	// name the host the request was sent to.
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = c.CloseNow() }()
	c.SetReadLimit(8 << 20)
	ctx := r.Context()

	var in login
	loginCtx, cancel := context.WithTimeout(ctx, loginTimeout)
	typ, raw, err := c.Read(loginCtx)
	cancel()
	if err != nil || typ != websocket.MessageText || json.Unmarshal(raw, &in) != nil {
		return
	}
	reply := func(s status) {
		b, _ := json.Marshal(s)
		_ = c.Write(ctx, websocket.MessageText, b)
	}

	q := r.URL.Query()
	if q.Get("peer") == "" {
		g.serveLocal(ctx, c, in, who, reply)
		return
	}
	g.serveRemote(ctx, c, in, q.Get("peer"), q.Get("port"), who, reply)
}

func (g *Gateway) serveLocal(ctx context.Context, c *websocket.Conn, in login, who string, reply func(status)) {
	if g.cfg.Host == nil {
		reply(status{Error: "denied", Detail: "this device does not share its screen"})
		return
	}
	if g.cfg.Password != "" && subtle.ConstantTimeCompare([]byte(in.Password), []byte(g.cfg.Password)) != 1 {
		reply(status{Error: "auth", Rejected: in.Password != ""})
		return
	}
	reply(status{OK: true})
	conn := websocket.NetConn(ctx, c, websocket.MessageBinary)
	_ = g.cfg.Host.serve(ctx, conn, who+" (web)", "")
}

func (g *Gateway) serveRemote(ctx context.Context, c *websocket.Conn, in login, peer, portStr, who string, reply func(status)) {
	port := RFBPort
	if portStr != "" {
		p, err := strconv.Atoi(portStr)
		if err != nil || p < minRemotePort || p > maxRemotePort {
			reply(status{Error: "denied", Detail: "port must be between 5900 and 5999"})
			return
		}
		port = p
	}
	target, ok := g.resolve(peer)
	if !ok {
		reply(status{Error: "denied", Detail: "not a device on this mesh"})
		return
	}
	dialCtx, cancel := context.WithTimeout(ctx, dialTimeout)
	up, err := g.cfg.Dial(dialCtx, "tcp", net.JoinHostPort(target.IP, strconv.Itoa(port)))
	cancel()
	if err != nil {
		reply(status{Error: "unreachable", Detail: "no screen sharing answered on " + target.Name})
		return
	}
	defer func() { _ = up.Close() }()

	var cred *rfb.Credentials
	if in.Username != "" || in.Password != "" {
		cred = &rfb.Credentials{Username: in.Username, Password: in.Password}
	}
	_ = up.SetDeadline(time.Now().Add(loginTimeout))
	if err := rfb.ClientHandshake(up, cred); err != nil {
		var ae *rfb.AuthError
		if errors.As(err, &ae) {
			reply(status{Error: "auth", NeedUsername: ae.NeedsUsername(), Rejected: ae.Rejected, Detail: ae.Reason})
			return
		}
		reply(status{Error: "unreachable", Detail: err.Error()})
		return
	}
	_ = up.SetDeadline(time.Time{})
	reply(status{OK: true})
	g.log.Info("screen bridge opened", "viewer", who, "device", target.Name)
	defer g.log.Info("screen bridge closed", "viewer", who, "device", target.Name)

	// The login is done; the browser gets a handshake that asks for
	// nothing, then the two streams are joined at ClientInit.
	down := websocket.NetConn(ctx, c, websocket.MessageBinary)
	if err := rfb.ServerHandshake(down, ""); err != nil {
		return
	}
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(up, down); done <- struct{}{} }()
	go func() { _, _ = io.Copy(down, up); done <- struct{}{} }()
	select {
	case <-done:
	case <-ctx.Done():
	}
	_ = up.Close()
	_ = down.Close()
}

// resolve accepts a peer's id, name or address, and nothing that is
// not in the peer list.
func (g *Gateway) resolve(peer string) (Peer, bool) {
	if g.cfg.Peers == nil {
		return Peer{}, false
	}
	for _, p := range g.cfg.Peers() {
		if p.IP != "" && (p.IP == peer || p.ID == peer || strings.EqualFold(p.Name, peer)) {
			return p, true
		}
	}
	return Peer{}, false
}

// ListenAndServe serves g on addr until ctx ends.
func (g *Gateway) ListenAndServe(ctx context.Context, addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	return g.Serve(ctx, ln)
}

// Serve serves g on ln until ctx ends.
func (g *Gateway) Serve(ctx context.Context, ln net.Listener) error {
	srv := &http.Server{
		Handler:           g,
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// ServeRFB accepts VNC clients on ln for host until ctx ends. allow
// decides who may connect, as in GatewayConfig.
func ServeRFB(ctx context.Context, ln net.Listener, host *Host, allow func(netip.Addr) (string, bool)) error {
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		who := "local"
		if allow != nil {
			ap, perr := netip.ParseAddrPort(conn.RemoteAddr().String())
			var ok bool
			if perr == nil {
				who, ok = allow(ap.Addr().Unmap())
			}
			if !ok {
				host.log.Info("screen viewer refused", "addr", conn.RemoteAddr().String())
				_ = conn.Close()
				continue
			}
		}
		go func() { _ = host.ServeConn(ctx, conn, who) }()
	}
}
