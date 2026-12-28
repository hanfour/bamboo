// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"testing"

	"github.com/google/uuid"

	"github.com/hanfour/bamboo/apps/controller/internal/db/repo"
)

func i32(v int32) *int32 { return &v }

func TestSanitizeLinks_DropsWhatIsMalformed(t *testing.T) {
	got := sanitizeLinks([]peerLinkReport{
		{PublicKey: "a", Path: "direct", LatencyMs: i32(12), RxBytes: 5, LastHandshakeAt: 1700000000},
		{PublicKey: "a", Path: "relay"},    // the same key twice
		{PublicKey: "b", Path: "sideways"}, // not a path
		{PublicKey: "", Path: "direct"},    // no key
		{PublicKey: "c", Path: "relay", LatencyMs: i32(-4)},
		{PublicKey: "d", Path: "direct", LatencyMs: i32(999999), RxBytes: 1 << 63},
	})
	if len(got) != 3 {
		t.Fatalf("kept %d links, want 3: %+v", len(got), got)
	}
	if got[0].PublicKey != "a" || got[0].LatencyMs == nil || *got[0].LatencyMs != 12 || got[0].LastHandshakeAt == nil {
		t.Errorf("first link = %+v", got[0])
	}
	if got[1].PublicKey != "c" || got[1].LatencyMs != nil {
		t.Errorf("a negative latency should be dropped, the link kept: %+v", got[1])
	}
	if got[2].LatencyMs != nil || got[2].RxBytes != 1<<63-1 {
		t.Errorf("an absurd latency should be dropped and a counter clamped: %+v", got[2])
	}
}

func TestSanitizeLinks_CutsAnOverlongReport(t *testing.T) {
	in := make([]peerLinkReport, maxLinksPerHeartbeat+50)
	for i := range in {
		in[i] = peerLinkReport{PublicKey: uuid.NewString(), Path: "direct"}
	}
	if got := len(sanitizeLinks(in)); got != maxLinksPerHeartbeat {
		t.Fatalf("kept %d, want %d", got, maxLinksPerHeartbeat)
	}
}

func TestSummarizeLinks(t *testing.T) {
	if _, _, ok := summarizeLinks(nil); ok {
		t.Fatal("no links should summarize to nothing")
	}
	path, ms, ok := summarizeLinks([]repo.LinkReport{
		{Path: "direct", LatencyMs: i32(10)}, {Path: "direct", LatencyMs: i32(30)}, {Path: "relay", LatencyMs: i32(200)}, {Path: "direct"},
	})
	if !ok || path != "direct" || ms != 30 {
		t.Fatalf("got %q %d %v, want direct 30 true", path, ms, ok)
	}
	path, _, _ = summarizeLinks([]repo.LinkReport{{Path: "relay"}, {Path: "relay"}, {Path: "direct"}})
	if path != "relay" {
		t.Fatalf("mostly relayed should read relay, got %q", path)
	}
	// Half and half is not "mostly relayed".
	path, _, _ = summarizeLinks([]repo.LinkReport{{Path: "relay"}, {Path: "direct"}})
	if path != "direct" {
		t.Fatalf("an even split should read direct, got %q", path)
	}
}

func TestMergeLinks_OneEntryPerPair(t *testing.T) {
	lo := uuid.MustParse("00000000-0000-0000-0000-000000000001")
	hi := uuid.MustParse("00000000-0000-0000-0000-000000000002")
	third := uuid.MustParse("00000000-0000-0000-0000-000000000003")
	got := mergeLinks([]repo.Link{
		{PeerID: hi, RemotePeerID: lo, Path: "direct", LatencyMs: i32(40), RxBytes: 7, TxBytes: 9},
		{PeerID: lo, RemotePeerID: hi, Path: "relay", LatencyMs: i32(25), RxBytes: 100, TxBytes: 200},
		{PeerID: third, RemotePeerID: lo, Path: "direct", RxBytes: 1, TxBytes: 2},
	})
	if len(got) != 2 {
		t.Fatalf("got %d pairs, want 2: %+v", len(got), got)
	}
	p := got[0]
	if p.A != lo.String() || p.B != hi.String() || p.Reporters != 2 {
		t.Fatalf("pair = %+v", p)
	}
	if p.Path != "relay" {
		t.Errorf("a pair one end calls relayed is relayed, got %q", p.Path)
	}
	if p.LatencyMs == nil || *p.LatencyMs != 25 {
		t.Errorf("latency should be the smaller measurement, got %v", p.LatencyMs)
	}
	if p.RxBytes != 100 || p.TxBytes != 200 {
		t.Errorf("A's own counters should win, got rx=%d tx=%d", p.RxBytes, p.TxBytes)
	}
	// Only the far end reported: its counters, seen from A.
	q := got[1]
	if q.A != lo.String() || q.B != third.String() || q.Reporters != 1 || q.RxBytes != 2 || q.TxBytes != 1 {
		t.Errorf("single-ended pair = %+v", q)
	}
}
