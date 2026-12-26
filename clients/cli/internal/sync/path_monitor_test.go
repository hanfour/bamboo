// SPDX-License-Identifier: Apache-2.0

package sync

import (
	"context"
	"testing"
	"time"

	"github.com/hanfour/bamboo/clients/core/device"
)

// fakeTunnels stands in for the device: the stats it reports and the
// endpoint overrides it was last given.
type fakeTunnels struct {
	peers     map[string]*device.PeerStats
	order     []string
	overrides map[string]string
	applies   int
	advanced  []string
	onStir    func(keys []string)
}

func newFakeTunnels() *fakeTunnels {
	return &fakeTunnels{peers: map[string]*device.PeerStats{}, overrides: map[string]string{}}
}

func (f *fakeTunnels) add(key, endpoint string) *device.PeerStats {
	p := &device.PeerStats{PublicKey: key, Endpoint: endpoint}
	f.peers[key] = p
	f.order = append(f.order, key)
	return p
}

func (f *fakeTunnels) Stats() ([]device.PeerStats, error) {
	out := make([]device.PeerStats, 0, len(f.order))
	for _, k := range f.order {
		out = append(out, *f.peers[k])
	}
	return out, nil
}

// Reapply behaves as the daemon's does: an empty value removes the
// override, and a changed override moves the endpoint.
func (f *fakeTunnels) Reapply(_ context.Context, overrides map[string]string) error {
	f.applies++
	for k, v := range overrides {
		p := f.peers[k]
		switch {
		case v == "":
			if _, had := f.overrides[k]; had && p != nil {
				p.Endpoint = "203.0.113.9:51820" // the direct candidate
			}
			delete(f.overrides, k)
		case f.overrides[k] != v:
			f.overrides[k] = v
			if p != nil {
				p.Endpoint = v
			}
		}
	}
	return nil
}

func (f *fakeTunnels) NextCandidate(key string) { f.advanced = append(f.advanced, key) }

func (f *fakeTunnels) Stir(_ context.Context, keys []string) {
	if f.onStir != nil {
		f.onStir(keys)
	}
}

func newTestMonitor(f *fakeTunnels, start time.Time, asked *[]string) *pathMonitor {
	return &pathMonitor{
		stats: f, reapply: f, stir: f, startedAt: start, first: true,
		relays: RelayResolverFunc(func(key string) (string, bool) {
			if asked != nil {
				*asked = append(*asked, key)
			}
			return "127.0.0.1:4" + key, true
		}),
		overrides: map[string]string{}, peers: map[string]*peerPath{},
	}
}

var t0 = time.Unix(1_800_000_000, 0)

// A peer that cannot be reached directly goes to the relay after
// DirectGrace — seconds, not a minute — and one that joins later gets
// the same wait from when it appears. The relay is not asked for a
// proxy until a peer needs one.
func TestPathMonitor_UnreachablePeerGoesToRelayAfterGrace(t *testing.T) {
	f := newFakeTunnels()
	f.add("old", "198.51.100.1:51820")
	var asked []string
	m := newTestMonitor(f, t0, &asked)
	ctx := context.Background()

	m.look(ctx, t0.Add(DirectGrace-time.Second))
	if len(f.overrides) != 0 || len(asked) != 0 {
		t.Fatalf("fell back inside the grace: %v (asked %v)", f.overrides, asked)
	}
	m.look(ctx, t0.Add(DirectGrace))
	if f.overrides["old"] != "127.0.0.1:4old" {
		t.Fatalf("overrides = %v, want the peer on its relay proxy", f.overrides)
	}

	late := t0.Add(2 * time.Hour)
	f.add("new", "198.51.100.2:51820")
	m.look(ctx, late)
	m.look(ctx, late.Add(DirectGrace-time.Second))
	if _, on := f.overrides["new"]; on {
		t.Fatal("a peer that just joined fell back before its own grace ended")
	}
	m.look(ctx, late.Add(DirectGrace))
	if f.overrides["new"] != "127.0.0.1:4new" {
		t.Fatalf("overrides = %v, want the later peer on its relay proxy", f.overrides)
	}
}

// WireGuard renews a handshake only every two minutes, and two idle
// ends hear each other only every 50 seconds. A direct tunnel in that
// state must stay direct. (A 60-second limit on the handshake's age,
// and then a 45-second limit on silence, each sent a healthy tunnel to
// the relay in a real run.)
func TestPathMonitor_HealthyIdleDirectPeerStaysDirect(t *testing.T) {
	f := newFakeTunnels()
	p := f.add("peer", "198.51.100.1:51820")
	p.LastHandshakeTime = t0
	m := newTestMonitor(f, t0, nil)
	ctx := context.Background()

	now := t0
	for i := 1; i <= 175; i++ { // just under three minutes, one look a second
		now = now.Add(time.Second)
		switch i % 50 {
		case 0:
			p.RxBytes += 32 // the peer's keepalive
		case 25:
			p.TxBytes += 32 // ours
		}
		m.look(ctx, now)
	}
	if len(f.overrides) != 0 {
		t.Fatalf("a healthy idle direct peer was sent to the relay: %v", f.overrides)
	}
	// The path dies while idle: keepalives go out, nothing comes back.
	for i := 1; i <= int(SilenceThreshold/time.Second)+1; i++ {
		now = now.Add(time.Second)
		if i%25 == 0 {
			p.TxBytes += 32
		}
		m.look(ctx, now)
	}
	if f.overrides["peer"] != "127.0.0.1:4peer" {
		t.Fatalf("a silent peer stayed direct: %v", f.overrides)
	}
}

// A path that dies under traffic is noticed in seconds: data goes out
// and WireGuard's own answer does not come back.
func TestPathMonitor_UnansweredTrafficGoesToRelayQuickly(t *testing.T) {
	f := newFakeTunnels()
	p := f.add("peer", "198.51.100.1:51820")
	p.LastHandshakeTime = t0
	m := newTestMonitor(f, t0, nil)
	ctx := context.Background()
	now := t0
	for i := 0; i < 30; i++ { // busy and answered
		now = now.Add(time.Second)
		p.TxBytes += 5000
		p.RxBytes += 5000
		m.look(ctx, now)
	}
	for i := 1; i <= int(UnansweredWindow/time.Second); i++ { // busy, unanswered
		now = now.Add(time.Second)
		p.TxBytes += 200
		m.look(ctx, now)
		if len(f.overrides) != 0 {
			t.Fatalf("fell back after only %d s without an answer", i)
		}
	}
	m.look(ctx, now.Add(time.Second))
	if f.overrides["peer"] != "127.0.0.1:4peer" {
		t.Fatalf("unanswered traffic stayed on a dead path: %v", f.overrides)
	}
}

func relayedPeer(t *testing.T) (*fakeTunnels, *pathMonitor, *device.PeerStats, time.Time) {
	t.Helper()
	f := newFakeTunnels()
	p := f.add("peer", "198.51.100.1:51820")
	m := newTestMonitor(f, t0, nil)
	now := t0.Add(DirectGrace)
	m.look(context.Background(), now)
	if !EndpointIsLoopback(p.Endpoint) {
		t.Fatalf("setup: peer not on the relay: %q", p.Endpoint)
	}
	p.LastHandshakeTime = now // connected through the relay
	return f, m, p, now
}

// A relayed peer whose direct path works returns to it at a probe.
func TestPathMonitor_ProbeReturnsARelayedPeerToDirect(t *testing.T) {
	f, m, p, now := relayedPeer(t)
	f.onStir = func([]string) { p.RxBytes += 100 } // answered, and the endpoint stayed direct
	m.probe(context.Background(), now.Add(10*time.Second))
	if len(f.overrides) != 0 || EndpointIsLoopback(p.Endpoint) {
		t.Fatalf("still relayed after a probe that was answered directly: overrides=%v endpoint=%q", f.overrides, p.Endpoint)
	}
	// And it is not sent straight back for an old handshake.
	p.LastHandshakeTime = now
	m.look(context.Background(), now.Add(20*time.Second))
	if len(f.overrides) != 0 {
		t.Fatalf("sent back to the relay right after returning: %v", f.overrides)
	}
}

// A probe whose answer came back through the relay has failed, even
// though an answer came: the peer returns to the relay and the next
// probe will use the next candidate. No answer at all fails too.
func TestPathMonitor_ProbeThatFailsRestoresTheRelay(t *testing.T) {
	for name, stir := range map[string]func(p *device.PeerStats, relay string){
		"answer through the relay": func(p *device.PeerStats, relay string) { p.RxBytes += 100; p.Endpoint = relay },
		"no answer":                func(*device.PeerStats, string) {},
	} {
		t.Run(name, func(t *testing.T) {
			f, m, p, now := relayedPeer(t)
			relay := p.Endpoint
			f.onStir = func([]string) { stir(p, relay) }
			m.probe(context.Background(), now.Add(10*time.Second))
			if f.overrides["peer"] != relay || p.Endpoint != relay {
				t.Fatalf("overrides=%v endpoint=%q, want the relay proxy %q again", f.overrides, p.Endpoint, relay)
			}
			if len(f.advanced) != 1 || f.advanced[0] != "peer" {
				t.Errorf("advanced = %v, want the peer moved to its next candidate", f.advanced)
			}
		})
	}
}

// When the other end's probe succeeds, WireGuard here starts hearing
// from a direct address. That is kept, not probed over or undone.
func TestPathMonitor_KeepsADirectPathThePeerOpened(t *testing.T) {
	f, m, p, now := relayedPeer(t)
	p.Endpoint = "203.0.113.77:40000" // WireGuard roamed
	p.RxBytes += 500
	m.look(context.Background(), now.Add(time.Second))
	if f.overrides["peer"] != "203.0.113.77:40000" {
		t.Fatalf("overrides = %v, want the learned direct address pinned", f.overrides)
	}
	stirred := false
	f.onStir = func([]string) { stirred = true }
	m.probe(context.Background(), now.Add(10*time.Second))
	if stirred {
		t.Error("probed a peer that is already direct")
	}
}

// A peer that is away answers through no path; it is not probed.
func TestPathMonitor_DoesNotProbeAnAbsentPeer(t *testing.T) {
	f, m, p, now := relayedPeer(t)
	p.LastHandshakeTime = time.Time{}
	stirred := false
	f.onStir = func([]string) { stirred = true }
	m.probe(context.Background(), now.Add(10*time.Second))
	if stirred || f.overrides["peer"] == "" {
		t.Fatalf("probed an absent peer (stirred=%v overrides=%v)", stirred, f.overrides)
	}
}

// When the other end falls back first, WireGuard here is moved onto the
// relay proxy by the packets that arrive. This end must then count the
// peer as relayed, so that it too tries the direct path again.
func TestPathMonitor_AdoptsARelayThePeerChose(t *testing.T) {
	f := newFakeTunnels()
	p := f.add("peer", "198.51.100.1:51820")
	m := newTestMonitor(f, t0, nil)
	now := t0.Add(time.Second)
	p.Endpoint, p.LastHandshakeTime, p.RxBytes = "127.0.0.1:40001", now, 92
	m.look(context.Background(), now)
	if f.overrides["peer"] != "127.0.0.1:40001" {
		t.Fatalf("overrides = %v, want the proxy WireGuard is already on", f.overrides)
	}
	f.onStir = func([]string) { p.RxBytes += 100 }
	m.probe(context.Background(), now.Add(10*time.Second))
	if len(f.overrides) != 0 || EndpointIsLoopback(p.Endpoint) {
		t.Fatalf("this end did not try the direct path: overrides=%v endpoint=%q", f.overrides, p.Endpoint)
	}
}
