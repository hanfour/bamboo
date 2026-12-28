// SPDX-License-Identifier: Apache-2.0

//go:build linux

package screen

import (
	"context"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

func TestAudioCommandRunsAndIsKilled(t *testing.T) {
	// yes writes "y\n" for ever: 0x79 0x0a as s16le is 2681, a sound.
	s := NewAudioSource(AudioConfig{Command: []string{"yes"}})
	defer s.Close()
	l := s.Listen()
	kind, _, pcm := nextFrame(t, l)
	if kind != audioKindPCM || pcm[0] != 'y' || pcm[1] != '\n' {
		t.Fatalf("frame from the command: kind %d, % x", kind, pcm[:4])
	}
	done := make(chan struct{})
	go func() { s.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not end the capture command")
	}
}

func TestAudioCommandFailureIsReported(t *testing.T) {
	s := NewAudioSource(AudioConfig{Command: []string{"sh", "-c", "echo no server here >&2; exit 1"}})
	defer s.Close()
	r, err := s.openCommand(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.ReadAll(r)
	if err == nil || !strings.Contains(err.Error(), "no server here") {
		t.Errorf("err = %v, want the command's own message", err)
	}
	if AudioAvailable([]string{"bamboo-no-such-recorder"}) {
		t.Error("a missing program was reported as available")
	}
}

// The agent runs as root; the capture command must run as the desktop
// user and find that user's sound server.
func TestAudioCommandRunsAsOwner(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to switch user")
	}
	s := NewAudioSource(AudioConfig{
		Command: []string{"sh", "-c", `echo "$(id -u):$(id -g):$(id -G):$XDG_RUNTIME_DIR"`},
		Owner:   &[2]int{65534, 65534},
	})
	defer s.Close()
	r, err := s.openCommand(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	out, _ := io.ReadAll(r)
	if got, want := strings.TrimSpace(string(out)), "65534:65534:65534:/run/user/65534"; got != want {
		t.Errorf("command ran as %q, want %q", got, want)
	}
}
