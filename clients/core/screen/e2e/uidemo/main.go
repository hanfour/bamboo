// SPDX-License-Identifier: Apache-2.0

// Command uidemo serves the browser viewer with a handful of made-up
// devices, for working on its look without a mesh. One device may be a
// real X display (-display); the others show a moving test picture,
// one asks for a password and one is switched off.
//
//	go run ./screen/e2e/uidemo -display :1
//	open http://127.0.0.1:54222
package main

import (
	"context"
	"flag"
	"log"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"time"

	"github.com/hanfour/bamboo/clients/core/screen"
)

func main() {
	display := flag.String("display", "", "X display for the first device (default: a test picture)")
	listen := flag.String("listen", "127.0.0.1:54222", "address of the viewer")
	files := flag.String("files", "", "folder the first device exchanges files in")
	flag.Parse()
	ctx := context.Background()

	devices := []struct {
		peer     screen.Peer
		password string
		off      bool
		w, h     int
	}{
		{peer: screen.Peer{ID: "1", Name: "workstation", IP: "127.0.0.2", OS: "linux"}, w: 1440, h: 900},
		{peer: screen.Peer{ID: "2", Name: "studio-mac", IP: "127.0.0.3", OS: "darwin"}, w: 1728, h: 1117},
		{peer: screen.Peer{ID: "3", Name: "build-server", IP: "127.0.0.4", OS: "linux"}, w: 1280, h: 720},
		{peer: screen.Peer{ID: "4", Name: "front-desk", IP: "127.0.0.5", OS: "windows"}, password: "demo", w: 1920, h: 1080},
		{peer: screen.Peer{ID: "5", Name: "laptop-kai", IP: "127.0.0.6", OS: "linux"}, off: true},
		{peer: screen.Peer{ID: "6", Name: "meeting-room-tv", IP: "127.0.0.7", OS: "linux"}, off: true},
	}
	var peers []screen.Peer
	for i, d := range devices {
		peers = append(peers, d.peer)
		if d.off {
			continue
		}
		var b screen.Backend
		if i == 0 && *display != "" {
			x, err := screen.OpenDisplay(*display, "")
			if err != nil {
				log.Fatal(err)
			}
			b = x
		} else {
			s := screen.NewSynthetic(d.w, d.h)
			s.Animate(50 * time.Millisecond)
			b = s
		}
		h := screen.NewHost(b, screen.HostConfig{Name: d.peer.Name, Password: d.password})
		go func() { log.Println(d.peer.Name, h.Run(ctx)) }()
		ln, err := net.Listen("tcp", net.JoinHostPort(d.peer.IP, strconv.Itoa(screen.RFBPort)))
		if err != nil {
			log.Fatal(err)
		}
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go func() { _ = h.ServeConn(ctx, c, "uidemo") }()
			}
		}()
		// The device's own endpoint, which the library forwards file
		// and sound requests to.
		own := screen.NewGateway(screen.GatewayConfig{
			Host: h, Password: d.password, Name: d.peer.Name, Files: map[bool]string{true: *files}[i == 0],
			Allow: func(netip.Addr) (string, bool) { return "uidemo", true },
			Hosts: []string{d.peer.IP},
		})
		go func() {
			srv := &http.Server{Addr: net.JoinHostPort(d.peer.IP, strconv.Itoa(screen.WebPort)), Handler: own, ReadHeaderTimeout: 10 * time.Second}
			log.Println(srv.ListenAndServe())
		}()
	}
	lib := screen.NewGateway(screen.GatewayConfig{Name: "this-device", Peers: func() []screen.Peer { return peers }})
	log.Println("viewer at http://" + *listen)
	srv := &http.Server{Addr: *listen, Handler: lib, ReadHeaderTimeout: 10 * time.Second}
	log.Fatal(srv.ListenAndServe())
}
