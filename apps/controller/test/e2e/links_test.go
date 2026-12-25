// SPDX-License-Identifier: AGPL-3.0-or-later

package e2e

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

// registerDevice registers a device and returns its id and key.
func registerDevice(t *testing.T, f *fixture, tenantSlug, hostname string) (id, key string) {
	t.Helper()
	key = randomPubKey(t)
	resp := postJSON(t, f.httpURL+"/api/v1/peers/register", map[string]any{
		"hostname": hostname, "wireguardPublicKey": key, "tenantSlug": tenantSlug,
	})
	if resp.status != http.StatusOK {
		t.Fatalf("register %s: status=%d body=%s", hostname, resp.status, resp.body)
	}
	var reg struct {
		Self struct{ ID string } `json:"self"`
	}
	_ = json.Unmarshal(resp.body, &reg)
	if reg.Self.ID == "" {
		t.Fatalf("register %s returned no id: %s", hostname, resp.body)
	}
	return reg.Self.ID, key
}

type linkJSON struct {
	A, B, Path string
	LatencyMs  *int32
	Reporters  int
}

func fetchLinks(t *testing.T, f *fixture) []linkJSON {
	t.Helper()
	resp := getJSON(t, f.httpURL+"/api/v1/links", f.tenantSlug)
	if resp.status != http.StatusOK {
		t.Fatalf("GET links: status=%d body=%s", resp.status, resp.body)
	}
	var out struct {
		Links []linkJSON `json:"links"`
	}
	if err := json.Unmarshal(resp.body, &out); err != nil {
		t.Fatalf("decode links: %v: %s", err, resp.body)
	}
	return out.Links
}

// A device's heartbeat says how it reaches each other device; the
// links endpoint returns one entry per pair, and the device's own row
// takes its path and latency from the report.
func TestLinks_HeartbeatReportIsServedPerPair(t *testing.T) {
	f := startFixture(t)
	idA, keyA := registerDevice(t, f, f.tenantSlug, "links-a")
	idB, keyB := registerDevice(t, f, f.tenantSlug, "links-b")
	idC, keyC := registerDevice(t, f, f.tenantSlug, "links-c")

	hb := func(id string, links []map[string]any) {
		t.Helper()
		resp := postJSON(t, f.httpURL+"/api/v1/peers/heartbeat", map[string]any{"peerId": id, "links": links})
		if resp.status != http.StatusOK {
			t.Fatalf("heartbeat %s: status=%d body=%s", id, resp.status, resp.body)
		}
	}
	hb(idA, []map[string]any{
		{"publicKey": keyB, "path": "direct", "latencyMs": 12, "rxBytes": 100, "txBytes": 200, "lastHandshakeAt": 1766000000},
		{"publicKey": keyC, "path": "relay", "latencyMs": 180},
		{"publicKey": randomPubKey(t), "path": "direct"}, // not a device here
		{"publicKey": keyA, "path": "direct"},            // itself
	})
	hb(idB, []map[string]any{{"publicKey": keyA, "path": "direct", "latencyMs": 9}})

	links := fetchLinks(t, f)
	if len(links) != 2 {
		t.Fatalf("got %d links, want 2 (A–B, A–C): %+v", len(links), links)
	}
	byPair := map[string]linkJSON{}
	for _, l := range links {
		byPair[l.A+"|"+l.B] = l
	}
	pair := func(x, y string) linkJSON {
		if l, ok := byPair[x+"|"+y]; ok {
			return l
		}
		return byPair[y+"|"+x]
	}
	ab := pair(idA, idB)
	if ab.Path != "direct" || ab.Reporters != 2 || ab.LatencyMs == nil || *ab.LatencyMs != 9 {
		t.Errorf("A–B = %+v, want direct, both ends, 9 ms", ab)
	}
	ac := pair(idA, idC)
	if ac.Path != "relay" || ac.Reporters != 1 {
		t.Errorf("A–C = %+v, want relay from one end", ac)
	}

	// The device list's single path for A comes from its links: one
	// direct, one relayed is not "mostly relayed".
	var path string
	var latency *int32
	if err := f.admin.QueryRow(t.Context(), `SELECT COALESCE(connection_path,''), connection_latency_ms FROM peers WHERE id = $1`, idA).Scan(&path, &latency); err != nil {
		t.Fatalf("read peer: %v", err)
	}
	if path != "direct" || latency == nil || *latency != 96 {
		t.Errorf("device A path=%q latency=%v, want direct and the median 96", path, latency)
	}

	var hs *time.Time
	if err := f.admin.QueryRow(t.Context(), `SELECT last_handshake_at FROM peers WHERE id = $1`, idA).Scan(&hs); err != nil {
		t.Fatalf("read handshake: %v", err)
	}
	if hs == nil || hs.Unix() != 1766000000 {
		t.Errorf("device A last handshake = %v, want the newest of its tunnels", hs)
	}

	// A heartbeat without the field (an older client) leaves the rows.
	resp := postJSON(t, f.httpURL+"/api/v1/peers/heartbeat", map[string]any{"peerId": idA})
	if resp.status != http.StatusOK {
		t.Fatalf("plain heartbeat: %d", resp.status)
	}
	if n := len(fetchLinks(t, f)); n != 2 {
		t.Fatalf("a heartbeat without links removed rows: %d left", n)
	}
	// An empty list says no tunnel is up: A's rows go, B's stays.
	hb(idA, []map[string]any{})
	links = fetchLinks(t, f)
	if len(links) != 1 || links[0].Reporters != 1 {
		t.Fatalf("after A cleared its links: %+v, want only B's report", links)
	}
}

// A device cannot report a link to a device of another tenant, and
// one tenant does not see another's links.
func TestLinks_StayInsideTheTenant(t *testing.T) {
	f := startFixture(t)
	other := startFixture(t)
	idA, _ := registerDevice(t, f, f.tenantSlug, "tenant-one")
	_, keyOther := registerDevice(t, other, other.tenantSlug, "tenant-two")
	idB, keyB := registerDevice(t, f, f.tenantSlug, "tenant-one-b")
	_ = idB

	resp := postJSON(t, f.httpURL+"/api/v1/peers/heartbeat", map[string]any{"peerId": idA, "links": []map[string]any{
		{"publicKey": keyOther, "path": "direct"},
		{"publicKey": keyB, "path": "direct"},
	}})
	if resp.status != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", resp.status, resp.body)
	}
	if n := len(fetchLinks(t, f)); n != 1 {
		t.Fatalf("own tenant sees %d links, want 1", n)
	}
	if n := len(fetchLinks(t, other)); n != 0 {
		t.Fatalf("the other tenant sees %d links, want 0", n)
	}
	var n int
	if err := f.admin.QueryRow(t.Context(), `SELECT count(*) FROM peer_links WHERE peer_id = $1`, idA).Scan(&n); err != nil || n != 1 {
		t.Fatalf("stored rows for A = %d (err %v), want 1", n, err)
	}
}

// The sampler writes one row per tenant per bucket and the history
// endpoint serves it.
func TestNetworkHistory_SampledAndServed(t *testing.T) {
	f := startFixture(t)
	idA, _ := registerDevice(t, f, f.tenantSlug, "hist-a")
	_, keyB := registerDevice(t, f, f.tenantSlug, "hist-b")
	resp := postJSON(t, f.httpURL+"/api/v1/peers/heartbeat", map[string]any{"peerId": idA, "bytesSent": 10, "bytesReceived": 20,
		"links": []map[string]any{{"publicKey": keyB, "path": "relay", "latencyMs": 70}}})
	if resp.status != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", resp.status, resp.body)
	}
	f.httpAPI.SampleNetworkNow(t.Context())
	f.httpAPI.SampleNetworkNow(t.Context()) // same bucket: overwrite, not a second row

	got := getJSON(t, f.httpURL+"/api/v1/overview/history?hours=1", f.tenantSlug)
	if got.status != http.StatusOK {
		t.Fatalf("history: %d %s", got.status, got.body)
	}
	var out struct {
		Samples []struct {
			TotalPeers, OnlinePeers, DirectLinks, RelayLinks int
			LatencyMs                                        *int32
			RxBytes, TxBytes                                 int64
		} `json:"samples"`
	}
	if err := json.Unmarshal(got.body, &out); err != nil {
		t.Fatalf("decode: %v: %s", err, got.body)
	}
	if len(out.Samples) != 1 {
		t.Fatalf("got %d samples, want 1: %s", len(out.Samples), got.body)
	}
	s := out.Samples[0]
	if s.RxBytes != 20 || s.TxBytes != 10 {
		t.Errorf("traffic in the sample = rx %d tx %d, want what the heartbeat reported (20, 10)", s.RxBytes, s.TxBytes)
	}
	if s.TotalPeers != 2 || s.RelayLinks != 1 || s.DirectLinks != 0 || s.LatencyMs == nil || *s.LatencyMs != 70 {
		t.Errorf("sample = %+v (latency %v), want 2 devices, 1 relayed link, 70 ms", s, s.LatencyMs)
	}
}
