// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"log/slog"
	"time"
)

const (
	relayRedialFirst = time.Second
	relayRedialMax   = 30 * time.Second
	// With no relay in use there is nothing to watch; look again later
	// in case one was opened.
	relayWatchIdle = 5 * time.Second
)

// watchRelay opens the relay session again when it ends by itself.
//
// current returns the live session's Done channel and URL, or a nil
// channel when no relay is in use. redial opens a new session at the
// URL and makes it the current one. wait sleeps and reports false when
// ctx ended.
//
// The states are: watching a session → (it ended, and nobody replaced
// it) → redialling with a growing wait → watching the new session. A
// session that ended because it was replaced is not redialled: current
// already names its successor.
func watchRelay(
	ctx context.Context,
	current func() (<-chan struct{}, string),
	redial func(context.Context, string) error,
	wait func(context.Context, time.Duration) bool,
) {
	for ctx.Err() == nil {
		done, url := current()
		if done == nil {
			if !wait(ctx, relayWatchIdle) {
				return
			}
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-done:
		}
		if ctx.Err() != nil {
			return
		}
		backoff := relayRedialFirst
		for {
			if now, _ := current(); now != done {
				break // replaced meanwhile
			}
			slog.Warn("relay connection lost; opening it again", "url", url)
			err := redial(ctx, url)
			if err == nil {
				slog.Info("relay connection restored", "url", url)
				break
			}
			if ctx.Err() != nil {
				return
			}
			slog.Warn("relay reconnect failed", "url", url, "err", err, "retry_in", backoff)
			if !wait(ctx, backoff) {
				return
			}
			if backoff *= 2; backoff > relayRedialMax {
				backoff = relayRedialMax
			}
		}
	}
}

// sleepCtxOK waits for d and reports whether ctx is still alive.
func sleepCtxOK(ctx context.Context, d time.Duration) bool {
	sleepCtx(ctx, d)
	return ctx.Err() == nil
}
