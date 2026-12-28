// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/hanfour/bamboo/apps/controller/internal/auth"
	"github.com/hanfour/bamboo/apps/controller/internal/db"
	"github.com/hanfour/bamboo/apps/controller/internal/db/repo"
	"github.com/hanfour/bamboo/apps/controller/internal/handlers"
	"github.com/hanfour/bamboo/apps/controller/internal/nat64"
	"github.com/hanfour/bamboo/apps/controller/internal/policy"
	"github.com/hanfour/bamboo/apps/controller/internal/policy/recommend"
	"github.com/hanfour/bamboo/apps/controller/internal/routes"
)

// routeAPI dispatches /api/v1/* to JSON endpoints.
//
// Auth precedence (per ADR 0012, Phase 2 starting state):
//  1. Authorization: Bearer <jwt>
//  2. Cookie: bamboo_session=<jwt>
//  3. X-Tenant-Slug header (dev fallback; tenant only, no user)
//  4. "default" tenant (dev convenience)
//
// Read endpoints accept GET; the peer-mutation endpoints under
// /api/v1/peers/{register,heartbeat} accept POST. The
// /api/v1/peers/watch endpoint is GET (Server-Sent Events stream).
func (h *HTTPServer) routeAPI(w http.ResponseWriter, r *http.Request) {
	// Peer mutation + watch endpoints have non-GET methods or stream
	// responses; route them before the read-only switch below.
	switch r.URL.Path {
	case "/api/v1/peers/register":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.apiPeersRegister(w, r)
		return
	case "/api/v1/peers/heartbeat":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.apiPeersHeartbeat(w, r)
		return
	case "/api/v1/peers/watch":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.apiPeersWatch(w, r)
		return
	}

	authn, err := h.authenticate(r)
	if err != nil {
		writeError(w, http.StatusUnauthorized, err)
		return
	}

	// Prod-mode gate. /api/v1/me is exempt so the Web can render its
	// signed-out landing state without seeing a 401; everything else
	// requires a valid JWT once require_auth is on. Peer-id-only paths
	// (/peers/register, /peers/heartbeat, /peers/watch) short-circuited
	// before this block, so this check covers only the read+admin REST
	// surface.
	if h.requireAuth && authn.claims == nil && r.URL.Path != "/api/v1/me" {
		writeError(w, http.StatusUnauthorized, errors.New("authentication required"))
		return
	}

	tenant, err := h.resolveTenant(r, authn)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}

	// Dispatch to the per-resource routers (api_router.go). Each returns
	// true once it owns — and has answered — the path; the order matches
	// the original if-chain. routeReadOnlyAndDNS is terminal (handles the
	// GET-only reads, /dns, and the canonical no-route 404).
	switch {
	case h.routePeersSub(w, r, authn, tenant):
	case h.routePreAuthKeys(w, r, authn, tenant):
	case h.routeInvitations(w, r, authn, tenant):
	case h.routeAPITokens(w, r, authn, tenant):
	case h.routeWebhooks(w, r, authn, tenant):
	case h.routeIngress(w, r, authn, tenant):
	case h.routePolicy(w, r, authn, tenant):
	default:
		h.routeReadOnlyAndDNS(w, r, authn, tenant)
	}
}

// writeRouteMissing writes the canonical "no REST route matched"
// response. Distinct from handler-level 404s (which are still
// http.NotFound, used for resource lookups under a known route)
// because clients need to tell "controller doesn't know this URL"
// apart from "controller knows the URL but the resource is gone".
// The contract test in test/e2e/web_route_contract_test.go pins
// this distinction so Web→Controller route drift surfaces in CI.
func writeRouteMissing(w http.ResponseWriter) {
	writeError(w, http.StatusNotFound, errors.New("route not registered"))
}

// authnContext is what authenticate produces. Exactly one of
// claims or apiToken is non-nil after a successful authentication;
// the dev-fallback path leaves both nil so the caller resolves the
// tenant via header.
//
//   - claims: an OIDC-issued session JWT (interactive user). The
//     existing user-membership + admin gates apply.
//   - apiToken: a long-lived API token (CI / script). v1 grants
//     tenant-admin scope unconditionally; future scope work tightens
//     this without changing the field shape.
type authnContext struct {
	claims   *auth.SessionClaims
	apiToken *repo.APIToken
}

// authenticate validates a session JWT from the Authorization header
// (preferred) or the bamboo_session cookie. Returns an authnContext
// with nil claims when no credentials are present so the caller can
// fall back to header-based dev mode. Returns an error only when a
// credential is present but invalid.
//
// When a JWT is present and verified, this also validates tenant
// membership: the user's persisted users.tenant_id must equal the
// token's TenantID claim. A mismatch indicates a stale JWT issued
// before the user was moved to (or removed from) the claimed tenant,
// and is rejected so the old token cannot grant cross-tenant access
// for the rest of its TTL.
func (h *HTTPServer) authenticate(r *http.Request) (*authnContext, error) {
	var claims *auth.SessionClaims
	if tok := bearerToken(r); tok != "" {
		// Bearer routing — the bat_ prefix shifts to the API-token
		// path so a session-JWT verifier doesn't reject the token
		// before the API-token middleware sees it. Anything else
		// falls through to session-JWT verification.
		if strings.HasPrefix(tok, auth.APITokenPrefix) {
			at, err := h.verifyAPIToken(r.Context(), tok)
			if err != nil {
				return nil, err
			}
			return &authnContext{apiToken: at}, nil
		}
		c, err := auth.VerifySessionToken(h.secret, tok)
		if err != nil {
			return nil, errors.New("invalid bearer token")
		}
		claims = c
	} else if cookie, err := r.Cookie(SessionCookieName); err == nil && cookie.Value != "" {
		c, err := auth.VerifySessionToken(h.secret, cookie.Value)
		if err != nil {
			return nil, errors.New("invalid session cookie")
		}
		claims = c
	}
	if claims == nil {
		// No credential — dev fallback path. The caller resolves tenant
		// from X-Tenant-Slug or "default".
		return &authnContext{}, nil
	}
	// Unit tests construct HTTPServer directly without a users repo to
	// exercise JWT parsing in isolation; skip the membership check in
	// that case. Production always wires users via NewHTTPServer.
	if h.users != nil {
		// Membership check already knows the tenant from the verified
		// JWT. Run it inside WithTenant so RLS on users fails closed
		// instead of seeing an unset app.tenant_id (ADR-0014).
		var user *repo.User
		err := db.WithTenant(r.Context(), h.pool, claims.TenantID, func(q db.Querier) error {
			u, gerr := repo.NewUsers(q).GetByID(r.Context(), claims.UserID)
			if gerr != nil {
				return gerr
			}
			user = u
			return nil
		})
		if err != nil {
			if errors.Is(err, repo.ErrNotFound) {
				return nil, errors.New("user not found")
			}
			return nil, fmt.Errorf("resolve user: %w", err)
		}
		if user.TenantID != claims.TenantID {
			return nil, errors.New("tenant membership mismatch")
		}
		// Slice 3b: per-user session version. Reject when the
		// token was minted before an admin bumped the user's
		// counter. claims.SV == user.SessionVersion == 0 on the
		// untouched-rollout path, so this is a no-op until an
		// admin invokes the sign-out-all endpoint.
		if claims.SV < user.SessionVersion {
			return nil, errors.New("session revoked (force sign-out)")
		}
	}
	// Revocation denylist. Tokens minted before slice 3a have no
	// jti claim — we skip the check there so legacy in-flight
	// tokens stay valid until their natural TTL. The repo is also
	// nil in unit-test fixtures that don't wire DB; treat that the
	// same as the legacy case.
	if h.revoked != nil && claims.JTI != uuid.Nil {
		revoked, err := h.revoked.IsRevoked(r.Context(), claims.JTI)
		if err != nil {
			return nil, fmt.Errorf("revocation check: %w", err)
		}
		if revoked {
			return nil, errors.New("session revoked")
		}
	}
	return &authnContext{claims: claims}, nil
}

// verifyAPIToken parses the bat_ plaintext, fetches the row by
// its embedded id, bcrypt-verifies the secret, and refuses tokens
// that are revoked or expired. On success returns the resolved
// APIToken (used by requireAdmin + resolveTenant). Side effect:
// bumps last_used_at on a fresh goroutine so the caller's request
// doesn't wait on a write.
//
// Errors deliberately surface the same shape ("invalid api token")
// regardless of the failure cause (parse / missing / wrong secret /
// expired). The client can't tell which token it had wrong, which
// is the right security default — a "expired" vs "revoked" hint
// would let an attacker enumerate active tokens.
func (h *HTTPServer) verifyAPIToken(ctx context.Context, plaintext string) (*repo.APIToken, error) {
	const errMsg = "invalid api token"
	id, err := auth.ParseAPIToken(plaintext)
	if err != nil {
		return nil, errors.New(errMsg)
	}
	if h.apiTokens == nil {
		return nil, errors.New(errMsg)
	}
	// Bootstrap: the token row is how we learn the tenant.
	var tok *repo.APIToken
	err = db.WithBypass(ctx, h.pool, func(q db.Querier) error {
		row, gerr := repo.NewAPITokens(q).GetByID(ctx, id)
		if gerr != nil {
			return gerr
		}
		tok = row
		return nil
	})
	if err != nil {
		return nil, errors.New(errMsg)
	}
	if err := auth.VerifyHash(plaintext, tok.SecretHash); err != nil {
		return nil, errors.New(errMsg)
	}
	now := time.Now().UTC()
	if !tok.IsActive(now) {
		return nil, errors.New(errMsg)
	}
	// Fire-and-forget last_used bump. The user-facing request
	// can't wait on a write here — a stale "last used" column is
	// a much cheaper loss than added auth latency on every API call.
	go func(id uuid.UUID, at time.Time) {
		bgCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		uerr := db.WithBypass(bgCtx, h.pool, func(q db.Querier) error {
			return repo.NewAPITokens(q).MarkUsed(bgCtx, id, at)
		})
		if uerr != nil {
			slog.Warn("api_token: mark-used failed", "token_id", id, "err", uerr)
		}
	}(tok.ID, now)
	return tok, nil
}

func bearerToken(r *http.Request) string {
	v := r.Header.Get("Authorization")
	if v == "" {
		return ""
	}
	const prefix = "Bearer "
	if !strings.HasPrefix(v, prefix) {
		return ""
	}
	return strings.TrimSpace(v[len(prefix):])
}

// peerCredentialStatus reports whether the request may act on the given
// peer_id, as the HTTP status the caller should return: 0 means authorized;
// otherwise 401 or 404. It returns 404 — not 403/401 — when the caller holds
// a valid user session whose tenant does NOT own the target peer (or the peer
// doesn't exist), so a foreign caller can't probe peer existence across
// tenants, matching GET /peers/{id}. Two credential paths:
//
//   - A peer-session bearer whose claim's peer_id equals expectedPeerID (and
//     whose peer still exists / hasn't rotated pubkey / moved tenants). A
//     valid peer-session token aimed at a different peer is 401 — a real
//     credential, just not for this peer.
//   - A user-session JWT whose tenant owns expectedPeerID.
//
// Without the tenant binding on the user-session path, any authenticated user
// could watch/heartbeat any peer id across tenants — netmap disclosure +
// WireGuard endpoint poisoning (see crosstenant_authz_test.go). Designed to be
// called only when h.requireAuth is true.
func (h *HTTPServer) peerCredentialStatus(r *http.Request, expectedPeerID string) int {
	// Peer-session bearer: authorized only for its own peer_id.
	if claims := h.peerSessionFromRequest(r); claims != nil {
		if claims.PeerID.String() == expectedPeerID {
			// Re-validate state (pubkey rotation, tenant move, etc.).
			if tenant, _ := h.usePeerSessionTenant(r); tenant != nil {
				return 0
			}
		}
		// Valid peer-session token, but not bound to this peer (or its peer
		// state no longer matches) — unauthorized, not "not found".
		return http.StatusUnauthorized
	}
	// User-session JWT path. Authentication alone is not enough: the claim's
	// tenant must own expectedPeerID, otherwise a tenant-A user could act on
	// a tenant-B peer (cross-tenant IDOR).
	authn, err := h.authenticate(r)
	if err != nil || authn.claims == nil {
		return http.StatusUnauthorized
	}
	// peers is always wired in production; a repo-less unit-test handler can't
	// verify ownership, so fail closed rather than panic.
	if h.peers == nil {
		return http.StatusUnauthorized
	}
	peerID, err := uuid.Parse(expectedPeerID)
	if err != nil {
		return http.StatusNotFound
	}
	// The session claim already names the tenant; scope the peer
	// lookup so RLS hides foreign rows as not-found (same 404).
	var peer *repo.Peer
	err = db.WithTenant(r.Context(), h.pool, authn.claims.TenantID, func(q db.Querier) error {
		p, gerr := repo.NewPeers(q).GetByID(r.Context(), peerID)
		if errors.Is(gerr, repo.ErrNotFound) {
			return nil
		}
		if gerr != nil {
			return gerr
		}
		peer = p
		return nil
	})
	if err != nil || peer == nil || peer.TenantID != authn.claims.TenantID {
		return http.StatusNotFound
	}
	return 0
}

// peerSessionFromRequest extracts a peer-session bearer token from
// the Authorization header and returns its verified claims. Returns
// (nil, nil) when no bearer is present so callers can fall back to
// other auth paths (user-session JWT, X-Tenant-Slug). Returns (nil,
// nil) also when the bearer fails peer-session verification — the
// same header is shared with user-session JWTs, and only one of the
// two should succeed for a given token; the caller's authenticate()
// path handles the user-session case independently.
//
// A token whose signature is valid but whose embedded peer is missing
// or has been moved to a different tenant produces a non-nil claims
// pointer; callers must validate the peer still exists and matches
// before trusting the claim (see usePeerSessionTenant).
func (h *HTTPServer) peerSessionFromRequest(r *http.Request) *auth.PeerSessionClaims {
	tok := bearerToken(r)
	if tok == "" {
		return nil
	}
	claims, err := auth.VerifyPeerSessionToken(h.secret, tok)
	if err != nil {
		return nil
	}
	return claims
}

// usePeerSessionTenant returns the tenant identified by a peer-
// session bearer, after verifying the claimed peer still exists and
// still belongs to the claimed tenant with the claimed wireguard
// pubkey. This is the path callers like heartbeat / watch / relay-
// token take when an explicit user session is absent: they trust the
// peer-bound credential the controller itself minted at Register
// time, rather than the unauthenticated X-Tenant-Slug header.
//
// Returns (nil, nil) when no peer session bearer is present so
// callers can fall through to resolveTenant's existing behavior. A
// token whose embedded peer no longer matches the database state
// (deleted, re-keyed, or moved tenants) is treated as absent — the
// controller refuses to trust a stale credential.
func (h *HTTPServer) usePeerSessionTenant(r *http.Request) (*repo.Tenant, *auth.PeerSessionClaims) {
	claims := h.peerSessionFromRequest(r)
	if claims == nil {
		return nil, nil
	}
	// Peer-session claims already carry tenant_id. The peer row is
	// re-checked inside that tenant; tenants.GetByID below stays on
	// the pool (tenants is not RLS-scoped).
	var peer *repo.Peer
	err := db.WithTenant(r.Context(), h.pool, claims.TenantID, func(q db.Querier) error {
		p, gerr := repo.NewPeers(q).GetByID(r.Context(), claims.PeerID)
		if errors.Is(gerr, repo.ErrNotFound) {
			return nil
		}
		if gerr != nil {
			return gerr
		}
		peer = p
		return nil
	})
	if err != nil || peer == nil {
		return nil, nil
	}
	if peer.TenantID != claims.TenantID {
		return nil, nil
	}
	if claims.WGPublicKey != "" && peer.WireGuardPublicKey != claims.WGPublicKey {
		return nil, nil
	}
	tenant, err := h.tenants.GetByID(r.Context(), claims.TenantID)
	if err != nil || tenant == nil {
		return nil, nil
	}
	return tenant, claims
}

// resolveTenant uses the JWT claims when present (production path) and
// otherwise falls back to the X-Tenant-Slug header (dev path).
// API-token authentication pins the tenant to the token's own
// tenant_id — the caller can't cross-tenant by setting a header.
func (h *HTTPServer) resolveTenant(r *http.Request, authn *authnContext) (*repo.Tenant, error) {
	if authn != nil && authn.apiToken != nil {
		return h.tenants.GetByID(r.Context(), authn.apiToken.TenantID)
	}
	if authn != nil && authn.claims != nil {
		return h.tenants.GetByID(r.Context(), authn.claims.TenantID)
	}
	slug := r.Header.Get("X-Tenant-Slug")
	if slug == "" {
		slug = "default"
	}
	// Default tenant CIDR lives in repo.DefaultTenantCIDR (100.127.0.0/24,
	// chosen to dodge Tailscale/Headscale CGNAT collisions — see PR #229).
	return h.tenants.GetOrCreate(r.Context(), slug, "Default Tenant", repo.DefaultTenantCIDR)
}

// apiMeJSON is the wire shape for /api/v1/me.
type apiMeJSON struct {
	Authenticated bool   `json:"authenticated"`
	UserID        string `json:"userId,omitempty"`
	Email         string `json:"email,omitempty"`
	DisplayName   string `json:"displayName,omitempty"`
	OIDCProvider  string `json:"oidcProvider,omitempty"`
	IsAdmin       bool   `json:"isAdmin,omitempty"`
	TenantID      string `json:"tenantId"`
	TenantSlug    string `json:"tenantSlug"`
	// IssuedAt is the iat claim from the session JWT — when the
	// session was originally minted. The Web settings page renders
	// "Signed in N hours ago" from this; pairs with ExpiresAt to
	// communicate session lifetime without needing a separate
	// endpoint.
	IssuedAt  *time.Time `json:"issuedAt,omitempty"`
	ExpiresAt *time.Time `json:"expiresAt,omitempty"`
}

func (h *HTTPServer) apiMe(w http.ResponseWriter, r *http.Request, authn *authnContext, tenant *repo.Tenant) {
	out := apiMeJSON{
		Authenticated: authn != nil && authn.claims != nil,
		TenantID:      tenant.ID.String(),
		TenantSlug:    tenant.Slug,
	}
	if !out.Authenticated {
		writeJSON(w, http.StatusOK, out)
		return
	}
	var user *repo.User
	err := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
		u, gerr := repo.NewUsers(q).GetByID(r.Context(), authn.claims.UserID)
		if errors.Is(gerr, repo.ErrNotFound) {
			return nil
		}
		if gerr != nil {
			return gerr
		}
		user = u
		return nil
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if user != nil {
		out.UserID = user.ID.String()
		out.Email = user.Email
		out.DisplayName = user.DisplayName
		out.OIDCProvider = user.OIDCProvider
		out.IsAdmin = user.IsAdmin
	}
	exp := time.Unix(authn.claims.ExpiresAt, 0)
	out.ExpiresAt = &exp
	if authn.claims.IssuedAt > 0 {
		iat := time.Unix(authn.claims.IssuedAt, 0)
		out.IssuedAt = &iat
	}
	writeJSON(w, http.StatusOK, out)
}

// apiPeerJSON is the wire shape for the peers endpoint.
type apiPeerJSON struct {
	ID          string  `json:"id"`
	TenantID    string  `json:"tenantId"`
	Hostname    string  `json:"hostname"`
	PeerDNSName *string `json:"peerDnsName,omitempty"`
	IP          string  `json:"ip"`
	// IP6 is the peer's deterministic overlay IPv6 (NAT64 Phase A ULA).
	// Omitempty: legacy peers registered before migration 00018 (or that
	// have not re-registered since) carry "" and are elided rather than
	// surfaced as an empty v6 address.
	IP6                string     `json:"ip6,omitempty"`
	Tags               []string   `json:"tags"`
	OS                 string     `json:"os"`
	ClientVersion      string     `json:"clientVersion"`
	Status             string     `json:"status"`
	WireGuardPublicKey string     `json:"wireguardPublicKey,omitempty"`
	Endpoints          []string   `json:"endpoints"`
	WGEndpoint         *string    `json:"wgEndpoint,omitempty"`
	RxBytes            int64      `json:"rxBytes"`
	TxBytes            int64      `json:"txBytes"`
	CreatedAt          time.Time  `json:"createdAt"`
	LastSeenAt         *time.Time `json:"lastSeenAt,omitempty"`
	LastHandshakeAt    *time.Time `json:"lastHandshakeAt,omitempty"`
	// Owner is populated only by read paths that LEFT JOIN users
	// (list + get). Empty when peer.user_id is NULL — legacy peers
	// registered before owner attribution was wired (dev-fallback or
	// pre-auth keys minted without a session) carry no owner.
	OwnerEmail       string `json:"ownerEmail,omitempty"`
	OwnerDisplayName string `json:"ownerDisplayName,omitempty"`
	// ApprovalStatus is one of pending / approved / rejected (issue
	// #133). The Web UI separates pending rows into their own section
	// at the top of the peers page so admins can act on them.
	// approvedAt + approvedBy are present when an admin acted on the
	// row; pre-#133 peers carry approvedAt=createdAt and approvedBy=nil.
	ApprovalStatus  string     `json:"approvalStatus"`
	ApprovedAt      *time.Time `json:"approvedAt,omitempty"`
	ApprovedByEmail string     `json:"approvedByEmail,omitempty"`
	// Subnet router (issue #136) + exit-node (issue #137).
	// AdvertisedRoutes is what the peer asked for; ApprovedRoutes
	// is the admin-signed subset that the ACL compiler actually
	// pushes. ExitNodeCapable mirrors --advertise-exit-node;
	// ExitNodeApproved mirrors the admin's separate sign-off.
	// UsingExitNodePeerID points at the peer this row is routing
	// default traffic through (empty when no exit node in use).
	AdvertisedRoutes    []string `json:"advertisedRoutes"`
	ApprovedRoutes      []string `json:"approvedRoutes"`
	ExitNodeCapable     bool     `json:"exitNodeCapable"`
	ExitNodeApproved    bool     `json:"exitNodeApproved"`
	NAT64EgressCapable  bool     `json:"nat64EgressCapable"`
	NAT64EgressApproved bool     `json:"nat64EgressApproved"`
	// NAT64EgressHealthStatus / Reason expose the egress translator's
	// health (NAT64 Phase C3): "healthy"/"unhealthy"/"unknown" (nil
	// normalized to "unknown" at the JSON edge), with the admin-facing
	// reason when unhealthy. Mirrors relay last_health_status/error.
	NAT64EgressHealthStatus *string `json:"nat64EgressHealthStatus,omitempty"`
	NAT64EgressHealthReason *string `json:"nat64EgressHealthReason,omitempty"`
	UsingExitNodePeerID     string  `json:"usingExitNodePeerId,omitempty"`
	// ConnectionPath is "direct" / "relay" / "unknown" (issue #138).
	// Reported by the peer on heartbeat; nil on the wire when the
	// peer hasn't reported yet. The Web UI normalizes nil → "unknown"
	// and shows ⚡ direct / 🔄 relay icons in the status column.
	ConnectionPath      *string    `json:"connectionPath,omitempty"`
	ConnectionPathAt    *time.Time `json:"connectionPathAt,omitempty"`
	ConnectionLatencyMs *int32     `json:"connectionLatencyMs,omitempty"`
	// ScreenSharing is true while the peer reports that it shares its
	// desktop with the mesh. The viewer connects device to device;
	// this only tells the UI that there is a screen to open.
	ScreenSharing bool `json:"screenSharing,omitempty"`
	// UpgradeAvailable is true iff the peer's ClientVersion is
	// strictly behind the release-feed's latest tag. Omitempty
	// elides the false case so a disabled feed produces the same
	// JSON shape as "already up-to-date". On the wire, `false` and
	// "not present" are indistinguishable — frontends MUST treat
	// the absent case as false, never rely on the distinction.
	UpgradeAvailable bool `json:"upgradeAvailable,omitempty"`
}

// emptyIfNil normalizes a nil []string to an empty slice so the
// JSON encoder emits "[]" rather than "null" for the routes
// arrays (issue #136/#137). Empty array is the v1 normal —
// peers without --advertise-routes carry empty slices.
func emptyIfNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func peerToJSON(p *repo.Peer) apiPeerJSON {
	endpoints := p.Endpoints
	if endpoints == nil {
		endpoints = []string{}
	}
	tags := p.Tags
	if tags == nil {
		tags = []string{}
	}
	return apiPeerJSON{
		ID:                  p.ID.String(),
		TenantID:            p.TenantID.String(),
		Hostname:            p.Hostname,
		PeerDNSName:         p.PeerDNSName,
		IP:                  p.IP,
		IP6:                 p.IP6,
		Tags:                tags,
		OS:                  p.OS,
		ClientVersion:       p.ClientVersion,
		Status:              p.Status,
		WireGuardPublicKey:  p.WireGuardPublicKey,
		Endpoints:           endpoints,
		WGEndpoint:          p.WGEndpoint,
		RxBytes:             p.RxBytes,
		TxBytes:             p.TxBytes,
		CreatedAt:           p.CreatedAt,
		LastSeenAt:          p.LastSeenAt,
		LastHandshakeAt:     p.LastHandshakeAt,
		OwnerEmail:          p.OwnerEmail,
		OwnerDisplayName:    p.OwnerDisplayName,
		ApprovalStatus:      p.ApprovalStatus,
		ApprovedAt:          p.ApprovedAt,
		AdvertisedRoutes:    emptyIfNil(p.AdvertisedRoutes),
		ApprovedRoutes:      emptyIfNil(p.ApprovedRoutes),
		ExitNodeCapable:     p.ExitNodeCapable,
		ExitNodeApproved:    p.ExitNodeApproved,
		NAT64EgressCapable:  p.NAT64EgressCapable,
		NAT64EgressApproved: p.NAT64EgressApproved,
		NAT64EgressHealthStatus: func() *string {
			if p.NAT64EgressHealthStatus == nil || *p.NAT64EgressHealthStatus == "" {
				s := "unknown"
				return &s
			}
			return p.NAT64EgressHealthStatus
		}(),
		NAT64EgressHealthReason: p.NAT64EgressHealthReason,
		UsingExitNodePeerID: func() string {
			if p.UsingExitNodePeerID == nil {
				return ""
			}
			return p.UsingExitNodePeerID.String()
		}(),
		ConnectionPath:      p.ConnectionPath,
		ConnectionPathAt:    p.ConnectionPathAt,
		ConnectionLatencyMs: p.ConnectionLatencyMs,
		ScreenSharing:       p.ScreenSharing,
		// ApprovedByEmail intentionally left empty here — the
		// admin's email lives on users, and we don't LEFT JOIN
		// twice in the peer queries. The pending-list UI doesn't
		// need it (no admin has acted yet by definition); the
		// approved-peer UI shows the originally-approving admin
		// only if a future query joins users a second time.
	}
}

// augmentUpgradeAvailable fills in UpgradeAvailable on each row.
// Pulled out as a pure function so api_test.go can cover the
// per-peer flagging matrix without standing up a real DB harness.
// Empty latest disables the flag entirely (disabled / stale feed).
func augmentUpgradeAvailable(peers []apiPeerJSON, latest string) {
	if latest == "" {
		return
	}
	for i := range peers {
		peers[i].UpgradeAvailable = upgradeAvailable(peers[i].ClientVersion, latest)
	}
}

func (h *HTTPServer) apiPeers(w http.ResponseWriter, r *http.Request, tenant *repo.Tenant) {
	var peers []*repo.Peer
	if err := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
		ps, err := repo.NewPeers(q).ListByTenant(r.Context(), tenant.ID)
		if err != nil {
			return err
		}
		peers = ps
		return nil
	}); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	latest, _ := h.releaseFeed.Latest() // ("", false) on nil / disabled / stale
	out := make([]apiPeerJSON, 0, len(peers))
	for _, p := range peers {
		out = append(out, peerToJSON(p))
	}
	augmentUpgradeAvailable(out, latest)
	// ?q= &status= &limit= &offset= filter and page the list; without
	// them it is everything, as before. total counts what matched.
	out, total := parsePeersPage(r.URL.Query()).apply(out)
	writeJSON(w, http.StatusOK, map[string]any{
		"peers":               out,
		"total":               total,
		"latestClientVersion": latest, // "" when disabled / stale
	})
}

// apiPeer returns a single peer by id, scoped to the request tenant.
// A peer whose tenant does not match is reported as 404 so callers
// cannot probe peer existence across tenants.
func (h *HTTPServer) apiPeer(w http.ResponseWriter, r *http.Request, tenant *repo.Tenant, idStr string) {
	id, err := uuid.Parse(idStr)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	var p *repo.Peer
	var notFound bool
	if txErr := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
		got, ok, gerr := getPeerInTenant(r.Context(), q, tenant.ID, id)
		if gerr != nil {
			return gerr
		}
		if !ok {
			notFound = true
			return nil
		}
		p = got
		return nil
	}); txErr != nil {
		writeError(w, http.StatusInternalServerError, txErr)
		return
	}
	if notFound {
		http.NotFound(w, r)
		return
	}
	writeJSON(w, http.StatusOK, peerToJSON(p))
}

// apiPeerPatchReq is the request shape for PATCH /api/v1/peers/{id}.
// Each field is a pointer so the handler can distinguish "field
// absent" (preserve) from "field set to its zero value" (e.g. empty
// tag list = clear all tags).
type apiPeerPatchReq struct {
	Hostname *string `json:"hostname,omitempty"`
	// DNSName lets an admin rename the MagicDNS label. nil = absent
	// (preserve current value). Non-nil pointer with empty string =
	// explicit clear (peer becomes unresolvable until the next
	// register re-runs the auto-slug). Non-nil with a value goes
	// through strict slug validation + collision check.
	DNSName *string   `json:"dnsName,omitempty"`
	Status  *string   `json:"status,omitempty"`
	Tags    *[]string `json:"tags,omitempty"`
}

// apiPeerPatch implements PATCH /api/v1/peers/{id}. Any subset of
// hostname / status / tags can be updated in one call; the audit
// row records before/after only for the fields that actually
// changed. Tenant scoping is identical to apiPeer — a peer in a
// different tenant returns 404.
func (h *HTTPServer) apiPeerPatch(w http.ResponseWriter, r *http.Request, authn *authnContext, tenant *repo.Tenant, idStr string) {
	if !h.requireAdmin(w, r, authn, tenant, "peer.update") {
		return
	}
	id, err := uuid.Parse(idStr)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	var req apiPeerPatchReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("decode body: %w", err))
		return
	}

	// Validate before any write so we never half-apply.
	var newHostname string
	if req.Hostname != nil {
		newHostname = strings.TrimSpace(*req.Hostname)
		if newHostname == "" {
			writeError(w, http.StatusBadRequest, errors.New("hostname must be non-empty"))
			return
		}
		if len(newHostname) > 253 {
			writeError(w, http.StatusBadRequest, errors.New("hostname exceeds 253 chars"))
			return
		}
	}
	if req.Status != nil {
		switch *req.Status {
		case "online", "offline", "disabled":
		default:
			writeError(w, http.StatusBadRequest, fmt.Errorf("status must be online | offline | disabled, got %q", *req.Status))
			return
		}
	}
	// dnsName: nil = absent (preserve), pointer-to-empty = clear,
	// pointer-to-value = must be a clean slug + not already taken
	// by another peer in the tenant. Strict-validate rather than
	// auto-slugify so an admin who types "Mac Mini" gets a clear
	// 400 instead of silently being given "mac-mini".
	var (
		setDNSName bool
		newDNSPtr  *string
		dnsTrimmed string
	)
	if req.DNSName != nil {
		setDNSName = true
		dnsTrimmed = strings.TrimSpace(*req.DNSName)
		if dnsTrimmed != "" {
			if dnsTrimmed != handlers.SlugifyHostname(dnsTrimmed) {
				writeError(w, http.StatusBadRequest, errors.New("dnsName must be lowercase, [a-z0-9-], no leading/trailing dash"))
				return
			}
			if len(dnsTrimmed) > 63 {
				writeError(w, http.StatusBadRequest, errors.New("dnsName exceeds 63 chars"))
				return
			}
			newDNSPtr = &dnsTrimmed
		}
		// dnsTrimmed == "" => newDNSPtr stays nil; that's the explicit-
		// clear path. The partial unique index treats NULL rows as
		// absent so the column can collide-free transition through
		// NULL to a new value.
	}

	var (
		current   *repo.Peer
		updated   *repo.Peer
		notFound  bool
		conflict  bool
		tagDenied string
		diff      = map[string]any{}
		auditEv   *repo.AuditEvent
		auditOK   bool
	)
	// Tag writes + the audit row share the tenant tx with hostname /
	// dnsName unless status is also changing. SetPeerStatus lives on
	// the coordinator (its own pool connection) and updates the same
	// peer row — calling it while this tx holds the row lock deadlocks.
	// Status therefore runs between two tenant txs; tags stay after it
	// so the status event still carries the pre-tag row, matching the
	// previous autocommit order.
	applyTags := func(q db.Querier) error {
		if req.Tags == nil || current == nil {
			return nil
		}
		if authn != nil && authn.claims != nil {
			rej, terr := h.checkTagAssignPermission(r.Context(), q, tenant.ID, authn.claims.UserID, current.Tags, *req.Tags)
			if terr != nil {
				return fmt.Errorf("tag rbac: %w", terr)
			}
			if rej != "" {
				tagDenied = rej
				return nil
			}
		}
		newTags, terr := repo.NewPeers(q).SetTags(r.Context(), id, *req.Tags)
		if terr != nil {
			return fmt.Errorf("set tags: %w", terr)
		}
		if !stringSlicesEqual(current.Tags, newTags) {
			diff["tags"] = map[string][]string{"from": current.Tags, "to": newTags}
		}
		return nil
	}
	finish := func(q db.Querier) error {
		if err := applyTags(q); err != nil || tagDenied != "" {
			return err
		}
		got, err := repo.NewPeers(q).GetByID(r.Context(), id)
		if err != nil {
			return err
		}
		updated = got
		if len(diff) > 0 {
			auditEv, auditOK = writePeerAuditTx(r.Context(), q, authn, tenant.ID, id, "peer.update", diff)
		}
		return nil
	}

	txErr := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
		peers := repo.NewPeers(q)
		cur, ok, err := getPeerInTenant(r.Context(), q, tenant.ID, id)
		if err != nil {
			return err
		}
		if !ok {
			notFound = true
			return nil
		}
		current = cur
		if setDNSName && dnsTrimmed != "" {
			taken, terr := peers.IsDNSNameTaken(r.Context(), tenant.ID, dnsTrimmed)
			if terr != nil {
				return fmt.Errorf("check dnsName: %w", terr)
			}
			// Skip the conflict when the row already holds this exact
			// name — re-PATCHing to the same value should be idempotent,
			// not a 409.
			if taken && (cur.PeerDNSName == nil || *cur.PeerDNSName != dnsTrimmed) {
				conflict = true
				return nil
			}
		}
		if req.Hostname != nil && newHostname != cur.Hostname {
			if _, err := peers.UpdateHostname(r.Context(), id, newHostname); err != nil {
				return fmt.Errorf("update hostname: %w", err)
			}
			diff["hostname"] = map[string]string{"from": cur.Hostname, "to": newHostname}
		}
		if setDNSName {
			curStr := ""
			if cur.PeerDNSName != nil {
				curStr = *cur.PeerDNSName
			}
			newStr := ""
			if newDNSPtr != nil {
				newStr = *newDNSPtr
			}
			if curStr != newStr {
				if _, err := peers.UpdateDNSName(r.Context(), id, newDNSPtr); err != nil {
					return fmt.Errorf("update dnsName: %w", err)
				}
				diff["peer_dns_name"] = map[string]string{"from": curStr, "to": newStr}
			}
		}
		if req.Status != nil && *req.Status != cur.Status {
			return nil // status + tags + audit after this tx commits
		}
		return finish(q)
	})
	if txErr != nil {
		writeError(w, http.StatusInternalServerError, txErr)
		return
	}
	if notFound {
		http.NotFound(w, r)
		return
	}
	if conflict {
		writeError(w, http.StatusConflict, fmt.Errorf("dnsName %q is already used by another peer in this tenant", dnsTrimmed))
		return
	}
	if tagDenied != "" {
		writeError(w, http.StatusForbidden, fmt.Errorf("not allowed to assign or remove tag %q (tagOwners)", tagDenied))
		return
	}

	statusChanged := req.Status != nil && current != nil && *req.Status != current.Status
	if statusChanged {
		// Coordinator write is not on this package's querier (see
		// handlers.CoordinatorHandler). It runs after the tenant tx
		// releases the peer row.
		if _, _, err := h.coord.SetPeerStatus(handlers.WithKnownTenantID(r.Context(), tenant.ID), id, *req.Status); err != nil {
			writeError(w, http.StatusInternalServerError, fmt.Errorf("set status: %w", err))
			return
		}
		diff["status"] = map[string]string{"from": current.Status, "to": *req.Status}
		txErr = db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
			return finish(q)
		})
		if txErr != nil {
			writeError(w, http.StatusInternalServerError, txErr)
			return
		}
		if tagDenied != "" {
			writeError(w, http.StatusForbidden, fmt.Errorf("not allowed to assign or remove tag %q (tagOwners)", tagDenied))
			return
		}
	}
	h.emitAuditHook(r.Context(), auditEv, auditOK)

	// Publish a WatchPeers event for non-status field changes
	// (hostname / dnsName / tags) so subscribers refresh their view
	// without waiting for the next heartbeat-driven register cycle.
	// Status transitions are skipped here because SetPeerStatus above
	// already published the appropriate event (PeerRemoved /
	// PeerAdded / PeerUpdated) with the post-update state — a second
	// PeerUpdated here would double-emit and, for the disabled
	// transition, would even mislead subscribers into re-adding a
	// peer the PeerRemoved just told them to drop.
	if len(diff) > 0 && !statusChanged {
		h.coord.PublishPeerUpdatedIfVisible(r.Context(), tenant.ID, updated)
	}
	// Public services ingress: attaching or removing tag:ingress changes
	// who the ingress peer is, so every peer re-pulls its AllowedIPs.
	if slices.Contains(current.Tags, policy.IngressTag) != slices.Contains(updated.Tags, policy.IngressTag) &&
		!h.bumpIngressPolicy(r.Context(), w, tenant.ID) {
		return
	}

	writeJSON(w, http.StatusOK, peerToJSON(updated))
}

// checkTagAssignPermission enforces the policy.tagOwners contract
// (issue #139). Computes the (added, removed) tag delta between
// `current` and `next` and asks the tenant policy whether
// `userID`'s email may modify each. Returns the offending tag name
// when one is denied (caller turns it into a 403); empty string ⇒
// proceed. Internal errors (DB / users repo) are propagated as the
// err return.
//
// No policy authored, or policy has no tagOwners block ⇒ everything
// is allowed (preserves pre-#139 behavior). A tag named in tagOwners
// is restricted; one absent from tagOwners is unrestricted.
func (h *HTTPServer) checkTagAssignPermission(
	ctx context.Context,
	q db.Querier,
	tenantID uuid.UUID,
	userID uuid.UUID,
	current []string,
	next []string,
) (string, error) {
	policyDoc, err := h.loadPolicyForTagRBAC(ctx, q, tenantID)
	if err != nil {
		return "", err
	}
	if policyDoc == nil || len(policyDoc.TagOwners) == 0 {
		return "", nil
	}
	user, err := repo.NewUsers(q).GetByID(ctx, userID)
	if err != nil {
		// User row missing is treated as "permission denied" rather
		// than allow-all — the JWT should never outlive the user.
		return "", fmt.Errorf("lookup user: %w", err)
	}
	curSet := stringSet(current)
	nextSet := stringSet(next)
	// Added tags = nextSet \ curSet; removed = curSet \ nextSet.
	// Both directions need permission — admin can't remove a tag
	// they couldn't have added. Tag names are stored on the peer
	// without the "tag:" prefix (peer.tags is a bare list) but
	// the policy keys carry the prefix because that's how rules
	// reference them ("tag:dev"). Normalize before the lookup.
	for t := range diffSet(nextSet, curSet) {
		if !policyDoc.CanAssignTag(prefixTag(t), user.Email) {
			return t, nil
		}
	}
	for t := range diffSet(curSet, nextSet) {
		if !policyDoc.CanAssignTag(prefixTag(t), user.Email) {
			return t, nil
		}
	}
	return "", nil
}

// prefixTag normalizes a bare peer-tag value into the canonical
// "tag:<value>" form policy keys use. Existing "tag:" prefixes are
// preserved so the helper is idempotent.
func prefixTag(t string) string {
	if strings.HasPrefix(t, "tag:") {
		return t
	}
	return "tag:" + t
}

// loadPolicyForTagRBAC is the same code path the data-plane enforcer
// uses to fetch + parse the current policy, but here we only need
// the parsed shape (no revision tracking). Errors degrade to nil so
// a borked policy row doesn't block tag PATCHes entirely; the data
// plane already logs the parse failure.
func (h *HTTPServer) loadPolicyForTagRBAC(ctx context.Context, q db.Querier, tenantID uuid.UUID) (*policy.Policy, error) {
	rec, err := repo.NewPolicies(q).Get(ctx, tenantID)
	if errors.Is(err, repo.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	parsed, perr := policy.Parse("policy.hcl", rec.HCLSource)
	if perr != nil {
		return nil, nil
	}
	return parsed, nil
}

func stringSet(s []string) map[string]struct{} {
	out := make(map[string]struct{}, len(s))
	for _, v := range s {
		out[v] = struct{}{}
	}
	return out
}

func diffSet(a, b map[string]struct{}) map[string]struct{} {
	out := make(map[string]struct{})
	for k := range a {
		if _, in := b[k]; !in {
			out[k] = struct{}{}
		}
	}
	return out
}

// apiPeerDelete implements DELETE /api/v1/peers/{id}. peer_tags rows
// cascade via FK; the audit row captures the deleted peer's
// identifying attributes so the timeline still shows what was
// removed after the row is gone.
//
// Missing peer / cross-tenant / bad uuid all collapse to 404 with
// the same response shape. This is deliberately *not* idempotent
// (a re-delete will 404, not 204): treating "already gone" as
// success would let an outside caller distinguish "exists in
// another tenant" from "doesn't exist anywhere" and probe
// existence across tenants.
// apiPeerApprove implements POST /api/v1/peers/{id}/approve (issue #133).
//
// Admin-only. Idempotent: re-approving an already-approved peer
// returns the same shape with `changed:false`. Rejecting an already-
// rejected peer is handled by apiPeerReject below — flipping rejected
// → approved is intentionally not supported here (the audit trail
// gets confusing if we let an admin un-reject through this endpoint;
// the workaround is to delete + re-register).
func (h *HTTPServer) apiPeerApprove(w http.ResponseWriter, r *http.Request, authn *authnContext, tenant *repo.Tenant, idStr string) {
	if !h.requireAdmin(w, r, authn, tenant, "peer.approve") {
		return
	}
	id, err := uuid.Parse(idStr)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	var current *repo.Peer
	var notFound, affectsIngress bool
	if txErr := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
		got, ok, gerr := getPeerInTenant(r.Context(), q, tenant.ID, id)
		if gerr != nil {
			return gerr
		}
		if !ok {
			notFound = true
			return nil
		}
		current = got
		affects, aerr := peerAffectsIngress(r.Context(), q, got)
		affectsIngress = affects
		return aerr
	}); txErr != nil {
		writeError(w, http.StatusInternalServerError, txErr)
		return
	}
	if notFound {
		http.NotFound(w, r)
		return
	}
	// Pre-condition: can only approve from 'pending'. Approve()
	// returns rows=0 for already-approved (success, no event); but a
	// 'rejected' row should refuse explicitly so the admin sees a
	// clean 409 instead of silent no-op.
	if current.ApprovalStatus == "rejected" {
		writeError(w, http.StatusConflict, errors.New("peer is rejected; delete + re-register instead of un-rejecting"))
		return
	}
	// ApprovePeer writes peers on the coordinator's pool repo — not
	// moved here (that file isn't in this slice). The audit row is
	// still tenant-scoped.
	updated, changed, err := h.coord.ApprovePeer(handlers.WithKnownTenantID(r.Context(), tenant.ID), id, adminUserIDFromAuth(authn))
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Errorf("approve peer: %w", err))
		return
	}
	if changed {
		var auditEv *repo.AuditEvent
		var auditOK bool
		if txErr := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
			auditEv, auditOK = writePeerAuditTx(r.Context(), q, authn, tenant.ID, id, "peer.approve", map[string]any{
				"hostname":        updated.Hostname,
				"approval_status": map[string]any{"from": "pending", "to": "approved"},
			})
			return nil
		}); txErr != nil {
			slog.Warn("peer.approve audit tx failed", "peer_id", id, "err", txErr)
		} else {
			h.emitAuditHook(r.Context(), auditEv, auditOK)
		}
		// Public services ingress: the peer's services or its ingress
		// role just changed state; peers must re-register.
		if affectsIngress && !h.bumpIngressPolicy(r.Context(), w, tenant.ID) {
			return
		}
	}
	writeJSON(w, http.StatusOK, peerToJSON(updated))
}

// apiPeerReject implements POST /api/v1/peers/{id}/reject (issue #133).
//
// Admin-only. Sibling of apiPeerApprove: same shape, opposite
// outcome. Rejected peers are NOT deleted — the row is retained so
// the audit timeline has somewhere to land. Admin can follow up with
// DELETE /api/v1/peers/{id} to free the pubkey for re-registration.
func (h *HTTPServer) apiPeerReject(w http.ResponseWriter, r *http.Request, authn *authnContext, tenant *repo.Tenant, idStr string) {
	if !h.requireAdmin(w, r, authn, tenant, "peer.reject") {
		return
	}
	id, err := uuid.Parse(idStr)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	var current *repo.Peer
	var notFound, affectsIngress bool
	if txErr := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
		got, ok, gerr := getPeerInTenant(r.Context(), q, tenant.ID, id)
		if gerr != nil {
			return gerr
		}
		if !ok {
			notFound = true
			return nil
		}
		current = got
		affects, aerr := peerAffectsIngress(r.Context(), q, got)
		affectsIngress = affects
		return aerr
	}); txErr != nil {
		writeError(w, http.StatusInternalServerError, txErr)
		return
	}
	if notFound {
		http.NotFound(w, r)
		return
	}
	if current.ApprovalStatus == "approved" {
		writeError(w, http.StatusConflict, errors.New("peer is already approved; use DELETE to remove it"))
		return
	}
	// RejectPeer writes peers on the coordinator's pool repo.
	updated, changed, err := h.coord.RejectPeer(handlers.WithKnownTenantID(r.Context(), tenant.ID), id, adminUserIDFromAuth(authn))
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Errorf("reject peer: %w", err))
		return
	}
	if changed {
		var auditEv *repo.AuditEvent
		var auditOK bool
		if txErr := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
			auditEv, auditOK = writePeerAuditTx(r.Context(), q, authn, tenant.ID, id, "peer.reject", map[string]any{
				"hostname":        updated.Hostname,
				"approval_status": map[string]any{"from": "pending", "to": "rejected"},
			})
			return nil
		}); txErr != nil {
			slog.Warn("peer.reject audit tx failed", "peer_id", id, "err", txErr)
		} else {
			h.emitAuditHook(r.Context(), auditEv, auditOK)
		}
		// Public services ingress: the peer's services or its ingress
		// role just changed state; peers must re-register.
		if affectsIngress && !h.bumpIngressPolicy(r.Context(), w, tenant.ID) {
			return
		}
	}
	writeJSON(w, http.StatusOK, peerToJSON(updated))
}

// adminUserIDFromAuth extracts the JWT user ID for the admin who is
// driving an approve / reject action. requireAdmin allows the
// dev-fallback path (no JWT) to pass through with a warn log; in
// that case we return nil so the repo layer writes
// approved_by_user_id = NULL rather than synthesizing a zero UUID
// that the users(id) FK would reject.
func adminUserIDFromAuth(authn *authnContext) *uuid.UUID {
	if authn == nil || authn.claims == nil {
		return nil
	}
	uid := authn.claims.UserID
	return &uid
}

// apiPeerSetApprovedRoutesReq is the request shape for the
// admin-approve subnet routes handler (issue #136).
type apiPeerSetApprovedRoutesReq struct {
	Routes []string `json:"routes"`
}

// apiPeerSetApprovedRoutes implements POST /api/v1/peers/{id}/routes
// (issue #136). Admin replaces the peer's approved_routes list with
// the explicit subset they sign off on. The list MUST be a subset
// of the peer's advertised_routes — admin can't conjure CIDRs the
// peer didn't ask to expose. Empty list ⇒ revoke all.
//
// CIDR validation is light here: just netip.ParsePrefix sanity. The
// admin is trusted to pick non-overlapping ranges; conflict
// detection between peers is a v2 follow-up.
func (h *HTTPServer) apiPeerSetApprovedRoutes(w http.ResponseWriter, r *http.Request, authn *authnContext, tenant *repo.Tenant, idStr string) {
	if !h.requireAdmin(w, r, authn, tenant, "peer.routes.approve") {
		return
	}
	id, err := uuid.Parse(idStr)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	var req apiPeerSetApprovedRoutesReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("decode body: %w", err))
		return
	}
	for _, cidr := range req.Routes {
		if _, perr := netip.ParsePrefix(cidr); perr != nil {
			writeError(w, http.StatusBadRequest, fmt.Errorf("invalid CIDR %q: %w", cidr, perr))
			return
		}
	}
	var (
		updated  *repo.Peer
		notFound bool
		badCIDR  string
		auditEv  *repo.AuditEvent
		auditOK  bool
	)
	if txErr := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
		peers := repo.NewPeers(q)
		current, ok, gerr := getPeerInTenant(r.Context(), q, tenant.ID, id)
		if gerr != nil {
			return gerr
		}
		if !ok {
			notFound = true
			return nil
		}
		advertised := make(map[string]struct{}, len(current.AdvertisedRoutes))
		for _, c := range current.AdvertisedRoutes {
			advertised[c] = struct{}{}
		}
		for _, cidr := range req.Routes {
			if _, ok := advertised[cidr]; !ok {
				badCIDR = cidr
				return nil
			}
		}
		if err := peers.SetApprovedRoutes(r.Context(), id, req.Routes); err != nil {
			return fmt.Errorf("set approved_routes: %w", err)
		}
		// Audit in this tx, before BumpPolicyRevision (coordinator,
		// outside). A later bump 500 leaves exactly one audit row.
		auditEv, auditOK = writePeerAuditTx(r.Context(), q, authn, tenant.ID, id, "peer.routes.approve", map[string]any{
			"hostname": current.Hostname,
			"approved_routes": map[string]any{
				"from": current.ApprovedRoutes,
				"to":   req.Routes,
			},
		})
		got, err := peers.GetByID(r.Context(), id)
		if err != nil {
			return err
		}
		updated = got
		return nil
	}); txErr != nil {
		writeError(w, http.StatusInternalServerError, txErr)
		return
	}
	if notFound {
		http.NotFound(w, r)
		return
	}
	if badCIDR != "" {
		writeError(w, http.StatusBadRequest, fmt.Errorf("route %q is not advertised by peer", badCIDR))
		return
	}
	h.emitAuditHook(r.Context(), auditEv, auditOK)
	// #170: bump policy_revision + publish PolicyChanged so peers
	// re-pull allowed_ips without a manual reconnect. Stays on the
	// coordinator's pool repo; the route write above has committed.
	if _, err := h.coord.BumpPolicyRevision(r.Context(), tenant.ID); err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Errorf("bump policy revision: %w", err))
		return
	}
	writeJSON(w, http.StatusOK, peerToJSON(updated))
}

// apiPeerSetExitNodeApprovedReq is the request shape for
// approving/revoking exit-node role (issue #137).
type apiPeerSetExitNodeApprovedReq struct {
	Approved bool `json:"approved"`
}

// apiPeerSetExitNodeApproved implements POST /api/v1/peers/{id}/exit-node
// (issue #137). Admin flips the peer's exit_node_approved bit.
// Setting true requires the peer to also be exit_node_capable —
// approving an exit node that doesn't claim to support the role
// would be misleading.
func (h *HTTPServer) apiPeerSetExitNodeApproved(w http.ResponseWriter, r *http.Request, authn *authnContext, tenant *repo.Tenant, idStr string) {
	if !h.requireAdmin(w, r, authn, tenant, "peer.exit-node.approve") {
		return
	}
	id, err := uuid.Parse(idStr)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	var req apiPeerSetExitNodeApprovedReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("decode body: %w", err))
		return
	}
	var (
		updated  *repo.Peer
		notFound bool
		badCap   bool
		auditEv  *repo.AuditEvent
		auditOK  bool
	)
	if txErr := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
		peers := repo.NewPeers(q)
		current, ok, gerr := getPeerInTenant(r.Context(), q, tenant.ID, id)
		if gerr != nil {
			return gerr
		}
		if !ok {
			notFound = true
			return nil
		}
		if req.Approved && !current.ExitNodeCapable {
			badCap = true
			return nil
		}
		if err := peers.SetExitNodeApproved(r.Context(), id, req.Approved); err != nil {
			return fmt.Errorf("set exit_node_approved: %w", err)
		}
		// Audit before the coordinator bump (outside this tx).
		auditEv, auditOK = writePeerAuditTx(r.Context(), q, authn, tenant.ID, id, "peer.exit-node.approve", map[string]any{
			"hostname": current.Hostname,
			"exit_node_approved": map[string]any{
				"from": current.ExitNodeApproved,
				"to":   req.Approved,
			},
		})
		got, err := peers.GetByID(r.Context(), id)
		if err != nil {
			return err
		}
		updated = got
		return nil
	}); txErr != nil {
		writeError(w, http.StatusInternalServerError, txErr)
		return
	}
	if notFound {
		http.NotFound(w, r)
		return
	}
	if badCap {
		writeError(w, http.StatusBadRequest, errors.New("peer is not exit-node-capable; client must register with --advertise-exit-node first"))
		return
	}
	h.emitAuditHook(r.Context(), auditEv, auditOK)
	// #170: bump policy_revision + publish PolicyChanged so peers
	// re-pull allowed_ips without a manual reconnect.
	if _, err := h.coord.BumpPolicyRevision(r.Context(), tenant.ID); err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Errorf("bump policy revision: %w", err))
		return
	}
	writeJSON(w, http.StatusOK, peerToJSON(updated))
}

// apiPeerUseExitNodeReq is the request shape for selecting the exit node
// a peer routes its default traffic through (the consume side of issue
// #137). ExitNodePeerID is the target peer's UUID; "" (or null) clears
// the selection so the peer stops using an exit node.
type apiPeerUseExitNodeReq struct {
	ExitNodePeerID string `json:"exitNodePeerId"`
}

// apiPeerUseExitNode implements POST /api/v1/peers/{id}/use-exit-node.
// Admin selects which approved exit node this peer sends its default
// traffic (0.0.0.0/0 + ::/0) through. This is the missing consume side
// of exit nodes: advertise + approve already existed, but nothing wrote
// using_exit_node_peer_id, so allowedIPsFor never opened the default
// route (coordinator.go — the dst.ExitNodeApproved && src.Using==dst
// branch). Setting it here + bumping the policy revision makes the peer
// re-pull allowed_ips with the default route pointed at the exit node.
//
// Validation: the target must exist in the same tenant, be
// exit_node_approved, and not be the peer itself.
func (h *HTTPServer) apiPeerUseExitNode(w http.ResponseWriter, r *http.Request, authn *authnContext, tenant *repo.Tenant, idStr string) {
	if !h.requireAdmin(w, r, authn, tenant, "peer.exit-node.use") {
		return
	}
	id, err := uuid.Parse(idStr)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	var req apiPeerUseExitNodeReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("decode body: %w", err))
		return
	}
	rawTarget := strings.TrimSpace(req.ExitNodePeerID)
	var targetID uuid.UUID
	if rawTarget != "" {
		targetID, err = uuid.Parse(rawTarget)
		if err != nil {
			writeError(w, http.StatusBadRequest, fmt.Errorf("invalid exitNodePeerId: %w", err))
			return
		}
		if targetID == id {
			writeError(w, http.StatusBadRequest, errors.New("a peer cannot use itself as an exit node"))
			return
		}
	}

	var (
		updated   *repo.Peer
		notFound  bool
		badTarget string
		auditEv   *repo.AuditEvent
		auditOK   bool
	)
	if txErr := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
		peers := repo.NewPeers(q)
		current, ok, gerr := getPeerInTenant(r.Context(), q, tenant.ID, id)
		if gerr != nil {
			return gerr
		}
		if !ok {
			notFound = true
			return nil
		}
		var target *uuid.UUID
		if rawTarget != "" {
			exitPeer, gerr := peers.GetByID(r.Context(), targetID)
			if errors.Is(gerr, repo.ErrNotFound) || (gerr == nil && exitPeer.TenantID != tenant.ID) {
				// Cross-tenant / missing target collapses to the same 400 so
				// callers can't probe peer IDs in other tenants.
				badTarget = "exit node not found in this tenant"
				return nil
			}
			if gerr != nil {
				return gerr
			}
			if !exitPeer.ExitNodeApproved {
				badTarget = "target peer is not an approved exit node"
				return nil
			}
			target = &targetID
		}
		if err := peers.SetUsingExitNode(r.Context(), id, target); err != nil {
			return fmt.Errorf("set using_exit_node: %w", err)
		}
		from := ""
		if current.UsingExitNodePeerID != nil {
			from = current.UsingExitNodePeerID.String()
		}
		to := ""
		if target != nil {
			to = target.String()
		}
		// Audit before the coordinator bump (outside this tx).
		auditEv, auditOK = writePeerAuditTx(r.Context(), q, authn, tenant.ID, id, "peer.exit-node.use", map[string]any{
			"hostname": current.Hostname,
			"using_exit_node_peer_id": map[string]any{
				"from": from,
				"to":   to,
			},
		})
		got, err := peers.GetByID(r.Context(), id)
		if err != nil {
			return err
		}
		updated = got
		return nil
	}); txErr != nil {
		writeError(w, http.StatusInternalServerError, txErr)
		return
	}
	if notFound {
		http.NotFound(w, r)
		return
	}
	if badTarget != "" {
		writeError(w, http.StatusBadRequest, errors.New(badTarget))
		return
	}
	h.emitAuditHook(r.Context(), auditEv, auditOK)
	// Bump policy_revision + publish PolicyChanged so this peer re-pulls
	// allowed_ips (now including / excluding the 0.0.0.0/0 default route)
	// without a manual reconnect (#170).
	if _, err := h.coord.BumpPolicyRevision(r.Context(), tenant.ID); err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Errorf("bump policy revision: %w", err))
		return
	}
	writeJSON(w, http.StatusOK, peerToJSON(updated))
}

// apiPeerSetNAT64EgressApprovedReq is the request shape for approving/
// revoking the NAT64 translator-egress role (NAT64 Phase C1).
type apiPeerSetNAT64EgressApprovedReq struct {
	Approved bool `json:"approved"`
}

// apiPeerSetNAT64EgressApproved implements POST /api/v1/peers/{id}/nat64-egress
// (NAT64 Phase C1). Admin flips the peer's nat64_egress_approved bit.
// Approving requires nat64_egress_capable — approving a peer that didn't
// advertise the role would be misleading.
func (h *HTTPServer) apiPeerSetNAT64EgressApproved(w http.ResponseWriter, r *http.Request, authn *authnContext, tenant *repo.Tenant, idStr string) {
	if !h.requireAdmin(w, r, authn, tenant, "peer.nat64-egress.approve") {
		return
	}
	id, err := uuid.Parse(idStr)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	var req apiPeerSetNAT64EgressApprovedReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("decode body: %w", err))
		return
	}
	var (
		updated  *repo.Peer
		notFound bool
		badCap   bool
		auditEv  *repo.AuditEvent
		auditOK  bool
	)
	if txErr := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
		peers := repo.NewPeers(q)
		current, ok, gerr := getPeerInTenant(r.Context(), q, tenant.ID, id)
		if gerr != nil {
			return gerr
		}
		if !ok {
			notFound = true
			return nil
		}
		if req.Approved && !current.NAT64EgressCapable {
			badCap = true
			return nil
		}
		if err := peers.SetNAT64EgressApproved(r.Context(), id, req.Approved); err != nil {
			return fmt.Errorf("set nat64_egress_approved: %w", err)
		}
		auditEv, auditOK = writePeerAuditTx(r.Context(), q, authn, tenant.ID, id, "peer.nat64-egress.approve", map[string]any{
			"hostname": current.Hostname,
			"nat64_egress_approved": map[string]any{
				"from": current.NAT64EgressApproved,
				"to":   req.Approved,
			},
		})
		got, err := peers.GetByID(r.Context(), id)
		if err != nil {
			return err
		}
		updated = got
		return nil
	}); txErr != nil {
		writeError(w, http.StatusInternalServerError, txErr)
		return
	}
	if notFound {
		http.NotFound(w, r)
		return
	}
	if badCap {
		writeError(w, http.StatusBadRequest, errors.New("peer is not nat64-egress-capable; client must register with --advertise-nat64-egress first"))
		return
	}
	h.emitAuditHook(r.Context(), auditEv, auditOK)
	// #170: bump policy_revision + publish PolicyChanged so peers
	// re-pull allowed_ips without a manual reconnect.
	if _, err := h.coord.BumpPolicyRevision(r.Context(), tenant.ID); err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Errorf("bump policy revision: %w", err))
		return
	}
	writeJSON(w, http.StatusOK, peerToJSON(updated))
}

func (h *HTTPServer) apiPeerDelete(w http.ResponseWriter, r *http.Request, authn *authnContext, tenant *repo.Tenant, idStr string) {
	if !h.requireAdmin(w, r, authn, tenant, "peer.delete") {
		return
	}
	id, err := uuid.Parse(idStr)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	var (
		notFound       bool
		affectsIngress bool
		auditEv        *repo.AuditEvent
		auditOK        bool
	)
	if txErr := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
		peers := repo.NewPeers(q)
		current, ok, gerr := getPeerInTenant(r.Context(), q, tenant.ID, id)
		if gerr != nil {
			return gerr
		}
		if !ok {
			notFound = true
			return nil
		}
		// Ask before the delete: its ingress services cascade away.
		affects, aerr := peerAffectsIngress(r.Context(), q, current)
		if aerr != nil {
			return aerr
		}
		affectsIngress = affects
		if _, err := peers.Delete(r.Context(), id); err != nil {
			return fmt.Errorf("delete peer: %w", err)
		}
		auditEv, auditOK = writePeerAuditTx(r.Context(), q, authn, tenant.ID, id, "peer.delete", map[string]any{
			"hostname":           current.Hostname,
			"ip":                 current.IP,
			"wireguardPublicKey": current.WireGuardPublicKey,
			"tags":               current.Tags,
		})
		return nil
	}); txErr != nil {
		writeError(w, http.StatusInternalServerError, txErr)
		return
	}
	if notFound {
		http.NotFound(w, r)
		return
	}
	h.emitAuditHook(r.Context(), auditEv, auditOK)
	// A deleted peer leaves the mesh as a disabled one does: the other
	// devices are told now. Without this they kept its key and allowed
	// addresses until something unrelated made them refresh.
	h.coord.PublishPeerRemoved(r.Context(), tenant.ID, id)
	if affectsIngress && !h.bumpIngressPolicy(r.Context(), w, tenant.ID) {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// apiAuditEventJSON is the wire shape for a single audit-log entry.
// Used by both the per-peer timeline (where ResourceType/ResourceID
// are implied by the URL and omitted via omitempty) and the
// tenant-wide /activity feed (where they're populated and let the
// UI route to the right resource view).
//
// Diff is forwarded verbatim — the Web UI renders peer.update's
// {field: {from, to}} structure specially and pretty-prints the
// rest as JSON.
type apiAuditEventJSON struct {
	ID           string          `json:"id"`
	ActorType    string          `json:"actorType"`
	ActorID      string          `json:"actorId,omitempty"`
	ActorEmail   string          `json:"actorEmail,omitempty"`
	Action       string          `json:"action"`
	ResourceType string          `json:"resourceType,omitempty"`
	ResourceID   string          `json:"resourceId,omitempty"`
	Diff         json.RawMessage `json:"diff,omitempty"`
	OccurredAt   time.Time       `json:"occurredAt"`
}

// auditEventToJSON centralizes the AuditEvent → wire-shape mapping
// so the per-peer timeline and the tenant-wide activity feed
// produce identical row shapes. The per-peer caller doesn't include
// resourceType/resourceId in the output today, but since
// AuditEvent carries them, it costs nothing to forward — omitempty
// handles the nil-ResourceID case for system events that aren't
// tied to a resource.
func auditEventToJSON(e *repo.AuditEvent) apiAuditEventJSON {
	row := apiAuditEventJSON{
		ID:           e.ID.String(),
		ActorType:    e.ActorType,
		ActorEmail:   e.ActorEmail,
		Action:       e.Action,
		ResourceType: e.ResourceType,
		Diff:         e.Diff,
		OccurredAt:   e.OccurredAt,
	}
	if e.ActorID != nil {
		row.ActorID = e.ActorID.String()
	}
	if e.ResourceID != nil {
		row.ResourceID = e.ResourceID.String()
	}
	return row
}

// apiPeerEvents implements GET /api/v1/peers/{id}/events. Returns
// the most recent audit_log rows targeting this peer, newest first.
// Tenant scoping mirrors apiPeer / apiPeerPatch — a peer in another
// tenant collapses to 404 before we even look at the audit table,
// so events for that peer never leak across tenants.
func (h *HTTPServer) apiPeerEvents(w http.ResponseWriter, r *http.Request, tenant *repo.Tenant, idStr string) {
	id, err := uuid.Parse(idStr)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	// Peer existence and the audit read share one tenant tx so a
	// foreign peer 404s before any audit rows are returned.
	var events []*repo.AuditEvent
	var notFound bool
	if txErr := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
		_, ok, gerr := getPeerInTenant(r.Context(), q, tenant.ID, id)
		if gerr != nil {
			return gerr
		}
		if !ok {
			notFound = true
			return nil
		}
		evs, err := repo.NewAuditLogs(q).ListByResource(r.Context(), tenant.ID, "peer", id, limit)
		if err != nil {
			return err
		}
		events = evs
		return nil
	}); txErr != nil {
		writeError(w, http.StatusInternalServerError, txErr)
		return
	}
	if notFound {
		http.NotFound(w, r)
		return
	}

	out := make([]apiAuditEventJSON, 0, len(events))
	for _, e := range events {
		out = append(out, auditEventToJSON(e))
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": out})
}

// apiPeerConnectionEventJSON is one row from
// /api/v1/peers/{id}/connection-events (issue #138 v2). Mirrors the
// ClickHouse connection_events row but stripped to the fields the
// timeline UI consumes — bytes / matched_rule_id are reserved for
// future event_type values and currently always zero / empty.
type apiPeerConnectionEventJSON struct {
	ID         string    `json:"id"`
	OccurredAt time.Time `json:"occurredAt"`
	EventType  string    `json:"eventType"`
	Path       string    `json:"path"`
	PrevPath   string    `json:"prevPath,omitempty"`
	RTTMs      uint32    `json:"rttMs,omitempty"`
}

// apiPeerConnectionEvents implements
// GET /api/v1/peers/{id}/connection-events?since=...&limit=...
//
// Returns the rolling-window timeline of path_change events for the
// peer (issue #138 v2). Newest-first. since defaults to 24h ago when
// omitted, limit defaults to 50 and caps at 200. ClickHouse may not
// be configured (dev / self-hosted small deploys); in that case the
// endpoint returns an empty list rather than a 5xx, matching how
// /api/v1/logs degrades.
//
// Tenant scoping mirrors apiPeerEvents — the peer row is fetched
// first so cross-tenant probing returns 404 before the ClickHouse
// query runs.
func (h *HTTPServer) apiPeerConnectionEvents(w http.ResponseWriter, r *http.Request, tenant *repo.Tenant, idStr string) {
	id, err := uuid.Parse(idStr)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	var notFound bool
	if txErr := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
		_, ok, gerr := getPeerInTenant(r.Context(), q, tenant.ID, id)
		if gerr != nil {
			return gerr
		}
		if !ok {
			notFound = true
		}
		return nil
	}); txErr != nil {
		writeError(w, http.StatusInternalServerError, txErr)
		return
	}
	if notFound {
		http.NotFound(w, r)
		return
	}

	since := time.Now().Add(-24 * time.Hour)
	if v := r.URL.Query().Get("since"); v != "" {
		if t, perr := time.Parse(time.RFC3339, v); perr == nil {
			since = t
		}
	}
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, perr := strconv.Atoi(v); perr == nil && n > 0 {
			limit = n
		}
	}

	events, err := h.connEvents.ListByPeer(r.Context(), tenant.ID, id, since, limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	out := make([]apiPeerConnectionEventJSON, 0, len(events))
	for _, e := range events {
		out = append(out, apiPeerConnectionEventJSON{
			ID:         e.ID.String(),
			OccurredAt: e.OccurredAt,
			EventType:  e.EventType,
			Path:       e.Path,
			PrevPath:   e.PrevPath,
			RTTMs:      e.RTTMs,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": out})
}

// apiPeerBandwidthSampleJSON is one row in the bandwidth time
// series. Cumulative counters by design; consumer computes
// deltas. See clickhouse.BandwidthSample for the storage shape.
type apiPeerBandwidthSampleJSON struct {
	OccurredAt    time.Time `json:"occurredAt"`
	Path          string    `json:"path,omitempty"`
	BytesSent     uint64    `json:"bytesSent"`
	BytesReceived uint64    `json:"bytesReceived"`
}

// apiPeerBandwidth implements GET /api/v1/peers/{id}/bandwidth?since=&limit=
//
// Returns oldest-first bandwidth_sample rows for the peer. since
// defaults to 24h ago; limit defaults to 2000 (cap 5000). Tenant
// scoping mirrors apiPeerEvents — peer row fetched first so
// cross-tenant probing 404s before the ClickHouse query runs.
// CH not configured ⇒ empty list (200 OK, samples=[]) rather
// than 5xx, same graceful-degrade pattern as the connection-
// events endpoint.
func (h *HTTPServer) apiPeerBandwidth(w http.ResponseWriter, r *http.Request, tenant *repo.Tenant, idStr string) {
	id, err := uuid.Parse(idStr)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	var notFound bool
	if txErr := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
		_, ok, gerr := getPeerInTenant(r.Context(), q, tenant.ID, id)
		if gerr != nil {
			return gerr
		}
		if !ok {
			notFound = true
		}
		return nil
	}); txErr != nil {
		writeError(w, http.StatusInternalServerError, txErr)
		return
	}
	if notFound {
		http.NotFound(w, r)
		return
	}

	since := time.Now().Add(-24 * time.Hour)
	if v := r.URL.Query().Get("since"); v != "" {
		if t, perr := time.Parse(time.RFC3339, v); perr == nil {
			since = t
		}
	}
	limit := 2000
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, perr := strconv.Atoi(v); perr == nil && n > 0 {
			limit = n
		}
	}

	samples, err := h.connEvents.ListBandwidthByPeer(r.Context(), tenant.ID, id, since, limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	out := make([]apiPeerBandwidthSampleJSON, 0, len(samples))
	for _, s := range samples {
		out = append(out, apiPeerBandwidthSampleJSON{
			OccurredAt:    s.OccurredAt,
			Path:          s.Path,
			BytesSent:     s.BytesSent,
			BytesReceived: s.BytesReceived,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"samples": out})
}

// apiPeerRouteConflictJSON is one row from
// /api/v1/peers/{id}/route-conflicts (§3a follow-up). One row per
// (this-peer's CIDR ↔ other peer's CIDR) overlap. The Web UI renders
// these as inline warning badges next to the approved-routes
// checkboxes in PeerDrawer's AdvertiseSection.
type apiPeerRouteConflictJSON struct {
	// Cidr is THIS peer's CIDR — the row the warning attaches to in
	// the UI. Matches one of the peer's approvedRoutes.
	Cidr string `json:"cidr"`
	// Kind is "duplicate" | "contains" | "contained_by" from this
	// peer's perspective. See internal/routes.Kind for the exact
	// semantics each value carries.
	Kind string `json:"kind"`
	// OtherPeerID + OtherHostname + OtherCidr describe the other side
	// of the overlap. Hostname is what the operator reads first;
	// PeerID is the URL anchor for "open the other peer's drawer".
	OtherPeerID   string `json:"otherPeerId"`
	OtherHostname string `json:"otherHostname"`
	OtherCidr     string `json:"otherCidr"`
}

// apiPeerRouteConflicts implements GET /api/v1/peers/{id}/route-conflicts.
//
// Returns the list of conflicts that affect THIS peer's approved
// routes — duplicates with another peer's exact CIDR, or pairs where
// one prefix contains the other. The detector runs against the
// current tenant peer list; no persistence layer. Conflicts are
// informational: the controller does not block POST /routes, so an
// admin can knowingly approve an overlap (e.g. for traffic-
// engineering on a /16 + /24 pair).
//
// Tenant-scoped: a peer in another tenant collapses to 404 before
// the detector runs. Empty array when no conflicts touch this peer.
func (h *HTTPServer) apiPeerRouteConflicts(w http.ResponseWriter, r *http.Request, tenant *repo.Tenant, idStr string) {
	id, err := uuid.Parse(idStr)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	var tenantPeers []*repo.Peer
	var notFound bool
	if txErr := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
		peers := repo.NewPeers(q)
		_, ok, gerr := getPeerInTenant(r.Context(), q, tenant.ID, id)
		if gerr != nil {
			return gerr
		}
		if !ok {
			notFound = true
			return nil
		}
		list, err := peers.ListByTenant(r.Context(), tenant.ID)
		if err != nil {
			return err
		}
		tenantPeers = list
		return nil
	}); txErr != nil {
		writeError(w, http.StatusInternalServerError, txErr)
		return
	}
	if notFound {
		http.NotFound(w, r)
		return
	}
	owners := make([]routes.Owner, 0, len(tenantPeers)*2)
	for _, p := range tenantPeers {
		for _, cidr := range p.ApprovedRoutes {
			pre, perr := netip.ParsePrefix(cidr)
			if perr != nil {
				// Skip unparsable CIDRs rather than 500ing — they should
				// have been rejected at approve time, but a corrupted row
				// shouldn't take down the whole conflicts endpoint.
				continue
			}
			owners = append(owners, routes.Owner{
				PeerID:   p.ID,
				Hostname: p.Hostname,
				CIDR:     pre,
			})
		}
	}
	// Exempt the tenant's NAT64 translation prefix: a Phase C egress
	// advertising <prefix>::/96 (possibly several for redundancy) is a
	// synthesised route, not a conflict (NAT64 umbrella §5). Only when
	// DNS64 is actually enabled — otherwise a tenant that never touched
	// NAT64 would have 64:ff9b::/96 silently masked, hiding a genuine
	// conflict if that range were ever advertised for another purpose.
	var nat64Pfx netip.Prefix
	if tenant.DNS64Enabled {
		// ParsePrefix returns the default on "" and a zero Prefix on a
		// parse failure; a zero Prefix is safely skipped by Detect.
		nat64Pfx, _ = nat64.ParsePrefix(tenant.NAT64Prefix)
	}
	all := routes.Detect(owners, nat64Pfx)
	out := make([]apiPeerRouteConflictJSON, 0)
	for _, c := range all {
		if c.Self.PeerID != id {
			continue
		}
		out = append(out, apiPeerRouteConflictJSON{
			Cidr:          c.Self.CIDR.String(),
			Kind:          c.Kind.String(),
			OtherPeerID:   c.Other.PeerID.String(),
			OtherHostname: c.Other.Hostname,
			OtherCidr:     c.Other.CIDR.String(),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"conflicts": out})
}

// apiActivity implements GET /api/v1/activity?limit=N. Tenant-wide
// audit feed, newest first; powers the dashboard's recentActivity
// apiLogJSON is one connection-event row from /api/v1/logs. Maps
// 1:1 to clickhouse.EvaluationTrace — every policy evaluation the
// controller wrote during peer registration / heartbeat. The Web
// UI renders this as a Tailscale-style /admin/logs timeline.
type apiLogJSON struct {
	ID            string    `json:"id"`
	OccurredAt    time.Time `json:"occurredAt"`
	Source        string    `json:"source"`
	Destination   string    `json:"destination"`
	Port          uint16    `json:"port"`
	Protocol      string    `json:"protocol"`
	Action        string    `json:"action"` // "allow" | "deny"
	MatchedRuleID string    `json:"matchedRuleId,omitempty"`
}

// apiLogs returns recent policy-evaluation traces for the tenant.
// Query params:
//
//	?sinceHours=N  (default 24) — window backward from now
//	?limit=N       (default 100, cap 500) — max rows
//
// Member-readable (any authed caller in the tenant can see what was
// allowed / denied); writes don't exist for this resource. When
// ClickHouse is unconfigured the Traces.ListRecent path returns nil
// and we ship an empty list — UI renders the empty state rather
// than a hard error, so dev environments without ClickHouse remain
// usable.
func (h *HTTPServer) apiLogs(w http.ResponseWriter, r *http.Request, tenant *repo.Tenant) {
	sinceHours := 24
	if v := r.URL.Query().Get("sinceHours"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 7*24 {
			sinceHours = n
		}
	}
	limit := 100
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 500 {
			limit = n
		}
	}
	since := time.Now().UTC().Add(-time.Duration(sinceHours) * time.Hour)

	events, err := h.traces.ListRecent(r.Context(), tenant.ID, since, limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	out := make([]apiLogJSON, 0, len(events))
	for _, e := range events {
		out = append(out, apiLogJSON{
			ID:            e.ID.String(),
			OccurredAt:    e.OccurredAt,
			Source:        e.Source,
			Destination:   e.Destination,
			Port:          e.Port,
			Protocol:      e.Protocol,
			Action:        e.Action,
			MatchedRuleID: e.MatchedRuleID,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"logs": out})
}

// section. Distinct from /peers/{id}/events because activity here
// spans all resource types (peer, policy, pre_auth_key, ...), so
// the wire shape includes resourceType + resourceId.
func (h *HTTPServer) apiActivity(w http.ResponseWriter, r *http.Request, tenant *repo.Tenant) {
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	var events []*repo.AuditEvent
	if txErr := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
		evs, err := repo.NewAuditLogs(q).ListByTenant(r.Context(), tenant.ID, limit)
		if err != nil {
			return err
		}
		events = evs
		return nil
	}); txErr != nil {
		writeError(w, http.StatusInternalServerError, txErr)
		return
	}
	out := make([]apiAuditEventJSON, 0, len(events))
	for _, e := range events {
		out = append(out, auditEventToJSON(e))
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": out})
}

// apiPresenceJSON is one (peer, UTC day) bucket of online seconds.
type apiPresenceJSON struct {
	PeerID  string `json:"peerId"`
	Day     string `json:"day"`
	Seconds int    `json:"seconds"`
}

// apiPresence implements GET /api/v1/presence?days=N. It returns the
// per-peer daily online seconds for the overview activity chart. Days
// defaults to 371 (53 weeks) and is capped at 400.
func (h *HTTPServer) apiPresence(w http.ResponseWriter, r *http.Request, tenant *repo.Tenant) {
	days := 371
	if v := r.URL.Query().Get("days"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 400 {
			days = n
		}
	}
	since := time.Now().UTC().AddDate(0, 0, -days)
	var rows []repo.PresenceDay
	if txErr := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
		var err error
		rows, err = repo.NewPeers(q).PresenceSince(r.Context(), tenant.ID, since)
		return err
	}); txErr != nil {
		writeError(w, http.StatusInternalServerError, txErr)
		return
	}
	out := make([]apiPresenceJSON, 0, len(rows))
	for _, d := range rows {
		out = append(out, apiPresenceJSON{PeerID: d.PeerID.String(), Day: d.Day.Format("2006-01-02"), Seconds: d.Seconds})
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": out})
}

// apiCreatePreAuthKeyReq is the request shape for POST
// /api/v1/preauth-keys. TTL is intentionally absent — the MVP
// surface in the Web UI doesn't expose it; bootstrap script and
// gRPC callers can still set ExpiresAt via the proto path.
type apiCreatePreAuthKeyReq struct {
	Description string `json:"description,omitempty"`
	Reusable    bool   `json:"reusable,omitempty"`
	Ephemeral   bool   `json:"ephemeral,omitempty"`
	// AutoApprove opts the minted key out of the device-approval
	// queue (issue #133). Defaults false so the safer manual-approval
	// path is the path of least resistance; CI / kiosk admins flip
	// this to true when they want fleets of identical runners to
	// onboard without per-device clicks.
	AutoApprove bool `json:"autoApprove,omitempty"`
	// Tags are copied onto each peer that redeems this key, so a
	// headless service can match tag: rules without a later PATCH.
	Tags []string `json:"tags,omitempty"`
}

// apiPreAuthKeyJSON is the response shape. Secret is the plaintext
// value the user types into a bamboo client; it's shown ONCE, here,
// and never again — the DB stores only the bcrypt hash.
type apiPreAuthKeyJSON struct {
	ID          string    `json:"id"`
	Description string    `json:"description,omitempty"`
	Reusable    bool      `json:"reusable"`
	Ephemeral   bool      `json:"ephemeral"`
	AutoApprove bool      `json:"autoApprove"`
	CreatedAt   time.Time `json:"createdAt"`
	Secret      string    `json:"secret"`
}

// apiCreatePreAuthKey implements POST /api/v1/preauth-keys. Mints a
// new pre-auth key for the request tenant and returns the plaintext
// secret so the Web UI can show it once. Mirrors the gRPC
// CreatePreAuthKey handler in handlers/auth.go — the secret
// generation + hash storage contract has to match because both
// surfaces feed the same redeem path.
func (h *HTTPServer) apiCreatePreAuthKey(w http.ResponseWriter, r *http.Request, authn *authnContext, tenant *repo.Tenant) {
	if !h.requireAdmin(w, r, authn, tenant, "preauthkey.create") {
		return
	}

	var req apiCreatePreAuthKeyReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("decode body: %w", err))
		return
	}

	id := uuid.New()
	plaintext, hash, err := auth.GenerateSecret(id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Errorf("generate secret: %w", err))
		return
	}

	var createdBy *uuid.UUID
	if authn != nil && authn.claims != nil && authn.claims.UserID != uuid.Nil {
		uid := authn.claims.UserID
		createdBy = &uid
	}

	var created *repo.PreAuthKey
	var auditEv *repo.AuditEvent
	var auditOK bool
	if txErr := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
		c, err := repo.NewPreAuthKeys(q).Create(r.Context(), &repo.PreAuthKey{
			ID:          id,
			TenantID:    tenant.ID,
			Description: req.Description,
			SecretHash:  hash,
			Reusable:    req.Reusable,
			Ephemeral:   req.Ephemeral,
			AutoApprove: req.AutoApprove,
			Tags:        req.Tags,
			CreatedBy:   createdBy,
		})
		if err != nil {
			return fmt.Errorf("insert key: %w", err)
		}
		created = c
		// Same shape as the gRPC handler so the activity feed is uniform.
		ev := &repo.AuditEvent{
			TenantID:     &tenant.ID,
			Action:       "preauthkey.create",
			ResourceType: "pre_auth_key",
			ResourceID:   &c.ID,
			Diff: marshalDiff(map[string]any{
				"description":  c.Description,
				"reusable":     c.Reusable,
				"ephemeral":    c.Ephemeral,
				"auto_approve": c.AutoApprove,
				"tags":         c.Tags,
			}),
		}
		if authn != nil && authn.claims != nil {
			ev.ActorType = "user"
			uid := authn.claims.UserID
			ev.ActorID = &uid
		} else {
			ev.ActorType = "system"
		}
		auditEv = ev
		auditOK = insertAuditTx(r.Context(), q, ev)
		return nil
	}); txErr != nil {
		writeError(w, http.StatusInternalServerError, txErr)
		return
	}
	h.emitAuditHook(r.Context(), auditEv, auditOK)

	writeJSON(w, http.StatusOK, apiPreAuthKeyJSON{
		ID:          created.ID.String(),
		Description: created.Description,
		Reusable:    created.Reusable,
		Ephemeral:   created.Ephemeral,
		AutoApprove: created.AutoApprove,
		CreatedAt:   created.CreatedAt,
		Secret:      plaintext,
	})
}

// requireAdmin enforces the admin-RBAC contract every protected REST
// endpoint shares: authenticated callers must have IsAdmin=true,
// dev-fallback (no JWT) is allowed with a warn log so local dev keeps
// working. Returns true when the caller may proceed; writes the error
// response and returns false otherwise. action is a short label
// included in the warn log + the 403 body (e.g. "preauthkey.create",
// "peer.update").
//
// In prod mode (require_auth=true) the top-level routeAPI gate has
// already returned 401 for unauthenticated requests, so the
// dev-fallback warn branch is unreachable.
func (h *HTTPServer) requireAdmin(w http.ResponseWriter, r *http.Request, authn *authnContext, tenant *repo.Tenant, action string) bool {
	if authn != nil && authn.apiToken != nil {
		// Scope enforcement (audit M-4). A read-only token authenticates
		// and passes read endpoints, but must not perform admin mutations.
		// Legacy tokens are 'admin' (migration default), so existing
		// behavior is unchanged. Tenant scope is still enforced via
		// resolveTenant (the token's tenant_id is the only tenant it can
		// act on), so admin here is never cross-tenant.
		if authn.apiToken.Scope == repo.APITokenScopeReadOnly {
			writeError(w, http.StatusForbidden, fmt.Errorf("read-only API token cannot perform %s", action))
			return false
		}
		return true
	}
	if authn != nil && authn.claims != nil {
		var user *repo.User
		err := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
			u, gerr := repo.NewUsers(q).GetByID(r.Context(), authn.claims.UserID)
			if gerr != nil {
				return gerr
			}
			user = u
			return nil
		})
		if err != nil {
			writeError(w, http.StatusInternalServerError, fmt.Errorf("resolve user: %w", err))
			return false
		}
		if !user.IsAdmin {
			writeError(w, http.StatusForbidden, fmt.Errorf("admin role required for %s", action))
			return false
		}
		return true
	}
	slog.Warn("admin path via dev-fallback auth (no JWT) — configure OIDC + an admin user in production",
		"tenant", tenant.Slug,
		"action", action,
		"method", r.Method,
		"path", r.URL.Path,
	)
	return true
}

// apiPreAuthKeyListJSON is the wire shape for list rows. No Secret
// — once minted, the plaintext is gone forever (DB stores only the
// bcrypt hash). The UI derives a display status from RevokedAt /
// ExpiresAt / UseCount / Reusable; the controller forwards raw
// columns rather than committing to a status enum here.
type apiPreAuthKeyListJSON struct {
	ID          string     `json:"id"`
	Description string     `json:"description,omitempty"`
	Reusable    bool       `json:"reusable"`
	Ephemeral   bool       `json:"ephemeral"`
	AutoApprove bool       `json:"autoApprove"`
	Tags        []string   `json:"tags"`
	CreatedAt   time.Time  `json:"createdAt"`
	ExpiresAt   *time.Time `json:"expiresAt,omitempty"`
	RevokedAt   *time.Time `json:"revokedAt,omitempty"`
	UseCount    int64      `json:"useCount"`
}

func preAuthKeyToListJSON(k *repo.PreAuthKey) apiPreAuthKeyListJSON {
	tags := k.Tags
	if tags == nil {
		tags = []string{}
	}
	return apiPreAuthKeyListJSON{
		ID:          k.ID.String(),
		Description: k.Description,
		Reusable:    k.Reusable,
		Ephemeral:   k.Ephemeral,
		AutoApprove: k.AutoApprove,
		Tags:        tags,
		CreatedAt:   k.CreatedAt,
		ExpiresAt:   k.ExpiresAt,
		RevokedAt:   k.RevokedAt,
		UseCount:    k.UseCount,
	}
}

// apiListPreAuthKeys implements GET /api/v1/preauth-keys. Tenant-
// scoped, newest first. Same admin gate as the create path —
// listing exposes nothing secret on its own, but the keys are an
// admin-only resource so we keep the surface uniform.
func (h *HTTPServer) apiListPreAuthKeys(w http.ResponseWriter, r *http.Request, authn *authnContext, tenant *repo.Tenant) {
	if !h.requireAdmin(w, r, authn, tenant, "preauthkey.list") {
		return
	}
	var keys []*repo.PreAuthKey
	if txErr := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
		ks, err := repo.NewPreAuthKeys(q).ListByTenant(r.Context(), tenant.ID)
		if err != nil {
			return err
		}
		keys = ks
		return nil
	}); txErr != nil {
		writeError(w, http.StatusInternalServerError, txErr)
		return
	}
	out := make([]apiPreAuthKeyListJSON, 0, len(keys))
	for _, k := range keys {
		out = append(out, preAuthKeyToListJSON(k))
	}
	writeJSON(w, http.StatusOK, map[string]any{"keys": out})
}

// apiRevokePreAuthKey implements POST /api/v1/preauth-keys/{id}/revoke.
// Idempotent at the repo layer — already-revoked keys keep their
// original revoked_at. Cross-tenant probe protection: a GetByID +
// tenant check 404s on a key belonging to another tenant before we
// even attempt the revoke, matching the /peers/{id} contract.
func (h *HTTPServer) apiRevokePreAuthKey(w http.ResponseWriter, r *http.Request, authn *authnContext, tenant *repo.Tenant, idStr string) {
	if !h.requireAdmin(w, r, authn, tenant, "preauthkey.revoke") {
		return
	}
	id, err := uuid.Parse(idStr)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	var notFound bool
	var auditEv *repo.AuditEvent
	var auditOK bool
	if txErr := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
		keys := repo.NewPreAuthKeys(q)
		key, err := keys.GetByID(r.Context(), id)
		if errors.Is(err, repo.ErrNotFound) || (err == nil && key.TenantID != tenant.ID) {
			notFound = true
			return nil
		}
		if err != nil {
			return err
		}
		if err := keys.Revoke(r.Context(), id); err != nil {
			return fmt.Errorf("revoke key: %w", err)
		}
		ev := &repo.AuditEvent{
			TenantID:     &tenant.ID,
			Action:       "preauthkey.revoke",
			ResourceType: "pre_auth_key",
			ResourceID:   &id,
			Diff: marshalDiff(map[string]any{
				"description": key.Description,
				"reusable":    key.Reusable,
				"useCount":    key.UseCount,
			}),
		}
		if authn != nil && authn.claims != nil {
			ev.ActorType = "user"
			uid := authn.claims.UserID
			ev.ActorID = &uid
		} else {
			ev.ActorType = "system"
		}
		auditEv = ev
		auditOK = insertAuditTx(r.Context(), q, ev)
		return nil
	}); txErr != nil {
		writeError(w, http.StatusInternalServerError, txErr)
		return
	}
	if notFound {
		http.NotFound(w, r)
		return
	}
	h.emitAuditHook(r.Context(), auditEv, auditOK)

	w.WriteHeader(http.StatusNoContent)
}

// getPeerInTenant loads a peer inside an open tenant transaction.
// ok is false when the row is missing or belongs to another tenant;
// callers collapse both to 404.
func getPeerInTenant(ctx context.Context, q db.Querier, tenantID, id uuid.UUID) (*repo.Peer, bool, error) {
	p, err := repo.NewPeers(q).GetByID(ctx, id)
	if errors.Is(err, repo.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if p.TenantID != tenantID {
		return nil, false, nil
	}
	return p, true, nil
}

// writePeerAuditTx records a peer mutation inside the caller's tenant
// transaction (savepoint — see insertAuditTx). The returned event is
// safe to hand to the webhook hook after the outer tx commits.
func writePeerAuditTx(ctx context.Context, q db.Querier, authn *authnContext, tenantID, peerID uuid.UUID, action string, diffMap map[string]any) (*repo.AuditEvent, bool) {
	tid := tenantID
	pid := peerID
	ev := &repo.AuditEvent{
		TenantID:     &tid,
		Action:       action,
		ResourceType: "peer",
		ResourceID:   &pid,
		Diff:         marshalDiff(diffMap),
	}
	if authn != nil && authn.claims != nil {
		ev.ActorType = "user"
		uid := authn.claims.UserID
		ev.ActorID = &uid
	} else {
		ev.ActorType = "system"
	}
	return ev, insertAuditTx(ctx, q, ev)
}

func marshalDiff(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return b
}

func stringSlicesEqual(a, b []string) bool {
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

type apiACLRuleJSON struct {
	ID           string   `json:"id"`
	Action       string   `json:"action"`
	Description  string   `json:"description,omitempty"`
	Sources      []string `json:"sources"`
	Destinations []string `json:"destinations"`
}

type apiPolicyJSON struct {
	TenantID  string           `json:"tenantId"`
	Revision  int64            `json:"revision"`
	HCLSource string           `json:"hclSource"`
	UpdatedAt *time.Time       `json:"updatedAt,omitempty"`
	Rules     []apiACLRuleJSON `json:"rules"`
}

func (h *HTTPServer) apiPolicy(w http.ResponseWriter, r *http.Request, tenant *repo.Tenant) {
	var rec *repo.PolicyRecord
	var notFound bool
	if txErr := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
		got, err := repo.NewPolicies(q).Get(r.Context(), tenant.ID)
		if errors.Is(err, repo.ErrNotFound) {
			notFound = true
			return nil
		}
		if err != nil {
			return err
		}
		rec = got
		return nil
	}); txErr != nil {
		writeError(w, http.StatusInternalServerError, txErr)
		return
	}
	if notFound {
		writeJSON(w, http.StatusOK, apiPolicyJSON{
			TenantID: tenant.ID.String(),
			Revision: 0,
			Rules:    []apiACLRuleJSON{},
		})
		return
	}
	parsed, _ := policy.Parse("policy.hcl", rec.HCLSource)
	rules := []apiACLRuleJSON{}
	if parsed != nil {
		for _, ru := range parsed.Rules {
			rules = append(rules, apiACLRuleJSON{
				ID:           ru.ID,
				Action:       ru.Action.String(),
				Description:  ru.Description,
				Sources:      formatPolicySources(ru.Sources),
				Destinations: formatPolicyDestinations(ru.Destinations),
			})
		}
	}
	writeJSON(w, http.StatusOK, apiPolicyJSON{
		TenantID:  rec.TenantID.String(),
		Revision:  rec.Revision,
		HCLSource: rec.HCLSource,
		UpdatedAt: &rec.UpdatedAt,
		Rules:     rules,
	})
}

// apiPutPolicyReq mirrors the gRPC PutPolicy contract. expectedRevision
// is optional optimistic-concurrency control: when non-zero, the
// repo's Put returns ErrRevisionMismatch if the persisted revision
// has advanced under us. The UI either supplies the revision from
// the row it loaded, or sends 0 to force-write.
type apiPutPolicyReq struct {
	HCLSource        string `json:"hclSource"`
	ExpectedRevision int64  `json:"expectedRevision,omitempty"`
}

// apiPutPolicy validates + persists a new policy revision. Admin-only.
// HCL is parsed BEFORE the DB write so invalid policies surface as
// 400 with the parser error (the Web ACL editor renders it inline).
// The events-bus PolicyChanged notification is NOT published here —
// the gRPC PutPolicy is what real clients hit and already publishes;
// keeping the REST side simple avoids a dual-publish race when both
// surfaces run for the same tenant.
func (h *HTTPServer) apiPutPolicy(w http.ResponseWriter, r *http.Request, authn *authnContext, tenant *repo.Tenant) {
	if !h.requireAdmin(w, r, authn, tenant, "policy.update") {
		return
	}
	var req apiPutPolicyReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("decode body: %w", err))
		return
	}
	parsed, parseErr := policy.Parse("policy.hcl", req.HCLSource)
	if parseErr != nil {
		// 400 with the bare parser message so the editor can show line /
		// column info verbatim.
		writeError(w, http.StatusBadRequest, fmt.Errorf("invalid policy: %v", parseErr))
		return
	}

	var updatedBy *uuid.UUID
	if authn != nil && authn.claims != nil {
		uid := authn.claims.UserID
		updatedBy = &uid
	}

	var rec *repo.PolicyRecord
	var mismatch bool
	var auditEv *repo.AuditEvent
	var auditOK bool
	if txErr := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
		got, err := repo.NewPolicies(q).Put(r.Context(), tenant.ID, req.HCLSource, updatedBy, req.ExpectedRevision)
		if errors.Is(err, repo.ErrRevisionMismatch) {
			mismatch = true
			return nil
		}
		if err != nil {
			return err
		}
		rec = got
		ev := &repo.AuditEvent{
			TenantID:     &tenant.ID,
			ActorType:    "user",
			ActorID:      pointerIfNonZero(claimsUserID(authn)),
			Action:       "policy.update",
			ResourceType: "policy",
			Diff: marshalDiffJSON(map[string]any{
				"revision":  got.Revision,
				"rules":     len(parsed.Rules),
				"hcl_bytes": len(got.HCLSource),
			}),
		}
		auditEv = ev
		auditOK = insertAuditTx(r.Context(), q, ev)
		return nil
	}); txErr != nil {
		writeError(w, http.StatusInternalServerError, txErr)
		return
	}
	if mismatch {
		// 409 means "someone else saved while you were editing".
		// The Web UI should refetch and ask the operator to merge.
		writeError(w, http.StatusConflict, fmt.Errorf("expected_revision does not match current"))
		return
	}
	h.emitAuditHook(r.Context(), auditEv, auditOK)

	rules := []apiACLRuleJSON{}
	for _, ru := range parsed.Rules {
		rules = append(rules, apiACLRuleJSON{
			ID:           ru.ID,
			Action:       ru.Action.String(),
			Description:  ru.Description,
			Sources:      formatPolicySources(ru.Sources),
			Destinations: formatPolicyDestinations(ru.Destinations),
		})
	}
	writeJSON(w, http.StatusOK, apiPolicyJSON{
		TenantID:  rec.TenantID.String(),
		Revision:  rec.Revision,
		HCLSource: rec.HCLSource,
		UpdatedAt: &rec.UpdatedAt,
		Rules:     rules,
	})
}

// apiValidatePolicy parses a candidate HCL body and reports whether
// the controller would accept it on a PUT (issue #134). No DB write
// happens — this powers the editor's "Validate" affordance so an
// operator can iterate against the controller's parser before they
// commit a revision that bumps every client's heartbeat.
//
// Admin-only on the wire: the parser is cheap but a non-admin should
// not be able to probe HCL syntax errors against the controller's
// version; that's a small leak vector for inferring parser internals.
// Returns 200 with {ok:true,rules:N} on success; 400 with
// {error: "<parser message>"} on failure.
func (h *HTTPServer) apiValidatePolicy(w http.ResponseWriter, r *http.Request, authn *authnContext, tenant *repo.Tenant) {
	if !h.requireAdmin(w, r, authn, tenant, "policy.validate") {
		return
	}
	var req apiPutPolicyReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("decode body: %w", err))
		return
	}
	parsed, parseErr := policy.Parse("policy.hcl", req.HCLSource)
	if parseErr != nil {
		// Mirror apiPutPolicy's contract: 400 with the bare message
		// so the editor can show line/column info verbatim. No audit
		// row — validate is a no-op on the data plane.
		writeError(w, http.StatusBadRequest, fmt.Errorf("invalid policy: %v", parseErr))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":    true,
		"rules": len(parsed.Rules),
	})
}

// apiSimulatePolicyReq is the request shape for the "Preview" tab.
// HCLSource is the draft the operator is considering; the simulator
// parses it locally + evaluates the allow/deny matrix against the
// current peer registry and returns the per-pair verdict.
type apiSimulatePolicyReq struct {
	HCLSource string `json:"hclSource"`
}

// apiSimulatePolicyEdge is one (src, dst, allow) triple in the
// simulator response. We surface IDs + hostnames so the UI can
// render a readable matrix without a second round-trip; allowedIps
// is included so the same compile path the data plane uses (issue
// #132) doubles as the explanation here.
type apiSimulatePolicyEdge struct {
	SourceID       string   `json:"sourceId"`
	SourceHostname string   `json:"sourceHostname"`
	DestID         string   `json:"destId"`
	DestHostname   string   `json:"destHostname"`
	Allow          bool     `json:"allow"`
	AllowedIPs     []string `json:"allowedIps,omitempty"`
}

// apiSimulatePolicyResp packages the matrix together with the parsed
// rule count so the editor can title the preview ("4 rules · 12 of
// 20 pairs allowed"). Peers field carries the IDs the matrix is
// indexed on so the renderer doesn't need a separate peer fetch.
type apiSimulatePolicyResp struct {
	Rules int                     `json:"rules"`
	Edges []apiSimulatePolicyEdge `json:"edges"`
}

// apiSimulatePolicy evaluates a draft HCL policy against the
// tenant's current peer registry and returns the per-(src,dst)
// verdict (issue #134). Admin-only — the matrix is membership-
// inferring.
//
// Self-pairs (src == dst) are omitted; the simulator answers "does
// the policy let peer A reach peer B" for A != B.
func (h *HTTPServer) apiSimulatePolicy(w http.ResponseWriter, r *http.Request, authn *authnContext, tenant *repo.Tenant) {
	if !h.requireAdmin(w, r, authn, tenant, "policy.simulate") {
		return
	}
	var req apiSimulatePolicyReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("decode body: %w", err))
		return
	}
	parsed, parseErr := policy.Parse("policy.hcl", req.HCLSource)
	if parseErr != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("invalid policy: %v", parseErr))
		return
	}
	var (
		peers      []*repo.Peer
		liveRoutes []repo.IngressRoute
	)
	if txErr := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
		ps, err := repo.NewPeers(q).ListByTenant(r.Context(), tenant.ID)
		if err != nil {
			return fmt.Errorf("list peers: %w", err)
		}
		peers = ps
		routes, err := repo.NewIngressServices(q).ListLiveRoutes(r.Context(), tenant.ID)
		if err != nil {
			return err
		}
		liveRoutes = routes
		return nil
	}); txErr != nil {
		writeError(w, http.StatusInternalServerError, txErr)
		return
	}
	// Public services ingress: the same generated rules and zero-rule
	// gate Register applies, so the matrix matches what peers receive.
	gate := handlers.NewIngressGate(liveRoutes)
	effective := gate.Policy(parsed)
	// Only approved peers participate in the mesh (issue #133), so
	// only approved peers participate in the simulator. Pending /
	// rejected rows would skew the matrix toward "you can't reach
	// anyone" without explaining why.
	approved := make([]*repo.Peer, 0, len(peers))
	for _, p := range peers {
		if p.ApprovalStatus == "approved" {
			approved = append(approved, p)
		}
	}
	resp := apiSimulatePolicyResp{
		Rules: len(parsed.Rules),
		Edges: make([]apiSimulatePolicyEdge, 0, len(approved)*len(approved)),
	}
	for _, src := range approved {
		for _, dst := range approved {
			if src.ID == dst.ID {
				continue
			}
			edge := apiSimulatePolicyEdge{
				SourceID:       src.ID.String(),
				SourceHostname: src.Hostname,
				DestID:         dst.ID.String(),
				DestHostname:   dst.Hostname,
				Allow:          gate.Permits(effective, src, dst) && simulateAllow(effective, src, dst),
			}
			if edge.Allow {
				edge.AllowedIPs = dstTunnelIPs(dst)
			}
			resp.Edges = append(resp.Edges, edge)
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// simulateAllow is a thin wrapper that maps repo.Peer onto the
// policy.PeerView the evaluator wants, keeping the api-side handler
// readable. Duplicates handlers/coordinator.go:peerView intentionally
// — that one is hot-path (called on every Register) and lives in the
// handlers package; this one is admin-tooling and would create an
// awkward import cycle if reused across.
func simulateAllow(p *policy.Policy, src, dst *repo.Peer) bool {
	srcView := policy.PeerView{Tags: src.Tags, User: src.OwnerEmail, Groups: policy.GroupsFor(p, src.OwnerEmail)}
	dstView := policy.PeerView{Tags: dst.Tags, User: dst.OwnerEmail, Groups: policy.GroupsFor(p, dst.OwnerEmail)}
	if addr, err := netip.ParseAddr(src.IP); err == nil {
		srcView.IP = addr
	}
	if addr, err := netip.ParseAddr(dst.IP); err == nil {
		dstView.IP = addr
	}
	return policy.Allow(p, srcView, dstView)
}

// dstPrefixSuffix picks /32 for v4 and /128 for v6 so the simulator
// renders allowed_ips the same way the coordinator's enforcement
// path does.
func dstPrefixSuffix(ip string) string {
	if addr, err := netip.ParseAddr(ip); err == nil && addr.Is6() {
		return "/128"
	}
	return "/32"
}

// dstTunnelIPs renders dst's tunnel addresses the same way the
// coordinator's enforcement path does (NAT64 Phase A §6): the v4 /32
// plus, when present, the deterministic IPv6 ULA /128. Keeping the two
// paths in lock-step means the simulator matrix matches what clients
// actually receive.
func dstTunnelIPs(dst *repo.Peer) []string {
	out := []string{dst.IP + dstPrefixSuffix(dst.IP)}
	// Hardcode /128 to match allowedIPsFor (handlers) literally: the
	// ip6 column always stores a ULA IPv6, so the simulator stays
	// byte-for-byte consistent with what the enforcement path emits.
	if dst.IP6 != "" {
		out = append(out, dst.IP6+"/128")
	}
	return out
}

// apiHistoryRecordJSON is one row of the Versions tab.
type apiHistoryRecordJSON struct {
	Revision       int64     `json:"revision"`
	HCLSource      string    `json:"hclSource"`
	AppliedAt      time.Time `json:"appliedAt"`
	AppliedByEmail string    `json:"appliedByEmail,omitempty"`
}

// apiPolicyRevisions lists past policy revisions for the Web UI's
// Versions tab (issue #134). Admin-only. Returns the 20 most-recent
// rows, newest first.
func (h *HTTPServer) apiPolicyRevisions(w http.ResponseWriter, r *http.Request, authn *authnContext, tenant *repo.Tenant) {
	if !h.requireAdmin(w, r, authn, tenant, "policy.revisions") {
		return
	}
	var rows []*repo.HistoryRecord
	if txErr := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
		got, err := repo.NewPolicies(q).ListHistory(r.Context(), tenant.ID, 20)
		if err != nil {
			return err
		}
		rows = got
		return nil
	}); txErr != nil {
		writeError(w, http.StatusInternalServerError, txErr)
		return
	}
	out := make([]apiHistoryRecordJSON, 0, len(rows))
	for _, h := range rows {
		out = append(out, apiHistoryRecordJSON{
			Revision:       h.Revision,
			HCLSource:      h.HCLSource,
			AppliedAt:      h.AppliedAt,
			AppliedByEmail: h.AppliedByEmail,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"revisions": out})
}

// apiRollbackPolicyReq targets a specific past revision. The rollback
// is implemented as a Put of that revision's HCL — a new revision
// gets minted, the audit row records the rollback, and the history
// preserves both the original revision and the rollback row.
type apiRollbackPolicyReq struct {
	Revision int64 `json:"revision"`
}

// apiPolicyRollback re-applies a past revision as a fresh current
// (issue #134). Conceptually "restore", implementation-wise just a
// Put of the older HCL source. Admin-only.
//
// Why a new revision instead of swapping the current row's revision
// number back: the history table is append-only and the rollback's
// timestamp/actor must record who pressed the button, not who
// originally authored the rule. Treating rollback as "write the old
// HCL as if it were new" makes the audit trail honest.
func (h *HTTPServer) apiPolicyRollback(w http.ResponseWriter, r *http.Request, authn *authnContext, tenant *repo.Tenant) {
	if !h.requireAdmin(w, r, authn, tenant, "policy.rollback") {
		return
	}
	var req apiRollbackPolicyReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("decode body: %w", err))
		return
	}
	if req.Revision <= 0 {
		writeError(w, http.StatusBadRequest, errors.New("revision must be positive"))
		return
	}
	var updatedBy *uuid.UUID
	if authn != nil && authn.claims != nil {
		uid := authn.claims.UserID
		updatedBy = &uid
	}
	// expectedRevision=0 because the operator's intent is "make this
	// the current, regardless of what got written since they opened
	// the Versions tab". The audit row makes the override visible.
	var rec *repo.PolicyRecord
	var appliedFrom int64
	var missing bool
	var auditEv *repo.AuditEvent
	var auditOK bool
	if txErr := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
		policies := repo.NewPolicies(q)
		hist, err := policies.ListHistory(r.Context(), tenant.ID, 100)
		if err != nil {
			return err
		}
		var target *repo.HistoryRecord
		for _, row := range hist {
			if row.Revision == req.Revision {
				target = row
				break
			}
		}
		if target == nil {
			missing = true
			return nil
		}
		appliedFrom = target.Revision
		got, err := policies.Put(r.Context(), tenant.ID, target.HCLSource, updatedBy, 0)
		if err != nil {
			return fmt.Errorf("rollback put: %w", err)
		}
		rec = got
		ev := &repo.AuditEvent{
			TenantID:     &tenant.ID,
			ActorType:    "user",
			ActorID:      pointerIfNonZero(claimsUserID(authn)),
			Action:       "policy.rollback",
			ResourceType: "policy",
			Diff: marshalDiffJSON(map[string]any{
				"rolled_back_to": target.Revision,
				"new_revision":   got.Revision,
			}),
		}
		auditEv = ev
		auditOK = insertAuditTx(r.Context(), q, ev)
		return nil
	}); txErr != nil {
		writeError(w, http.StatusInternalServerError, txErr)
		return
	}
	if missing {
		writeError(w, http.StatusNotFound, fmt.Errorf("revision %d not found in history", req.Revision))
		return
	}
	h.emitAuditHook(r.Context(), auditEv, auditOK)
	writeJSON(w, http.StatusOK, map[string]any{
		"revision":    rec.Revision,
		"appliedFrom": appliedFrom,
		"appliedAt":   rec.UpdatedAt,
	})
}

// claimsUserID returns the claimed user uuid or uuid.Nil when authn
// is empty (dev-fallback path). Mirrors pointerIfNonZero's
// boilerplate-avoidance role for the audit-row callers.
func claimsUserID(authn *authnContext) uuid.UUID {
	if authn == nil || authn.claims == nil {
		return uuid.Nil
	}
	return authn.claims.UserID
}

type apiRecommendationJSON struct {
	ID          string    `json:"id"`
	Kind        string    `json:"kind"`
	Summary     string    `json:"summary"`
	Diff        string    `json:"diff"`
	Evidence    []string  `json:"evidence"`
	Confidence  float32   `json:"confidence"`
	GeneratedAt time.Time `json:"generatedAt"`
}

func (h *HTTPServer) apiRecommendations(w http.ResponseWriter, r *http.Request, tenant *repo.Tenant) {
	// acl_policies is tenant-scoped. The rest of this handler reads
	// ClickHouse, which is not behind the Postgres RLS GUC.
	var rec *repo.PolicyRecord
	var notFound bool
	if txErr := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
		got, err := repo.NewPolicies(q).Get(r.Context(), tenant.ID)
		if errors.Is(err, repo.ErrNotFound) {
			notFound = true
			return nil
		}
		if err != nil {
			return err
		}
		rec = got
		return nil
	}); txErr != nil {
		writeError(w, http.StatusInternalServerError, txErr)
		return
	}
	var parsed *policy.Policy
	if notFound {
		parsed = &policy.Policy{}
	} else {
		var err error
		parsed, err = policy.Parse("policy.hcl", rec.HCLSource)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
	}

	since := time.Now().Add(-30 * 24 * time.Hour)
	hits, _ := h.traces.RuleHitCounts(r.Context(), tenant.ID, since)
	chObs, _ := h.traces.RuleObservations(r.Context(), tenant.ID, since)
	obs := make(map[string]*recommend.RuleObservation, len(chObs))
	for id, o := range chObs {
		obs[id] = &recommend.RuleObservation{
			RuleID:    o.RuleID,
			Ports:     o.Ports,
			TotalHits: o.TotalHits,
		}
	}
	chFlows, _ := h.traces.TopDeniedFlows(r.Context(), tenant.ID, since, 10, 5)
	flows := make([]recommend.DeniedFlow, len(chFlows))
	for i, f := range chFlows {
		flows[i] = recommend.DeniedFlow{
			Source:      f.Source,
			Destination: f.Destination,
			Port:        f.Port,
			Hits:        f.Hits,
		}
	}
	chFindings, _ := h.anomalies.RecentByTenant(r.Context(), tenant.ID, time.Now().Add(-24*time.Hour), 20)
	findings := make([]recommend.AnomalyFinding, len(chFindings))
	for i, f := range chFindings {
		findings[i] = recommend.AnomalyFinding{
			ID:           f.ID,
			OccurredAt:   f.OccurredAt,
			GeneratedAt:  f.GeneratedAt,
			Score:        f.Score,
			ModelVersion: f.ModelVersion,
			EventSummary: f.EventSummary,
		}
	}

	recs := recommend.UnusedRules(parsed, hits, since)
	recs = append(recs, recommend.OverPrivilegedRules(parsed, obs, since)...)
	recs = append(recs, recommend.BroadenNeeded(parsed, flows, since)...)
	recs = append(recs, recommend.Anomalies(findings, 0.6)...)

	out := make([]apiRecommendationJSON, 0, len(recs))
	for _, x := range recs {
		out = append(out, apiRecommendationJSON{
			ID:          x.ID.String(),
			Kind:        kindString(x.Kind),
			Summary:     x.Summary,
			Diff:        x.Diff,
			Evidence:    x.Evidence,
			Confidence:  x.Confidence,
			GeneratedAt: x.GeneratedAt,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"recommendations": out})
}

type apiOverviewJSON struct {
	TenantID       string `json:"tenantId"`
	TotalPeers     int    `json:"totalPeers"`
	OnlinePeers    int    `json:"onlinePeers"`
	OfflinePeers   int    `json:"offlinePeers"`
	PolicyRevision int64  `json:"policyRevision"`
	RecommendCount int    `json:"recommendationCount"`
}

// apiDNSJSON is the wire shape for /api/v1/dns. tailnetName is a
// derived display field (tenant.slug for now) so the UI can show a
// stable identifier without us committing to a generated name like
// Tailscale's tail{N}.ts.net format. magicDnsEnabled / nameservers /
// searchDomains map 1:1 to tenant_dns_config columns. updatedBy is
// the user-id string when set; empty when defaults are surfaced for
// an unwritten row.
type apiDNSJSON struct {
	TenantID           string   `json:"tenantId"`
	TenantSlug         string   `json:"tenantSlug"`
	TailnetName        string   `json:"tailnetName"`
	MagicDNSEnabled    bool     `json:"magicDnsEnabled"`
	GlobalNameservers  []string `json:"globalNameservers"`
	SearchDomains      []string `json:"searchDomains"`
	OverrideDNSServers bool     `json:"overrideDnsServers"`
	// NAT64 Phase B: DNS64 synthesis config. NAT64Prefix is the resolved
	// /96 (well-known default substituted when unset). DNS64Enabled is
	// the per-tenant toggle.
	NAT64Prefix  string    `json:"nat64Prefix"`
	DNS64Enabled bool      `json:"dns64Enabled"`
	UpdatedAt    time.Time `json:"updatedAt"`
	UpdatedBy    string    `json:"updatedBy,omitempty"`
}

// apiDNS handles the tenant's DNS settings. GET is member-readable
// (any authed caller in the tenant can see the resolver config) and
// surfaces both the MagicDNS config and the NAT64 Phase B DNS64
// fields. PATCH (admin-only, → apiDNSPatch) writes the DNS64 settings
// (nat64_prefix + dns64_enabled); the broader MagicDNS-config mutation
// remains a future handler.
//
// When no DNS-config row exists yet, Get returns a defaults-populated
// record with UpdatedAt zero-valued; the handler still 200s.
func (h *HTTPServer) apiDNS(w http.ResponseWriter, r *http.Request, authn *authnContext, tenant *repo.Tenant) {
	if r.Method == http.MethodPatch {
		h.apiDNSPatch(w, r, authn, tenant)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET, PATCH")
		writeError(w, http.StatusMethodNotAllowed, fmt.Errorf("method not allowed"))
		return
	}
	var cfg *repo.TenantDNSConfig
	if txErr := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
		got, err := repo.NewTenantDNS(q).Get(r.Context(), tenant.ID)
		if err != nil {
			return err
		}
		cfg = got
		return nil
	}); txErr != nil {
		writeError(w, http.StatusInternalServerError, txErr)
		return
	}
	updatedBy := ""
	if cfg.UpdatedBy != nil {
		updatedBy = cfg.UpdatedBy.String()
	}
	writeJSON(w, http.StatusOK, apiDNSJSON{
		TenantID:           tenant.ID.String(),
		TenantSlug:         tenant.Slug,
		TailnetName:        tenant.Slug,
		MagicDNSEnabled:    cfg.MagicDNSEnabled,
		GlobalNameservers:  cfg.GlobalNameservers,
		SearchDomains:      cfg.SearchDomains,
		OverrideDNSServers: cfg.OverrideDNSServers,
		NAT64Prefix:        nat64.ResolvePrefix(tenant.NAT64Prefix),
		DNS64Enabled:       tenant.DNS64Enabled,
		UpdatedAt:          cfg.UpdatedAt,
		UpdatedBy:          updatedBy,
	})
}

// apiDNSPatchReq is the partial-update body for PATCH /api/v1/dns. Both
// fields are pointers so an omitted field leaves the stored value
// unchanged. nat64Prefix "" clears the override (→ well-known default).
type apiDNSPatchReq struct {
	NAT64Prefix  *string `json:"nat64Prefix"`
	DNS64Enabled *bool   `json:"dns64Enabled"`
}

// apiDNSPatch writes the tenant's DNS64 settings (NAT64 Phase B).
// Admin-only. The prefix is validated as a /96 before persistence.
func (h *HTTPServer) apiDNSPatch(w http.ResponseWriter, r *http.Request, authn *authnContext, tenant *repo.Tenant) {
	if !h.requireAdmin(w, r, authn, tenant, "dns.update") {
		return
	}
	var req apiDNSPatchReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("decode body: %w", err))
		return
	}
	prefix := tenant.NAT64Prefix
	enabled := tenant.DNS64Enabled
	if req.NAT64Prefix != nil {
		if _, err := nat64.ParsePrefix(*req.NAT64Prefix); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		prefix = *req.NAT64Prefix
	}
	if req.DNS64Enabled != nil {
		enabled = *req.DNS64Enabled
	}
	var (
		updated *repo.Tenant
		cfg     *repo.TenantDNSConfig
		auditEv *repo.AuditEvent
		auditOK bool
	)
	if txErr := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
		// tenants itself is not RLS-scoped; the write still shares
		// the tx with audit_log and the tenant_dns_config re-read.
		got, err := repo.NewTenants(q).SetNAT64Config(r.Context(), tenant.ID, prefix, enabled)
		if err != nil {
			return err
		}
		updated = got
		ev := &repo.AuditEvent{
			TenantID:     &tenant.ID,
			ActorType:    "user",
			ActorID:      pointerIfNonZero(claimsUserID(authn)),
			Action:       "dns.update",
			ResourceType: "tenant",
			ResourceID:   &tenant.ID,
			Diff: marshalDiffJSON(map[string]any{
				"nat64_prefix":  nat64.ResolvePrefix(got.NAT64Prefix),
				"dns64_enabled": got.DNS64Enabled,
			}),
		}
		auditEv = ev
		auditOK = insertAuditTx(r.Context(), q, ev)
		// Re-fetch the DNS-config row so the PATCH response is a full,
		// consistent apiDNSJSON snapshot (same shape as GET).
		c, err := repo.NewTenantDNS(q).Get(r.Context(), tenant.ID)
		if err != nil {
			return err
		}
		cfg = c
		return nil
	}); txErr != nil {
		writeError(w, http.StatusInternalServerError, txErr)
		return
	}
	h.emitAuditHook(r.Context(), auditEv, auditOK)

	// dns64_enabled is the tenant-level NAT64 master switch and feeds
	// RegisterResponse.nat64_egress_active (NAT64 Phase C2). Bump the
	// policy revision + publish PolicyChanged so an approved egress peer
	// re-registers and converges its translator promptly — symmetric
	// with the nat64-egress approval handler, which already bumps.
	// Coordinator repo, after this tx commits.
	if _, err := h.coord.BumpPolicyRevision(r.Context(), tenant.ID); err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Errorf("bump policy revision: %w", err))
		return
	}
	updatedBy := ""
	if cfg.UpdatedBy != nil {
		updatedBy = cfg.UpdatedBy.String()
	}
	writeJSON(w, http.StatusOK, apiDNSJSON{
		TenantID:           updated.ID.String(),
		TenantSlug:         updated.Slug,
		TailnetName:        updated.Slug,
		MagicDNSEnabled:    cfg.MagicDNSEnabled,
		GlobalNameservers:  cfg.GlobalNameservers,
		SearchDomains:      cfg.SearchDomains,
		OverrideDNSServers: cfg.OverrideDNSServers,
		NAT64Prefix:        nat64.ResolvePrefix(updated.NAT64Prefix),
		DNS64Enabled:       updated.DNS64Enabled,
		UpdatedAt:          cfg.UpdatedAt,
		UpdatedBy:          updatedBy,
	})
}

// apiUserListJSON is the wire shape for /api/v1/users rows. We expose
// the columns the Users admin page needs (identity + role + most-
// recent activity proxy) and omit OIDC subject — that's an internal
// linkage, not useful to the operator.
type apiUserListJSON struct {
	ID           string    `json:"id"`
	Email        string    `json:"email"`
	DisplayName  string    `json:"displayName,omitempty"`
	OIDCProvider string    `json:"oidcProvider,omitempty"`
	IsAdmin      bool      `json:"isAdmin,omitempty"`
	CreatedAt    time.Time `json:"createdAt"`
	UpdatedAt    time.Time `json:"updatedAt"`
}

// apiUsers returns every user in the request tenant. Admin-gated:
// member-role accounts get 403, matching the same RBAC contract as
// PreAuthKey listing. Mutation endpoints (invite / role-change /
// delete) are out of scope for this Phase A skeleton and will land
// in a follow-up PR once the email + audit pieces are designed.
func (h *HTTPServer) apiUsers(w http.ResponseWriter, r *http.Request, authn *authnContext, tenant *repo.Tenant) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, fmt.Errorf("method not allowed"))
		return
	}
	if !h.requireAdmin(w, r, authn, tenant, "user.list") {
		return
	}
	var users []*repo.User
	if txErr := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
		us, err := repo.NewUsers(q).ListByTenant(r.Context(), tenant.ID)
		if err != nil {
			return err
		}
		users = us
		return nil
	}); txErr != nil {
		writeError(w, http.StatusInternalServerError, txErr)
		return
	}
	out := make([]apiUserListJSON, 0, len(users))
	for _, u := range users {
		out = append(out, apiUserListJSON{
			ID:           u.ID.String(),
			Email:        u.Email,
			DisplayName:  u.DisplayName,
			OIDCProvider: u.OIDCProvider,
			IsAdmin:      u.IsAdmin,
			CreatedAt:    u.CreatedAt,
			UpdatedAt:    u.UpdatedAt,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"users": out})
}

// apiInvitationJSON is the wire shape for /api/v1/invitations rows.
// Mint response includes the plaintext token; subsequent list reads
// omit it (we only have the bcrypt hash on disk). Status is derived
// in the renderer from accepted_at / revoked_at / expires_at — same
// pattern as PreAuthKeys.
type apiInvitationJSON struct {
	ID         string     `json:"id"`
	Email      string     `json:"email"`
	IsAdmin    bool       `json:"isAdmin,omitempty"`
	InvitedBy  string     `json:"invitedBy,omitempty"`
	CreatedAt  time.Time  `json:"createdAt"`
	ExpiresAt  time.Time  `json:"expiresAt"`
	AcceptedAt *time.Time `json:"acceptedAt,omitempty"`
	RevokedAt  *time.Time `json:"revokedAt,omitempty"`
	// Token is set only on the mint response. The plaintext is shown
	// once to the inviter, then thrown away — only the bcrypt hash
	// persists. List rows leave this empty.
	Token string `json:"token,omitempty"`
	// EmailSent reports whether the invitation email was delivered
	// to the relay. False either because SMTP is unconfigured (no-op
	// sender) or delivery failed; in both cases the admin can copy
	// Token and share it out-of-band. Set only on the mint response.
	EmailSent bool `json:"emailSent,omitempty"`
}

type apiCreateInvitationReq struct {
	Email   string `json:"email"`
	IsAdmin bool   `json:"isAdmin,omitempty"`
	TTLDays int    `json:"ttlDays,omitempty"` // optional; default 7
}

// apiCreateInvitation mints a tenant invitation. Admin-only. No email
// delivery yet — this Phase A stub stores the row and returns the
// plaintext token in the response so an admin can deliver it out-of-
// band (Slack DM, paste). SMTP integration + a /invitations/{id}/
// accept endpoint land in follow-ups.
func (h *HTTPServer) apiCreateInvitation(w http.ResponseWriter, r *http.Request, authn *authnContext, tenant *repo.Tenant) {
	if !h.requireAdmin(w, r, authn, tenant, "user.invite") {
		return
	}
	var req apiCreateInvitationReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("decode body: %w", err))
		return
	}
	if req.Email == "" {
		writeError(w, http.StatusBadRequest, fmt.Errorf("email is required"))
		return
	}
	ttl := 7
	if req.TTLDays > 0 {
		ttl = req.TTLDays
	}
	expiresAt := time.Now().Add(time.Duration(ttl) * 24 * time.Hour)

	id := uuid.New()
	plaintext, hash, err := auth.GenerateInviteToken(id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Errorf("generate token: %w", err))
		return
	}

	var invitedBy *uuid.UUID
	if authn != nil && authn.claims != nil {
		uid := authn.claims.UserID
		invitedBy = &uid
	}

	inv := &repo.UserInvitation{
		TenantID:  tenant.ID,
		Email:     req.Email,
		IsAdmin:   req.IsAdmin,
		TokenHash: hash,
		InvitedBy: invitedBy,
		ExpiresAt: expiresAt,
	}
	// Pre-assign the ID so it matches the token's embedded id; Create
	// will return the persisted row (id columns will match).
	inv.ID = id
	var created *repo.UserInvitation
	var inviterEmail string
	var createErr error
	if txErr := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
		c, err := repo.NewUserInvitations(q).Create(r.Context(), inv)
		if err != nil {
			// Duplicate active invitation surfaces as a unique-index
			// violation. Surface as 409 so the UI can render "already
			// invited" without polling. Any Create error keeps that
			// status, matching the previous handler.
			createErr = err
			return nil
		}
		created = c
		if invitedBy != nil {
			if u, ferr := repo.NewUsers(q).GetByID(r.Context(), *invitedBy); ferr == nil {
				inviterEmail = u.Email
			}
		}
		return nil
	}); txErr != nil {
		writeError(w, http.StatusInternalServerError, txErr)
		return
	}
	if createErr != nil {
		writeError(w, http.StatusConflict, fmt.Errorf("create invitation: %w", createErr))
		return
	}
	out := invitationToJSON(created)
	out.Token = plaintext

	// Best-effort email delivery. Failures don't block the response —
	// the admin always has the plaintext token in `out.Token` to copy
	// + share manually. EmailSent on the wire lets the UI render the
	// right copy ("we sent them an email" vs "copy this token").
	// SMTP stays outside the tenant tx.
	if h.mailer != nil && h.mailer.Enabled() {
		inviteURL := h.inviteLinkFor(plaintext)
		sent, err := h.mailer.SendInvitation(created.Email, inviteURL, tenant.Slug, inviterEmail)
		if err != nil {
			slog.Warn("send invitation email", "err", err, "invitation_id", created.ID, "to", created.Email)
		}
		out.EmailSent = sent
	}

	writeJSON(w, http.StatusCreated, out)
}

// inviteLinkFor builds the /invite landing URL the email body links
// to. We prefer the SMTP-specific publicURL when set; otherwise fall
// back to the OIDC base URL (single-domain deploys make them the
// same value). Locale prefix isn't applied here — the Web's
// next-intl middleware handles language detection on the visit.
func (h *HTTPServer) inviteLinkFor(token string) string {
	base := h.publicURL
	if base == "" {
		base = h.baseURL
	}
	return fmt.Sprintf("%s/invite?token=%s", strings.TrimRight(base, "/"), token)
}

// apiListInvitations returns every invitation in the tenant. Admin-
// only. Token field is empty for every row — the plaintext is gone
// after the mint response is sent.
func (h *HTTPServer) apiListInvitations(w http.ResponseWriter, r *http.Request, authn *authnContext, tenant *repo.Tenant) {
	if !h.requireAdmin(w, r, authn, tenant, "user.invite.list") {
		return
	}
	var invs []*repo.UserInvitation
	if txErr := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
		got, err := repo.NewUserInvitations(q).ListByTenant(r.Context(), tenant.ID)
		if err != nil {
			return err
		}
		invs = got
		return nil
	}); txErr != nil {
		writeError(w, http.StatusInternalServerError, txErr)
		return
	}
	out := make([]apiInvitationJSON, 0, len(invs))
	for _, inv := range invs {
		out = append(out, invitationToJSON(inv))
	}
	writeJSON(w, http.StatusOK, map[string]any{"invitations": out})
}

// apiRevokeInvitation flips a pending invitation to revoked. Admin-
// only. Idempotency: ErrNotFound from the repo means either the row
// is unknown OR it's already terminal (accepted / revoked). We
// surface that as 404 so the UI can fall back to a refetch; the
// distinction between "never existed" and "already terminal" isn't
// useful to the operator and would require an extra round-trip to
// disambiguate.
func (h *HTTPServer) apiRevokeInvitation(w http.ResponseWriter, r *http.Request, authn *authnContext, tenant *repo.Tenant, idStr string) {
	if !h.requireAdmin(w, r, authn, tenant, "user.invite.revoke") {
		return
	}
	id, err := uuid.Parse(idStr)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	// MarkRevoked's WHERE only flips pending rows. Already-accepted or
	// already-revoked rows return ErrNotFound — we surface 404 so the
	// caller refetches and sees the current state.
	var actorID uuid.UUID
	if authn != nil && authn.claims != nil {
		actorID = authn.claims.UserID
	}
	var notFound bool
	var auditEv *repo.AuditEvent
	var auditOK bool
	if txErr := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
		invs := repo.NewUserInvitations(q)
		// Cross-tenant guard: re-fetch the row and reject when it belongs
		// to a different tenant. Without this, an admin in tenant A could
		// revoke an invite in tenant B by guessing its id.
		inv, err := invs.GetByID(r.Context(), id)
		if errors.Is(err, repo.ErrNotFound) || (err == nil && inv.TenantID != tenant.ID) {
			notFound = true
			return nil
		}
		if err != nil {
			return err
		}
		if err := invs.MarkRevoked(r.Context(), id, actorID); err != nil {
			if errors.Is(err, repo.ErrNotFound) {
				notFound = true
				return nil
			}
			return err
		}
		ev := &repo.AuditEvent{
			TenantID:     &tenant.ID,
			ActorType:    "user",
			ActorID:      pointerIfNonZero(actorID),
			Action:       "user.invite.revoke",
			ResourceType: "user_invitation",
			ResourceID:   &id,
			Diff:         marshalDiffJSON(map[string]any{"email": inv.Email}),
		}
		auditEv = ev
		auditOK = insertAuditTx(r.Context(), q, ev)
		return nil
	}); txErr != nil {
		writeError(w, http.StatusInternalServerError, txErr)
		return
	}
	if notFound {
		http.NotFound(w, r)
		return
	}
	h.emitAuditHook(r.Context(), auditEv, auditOK)
	w.WriteHeader(http.StatusNoContent)
}

// pointerIfNonZero returns &id when id is non-zero, nil otherwise.
// Audit rows want NULL actor_id for dev-fallback callers (no JWT)
// rather than the zero uuid, so the activity feed doesn't render
// "actor: 00000000-..." for system-issued mutations.
func pointerIfNonZero(id uuid.UUID) *uuid.UUID {
	if id == uuid.Nil {
		return nil
	}
	return &id
}

// marshalDiffJSON is a thin wrapper around json.Marshal that drops
// the error — audit Diff is best-effort and we'd rather record a
// nil diff than fail the whole write.
func marshalDiffJSON(v map[string]any) []byte {
	b, _ := json.Marshal(v)
	return b
}

func invitationToJSON(inv *repo.UserInvitation) apiInvitationJSON {
	invitedBy := ""
	if inv.InvitedBy != nil {
		invitedBy = inv.InvitedBy.String()
	}
	return apiInvitationJSON{
		ID:         inv.ID.String(),
		Email:      inv.Email,
		IsAdmin:    inv.IsAdmin,
		InvitedBy:  invitedBy,
		CreatedAt:  inv.CreatedAt,
		ExpiresAt:  inv.ExpiresAt,
		AcceptedAt: inv.AcceptedAt,
		RevokedAt:  inv.RevokedAt,
	}
}

func (h *HTTPServer) apiOverview(w http.ResponseWriter, r *http.Request, tenant *repo.Tenant) {
	var peers []*repo.Peer
	revision := int64(0)
	var hcl string
	var hasPolicy bool
	if txErr := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
		ps, err := repo.NewPeers(q).ListByTenant(r.Context(), tenant.ID)
		if err != nil {
			return err
		}
		peers = ps
		rec, err := repo.NewPolicies(q).Get(r.Context(), tenant.ID)
		if errors.Is(err, repo.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		revision = rec.Revision
		hcl = rec.HCLSource
		hasPolicy = true
		return nil
	}); txErr != nil {
		writeError(w, http.StatusInternalServerError, txErr)
		return
	}
	online := 0
	for _, p := range peers {
		if p.Status == "online" {
			online++
		}
	}

	recommendCount := 0
	if hasPolicy {
		if parsed, err := policy.Parse("policy.hcl", hcl); err == nil {
			recommendCount = countRecommendations(r.Context(), h, tenant, parsed)
		}
	}

	writeJSON(w, http.StatusOK, apiOverviewJSON{
		TenantID:       tenant.ID.String(),
		TotalPeers:     len(peers),
		OnlinePeers:    online,
		OfflinePeers:   len(peers) - online,
		PolicyRevision: revision,
		RecommendCount: recommendCount,
	})
}

func countRecommendations(ctx context.Context, h *HTTPServer, tenant *repo.Tenant, parsed *policy.Policy) int {
	if parsed == nil {
		return 0
	}
	since := time.Now().Add(-30 * 24 * time.Hour)
	hits, _ := h.traces.RuleHitCounts(ctx, tenant.ID, since)
	chObs, _ := h.traces.RuleObservations(ctx, tenant.ID, since)
	obs := make(map[string]*recommend.RuleObservation, len(chObs))
	for id, o := range chObs {
		obs[id] = &recommend.RuleObservation{
			RuleID:    o.RuleID,
			Ports:     o.Ports,
			TotalHits: o.TotalHits,
		}
	}
	chFlows, _ := h.traces.TopDeniedFlows(ctx, tenant.ID, since, 10, 5)
	flows := make([]recommend.DeniedFlow, len(chFlows))
	for i, f := range chFlows {
		flows[i] = recommend.DeniedFlow{
			Source: f.Source, Destination: f.Destination, Port: f.Port, Hits: f.Hits,
		}
	}
	chFindings, _ := h.anomalies.RecentByTenant(ctx, tenant.ID, time.Now().Add(-24*time.Hour), 20)
	findings := make([]recommend.AnomalyFinding, len(chFindings))
	for i, f := range chFindings {
		findings[i] = recommend.AnomalyFinding{
			ID:           f.ID,
			OccurredAt:   f.OccurredAt,
			GeneratedAt:  f.GeneratedAt,
			Score:        f.Score,
			ModelVersion: f.ModelVersion,
			EventSummary: f.EventSummary,
		}
	}
	return len(recommend.UnusedRules(parsed, hits, since)) +
		len(recommend.OverPrivilegedRules(parsed, obs, since)) +
		len(recommend.BroadenNeeded(parsed, flows, since)) +
		len(recommend.Anomalies(findings, 0.6))
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

// formatPolicySources / Destinations duplicate the small renderer the
// gRPC handler uses; keeping them in this file avoids cross-package
// imports and keeps the JSON wire shape obvious.
func formatPolicySources(ms []policy.Matcher) []string {
	out := make([]string, 0, len(ms))
	for _, m := range ms {
		out = append(out, formatPolicyMatcher(m))
	}
	return out
}

func formatPolicyDestinations(ms []policy.Matcher) []string {
	out := make([]string, 0, len(ms))
	for _, m := range ms {
		out = append(out, formatPolicyMatcher(m)+":"+m.Ports.String())
	}
	return out
}

func formatPolicyMatcher(m policy.Matcher) string {
	switch m.Kind {
	case policy.MatcherWildcard:
		return "*"
	case policy.MatcherTag:
		return "tag:" + m.Name
	case policy.MatcherGroup:
		return "group:" + m.Name
	case policy.MatcherUser:
		return "user:" + m.Name
	case policy.MatcherCIDR:
		return "cidr:" + m.CIDR.String()
	default:
		return "?"
	}
}

func kindString(k recommend.Kind) string {
	switch k {
	case recommend.KindRemoveUnusedRule:
		return "REMOVE_UNUSED_RULE"
	case recommend.KindTightenOverPrivileged:
		return "TIGHTEN_OVERPRIVILEGED"
	case recommend.KindBroadenNeeded:
		return "BROADEN_NEEDED"
	case recommend.KindFlagAnomalous:
		return "FLAG_ANOMALOUS"
	default:
		return "UNKNOWN"
	}
}

// _ keeps uuid imported (used elsewhere if api.go grows). Removed once
// uuid is referenced directly in this file.
var _ uuid.UUID

// --- API tokens (§4 P2) ----------------------------------------------

// apiAPITokenListJSON is the list/get response shape. No secret —
// once minted, the plaintext is gone forever (DB stores only a
// bcrypt hash). Status is derived in the renderer from revokedAt
// + expiresAt; the controller forwards raw columns rather than
// committing to a status enum on the wire.
type apiAPITokenListJSON struct {
	ID          string     `json:"id"`
	Name        string     `json:"name"`
	Description string     `json:"description,omitempty"`
	Scope       string     `json:"scope"`
	CreatedAt   time.Time  `json:"createdAt"`
	ExpiresAt   *time.Time `json:"expiresAt,omitempty"`
	RevokedAt   *time.Time `json:"revokedAt,omitempty"`
	LastUsedAt  *time.Time `json:"lastUsedAt,omitempty"`
}

// apiAPITokenMintResponse adds the plaintext on the mint
// response. Same convention as pre-auth-keys: the secret leaks
// once here and never again.
type apiAPITokenMintResponse struct {
	apiAPITokenListJSON
	Token string `json:"token"`
}

func apiTokenToListJSON(t *repo.APIToken) apiAPITokenListJSON {
	return apiAPITokenListJSON{
		ID:          t.ID.String(),
		Name:        t.Name,
		Description: t.Description,
		Scope:       t.Scope,
		CreatedAt:   t.CreatedAt,
		ExpiresAt:   t.ExpiresAt,
		RevokedAt:   t.RevokedAt,
		LastUsedAt:  t.LastUsedAt,
	}
}

// apiMintAPITokenReq is the wire shape for POST /api/v1/api-tokens.
// expiresAt is optional; absent ⇒ never expires (rotate via
// revoke + re-mint, same convention as webhooks).
type apiMintAPITokenReq struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// Scope is "admin" (default, full tenant-admin) or "read-only"
	// (reads only — audit M-4). Absent ⇒ admin, for backward compat.
	Scope     string     `json:"scope,omitempty"`
	ExpiresAt *time.Time `json:"expiresAt,omitempty"`
}

// apiMintAPIToken creates a new token and returns the plaintext
// exactly once. Admin-only. The plaintext format is documented at
// auth.APITokenPrefix.
func (h *HTTPServer) apiMintAPIToken(w http.ResponseWriter, r *http.Request, authn *authnContext, tenant *repo.Tenant) {
	if !h.requireAdmin(w, r, authn, tenant, "api_tokens.create") {
		return
	}
	var req apiMintAPITokenReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("decode body: %w", err))
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		writeError(w, http.StatusBadRequest, errors.New("name is required"))
		return
	}
	// Length cap matches the existing pre-auth-key + webhook
	// description fields — long enough for "github-actions runner
	// for repo/branch X", short enough to render in a table.
	if len(req.Name) > 200 {
		writeError(w, http.StatusBadRequest, errors.New("name exceeds 200 chars"))
		return
	}
	scope := req.Scope
	if scope == "" {
		scope = repo.APITokenScopeAdmin // default preserves v1 behavior
	}
	if !repo.ValidAPITokenScope(scope) {
		writeError(w, http.StatusBadRequest, fmt.Errorf("invalid scope %q (want %q or %q)",
			req.Scope, repo.APITokenScopeAdmin, repo.APITokenScopeReadOnly))
		return
	}
	id := uuid.New()
	plaintext, hash, err := auth.GenerateAPIToken(id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Errorf("mint token: %w", err))
		return
	}
	var created *repo.APIToken
	var auditEv *repo.AuditEvent
	var auditOK bool
	if txErr := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
		c, err := repo.NewAPITokens(q).Insert(r.Context(), &repo.APIToken{
			ID:          id,
			TenantID:    tenant.ID,
			Name:        strings.TrimSpace(req.Name),
			Description: req.Description,
			SecretHash:  hash,
			Scope:       scope,
			ExpiresAt:   req.ExpiresAt,
			CreatedBy:   authnActorID(authn),
		})
		if err != nil {
			return fmt.Errorf("persist token: %w", err)
		}
		created = c
		ev := &repo.AuditEvent{
			TenantID:     &tenant.ID,
			ActorType:    authnActorType(authn),
			ActorID:      authnActorID(authn),
			Action:       "api_token.create",
			ResourceType: "api_token",
			ResourceID:   &c.ID,
			Diff:         marshalDiff(map[string]any{"name": c.Name}),
		}
		auditEv = ev
		auditOK = insertAuditTx(r.Context(), q, ev)
		return nil
	}); txErr != nil {
		writeError(w, http.StatusInternalServerError, txErr)
		return
	}
	h.emitAuditHook(r.Context(), auditEv, auditOK)
	writeJSON(w, http.StatusCreated, apiAPITokenMintResponse{
		apiAPITokenListJSON: apiTokenToListJSON(created),
		Token:               plaintext,
	})
}

// apiListAPITokens lists every token row for the tenant. Admin-
// only. The bcrypt hash never leaves the controller.
func (h *HTTPServer) apiListAPITokens(w http.ResponseWriter, r *http.Request, authn *authnContext, tenant *repo.Tenant) {
	if !h.requireAdmin(w, r, authn, tenant, "api_tokens.list") {
		return
	}
	var rows []*repo.APIToken
	if txErr := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
		rs, err := repo.NewAPITokens(q).ListByTenant(r.Context(), tenant.ID)
		if err != nil {
			return err
		}
		rows = rs
		return nil
	}); txErr != nil {
		writeError(w, http.StatusInternalServerError, txErr)
		return
	}
	out := make([]apiAPITokenListJSON, 0, len(rows))
	for _, t := range rows {
		out = append(out, apiTokenToListJSON(t))
	}
	writeJSON(w, http.StatusOK, map[string]any{"tokens": out})
}

// apiRevokeAPIToken flips revoked_at = now() on the row. Admin-
// only; tenant-scoped (a token id from another tenant resolves
// to 404 before the revoke runs). Idempotent: re-revoke returns
// 204 like the first revoke.
func (h *HTTPServer) apiRevokeAPIToken(w http.ResponseWriter, r *http.Request, authn *authnContext, tenant *repo.Tenant, idStr string) {
	if !h.requireAdmin(w, r, authn, tenant, "api_tokens.revoke") {
		return
	}
	id, err := uuid.Parse(idStr)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	var notFound bool
	var auditEv *repo.AuditEvent
	var auditOK bool
	if txErr := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
		at := repo.NewAPITokens(q)
		current, err := at.GetByID(r.Context(), id)
		if errors.Is(err, repo.ErrNotFound) || (current != nil && current.TenantID != tenant.ID) {
			notFound = true
			return nil
		}
		if err != nil {
			return err
		}
		if err := at.Revoke(r.Context(), id); err != nil && !errors.Is(err, repo.ErrNotFound) {
			return err
		}
		ev := &repo.AuditEvent{
			TenantID:     &tenant.ID,
			ActorType:    authnActorType(authn),
			ActorID:      authnActorID(authn),
			Action:       "api_token.revoke",
			ResourceType: "api_token",
			ResourceID:   &id,
			Diff:         marshalDiff(map[string]any{"name": current.Name}),
		}
		auditEv = ev
		auditOK = insertAuditTx(r.Context(), q, ev)
		return nil
	}); txErr != nil {
		writeError(w, http.StatusInternalServerError, txErr)
		return
	}
	if notFound {
		http.NotFound(w, r)
		return
	}
	h.emitAuditHook(r.Context(), auditEv, auditOK)
	w.WriteHeader(http.StatusNoContent)
}

// --- webhook subscriptions (§4 P2) -----------------------------------

// apiWebhookJSON is the list/get response shape. Secret is
// deliberately NOT included; it's surfaced only by the create
// response, matching the pre-auth-key "shown once" convention.
type apiWebhookJSON struct {
	ID          string    `json:"id"`
	URL         string    `json:"url"`
	EventTypes  []string  `json:"eventTypes"`
	Description string    `json:"description,omitempty"`
	Active      bool      `json:"active"`
	CreatedAt   time.Time `json:"createdAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

// apiWebhookCreateResponse extends apiWebhookJSON with the
// plaintext secret. Returned only from POST /api/v1/webhooks so
// the operator can copy it into the receiver's verification
// config — it never re-appears on subsequent list/get reads.
type apiWebhookCreateResponse struct {
	apiWebhookJSON
	Secret string `json:"secret"`
}

func webhookToJSON(w *repo.WebhookSubscription) apiWebhookJSON {
	types := w.EventTypes
	if types == nil {
		types = []string{}
	}
	return apiWebhookJSON{
		ID:          w.ID.String(),
		URL:         w.URL,
		EventTypes:  types,
		Description: w.Description,
		Active:      w.Active,
		CreatedAt:   w.CreatedAt,
		UpdatedAt:   w.UpdatedAt,
	}
}

// apiCreateWebhookReq is the wire shape for POST /api/v1/webhooks.
// eventTypes is optional: empty / omitted ⇒ subscribe to every
// audited event in the tenant. Each entry must be either an exact
// action ("peer.register") or a prefix terminated with a dot
// ("peer.") — the publisher's matching rule.
type apiCreateWebhookReq struct {
	URL         string   `json:"url"`
	EventTypes  []string `json:"eventTypes,omitempty"`
	Description string   `json:"description,omitempty"`
}

// apiCreateWebhook mints a fresh subscription. Generates a 32-byte
// secret server-side and surfaces it in the response exactly once.
// Admin-only.
func (h *HTTPServer) apiCreateWebhook(w http.ResponseWriter, r *http.Request, authn *authnContext, tenant *repo.Tenant) {
	if !h.requireAdmin(w, r, authn, tenant, "webhooks.create") {
		return
	}
	var req apiCreateWebhookReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("decode body: %w", err))
		return
	}
	if !isValidWebhookURL(req.URL) {
		writeError(w, http.StatusBadRequest, errors.New("url must be a valid http or https URL"))
		return
	}
	if err := validateEventTypes(req.EventTypes); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	secret, err := newWebhookSecret()
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Errorf("mint secret: %w", err))
		return
	}
	var createdBy *uuid.UUID
	if authn != nil && authn.claims != nil {
		uid := authn.claims.UserID
		createdBy = &uid
	}
	var created *repo.WebhookSubscription
	var auditEv *repo.AuditEvent
	var auditOK bool
	if txErr := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
		c, err := repo.NewWebhooks(q).Create(r.Context(), &repo.WebhookSubscription{
			TenantID:    tenant.ID,
			URL:         req.URL,
			Secret:      secret,
			EventTypes:  req.EventTypes,
			Description: req.Description,
			Active:      true,
			CreatedBy:   createdBy,
		})
		if err != nil {
			return fmt.Errorf("create webhook: %w", err)
		}
		created = c
		ev := &repo.AuditEvent{
			TenantID:     &tenant.ID,
			ActorType:    authnActorType(authn),
			ActorID:      authnActorID(authn),
			Action:       "webhook.create",
			ResourceType: "webhook",
			ResourceID:   &c.ID,
			Diff: marshalDiff(map[string]any{
				"url":         c.URL,
				"event_types": c.EventTypes,
			}),
		}
		auditEv = ev
		auditOK = insertAuditTx(r.Context(), q, ev)
		return nil
	}); txErr != nil {
		writeError(w, http.StatusInternalServerError, txErr)
		return
	}
	// Hook runs after commit so the publisher's pool read of
	// webhook_subscriptions can see this row.
	h.emitAuditHook(r.Context(), auditEv, auditOK)
	writeJSON(w, http.StatusCreated, apiWebhookCreateResponse{
		apiWebhookJSON: webhookToJSON(created),
		Secret:         secret,
	})
}

// apiListWebhooks lists tenant subscriptions. Admin-only; the
// response carries every column EXCEPT secret.
func (h *HTTPServer) apiListWebhooks(w http.ResponseWriter, r *http.Request, authn *authnContext, tenant *repo.Tenant) {
	if !h.requireAdmin(w, r, authn, tenant, "webhooks.list") {
		return
	}
	var subs []*repo.WebhookSubscription
	if txErr := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
		s, err := repo.NewWebhooks(q).ListByTenant(r.Context(), tenant.ID)
		if err != nil {
			return err
		}
		subs = s
		return nil
	}); txErr != nil {
		writeError(w, http.StatusInternalServerError, txErr)
		return
	}
	out := make([]apiWebhookJSON, 0, len(subs))
	for _, s := range subs {
		out = append(out, webhookToJSON(s))
	}
	writeJSON(w, http.StatusOK, map[string]any{"webhooks": out})
}

// apiPatchWebhookReq is the partial-update shape. Each pointer
// field is optional; nil = leave that column unchanged.
type apiPatchWebhookReq struct {
	URL         *string   `json:"url,omitempty"`
	EventTypes  *[]string `json:"eventTypes,omitempty"`
	Description *string   `json:"description,omitempty"`
	Active      *bool     `json:"active,omitempty"`
}

// apiPatchWebhook applies a partial update. Admin-only. Tenant-
// scoped: a webhook owned by another tenant resolves to 404 before
// any update runs.
func (h *HTTPServer) apiPatchWebhook(w http.ResponseWriter, r *http.Request, authn *authnContext, tenant *repo.Tenant, idStr string) {
	if !h.requireAdmin(w, r, authn, tenant, "webhooks.update") {
		return
	}
	id, err := uuid.Parse(idStr)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	var req apiPatchWebhookReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("decode body: %w", err))
		return
	}
	if req.URL != nil && !isValidWebhookURL(*req.URL) {
		writeError(w, http.StatusBadRequest, errors.New("url must be a valid http or https URL"))
		return
	}
	if req.EventTypes != nil {
		if err := validateEventTypes(*req.EventTypes); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
	}
	var updated *repo.WebhookSubscription
	var notFound bool
	var auditEv *repo.AuditEvent
	var auditOK bool
	if txErr := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
		wh := repo.NewWebhooks(q)
		current, err := wh.GetByID(r.Context(), id)
		if errors.Is(err, repo.ErrNotFound) || (current != nil && current.TenantID != tenant.ID) {
			notFound = true
			return nil
		}
		if err != nil {
			return err
		}
		u, err := wh.Update(r.Context(), id, repo.WebhookPatch{
			URL:         req.URL,
			EventTypes:  req.EventTypes,
			Description: req.Description,
			Active:      req.Active,
		})
		if errors.Is(err, repo.ErrNotFound) {
			notFound = true
			return nil
		}
		if err != nil {
			return err
		}
		updated = u
		ev := &repo.AuditEvent{
			TenantID:     &tenant.ID,
			ActorType:    authnActorType(authn),
			ActorID:      authnActorID(authn),
			Action:       "webhook.update",
			ResourceType: "webhook",
			ResourceID:   &id,
			Diff: marshalDiff(map[string]any{
				"url":         u.URL,
				"event_types": u.EventTypes,
				"active":      u.Active,
			}),
		}
		auditEv = ev
		auditOK = insertAuditTx(r.Context(), q, ev)
		return nil
	}); txErr != nil {
		writeError(w, http.StatusInternalServerError, txErr)
		return
	}
	if notFound {
		http.NotFound(w, r)
		return
	}
	h.emitAuditHook(r.Context(), auditEv, auditOK)
	writeJSON(w, http.StatusOK, webhookToJSON(updated))
}

// apiDeleteWebhook removes a subscription. Admin-only; idempotent
// (404 surfaces only when the id was never present in this tenant).
func (h *HTTPServer) apiDeleteWebhook(w http.ResponseWriter, r *http.Request, authn *authnContext, tenant *repo.Tenant, idStr string) {
	if !h.requireAdmin(w, r, authn, tenant, "webhooks.delete") {
		return
	}
	id, err := uuid.Parse(idStr)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	var notFound bool
	var auditEv *repo.AuditEvent
	var auditOK bool
	if txErr := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
		wh := repo.NewWebhooks(q)
		current, err := wh.GetByID(r.Context(), id)
		if errors.Is(err, repo.ErrNotFound) {
			return nil // already gone — DELETE is idempotent (204)
		}
		if err != nil {
			return err
		}
		if current.TenantID != tenant.ID {
			notFound = true
			return nil
		}
		if err := wh.Delete(r.Context(), id); err != nil {
			return err
		}
		ev := &repo.AuditEvent{
			TenantID:     &tenant.ID,
			ActorType:    authnActorType(authn),
			ActorID:      authnActorID(authn),
			Action:       "webhook.delete",
			ResourceType: "webhook",
			ResourceID:   &id,
			Diff:         marshalDiff(map[string]any{"url": current.URL}),
		}
		auditEv = ev
		auditOK = insertAuditTx(r.Context(), q, ev)
		return nil
	}); txErr != nil {
		writeError(w, http.StatusInternalServerError, txErr)
		return
	}
	if notFound {
		http.NotFound(w, r)
		return
	}
	h.emitAuditHook(r.Context(), auditEv, auditOK)
	w.WriteHeader(http.StatusNoContent)
}

// isValidWebhookURL is the URL gate — http:// or https://, host
// present, no fragment. Webhook receivers are operator-controlled
// endpoints; we don't restrict to public DNS (self-hosted may want
// to POST to an internal hostname), but we do reject obvious typos
// (no scheme, empty host) and non-http schemes.
func isValidWebhookURL(raw string) bool {
	if raw == "" {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	if u.Host == "" {
		return false
	}
	return true
}

// validateEventTypes enforces the publisher's matching grammar:
// each entry is either an exact action string ("peer.register")
// or a prefix terminated with a dot ("peer."). Empty entries +
// duplicates + whitespace-only entries are rejected loudly at the
// API edge rather than silently dropped at the publisher.
func validateEventTypes(types []string) error {
	seen := make(map[string]bool, len(types))
	for _, t := range types {
		if t == "" || strings.TrimSpace(t) != t {
			return fmt.Errorf("event_types: empty or whitespace-padded entry %q", t)
		}
		if seen[t] {
			return fmt.Errorf("event_types: duplicate entry %q", t)
		}
		seen[t] = true
	}
	return nil
}

// newWebhookSecret mints a fresh 32-byte secret encoded as
// base64-url-no-padding. The output length (43 chars) is short
// enough to copy-paste into a receiver's config without
// truncation surprises.
func newWebhookSecret() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// authnActorType returns the actor type to record on an audit
// row. user when authn carries claims, system otherwise.
func authnActorType(a *authnContext) string {
	if a != nil && a.claims != nil {
		return "user"
	}
	return "system"
}

// authnActorID returns the user UUID when authn carries claims,
// nil otherwise — same shape AuditEvent.ActorID expects.
func authnActorID(a *authnContext) *uuid.UUID {
	if a != nil && a.claims != nil {
		uid := a.claims.UserID
		return &uid
	}
	return nil
}

// apiTestWebhookResponse is the wire shape for POST
// /api/v1/webhooks/{id}/test. Always returns 200 (the operation
// itself succeeded — we ran the probe); the outcome is in the
// body. Receiver-side failures (non-2xx, connection refused) are
// information for the operator, not a controller error.
type apiTestWebhookResponse struct {
	// Delivered is true when the receiver returned a 2xx. False
	// for any other outcome — transport error, 4xx, 5xx.
	Delivered bool `json:"delivered"`
	// Status is the receiver's HTTP status code. 0 when the
	// request never completed (transport-level failure).
	Status int `json:"status"`
	// Error carries the transport-level error string when
	// Delivered=false and Status=0. Empty otherwise — receiver-
	// reported non-2xx status doesn't surface here because the
	// status field already carries the signal.
	Error string `json:"error,omitempty"`
}

// apiTestWebhook fires a synthetic delivery to the subscription.
// Admin-only. Synchronous: one POST, no retry, the receiver's
// status is reported in the response body so the UI can show
// immediate yes/no feedback. Distinct from the production delivery
// path which buffers + retries — the test wants determinism over
// resilience.
func (h *HTTPServer) apiTestWebhook(w http.ResponseWriter, r *http.Request, authn *authnContext, tenant *repo.Tenant, idStr string) {
	if !h.requireAdmin(w, r, authn, tenant, "webhooks.test") {
		return
	}
	id, err := uuid.Parse(idStr)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	var sub *repo.WebhookSubscription
	var notFound bool
	if txErr := db.WithTenant(r.Context(), h.pool, tenant.ID, func(q db.Querier) error {
		s, err := repo.NewWebhooks(q).GetByID(r.Context(), id)
		if errors.Is(err, repo.ErrNotFound) || (s != nil && s.TenantID != tenant.ID) {
			notFound = true
			return nil
		}
		if err != nil {
			return err
		}
		sub = s
		return nil
	}); txErr != nil {
		writeError(w, http.StatusInternalServerError, txErr)
		return
	}
	if notFound {
		http.NotFound(w, r)
		return
	}
	if h.publisher == nil {
		writeError(w, http.StatusServiceUnavailable, errors.New("webhook publisher not configured"))
		return
	}
	status, derr := h.publisher.TestDeliver(r.Context(), sub)
	resp := apiTestWebhookResponse{Status: status}
	switch {
	case derr != nil:
		resp.Error = derr.Error()
	case status >= 200 && status < 300:
		resp.Delivered = true
	}
	writeJSON(w, http.StatusOK, resp)
}

// insertAuditTx writes an audit row inside an open WithTenant
// transaction. The insert runs in a savepoint: Postgres aborts the
// whole transaction if a statement fails, even when the caller
// ignores the error, and a failed audit must not roll back the
// user-facing write. Returns true when the row was inserted.
//
// The webhook hook is NOT fired here. Insert's hook would run before
// the outer tx commits, so the publisher could miss a row that isn't
// visible yet (webhook.create). Callers invoke emitAuditHook after
// WithTenant returns nil.
func insertAuditTx(ctx context.Context, q db.Querier, ev *repo.AuditEvent) bool {
	if q == nil || ev == nil {
		return false
	}
	sp, err := q.Begin(ctx)
	if err != nil {
		slog.Warn("audit savepoint begin failed", "action", ev.Action, "err", err)
		return false
	}
	if err := repo.NewAuditLogs(sp).Insert(ctx, ev); err != nil {
		_ = sp.Rollback(ctx)
		slog.Warn("audit insert failed", "action", ev.Action, "err", err)
		return false
	}
	if err := sp.Commit(ctx); err != nil {
		_ = sp.Rollback(ctx)
		slog.Warn("audit savepoint commit failed", "action", ev.Action, "err", err)
		return false
	}
	return true
}

// emitAuditHook fans an audit event out to webhook subscriptions.
// Call only after the enclosing WithTenant has committed — the
// publisher reads webhook_subscriptions on the pool, not on q.
func (h *HTTPServer) emitAuditHook(ctx context.Context, ev *repo.AuditEvent, inserted bool) {
	if !inserted || ev == nil || h == nil || h.publisher == nil {
		return
	}
	h.publisher.Hook(ctx, ev)
}
