// SPDX-License-Identifier: Apache-2.0

package sync

import (
	"context"
	"log/slog"
	"time"

	"github.com/hanfour/bamboo/clients/core/device"
	"github.com/hanfour/bamboo/clients/core/wg"
)

// DirectGrace is how long a peer is given to complete a first direct
// handshake before its traffic is sent through the relay. WireGuard
// tries at once and again five seconds later; a peer that is reachable
// answers the first try in one round trip, so four seconds lets the
// second try already go through the relay. Being wrong costs little:
// the relayed peer is tried directly again at the next probe slot.
const DirectGrace = 4 * time.Second

// UnansweredWindow is how long a connected direct peer may leave
// traffic unanswered before its path is taken for dead. WireGuard
// answers data within ten seconds even when the application above it
// has nothing to say, so fifteen seconds of sending (unansweredBytes or
// more — a lone keepalive is not traffic) with nothing coming back
// means the packets are not arriving.
const UnansweredWindow = 15 * time.Second

const unansweredBytes = 300

// SilenceThreshold is the same judgement for an idle peer, which sends
// only keepalives. Two idle ends take turns at those, so each hears the
// other only every 50 seconds; a live path is never silent for 80.
//
// The age of the last handshake cannot be the test for either:
// WireGuard renews it only every two minutes, and a 60-second limit on
// it sent every healthy tunnel to the relay.
const SilenceThreshold = 80 * time.Second

// RelayFallbackInterval is how often the monitor looks at the tunnels.
const RelayFallbackInterval = time.Second

// ProbeSlot is the rhythm on which a relayed peer is tried directly
// again. Slots sit on the wall clock, so the two ends of a relayed
// pair try at the same moment: each then sends towards the other,
// which is what lets a pair behind address translators open a path.
const ProbeSlot = 30 * time.Second

// probeEager is how long after falling back every slot is used; from
// then on only every fourth (still the same ones at both ends).
const probeEager = 5 * time.Minute

// PeerRelayMap maps a peer's WireGuard public key (base64) to the
// localhost UDP endpoint where the relay client is listening for
// that peer ("127.0.0.1:<port>"). Empty mapping disables fallback.
type PeerRelayMap map[string]string

// RelayEndpoint implements RelayResolver for a fixed set of peers.
func (m PeerRelayMap) RelayEndpoint(publicKey string) (string, bool) {
	ep, ok := m[publicKey]
	return ep, ok
}

// RelayResolver says where a peer is reached through the relay. The
// daemon's resolver asks the live relay session, which opens a proxy
// for a peer the first time it is asked — so a peer that joined after
// start-up falls back like one that was there from the beginning. A
// fixed map could only ever know the peers present when it was built.
type RelayResolver interface {
	RelayEndpoint(publicKey string) (endpoint string, ok bool)
}

// RelayResolverFunc adapts a function to RelayResolver.
type RelayResolverFunc func(publicKey string) (string, bool)

// RelayEndpoint implements RelayResolver.
func (f RelayResolverFunc) RelayEndpoint(publicKey string) (string, bool) { return f(publicKey) }

// StatsProvider is the subset of device.Device the monitor consumes.
// Tests inject a fake.
type StatsProvider interface {
	Stats() ([]device.PeerStats, error)
}

// Reapplier rebuilds the device config given a peer-pubkey ->
// endpoint override map and re-applies it.
type Reapplier interface {
	Reapply(ctx context.Context, endpointOverrides map[string]string) error
}

// Stirrer sends a little traffic to the given peers through their
// tunnels and returns when it has been answered or given up on. The
// monitor uses it to find out whether a direct path carries traffic.
type Stirrer interface {
	Stir(ctx context.Context, publicKeys []string)
}

// candidateAdvancer is implemented by a Reapplier that can move a peer
// on to its next direct candidate, so that successive probes do not
// keep trying the same dead address.
type candidateAdvancer interface {
	NextCandidate(publicKey string)
}

// RunRelayFallback keeps every peer on the best path that works.
//
//   - A peer with no direct handshake DirectGrace after it was first
//     seen is sent through the relay.
//   - A connected direct peer that has been silent for SilenceThreshold
//     is sent through the relay.
//   - A relayed peer is tried directly again on every probe slot (see
//     ProbeSlot): its endpoint is put back to the direct candidate, stir
//     sends a few packets, and the peer stays direct if WireGuard is
//     then receiving from a direct address. Otherwise it goes back to
//     the relay and the next probe uses the next candidate. A probe of
//     a busy peer costs almost nothing when it fails: the first packet
//     that still arrives through the relay moves WireGuard back there.
//   - A relayed peer that WireGuard has moved to a direct address by
//     itself (the other end's probe succeeded) is kept there.
//
// startedAt is when the device was configured: the peers present at
// the first look are given their grace from then, later ones from when
// they are first seen. With a nil stir no peer returns to direct.
func RunRelayFallback(
	ctx context.Context,
	stats StatsProvider,
	reapply Reapplier,
	relays RelayResolver,
	startedAt time.Time,
	stir Stirrer,
) {
	// A fixed, empty map can never name a relay endpoint. A live
	// resolver can, for peers that are yet to join.
	if m, fixed := relays.(PeerRelayMap); relays == nil || (fixed && len(m) == 0) {
		return
	}
	t := time.NewTicker(RelayFallbackInterval)
	defer t.Stop()
	slots := make(chan time.Time)
	go func() {
		for {
			now := time.Now()
			timer := time.NewTimer(now.Truncate(ProbeSlot).Add(ProbeSlot).Sub(now))
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case at := <-timer.C:
				select {
				case slots <- at:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	runRelayFallback(ctx, stats, reapply, relays, startedAt, t.C, slots, stir)
}

// peerPath is what the monitor remembers about one peer.
type peerPath struct {
	since     time.Time // start of its wait for a direct handshake
	rx        uint64    // last received-bytes count seen
	rxAt      time.Time // when that count last changed
	txAtRx    uint64    // sent-bytes count at that moment
	relayedAt time.Time // when it was last sent to the relay
}

type pathMonitor struct {
	stats     StatsProvider
	reapply   Reapplier
	relays    RelayResolver
	stir      Stirrer
	startedAt time.Time
	first     bool
	// overrides is the endpoint this monitor wants for a peer in place
	// of its direct candidate: a relay proxy (a loopback address), or
	// the direct address WireGuard learned when the other end moved
	// the pair off the relay.
	overrides map[string]string
	peers     map[string]*peerPath
}

func runRelayFallback(ctx context.Context, stats StatsProvider, reapply Reapplier, relays RelayResolver, startedAt time.Time, ticks, slots <-chan time.Time, stir Stirrer) {
	m := &pathMonitor{
		stats: stats, reapply: reapply, relays: relays, stir: stir, startedAt: startedAt, first: true,
		overrides: make(map[string]string), peers: make(map[string]*peerPath),
	}
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticks:
			m.look(ctx, now)
		case now := <-slots:
			m.probe(ctx, now)
		}
	}
}

// relayed reports the relay proxy a peer is on, if it is on one.
func (m *pathMonitor) relayed(publicKey string) (string, bool) {
	ep, ok := m.overrides[publicKey]
	return ep, ok && EndpointIsLoopback(ep)
}

func (m *pathMonitor) look(ctx context.Context, now time.Time) {
	snapshot, err := m.stats.Stats()
	if err != nil {
		slog.Debug("relay-fallback stats", "err", err)
		return
	}
	pending := make(map[string]string, len(m.overrides))
	for key, endpoint := range m.overrides {
		pending[key] = endpoint
	}
	changed := false
	present := make(map[string]bool, len(snapshot))
	var moved []*peerPath
	for _, p := range snapshot {
		present[p.PublicKey] = true
		st := m.peers[p.PublicKey]
		if st == nil {
			st = &peerPath{since: now, rx: p.RxBytes, rxAt: now, txAtRx: p.TxBytes}
			if m.first {
				st.since = m.startedAt
			}
			m.peers[p.PublicKey] = st
		}
		if p.RxBytes != st.rx {
			st.rx, st.rxAt, st.txAtRx = p.RxBytes, now, p.TxBytes
		}
		if relayEP, on := m.relayed(p.PublicKey); on {
			// WireGuard follows the address it last heard from. Off
			// the proxy means the other end reached us directly.
			if p.Endpoint != "" && p.Endpoint != relayEP && !EndpointIsLoopback(p.Endpoint) {
				slog.Info("peer moved the pair to a direct path", "peer", shortKey(p.PublicKey), "direct", p.Endpoint)
				pending[p.PublicKey] = p.Endpoint
				st.rxAt, st.txAtRx = now, p.TxBytes
				changed = true
			}
			continue
		}
		// The other end fell back first and its packets arrived through
		// the relay: WireGuard answers on the proxy already. Take that
		// as this end's choice too, so that it also tries the direct
		// path again — a pair behind address translators needs both.
		if EndpointIsLoopback(p.Endpoint) {
			pending[p.PublicKey] = p.Endpoint
			moved = append(moved, st)
			changed = true
			continue
		}
		var dead bool
		if p.LastHandshakeTime.IsZero() || now.Sub(p.LastHandshakeTime) > HandshakeFreshness {
			dead = now.Sub(st.since) >= DirectGrace
		} else {
			quiet := now.Sub(st.rxAt)
			dead = quiet > SilenceThreshold ||
				(quiet > UnansweredWindow && p.TxBytes >= st.txAtRx+unansweredBytes)
		}
		if !dead {
			continue
		}
		// Asked only now: a live resolver opens a proxy on the first
		// ask, and a peer that connects directly should not cost one.
		relayEP, hasRelay := m.relays.RelayEndpoint(p.PublicKey)
		if !hasRelay {
			continue
		}
		slog.Info("relay fallback engaged",
			"peer", shortKey(p.PublicKey),
			"last_handshake", p.LastHandshakeTime,
			"direct", p.Endpoint,
			"relay", relayEP,
		)
		pending[p.PublicKey] = relayEP
		moved = append(moved, st)
		changed = true
	}
	m.first = false
	for k := range m.peers {
		if !present[k] {
			delete(m.peers, k) // gone; if it returns it waits afresh
			delete(pending, k)
			delete(m.overrides, k)
		}
	}
	if !changed {
		return
	}
	if err := m.reapply.Reapply(ctx, pending); err != nil {
		slog.Warn("relay-fallback reapply", "err", err)
		return
	}
	m.overrides = pending
	for _, st := range moved {
		st.relayedAt = now
	}
}

// probe tries the relayed peers directly. See RunRelayFallback.
func (m *pathMonitor) probe(ctx context.Context, now time.Time) {
	if m.stir == nil {
		return
	}
	before, err := m.stats.Stats()
	if err != nil {
		return
	}
	every := now.Unix()/int64(ProbeSlot/time.Second)%4 == 0
	rx := make(map[string]uint64)
	relayOf := make(map[string]string)
	var due []string
	for _, p := range before {
		relayEP, on := m.relayed(p.PublicKey)
		st := m.peers[p.PublicKey]
		if !on || st == nil || !EndpointIsLoopback(p.Endpoint) {
			continue
		}
		// A peer that is not answering through the relay either is
		// away; there is nobody to open a path with.
		if p.LastHandshakeTime.IsZero() || now.Sub(p.LastHandshakeTime) > HandshakeFreshness {
			continue
		}
		if !every && now.Sub(st.relayedAt) > probeEager {
			continue
		}
		due = append(due, p.PublicKey)
		rx[p.PublicKey] = p.RxBytes
		relayOf[p.PublicKey] = relayEP
	}
	if len(due) == 0 {
		return
	}
	trial := make(map[string]string, len(m.overrides))
	for key, endpoint := range m.overrides {
		trial[key] = endpoint
	}
	for _, key := range due {
		trial[key] = "" // back to the direct candidate
	}
	if err := m.reapply.Reapply(ctx, trial); err != nil {
		slog.Warn("direct probe reapply", "err", err)
		return
	}
	for _, key := range due {
		delete(m.overrides, key)
	}
	m.stir.Stir(ctx, due)

	after, err := m.stats.Stats()
	got := make(map[string]device.PeerStats, len(after))
	for _, p := range after {
		got[p.PublicKey] = p
	}
	restore := make(map[string]string, len(m.overrides)+len(due))
	for key, endpoint := range m.overrides {
		restore[key] = endpoint
	}
	failed := 0
	for _, key := range due {
		p, ok := got[key]
		// Direct only if WireGuard is hearing from a direct address
		// and heard something new: an answer that came back through
		// the relay moves the endpoint onto the proxy again.
		if err == nil && ok && p.Endpoint != "" && !EndpointIsLoopback(p.Endpoint) && p.RxBytes > rx[key] {
			slog.Info("direct path restored", "peer", shortKey(key), "direct", p.Endpoint)
			if st := m.peers[key]; st != nil {
				st.rx, st.rxAt, st.txAtRx = p.RxBytes, now, p.TxBytes
			}
			continue
		}
		restore[key] = relayOf[key]
		failed++
		if adv, can := m.reapply.(candidateAdvancer); can {
			adv.NextCandidate(key)
		}
	}
	if failed == 0 {
		return
	}
	if err := m.reapply.Reapply(ctx, restore); err != nil {
		// The peers are on a direct address that does not answer.
		// They read as silent or never connected, so look() sends
		// them back to the relay.
		slog.Warn("direct probe restore", "err", err)
		for _, key := range due {
			if st := m.peers[key]; st != nil && restore[key] != "" {
				st.since, st.rxAt = time.Time{}, time.Time{}
			}
		}
		return
	}
	m.overrides = restore
}

// ApplyEndpointOverrides returns a copy of cfg with each peer's
// Endpoint replaced when overrides[<base64 pubkey>] is non-empty.
// Production reappliers call this then hand the result to dev.Apply.
func ApplyEndpointOverrides(cfg *wg.DeviceConfig, overrides map[string]string) *wg.DeviceConfig {
	if len(overrides) == 0 || cfg == nil {
		return cfg
	}
	out := *cfg
	out.Peers = make([]wg.PeerConfig, len(cfg.Peers))
	copy(out.Peers, cfg.Peers)
	for i := range out.Peers {
		if ep, ok := overrides[out.Peers[i].PublicKey.Base64()]; ok && ep != "" {
			out.Peers[i].Endpoint = ep
		}
	}
	return &out
}

func shortKey(b64 string) string {
	if len(b64) < 6 {
		return b64
	}
	return b64[:6]
}
