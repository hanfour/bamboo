// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	clientsync "github.com/hanfour/bamboo/clients/cli/internal/sync"
)

// restHeartbeater posts each heartbeat to POST /api/v1/peers/heartbeat
// instead of speaking gRPC. The switch (vs. the previous gRPC stub
// the daemon used) is what lets the CLI participate in the §4 P2
// bandwidth metering side-channel — REST is the only transport that
// carries bytesSent / bytesReceived today; bumping the proto would
// regen a generated file that ships with every consumer SDK for the
// sake of two scalar fields.
//
// The session bearer is presented as Authorization: Bearer when set,
// matching the controller's prod-mode gate (peer-session credential
// required for peer-id-scoped endpoints). Slug is forwarded too so
// dev controllers without the gate keep working.
type restHeartbeater struct {
	httpClient *http.Client
	baseURL    string
	session    *peerSession
	tenantSlug string
}

func newRESTHeartbeater(session *peerSession, tenantSlug string) *restHeartbeater {
	return &restHeartbeater{
		httpClient: http.DefaultClient,
		baseURL:    controllerHTTPBase(),
		session:    session,
		tenantSlug: tenantSlug,
	}
}

// peerHeartbeatRequest mirrors the controller's
// apps/controller/internal/server/api_peers.go peerHeartbeatRequest
// shape. ConnectionPath stays empty in the CLI today; the dashboard
// gets path correlation from the Apple clients (which detect it
// from NETunnelProvider's path monitor) — a CLI follow-up can wire
// it from clients/cli/internal/sync/relay_fallback's notion of
// current path if a use case shows up.
type restHeartbeatRequest struct {
	PeerID              string   `json:"peerId"`
	KnownPolicyRevision int64    `json:"knownPolicyRevision"`
	Endpoints           []string `json:"endpoints,omitempty"`
	BytesSent           uint64   `json:"bytesSent,omitempty"`
	BytesReceived       uint64   `json:"bytesReceived,omitempty"`
	// NAT64EgressHealthy is the active egress's translator liveness, a
	// *bool side-channel (NAT64 Phase C3). omitempty drops it when nil so
	// a non-egress peer / pre-C3 controller sees nothing — the controller
	// reads absent as "judge by staleness only".
	NAT64EgressHealthy *bool `json:"nat64EgressHealthy,omitempty"`
	// ScreenSharing tells the controller whether this device shares
	// its desktop right now, so the admin UI can offer to open it.
	ScreenSharing *bool `json:"screenSharing,omitempty"`
	// Links is the device's live tunnels. Absent when unknown, so the
	// controller keeps what it has; an empty list clears it.
	Links *[]restLinkReport `json:"links,omitempty"`
}

type restLinkReport struct {
	PublicKey       string `json:"publicKey"`
	Path            string `json:"path"`
	LatencyMs       *int32 `json:"latencyMs,omitempty"`
	RxBytes         uint64 `json:"rxBytes,omitempty"`
	TxBytes         uint64 `json:"txBytes,omitempty"`
	LastHandshakeAt int64  `json:"lastHandshakeAt,omitempty"`
}

func restLinks(in []clientsync.LinkReport) *[]restLinkReport {
	if in == nil {
		return nil
	}
	out := make([]restLinkReport, 0, len(in))
	for _, l := range in {
		r := restLinkReport{PublicKey: l.PublicKey, Path: l.Path, LatencyMs: l.LatencyMs, RxBytes: l.RxBytes, TxBytes: l.TxBytes}
		if !l.LastHandshakeAt.IsZero() {
			r.LastHandshakeAt = l.LastHandshakeAt.Unix()
		}
		out = append(out, r)
	}
	return &out
}

type restHeartbeatResponse struct {
	PeersChanged          bool   `json:"peersChanged"`
	PolicyChanged         bool   `json:"policyChanged"`
	CurrentPolicyRevision int64  `json:"currentPolicyRevision"`
	PeerSessionToken      string `json:"peerSessionToken,omitempty"`
	PeerSessionExpiresAt  int64  `json:"peerSessionExpiresAt,omitempty"`
}

// Heartbeat satisfies clientsync.Heartbeater. Errors propagate so the
// daemon can log+continue — restHeartbeater does NOT swallow the
// underlying HTTP error, leaving retry policy to RunHeartbeat (which
// today is "fire-and-forget on the next tick").
func (r *restHeartbeater) Heartbeat(ctx context.Context, args clientsync.HeartbeatArgs) (clientsync.HeartbeatResult, error) {
	body, err := json.Marshal(restHeartbeatRequest{
		PeerID:              args.PeerID,
		KnownPolicyRevision: args.KnownPolicyRevision,
		Endpoints:           args.Endpoints,
		BytesSent:           args.BytesSent,
		BytesReceived:       args.BytesReceived,
		NAT64EgressHealthy:  args.NAT64EgressHealthy,
		ScreenSharing:       screenSharingNow(),
		Links:               restLinks(args.Links),
	})
	if err != nil {
		return clientsync.HeartbeatResult{}, err
	}
	u, err := url.JoinPath(r.baseURL, "/api/v1/peers/heartbeat")
	if err != nil {
		return clientsync.HeartbeatResult{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return clientsync.HeartbeatResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if tok := r.session.Token(); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	if r.tenantSlug != "" {
		req.Header.Set("X-Tenant-Slug", r.tenantSlug)
	}
	resp, err := r.httpClient.Do(req)
	if err != nil {
		return clientsync.HeartbeatResult{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		return clientsync.HeartbeatResult{}, &httpStatusError{op: "heartbeat", code: resp.StatusCode, body: strings.TrimSpace(string(raw))}
	}
	var out restHeartbeatResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return clientsync.HeartbeatResult{}, fmt.Errorf("decode heartbeat response: %w", err)
	}
	if r.session != nil && out.PeerSessionToken != "" && out.PeerSessionExpiresAt > 0 && out.PeerSessionToken != r.session.Token() {
		exp := time.Unix(out.PeerSessionExpiresAt, 0)
		r.session.set(out.PeerSessionToken, exp)
		slog.Info("peer session token renewed", "expires_at", exp.UTC().Format(time.RFC3339))
	}
	return clientsync.HeartbeatResult{
		PeersChanged:          out.PeersChanged,
		PolicyChanged:         out.PolicyChanged,
		CurrentPolicyRevision: out.CurrentPolicyRevision,
	}, nil
}

// httpStatusError is a controller answer other than success. The status
// is a field so callers decide on the number; they used to look for
// "401" in the message, which a body or a port containing those digits
// also satisfied.
type httpStatusError struct {
	op   string
	code int
	body string
}

func (e *httpStatusError) Error() string { return fmt.Sprintf("%s http %d: %s", e.op, e.code, e.body) }

// statusOf returns the HTTP status err carries, or 0.
func statusOf(err error) int {
	var se *httpStatusError
	if errors.As(err, &se) {
		return se.code
	}
	return 0
}

// refreshingHeartbeater re-registers once when the controller rejects
// the bearer, then retries that heartbeat. The cooldown stops a dead
// credential from calling Register on every 30s tick.
type refreshingHeartbeater struct {
	inner   clientsync.Heartbeater
	refresh func(context.Context) error
	mu      sync.Mutex
	last    time.Time
	// refused is the last "this device is not welcome" status (403 or
	// 404), so the explanation is logged when it starts and when it
	// ends, not on every beat.
	refused int
}

func newRefreshingHeartbeater(inner clientsync.Heartbeater, refresh func(context.Context) error) clientsync.Heartbeater {
	return &refreshingHeartbeater{inner: inner, refresh: refresh}
}

func (h *refreshingHeartbeater) Heartbeat(ctx context.Context, args clientsync.HeartbeatArgs) (clientsync.HeartbeatResult, error) {
	res, err := h.inner.Heartbeat(ctx, args)
	code := statusOf(err)
	h.noteRefusal(err, code)
	if err == nil || h.refresh == nil || code != http.StatusUnauthorized {
		return res, err
	}
	h.mu.Lock()
	if !h.last.IsZero() && time.Since(h.last) < time.Minute {
		h.mu.Unlock()
		return res, err
	}
	h.last = time.Now()
	h.mu.Unlock()
	if rerr := h.refresh(ctx); rerr != nil {
		slog.Warn("peer session refresh failed", "err", rerr)
		return res, err
	}
	slog.Info("peer session refreshed after heartbeat rejected the bearer")
	return h.inner.Heartbeat(ctx, args)
}

// noteRefusal says, once, that the controller no longer accepts this
// device. A removed or disabled device used to beat on for ever with
// only a generic "heartbeat failed" every thirty seconds to show for it.
func (h *refreshingHeartbeater) noteRefusal(err error, code int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	refused := 0
	if code == http.StatusForbidden || code == http.StatusNotFound {
		refused = code
	}
	switch {
	case refused != 0 && h.refused == 0:
		slog.Error("the controller no longer accepts this device: it was removed or disabled by an admin. "+
			"Traffic to other devices will stop. Ask an admin to enable it, or run 'bamboo up' with a new key to join again.",
			"status", code)
	case refused == 0 && h.refused != 0 && err == nil:
		slog.Info("the controller accepts this device again")
	case refused == 0 && err != nil:
		return // some other failure says nothing about being refused
	}
	h.refused = refused
}
