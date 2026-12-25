// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"image/png"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"

	clientsync "github.com/hanfour/bamboo/clients/cli/internal/sync"
	bamboov1 "github.com/hanfour/bamboo/proto/gen/go/bamboo/v1"
)

func TestMeshAllowFollowsThePeerCache(t *testing.T) {
	cache := clientsync.New(&bamboov1.Peer{Id: "self", Ip: "100.64.0.1"}, []*bamboov1.Peer{
		{Id: "a", Hostname: "laptop", Ip: "100.64.0.2"},
		{Id: "b", Ip: "100.64.0.3/32"},
	})
	allow := meshAllow(cache)
	if who, ok := allow(netip.MustParseAddr("100.64.0.2")); !ok || who != "laptop" {
		t.Errorf("known peer: %q %v", who, ok)
	}
	if who, ok := allow(netip.MustParseAddr("100.64.0.3")); !ok || who != "100.64.0.3" {
		t.Errorf("peer with prefix and no name: %q %v", who, ok)
	}
	if _, ok := allow(netip.MustParseAddr("100.64.0.9")); ok {
		t.Error("an address that is not a peer was admitted")
	}
	cache.Replace(&bamboov1.Peer{Id: "self", Ip: "100.64.0.1"}, nil, 1)
	if _, ok := allow(netip.MustParseAddr("100.64.0.2")); ok {
		t.Error("a peer that left the mesh was still admitted")
	}
	if got := meshPeers(cache)(); len(got) != 0 {
		t.Errorf("peers after leave = %v", got)
	}
}

func TestIsLoopbackListen(t *testing.T) {
	for addr, want := range map[string]bool{
		"": true, "127.0.0.1:5900": true, "[::1]:5900": true, "localhost:1": true,
		":5900": false, "0.0.0.0:5900": false, "100.64.0.1:5900": false, "nonsense": false,
	} {
		if got := isLoopbackListen(addr); got != want {
			t.Errorf("isLoopbackListen(%q) = %v, want %v", addr, got, want)
		}
	}
}

func TestScreenPassword(t *testing.T) {
	t.Setenv(screenPasswordEnv, "from-env")
	if pw, err := screenPassword(""); err != nil || pw != "from-env" {
		t.Errorf("env: %q %v", pw, err)
	}
	f := filepath.Join(t.TempDir(), "pw")
	if err := os.WriteFile(f, []byte("from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if pw, err := screenPassword(f); err != nil || pw != "from-file" {
		t.Errorf("file: %q %v", pw, err)
	}
	if err := os.WriteFile(f, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := screenPassword(f); err == nil {
		t.Error("an empty password file was accepted")
	}
}

func TestScreenServeRefusesOpenAddressWithoutPassword(t *testing.T) {
	t.Setenv(screenPasswordEnv, "")
	flagScreenListen, flagScreenWeb, flagScreenDisplay, flagScreenPassFile = "0.0.0.0:0", "off", "test", ""
	t.Cleanup(func() { flagScreenListen, flagScreenWeb, flagScreenDisplay = "", "", "" })
	screenServeCmd.SetContext(context.Background())
	if err := runScreenServe(screenServeCmd, nil); err == nil {
		t.Fatal("shared beyond loopback without a password")
	}
}

func TestScreenServeAndCapture(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	t.Setenv(screenPasswordEnv, "pw-for-test")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		backend, err := openScreenBackend("test", "")
		if err != nil {
			done <- err
			return
		}
		done <- shareScreen(ctx, backend, shareConfig{name: "t", password: "pw-for-test", rfbAddr: addr})
	}()
	t.Cleanup(func() { cancel(); <-done })

	out := filepath.Join(t.TempDir(), "shot.png")
	flagScreenOut, flagScreenPassFile, flagScreenUser = out, "", ""
	t.Cleanup(func() { flagScreenOut = "screen.png" })
	screenCaptureCmd.SetContext(context.Background())
	deadline := time.Now().Add(10 * time.Second)
	for {
		err = runScreenCapture(screenCaptureCmd, []string{addr})
		if err == nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(out) //nolint:gosec // test file
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	img, err := png.Decode(f)
	if err != nil {
		t.Fatal(err)
	}
	if b := img.Bounds(); b.Dx() != 1280 || b.Dy() != 800 {
		t.Errorf("picture is %v, want 1280x800", b)
	}
}

// "Sharing" is reported to the controller from the moment the ports
// listen. With the port taken by something else, nothing listens, and
// the device must not say it shares.
func TestShareScreenIsNotLiveWhenThePortIsTaken(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = taken.Close() }()

	backend, err := openScreenBackend("test", "")
	if err != nil {
		t.Fatal(err)
	}
	live := false
	err = shareScreen(context.Background(), backend, shareConfig{
		name: "t", password: "pw-for-test", rfbAddr: taken.Addr().String(),
		live: func() { live = true },
	})
	if err == nil {
		t.Fatal("sharing on a taken port succeeded")
	}
	if live {
		t.Fatal("reported as live although the port could not be bound")
	}
}

func TestShareScreenIsLiveOnceItListens(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	backend, err := openScreenBackend("test", "")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	live := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- shareScreen(ctx, backend, shareConfig{
			name: "t", password: "pw-for-test", rfbAddr: addr,
			live: func() { close(live) },
		})
	}()
	select {
	case <-live:
	case <-time.After(5 * time.Second):
		t.Fatal("never reported live")
	}
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("reported live but nothing listens: %v", err)
	}
	_ = c.Close()
	cancel()
	<-done
}

func TestNextScreenRetry(t *testing.T) {
	// A share that fails at once is retried ever more slowly, up to a limit.
	d := screenRetryFirst
	for i := 0; i < 10; i++ {
		d = nextScreenRetry(d, time.Second)
	}
	if d != screenRetryMax {
		t.Fatalf("after repeated quick failures the wait is %v, want %v", d, screenRetryMax)
	}
	// One that worked and then ended is retried promptly.
	if got := nextScreenRetry(d, time.Hour); got != screenRetryFirst {
		t.Fatalf("after a share that lasted the wait is %v, want %v", got, screenRetryFirst)
	}
}
