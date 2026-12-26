// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"context"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/hanfour/bamboo/apps/controller/internal/db"
	"github.com/hanfour/bamboo/apps/controller/internal/db/repo"
)

// linkFreshFor is how long a reported link counts as live. A device
// heartbeats every 30 seconds; three missed beats and its links are
// history.
const linkFreshFor = 2 * time.Minute

// maxLinksPerHeartbeat bounds one device's report. A device has at
// most one tunnel per other device in its tenant; a report longer than
// this is cut, not refused, so a large network still reports most of
// itself.
const maxLinksPerHeartbeat = 512

// peerLinkReport is one tunnel in a heartbeat body.
type peerLinkReport struct {
	PublicKey string `json:"publicKey"`
	// Path is "direct" or "relay". Anything else drops the entry.
	Path string `json:"path"`
	// LatencyMs is a measured round trip; absent when the device could
	// not measure one (the far end does not answer pings).
	LatencyMs *int32 `json:"latencyMs,omitempty"`
	RxBytes   uint64 `json:"rxBytes,omitempty"`
	TxBytes   uint64 `json:"txBytes,omitempty"`
	// LastHandshakeAt is unix seconds; zero or absent means unknown.
	LastHandshakeAt int64 `json:"lastHandshakeAt,omitempty"`
}

// sanitizeLinks turns a heartbeat's links into rows, dropping what is
// malformed instead of failing the heartbeat: liveness matters more
// than a picture of the network.
func sanitizeLinks(in []peerLinkReport) []repo.LinkReport {
	if len(in) > maxLinksPerHeartbeat {
		in = in[:maxLinksPerHeartbeat]
	}
	out := make([]repo.LinkReport, 0, len(in))
	seen := make(map[string]bool, len(in))
	for _, l := range in {
		if l.PublicKey == "" || len(l.PublicKey) > 64 || seen[l.PublicKey] {
			continue
		}
		if l.Path != "direct" && l.Path != "relay" {
			continue
		}
		seen[l.PublicKey] = true
		r := repo.LinkReport{PublicKey: l.PublicKey, Path: l.Path, RxBytes: clampInt64(l.RxBytes), TxBytes: clampInt64(l.TxBytes)}
		if l.LatencyMs != nil && *l.LatencyMs >= 0 && *l.LatencyMs <= 60_000 {
			v := *l.LatencyMs
			r.LatencyMs = &v
		}
		if l.LastHandshakeAt > 0 {
			t := time.Unix(l.LastHandshakeAt, 0).UTC()
			r.LastHandshakeAt = &t
		}
		out = append(out, r)
	}
	return out
}

func clampInt64(v uint64) int64 {
	const max = uint64(1<<63 - 1)
	if v > max {
		return int64(max)
	}
	return int64(v)
}

// summarizeLinks is what one device's links say about the device as a
// whole, for the single path and latency the device list shows: relayed
// when most of its tunnels are, and the median of the round trips it
// measured. ok is false when there is nothing to summarize.
func summarizeLinks(links []repo.LinkReport) (path string, latencyMs int32, ok bool) {
	if len(links) == 0 {
		return "", 0, false
	}
	relayed := 0
	var lat []int32
	for _, l := range links {
		if l.Path == "relay" {
			relayed++
		}
		if l.LatencyMs != nil {
			lat = append(lat, *l.LatencyMs)
		}
	}
	path = "direct"
	if relayed*2 > len(links) {
		path = "relay"
	}
	if len(lat) > 0 {
		sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
		latencyMs = lat[len(lat)/2]
		if len(lat)%2 == 0 {
			latencyMs = (lat[len(lat)/2-1] + lat[len(lat)/2]) / 2
		}
	}
	return path, latencyMs, true
}

// apiLinkJSON is one tunnel between two devices. A and B are ordered
// by id, so a pair has one entry whoever reported it.
type apiLinkJSON struct {
	A         string `json:"a"`
	B         string `json:"b"`
	Path      string `json:"path"`
	LatencyMs *int32 `json:"latencyMs,omitempty"`
	// RxBytes / TxBytes are as A counts them when A reported, else as
	// B counts them with the directions swapped.
	RxBytes         int64  `json:"rxBytes"`
	TxBytes         int64  `json:"txBytes"`
	LastHandshakeAt string `json:"lastHandshakeAt,omitempty"`
	// Reporters is 1 when only one end reported, 2 when both did.
	Reporters int `json:"reporters"`
}

// mergeLinks folds per-device rows into one entry per pair. Both ends
// usually report the same tunnel; where they disagree the pair is
// relayed if either says so (one relayed direction is a relayed
// conversation) and the latency is the smaller measurement.
func mergeLinks(rows []repo.Link) []apiLinkJSON {
	type key struct{ a, b uuid.UUID }
	idx := make(map[key]int, len(rows))
	out := make([]apiLinkJSON, 0, len(rows))
	for _, r := range rows {
		a, b, flipped := r.PeerID, r.RemotePeerID, false
		if a.String() > b.String() {
			a, b, flipped = b, a, true
		}
		rx, tx := r.RxBytes, r.TxBytes
		if flipped {
			rx, tx = tx, rx
		}
		k := key{a, b}
		i, seen := idx[k]
		if !seen {
			e := apiLinkJSON{A: a.String(), B: b.String(), Path: r.Path, LatencyMs: r.LatencyMs, RxBytes: rx, TxBytes: tx, Reporters: 1}
			if r.LastHandshakeAt != nil {
				e.LastHandshakeAt = r.LastHandshakeAt.UTC().Format(time.RFC3339)
			}
			idx[k] = len(out)
			out = append(out, e)
			continue
		}
		e := &out[i]
		e.Reporters = 2
		if r.Path == "relay" {
			e.Path = "relay"
		}
		if r.LatencyMs != nil && (e.LatencyMs == nil || *r.LatencyMs < *e.LatencyMs) {
			e.LatencyMs = r.LatencyMs
		}
		if !flipped {
			// A's own counters win over B's view of the same tunnel.
			e.RxBytes, e.TxBytes = rx, tx
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].A != out[j].A {
			return out[i].A < out[j].A
		}
		return out[i].B < out[j].B
	})
	return out
}

// apiLinks implements GET /api/v1/links: the tunnels that are up now,
// one entry per pair of devices.
func (h *HTTPServer) apiLinks(w http.ResponseWriter, r *http.Request, tenant *repo.Tenant) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var rows []repo.Link
	if txErr := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
		var err error
		rows, err = repo.NewLinks(q).Fresh(r.Context(), tenant.ID, time.Now().Add(-linkFreshFor))
		return err
	}); txErr != nil {
		writeError(w, http.StatusInternalServerError, txErr)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"links": mergeLinks(rows)})
}

type apiNetworkSampleJSON struct {
	At          string `json:"at"`
	TotalPeers  int    `json:"totalPeers"`
	OnlinePeers int    `json:"onlinePeers"`
	DirectLinks int    `json:"directLinks"`
	RelayLinks  int    `json:"relayLinks"`
	LatencyMs   *int32 `json:"latencyMs,omitempty"`
	RxBytes     int64  `json:"rxBytes"`
	TxBytes     int64  `json:"txBytes"`
}

// apiNetworkHistory implements GET /api/v1/overview/history?hours=N:
// the five-minute samples for the overview's trends. Hours is capped
// at the thirty days that are kept.
func (h *HTTPServer) apiNetworkHistory(w http.ResponseWriter, r *http.Request, tenant *repo.Tenant) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	hours := 24
	if v := r.URL.Query().Get("hours"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 24*30 {
			hours = n
		}
	}
	var rows []repo.NetworkSample
	if txErr := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
		var err error
		rows, err = repo.NewLinks(q).History(r.Context(), tenant.ID, time.Now().Add(-time.Duration(hours)*time.Hour))
		return err
	}); txErr != nil {
		writeError(w, http.StatusInternalServerError, txErr)
		return
	}
	out := make([]apiNetworkSampleJSON, 0, len(rows))
	for _, s := range rows {
		out = append(out, apiNetworkSampleJSON{
			At: s.Bucket.UTC().Format(time.RFC3339), TotalPeers: s.TotalPeers, OnlinePeers: s.OnlinePeers,
			DirectLinks: s.DirectLinks, RelayLinks: s.RelayLinks, LatencyMs: s.LatencyMs, RxBytes: s.RxBytes, TxBytes: s.TxBytes,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"samples": out})
}

// networkSampleInterval is how often the sampler looks; a sample is
// kept per five minutes, so later looks in a bucket overwrite earlier
// ones and the stored row is the bucket's last minute.
var networkSampleInterval = time.Minute

const (
	networkSampleBucket = 5 * time.Minute
	networkSampleKeep   = 30 * 24 * time.Hour
)

// StartNetworkSampler launches the loop that records what every
// tenant's network looks like, for the overview's trends. It samples
// once at start so a fresh controller has a point to draw.
func (h *HTTPServer) StartNetworkSampler(ctx context.Context) {
	if h.pool == nil {
		return
	}
	go func() {
		h.sampleNetworkOnce(ctx, time.Now())
		t := time.NewTicker(networkSampleInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-t.C:
				h.sampleNetworkOnce(ctx, now)
			}
		}
	}()
}

func (h *HTTPServer) sampleNetworkOnce(ctx context.Context, now time.Time) {
	err := db.WithBypass(ctx, h.pool, func(q db.Querier) error {
		links := repo.NewLinks(q)
		if err := links.SampleAll(ctx, now.UTC().Truncate(networkSampleBucket), now.Add(-linkFreshFor)); err != nil {
			return err
		}
		return links.PruneSamples(ctx, now.Add(-networkSampleKeep))
	})
	if err != nil && ctx.Err() == nil {
		slog.Warn("network sample", "err", err)
	}
}

// SampleNetworkNow takes one sample immediately. Tests call it instead
// of waiting for the sampler's tick.
func (h *HTTPServer) SampleNetworkNow(ctx context.Context) { h.sampleNetworkOnce(ctx, time.Now()) }
