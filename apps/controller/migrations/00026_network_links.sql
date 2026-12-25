-- +goose Up
-- +goose StatementBegin

-- A link is what one device says about its tunnel to another: whether
-- packets go straight there or through a relay, how long a round trip
-- takes, how much has moved. A device replaces its rows on every
-- heartbeat, so the table is "now", not a log. Admin-visibility data:
-- nothing is routed or allowed on the strength of it.
CREATE TABLE IF NOT EXISTS peer_links (
    tenant_id         UUID        NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    peer_id           UUID        NOT NULL REFERENCES peers(id) ON DELETE CASCADE,
    remote_peer_id    UUID        NOT NULL REFERENCES peers(id) ON DELETE CASCADE,
    path              TEXT        NOT NULL CHECK (path IN ('direct', 'relay')),
    latency_ms        INTEGER     CHECK (latency_ms IS NULL OR latency_ms >= 0),
    rx_bytes          BIGINT      NOT NULL DEFAULT 0 CHECK (rx_bytes >= 0),
    tx_bytes          BIGINT      NOT NULL DEFAULT 0 CHECK (tx_bytes >= 0),
    last_handshake_at TIMESTAMPTZ,
    reported_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (peer_id, remote_peer_id),
    CHECK (peer_id <> remote_peer_id)
);
CREATE INDEX IF NOT EXISTS peer_links_tenant_reported_idx ON peer_links (tenant_id, reported_at);

-- One row per tenant per five minutes: what the network looked like.
-- Written by the controller's sampler; the overview draws its trends
-- from it. Thirty days are kept.
CREATE TABLE IF NOT EXISTS network_samples (
    tenant_id    UUID        NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    bucket       TIMESTAMPTZ NOT NULL,
    total_peers  INTEGER     NOT NULL DEFAULT 0,
    online_peers INTEGER     NOT NULL DEFAULT 0,
    direct_links INTEGER     NOT NULL DEFAULT 0,
    relay_links  INTEGER     NOT NULL DEFAULT 0,
    latency_ms   INTEGER,
    rx_bytes     BIGINT      NOT NULL DEFAULT 0,
    tx_bytes     BIGINT      NOT NULL DEFAULT 0,
    PRIMARY KEY (tenant_id, bucket)
);

GRANT SELECT, INSERT, UPDATE, DELETE ON peer_links, network_samples TO bamboo_app, bamboo_maintenance;

ALTER TABLE peer_links ENABLE ROW LEVEL SECURITY;
ALTER TABLE peer_links FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_isolation ON peer_links;
CREATE POLICY tenant_isolation ON peer_links
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE network_samples ENABLE ROW LEVEL SECURITY;
ALTER TABLE network_samples FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_isolation ON network_samples;
CREATE POLICY tenant_isolation ON network_samples
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP TABLE IF EXISTS network_samples;
DROP TABLE IF EXISTS peer_links;

-- +goose StatementEnd
