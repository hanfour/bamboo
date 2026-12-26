// SPDX-License-Identifier: Apache-2.0

package sync

import (
	"crypto/rand"
	"net"
	"net/netip"
	"time"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
)

// ICMPPing sends one echo request to each IPv4 target and waits up to
// timeout for the answers. It first asks for an unprivileged ping
// socket and falls back to a raw one; where the system grants
// neither, it returns nothing and the device simply reports no
// latency.
func ICMPPing(targets []netip.Addr, timeout time.Duration) map[netip.Addr]time.Duration {
	out := map[netip.Addr]time.Duration{}
	conn, datagram, err := openICMP()
	if err != nil {
		return out
	}
	defer func() { _ = conn.Close() }()

	nonce := make([]byte, 8)
	if _, err := rand.Read(nonce); err != nil {
		return out
	}
	sent := map[netip.Addr]time.Time{}
	for i, t := range targets {
		if !t.Is4() {
			continue
		}
		msg := icmp.Message{Type: ipv4.ICMPTypeEcho, Body: &icmp.Echo{ID: 0xba0b, Seq: i & 0xffff, Data: nonce}}
		b, err := msg.Marshal(nil)
		if err != nil {
			continue
		}
		var dst net.Addr = &net.IPAddr{IP: t.AsSlice()}
		if datagram {
			dst = &net.UDPAddr{IP: t.AsSlice()}
		}
		start := time.Now()
		if _, err := conn.WriteTo(b, dst); err == nil {
			sent[t] = start
		}
	}
	if len(sent) == 0 {
		return out
	}
	_ = conn.SetReadDeadline(time.Now().Add(timeout))
	buf := make([]byte, 1500)
	for len(out) < len(sent) {
		n, from, err := conn.ReadFrom(buf)
		if err != nil {
			return out // deadline: whoever has not answered is unreachable
		}
		got := time.Now()
		src, ok := addrOf(from)
		if !ok {
			continue
		}
		start, asked := sent[src]
		if !asked {
			continue
		}
		if _, dup := out[src]; dup {
			continue
		}
		msg, err := icmp.ParseMessage(1, buf[:n])
		if err != nil || msg.Type != ipv4.ICMPTypeEchoReply {
			continue
		}
		// The kernel rewrites the id on a ping socket, so the answer
		// is matched by who sent it and by the payload only we know.
		echo, ok := msg.Body.(*icmp.Echo)
		if !ok || string(echo.Data) != string(nonce) {
			continue
		}
		out[src] = got.Sub(start)
	}
	return out
}

func openICMP() (conn *icmp.PacketConn, datagram bool, err error) {
	if c, e := icmp.ListenPacket("udp4", "0.0.0.0"); e == nil {
		return c, true, nil
	}
	c, e := icmp.ListenPacket("ip4:icmp", "0.0.0.0")
	return c, false, e
}

func addrOf(a net.Addr) (netip.Addr, bool) {
	var ip net.IP
	switch v := a.(type) {
	case *net.UDPAddr:
		ip = v.IP
	case *net.IPAddr:
		ip = v.IP
	default:
		return netip.Addr{}, false
	}
	addr, ok := netip.AddrFromSlice(ip)
	return addr.Unmap(), ok
}
