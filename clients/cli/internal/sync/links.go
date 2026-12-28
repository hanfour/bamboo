// SPDX-License-Identifier: Apache-2.0

package sync

import (
	"net"
	"net/netip"
	gosync "sync"
	"time"

	"github.com/hanfour/bamboo/clients/core/device"
)

// LinkReport is one tunnel as this device sees it, sent to the
// controller on heartbeat so the console can show how each pair of
// devices is connected.
type LinkReport struct {
	PublicKey string
	// Path is "direct" or "relay".
	Path string
	// LatencyMs is a measured round trip; nil when none was measured.
	LatencyMs       *int32
	RxBytes         uint64
	TxBytes         uint64
	LastHandshakeAt time.Time
}

// LinkLiveFor is how long after its last handshake a tunnel counts as
// up. WireGuard renews a session in use every two minutes and drops an
// unused one after three; past that the peer is configured, not
// connected.
const LinkLiveFor = 3 * time.Minute

// BuildLinks turns WireGuard's per-peer state into link reports: one
// per peer with a live session. A peer reached through the relay has
// the relay's local proxy as its endpoint, which is always on
// loopback; any other endpoint is the peer itself. latency may be nil.
// The result is never nil, so a device with no tunnel up says so
// instead of saying nothing.
func BuildLinks(stats []device.PeerStats, now time.Time, latency func(publicKey string) (int32, bool)) []LinkReport {
	out := make([]LinkReport, 0, len(stats))
	for _, p := range stats {
		if p.LastHandshakeTime.IsZero() || now.Sub(p.LastHandshakeTime) > LinkLiveFor {
			continue
		}
		l := LinkReport{
			PublicKey:       p.PublicKey,
			Path:            "direct",
			RxBytes:         p.RxBytes,
			TxBytes:         p.TxBytes,
			LastHandshakeAt: p.LastHandshakeTime,
		}
		if EndpointIsLoopback(p.Endpoint) {
			l.Path = "relay"
		}
		if latency != nil {
			if ms, ok := latency(p.PublicKey); ok {
				l.LatencyMs = &ms
			}
		}
		out = append(out, l)
	}
	return out
}

// EndpointIsLoopback reports whether a WireGuard endpoint is a local
// relay proxy rather than an address on a network.
func EndpointIsLoopback(endpoint string) bool {
	ap, err := netip.ParseAddrPort(endpoint)
	if err != nil {
		host, _, herr := net.SplitHostPort(endpoint)
		if herr != nil {
			return false
		}
		a, aerr := netip.ParseAddr(host)
		return aerr == nil && a.IsLoopback()
	}
	return ap.Addr().IsLoopback()
}

// Pinger measures round trips to a set of addresses in one go. A
// missing entry in the result means no answer.
type Pinger func(targets []netip.Addr, timeout time.Duration) map[netip.Addr]time.Duration

// LatencyProber keeps a recent round-trip time per peer.
//
// It only probes a tunnel that carried traffic since the last look. A
// probe is traffic, and traffic is what keeps a WireGuard session
// alive: probing every configured peer would hold every tunnel of the
// mesh open for ever, and probing every live one would never let an
// idle one close.
type LatencyProber struct {
	ping Pinger
	now  func() time.Time

	mu      gosync.Mutex
	bytes   map[string]uint64 // rx+tx at the last look
	results map[string]latencyResult
}

type latencyResult struct {
	ms int32
	at time.Time
}

const (
	// probeTrafficFloor is how many bytes a tunnel must have moved
	// since the last look to count as in use. A probe and its answer,
	// with a keepalive and a handshake thrown in, stay well under it.
	probeTrafficFloor = 1024
	// latencyKeepFor is how long a measurement is reported after it
	// was taken.
	latencyKeepFor = 5 * time.Minute
	probeTimeout   = 2 * time.Second
)

// NewLatencyProber returns a prober that measures with ping. A nil
// ping yields a prober that never has a measurement.
func NewLatencyProber(ping Pinger) *LatencyProber {
	return &LatencyProber{ping: ping, now: time.Now, bytes: map[string]uint64{}, results: map[string]latencyResult{}}
}

// Probe looks at the tunnels once and pings the far end of each one in
// use. addrOf maps a public key to the peer's address on the mesh.
func (p *LatencyProber) Probe(stats []device.PeerStats, addrOf func(publicKey string) (netip.Addr, bool)) {
	if p == nil || p.ping == nil {
		return
	}
	now := p.now()
	var targets []netip.Addr
	keyOf := map[netip.Addr]string{}
	p.mu.Lock()
	seen := make(map[string]bool, len(stats))
	for _, s := range stats {
		seen[s.PublicKey] = true
		total := s.RxBytes + s.TxBytes
		prev, known := p.bytes[s.PublicKey]
		p.bytes[s.PublicKey] = total
		live := !s.LastHandshakeTime.IsZero() && now.Sub(s.LastHandshakeTime) <= LinkLiveFor
		// Counters start again when the interface does; a smaller
		// total is a restart, not negative traffic.
		inUse := known && total >= prev && total-prev >= probeTrafficFloor
		if !live || !inUse {
			continue
		}
		addr, ok := addrOf(s.PublicKey)
		if !ok {
			continue
		}
		targets = append(targets, addr)
		keyOf[addr] = s.PublicKey
	}
	for k := range p.bytes {
		if !seen[k] {
			delete(p.bytes, k)
			delete(p.results, k)
		}
	}
	p.mu.Unlock()
	if len(targets) == 0 {
		return
	}
	rtts := p.ping(targets, probeTimeout)
	p.mu.Lock()
	defer p.mu.Unlock()
	for addr, rtt := range rtts {
		ms := rtt.Milliseconds()
		if ms < 1 {
			ms = 1 // a sub-millisecond answer is still an answer
		}
		p.results[keyOf[addr]] = latencyResult{ms: int32(min(ms, 60_000)), at: now} //nolint:gosec // bounded above
	}
}

// Latency returns the last measurement for the peer, if recent.
func (p *LatencyProber) Latency(publicKey string) (int32, bool) {
	if p == nil {
		return 0, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	r, ok := p.results[publicKey]
	if !ok || p.now().Sub(r.at) > latencyKeepFor {
		return 0, false
	}
	return r.ms, true
}
