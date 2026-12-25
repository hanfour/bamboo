// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	clientsync "github.com/hanfour/bamboo/clients/cli/internal/sync"
)

// "Unknown" and "none" must look different on the wire: the controller
// keeps its rows for the first and clears them for the second.
func TestRestLinks_NilIsAbsentEmptyIsEmpty(t *testing.T) {
	b, _ := json.Marshal(restHeartbeatRequest{PeerID: "p", Links: restLinks(nil)})
	if strings.Contains(string(b), "links") {
		t.Errorf("unknown links should be absent: %s", b)
	}
	b, _ = json.Marshal(restHeartbeatRequest{PeerID: "p", Links: restLinks([]clientsync.LinkReport{})})
	if !strings.Contains(string(b), `"links":[]`) {
		t.Errorf("no links should be an empty list: %s", b)
	}
	ms := int32(8)
	b, _ = json.Marshal(restHeartbeatRequest{PeerID: "p", Links: restLinks([]clientsync.LinkReport{
		{PublicKey: "k", Path: "relay", LatencyMs: &ms, RxBytes: 3, LastHandshakeAt: time.Unix(1700000000, 0)},
	})})
	want := `"links":[{"publicKey":"k","path":"relay","latencyMs":8,"rxBytes":3,"lastHandshakeAt":1700000000}]`
	if !strings.Contains(string(b), want) {
		t.Errorf("got %s, want it to contain %s", b, want)
	}
}
