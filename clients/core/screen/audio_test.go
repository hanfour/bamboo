// SPDX-License-Identifier: Apache-2.0

package screen

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// fakeCapture stands in for the capture command: the test writes the
// PCM a sound server would deliver.
type fakeCapture struct {
	mu     sync.Mutex
	opens  int
	closes int
	fail   int // how many of the next opens fail
	w      *io.PipeWriter
	opened chan struct{}
	closed chan struct{}
}

func newFakeCapture() *fakeCapture {
	return &fakeCapture{opened: make(chan struct{}, 16), closed: make(chan struct{}, 16)}
}

type fakeReader struct {
	*io.PipeReader
	f    *fakeCapture
	once sync.Once
}

func (r *fakeReader) Close() error {
	r.once.Do(func() {
		_ = r.PipeReader.Close()
		r.f.mu.Lock()
		r.f.closes++
		r.f.mu.Unlock()
		r.f.closed <- struct{}{}
	})
	return nil
}

func (f *fakeCapture) open(context.Context) (io.ReadCloser, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.opens++
	if f.fail > 0 {
		f.fail--
		return nil, errors.New("no sound server")
	}
	pr, pw := io.Pipe()
	f.w = pw
	f.opened <- struct{}{}
	return &fakeReader{PipeReader: pr, f: f}, nil
}

func (f *fakeCapture) counts() (opens, closes int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.opens, f.closes
}

func (f *fakeCapture) writer() *io.PipeWriter {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.w
}

// write feeds whole frames: tone frames hold the sample value v in
// every position, silent frames zeros.
func (f *fakeCapture) write(t *testing.T, frames int, v int16) {
	t.Helper()
	pcm := make([]byte, audioFrameBytes)
	for i := 0; i < len(pcm); i += 2 {
		binary.LittleEndian.PutUint16(pcm[i:], uint16(v)) //nolint:gosec // test sample
	}
	w := f.writer()
	for i := 0; i < frames; i++ {
		if _, err := w.Write(pcm); err != nil {
			t.Fatalf("feeding the capture: %v", err)
		}
	}
}

func waitSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func nextFrame(t *testing.T, l *AudioListener) (kind byte, seq uint32, pcm []byte) {
	t.Helper()
	select {
	case msg := <-l.Frames():
		return msg[0], binary.BigEndian.Uint32(msg[4:]), msg[audioHeaderBytes:]
	case <-time.After(5 * time.Second):
		t.Fatal("no frame arrived")
		return 0, 0, nil
	}
}

func noFrame(t *testing.T, l *AudioListener) {
	t.Helper()
	select {
	case msg := <-l.Frames():
		t.Fatalf("a frame of kind %d arrived during silence", msg[0])
	case <-time.After(60 * time.Millisecond):
	}
}

func newTestSource(t *testing.T) (*AudioSource, *fakeCapture) {
	t.Helper()
	f := newFakeCapture()
	s := NewAudioSource(AudioConfig{Open: f.open, backoff: 5 * time.Millisecond})
	t.Cleanup(s.Close)
	return s, f
}

func TestAudioFramesAndSilence(t *testing.T) {
	if audioFrameBytes != 3840 {
		t.Fatalf("a frame is %d bytes, want 3840 (20 ms of 48 kHz stereo s16)", audioFrameBytes)
	}
	s, f := newTestSource(t)
	l := s.Listen()
	defer l.Close()
	waitSignal(t, f.opened, "capture to start")

	// Silence before any sound sends nothing at all.
	f.write(t, 3, 0)
	noFrame(t, l)

	f.write(t, 2, 1000)
	for want := uint32(3); want < 5; want++ {
		kind, seq, pcm := nextFrame(t, l)
		if kind != audioKindPCM || seq != want || len(pcm) != audioFrameBytes {
			t.Fatalf("frame: kind %d seq %d len %d, want PCM seq %d", kind, seq, len(pcm), want)
		}
		if v := int16(binary.LittleEndian.Uint16(pcm[len(pcm)-2:])); v != 1000 { //nolint:gosec // test sample
			t.Fatalf("sample = %d, want 1000", v)
		}
	}

	// Silence after sound is sent for the hangover, then one marker,
	// then nothing.
	f.write(t, audioHangover, 0)
	for i := 0; i < audioHangover; i++ {
		if kind, _, pcm := nextFrame(t, l); kind != audioKindPCM || !audioSilent(pcm) {
			t.Fatalf("hangover frame %d: kind %d", i, kind)
		}
	}
	f.write(t, 10, 0)
	kind, seq, pcm := nextFrame(t, l)
	if kind != audioKindSilence || len(pcm) != 0 || seq != uint32(5+audioHangover) {
		t.Fatalf("after the hangover: kind %d seq %d len %d, want one silence marker", kind, seq, len(pcm))
	}
	noFrame(t, l)

	// Samples within the dither margin are silence, one above is not.
	f.write(t, 1, audioSilencePeak)
	noFrame(t, l)
	f.write(t, 1, -(audioSilencePeak + 1))
	if kind, seq, _ := nextFrame(t, l); kind != audioKindPCM || seq != uint32(5+audioHangover+10+1) {
		t.Fatalf("sound after silence: kind %d seq %d", kind, seq)
	}
}

func TestAudioCapturesOnlyWhileSomeoneListens(t *testing.T) {
	s, f := newTestSource(t)
	if opens, _ := f.counts(); opens != 0 {
		t.Fatalf("capture started with no listener (%d opens)", opens)
	}
	a := s.Listen()
	waitSignal(t, f.opened, "capture to start")
	b := s.Listen()
	f.write(t, 1, 500)
	nextFrame(t, a)
	nextFrame(t, b)
	if opens, _ := f.counts(); opens != 1 {
		t.Fatalf("two listeners opened the capture %d times", opens)
	}

	a.Close()
	a.Close() // closing twice is harmless
	f.write(t, 1, 500)
	nextFrame(t, b)
	if _, closes := f.counts(); closes != 0 {
		t.Fatal("capture stopped while a listener remained")
	}

	b.Close()
	waitSignal(t, f.closed, "capture to stop with the last listener")
	if n := s.Listeners(); n != 0 {
		t.Fatalf("%d listeners left", n)
	}

	c := s.Listen()
	defer c.Close()
	waitSignal(t, f.opened, "capture to start again")
	f.write(t, 1, 500)
	if _, seq, _ := nextFrame(t, c); seq != 0 {
		t.Errorf("a new capture starts at seq %d, want 0", seq)
	}
}

func TestAudioSlowListenerLosesFramesAlone(t *testing.T) {
	s, f := newTestSource(t)
	fast, slow := s.Listen(), s.Listen()
	defer fast.Close()
	defer slow.Close()
	waitSignal(t, f.opened, "capture to start")

	const total = 4 * audioQueue
	for i := 0; i < total; i++ {
		f.write(t, 1, 700)
		if _, seq, _ := nextFrame(t, fast); seq != uint32(i) {
			t.Fatalf("fast listener got seq %d, want %d", seq, i)
		}
	}
	if d := fast.Dropped(); d != 0 {
		t.Errorf("the fast listener lost %d frames", d)
	}
	if got, lost := len(slow.Frames()), slow.Dropped(); got != audioQueue || lost != total-audioQueue {
		t.Errorf("slow listener: %d queued, %d lost; want %d and %d", got, lost, audioQueue, total-audioQueue)
	}
}

func TestAudioRestartsAfterFailure(t *testing.T) {
	s, f := newTestSource(t)
	f.fail = 2
	l := s.Listen()
	defer l.Close()
	waitSignal(t, f.opened, "capture to start after two failures")
	f.write(t, 1, 900)
	nextFrame(t, l)

	// The command dies: capture starts again by itself.
	_ = f.writer().CloseWithError(io.ErrUnexpectedEOF)
	waitSignal(t, f.closed, "the dead capture to be closed")
	waitSignal(t, f.opened, "capture to start again")
	f.write(t, 1, 900)
	if _, seq, _ := nextFrame(t, l); seq != 0 {
		t.Errorf("seq after a restart = %d, want 0", seq)
	}
	if opens, _ := f.counts(); opens != 4 {
		t.Errorf("opens = %d, want 4", opens)
	}
}

func TestAudioCloseStopsCapture(t *testing.T) {
	f := newFakeCapture()
	s := NewAudioSource(AudioConfig{Open: f.open})
	s.Listen()
	waitSignal(t, f.opened, "capture to start")
	s.Close()
	if opens, closes := f.counts(); opens != 1 || closes != 1 {
		t.Errorf("after Close: %d opens, %d closes", opens, closes)
	}
	s.Listen()
	if opens, _ := f.counts(); opens != 1 {
		t.Error("a closed source started capture again")
	}
}

// -- gateway

type audioClient struct {
	t   *testing.T
	c   *websocket.Conn
	ctx context.Context
}

// openAudio logs in on the gateway's sound socket.
func openAudio(t *testing.T, srv *httptest.Server, query string, in login) (audioStatus, *audioClient) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	c, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/audio"+query, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	t.Cleanup(func() { _ = c.CloseNow() })
	raw, _ := json.Marshal(in)
	if err := c.Write(ctx, websocket.MessageText, raw); err != nil {
		t.Fatal(err)
	}
	typ, msg, err := c.Read(ctx)
	if err != nil || typ != websocket.MessageText {
		t.Fatalf("status message: type %v, err %v", typ, err)
	}
	var st audioStatus
	if err := json.Unmarshal(msg, &st); err != nil {
		t.Fatal(err)
	}
	return st, &audioClient{t: t, c: c, ctx: ctx}
}

func (a *audioClient) read() (kind byte, seq uint32, pcm []byte) {
	a.t.Helper()
	typ, msg, err := a.c.Read(a.ctx)
	if err != nil || typ != websocket.MessageBinary || len(msg) < audioHeaderBytes {
		a.t.Fatalf("sound frame: type %v, len %d, err %v", typ, len(msg), err)
	}
	return msg[0], binary.BigEndian.Uint32(msg[4:]), msg[audioHeaderBytes:]
}

func waitListeners(t *testing.T, s *AudioSource, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for s.Listeners() != want {
		if time.Now().After(deadline) {
			t.Fatalf("listeners = %d, want %d", s.Listeners(), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestGatewayAudio(t *testing.T) {
	r := newRig(t, 64, 64, HostConfig{})
	s, f := newTestSource(t)
	srv := serveGateway(t, GatewayConfig{Host: r.h, Audio: s})

	var info map[string]any
	if err := json.NewDecoder(get(t, srv.URL+"/api/info", "").Body).Decode(&info); err != nil {
		t.Fatal(err)
	}
	if info["audio"] != true {
		t.Errorf("info = %v, want audio true", info)
	}
	if opens, _ := f.counts(); opens != 0 {
		t.Fatal("capture ran before anyone listened")
	}

	st, a := openAudio(t, srv, "", login{})
	if !st.OK || st.Rate != 48000 || st.Channels != 2 || st.FrameMs != 20 {
		t.Fatalf("status = %+v", st)
	}
	waitSignal(t, f.opened, "capture to start")
	f.write(t, 2, 1234)
	for want := uint32(0); want < 2; want++ {
		kind, seq, pcm := a.read()
		if kind != audioKindPCM || seq != want || len(pcm) != audioFrameBytes {
			t.Fatalf("frame: kind %d seq %d len %d", kind, seq, len(pcm))
		}
		if !bytes.Equal(pcm[:2], []byte{0xd2, 0x04}) {
			t.Fatalf("pcm starts % x, want d2 04 (1234 little endian)", pcm[:2])
		}
	}

	// Leaving stops the capture.
	_ = a.c.Close(websocket.StatusNormalClosure, "")
	waitSignal(t, f.closed, "capture to stop when the listener left")
	waitListeners(t, s, 0)
}

func TestGatewayAudioGates(t *testing.T) {
	r := newRig(t, 64, 64, HostConfig{Password: "hunter22"})
	s, f := newTestSource(t)
	srv := serveGateway(t, GatewayConfig{Host: r.h, Password: "hunter22", Audio: s})

	if st, _ := openAudio(t, srv, "", login{}); st.OK || st.Error != "auth" || st.Rejected {
		t.Errorf("no password: %+v", st)
	}
	if st, _ := openAudio(t, srv, "", login{Password: "wrong"}); st.OK || st.Error != "auth" || !st.Rejected {
		t.Errorf("wrong password: %+v", st)
	}
	if opens, _ := f.counts(); opens != 0 || s.Listeners() != 0 {
		t.Fatal("a refused login reached the capture")
	}
	if st, _ := openAudio(t, srv, "", login{Password: "hunter22"}); !st.OK {
		t.Errorf("right password: %+v", st)
	}

	// The socket obeys the same admission as the rest of the gateway.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/audio", &websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": {"http://evil.example"}},
	})
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err == nil {
		_ = c.CloseNow()
		t.Error("a page from another origin opened the sound socket")
	}
	if resp := get(t, srv.URL+"/audio", "evil.example"); resp.StatusCode != http.StatusForbidden {
		t.Errorf("foreign Host header: status %d, want 403", resp.StatusCode)
	}

	silent := serveGateway(t, GatewayConfig{Host: r.h, Password: "hunter22"})
	if st, _ := openAudio(t, silent, "", login{Password: "hunter22"}); st.Error != audioNone {
		t.Errorf("screen without sound: %+v", st)
	}
	if st, _ := openAudio(t, silent, "", login{}); st.Error != "auth" {
		t.Errorf("screen without sound, no password: %+v", st)
	}
	var info map[string]any
	if err := json.NewDecoder(get(t, silent.URL+"/api/info", "").Body).Decode(&info); err != nil {
		t.Fatal(err)
	}
	if info["audio"] != false {
		t.Errorf("info = %v, want audio false", info)
	}
	lib := serveGateway(t, GatewayConfig{Peers: func() []Peer { return nil }})
	if st, _ := openAudio(t, lib, "", login{}); st.Error != "denied" {
		t.Errorf("gateway without a screen: %+v", st)
	}
}

func TestGatewayBridgesAudioToPeer(t *testing.T) {
	r := newRig(t, 64, 64, HostConfig{Password: "s3cret"})
	s, f := newTestSource(t)
	far := serveGateway(t, GatewayConfig{Host: r.h, Password: "s3cret", Audio: s, Hosts: []string{"100.64.0.9"}})
	// An older bamboo: a gateway that has no sound endpoint.
	old := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(old.Close)
	routes := map[string]string{
		"100.64.0.9:54111":  strings.TrimPrefix(far.URL, "http://"),
		"100.64.0.11:54111": strings.TrimPrefix(old.URL, "http://"),
	}
	lib := serveGateway(t, GatewayConfig{
		Peers: func() []Peer {
			return []Peer{
				{ID: "f", Name: "far", IP: "100.64.0.9"},
				{ID: "m", Name: "mac", IP: "100.64.0.10"},
				{ID: "o", Name: "old", IP: "100.64.0.11"},
			}
		},
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			to, ok := routes[addr]
			if !ok {
				return nil, &net.OpError{Op: "dial", Err: errors.New("connection refused")}
			}
			return (&net.Dialer{}).DialContext(ctx, network, to)
		},
	})

	if st, _ := openAudio(t, lib, "?peer=far", login{}); st.Error != "auth" || st.Rejected {
		t.Errorf("no password: %+v", st)
	}
	if st, _ := openAudio(t, lib, "?peer=far", login{Password: "nope"}); st.Error != "auth" || !st.Rejected {
		t.Errorf("wrong password: %+v", st)
	}
	if opens, _ := f.counts(); opens != 0 {
		t.Fatal("a refused login reached the peer's capture")
	}

	st, a := openAudio(t, lib, "?peer=100.64.0.9", login{Password: "s3cret"})
	if !st.OK || st.Rate != 48000 {
		t.Fatalf("right password: %+v", st)
	}
	waitSignal(t, f.opened, "the peer's capture to start")
	f.write(t, 3, -4321)
	for want := uint32(0); want < 3; want++ {
		kind, seq, pcm := a.read()
		if kind != audioKindPCM || seq != want || len(pcm) != audioFrameBytes {
			t.Fatalf("bridged frame: kind %d seq %d len %d", kind, seq, len(pcm))
		}
		if v := int16(binary.LittleEndian.Uint16(pcm)); v != -4321 { //nolint:gosec // test sample
			t.Fatalf("bridged sample = %d", v)
		}
	}
	// The viewer leaving ends the peer's capture too.
	_ = a.c.Close(websocket.StatusNormalClosure, "")
	waitSignal(t, f.closed, "the peer's capture to stop")

	for q, want := range map[string]string{
		"?peer=mac":      audioNone, // nothing listens on the gateway port
		"?peer=old":      audioNone, // a gateway without the endpoint
		"?peer=10.0.0.1": "denied",  // not a mesh device
	} {
		st, _ := openAudio(t, lib, q, login{})
		if st.OK || st.Error != want {
			t.Errorf("%s: %+v, want error %q", q, st, want)
		}
		if want == audioNone && !strings.Contains(st.Detail, "does not send sound") {
			t.Errorf("%s: detail %q does not say why", q, st.Detail)
		}
	}
}
