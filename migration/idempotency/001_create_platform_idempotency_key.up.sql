-- platform_idempotency_key: one row per (tenant, actor, operation, key).
--
-- The row is inserted inside the same transaction as the business mutation
-- it guards, so it becomes visible to other transactions only when that
-- transaction commits — already carrying its result. That is the whole
-- design (ADR-027): a Redis key cannot be claimed inside a PostgreSQL
-- transaction, so the claim and the mutation could disagree under failure,
-- and no later reconciliation can tell "key written, mutation rolled back"
-- from "mutation committed, key write lost".

CREATE TABLE IF NOT EXISTS platform_idempotency_key (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),

    -- Identity. All four parts are load-bearing; see idempotency.Identity.
    -- Keys are client-chosen, so without tenant and actor two callers would
    -- collide by accident and a replay would hand one of them the other's
    -- response.
    tenant_id       UUID NOT NULL REFERENCES platform_tenant(id),
    actor_id        UUID NOT NULL,
    operation       VARCHAR(200) NOT NULL,
    idempotency_key VARCHAR(255) NOT NULL,

    -- Canonical fingerprint of the request payload. Same identity with a
    -- different hash is a conflict, not a replay.
    --
    -- VARCHAR, not CHAR: CHAR(n) blank-pads to n on storage, so a value
    -- shorter than 64 reads back with trailing spaces and compares unequal
    -- to what was written. Real fingerprints are exactly 64 hex characters,
    -- so the padding would never bite in production and the trap would sit
    -- here unnoticed until something stored a shorter value.
    request_hash    VARCHAR(64) NOT NULL,

    status          VARCHAR(20) NOT NULL,
    status_code     INTEGER,
    result          JSONB,

    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    completed_at    TIMESTAMPTZ,
    -- A completed record stays replayable for 24h (ADR-027). After that the
    -- key may be claimed again: a client retrying a day later is making a
    -- new request, not continuing an old one.
    expires_at      TIMESTAMPTZ NOT NULL,

    CONSTRAINT platform_idempotency_key_status_check
        CHECK (status IN ('in_progress', 'completed')),

    -- A completed row must carry what it replays, or a retry would be
    -- answered with an empty success.
    CONSTRAINT platform_idempotency_key_completed_has_result
        CHECK (status <> 'completed' OR (status_code IS NOT NULL AND completed_at IS NOT NULL))
);

-- The concurrency control. Two simultaneous requests with the same identity
-- both attempt this insert; PostgreSQL makes the second WAIT on the
-- unclaimed index entry until the first transaction ends, then either finds
-- the committed row (replay) or, if the first rolled back, inserts its own.
-- Exactly-once follows from the index, not from application timing.
CREATE UNIQUE INDEX IF NOT EXISTS platform_idempotency_key_identity
    ON platform_idempotency_key (tenant_id, actor_id, operation, idempotency_key);

-- Retention sweep: find expired rows without scanning the table.
CREATE INDEX IF NOT EXISTS platform_idempotency_key_expires_at
    ON platform_idempotency_key (expires_at);

ALTER TABLE platform_idempotency_key ENABLE ROW LEVEL SECURITY;
ALTER TABLE platform_idempotency_key FORCE ROW LEVEL SECURITY;

-- Tenant isolation at the database, not in the query. A stored response is
-- a previous reply to a previous caller; reading one across a tenant
-- boundary would be a data leak wearing a replay's clothes.
DROP POLICY IF EXISTS tenant_isolation ON platform_idempotency_key;
CREATE POLICY tenant_isolation ON platform_idempotency_key
    USING (tenant_id = current_tenant_id())
    WITH CHECK (tenant_id = current_tenant_id());

GRANT SELECT, INSERT, UPDATE, DELETE ON platform_idempotency_key TO awo_app;
