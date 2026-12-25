// SPDX-License-Identifier: Apache-2.0

package sync

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/hanfour/bamboo/clients/core/device"
)

type retryStats struct{}

func (retryStats) Stats() ([]device.PeerStats, error) {
	return []device.PeerStats{{PublicKey: "peer"}}, nil
}

type retryReapplier struct {
	calls chan map[string]string
	count int
}

func (r *retryReapplier) Reapply(_ context.Context, overrides map[string]string) error {
	r.count++
	r.calls <- overrides
	if r.count == 1 {
		return errors.New("injected failure")
	}
	return nil
}
func TestFallbackRetriesFailedApply(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	ticks := make(chan time.Time)
	r := &retryReapplier{calls: make(chan map[string]string, 2)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		runRelayFallback(ctx, retryStats{}, r, PeerRelayMap{"peer": "relay"}, time.Now().Add(-time.Hour), ticks)
	}()
	defer func() { cancel(); <-done }()
	for i := 0; i < 2; i++ {
		ticks <- time.Now()
		select {
		case got := <-r.calls:
			if got["peer"] != "relay" {
				t.Fatal("missing retry overlay")
			}
		case <-time.After(time.Second):
			t.Fatal("failed fallback not retried")
		}
	}
}

type scriptedStats struct{ next chan []device.PeerStats }

func (s scriptedStats) Stats() ([]device.PeerStats, error) { return <-s.next, nil }

type recordingReapplier struct{ calls chan map[string]string }

func (r recordingReapplier) Reapply(_ context.Context, overrides map[string]string) error {
	cp := make(map[string]string, len(overrides))
	for k, v := range overrides {
		cp[k] = v
	}
	r.calls <- cp
	return nil
}

// A peer that joins after this device started must fall back to the
// relay like any other — after its own wait for a direct handshake,
// not before, and through a resolver that is only asked when needed.
func TestFallbackCoversAPeerThatJoinedLater(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	ticks := make(chan time.Time)
	stats := scriptedStats{next: make(chan []device.PeerStats, 1)}
	reapply := recordingReapplier{calls: make(chan map[string]string, 4)}
	var asked []string
	resolver := RelayResolverFunc(func(key string) (string, bool) {
		asked = append(asked, key)
		return "127.0.0.1:1" + key, true
	})
	start := time.Unix(1_800_000_000, 0)
	done := make(chan struct{})
	go func() {
		defer close(done)
		runRelayFallback(ctx, stats, reapply, resolver, start, ticks)
	}()
	defer func() { cancel(); <-done }()

	look := func(at time.Duration, peers ...device.PeerStats) {
		stats.next <- peers
		ticks <- start.Add(at)
	}
	expectNone := func(why string) {
		t.Helper()
		select {
		case got := <-reapply.calls:
			t.Fatalf("%s: fell back early: %v", why, got)
		case <-time.After(50 * time.Millisecond):
		}
	}
	connected := device.PeerStats{PublicKey: "old", LastHandshakeTime: start.Add(10 * time.Hour)}

	// Start-up: nobody but a peer that connects directly.
	look(15*time.Second, connected)
	expectNone("a connected peer")
	// Much later a new peer appears and cannot be reached directly.
	late := 2 * time.Hour
	look(late, connected, device.PeerStats{PublicKey: "new"})
	expectNone("a peer first seen this instant")
	look(late+FallbackThreshold-time.Second, connected, device.PeerStats{PublicKey: "new"})
	expectNone("a peer still inside its wait")
	if len(asked) != 0 {
		t.Fatalf("resolver asked before any peer needed the relay: %v", asked)
	}
	look(late+FallbackThreshold+time.Second, connected, device.PeerStats{PublicKey: "new"})
	select {
	case got := <-reapply.calls:
		if len(got) != 1 || got["new"] != "127.0.0.1:1new" {
			t.Fatalf("overrides = %v, want only the new peer on its relay proxy", got)
		}
	case <-time.After(time.Second):
		t.Fatal("a peer that joined later never fell back to the relay")
	}
	if len(asked) != 1 || asked[0] != "new" {
		t.Errorf("resolver asked for %v, want only the peer that needed it", asked)
	}
}
