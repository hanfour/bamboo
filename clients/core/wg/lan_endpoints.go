// SPDX-License-Identifier: AGPL-3.0-or-later

package wg

import (
	"net"
	"net/netip"
	"strconv"
)

// maxLANEndpoints bounds what one host advertises. A host with more
// private addresses than this is a router or a container host, and
// each extra candidate costs every peer one probe.
const maxLANEndpoints = 4

// rfc1918 are the IPv4 ranges of home and office networks. The CGNAT
// range is left out on purpose: the mesh itself and other overlays
// live there, and a tunnel should not be carried inside a tunnel.
var rfc1918 = []netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
}

// LANEndpoints returns this host's private IPv4 addresses with the
// WireGuard port, for peers on the same network to reach it without
// leaving that network. Peers elsewhere try them last (see
// OrderCandidates). The tunnel's own interface, container bridges and
// interfaces that are down are skipped.
func LANEndpoints(port uint16, tunnel string) []string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	list := make([]ifaceAddrs, 0, len(ifaces))
	for _, i := range ifaces {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagLoopback != 0 || i.Flags&net.FlagPointToPoint != 0 || i.Name == tunnel {
			continue
		}
		addrs, err := i.Addrs()
		if err != nil {
			continue
		}
		list = append(list, ifaceAddrs{name: i.Name, addrs: addrs})
	}
	return lanEndpointsFrom(list, port)
}

func lanEndpointsFrom(ifaces []ifaceAddrs, port uint16) []string {
	var out []string
	for _, i := range ifaces {
		if isBridge(i.name) {
			continue
		}
		for _, a := range i.addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			addr, ok := netip.AddrFromSlice(ipNet.IP)
			if !ok {
				continue
			}
			addr = addr.Unmap()
			if !addr.Is4() || !containsAddr(rfc1918, addr) {
				continue
			}
			if len(out) == maxLANEndpoints {
				return out
			}
			out = append(out, net.JoinHostPort(addr.String(), strconv.Itoa(int(port))))
		}
	}
	return out
}
