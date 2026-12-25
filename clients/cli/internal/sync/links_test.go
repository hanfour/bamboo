// SPDX-License-Identifier: AGPL-3.0-or-later

package sync

import (
	"net/netip"
	"testing"
	"time"

	"github.com/hanfour/bamboo/clients/core/device"
)

func TestBuildLinks_PathAndLiveness(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	stats := []device.PeerStats{
		{PublicKey: "direct", Endpoint: "203.0.113.7:51820", LastHandshakeTime: now.Add(-30 * time.Second), RxBytes: 5, TxBytes: 6},
		{PublicKey: "relayed", Endpoint: "127.0.0.1:40123", LastHandshakeTime: now.Add(-10 * time.Second)},
		{PublicKey: "v6", Endpoint: "[2001:db8::1]:51820", LastHandshakeTime: now.Add(-time.Second)},
		{PublicKey: "stale", Endpoint: "203.0.113.8:51820", LastHandshakeTime: now.Add(-10 * time.Minute)},
		{PublicKey: "never", Endpoint: "203.0.113.9:51820"},
	}
	got := BuildLinks(stats, now, func(k string) (int32, bool) { return 17, k == "direct" })
	if len(got) != 3 {
		t.Fatalf("got %d links, want the 3 with a live session: %+v", len(got), got)
	}
	if got[0].Path != "direct" || got[0].LatencyMs == nil || *got[0].LatencyMs != 17 || got[0].RxBytes != 5 || got[0].TxBytes != 6 {
		t.Errorf("direct link = %+v", got[0])
	}
	if got[1].Path != "relay" || got[1].LatencyMs != nil {
		t.Errorf("a loopback endpoint is the relay proxy: %+v", got[1])
	}
	if got[2].Path != "direct" {
		t.Errorf("an IPv6 endpoint is direct: %+v", got[2])
	}
}

func TestBuildLinks_NoTunnelIsAnEmptyListNotNil(t *testing.T) {
	if got := BuildLinks(nil, time.Now(), nil); got == nil || len(got) != 0 {
		t.Fatalf("got %#v, want an empty non-nil slice", got)
	}
}

func TestLatencyProber_OnlyProbesTunnelsInUse(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	var asked [][]netip.Addr
	p := NewLatencyProber(func(targets []netip.Addr, _ time.Duration) map[netip.Addr]time.Duration {
		asked = append(asked, targets)
		out := map[netip.Addr]time.Duration{}
		for _, a := range targets {
			out[a] = 23 * time.Millisecond
		}
		return out
	})
	p.now = func() time.Time { return now }
	busy, idle := netip.MustParseAddr("100.64.0.2"), netip.MustParseAddr("100.64.0.3")
	addrOf := func(k string) (netip.Addr, bool) {
		switch k {
		case "busy":
			return busy, true
		case "idle":
			return idle, true
		}
		return netip.Addr{}, false
	}
	stats := func(busyBytes, idleBytes uint64) []device.PeerStats {
		return []device.PeerStats{
			{PublicKey: "busy", LastHandshakeTime: now, RxBytes: busyBytes},
			{PublicKey: "idle", LastHandshakeTime: now, RxBytes: idleBytes},
		}
	}

	// The first look has nothing to compare with: no probe.
	p.Probe(stats(10_000, 10_000), addrOf)
	if len(asked) != 0 {
		t.Fatalf("probed on the first look: %v", asked)
	}
	// One tunnel moved data; the other only its own keepalive.
	p.Probe(stats(60_000, 10_200), addrOf)
	if len(asked) != 1 || len(asked[0]) != 1 || asked[0][0] != busy {
		t.Fatalf("asked %v, want only the tunnel in use", asked)
	}
	if ms, ok := p.Latency("busy"); !ok || ms != 23 {
		t.Errorf("busy latency = %d %v, want 23", ms, ok)
	}
	if _, ok := p.Latency("idle"); ok {
		t.Error("an unprobed tunnel has no latency")
	}
	// A measurement is not reported for ever.
	now = now.Add(latencyKeepFor + time.Second)
	if _, ok := p.Latency("busy"); ok {
		t.Error("an old measurement should not be reported")
	}
	// A restart (smaller counter) is not traffic.
	p.Probe(stats(100, 10_200), addrOf)
	if len(asked) != 1 {
		t.Errorf("probed after a counter reset: %v", asked)
	}
	// A peer that is gone is forgotten.
	p.Probe(nil, addrOf)
	if len(p.bytes) != 0 || len(p.results) != 0 {
		t.Errorf("kept state for removed peers: %v %v", p.bytes, p.results)
	}
}

func TestICMPPing_Loopback(t *testing.T) {
	lo := netip.MustParseAddr("127.0.0.1")
	if c, _, err := openICMP(); err != nil {
		t.Skipf("no ping socket here: %v", err)
	} else {
		c.Close()
	}
	got := ICMPPing([]netip.Addr{lo}, 2*time.Second)
	rtt, ok := got[lo]
	if !ok {
		t.Fatal("no answer from loopback")
	}
	if rtt <= 0 || rtt > time.Second {
		t.Errorf("round trip = %v", rtt)
	}
}
