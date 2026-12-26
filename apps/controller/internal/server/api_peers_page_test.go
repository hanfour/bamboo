// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"net/url"
	"testing"
)

func names(in []apiPeerJSON) []string {
	out := make([]string, len(in))
	for i, p := range in {
		out[i] = p.Hostname
	}
	return out
}

func eq(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestPeersPage(t *testing.T) {
	dns := "nas.bamboo"
	all := []apiPeerJSON{
		{Hostname: "mac-mini", IP: "100.64.0.1", Status: "online", OwnerEmail: "kai@example.invalid"},
		{Hostname: "storage", PeerDNSName: &dns, IP: "100.64.0.2", Status: "offline"},
		{Hostname: "build", IP: "100.64.0.3", Status: "online", Tags: []string{"tag:CI"}},
		{Hostname: "laptop", IP: "100.64.0.44", Status: "disabled"},
	}
	cases := []struct {
		query string
		want  []string
		total int
	}{
		{"", []string{"mac-mini", "storage", "build", "laptop"}, 4},
		{"limit=2", []string{"mac-mini", "storage"}, 4},
		{"limit=2&offset=2", []string{"build", "laptop"}, 4},
		{"offset=9", []string{}, 4},
		{"status=online", []string{"mac-mini", "build"}, 2},
		{"status=offline", []string{"storage", "laptop"}, 2}, // everything that is not online
		{"status=nonsense", []string{"mac-mini", "storage", "build", "laptop"}, 4},
		{"q=NAS", []string{"storage"}, 1},                      // by DNS name, any case
		{"q=kai", []string{"mac-mini"}, 1},                     // by owner
		{"q=ci", []string{"build"}, 1},                         // by tag
		{"q=0.4", []string{"laptop"}, 1},                       // by address
		{"q=a&status=online&limit=1", []string{"mac-mini"}, 2}, // "a" is also in build's tag
		{"limit=-3&offset=-1", []string{"mac-mini", "storage", "build", "laptop"}, 4},
	}
	for _, c := range cases {
		v, _ := url.ParseQuery(c.query)
		got, total := parsePeersPage(v).apply(all)
		if got == nil || !eq(names(got), c.want) || total != c.total {
			t.Errorf("%q: got %v total %d, want %v total %d", c.query, names(got), total, c.want, c.total)
		}
	}
	if p := parsePeersPage(url.Values{"limit": {"99999"}}); p.limit != maxPeersPage {
		t.Errorf("limit not capped: %d", p.limit)
	}
}
