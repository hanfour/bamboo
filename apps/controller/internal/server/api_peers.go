// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/hanfour/bamboo/apps/controller/internal/auth"
	"github.com/hanfour/bamboo/apps/controller/internal/clickhouse"
	"github.com/hanfour/bamboo/apps/controller/internal/db"
	"github.com/hanfour/bamboo/apps/controller/internal/db/repo"
	"github.com/hanfour/bamboo/apps/controller/internal/handlers"
	bamboov1 "github.com/hanfour/bamboo/proto/gen/go/bamboo/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// peerSessionTokenTTL is how long a Register-issued peer session
// token is valid. 24h matches the OIDC session TTL. Heartbeat renews
// a token that is inside peerSessionRenewWithin, so a long-running
// agent does not have to re-register on a timer.
const peerSessionTokenTTL = 24 * time.Hour

// peerSessionRenewWithin is how close to expiry a presented peer
// session must be before Heartbeat mints a replacement. The CLI
// heartbeat interval is 30s, so a multi-hour window still arrives
// while the current token verifies. Renewing only inside the window
// keeps a quiet agent from rotating a token on every tick.
const peerSessionRenewWithin = 6 * time.Hour

// REST adapters for the Coordinator service. The Apple clients (and
// any future REST-only consumer) use these instead of speaking gRPC,
// since gRPC-Swift adds a substantial toolchain footprint that does
// not pay off for our small request shapes.
//
// All three endpoints delegate to the same CoordinatorHandler the
// gRPC server uses, so validation, IP allocation, audit logging and
// the events bus all stay on a single code path.

// peerRegisterRequest mirrors bamboov1.RegisterRequest in JSON form.
type peerRegisterRequest struct {
	Hostname           string   `json:"hostname"`
	WireguardPublicKey string   `json:"wireguardPublicKey"`
	OS                 string   `json:"os"`
	ClientVersion      string   `json:"clientVersion"`
	PreAuthKeySecret   string   `json:"preAuthKeySecret,omitempty"`
	TenantSlug         string   `json:"tenantSlug,omitempty"`
	Endpoints          []string `json:"endpoints,omitempty"`
	// AdvertisedRoutes are CIDRs the peer would like to expose to
	// the rest of the tailnet (issue #136). Persisted on the peer
	// row; the admin must approve before they merge into other
	// peers' allowed_ips.
	AdvertisedRoutes []string `json:"advertisedRoutes,omitempty"`
	// AdvertiseExitNode signals --advertise-exit-node from the
	// client (issue #137). The admin then approves via
	// /api/v1/peers/{id}/exit-node/approve to make the peer
	// eligible as an exit node for others.
	AdvertiseExitNode bool `json:"advertiseExitNode,omitempty"`
	// AdvertiseNat64Egress signals --advertise-nat64-egress (NAT64
	// Phase C1). The admin then approves via
	// POST /api/v1/peers/{id}/nat64-egress to make the peer the
	// tenant's NAT64 translator egress.
	AdvertiseNat64Egress bool `json:"advertiseNat64Egress,omitempty"`
}

// peerJSON is the shape used in the register response and the SSE
// peer_added / peer_updated events.
type peerJSON struct {
	ID                 string   `json:"id"`
	TenantID           string   `json:"tenantId"`
	Hostname           string   `json:"hostname"`
	IP                 string   `json:"ip"`
	IP6                string   `json:"ip6,omitempty"`
	WireguardPublicKey string   `json:"wireguardPublicKey"`
	OS                 string   `json:"os,omitempty"`
	ClientVersion      string   `json:"clientVersion,omitempty"`
	Endpoints          []string `json:"endpoints,omitempty"`
	// PeerDNSName is the short DNS-safe label (e.g. "mac-mini")
	// under which this peer is reachable in the tenant tailnet via
	// MagicDNS — resolves to "<peer_dns_name>.bamboo". Empty for
	// legacy peers that haven't re-registered since the column
	// landed; omitempty so the wire shape stays unchanged for
	// callers that don't care.
	PeerDNSName string `json:"peerDnsName,omitempty"`
	// AllowedIps is the L3 reachability set the controller computed
	// for this peer from the recipient's perspective. Empty when the
	// recipient is the one registering or when policy denies the
	// pair. omitempty so dev-fallback responses (no policy authored)
	// match the pre-enforcement wire format.
	AllowedIps []string `json:"allowedIps,omitempty"`
	// ApprovalStatus mirrors the proto Peer.approval_status (issue
	// #133). One of "pending" / "approved" / "rejected". On the
	// Register response: clients can read self.ApprovalStatus to
	// learn if they are queued. Empty in legacy responses pre-#133;
	// clients should treat empty as approved for back-compat.
	ApprovalStatus string `json:"approvalStatus,omitempty"`
	// Tags are the peer's labels from the peer_tags join table.
	// Surfaced here so SSE peer_updated events carry tag changes
	// without forcing subscribers into a follow-up re-register;
	// also makes the Register response's peers[].tags symmetric
	// with the REST GET /api/v1/peers/{id} shape.
	Tags []string `json:"tags,omitempty"`
}

type peerRegisterResponse struct {
	Self           peerJSON   `json:"self"`
	Peers          []peerJSON `json:"peers"`
	PolicyRevision int64      `json:"policyRevision"`
	// PeerSessionToken is a short-lived HMAC-signed token bound to the
	// peer (tenant_id + peer_id + wireguard_public_key) that the
	// caller presents as Authorization: Bearer on subsequent peer-
	// mutation endpoints (heartbeat, watch, relay-token mint). Optional
	// in v1: the controller still honors the legacy X-Tenant-Slug
	// fallback when this is absent, so existing clients keep working
	// during the rollout. Once all clients submit the token, a future
	// PR will tighten the require-auth gate to require it. Empty when
	// the controller fails to mint (logged server-side) so clients can
	// degrade rather than fail registration.
	PeerSessionToken     string `json:"peerSessionToken,omitempty"`
	PeerSessionExpiresAt int64  `json:"peerSessionExpiresAt,omitempty"`
	// PreferredRegion is the controller's best guess at the
	// client's region (§4 P2 multi-relay stage 5.5). Derived
	// from the request IP against the BAMBOO_REGION_CIDRS table.
	// Empty when no table is configured or no CIDR matches —
	// client then falls back to its own local hint, or pure
	// RTT ranking. Field name mirrors proto's preferred_region.
	PreferredRegion string `json:"preferredRegion,omitempty"`
	// DNS64Enabled / NAT64Prefix surface the tenant's NAT64 config to the
	// Apple client, which registers over REST (the gRPC RegisterResponse
	// already carries these). The client decodes them to drive DNS64
	// synthesis (NAT64 Phase C4). omitempty so a DNS64-off tenant / pre-C4
	// client sees nothing new.
	DNS64Enabled bool   `json:"dns64Enabled,omitempty"`
	NAT64Prefix  string `json:"nat64Prefix,omitempty"`
	// NAT64EgressActive tells a CLI egress peer — which registers over REST,
	// not gRPC — that it is the approved+enabled NAT64 translator and should
	// stand up Tayga (Phase C2). The gRPC RegisterResponse already carries
	// this signal; the REST bridge dropped it, so CLI egresses registered
	// over REST never reconciled active and the translator never built.
	// omitempty mirrors DNS64Enabled: a non-egress / pre-C2 client sees nothing.
	NAT64EgressActive bool `json:"nat64EgressActive,omitempty"`
}

func (h *HTTPServer) apiPeersRegister(w http.ResponseWriter, r *http.Request) {
	// Outcome label for bamboo_register_total. Defaults to "error";
	// each happy / explicit-rejection path overwrites it. Catch-all
	// at the deferred Inc keeps the metric honest if a future return
	// path forgets to set outcome — we'd rather see "error" than
	// silently undercount.
	outcome := "error"
	defer func() {
		if h.metrics != nil {
			h.metrics.RegisterTotal.WithLabelValues(outcome).Inc()
		}
	}()

	var body peerRegisterRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil {
		outcome = "denied"
		writeError(w, http.StatusBadRequest, fmt.Errorf("decode request: %w", err))
		return
	}
	if body.Hostname == "" || body.WireguardPublicKey == "" {
		outcome = "denied"
		writeError(w, http.StatusBadRequest, errors.New("hostname and wireguardPublicKey are required"))
		return
	}

	// Prod-mode gate. A register call must carry at least one of:
	//   - a pre-auth-key secret in the body
	//   - a peer-session bearer (re-register of the same peer; the
	//     coordinator accepts it without redeeming the pre-auth key)
	//   - a user-session JWT (admin minting a peer through the API)
	// Pure X-Tenant-Slug fallback is rejected. The CoordinatorHandler's
	// resolveCredential applies the same gate when called over gRPC.
	if h.requireAuth {
		if body.PreAuthKeySecret == "" && h.peerSessionFromRequest(r) == nil {
			authn, err := h.authenticate(r)
			if err != nil || authn.claims == nil {
				outcome = "denied"
				writeError(w, http.StatusUnauthorized, errors.New("register requires a pre-auth key, peer-session bearer, or user-session credential"))
				return
			}
		}
	}

	// Forward x-tenant-slug from the explicit body field OR the
	// X-Tenant-Slug header into the gRPC handler's metadata channel —
	// the handler's resolveTenant reads from there. In prod mode the
	// resolveTenant gate ignores slug when no payload credential is
	// present, so this header is only consulted in dev.
	slug := body.TenantSlug
	if slug == "" {
		slug = r.Header.Get("X-Tenant-Slug")
	}
	ctx := r.Context()
	// Incoming metadata is what the coordinator reads. A live
	// peer-session bearer rides along so a re-register can renew that
	// peer without redeeming a single-use pre-auth key that the body
	// still carries for older controllers.
	md := make([]string, 0, 4)
	if slug != "" {
		ctx = metadata.AppendToOutgoingContext(ctx, "x-tenant-slug", slug)
		md = append(md, "x-tenant-slug", slug)
	}
	if h.peerSessionFromRequest(r) != nil {
		if tok := bearerToken(r); tok != "" {
			md = append(md, "authorization", "Bearer "+tok)
		}
	}
	if len(md) > 0 {
		ctx = metadata.NewIncomingContext(ctx, metadata.Pairs(md...))
	}

	req := &bamboov1.RegisterRequest{
		Hostname:           body.Hostname,
		WireguardPublicKey: body.WireguardPublicKey,
		Os:                 body.OS,
		ClientVersion:      body.ClientVersion,
		Endpoints:          body.Endpoints,
	}
	if body.PreAuthKeySecret != "" {
		req.Credential = &bamboov1.RegisterRequest_PreAuthKeySecret{
			PreAuthKeySecret: body.PreAuthKeySecret,
		}
	} else if tok := bearerToken(r); tok != "" {
		// User-session JWT or peer-session bearer, and no pre-auth
		// key. The coordinator distinguishes the two claim shapes.
		// A peer-session token may only re-register its own peer.
		req.Credential = &bamboov1.RegisterRequest_BearerToken{
			BearerToken: tok,
		}
	}
	resp, err := h.coord.Register(ctx, req)
	if err != nil {
		// Treat all gRPC InvalidArgument / Unauthenticated /
		// PermissionDenied / FailedPrecondition as "denied" — they
		// mean the caller's request was wrong, not that the
		// controller broke. Anything else is "error".
		if code := status.Code(err); code == codes.InvalidArgument ||
			code == codes.Unauthenticated || code == codes.PermissionDenied ||
			code == codes.FailedPrecondition {
			outcome = "denied"
		}
		writeGRPCError(w, err)
		return
	}
	outcome = "success"

	// Persist subnet-route advertisements + exit-node capability
	// (issues #136 + #137) as a side-channel after the mesh-state
	// register completes. The fields aren't part of the
	// CoordinatorService.Register proto today; carrying them on the
	// REST shape lets clients self-advertise without a proto bump,
	// at the cost of needing the peer.id from resp.Self.
	if selfID := resp.GetSelf().GetId(); selfID != "" {
		peerUUID, perr := uuid.Parse(selfID)
		tenantID, terr := uuid.Parse(resp.GetSelf().GetTenantId())
		if perr == nil && terr == nil {
			ctx := r.Context()
			if body.AdvertisedRoutes != nil {
				routes := body.AdvertisedRoutes
				if txErr := db.WithTenant(ctx, h.pool, tenantID, func(q db.Querier) error {
					return repo.NewPeers(q).SetAdvertisedRoutes(ctx, peerUUID, routes)
				}); txErr != nil {
					slog.Warn("set advertised_routes", "peer_id", selfID, "err", txErr)
				}
			}
			capable := body.AdvertiseExitNode
			if txErr := db.WithTenant(ctx, h.pool, tenantID, func(q db.Querier) error {
				return repo.NewPeers(q).SetExitNodeCapable(ctx, peerUUID, capable)
			}); txErr != nil {
				slog.Warn("set exit_node_capable", "peer_id", selfID, "err", txErr)
			}
			nat64 := body.AdvertiseNat64Egress
			if txErr := db.WithTenant(ctx, h.pool, tenantID, func(q db.Querier) error {
				return repo.NewPeers(q).SetNAT64EgressCapable(ctx, peerUUID, nat64)
			}); txErr != nil {
				slog.Warn("set nat64_egress_capable", "peer_id", selfID, "err", txErr)
			}
		}
	}

	out := peerRegisterResponse{
		Self:           protoPeerToJSON(resp.GetSelf()),
		Peers:          protoPeersToJSON(resp.GetPeers()),
		PolicyRevision: resp.GetPolicyRevision(),
		// §4 P2 stage 5.5: hint the client which region we
		// think they're in, based on the request IP vs the
		// operator-supplied BAMBOO_REGION_CIDRS table. Empty
		// when no table / no match; client treats as no-hint.
		PreferredRegion: h.regionMap.resolveRegion(clientIPFromRequest(r.RemoteAddr, r.Header.Get("X-Forwarded-For"))),
		DNS64Enabled:    resp.GetDns64Enabled(),
		// Only propagate the prefix when DNS64 is enabled; the proto layer
		// resolves an empty tenant prefix to the well-known default
		// (64:ff9b::/96) regardless of DNS64Enabled, so unconditionally
		// forwarding it would expose a non-empty prefix to clients whose
		// tenant hasn't enabled DNS64 — defeating the omitempty contract.
		NAT64Prefix: func() string {
			if resp.GetDns64Enabled() {
				return resp.GetNat64Prefix()
			}
			return ""
		}(),
		NAT64EgressActive: resp.GetNat64EgressActive(),
	}
	// Mint a peer session token for the caller. Failure here is
	// non-fatal — log and degrade rather than fail registration, since
	// the legacy slug-based path still works while clients roll out.
	if tok, exp, mintErr := h.mintPeerSession(resp.GetSelf(), body.WireguardPublicKey); mintErr != nil {
		slog.Warn("mint peer session token", "peer_id", resp.GetSelf().GetId(), "err", mintErr)
	} else {
		out.PeerSessionToken = tok
		out.PeerSessionExpiresAt = exp.Unix()
	}
	writeJSON(w, http.StatusOK, out)
}

// logPathTransition writes a path_change row to connection_events
// when a heartbeat reports a connection path different from the one
// persisted on the peer row (issue #138 v2). The row carries:
//
//   - source_peer_id      = the peer that transitioned
//   - destination_peer_id = uuid.Nil — path is a peer-wide property,
//     not per-link, so we don't synthesize a
//     specific destination
//   - event_type          = "path_change"
//   - path                = the new path string
//   - prev_path           = the prior path string (empty when this
//     is the first observation), letting the
//     UI render "direct ← relay" style labels.
//     Kept as its own column rather than packed
//     into `reason` so future event_types that
//     write free-form explanations (e.g.
//     "TCP RST") to reason don't collide.
//   - rtt_ms              = the latency reported alongside the new
//     path (0 ⇒ unknown)
//
// Failures are logged but do not propagate to the heartbeat
// response — admin-visibility data must not knock real clients
// offline. tenantID is resolved by the caller; the heartbeat body
// does not carry it.
//
// Idempotency: the caller already filtered out latency-only updates
// at the repo layer (SetConnectionPath returns pathChanged=false
// for those), so every row reaching this helper is a real flip.
//
// latencyMs is clamped to >=0 before the unsigned cast: a buggy
// client reporting a negative RTT must not wrap into ~4 billion ms
// in CH and pollute the timeline.
func (h *HTTPServer) logPathTransition(ctx context.Context, tenantID, peerID uuid.UUID, prevPath, newPath string, latencyMs int32) {
	if h.connEvents == nil {
		return
	}
	rtt := uint32(0)
	if latencyMs > 0 {
		rtt = uint32(latencyMs) //nolint:gosec // positive int32 always fits in uint32
	}
	if err := h.connEvents.Insert(ctx, &clickhouse.ConnectionEvent{
		TenantID:          tenantID,
		SourcePeerID:      peerID,
		DestinationPeerID: uuid.Nil,
		EventType:         "path_change",
		Path:              newPath,
		PrevPath:          prevPath,
		RTTMs:             rtt,
	}); err != nil {
		slog.Warn("path transition: clickhouse insert failed", "peer_id", peerID, "err", err)
	}
}

// logBandwidthSample writes a bandwidth_sample row to
// connection_events on every heartbeat that reports non-zero
// counters (§4 P2). The row carries:
//
//   - source_peer_id      = the peer reporting bytes
//   - destination_peer_id = uuid.Nil — bytes are aggregated across
//     every WG peer this row's peer talks to,
//     not per-link (per-link would require
//     the reporter to enumerate its wg peers
//     and produce one row per pair; deferred
//     to v2).
//   - event_type          = "bandwidth_sample"
//   - path                = the most-recent connection path the
//     reporter knows (empty when never set);
//     lets the reader correlate transfer
//     volume with direct-vs-relay state.
//   - bytes_sent / received = CUMULATIVE wg counters at this tick.
//     Readers compute deltas via window
//     functions; a row where current <
//     previous indicates an interface reset
//     and gets treated as the start of a new
//     session in the reader.
//
// Cumulative-vs-delta on the wire: storing cumulative keeps the
// controller stateless across reporter restarts (no last-known
// to track per peer). The reader pays a query-time cost for
// delta computation, which is the right place for it since the
// only consumer today is the (rarely-loaded) bandwidth chart.
//
// Failures are logged but never propagated to the heartbeat
// response — admin-visibility data must not knock real clients
// offline.
func (h *HTTPServer) logBandwidthSample(ctx context.Context, tenantID, peerID uuid.UUID, path string, bytesSent, bytesReceived uint64) {
	if h.connEvents == nil {
		return
	}
	if err := h.connEvents.Insert(ctx, &clickhouse.ConnectionEvent{
		TenantID:          tenantID,
		SourcePeerID:      peerID,
		DestinationPeerID: uuid.Nil,
		EventType:         "bandwidth_sample",
		Path:              path,
		BytesSent:         bytesSent,
		BytesReceived:     bytesReceived,
	}); err != nil {
		slog.Warn("bandwidth sample: clickhouse insert failed", "peer_id", peerID, "err", err)
	}
}

// mintPeerSession issues a peer-bound bearer token derived from the
// Register response. Pulls tenant_id + peer_id from the response (the
// authoritative source after IP allocation) and the wireguard pubkey
// from the request (the client's identity, locked into the claim).
func (h *HTTPServer) mintPeerSession(self *bamboov1.Peer, wgPublicKey string) (string, time.Time, error) {
	if self == nil {
		return "", time.Time{}, errors.New("register response missing self")
	}
	tenantID, err := uuid.Parse(self.GetTenantId())
	if err != nil {
		return "", time.Time{}, fmt.Errorf("parse tenant id: %w", err)
	}
	peerID, err := uuid.Parse(self.GetId())
	if err != nil {
		return "", time.Time{}, fmt.Errorf("parse peer id: %w", err)
	}
	exp := time.Now().Add(peerSessionTokenTTL)
	tok, err := auth.IssuePeerSessionToken(h.secret, auth.PeerSessionClaims{
		TenantID:    tenantID,
		PeerID:      peerID,
		WGPublicKey: wgPublicKey,
		ExpiresAt:   exp.Unix(),
	}, peerSessionTokenTTL)
	if err != nil {
		return "", time.Time{}, err
	}
	return tok, exp, nil
}

type peerHeartbeatRequest struct {
	PeerID              string   `json:"peerId"`
	KnownPolicyRevision int64    `json:"knownPolicyRevision"`
	Endpoints           []string `json:"endpoints,omitempty"`
	// ConnectionPath reports how this peer is currently reaching
	// the mesh (issue #138). One of "direct" / "relay" / "unknown".
	// Empty string → controller leaves the column unchanged so a
	// peer that doesn't yet detect path doesn't reset prior info.
	ConnectionPath string `json:"connectionPath,omitempty"`
	// LatencyMs is the most-recent RTT measurement the peer has
	// (heartbeat / ping). Zero → leave the column unchanged.
	LatencyMs int32 `json:"latencyMs,omitempty"`
	// BytesSent / BytesReceived are CUMULATIVE wg interface
	// counters this peer has observed since its wg interface came
	// up. Reset on peer reboot / interface restart — readers must
	// detect the monotonic-counter reset (a sample where current <
	// previous) and treat it as a fresh session. Both zero ⇒ the
	// reporter has no data yet (e.g. fresh interface, no traffic);
	// the controller skips the bandwidth-sample write to avoid
	// noise in the time series. Optional; clients that don't yet
	// implement bandwidth reporting omit the fields.
	BytesSent     uint64 `json:"bytesSent,omitempty"`
	BytesReceived uint64 `json:"bytesReceived,omitempty"`
	// NAT64EgressHealthy is the active egress's translator liveness, a
	// *bool side-channel (NAT64 Phase C3). nil → not an egress / pre-C3
	// CLI → the controller leaves the health columns unchanged (judged by
	// staleness only). Present true/false → persisted as healthy/unhealthy.
	NAT64EgressHealthy *bool `json:"nat64EgressHealthy,omitempty"`
	// ScreenSharing is whether the peer shares its desktop with the
	// mesh right now. nil → a client that does not report it; the
	// column is left as it is.
	ScreenSharing *bool `json:"screenSharing,omitempty"`
	// Links is the device's tunnels to other devices, one per peer it
	// has a recent handshake with. A nil slice means the client does
	// not report links (older client) and leaves the stored rows
	// alone; an empty one means no tunnel is up and clears them.
	Links []peerLinkReport `json:"links"`
}

type peerHeartbeatResponse struct {
	PeersChanged          bool  `json:"peersChanged"`
	PolicyChanged         bool  `json:"policyChanged"`
	CurrentPolicyRevision int64 `json:"currentPolicyRevision"`
	// Set only when the presented peer session is inside the renewal
	// window. Absent otherwise, so a client that does not know the
	// fields keeps its current token.
	PeerSessionToken     string `json:"peerSessionToken,omitempty"`
	PeerSessionExpiresAt int64  `json:"peerSessionExpiresAt,omitempty"`
}

func (h *HTTPServer) apiPeersHeartbeat(w http.ResponseWriter, r *http.Request) {
	// See apiPeersRegister for the outcome-defer rationale. Heartbeat
	// is the highest-rate endpoint the controller serves (every peer
	// hits it every ~30s), so the metric is what surfaces hot-path
	// regressions fastest after a deploy.
	outcome := "error"
	defer func() {
		if h.metrics != nil {
			h.metrics.HeartbeatTotal.WithLabelValues(outcome).Inc()
		}
	}()

	var body peerHeartbeatRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<18)).Decode(&body); err != nil {
		outcome = "denied"
		writeError(w, http.StatusBadRequest, fmt.Errorf("decode request: %w", err))
		return
	}
	// Prod-mode gate. Heartbeat is peer-id-scoped, so the credential
	// must bind to *this* peer: either a peer-session bearer whose
	// claim matches body.PeerID, or a user-session JWT (admin
	// driving a peer manually). The previous slug-only path is
	// rejected.
	if h.requireAuth {
		if code := h.peerCredentialStatus(r, body.PeerID); code != 0 {
			outcome = "denied"
			writeError(w, code, errors.New("heartbeat requires a peer-session bearer matching the peerId, or a user-session credential for the peer's tenant"))
			return
		}
	}
	resp, err := h.coord.Heartbeat(h.contextWithKnownTenant(r), &bamboov1.HeartbeatRequest{
		PeerId:              body.PeerID,
		KnownPolicyRevision: body.KnownPolicyRevision,
		Endpoints:           body.Endpoints,
	})
	if err != nil {
		if code := status.Code(err); code == codes.InvalidArgument ||
			code == codes.Unauthenticated || code == codes.PermissionDenied ||
			code == codes.NotFound {
			outcome = "denied"
		}
		writeGRPCError(w, err)
		return
	}
	outcome = "success"
	// Connection-path, bandwidth, and NAT64-health side-channels are
	// admin-visibility data, not part of the mesh-state contract.
	// Heartbeat is not audited. A failure here must not fail the response.
	if peerID, perr := uuid.Parse(body.PeerID); perr == nil {
		h.recordHeartbeatSideChannel(r, peerID, body)
	}
	out := peerHeartbeatResponse{
		PeersChanged:          resp.GetPeersChanged(),
		PolicyChanged:         resp.GetPolicyChanged(),
		CurrentPolicyRevision: resp.GetCurrentPolicyRevision(),
	}
	if tok, exp, ok := h.renewPeerSession(h.peerSessionFromRequest(r), time.Now()); ok {
		out.PeerSessionToken = tok
		out.PeerSessionExpiresAt = exp.Unix()
	}
	writeJSON(w, http.StatusOK, out)
}

// renewPeerSession mints a replacement peer session when the presented
// token is inside the renewal window. The caller still has to present
// a token that verifies, so an already-expired bearer cannot renew
// itself here. ok is false when no renewal is due.
func (h *HTTPServer) renewPeerSession(claims *auth.PeerSessionClaims, now time.Time) (string, time.Time, bool) {
	if h == nil || claims == nil || len(h.secret) == 0 || claims.ExpiresAt == 0 {
		return "", time.Time{}, false
	}
	if time.Unix(claims.ExpiresAt, 0).After(now.Add(peerSessionRenewWithin)) {
		return "", time.Time{}, false
	}
	exp := now.Add(peerSessionTokenTTL)
	tok, err := auth.IssuePeerSessionToken(h.secret, auth.PeerSessionClaims{
		TenantID:    claims.TenantID,
		PeerID:      claims.PeerID,
		WGPublicKey: claims.WGPublicKey,
		ExpiresAt:   exp.Unix(),
	}, peerSessionTokenTTL)
	if err != nil {
		slog.Warn("renew peer session token", "peer_id", claims.PeerID, "err", err)
		return "", time.Time{}, false
	}
	return tok, exp, true
}

// contextWithKnownTenant stamps a tenant the HTTP layer already
// resolved from a verified credential, so coordinator reads do not
// fall through to the pool just because the request has no gRPC metadata.
func (h *HTTPServer) contextWithKnownTenant(r *http.Request) context.Context {
	if tid, ok := h.peerRequestTenantID(r); ok {
		return handlers.WithKnownTenantID(r.Context(), tid)
	}
	return r.Context()
}

// peerRequestTenantID is the tenant a peer-session bearer, user-session
// JWT, or API token already names. It does not read a tenant-scoped
// table. ok is false when the request has no such credential.
func (h *HTTPServer) peerRequestTenantID(r *http.Request) (uuid.UUID, bool) {
	if claims := h.peerSessionFromRequest(r); claims != nil && claims.TenantID != uuid.Nil {
		return claims.TenantID, true
	}
	if !h.requireAuth {
		return uuid.Nil, false
	}
	authn, err := h.authenticate(r)
	if err != nil || authn == nil {
		return uuid.Nil, false
	}
	if authn.apiToken != nil && authn.apiToken.TenantID != uuid.Nil {
		return authn.apiToken.TenantID, true
	}
	if authn.claims != nil && authn.claims.TenantID != uuid.Nil {
		return authn.claims.TenantID, true
	}
	return uuid.Nil, false
}

// recordHeartbeatSideChannel persists connection path, bandwidth samples,
// and NAT64 egress health after coord.Heartbeat. Peer-table writes run
// inside WithTenant once the tenant is known. ClickHouse inserts stay
// outside that transaction. Heartbeat is not audited.
func (h *HTTPServer) recordHeartbeatSideChannel(r *http.Request, peerID uuid.UUID, body peerHeartbeatRequest) {
	doPath := false
	// Invalid path strings are ignored at the API edge. The column's
	// CHECK constraint would otherwise surface as a 500 (issue #138).
	switch body.ConnectionPath {
	case "direct", "relay", "unknown":
		doPath = true
	}
	doBytes := body.BytesSent > 0 || body.BytesReceived > 0
	doHealth := body.NAT64EgressHealthy != nil
	doScreen := body.ScreenSharing != nil
	doLinks := body.Links != nil
	var links []repo.LinkReport
	if doLinks {
		links = sanitizeLinks(body.Links)
		// A client that reports links but no path of its own gets one
		// from them, so the device list and the map agree.
		if !doPath {
			if p, ms, ok := summarizeLinks(links); ok {
				body.ConnectionPath, body.LatencyMs, doPath = p, ms, true
			}
		}
	}
	if !doPath && !doBytes && !doHealth && !doScreen && !doLinks {
		return
	}

	ctx := r.Context()
	tenantID, ok := h.peerRequestTenantID(r)
	if !ok {
		var p *repo.Peer
		err := db.WithBypass(ctx, h.pool, func(q db.Querier) error {
			row, gerr := repo.NewPeers(q).GetByID(ctx, peerID)
			if gerr != nil {
				return gerr
			}
			p = row
			return nil
		})
		if err != nil || p == nil {
			slog.Warn("heartbeat: peer lookup failed", "peer_id", peerID, "err", err)
			return
		}
		tenantID = p.TenantID
	}

	if doPath {
		var prevPath string
		var pathChanged bool
		txErr := db.WithTenant(ctx, h.pool, tenantID, func(q db.Querier) error {
			prev, changed, err := repo.NewPeers(q).SetConnectionPath(ctx, peerID, body.ConnectionPath, body.LatencyMs)
			if err != nil {
				return err
			}
			prevPath, pathChanged = prev, changed
			return nil
		})
		// Log a path_change row only on a real path transition (issue
		// #138 v2). Latency-only updates return pathChanged=false at
		// the repo layer so RTT flicker does not flood the timeline.
		if txErr != nil {
			slog.Warn("set connection path", "peer_id", peerID, "err", txErr)
		} else if pathChanged {
			h.logPathTransition(ctx, tenantID, peerID, prevPath, body.ConnectionPath, body.LatencyMs)
		}
	}
	// Skip all-zero counters — a peer that hasn't transferred anything
	// yet would drown the bandwidth time series in noise (§4 P2).
	if doBytes {
		// The device row carries the totals so the console can show
		// traffic without the optional event store.
		if txErr := db.WithTenant(ctx, h.pool, tenantID, func(q db.Querier) error {
			return repo.NewPeers(q).SetTraffic(ctx, peerID, clampInt64(body.BytesReceived), clampInt64(body.BytesSent))
		}); txErr != nil {
			slog.Warn("set peer traffic", "peer_id", peerID, "err", txErr)
		}
		h.logBandwidthSample(ctx, tenantID, peerID, body.ConnectionPath, body.BytesSent, body.BytesReceived)
	}
	// nil was already filtered: a non-egress / pre-C3 CLI leaves the
	// NAT64 health columns untouched (NAT64 Phase C3).
	if doHealth {
		reported := *body.NAT64EgressHealthy
		if txErr := db.WithTenant(ctx, h.pool, tenantID, func(q db.Querier) error {
			return repo.NewPeers(q).SetNAT64EgressHealth(ctx, peerID, reported)
		}); txErr != nil {
			slog.Warn("set nat64 egress health", "peer_id", peerID, "err", txErr)
		}
	}
	if doLinks {
		if txErr := db.WithTenant(ctx, h.pool, tenantID, func(q db.Querier) error {
			l := repo.NewLinks(q)
			if err := l.Replace(ctx, tenantID, peerID, links); err != nil {
				return err
			}
			// The device's own "last handshake" is the newest of its
			// tunnels'; a handshake dated in the future is a wrong
			// clock, not news.
			var newest time.Time
			for _, x := range links {
				if x.LastHandshakeAt != nil && x.LastHandshakeAt.After(newest) && !x.LastHandshakeAt.After(time.Now().Add(time.Minute)) {
					newest = *x.LastHandshakeAt
				}
			}
			if newest.IsZero() {
				return nil
			}
			return l.TouchHandshake(ctx, peerID, newest)
		}); txErr != nil {
			slog.Warn("replace peer links", "peer_id", peerID, "err", txErr)
		}
	}
	if doScreen {
		sharing := *body.ScreenSharing
		if txErr := db.WithTenant(ctx, h.pool, tenantID, func(q db.Querier) error {
			return repo.NewPeers(q).SetScreenSharing(ctx, peerID, sharing)
		}); txErr != nil {
			slog.Warn("set screen sharing", "peer_id", peerID, "err", txErr)
		}
	}
}

// apiPeersWatch streams WatchPeers events as Server-Sent Events. The
// peer_id is supplied via query string. Each event is encoded as:
//
//	event: <type>\n
//	data: <json>\n\n
//
// where <type> is one of peer_added, peer_updated, peer_removed,
// policy_changed. Browsers and Swift clients (URLSession bytes API)
// consume this directly without an SSE library.
//
// The handler also emits a periodic SSE comment (`: keepalive\n\n`)
// every watchKeepaliveInterval. SSE comments start with ':' and are
// ignored by all conformant clients including the Swift PeerWatcher
// (which only matches `event: ` / `data: ` line prefixes). The point
// is to keep TCP/HTTP-2 idle timeouts from tearing the stream down
// between real events: mesh debug 2026-05-22 showed steady
// NSURLErrorDomain Code=-1005 ("network connection was lost") drops
// every 30–60s in the absence of activity, which then forced a
// retry+resubscribe burst on every peer.
func (h *HTTPServer) apiPeersWatch(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	peerID := r.URL.Query().Get("peerId")
	// Prod-mode gate. Same logic as heartbeat — watch is peer-id-
	// scoped, so the credential must bind to this peer.
	if h.requireAuth {
		if code := h.peerCredentialStatus(r, peerID); code != 0 {
			writeError(w, code, errors.New("watch requires a peer-session bearer matching the peerId, or a user-session credential for the peer's tenant"))
			return
		}
	}
	ch, cancel, err := h.coord.SubscribePeer(h.contextWithKnownTenant(r), peerID)
	if err != nil {
		writeGRPCError(w, err)
		return
	}
	defer cancel()

	clearStreamDeadlines(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	// bamboo_watch_streams_active is incremented for the lifetime of
	// the stream. Inc + deferred Dec covers all exit paths (client
	// disconnect, ctx cancel, server shutdown, write error inside
	// streamWatchEvents). nil-safe so test fixtures that bypass
	// NewHTTPServer still work.
	if h.metrics != nil {
		h.metrics.WatchStreamsActive.Inc()
		defer h.metrics.WatchStreamsActive.Dec()
	}

	streamWatchEvents(r.Context(), w, flusher, ch, watchKeepaliveInterval)
}

// streamWatchEvents drains events from ch to w as SSE frames, with
// a periodic SSE comment frame to defeat HTTP/2 + load-balancer idle
// timeouts. Returns when ch is closed, when the context is done, or
// when a write to w fails. Factored out of apiPeersWatch so tests
// can exercise the keepalive timing without standing up a full HTTP
// server + coordinator subscription.
func streamWatchEvents(
	ctx context.Context,
	w io.Writer,
	flusher http.Flusher,
	ch <-chan *bamboov1.WatchPeersEvent,
	keepaliveInterval time.Duration,
) {
	keepalive := time.NewTicker(keepaliveInterval)
	defer keepalive.Stop()

	for {
		select {
		case event, ok := <-ch:
			if !ok {
				return
			}
			if err := writeSSE(w, event); err != nil {
				return
			}
			flusher.Flush()
		case <-keepalive.C:
			if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case <-ctx.Done():
			return
		}
	}
}

// watchKeepaliveInterval is the period between SSE comment frames on
// /api/v1/peers/watch. 20s is well under the 30-60s idle-disconnect
// window we observed in production; an integer divisor of 60s also
// stays well clear of common load-balancer 30s defaults. Package-
// scoped + non-const so server-package tests can override.
var watchKeepaliveInterval = 20 * time.Second

func writeSSE(w io.Writer, event *bamboov1.WatchPeersEvent) error {
	switch e := event.GetEvent().(type) {
	case *bamboov1.WatchPeersEvent_PeerAdded:
		return writeSSEEvent(w, "peer_added", map[string]any{
			"peer": protoPeerToJSON(e.PeerAdded.GetPeer()),
		})
	case *bamboov1.WatchPeersEvent_PeerUpdated:
		return writeSSEEvent(w, "peer_updated", map[string]any{
			"peer": protoPeerToJSON(e.PeerUpdated.GetPeer()),
		})
	case *bamboov1.WatchPeersEvent_PeerRemoved:
		return writeSSEEvent(w, "peer_removed", map[string]any{
			"peerId": e.PeerRemoved.GetPeerId(),
		})
	case *bamboov1.WatchPeersEvent_PolicyChanged:
		return writeSSEEvent(w, "policy_changed", map[string]any{
			"policyRevision": e.PolicyChanged.GetPolicyRevision(),
		})
	case *bamboov1.WatchPeersEvent_RelaysChanged:
		// §4 P2 multi-relay stage 4a: a relay flipped eligibility
		// (admin enable/disable, health reaper marked it
		// unhealthy / recovered). Payload is the FRESH eligible
		// list so clients can re-pick without a re-register
		// round-trip. Field names mirror RegisterResponse's
		// `relayServers` so the client decoder can reuse the
		// same type.
		relays := e.RelaysChanged.GetRelayServers()
		out := make([]map[string]any, 0, len(relays))
		for _, rs := range relays {
			out = append(out, map[string]any{
				"id":        rs.GetId(),
				"region":    rs.GetRegion(),
				"hostname":  rs.GetHostname(),
				"port":      rs.GetPort(),
				"publicKey": rs.GetPublicKey(),
			})
		}
		return writeSSEEvent(w, "relays_changed", map[string]any{
			"relayServers": out,
		})
	default:
		return nil
	}
}

func writeSSEEvent(w io.Writer, name string, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, data)
	return err
}

// writeGRPCError translates the grpc status of an error returned by
// the CoordinatorHandler into an HTTP status code. Errors without a
// gRPC status fall back to 500.
func writeGRPCError(w http.ResponseWriter, err error) {
	st, ok := status.FromError(err)
	if !ok {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	httpStatus := http.StatusInternalServerError
	switch st.Code().String() {
	case "InvalidArgument":
		httpStatus = http.StatusBadRequest
	case "Unauthenticated":
		httpStatus = http.StatusUnauthorized
	case "PermissionDenied":
		httpStatus = http.StatusForbidden
	case "NotFound":
		httpStatus = http.StatusNotFound
	case "AlreadyExists":
		httpStatus = http.StatusConflict
	case "ResourceExhausted":
		httpStatus = http.StatusTooManyRequests
	case "Unimplemented":
		httpStatus = http.StatusNotImplemented
	}
	writeError(w, httpStatus, errors.New(st.Message()))
}

func protoPeerToJSON(p *bamboov1.Peer) peerJSON {
	if p == nil {
		return peerJSON{}
	}
	return peerJSON{
		ID:                 p.GetId(),
		TenantID:           p.GetTenantId(),
		Hostname:           p.GetHostname(),
		IP:                 p.GetIp(),
		IP6:                p.GetIp6(),
		WireguardPublicKey: p.GetWireguardPublicKey(),
		OS:                 p.GetOs(),
		ClientVersion:      p.GetClientVersion(),
		Endpoints:          p.GetEndpoints(),
		PeerDNSName:        p.GetPeerDnsName(),
		AllowedIps:         p.GetAllowedIps(),
		ApprovalStatus:     p.GetApprovalStatus(),
		Tags:               p.GetTags(),
	}
}

func protoPeersToJSON(in []*bamboov1.Peer) []peerJSON {
	out := make([]peerJSON, 0, len(in))
	for _, p := range in {
		out = append(out, protoPeerToJSON(p))
	}
	return out
}
