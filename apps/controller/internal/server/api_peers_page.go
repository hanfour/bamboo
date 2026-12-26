// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"net/url"
	"strconv"
	"strings"
)

// maxPeersPage bounds one page of GET /api/v1/peers.
const maxPeersPage = 500

// peersPage is what the query string asks of the device list. The zero
// value asks for everything, which is what a request without any of
// the parameters gets — the list was unpaged before and callers that
// do not page still receive all of it.
type peersPage struct {
	q      string // case-insensitive substring of hostname, DNS name, IP, owner or tag
	status string // "online", "offline" or ""
	limit  int    // 0 = no limit
	offset int
}

func parsePeersPage(v url.Values) peersPage {
	p := peersPage{q: strings.ToLower(strings.TrimSpace(v.Get("q")))}
	switch s := v.Get("status"); s {
	case "online", "offline":
		p.status = s
	}
	if n, err := strconv.Atoi(v.Get("limit")); err == nil && n > 0 {
		p.limit = min(n, maxPeersPage)
	}
	if n, err := strconv.Atoi(v.Get("offset")); err == nil && n > 0 {
		p.offset = n
	}
	return p
}

// apply filters the list, then cuts the page out of what matched. It
// returns the page and how many matched in all, so a caller can tell
// how many pages there are. The order is the list's own.
func (p peersPage) apply(in []apiPeerJSON) (page []apiPeerJSON, total int) {
	matched := in
	if p.q != "" || p.status != "" {
		matched = make([]apiPeerJSON, 0, len(in))
		for _, x := range in {
			if p.status == "online" && x.Status != "online" {
				continue
			}
			if p.status == "offline" && x.Status == "online" {
				continue
			}
			if p.q != "" && !peerMatches(x, p.q) {
				continue
			}
			matched = append(matched, x)
		}
	}
	total = len(matched)
	if p.offset >= total {
		return []apiPeerJSON{}, total
	}
	matched = matched[p.offset:]
	if p.limit > 0 && p.limit < len(matched) {
		matched = matched[:p.limit]
	}
	return matched, total
}

func peerMatches(x apiPeerJSON, q string) bool {
	dns := ""
	if x.PeerDNSName != nil {
		dns = *x.PeerDNSName
	}
	for _, s := range []string{x.Hostname, dns, x.IP, x.OwnerEmail, x.OwnerDisplayName} {
		if strings.Contains(strings.ToLower(s), q) {
			return true
		}
	}
	for _, t := range x.Tags {
		if strings.Contains(strings.ToLower(t), q) {
			return true
		}
	}
	return false
}
