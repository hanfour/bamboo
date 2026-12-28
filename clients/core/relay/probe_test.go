// SPDX-License-Identifier: Apache-2.0

package relay

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// A relay that stops answering — the connection is still open, nothing
// comes back — ends the session.
func TestProbeEndsASessionThatNoLongerAnswers(t *testing.T) {
	// A server that accepts the WebSocket and then never reads, so it
	// never answers a ping.
	hold := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		<-hold
		_ = conn.CloseNow()
	}))
	defer ts.Close()
	defer close(hold)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	conn, _, err := websocket.Dial(ctx, strings.Replace(ts.URL, "http://", "ws://", 1), nil)
	if err != nil {
		t.Fatal(err)
	}
	c := &Client{log: testLogger(), conn: conn, done: make(chan struct{}), stop: cancel}
	go c.readLoop(ctx)
	go c.probeLoop(ctx, 20*time.Millisecond, 100*time.Millisecond)

	select {
	case <-c.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the session went on although the relay never answered")
	}
}

// A relay that answers keeps the session.
func TestProbeKeepsASessionThatAnswers(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		for {
			if _, _, err := conn.Read(r.Context()); err != nil {
				return
			}
		}
	}))
	defer ts.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	conn, _, err := websocket.Dial(ctx, strings.Replace(ts.URL, "http://", "ws://", 1), nil)
	if err != nil {
		t.Fatal(err)
	}
	c := &Client{log: testLogger(), conn: conn, done: make(chan struct{}), stop: cancel}
	go c.readLoop(ctx)
	go c.probeLoop(ctx, 20*time.Millisecond, time.Second)

	select {
	case <-c.Done():
		t.Fatal("the session ended although the relay answers")
	case <-time.After(300 * time.Millisecond):
	}
}

func testLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }
