// SPDX-License-Identifier: AGPL-3.0-or-later

package handlers

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"time"

	"github.com/google/uuid"
	"github.com/hanfour/bamboo/apps/controller/internal/auth"
	"github.com/hanfour/bamboo/apps/controller/internal/db"
	"github.com/hanfour/bamboo/apps/controller/internal/db/repo"
	"github.com/hanfour/bamboo/apps/controller/internal/events"
	"github.com/hanfour/bamboo/apps/controller/internal/ipalloc"
	"github.com/hanfour/bamboo/apps/controller/internal/nat64"
	"github.com/hanfour/bamboo/apps/controller/internal/operate"
	"github.com/hanfour/bamboo/apps/controller/internal/policy"
	bamboov1 "github.com/hanfour/bamboo/proto/gen/go/bamboo/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// CoordinatorHandler implements bamboov1.CoordinatorServiceServer.
type CoordinatorHandler struct {
	bamboov1.UnimplementedCoordinatorServiceServer

	tenants  *repo.Tenants
	users    *repo.Users
	peers    *repo.Peers
	relays   *repo.Relays
	audits   *repo.AuditLogs
	policies *repo.Policies
	auth     *AuthHandler
	bus      *events.Bus
	ops      *operate.Hub
	// pool opens per-request WithTenant transactions for tenant-scoped
	// tables so the RLS backstop (ADR-0014) sees app.tenant_id.
	// tenants and relay_servers are not RLS-scoped and stay on the pool.
	pool *db.Pool
	// peerRefresh coalesces the PolicyChanged follow-ups of peer
	// membership events (publishPeerEvent). Stopped by Close.
	peerRefresh *peerRefreshCoalescer
	// requireAuth mirrors HTTPServer.requireAuth. When true, Register
	// rejects callers that present neither a pre-auth-key credential
	// nor a bearer-token credential — the x-tenant-slug metadata
	// fallback is no longer enough. Default false keeps dev / local
	// workflows working. Wired from cfg.Auth.RequireAuth via
	// SetRequireAuth.
	requireAuth bool
}

// ApprovePeer flips a pending peer into approved and publishes a
// PeerAdded event so other peers' WatchPeers streams pick it up.
// Returns the post-update peer for caller convenience (HTTP layer
// wants to return the row in the response). Returns repo.ErrNotFound
// if the peer doesn't exist; returns nil + (changed=false) when the
// row was already in the approved state — the caller treats that as
// a successful idempotent no-op.
//
// Visibility contract (issue #133): only this method (and Register's
// auto-approve path) publishes PeerAdded for a peer that the rest of
// the tenant should now see. Without this, an admin clicking
// "approve" in the UI would update the DB but other peers' WG configs
// would lag until their next Register / Heartbeat poll round-tripped
// the change.
func (h *CoordinatorHandler) ApprovePeer(ctx context.Context, peerID uuid.UUID, adminUserID *uuid.UUID) (peer *repo.Peer, changed bool, err error) {
	current, err := h.loadPeerForMutation(ctx, peerID)
	if err != nil {
		return nil, false, err
	}
	var (
		rows    int64
		updated *repo.Peer
	)
	err = db.WithTenant(ctx, h.pool, current.TenantID, func(q db.Querier) error {
		peers := repo.NewPeers(q)
		n, aerr := peers.Approve(ctx, peerID, adminUserID)
		if aerr != nil {
			return aerr
		}
		rows = n
		u, gerr := peers.GetByID(ctx, peerID)
		if gerr != nil {
			return gerr
		}
		updated = u
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	if rows == 0 {
		// Idempotent path — peer was already approved (or in a
		// terminal state). No event to publish.
		return updated, false, nil
	}
	h.publishPeerEvent(ctx, updated.TenantID, &bamboov1.WatchPeersEvent{
		Event: &bamboov1.WatchPeersEvent_PeerAdded{
			PeerAdded: &bamboov1.PeerAdded{Peer: toProtoPeer(updated)},
		},
	})
	return updated, true, nil
}

// RejectPeer flips a pending peer into rejected. No bus event fires —
// the peer was never visible to other peers and shouldn't be on
// reject. Returns repo.ErrNotFound if the peer doesn't exist; returns
// (updated, changed=false) when the row was already rejected.
func (h *CoordinatorHandler) RejectPeer(ctx context.Context, peerID uuid.UUID, adminUserID *uuid.UUID) (peer *repo.Peer, changed bool, err error) {
	current, err := h.loadPeerForMutation(ctx, peerID)
	if err != nil {
		return nil, false, err
	}
	var (
		rows    int64
		updated *repo.Peer
	)
	err = db.WithTenant(ctx, h.pool, current.TenantID, func(q db.Querier) error {
		peers := repo.NewPeers(q)
		n, rerr := peers.Reject(ctx, peerID, adminUserID)
		if rerr != nil {
			return rerr
		}
		rows = n
		u, gerr := peers.GetByID(ctx, peerID)
		if gerr != nil {
			return gerr
		}
		updated = u
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return updated, rows > 0, nil
}

// SetPeerStatus writes the data-plane liveness column (online /
// offline / disabled) and publishes a WatchPeers event so already-
// subscribed peers react without waiting for the next Register cycle
// (~30s heartbeat tick today). Mirrors the encapsulation pattern used
// by ApprovePeer.
//
// Event mapping:
//   - any → "disabled": PeerRemoved. Disabled is the only state that
//     removes a peer from other peers' WG configs (Register filter is
//     authoritative; see #161). Subscribers drop the peer immediately.
//   - "disabled" → online/offline: PeerAdded. The peer was invisible
//     to other peers while disabled; now it should be added back.
//   - online ↔ offline: PeerUpdated. Cosmetic for the UI's reachability
//     indicator; doesn't change anyone's WG config but the watch stream
//     is the canonical notification path so we publish for parity with
//     how heartbeat-driven last_seen ticks flow today.
//
// Idempotent: if old == new, no DB write, no event published. Returns
// the post-update peer row (or pre-update row when no change happened
// so the caller can still echo a stable response shape).
func (h *CoordinatorHandler) SetPeerStatus(ctx context.Context, peerID uuid.UUID, newStatus string) (peer *repo.Peer, changed bool, err error) {
	current, err := h.loadPeerForMutation(ctx, peerID)
	if err != nil {
		return nil, false, err
	}
	if current.Status == newStatus {
		return current, false, nil
	}
	var (
		updated   *repo.Peer
		bumpedRev int64
	)
	err = db.WithTenant(ctx, h.pool, current.TenantID, func(q db.Querier) error {
		peers := repo.NewPeers(q)
		if _, serr := peers.SetStatus(ctx, peerID, newStatus); serr != nil {
			return serr
		}
		u, gerr := peers.GetByID(ctx, peerID)
		if gerr != nil {
			return gerr
		}
		updated = u
		rev, berr := bumpIfIngressLivenessChangedTx(ctx, q, current, newStatus)
		bumpedRev = rev
		return berr
	})
	if err != nil {
		return nil, false, err
	}
	if bumpedRev > 0 {
		h.publishPolicyChanged(updated.TenantID, bumpedRev)
	}

	var event *bamboov1.WatchPeersEvent
	switch {
	case newStatus == "disabled":
		event = &bamboov1.WatchPeersEvent{
			Event: &bamboov1.WatchPeersEvent_PeerRemoved{
				PeerRemoved: &bamboov1.PeerRemoved{PeerId: peerID.String()},
			},
		}
	case current.Status == "disabled":
		// Only publish if the peer is also approved — a pending peer
		// being un-disabled stays invisible to other peers (Register's
		// approval filter excludes it). PeerAdded for a pending peer
		// would mislead subscribers into adding a peer the next
		// register would filter back out.
		if updated.ApprovalStatus == "approved" {
			event = &bamboov1.WatchPeersEvent{
				Event: &bamboov1.WatchPeersEvent_PeerAdded{
					PeerAdded: &bamboov1.PeerAdded{Peer: toProtoPeer(updated)},
				},
			}
		}
	default:
		// Cosmetic transition (online ↔ offline). Only publish for
		// approved peers — pending/rejected aren't visible regardless.
		if updated.ApprovalStatus == "approved" {
			event = &bamboov1.WatchPeersEvent{
				Event: &bamboov1.WatchPeersEvent_PeerUpdated{
					PeerUpdated: &bamboov1.PeerUpdated{Peer: toProtoPeer(updated)},
				},
			}
		}
	}
	if event != nil {
		h.publishPeerEvent(ctx, updated.TenantID, event)
	}
	return updated, true, nil
}

// PublishPeerUpdatedIfVisible publishes a PeerUpdated event on the
// WatchPeers stream IF the peer is currently visible to other peers
// (approved + not disabled). No-op for invisible peers — they aren't
// in any subscriber's WG config, and emitting PeerUpdated would
// mislead clients into adding a peer the next Register response
// would then filter out.
//
// Used by HTTP PATCH for hostname / dnsName / tags changes that
// don't transition status (status transitions have their own event
// via SetPeerStatus and shouldn't double-emit).
func (h *CoordinatorHandler) PublishPeerUpdatedIfVisible(ctx context.Context, tenantID uuid.UUID, peer *repo.Peer) {
	if peer.ApprovalStatus != "approved" {
		return
	}
	if peer.Status == "disabled" {
		return
	}
	h.publishPeerEvent(ctx, tenantID, &bamboov1.WatchPeersEvent{
		Event: &bamboov1.WatchPeersEvent_PeerUpdated{
			PeerUpdated: &bamboov1.PeerUpdated{Peer: toProtoPeer(peer)},
		},
	})
}

// PublishPeerRemoved tells a tenant's connected devices that a peer is
// no longer part of the mesh, so they drop its key now instead of at
// their next full refresh. Disabling a peer says so through
// SetPeerStatus; deleting one goes through here.
func (h *CoordinatorHandler) PublishPeerRemoved(ctx context.Context, tenantID, peerID uuid.UUID) {
	h.publishPeerEvent(ctx, tenantID, &bamboov1.WatchPeersEvent{
		Event: &bamboov1.WatchPeersEvent_PeerRemoved{
			PeerRemoved: &bamboov1.PeerRemoved{PeerId: peerID.String()},
		},
	})
}

// publishPeerEvent is the single publisher for peer membership events.
// PeerAdded and PeerUpdated carry no AllowedIps (the bus is tenant-wide
// and AllowedIps differ per recipient), and a client enforcing ACLs
// (policy revision > 0) reads a peer without AllowedIps as denied. So the
// event schedules a PolicyChanged follow-up and clients re-register for
// fresh AllowedIps. Follow-ups are coalesced per tenant (one per window,
// trailing edge, revision read at send time, none at revision 0, where
// clients fall back to the peer's /32). No bump is needed: the CLI daemon
// and the Apple clients re-register on any PolicyChanged regardless of
// its revision.
func (h *CoordinatorHandler) publishPeerEvent(_ context.Context, tenantID uuid.UUID, event *bamboov1.WatchPeersEvent) {
	h.bus.Publish(tenantID, event)
	if event.GetPeerAdded() == nil && event.GetPeerUpdated() == nil {
		return
	}
	h.peerRefresh.Schedule(tenantID)
}

// refreshRevision reads the revision for a coalesced follow-up; it runs
// on a timer, outside any request context.
func (h *CoordinatorHandler) refreshRevision(tenantID uuid.UUID) int64 {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return h.policyRevision(ctx, tenantID)
}

func (h *CoordinatorHandler) publishPolicyChanged(tenantID uuid.UUID, rev int64) {
	h.bus.Publish(tenantID, &bamboov1.WatchPeersEvent{
		Event: &bamboov1.WatchPeersEvent_PolicyChanged{
			PolicyChanged: &bamboov1.PolicyChanged{PolicyRevision: rev},
		},
	})
}

// policyRevision returns the tenant's policy revision; 0 when no row
// exists or the lookup fails (the pre-existing, non-enforcing view).
func (h *CoordinatorHandler) policyRevision(ctx context.Context, tenantID uuid.UUID) int64 {
	var rev int64
	err := db.WithTenant(ctx, h.pool, tenantID, func(q db.Querier) error {
		rec, gerr := repo.NewPolicies(q).Get(ctx, tenantID)
		if gerr != nil {
			return gerr
		}
		rev = rec.Revision
		return nil
	})
	if err != nil && !errors.Is(err, repo.ErrNotFound) {
		slog.Warn("load policy revision for peer event", "tenant_id", tenantID, "err", err)
	}
	return rev
}

// PublishRelaysChanged broadcasts the fresh eligible-relay list to
// every active WatchPeers subscriber across every tenant (§4 P2
// multi-relay stage 4a). Relays are tenant-agnostic shared
// infrastructure (the relay_servers table has no tenant_id column),
// so PublishAll is the right routing primitive instead of looping
// per tenant.
//
// Called from the health-check reaper when a probe sweep flipped at
// least one relay's eligibility, and from the admin REST relay-create
// path so a brand-new relay reaches clients in seconds rather than
// at the next 30s health sweep.
func (h *CoordinatorHandler) PublishRelaysChanged(servers []*bamboov1.RelayServer) {
	h.bus.PublishAll(&bamboov1.WatchPeersEvent{
		Event: &bamboov1.WatchPeersEvent_RelaysChanged{
			RelaysChanged: &bamboov1.RelaysChanged{RelayServers: servers},
		},
	})
}

// BumpPolicyRevision increments the tenant's policy_revision and
// publishes a PolicyChanged event so subscribed WatchPeers streams
// re-pull their per-peer allowed_ips. Used by admin actions that
// change the effective wire-layer view without touching ACL HCL —
// approving subnet routes (#136), flipping the exit-node bit (#137),
// and similar (closes #170).
//
// Both legs are needed:
//   - The DB bump is what makes Heartbeat see CurrentPolicyRevision !=
//     KnownPolicyRevision on the next tick, so peers that aren't
//     currently subscribed to WatchPeers (cold-reconnect window) still
//     pick up the change within one heartbeat interval.
//   - The bus publish is what lets currently-subscribed peers refresh
//     immediately without waiting for the heartbeat backstop.
//
// Bump failure is returned to the caller — the route/exit-node DB
// write already committed, so the safe behaviour is to surface the
// error and let the operator retry rather than silently leave peers
// stale.
func (h *CoordinatorHandler) BumpPolicyRevision(ctx context.Context, tenantID uuid.UUID) (int64, error) {
	var rev int64
	err := db.WithTenant(ctx, h.pool, tenantID, func(q db.Querier) error {
		r, berr := repo.NewPolicies(q).Bump(ctx, tenantID)
		if berr != nil {
			return berr
		}
		rev = r
		return nil
	})
	if err != nil {
		return 0, err
	}
	h.bus.Publish(tenantID, &bamboov1.WatchPeersEvent{
		Event: &bamboov1.WatchPeersEvent_PolicyChanged{
			PolicyChanged: &bamboov1.PolicyChanged{PolicyRevision: rev},
		},
	})
	return rev, nil
}

// ReconcileNAT64Egress is one sweep of one tenant for the C3 reaper: it
// marks any newly-stale approved egress unhealthy/'stale', recomputes the
// selected (lowest-UUID eligible) egress, and — if that selection differs
// from prevSelected — bumps the tenant policy revision so affected peers
// re-register and pick up the new <prefix>::/96 route. Returns the freshly
// selected egress, whether it bumped, and any error. On a bump error the
// caller should NOT advance its prevSelected (so the next sweep retries).
func (h *CoordinatorHandler) ReconcileNAT64Egress(ctx context.Context, tenantID, prevSelected uuid.UUID) (uuid.UUID, bool, error) {
	var peers []*repo.Peer
	err := db.WithTenant(ctx, h.pool, tenantID, func(q db.Querier) error {
		listed, lerr := repo.NewPeers(q).ListByTenant(ctx, tenantID)
		if lerr != nil {
			return lerr
		}
		peers = listed
		now := time.Now()
		// Staleness leg: persist stale → unhealthy/'stale', and mutate the
		// in-memory peer so the recompute below sees it as ineligible without
		// a second DB read.
		for _, p := range peers {
			if !shouldMarkStale(p, now) {
				continue
			}
			if serr := repo.NewPeers(q).SetNAT64EgressStale(ctx, p.ID); serr != nil {
				slog.Warn("nat64 egress reaper: mark stale", "peer_id", p.ID, "err", serr)
				continue
			}
			unhealthy := "unhealthy"
			p.NAT64EgressHealthStatus = &unhealthy
		}
		return nil
	})
	if err != nil {
		return uuid.Nil, false, err
	}
	now := time.Now()
	selected := selectEgress(peers, now)
	if selected == prevSelected {
		return selected, false, nil
	}
	if _, err := h.BumpPolicyRevision(ctx, tenantID); err != nil {
		return selected, false, err
	}
	return selected, true, nil
}

// SetRequireAuth flips the handler into prod-mode credential checking.
// Coordinator-specific because the REST adapter delegates here for
// peer onboarding; HTTPServer.SetRequireAuth applies the same gate to
// admin REST endpoints. Both knobs read from the same env var so a
// production deployment turns them on together.
func (h *CoordinatorHandler) SetRequireAuth(require bool) {
	h.requireAuth = require
}

// NewCoordinatorHandler constructs the coordinator handler. The auth
// handler is shared so we can re-use its pre-auth-key redemption logic on
// the Register path. The events bus is shared with WatchPeers stream
// subscribers.
func NewCoordinatorHandler(pool *db.Pool, auth *AuthHandler, bus *events.Bus) *CoordinatorHandler {
	h := &CoordinatorHandler{
		tenants:  repo.NewTenants(pool),
		users:    repo.NewUsers(pool),
		peers:    repo.NewPeers(pool),
		relays:   repo.NewRelays(pool),
		audits:   repo.NewAuditLogs(pool),
		policies: repo.NewPolicies(pool),
		auth:     auth,
		bus:      bus,
		ops:      operate.NewHub(),
		pool:     pool,
	}
	h.peerRefresh = newPeerRefreshCoalescer(defaultPeerRefreshWindow, h.refreshRevision, h.publishPolicyChanged)
	return h
}

// Close stops background work: pending coalesced PolicyChanged sends.
// Call it on controller shutdown, before the pool closes.
func (h *CoordinatorHandler) Close() { h.peerRefresh.Close() }

// SetPeerRefreshWindow changes the coalescing window for peer-event
// PolicyChanged follow-ups (tests use a short one).
func (h *CoordinatorHandler) SetPeerRefreshWindow(d time.Duration) { h.peerRefresh.SetWindow(d) }

// Register handles peer registration. See resolveTenant for credential
// precedence.
func (h *CoordinatorHandler) Register(ctx context.Context, req *bamboov1.RegisterRequest) (*bamboov1.RegisterResponse, error) {
	if req.GetWireguardPublicKey() == "" {
		return nil, status.Error(codes.InvalidArgument, "wireguard_public_key is required")
	}
	if req.GetHostname() == "" {
		return nil, status.Error(codes.InvalidArgument, "hostname is required")
	}

	tenant, ownerUserID, autoApprove, initialTags, renewOnly, preAuthKey, err := h.resolveCredential(ctx, req)
	if err != nil {
		return nil, err
	}

	// Idempotency: same public key registers again -> return existing peer.
	var existing *repo.Peer
	err = db.WithTenant(ctx, h.pool, tenant.ID, func(q db.Querier) error {
		p, ferr := repo.NewPeers(q).FindByPubKey(ctx, tenant.ID, req.GetWireguardPublicKey())
		if errors.Is(ferr, repo.ErrNotFound) {
			return nil
		}
		if ferr != nil {
			return status.Errorf(codes.Internal, "peer lookup: %v", ferr)
		}
		existing = p
		return nil
	})
	if err != nil {
		return nil, err
	}

	var (
		self      *repo.Peer
		isNewPeer bool
		// bumpedRev is the revision a new ingress peer's insert
		// transaction lifted the tenant to; 0 when it did not bump.
		bumpedRev int64
	)
	if existing != nil {
		// Re-registration still spends one redemption of a presented
		// key, as before; a new peer spends it in its insert tx.
		if preAuthKey != nil {
			err = db.WithTenant(ctx, h.pool, tenant.ID, func(q db.Querier) error {
				return h.auth.consumePreAuthKeyTx(ctx, q, preAuthKey)
			})
			if err != nil {
				return nil, err
			}
		}
		self = existing
		// A peer enrolled before its credential carried a user keeps
		// that user on the next register. An already-attributed peer
		// stays with its original owner.
		if self.UserID == nil && ownerUserID != nil {
			err = db.WithTenant(ctx, h.pool, tenant.ID, func(q db.Querier) error {
				if _, uerr := repo.NewPeers(q).SetUserIDIfEmpty(ctx, self.ID, *ownerUserID); uerr != nil {
					return status.Errorf(codes.Internal, "attribute peer: %v", uerr)
				}
				return nil
			})
			if err != nil {
				return nil, err
			}
			self.UserID = ownerUserID
		}
		slog.Info("re-registration", "peer_id", self.ID, "tenant", tenant.Slug)
		// Honor endpoints reported on a re-register so a client that
		// re-registers (e.g. after STUN discovery completes between
		// boots) gets its endpoints persisted without waiting for the
		// next heartbeat.
		if eps := req.GetEndpoints(); len(eps) > 0 {
			var changed bool
			err = db.WithTenant(ctx, h.pool, tenant.ID, func(q db.Querier) error {
				c, uerr := repo.NewPeers(q).UpdateEndpoints(ctx, self.ID, eps)
				if uerr != nil {
					return status.Errorf(codes.Internal, "update endpoints: %v", uerr)
				}
				changed = c
				return nil
			})
			if err != nil {
				return nil, err
			}
			if changed {
				self.Endpoints = eps
				// Same as the heartbeat path: re-fetch so the event
				// carries current fields, then publish gated on
				// visibility. A failed fetch skips the event only.
				var updated *repo.Peer
				gerr := db.WithTenant(ctx, h.pool, tenant.ID, func(q db.Querier) error {
					p, err := repo.NewPeers(q).GetByID(ctx, self.ID)
					if err != nil {
						return err
					}
					updated = p
					return nil
				})
				if gerr != nil || updated == nil {
					slog.Warn("re-register: skip PeerUpdated, reload peer failed", "peer_id", self.ID, "error", gerr)
				} else {
					h.PublishPeerUpdatedIfVisible(ctx, tenant.ID, updated)
				}
			}
		}
		// Refresh the client version and OS. Without this a client that
		// upgraded in place kept the version from its first registration.
		// Non-fatal for the same reason as the backfill below.
		if cv, osName := req.GetClientVersion(), req.GetOs(); cv != "" || osName != "" {
			cerr := db.WithTenant(ctx, h.pool, tenant.ID, func(q db.Querier) error {
				changed, uerr := repo.NewPeers(q).UpdateClientInfo(ctx, self.ID, cv, osName)
				if uerr != nil {
					return uerr
				}
				if changed {
					if cv != "" {
						self.ClientVersion = cv
					}
					if osName != "" {
						self.OS = osName
					}
				}
				return nil
			})
			if cerr != nil {
				slog.Warn("re-registration: refresh client info", "peer_id", self.ID, "err", cerr)
			}
		}
		// Backfill peer_dns_name for peers that registered before
		// MagicDNS landed. The column is nullable; we only fill it
		// when currently NULL (admins who set an explicit name later
		// must not be overwritten). Errors here are non-fatal — same
		// reasoning as the new-peer insert: we'd rather degrade than
		// fail re-registration.
		if self.PeerDNSName == nil {
			var candidate string
			rerr := db.WithTenant(ctx, h.pool, tenant.ID, func(q db.Querier) error {
				c, derr := ResolveDNSName(ctx, repo.NewPeers(q), tenant.ID, SlugifyHostname(self.Hostname))
				if derr != nil {
					return derr
				}
				candidate = c
				return nil
			})
			if rerr != nil {
				slog.Warn("peer_dns_name backfill: resolve failed",
					"err", rerr, "peer_id", self.ID, "tenant", tenant.Slug)
			} else if candidate != "" {
				uerr := db.WithTenant(ctx, h.pool, tenant.ID, func(q db.Querier) error {
					_, err := repo.NewPeers(q).UpdateDNSName(ctx, self.ID, &candidate)
					return err
				})
				if uerr != nil {
					slog.Warn("peer_dns_name backfill: update failed",
						"err", uerr, "peer_id", self.ID, "tenant", tenant.Slug)
				} else {
					self.PeerDNSName = &candidate
					slog.Info("peer_dns_name backfilled on re-register",
						"peer_id", self.ID, "dns_name", candidate)
				}
			}
		}
	} else {
		// A peer-session token renews the peer it already names. It
		// must not allocate a new IP when that row is gone.
		if renewOnly {
			return nil, status.Error(codes.PermissionDenied, "peer session cannot enroll a new peer")
		}
		// MagicDNS auto-slug: derive a DNS-safe label from the reported
		// hostname and pick a non-colliding form within this tenant.
		// Failing this is non-fatal — we'd rather a peer register without
		// MagicDNS than reject onboarding — so on error we log and leave
		// peer_dns_name NULL; admin can fix via PATCH and the next
		// re-register will retry the auto-fill.
		var dnsName string
		rerr := db.WithTenant(ctx, h.pool, tenant.ID, func(q db.Querier) error {
			n, derr := ResolveDNSName(ctx, repo.NewPeers(q), tenant.ID, SlugifyHostname(req.GetHostname()))
			if derr != nil {
				return derr
			}
			dnsName = n
			return nil
		})
		if rerr != nil {
			slog.Warn("peer_dns_name auto-resolve failed; inserting without",
				"err", rerr, "tenant", tenant.Slug, "hostname", req.GetHostname())
			dnsName = ""
		}
		var dnsPtr *string
		if dnsName != "" {
			dnsPtr = &dnsName
		}

		// Device-approval gating (issue #133). autoApprove came from
		// the credential path: pre-auth-key.auto_approve=true,
		// bearer-token admin register, or dev-fallback. Otherwise the
		// peer lands 'pending' and stays invisible to other peers
		// until an admin approves via the Web UI / REST API.
		initialApproval := "pending"
		if autoApprove {
			initialApproval = "approved"
		}
		// Two devices that register at the same moment read the same
		// set of used addresses and pick the same free one; the unique
		// index lets one insert through. The loser's transaction is
		// rolled back whole, so it is simply run again.
		const addressAttempts = 5
		addressTaken := false
		insertPeer := func(q db.Querier) error {
			if preAuthKey != nil {
				if kerr := h.auth.consumePreAuthKeyTx(ctx, q, preAuthKey); kerr != nil {
					return kerr
				}
			}
			peers := repo.NewPeers(q)
			used, uerr := peers.UsedIPs(ctx, tenant.ID)
			if uerr != nil {
				return status.Errorf(codes.Internal, "list used IPs: %v", uerr)
			}
			ip, ip6, aerr := ipalloc.NextFreeDual(tenant.IPPool, tenant.IP6Pool, used)
			if aerr != nil {
				return status.Errorf(codes.ResourceExhausted, "ip allocation: %v", aerr)
			}
			p, ierr := peers.Insert(ctx, &repo.Peer{
				TenantID:           tenant.ID,
				UserID:             ownerUserID,
				Hostname:           req.GetHostname(),
				PeerDNSName:        dnsPtr,
				WireGuardPublicKey: req.GetWireguardPublicKey(),
				IP:                 ip,
				IP6:                ip6,
				OS:                 req.GetOs(),
				ClientVersion:      req.GetClientVersion(),
				Status:             "online",
				Endpoints:          req.GetEndpoints(),
				ApprovalStatus:     initialApproval,
			})
			if ierr != nil {
				addressTaken = repo.IsAddressTaken(ierr)
				return status.Errorf(codes.Internal, "peer insert: %v", ierr)
			}
			self = p
			if len(initialTags) > 0 {
				applied, serr := peers.SetTags(ctx, self.ID, initialTags)
				if serr != nil {
					return status.Errorf(codes.Internal, "apply pre-auth tags: %v", serr)
				}
				self.Tags = applied
			}
			rev, berr := liftRevisionForIngressTx(ctx, q, tenant.ID, self)
			if berr != nil {
				return status.Errorf(codes.Internal, "bump policy revision for ingress peer: %v", berr)
			}
			bumpedRev = rev
			auditDiff := map[string]any{"hostname": self.Hostname, "ip": self.IP, "os": self.OS, "approval_status": self.ApprovalStatus}
			if dnsName != "" {
				auditDiff["peer_dns_name"] = dnsName
			}
			if len(self.Tags) > 0 {
				auditDiff["tags"] = self.Tags
			}
			auditOnSavepoint(ctx, h.audits, q, &repo.AuditEvent{
				TenantID:     &tenant.ID,
				ActorType:    "system",
				Action:       "peer.register",
				ResourceType: "peer",
				ResourceID:   &self.ID,
				Diff:         marshalDiff(auditDiff),
			})
			return nil
		}
		for attempt := 1; ; attempt++ {
			addressTaken = false
			err = db.WithTenant(ctx, h.pool, tenant.ID, insertPeer)
			if err == nil || !addressTaken || attempt == addressAttempts {
				break
			}
			slog.Info("mesh address was taken by a concurrent registration; trying the next",
				"tenant", tenant.Slug, "hostname", req.GetHostname(), "attempt", attempt)
		}
		if err != nil {
			return nil, err
		}
		slog.Info("new peer registered",
			"peer_id", self.ID,
			"ip", self.IP,
			"tenant", tenant.Slug,
			"dns_name", dnsName,
			"approval_status", self.ApprovalStatus,
		)
		isNewPeer = true
		if bumpedRev > 0 {
			h.publishPolicyChanged(tenant.ID, bumpedRev)
		}
	}

	// Compose response.
	var allPeers []*repo.Peer
	err = db.WithTenant(ctx, h.pool, tenant.ID, func(q db.Querier) error {
		ps, lerr := repo.NewPeers(q).ListByTenant(ctx, tenant.ID)
		if lerr != nil {
			return status.Errorf(codes.Internal, "list peers: %v", lerr)
		}
		allPeers = ps
		return nil
	})
	if err != nil {
		return nil, err
	}
	// ListByTenant joins the owner and the tags. The insert result and
	// FindByPubKey do not, and AllowedIPs is computed from self.
	for _, p := range allPeers {
		if p.ID == self.ID {
			self = p
			break
		}
	}

	// ListEligible (not ListEnabled) filters out relays the
	// health-check reaper has flagged 'unhealthy' (§4 P2 multi-relay
	// registry, stage 1). Rows with status 'unknown' / NULL stay
	// included so a freshly inserted relay reaches clients before
	// its first probe lands.
	relays, err := h.relays.ListEligible(ctx)
	if err != nil {
		// Relay listing failure should not block registration —
		// peers can still come up via direct connection. Log and
		// continue with an empty relay list.
		slog.Warn("list relays for register response", "err", err)
	}

	policyDoc, currentRev := h.loadPolicyAndRevision(ctx, tenant.ID)
	// A new ingress peer lifted the revision in its insert tx
	// (liftRevisionForIngressTx). This covers an existing peer that
	// carries tag:ingress at revision 0, so it stays a fallback.
	if currentRev == 0 && isIngressPeer(self) {
		rev, berr := h.BumpPolicyRevision(ctx, tenant.ID)
		if berr != nil {
			return nil, status.Errorf(codes.Internal, "bump policy revision for ingress peer: %v", berr)
		}
		currentRev = rev
	}
	// Public services ingress: generated tag:ingress rules for live
	// services. Never persisted in HCL (spec §4.4). ingress gates the
	// ingress peer in tenants without authored rules.
	liveRoutes := h.liveIngressRoutes(ctx, tenant.ID, allPeers)
	policyDoc = policy.WithIngressRules(policyDoc, ingressTargets(liveRoutes))
	ingress := newIngressView(liveRoutes)

	resp := &bamboov1.RegisterResponse{
		Self:              toProtoPeer(self),
		Peers:             make([]*bamboov1.Peer, 0, len(allPeers)),
		PolicyRevision:    currentRev,
		RelayServers:      make([]*bamboov1.RelayServer, 0, len(relays)),
		Dns64Enabled:      tenant.DNS64Enabled,
		Nat64Prefix:       nat64.ResolvePrefix(tenant.NAT64Prefix),
		Nat64EgressActive: self.NAT64EgressApproved && tenant.DNS64Enabled,
	}
	for _, rs := range relays {
		resp.RelayServers = append(resp.RelayServers, &bamboov1.RelayServer{
			Id:        rs.ID.String(),
			Region:    rs.Region,
			Hostname:  rs.Hostname,
			Port:      int32(rs.Port),
			PublicKey: rs.PublicKey,
		})
	}
	// Approval-status visibility filter (issue #133):
	//   - A pending or rejected peer must not appear in any other
	//     peer's view of the mesh. We skip them when assembling Peers.
	//   - A pending registering caller (self) likewise gets an empty
	//     Peers list — they cannot see other peers until the admin
	//     approves them. This is symmetric with the previous rule
	//     above and prevents a half-onboarded device from reading the
	//     tailnet's membership list. The empty list is fine for the
	//     client: it will heartbeat + retry Register on its normal
	//     cadence and pick up the populated list once approved.
	//
	// Liveness-status filter (mesh-debug 2026-05-23 side-finding):
	// disabled peers are out-of-band suspended (admin set status via
	// the API). Including them in another peer's Peers list would
	// load their pubkey + endpoints into WireGuard config; the client
	// would then spend cycles trying to handshake a peer the admin
	// has deactivated. Treat disabled like rejected/pending —
	// invisible to other peers and absent from the mesh until
	// re-enabled.
	selfApproved := self.ApprovalStatus == "approved"
	egressRoute := computeNAT64EgressRoute(tenant, allPeers, time.Now())
	for _, p := range allPeers {
		if p.ID == self.ID {
			continue
		}
		// Membership is asked the same way of both sides. Only the
		// other peer's `disabled` used to be checked: a device an admin
		// had disabled was hidden from everyone, yet was still handed
		// everyone's keys, addresses and endpoints when it registered.
		if !self.InMesh() || !p.InMesh() {
			continue
		}
		pp := toProtoPeer(p)
		pp.AllowedIps = ingress.allowedIPs(policyDoc, self, p, egressRoute)
		resp.Peers = append(resp.Peers, pp)
	}

	// Publish to other peers in the tenant after the response is built so
	// that the registering peer does not race against its own Register
	// response on a concurrent WatchPeers stream.
	//
	// Suppress the event for a peer that is currently pending — there is
	// nothing for other peers to see yet. The Approve handler publishes
	// the PeerAdded when the admin flips the gate. Rejected peers
	// (re-registering after rejection) likewise produce no event.
	if isNewPeer && selfApproved {
		h.publishPeerEvent(ctx, tenant.ID, &bamboov1.WatchPeersEvent{
			Event: &bamboov1.WatchPeersEvent_PeerAdded{
				PeerAdded: &bamboov1.PeerAdded{Peer: resp.Self},
			},
		})
	}
	return resp, nil
}

// Heartbeat updates the peer's last_seen_at and reports whether the
// caller's known policy revision is stale.
func (h *CoordinatorHandler) Heartbeat(ctx context.Context, req *bamboov1.HeartbeatRequest) (*bamboov1.HeartbeatResponse, error) {
	if req.GetPeerId() == "" {
		return nil, status.Error(codes.InvalidArgument, "peer_id is required")
	}
	if err := h.enforcePeerBinding(ctx, req.GetPeerId()); err != nil {
		return nil, err
	}
	peerID, err := uuid.Parse(req.GetPeerId())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid peer_id: %v", err)
	}

	var tenantID uuid.UUID
	if tid, ok := resolvedTenantID(ctx, h.auth); ok {
		err = db.WithTenant(ctx, h.pool, tid, func(q db.Querier) error {
			id, uerr := repo.NewPeers(q).UpdateLastSeen(ctx, peerID)
			if errors.Is(uerr, repo.ErrNotFound) {
				return status.Error(codes.NotFound, "peer not found")
			}
			if uerr != nil {
				return status.Errorf(codes.Internal, "update last seen: %v", uerr)
			}
			tenantID = id
			return nil
		})
		if err != nil {
			return nil, err
		}
	} else {
		// Bootstrap: no verified tenant on this context (dev / require_auth off).
		uerr := db.WithBypass(ctx, h.pool, func(q db.Querier) error {
			id, err := repo.NewPeers(q).UpdateLastSeen(ctx, peerID)
			if err != nil {
				return err
			}
			tenantID = id
			return nil
		})
		if errors.Is(uerr, repo.ErrNotFound) {
			return nil, status.Error(codes.NotFound, "peer not found")
		}
		if uerr != nil {
			return nil, status.Errorf(codes.Internal, "update last seen: %v", uerr)
		}
	}

	// Apply endpoint updates if the client reported any. When the
	// endpoint list changes, publish a PeerUpdated to other peers in
	// the tenant so they can re-build their WireGuard config without
	// waiting for the next register.
	endpointsChanged := false
	if eps := req.GetEndpoints(); eps != nil {
		err = db.WithTenant(ctx, h.pool, tenantID, func(q db.Querier) error {
			changed, uerr := repo.NewPeers(q).UpdateEndpoints(ctx, peerID, eps)
			if uerr != nil {
				return status.Errorf(codes.Internal, "update endpoints: %v", uerr)
			}
			endpointsChanged = changed
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	if endpointsChanged {
		var updated *repo.Peer
		gerr := db.WithTenant(ctx, h.pool, tenantID, func(q db.Querier) error {
			p, err := repo.NewPeers(q).GetByID(ctx, peerID)
			if err != nil {
				return err
			}
			updated = p
			return nil
		})
		if gerr == nil && updated != nil {
			// Route through PublishPeerUpdatedIfVisible so a disabled
			// or pending peer's heartbeat-driven endpoint change
			// doesn't leak as a PeerUpdated to subscribers — they
			// already removed this peer from their WG config via the
			// SetPeerStatus PeerRemoved (or never added it for a
			// still-pending registration). Raw bus.Publish would
			// re-introduce the peer in their view of the mesh.
			h.PublishPeerUpdatedIfVisible(ctx, updated.TenantID, updated)
		}
	}

	_, currentRev := h.loadPolicyAndRevision(ctx, tenantID)
	return &bamboov1.HeartbeatResponse{
		PeersChanged:          endpointsChanged,
		PolicyChanged:         req.GetKnownPolicyRevision() != currentRev,
		CurrentPolicyRevision: currentRev,
	}, nil
}

// enforcePeerBinding rejects a request whose peer-session bearer is bound
// to a peer other than the one it targets (audit M-2). Without it, a
// valid peer-session token for peer A could Heartbeat / WatchPeers as
// peer B — endpoint poisoning, netmap snooping. Only the peer-session
// credential is bound; a user-session bearer (admin) or no bearer (dev /
// require_auth off) skips the check, matching the REST peerCredentialStatus
// behavior. The interceptor already validated the bearer's signature; this
// adds the identity binding the interceptor can't (it lacks the peer_id).
func (h *CoordinatorHandler) enforcePeerBinding(ctx context.Context, reqPeerID string) error {
	if h.auth == nil || len(h.auth.sessionSec) == 0 {
		return nil
	}
	token := bearerFromMetadata(ctx)
	if token == "" {
		return nil
	}
	// Peer-session token: bound to the exact peer_id it was minted for.
	if claims, err := auth.VerifyPeerSessionToken(h.auth.sessionSec, token); err == nil {
		if claims.PeerID.String() != reqPeerID {
			return status.Error(codes.PermissionDenied, "peer-session token is not bound to the requested peer")
		}
		return nil
	}
	// User-session JWT (a human/admin driving a peer): the claim's tenant
	// must own reqPeerID. Without this a tenant-A user could Heartbeat /
	// WatchPeers a tenant-B peer — the gRPC twin of the REST
	// peerCredentialStatus hole (see crosstenant_grpc_authz_test.go).
	if claims, err := auth.VerifySessionToken(h.auth.sessionSec, token); err == nil {
		// The tenant check needs the peers repo. Production always wires
		// it; a unit-test handler without one skips (same convention as
		// authenticate's `h.users != nil` guard). The enforced path is
		// covered end-to-end by crosstenant_grpc_authz_test.go.
		if h.peers == nil {
			return nil
		}
		peerID, perr := uuid.Parse(reqPeerID)
		if perr != nil {
			return status.Errorf(codes.InvalidArgument, "invalid peer_id: %v", perr)
		}
		var peer *repo.Peer
		gerr := db.WithTenant(ctx, h.pool, claims.TenantID, func(q db.Querier) error {
			p, err := repo.NewPeers(q).GetByID(ctx, peerID)
			if err != nil {
				return err
			}
			peer = p
			return nil
		})
		if gerr != nil {
			if errors.Is(gerr, repo.ErrNotFound) {
				return status.Error(codes.NotFound, "peer not found")
			}
			return status.Errorf(codes.Internal, "get peer: %v", gerr)
		}
		if peer.TenantID != claims.TenantID {
			// NotFound rather than PermissionDenied so a foreign caller
			// can't probe peer existence across tenants.
			return status.Error(codes.NotFound, "peer not found")
		}
		return nil
	}
	// Neither token type verified; nothing to bind here. Authentication
	// is the interceptor's responsibility (it already ran in prod mode).
	return nil
}

// WatchPeers streams peer-set and policy events to the calling peer for
// the lifetime of the stream.
func (h *CoordinatorHandler) WatchPeers(req *bamboov1.WatchPeersRequest, stream bamboov1.CoordinatorService_WatchPeersServer) error {
	ctx := stream.Context()
	if err := h.enforcePeerBinding(ctx, req.GetPeerId()); err != nil {
		return err
	}
	ch, cancel, err := h.SubscribePeer(ctx, req.GetPeerId())
	if err != nil {
		return err
	}
	defer cancel()
	// Tell the device it is subscribed. From here every change reaches
	// it; anything earlier it must fetch, and it waits for this before
	// it does, so nothing can fall between the two.
	if err := stream.SendHeader(metadata.Pairs("bamboo-watch", "subscribed")); err != nil {
		return err
	}

	for {
		select {
		case event, ok := <-ch:
			if !ok {
				return nil
			}
			if err := stream.Send(event); err != nil {
				return err
			}
		case <-ctx.Done():
			return nil
		}
	}
}

// SubscribePeer validates the peer ID and returns a channel of
// WatchPeersEvent values plus a cancel func. Used by both the gRPC
// streaming WatchPeers handler and the HTTP SSE adapter so they share
// the same validation and bus-subscription path.
func (h *CoordinatorHandler) SubscribePeer(ctx context.Context, peerIDStr string) (<-chan *bamboov1.WatchPeersEvent, func(), error) {
	if peerIDStr == "" {
		return nil, nil, status.Error(codes.InvalidArgument, "peer_id is required")
	}
	peerID, err := uuid.Parse(peerIDStr)
	if err != nil {
		return nil, nil, status.Errorf(codes.InvalidArgument, "invalid peer_id: %v", err)
	}
	var peer *repo.Peer
	if tid, ok := resolvedTenantID(ctx, h.auth); ok {
		// Snapshot read only; WatchPeers must not hold this tx across the stream (ADR-0014).
		err = db.WithTenant(ctx, h.pool, tid, func(q db.Querier) error {
			p, gerr := repo.NewPeers(q).GetByID(ctx, peerID)
			if gerr != nil {
				return gerr
			}
			peer = p
			return nil
		})
	} else {
		err = db.WithBypass(ctx, h.pool, func(q db.Querier) error {
			p, gerr := repo.NewPeers(q).GetByID(ctx, peerID)
			if gerr != nil {
				return gerr
			}
			peer = p
			return nil
		})
	}
	if err != nil {
		if errors.Is(err, repo.ErrNotFound) {
			return nil, nil, status.Error(codes.NotFound, "peer not found")
		}
		return nil, nil, status.Errorf(codes.Internal, "get peer: %v", err)
	}
	ch, cancel := h.bus.Subscribe(peer.TenantID)
	return ch, cancel, nil
}

// loadPeerForMutation reads a peer before an id-only mutation.
// When the caller already stamped a tenant (HTTP admin paths), the
// read runs inside WithTenant and a foreign peer is ErrNotFound.
// Otherwise the id-only lookup uses the maintenance role, because the
// row is what reveals the tenant (ADR-0014).
func (h *CoordinatorHandler) loadPeerForMutation(ctx context.Context, peerID uuid.UUID) (*repo.Peer, error) {
	if tid, ok := knownTenantID(ctx); ok {
		var peer *repo.Peer
		err := db.WithTenant(ctx, h.pool, tid, func(q db.Querier) error {
			p, gerr := repo.NewPeers(q).GetByID(ctx, peerID)
			if gerr != nil {
				return gerr
			}
			if p.TenantID != tid {
				return repo.ErrNotFound
			}
			peer = p
			return nil
		})
		return peer, err
	}
	var peer *repo.Peer
	err := db.WithBypass(ctx, h.pool, func(q db.Querier) error {
		p, gerr := repo.NewPeers(q).GetByID(ctx, peerID)
		if gerr != nil {
			return gerr
		}
		peer = p
		return nil
	})
	return peer, err
}

// resolveCredential chooses the tenant, owning user, and initial tags
// for a Register call by precedence:
//
//  1. A peer-session bearer for an existing peer with the same
//     wireguard public key. This re-registers that peer and does not
//     redeem a pre-auth key. renewOnly is true: the token cannot
//     enroll a different device.
//  2. pre_auth_key_secret credential -> tenant from the key, owner =
//     the user who minted the key (pre_auth_keys.created_by), tags =
//     the key's tags (copied onto the new peer). A headless service
//     therefore carries the minter's email for user:/group: rules and
//     the key's tags for tag: rules.
//  3. bearer_token credential -> tenant and user from the session JWT.
//     autoApprove is true because a verified user session is enough
//     to enroll that person's own node.
//  4. x-tenant-slug metadata fallback (dev convenience only — rejected
//     in prod mode where requireAuth=true). owner is nil, tags are
//     empty, and autoApprove is true because there's no admin context
//     to queue against; dev tooling expects immediate visibility.
//
// The prod-mode rejection is the gate the project-understanding doc
// Finding #1 calls for: a caller that knows a tenant slug should not
// be able to register a peer just because they know the slug. The
// caller must hold either a pre-auth-key (the canonical headless
// onboarding credential) or a bearer/session token issued by the
// controller. The REST adapter has its own corresponding check; this
// path covers gRPC Register.
func (h *CoordinatorHandler) resolveCredential(ctx context.Context, req *bamboov1.RegisterRequest) (tenant *repo.Tenant, ownerUserID *uuid.UUID, autoApprove bool, initialTags []string, renewOnly bool, preAuthKey *repo.PreAuthKey, err error) {
	if tenant, owner, ok, perr := h.reusePeerSession(ctx, req); perr != nil {
		return nil, nil, false, nil, false, nil, perr
	} else if ok {
		return tenant, owner, true, nil, true, nil, nil
	}

	if secret := req.GetPreAuthKeySecret(); secret != "" {
		// Validated, not consumed: Register consumes it in the
		// transaction that writes the peer (consumePreAuthKeyTx).
		key, err := h.auth.checkPreAuthKey(ctx, secret)
		if err != nil {
			return nil, nil, false, nil, false, nil, err
		}
		t, err := h.tenants.GetByID(ctx, key.TenantID)
		if err != nil {
			return nil, nil, false, nil, false, nil, status.Errorf(codes.Internal, "tenant by id: %v", err)
		}
		return t, key.CreatedBy, key.AutoApprove, key.Tags, false, key, nil
	}

	if token := req.GetBearerToken(); token != "" {
		t, userID, err := h.auth.resolveBearerToken(ctx, token)
		if err != nil {
			return nil, nil, false, nil, false, nil, err
		}
		// Bearer-token register implies an authenticated user —
		// auto-approve so a person signing in to add their own laptop
		// doesn't have to click "approve" on their own device.
		return t, &userID, true, nil, false, nil, nil
	}

	if h.requireAuth {
		return nil, nil, false, nil, false, nil, status.Error(codes.PermissionDenied, "Register requires a pre-auth key or bearer credential when require_auth is enabled")
	}

	slug := tenantSlugFromMetadata(ctx)
	t, terr := h.tenants.GetOrCreate(ctx, slug, "Default Tenant", repo.DefaultTenantCIDR)
	if terr != nil {
		return nil, nil, false, nil, false, nil, status.Errorf(codes.Internal, "tenant resolve: %v", terr)
	}
	// Dev-fallback path: no admin context, auto-approve so make
	// local-up + make local-bootstrap keep working without a manual
	// approval click in the middle. The peer has no owner, so only
	// tag: and cidr: rules can match it.
	return t, nil, true, nil, false, nil, nil
}

// reusePeerSession returns the tenant of a peer-session bearer that
// names an existing peer with this wireguard public key. ok is false
// when the token is not a peer session. A mismatched peer session
// with no pre-auth key is an error; a pre-auth key still enrolls.
func (h *CoordinatorHandler) reusePeerSession(ctx context.Context, req *bamboov1.RegisterRequest) (*repo.Tenant, *uuid.UUID, bool, error) {
	tok := bearerFromMetadata(ctx)
	if tok == "" {
		tok = req.GetBearerToken()
	}
	if tok == "" {
		return nil, nil, false, nil
	}
	tenant, owner, ok, err := h.peerSessionReRegister(ctx, tok, req.GetWireguardPublicKey())
	if err != nil {
		if status.Code(err) == codes.PermissionDenied && req.GetPreAuthKeySecret() != "" {
			return nil, nil, false, nil
		}
		return nil, nil, false, err
	}
	return tenant, owner, ok, nil
}

// peerSessionReRegister accepts a bearer that is a peer-session token
// for an existing peer with the same wireguard public key. ok is false
// when the token is not a peer session. A peer session that does not
// match this register is PermissionDenied.
func (h *CoordinatorHandler) peerSessionReRegister(ctx context.Context, token, wgPublicKey string) (*repo.Tenant, *uuid.UUID, bool, error) {
	if h.auth == nil || len(h.auth.sessionSec) == 0 || token == "" {
		return nil, nil, false, nil
	}
	claims, verr := auth.VerifyPeerSessionToken(h.auth.sessionSec, token)
	if verr != nil {
		return nil, nil, false, nil
	}
	var peer *repo.Peer
	err := db.WithTenant(ctx, h.pool, claims.TenantID, func(q db.Querier) error {
		p, gerr := repo.NewPeers(q).GetByID(ctx, claims.PeerID)
		if errors.Is(gerr, repo.ErrNotFound) {
			return nil
		}
		if gerr != nil {
			return status.Errorf(codes.Internal, "peer lookup: %v", gerr)
		}
		peer = p
		return nil
	})
	if err != nil {
		return nil, nil, false, err
	}
	if peer == nil || peer.TenantID != claims.TenantID || peer.WireGuardPublicKey != wgPublicKey || (claims.WGPublicKey != "" && claims.WGPublicKey != peer.WireGuardPublicKey) {
		return nil, nil, false, status.Error(codes.PermissionDenied, "peer session does not match this register")
	}
	t, terr := h.tenants.GetByID(ctx, claims.TenantID)
	if terr != nil {
		return nil, nil, false, status.Errorf(codes.Internal, "tenant by id: %v", terr)
	}
	return t, peer.UserID, true, nil
}

// tenantSlugFromMetadata extracts the tenant slug from gRPC metadata.
// Defaults to "default" for local development convenience.
func tenantSlugFromMetadata(ctx context.Context) string {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return "default"
	}
	if vals := md.Get("x-tenant-slug"); len(vals) > 0 && vals[0] != "" {
		return vals[0]
	}
	return "default"
}

// loadPolicyAndRevision fetches the tenant's current policy and
// revision. Returns (nil, 0) when no policy has been authored yet —
// callers interpret that as full-mesh fallback. A parse error on a
// previously-persisted policy is logged and treated as "no policy" so
// a malformed row cannot black-hole the whole tenant.
func (h *CoordinatorHandler) loadPolicyAndRevision(ctx context.Context, tenantID uuid.UUID) (*policy.Policy, int64) {
	var rec *repo.PolicyRecord
	err := db.WithTenant(ctx, h.pool, tenantID, func(q db.Querier) error {
		r, gerr := repo.NewPolicies(q).Get(ctx, tenantID)
		if gerr != nil {
			return gerr
		}
		rec = r
		return nil
	})
	if errors.Is(err, repo.ErrNotFound) {
		return nil, 0
	}
	if err != nil {
		slog.Warn("load policy for tenant", "tenant_id", tenantID, "err", err)
		return nil, 0
	}
	parsed, perr := policy.Parse("policy.hcl", rec.HCLSource)
	if perr != nil {
		slog.Warn("parse persisted policy", "tenant_id", tenantID, "revision", rec.Revision, "err", perr)
		return nil, rec.Revision
	}
	return parsed, rec.Revision
}

// peerView projects a repo.Peer onto the shape the L3 enforcer needs.
// User is the owning account's email. A pre-auth peer is owned by the
// admin who minted the key; a bearer registration is owned by that
// session's user. Empty means a dev-fallback peer, which matches only
// tag: and cidr:. Groups are the policy `groups` entries that list
// that email, so group: matches on both sides of a rule.
func peerView(p *repo.Peer, pol *policy.Policy) policy.PeerView {
	view := policy.PeerView{
		Tags:   p.Tags,
		User:   p.OwnerEmail,
		Groups: policy.GroupsFor(pol, p.OwnerEmail),
	}
	if addr, err := netip.ParseAddr(p.IP); err == nil {
		view.IP = addr
	}
	return view
}

// nat64EgressRoute carries the per-register NAT64 egress routing
// decision (NAT64 Phase C1): whether the tenant has DNS64 enabled (the
// master switch), the resolved /96 prefix, and the single active egress
// peer the <prefix>::/96 route points at. Zero value (enabled=false,
// egressID=uuid.Nil) emits no route.
type nat64EgressRoute struct {
	enabled  bool
	prefix   string // resolved "64:ff9b::/96" form
	egressID uuid.UUID
}

// nat64EgressStaleAfter is how long since a peer's last heartbeat before
// its egress is treated as unhealthy regardless of its last self-report
// — it catches a hard host crash that sends no final "down" heartbeat.
// 3× the client HeartbeatInterval (30s); duplicated here because the CLI
// interval lives in a separate module the controller cannot import.
const nat64EgressStaleAfter = 90 * time.Second

// isEgressEligible reports whether p may be the active NAT64 egress at
// `now`: approved + mesh-live + not confirmed-unhealthy + heartbeat
// fresh. health_status NULL/'unknown'/'healthy' are all eligible (only a
// confirmed 'unhealthy' is skipped); freshness is derived live from
// last_seen_at so the register path never routes to a translator that
// died inside PR 3's reaper gap (NAT64 Phase C3).
func isEgressEligible(p *repo.Peer, now time.Time) bool {
	if !p.NAT64EgressApproved || p.ApprovalStatus != "approved" || p.Status == "disabled" {
		return false
	}
	if p.NAT64EgressHealthStatus != nil && *p.NAT64EgressHealthStatus == "unhealthy" {
		return false
	}
	if p.LastSeenAt == nil || now.Sub(*p.LastSeenAt) > nat64EgressStaleAfter {
		return false
	}
	return true
}

// shouldMarkStale reports whether the reaper should write an approved
// egress's health to unhealthy/'stale' this sweep: it is a live-approved
// egress that stopped heartbeating past nat64EgressStaleAfter and is not
// already 'unhealthy' (don't clobber a self-reported 'translator down' or
// re-write 'stale'). A never-heartbeated egress (LastSeenAt nil) stays
// 'unknown' — it is ineligible anyway, and 'unknown' reads better than
// 'stale' for an egress that was never alive (NAT64 Phase C3).
func shouldMarkStale(p *repo.Peer, now time.Time) bool {
	if !p.NAT64EgressApproved || p.ApprovalStatus != "approved" || p.Status == "disabled" {
		return false
	}
	if p.NAT64EgressHealthStatus != nil && *p.NAT64EgressHealthStatus == "unhealthy" {
		return false
	}
	if p.LastSeenAt == nil {
		return false
	}
	return now.Sub(*p.LastSeenAt) > nat64EgressStaleAfter
}

// selectEgress returns the lowest-UUID eligible egress among peers, or
// uuid.Nil when none is eligible (NAT64 Phase C3). Shared by the register
// path (computeNAT64EgressRoute) and the reaper (ReconcileNAT64Egress) so
// they can never disagree on "who is the active egress".
func selectEgress(peers []*repo.Peer, now time.Time) uuid.UUID {
	var sel uuid.UUID
	for _, p := range peers {
		if !isEgressEligible(p, now) {
			continue
		}
		if sel == uuid.Nil || bytes.Compare(p.ID[:], sel[:]) < 0 {
			sel = p.ID
		}
	}
	return sel
}

// computeNAT64EgressRoute picks the tenant's single active NAT64 egress:
// the lowest-UUID eligible approved egress (health-aware, NAT64 Phase C3).
// Returns a zero egressID when no egress is eligible (no /96 route).
func computeNAT64EgressRoute(tenant *repo.Tenant, peers []*repo.Peer, now time.Time) nat64EgressRoute {
	return nat64EgressRoute{
		enabled:  tenant.DNS64Enabled,
		prefix:   nat64.ResolvePrefix(tenant.NAT64Prefix),
		egressID: selectEgress(peers, now),
	}
}

// effectiveRoutes are the subnet routes other peers send through p:
// those an admin approved that p still advertises.
//
// A route has two flags — advertised by the device, approved by an
// admin — and is in effect only with both. An approval can only be
// given to an advertised route, but the device can stop advertising
// afterwards; the approval then stays on record and takes effect again
// if the route comes back. Only the approval used to be looked at, so
// a route the device no longer served kept being pushed to every peer,
// which sent that traffic nowhere.
func effectiveRoutes(p *repo.Peer) []string {
	if len(p.ApprovedRoutes) == 0 || len(p.AdvertisedRoutes) == 0 {
		return nil
	}
	advertised := make(map[string]struct{}, len(p.AdvertisedRoutes))
	for _, c := range p.AdvertisedRoutes {
		advertised[c] = struct{}{}
	}
	var out []string
	for _, c := range p.ApprovedRoutes {
		if _, ok := advertised[c]; ok {
			out = append(out, c)
		}
	}
	return out
}

// allowedIPsFor returns the AllowedIps slice for dst as seen from src.
// nil when src is not permitted to reach dst — clients should skip the
// peer entirely.
//
// Contents (in order):
//
//  1. dst's tunnel /32 (IPv4) plus, when dst.IP6 is set, a /128
//     (IPv6) — the always-on baselines so src can reach dst's own
//     bamboo address on either family.
//
//  2. dst's approved subnet routes (issue #136). When the admin has
//     signed off on a subset of dst.AdvertisedRoutes, those CIDRs
//     become reachable through dst from every src the policy allows.
//
//  3. the tenant's NAT64 translation prefix (<prefix>::/96) when DNS64
//     is enabled and dst is the active approved egress (NAT64 Phase C1).
//     Routes src's synthesised v6 traffic to the translator peer.
//
//  4. 0.0.0.0/0 (and ::/0) when src has elected dst as its exit
//     node (issue #137) and dst is exit_node_approved. Default-route
//     reachability lets src forward public traffic through dst.
//
// When either side carries tag:ingress, only (1) is emitted.
func allowedIPsFor(p *policy.Policy, src, dst *repo.Peer, egress nat64EgressRoute) []string {
	if !policy.Allow(p, peerView(src, p), peerView(dst, p)) {
		return nil
	}
	suffix := "/32"
	if addr, err := netip.ParseAddr(dst.IP); err == nil && addr.Is6() {
		suffix = "/128"
	}
	out := []string{dst.IP + suffix}
	// Dual-family (NAT64 Phase A §6): also advertise the peer's
	// deterministic IPv6 ULA /128 so one ACL rule reaches dst on both
	// families. dst.IP6 is always populated post-migration 00018; the
	// guard keeps legacy/empty rows (and the v6-in-IP defensive case
	// above) emitting a single entry.
	if dst.IP6 != "" {
		out = append(out, dst.IP6+"/128")
	}
	// Public services ingress (spec §4.4): the ingress peer and its
	// targets exchange bare addresses only. No subnet, exit, or NAT64
	// route ever runs through or toward the internet-facing peer.
	if isIngressPeer(src) || isIngressPeer(dst) {
		return out
	}
	// Subnet router (issue #136): merge admin-approved CIDRs.
	out = append(out, effectiveRoutes(dst)...)
	// NAT64 egress (Phase C1): when the tenant has DNS64 enabled and dst
	// is the active approved egress, route the translation prefix to it
	// so a permitted src's synthesised v6 traffic reaches the translator.
	// Gated by policy.Allow above, exactly like the exit-node route.
	if egress.enabled && egress.egressID != uuid.Nil && dst.ID == egress.egressID {
		out = append(out, egress.prefix)
	}
	// Exit node (issue #137): default-route reachability when src
	// has dst pinned as its exit node AND admin has approved dst's
	// exit-node role. The double-gate is important: the requesting
	// peer's UsingExitNodePeerID alone shouldn't open 0.0.0.0/0
	// without admin approval, and admin approval alone shouldn't
	// force every other peer to add 0.0.0.0/0 unless they opt in.
	if dst.ExitNodeApproved && src.UsingExitNodePeerID != nil && *src.UsingExitNodePeerID == dst.ID {
		out = append(out, "0.0.0.0/0", "::/0")
	}
	return out
}

// toProtoPeer converts a repo.Peer into the proto type.
//
// Endpoints fallback: when the peer hasn't reported any STUN candidate
// (legacy manual-wg peers, or new clients whose first STUN probe is
// still in flight) but the controller has observed a WireGuard handshake
// from a NAT-mapped ip:port, surface that observed endpoint to other
// peers so they have a target to dial. Without this fallback, a fresh
// bamboo client trying to mesh with a legacy peer sees `endpoints=[]`
// and ends up with a WG TunnelConfiguration that has no peer endpoint
// at all — handshake never starts, mesh stays a hub-and-spoke fiction.
func toProtoPeer(p *repo.Peer) *bamboov1.Peer {
	endpoints := p.Endpoints
	if len(endpoints) == 0 && p.WGEndpoint != nil && *p.WGEndpoint != "" {
		endpoints = []string{*p.WGEndpoint}
	}
	out := &bamboov1.Peer{
		Id:                 p.ID.String(),
		TenantId:           p.TenantID.String(),
		Hostname:           p.Hostname,
		WireguardPublicKey: p.WireGuardPublicKey,
		Ip:                 p.IP,
		Ip6:                p.IP6,
		Os:                 p.OS,
		ClientVersion:      p.ClientVersion,
		Endpoints:          endpoints,
		CreatedAt:          timestamppb.New(p.CreatedAt),
		ApprovalStatus:     p.ApprovalStatus,
		Tags:               p.Tags,
	}
	if p.PeerDNSName != nil {
		out.PeerDnsName = *p.PeerDNSName
	}
	switch p.Status {
	case "online":
		out.Status = bamboov1.PeerStatus_PEER_STATUS_ONLINE
	case "offline":
		out.Status = bamboov1.PeerStatus_PEER_STATUS_OFFLINE
	case "disabled":
		out.Status = bamboov1.PeerStatus_PEER_STATUS_DISABLED
	default:
		out.Status = bamboov1.PeerStatus_PEER_STATUS_UNSPECIFIED
	}
	if p.LastSeenAt != nil {
		out.LastSeenAt = timestamppb.New(*p.LastSeenAt)
	}
	if p.UserID != nil {
		out.UserId = p.UserID.String()
	}
	return out
}
