// SPDX-License-Identifier: Apache-2.0

package sync

import (
	"context"
	"log/slog"
	"time"

	"github.com/hanfour/bamboo/clients/core/device"
	"github.com/hanfour/bamboo/clients/core/wg"
)

// FallbackThreshold is how long bamboo waits for a peer's first
// successful WireGuard handshake before declaring the direct
// endpoint dead and switching that peer to the relay. 60s is
// generous: a healthy LAN handshake completes in ~50ms; even slow
// transcontinental WiFi takes <1s.
const FallbackThreshold = 60 * time.Second

// RelayFallbackInterval is how often the monitor checks per-peer
// stats. 15s strikes a balance: fast enough that fallback feels
// snappy, slow enough that we don't burn cycles polling.
const RelayFallbackInterval = 15 * time.Second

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

// RunRelayFallback periodically checks per-peer last-handshake time
// against FallbackThreshold. Peers stale longer than that get
// swapped to their relay proxy endpoint via Reapply. The monitor does
// not switch them back to direct because a successful relay handshake
// would be the "last_handshake" we'd be checking.
//
// startedAt is the time the device was first configured; we don't
// declare any peer stale before then + FallbackThreshold so the
// initial handshake has time to complete. A peer that appears later
// gets the same grace from the moment the monitor first sees it.
func RunRelayFallback(
	ctx context.Context,
	stats StatsProvider,
	reapply Reapplier,
	relays RelayResolver,
	startedAt time.Time,
) {
	// A fixed, empty map can never name a relay endpoint. A live
	// resolver can, for peers that are yet to join.
	if m, fixed := relays.(PeerRelayMap); relays == nil || (fixed && len(m) == 0) {
		return
	}
	t := time.NewTicker(RelayFallbackInterval)
	defer t.Stop()

	runRelayFallback(ctx, stats, reapply, relays, startedAt, t.C)
}

func runRelayFallback(ctx context.Context, stats StatsProvider, reapply Reapplier, relays RelayResolver, startedAt time.Time, ticks <-chan time.Time) {
	overrides := make(map[string]string)
	// since is when each peer's wait for a direct handshake began:
	// start-up for the peers there at the first look, the look itself
	// for one that turned up later.
	since := make(map[string]time.Time)
	first := true
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticks:
			// Every tick looks, from the first: that is how the
			// monitor learns when each peer turned up.
			snapshot, err := stats.Stats()
			if err != nil {
				slog.Debug("relay-fallback stats", "err", err)
				continue
			}
			pending := make(map[string]string, len(overrides))
			for key, endpoint := range overrides {
				pending[key] = endpoint
			}
			changed := false
			present := make(map[string]bool, len(snapshot))
			for _, p := range snapshot {
				present[p.PublicKey] = true
				if _, known := since[p.PublicKey]; !known {
					if first {
						since[p.PublicKey] = startedAt
					} else {
						since[p.PublicKey] = now
					}
				}
				if _, alreadySwapped := overrides[p.PublicKey]; alreadySwapped {
					continue
				}
				if now.Sub(since[p.PublicKey]) < FallbackThreshold {
					continue
				}
				stale := p.LastHandshakeTime.IsZero() ||
					now.Sub(p.LastHandshakeTime) > FallbackThreshold
				if !stale {
					continue
				}
				// Asked only now: a live resolver opens a proxy on
				// the first ask, and a peer that connects directly
				// should not cost one.
				relayEP, hasRelay := relays.RelayEndpoint(p.PublicKey)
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
				changed = true
			}
			first = false
			for k := range since {
				if !present[k] {
					delete(since, k) // gone; if it returns it waits afresh
				}
			}
			if changed {
				if err := reapply.Reapply(ctx, pending); err != nil {
					slog.Warn("relay-fallback reapply", "err", err)
				} else {
					overrides = pending
				}
			}
		}
	}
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
