// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"io"
	"log/slog"
	"sync"
	"testing"
)

func testSession(key byte) *session {
	var pub [PubKeyLen]byte
	pub[0] = key
	return &session{
		key:          sessionKey{tenant: "t", pubkey: pub},
		pubkey:       pub,
		send:         make(chan []byte, 64),
		done:         make(chan struct{}),
		peerGoneSent: make(map[[PubKeyLen]byte]struct{}),
	}
}

// A client that reconnects replaces its session while other clients are
// still forwarding to the old one. Forwarding looks the destination up,
// lets go of the lock and then sends, so the old session can be ended
// in between; that send must be harmless. It used to be a send on a
// closed channel, which panics, and the relay has no recover: one
// client's reconnect could take every client's relay path down.
func TestForwardWhileTheDestinationIsReplaced(t *testing.T) {
	s := New(Options{Log: slog.New(slog.NewTextHandler(io.Discard, nil)), AllowNoAuth: true})
	sender := testSession(1)
	s.register(sender)
	var dst [PubKeyLen]byte
	dst[0] = 2

	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				s.forward(sender, PacketFrame{DstKey: dst, Body: []byte("x")})
			}
		}
	}()
	for i := 0; i < 20000; i++ {
		a := testSession(2)
		s.register(a)
		b := testSession(2)
		s.register(b) // replaces a
		s.unregister(a)
		s.unregister(b)
	}
	close(stop)
	wg.Wait()
}

// A session that was replaced keeps reading until its connection is
// closed, and may be told a peer is gone after it has ended.
func TestAReplacedSessionCanStillBeAnswered(t *testing.T) {
	s := New(Options{Log: slog.New(slog.NewTextHandler(io.Discard, nil)), AllowNoAuth: true})
	old := testSession(1)
	s.register(old)
	s.register(testSession(1))
	select {
	case <-old.done:
	default:
		t.Fatal("the replaced session was not ended")
	}
	var gone [PubKeyLen]byte
	gone[0] = 9
	s.forward(old, PacketFrame{DstKey: gone, Body: []byte("x")})
	s.unregister(old) // ending twice is harmless
	if _, ok := s.sessions[old.key]; !ok {
		t.Fatal("ending the old session removed the one that replaced it")
	}
}
