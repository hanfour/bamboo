// SPDX-License-Identifier: AGPL-3.0-or-later

package wg

import (
	"net"
	"slices"
	"testing"
)

func ipn(cidr string) net.Addr {
	ip, n, err := net.ParseCIDR(cidr)
	if err != nil {
		panic(err)
	}
	n.IP = ip
	return n
}

func TestLANEndpoints(t *testing.T) {
	got := lanEndpointsFrom([]ifaceAddrs{
		{name: "eth0", addrs: []net.Addr{ipn("192.168.1.20/24"), ipn("fe80::1/64"), ipn("2001:db8::5/64")}},
		{name: "docker0", addrs: []net.Addr{ipn("172.17.0.1/16")}},
		{name: "br-1a2b", addrs: []net.Addr{ipn("172.18.0.1/16")}},
		{name: "tailscale0", addrs: []net.Addr{ipn("100.101.102.103/32")}},
		{name: "wlan0", addrs: []net.Addr{ipn("10.0.0.7/8"), ipn("169.254.3.4/16")}},
		{name: "eth1", addrs: []net.Addr{ipn("203.0.113.9/24")}},
	}, 51820)
	want := []string{"192.168.1.20:51820", "10.0.0.7:51820"}
	if !slices.Equal(got, want) {
		t.Fatalf("LAN endpoints = %v, want %v", got, want)
	}
}

func TestLANEndpointsAreBounded(t *testing.T) {
	var many []net.Addr
	for _, c := range []string{"10.0.0.1/24", "10.0.1.1/24", "10.0.2.1/24", "10.0.3.1/24", "10.0.4.1/24", "10.0.5.1/24"} {
		many = append(many, ipn(c))
	}
	if got := lanEndpointsFrom([]ifaceAddrs{{name: "eth0", addrs: many}}, 1); len(got) != maxLANEndpoints {
		t.Fatalf("%d endpoints advertised, want %d", len(got), maxLANEndpoints)
	}
	if got := lanEndpointsFrom(nil, 1); got != nil {
		t.Fatalf("no interfaces gave %v", got)
	}
}

func TestLANEndpointsOfThisHostParse(t *testing.T) {
	for _, e := range LANEndpoints(51820, "bamboo0") {
		if _, private := privateAddr(e); !private {
			t.Errorf("%q is not a private address", e)
		}
	}
}
