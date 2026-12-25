// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

type fakeRelays struct {
	mu      sync.Mutex
	done    chan struct{}
	url     string
	dials   []string
	failFor int
	waits   []time.Duration
}

func (f *fakeRelays) current() (<-chan struct{}, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.done == nil {
		return nil, ""
	}
	return f.done, f.url
}

func (f *fakeRelays) redial(_ context.Context, url string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dials = append(f.dials, url)
	if f.failFor > 0 {
		f.failFor--
		return errors.New("relay is down")
	}
	f.done = make(chan struct{})
	return nil
}

func (f *fakeRelays) wait(ctx context.Context, d time.Duration) bool {
	f.mu.Lock()
	f.waits = append(f.waits, d)
	f.mu.Unlock()
	select {
	case <-ctx.Done():
		return false
	case <-time.After(time.Millisecond):
		return true
	}
}

func (f *fakeRelays) dialCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.dials)
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// A relay that restarts ends the session. Nothing noticed, so relayed
// peers stayed unreachable until the process was restarted.
func TestWatchRelayOpensALostSessionAgain(t *testing.T) {
	f := &fakeRelays{done: make(chan struct{}), url: "wss://relay.example/ws", failFor: 3}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go watchRelay(ctx, f.current, f.redial, f.wait)

	first := f.done
	close(first) // the connection is lost

	eventually(t, "the session to be opened again", func() bool {
		now, _ := f.current()
		return now != (<-chan struct{})(first) && f.dialCount() == 4
	})
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, u := range f.dials {
		if u != "wss://relay.example/ws" {
			t.Fatalf("redialled %q", u)
		}
	}
	// Three failures: the waits between them grow.
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}
	if len(f.waits) < 3 || f.waits[0] != want[0] || f.waits[1] != want[1] || f.waits[2] != want[2] {
		t.Fatalf("waits %v, want they start %v", f.waits, want)
	}
}

// A session that ended because another replaced it is not redialled.
func TestWatchRelayLeavesAReplacedSessionAlone(t *testing.T) {
	f := &fakeRelays{done: make(chan struct{}), url: "wss://a.example/ws"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go watchRelay(ctx, f.current, f.redial, f.wait)

	f.mu.Lock()
	old := f.done
	f.done, f.url = make(chan struct{}), "wss://b.example/ws" // the swap commits first…
	f.mu.Unlock()
	close(old) // …then closes the old session

	time.Sleep(50 * time.Millisecond)
	if n := f.dialCount(); n != 0 {
		t.Fatalf("redialled %d times after a swap", n)
	}
}

func TestWatchRelayStopsWithItsContext(t *testing.T) {
	f := &fakeRelays{} // no relay in use
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { watchRelay(ctx, f.current, f.redial, f.wait); close(stopped) }()
	cancel()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("did not stop")
	}
}
