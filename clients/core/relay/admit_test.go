// SPDX-License-Identifier: Apache-2.0

package relay_test

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hanfour/bamboo/apps/relay/server"
	"github.com/hanfour/bamboo/clients/core/relay"
)

// One end gives up on the direct path first and sends through the
// relay. The other end has no proxy for it yet. If it knows the peer,
// the packet must still arrive; if it does not, it must not.
func TestClient_InboundFromAPeerWithoutAProxy(t *testing.T) {
	relaySrv := server.New(server.Options{AllowNoAuth: true})
	ts := httptest.NewServer(http.HandlerFunc(relaySrv.HandleRelay))
	defer ts.Close()
	relayURL := strings.Replace(ts.URL, "http://", "ws://", 1) + "/relay"

	var keyA, keyB, keyC [relay.PubKeyLen]byte
	for i := range keyA {
		keyA[i], keyB[i], keyC[i] = byte(0xA0^i), byte(0xB0^i), byte(0xC0^i)
	}
	wgRecv, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("wg listen: %v", err)
	}
	defer wgRecv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	dial := func(key [relay.PubKeyLen]byte, wg string) *relay.Client {
		t.Helper()
		c, err := relay.Dial(ctx, relayURL, key, "dev-token", wg)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	a := dial(keyA, "127.0.0.1:9") // senders; their own inbound is not under test
	c := dial(keyC, "127.0.0.1:9")
	b := dial(keyB, wgRecv.LocalAddr().String())
	// B knows A and nobody else, and has opened no proxy for anyone.
	b.SetAdmit(func(k [relay.PubKeyLen]byte) bool { return k == keyA })

	send := func(from *relay.Client, body string) {
		t.Helper()
		proxy, err := from.AddPeer(keyB)
		if err != nil {
			t.Fatalf("AddPeer: %v", err)
		}
		addr, err := net.ResolveUDPAddr("udp", proxy)
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		conn, err := net.DialUDP("udp", nil, addr)
		if err != nil {
			t.Fatalf("dial proxy: %v", err)
		}
		defer conn.Close()
		if _, err := conn.Write([]byte(body)); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	recv := func(wait time.Duration) (string, *net.UDPAddr, bool) {
		_ = wgRecv.SetReadDeadline(time.Now().Add(wait))
		buf := make([]byte, 1024)
		n, from, err := wgRecv.ReadFromUDP(buf)
		if err != nil {
			return "", nil, false
		}
		return string(buf[:n]), from, true
	}

	// A stranger first, so that a wrongly admitted packet would be the
	// one read below.
	send(c, "from-a-stranger")
	if got, _, ok := recv(400 * time.Millisecond); ok {
		t.Fatalf("a packet from a peer this device does not know was delivered: %q", got)
	}
	send(a, "from-a-known-peer")
	got, from, ok := recv(3 * time.Second)
	if !ok || got != "from-a-known-peer" {
		t.Fatalf("got %q ok=%v, want the known peer's packet", got, ok)
	}
	// It came from the proxy B now holds for A — the address WireGuard
	// would answer to, and the one AddPeer reports.
	proxy, err := b.AddPeer(keyA)
	if err != nil {
		t.Fatalf("B.AddPeer: %v", err)
	}
	if proxy != from.String() {
		t.Errorf("delivered from %s, but B's proxy for A is %s", from, proxy)
	}
}
