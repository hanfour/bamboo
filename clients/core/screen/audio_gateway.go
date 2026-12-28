// SPDX-License-Identifier: Apache-2.0

package screen

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/coder/websocket"
)

const (
	// audioNone is the status error of a device that sends no sound.
	audioNone = "noaudio"
	// audioWriteTimeout bounds one frame on its way to a listener.
	audioWriteTimeout = 10 * time.Second
)

// audioStatus is the gateway's answer to the login on /audio.
type audioStatus struct {
	status
	Rate     int `json:"rate,omitempty"`
	Channels int `json:"channels,omitempty"`
	FrameMs  int `json:"frameMs,omitempty"`
}

// audio serves the sound of this device's screen, or of the peer
// named in the query, on a WebSocket. The gate is the one of /ws: the
// same admission, the same login message, the same password. After
// the status message the gateway only sends, in the frame format of
// audio.go.
func (g *Gateway) audio(w http.ResponseWriter, r *http.Request) {
	who, _ := r.Context().Value(whoKey{}).(string)
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = c.CloseNow() }()
	c.SetReadLimit(4096)
	ctx := r.Context()

	var in login
	loginCtx, cancel := context.WithTimeout(ctx, loginTimeout)
	typ, raw, err := c.Read(loginCtx)
	cancel()
	if err != nil || typ != websocket.MessageText || json.Unmarshal(raw, &in) != nil {
		return
	}
	reply := func(s audioStatus) {
		b, _ := json.Marshal(s)
		_ = c.Write(ctx, websocket.MessageText, b)
	}
	fail := func(code, detail string, rejected bool) {
		reply(audioStatus{status: status{Error: code, Detail: detail, Rejected: rejected}})
	}

	if peer := r.URL.Query().Get("peer"); peer != "" {
		g.bridgeAudio(ctx, c, raw, peer, who, fail)
		return
	}
	if g.cfg.Host == nil {
		fail("denied", "this device does not share its screen", false)
		return
	}
	if g.cfg.Password != "" && subtle.ConstantTimeCompare([]byte(in.Password), []byte(g.cfg.Password)) != 1 {
		fail("auth", "", in.Password != "")
		return
	}
	if g.cfg.Audio == nil {
		fail(audioNone, "this device does not send sound", false)
		return
	}
	reply(audioStatus{status: status{OK: true}, Rate: AudioRate, Channels: AudioChannels, FrameMs: AudioFrameMs})

	l := g.cfg.Audio.Listen()
	defer l.Close()
	g.log.Info("screen sound opened", "viewer", who)
	defer func() { g.log.Info("screen sound closed", "viewer", who, "dropped", l.Dropped()) }()
	// The listener sends nothing more; reading notices when it leaves.
	ctx = c.CloseRead(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case msg := <-l.Frames():
			if writeAudio(ctx, c, msg) != nil {
				return
			}
		}
	}
}

func writeAudio(ctx context.Context, c *websocket.Conn, msg []byte) error {
	ctx, cancel := context.WithTimeout(ctx, audioWriteTimeout)
	defer cancel()
	return c.Write(ctx, websocket.MessageBinary, msg)
}

// bridgeAudio joins the local viewer to the sound endpoint of a
// peer's own gateway. The login goes to the peer unchanged and the
// peer decides. A device without the endpoint, such as a Mac or a
// plain VNC server, is answered with the "noaudio" status.
func (g *Gateway) bridgeAudio(ctx context.Context, c *websocket.Conn, rawLogin []byte, peer, who string, fail func(code, detail string, rejected bool)) {
	target, ok := g.resolve(peer)
	if !ok {
		fail("denied", "not a device on this mesh", false)
		return
	}
	none := target.Name + " does not send sound"
	dialCtx, cancel := context.WithTimeout(ctx, dialTimeout)
	up, resp, err := websocket.Dial(dialCtx, "ws://"+net.JoinHostPort(target.IP, strconv.Itoa(WebPort))+"/audio", &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: &http.Transport{DialContext: g.cfg.Dial, DisableKeepAlives: true}},
	})
	cancel()
	if resp != nil && resp.Body != nil && err != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		fail(audioNone, none, false)
		return
	}
	defer func() { _ = up.CloseNow() }()
	up.SetReadLimit(2 * (audioHeaderBytes + audioFrameBytes))

	loginCtx, cancel := context.WithTimeout(ctx, loginTimeout)
	err = up.Write(loginCtx, websocket.MessageText, rawLogin)
	var typ websocket.MessageType
	var answer []byte
	if err == nil {
		typ, answer, err = up.Read(loginCtx)
	}
	cancel()
	var st audioStatus
	if err != nil || typ != websocket.MessageText || json.Unmarshal(answer, &st) != nil {
		fail(audioNone, none, false)
		return
	}
	if err := c.Write(ctx, websocket.MessageText, answer); err != nil || !st.OK {
		return
	}
	g.log.Info("screen sound bridge opened", "viewer", who, "device", target.Name)
	defer g.log.Info("screen sound bridge closed", "viewer", who, "device", target.Name)

	ctx = c.CloseRead(ctx)
	for {
		typ, msg, err := up.Read(ctx)
		if err != nil {
			return
		}
		if typ != websocket.MessageBinary {
			continue
		}
		if writeAudio(ctx, c, msg) != nil {
			return
		}
	}
}
