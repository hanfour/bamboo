// SPDX-License-Identifier: AGPL-3.0-or-later

package repo

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/hanfour/bamboo/apps/controller/internal/db"
)

// Links reads and writes what devices report about their tunnels to
// each other (peer_links) and the five-minute picture of the network
// kept for trends (network_samples).
type Links struct {
	pool db.Querier
}

// NewLinks returns a Links repository over the given querier.
func NewLinks(pool db.Querier) *Links { return &Links{pool: pool} }

// LinkReport is one tunnel as the reporting device sees it. The far
// end is named by its WireGuard public key: that is what a device
// knows about its peers.
type LinkReport struct {
	PublicKey       string
	Path            string // "direct" or "relay"
	LatencyMs       *int32
	RxBytes         int64
	TxBytes         int64
	LastHandshakeAt *time.Time
}

// Link is one stored row.
type Link struct {
	PeerID          uuid.UUID
	RemotePeerID    uuid.UUID
	Path            string
	LatencyMs       *int32
	RxBytes         int64
	TxBytes         int64
	LastHandshakeAt *time.Time
	ReportedAt      time.Time
}

// Replace swaps the device's rows for this report. A key that is not
// a device of the same tenant is dropped: the join finds nothing for
// it, so a device cannot name a link into another tenant. An empty
// report clears the device's rows, which is how "no tunnel is up"
// reads.
func (r *Links) Replace(ctx context.Context, tenantID, peerID uuid.UUID, reports []LinkReport) error {
	if _, err := r.pool.Exec(ctx, `DELETE FROM peer_links WHERE peer_id = $1`, peerID); err != nil {
		return err
	}
	if len(reports) == 0 {
		return nil
	}
	keys := make([]string, len(reports))
	paths := make([]string, len(reports))
	lat := make([]*int32, len(reports))
	rx := make([]int64, len(reports))
	tx := make([]int64, len(reports))
	hs := make([]*time.Time, len(reports))
	for i, l := range reports {
		keys[i], paths[i], lat[i], rx[i], tx[i], hs[i] = l.PublicKey, l.Path, l.LatencyMs, l.RxBytes, l.TxBytes, l.LastHandshakeAt
	}
	_, err := r.pool.Exec(ctx, `
		INSERT INTO peer_links (tenant_id, peer_id, remote_peer_id, path, latency_ms, rx_bytes, tx_bytes, last_handshake_at)
		SELECT $1, $2, p.id, u.path, u.latency_ms, u.rx, u.tx, u.hs
		  FROM unnest($3::text[], $4::text[], $5::int[], $6::bigint[], $7::bigint[], $8::timestamptz[])
		       AS u(key, path, latency_ms, rx, tx, hs)
		  JOIN peers p ON p.tenant_id = $1 AND p.wireguard_public_key = u.key AND p.id <> $2
		ON CONFLICT (peer_id, remote_peer_id) DO NOTHING
	`, tenantID, peerID, keys, paths, lat, rx, tx, hs)
	return err
}

// TouchHandshake moves the device's last handshake forward to the
// newest one among its reported tunnels. It never moves it back.
func (r *Links) TouchHandshake(ctx context.Context, peerID uuid.UUID, at time.Time) error {
	_, err := r.pool.Exec(ctx, `
		UPDATE peers SET last_handshake_at = GREATEST(COALESCE(last_handshake_at, $2), $2) WHERE id = $1
	`, peerID, at.UTC())
	return err
}

// Fresh returns the rows reported since `since`. A device that went
// away stops reporting; its rows age out of this read instead of
// standing as live tunnels.
func (r *Links) Fresh(ctx context.Context, tenantID uuid.UUID, since time.Time) ([]Link, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT peer_id, remote_peer_id, path, latency_ms, rx_bytes, tx_bytes, last_handshake_at, reported_at
		  FROM peer_links
		 WHERE tenant_id = $1 AND reported_at >= $2
		 ORDER BY peer_id, remote_peer_id
	`, tenantID, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Link
	for rows.Next() {
		var l Link
		if err := rows.Scan(&l.PeerID, &l.RemotePeerID, &l.Path, &l.LatencyMs, &l.RxBytes, &l.TxBytes, &l.LastHandshakeAt, &l.ReportedAt); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// NetworkSample is one five-minute picture of a tenant's network.
type NetworkSample struct {
	Bucket      time.Time
	TotalPeers  int
	OnlinePeers int
	DirectLinks int
	RelayLinks  int
	LatencyMs   *int32
	RxBytes     int64
	TxBytes     int64
}

// SampleAll writes the current picture of every tenant into the bucket
// `bucket`, replacing what an earlier tick in the same five minutes
// wrote. It reads across tenants, so the caller runs it with RLS
// bypassed. A link counts once however many ends reported it, and as
// relayed if either end says so; latency is the median over links.
func (r *Links) SampleAll(ctx context.Context, bucket, linksSince time.Time) error {
	_, err := r.pool.Exec(ctx, `
		WITH pairs AS (
		    SELECT tenant_id,
		           LEAST(peer_id, remote_peer_id)    AS a,
		           GREATEST(peer_id, remote_peer_id) AS b,
		           bool_or(path = 'relay')           AS relayed,
		           min(latency_ms)                   AS latency_ms
		      FROM peer_links
		     WHERE reported_at >= $2
		     GROUP BY 1, 2, 3
		), link_stats AS (
		    SELECT tenant_id,
		           count(*) FILTER (WHERE NOT relayed) AS direct_links,
		           count(*) FILTER (WHERE relayed)     AS relay_links,
		           (percentile_cont(0.5) WITHIN GROUP (ORDER BY latency_ms))::int AS latency_ms
		      FROM pairs GROUP BY tenant_id
		), peer_stats AS (
		    SELECT tenant_id,
		           count(*)                                 AS total_peers,
		           count(*) FILTER (WHERE status = 'online') AS online_peers,
		           COALESCE(sum(rx_bytes), 0)               AS rx_bytes,
		           COALESCE(sum(tx_bytes), 0)               AS tx_bytes
		      FROM peers
		     WHERE approval_status = 'approved'
		     GROUP BY tenant_id
		)
		INSERT INTO network_samples (tenant_id, bucket, total_peers, online_peers, direct_links, relay_links, latency_ms, rx_bytes, tx_bytes)
		SELECT p.tenant_id, $1, p.total_peers, p.online_peers,
		       COALESCE(l.direct_links, 0), COALESCE(l.relay_links, 0), l.latency_ms, p.rx_bytes, p.tx_bytes
		  FROM peer_stats p LEFT JOIN link_stats l USING (tenant_id)
		ON CONFLICT (tenant_id, bucket) DO UPDATE SET
		    total_peers = EXCLUDED.total_peers, online_peers = EXCLUDED.online_peers,
		    direct_links = EXCLUDED.direct_links, relay_links = EXCLUDED.relay_links,
		    latency_ms = EXCLUDED.latency_ms, rx_bytes = EXCLUDED.rx_bytes, tx_bytes = EXCLUDED.tx_bytes
	`, bucket, linksSince)
	return err
}

// PruneSamples drops samples older than `before`, for every tenant.
func (r *Links) PruneSamples(ctx context.Context, before time.Time) error {
	_, err := r.pool.Exec(ctx, `DELETE FROM network_samples WHERE bucket < $1`, before)
	return err
}

// History returns a tenant's samples since `since`, oldest first.
func (r *Links) History(ctx context.Context, tenantID uuid.UUID, since time.Time) ([]NetworkSample, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT bucket, total_peers, online_peers, direct_links, relay_links, latency_ms, rx_bytes, tx_bytes
		  FROM network_samples
		 WHERE tenant_id = $1 AND bucket >= $2
		 ORDER BY bucket
	`, tenantID, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []NetworkSample
	for rows.Next() {
		var s NetworkSample
		if err := rows.Scan(&s.Bucket, &s.TotalPeers, &s.OnlinePeers, &s.DirectLinks, &s.RelayLinks, &s.LatencyMs, &s.RxBytes, &s.TxBytes); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}
