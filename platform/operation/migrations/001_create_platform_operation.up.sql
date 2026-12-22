-- platform_operation and its journal: the durable state of the Operation
-- Pipeline (platform/operation).
--
-- These are infrastructure tables, not registered entities: no CRUD route,
-- no report and no EntityDefinition reaches them. Only the pipeline's own
-- SQLStore writes them, exclusively inside a transaction that has already
-- established the tenant context. They are therefore registered in
-- cmd/migrate/schema_parity_pg_test.go's infrastructureTables register,
-- following events_outbox and platform_audit_log.
--
-- Unlike events_outbox, every table here carries RLS. The outbox is a global
-- delivery queue whose relay restores tenant context per row; these tables
-- hold one tenant's business operations and are read back under that
-- tenant's own context, so the database enforces the boundary rather than
-- the application alone.

-- -------------------------------------------------------------------------
-- platform_operation: one durable execution of one operation.
-- -------------------------------------------------------------------------
CREATE TABLE platform_operation (
    id              uuid        PRIMARY KEY,
    tenant_id       uuid        NOT NULL REFERENCES platform_tenant(id),

    -- Taken from the authenticated execution context, never from the
    -- request payload. See operation.resolveIdentity.
    initiator_id    uuid        NOT NULL,

    operation_key   text        NOT NULL,

    subject_type    text        NOT NULL,
    subject_id      uuid        NOT NULL,
    subject_version bigint      NOT NULL DEFAULT 0,

    state           text        NOT NULL CHECK (state IN (
                        'accepted','running','suspended','committed',
                        'compensating','succeeded','rejected','failed',
                        'cancelled','needs_intervention')),

    input           jsonb       NOT NULL,

    -- Frozen at acceptance. A configuration change must not alter an
    -- instance in flight: disabling a feature mid-flight could otherwise
    -- silently remove a pending approval.
    plan            jsonb       NOT NULL,
    config_snapshot jsonb       NOT NULL,

    idempotency_key text,
    fingerprint     bytea       NOT NULL,

    -- Fencing token. Every write is conditional on it; a worker that lost
    -- its lease writes a stale version and matches no row.
    version         bigint      NOT NULL DEFAULT 1,

    -- Lease columns exist so recovery can be added without a second
    -- migration over a populated table. NOTHING WRITES THEM TODAY: there is
    -- no lease acquisition and no recovery worker in this phase.
    lease_owner     text,
    lease_until     timestamptz,

    error_code      text,
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now()
);

COMMENT ON TABLE platform_operation IS
    'Operation Pipeline instances: one durable execution of one business operation. '
    'Infrastructure table, not a registered entity. plan and config_snapshot are frozen '
    'at acceptance; version is the fencing token for every subsequent write.';

COMMENT ON COLUMN platform_operation.lease_owner IS
    'Reserved for executor leasing. Not written by any code in this phase.';
COMMENT ON COLUMN platform_operation.lease_until IS
    'Reserved for executor leasing. Not written by any code in this phase.';

-- Request-level idempotency: the claim is the insert. A look-up-then-insert
-- sequence would let two concurrent requests carrying one key both execute.
CREATE UNIQUE INDEX platform_operation_idempotency
    ON platform_operation (tenant_id, operation_key, idempotency_key)
    WHERE idempotency_key IS NOT NULL;

-- Operator queries: what is waiting, and what committed but never finished.
CREATE INDEX platform_operation_tenant_state
    ON platform_operation (tenant_id, state, updated_at);

CREATE INDEX platform_operation_subject
    ON platform_operation (tenant_id, subject_type, subject_id);

-- Recovery scan support (for the worker that does not exist yet).
CREATE INDEX platform_operation_recoverable
    ON platform_operation (lease_until)
    WHERE state IN ('accepted','running','compensating');

ALTER TABLE platform_operation ENABLE ROW LEVEL SECURITY;
ALTER TABLE platform_operation FORCE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON platform_operation
    AS PERMISSIVE FOR ALL TO PUBLIC
    USING (tenant_id = current_tenant_id());

CREATE TRIGGER trg_set_updated_at
    BEFORE UPDATE ON platform_operation
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- -------------------------------------------------------------------------
-- platform_operation_attempt: the append-only journal.
-- -------------------------------------------------------------------------
CREATE TABLE platform_operation_attempt (
    operation_id uuid        NOT NULL REFERENCES platform_operation(id) ON DELETE CASCADE,
    tenant_id    uuid        NOT NULL REFERENCES platform_tenant(id),
    seq          bigint      NOT NULL,
    step_id      text        NOT NULL,
    step_version int         NOT NULL,
    phase        text        NOT NULL CHECK (phase IN (
                     'validate','enrich','check','compute',
                     'gate','reserve','commit','dispatch')),
    event        text        NOT NULL CHECK (event IN (
                     'started','ok','skip','reject','require','error','compensated')),
    detail       jsonb       NOT NULL DEFAULT '{}',
    occurred_at  timestamptz NOT NULL DEFAULT now(),

    PRIMARY KEY (operation_id, seq)
);

COMMENT ON TABLE platform_operation_attempt IS
    'Append-only journal of step attempts. An attempt with a started record and no '
    'result record has an UNKNOWN outcome and must be compensated, not assumed failed. '
    'Operators must never edit these rows.';

CREATE INDEX platform_operation_attempt_tenant
    ON platform_operation_attempt (tenant_id, operation_id, seq);

ALTER TABLE platform_operation_attempt ENABLE ROW LEVEL SECURITY;
ALTER TABLE platform_operation_attempt FORCE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON platform_operation_attempt
    AS PERMISSIVE FOR ALL TO PUBLIC
    USING (tenant_id = current_tenant_id());

-- -------------------------------------------------------------------------
-- platform_operation_requirement: decisions a suspended operation needs.
-- -------------------------------------------------------------------------
CREATE TABLE platform_operation_requirement (
    operation_id   uuid        NOT NULL REFERENCES platform_operation(id) ON DELETE CASCADE,
    tenant_id      uuid        NOT NULL REFERENCES platform_tenant(id),
    requirement_id text        NOT NULL,

    -- Binds the approval to the exact facts the approver relied on. If the
    -- subject changes during the wait, the old approval does not apply.
    digest         bytea       NOT NULL,

    rule           jsonb       NOT NULL,

    -- Every requirement expires. A scheduler escalating or rejecting expired
    -- requirements is NOT implemented in this phase.
    expires_at     timestamptz NOT NULL,
    created_at     timestamptz NOT NULL DEFAULT now(),

    PRIMARY KEY (operation_id, requirement_id, digest)
);

COMMENT ON TABLE platform_operation_requirement IS
    'Decisions a suspended operation is waiting for. digest binds the approval to the '
    'facts it was given; a changed subject needs a new approval.';

ALTER TABLE platform_operation_requirement ENABLE ROW LEVEL SECURITY;
ALTER TABLE platform_operation_requirement FORCE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON platform_operation_requirement
    AS PERMISSIVE FOR ALL TO PUBLIC
    USING (tenant_id = current_tenant_id());

-- -------------------------------------------------------------------------
-- platform_operation_decision: decisions received.
--
-- The table exists so that the decision intake path can be added without a
-- migration over populated operation data. NOTHING WRITES IT TODAY: there is
-- no decision endpoint and no resume path in this phase.
-- -------------------------------------------------------------------------
CREATE TABLE platform_operation_decision (
    operation_id   uuid        NOT NULL,
    tenant_id      uuid        NOT NULL REFERENCES platform_tenant(id),
    requirement_id text        NOT NULL,
    digest         bytea       NOT NULL,
    actor_id       uuid        NOT NULL,
    approved       boolean     NOT NULL,
    comment        text,
    decided_at     timestamptz NOT NULL DEFAULT now(),

    PRIMARY KEY (operation_id, requirement_id, digest, actor_id),
    FOREIGN KEY (operation_id, requirement_id, digest)
        REFERENCES platform_operation_requirement (operation_id, requirement_id, digest)
        ON DELETE CASCADE
);

COMMENT ON TABLE platform_operation_decision IS
    'Decisions on operation requirements. Reserved: no code writes this table in the '
    'current phase -- there is no decision intake and no resume path yet.';

ALTER TABLE platform_operation_decision ENABLE ROW LEVEL SECURITY;
ALTER TABLE platform_operation_decision FORCE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON platform_operation_decision
    AS PERMISSIVE FOR ALL TO PUBLIC
    USING (tenant_id = current_tenant_id());

-- -------------------------------------------------------------------------
-- Privileges. Wrapped so the migration is safe where awo_app is not yet
-- provisioned, matching platform/audit/migrations/001's convention.
--
-- No DELETE anywhere: the journal is append-only and an operation instance
-- is never removed by the application role.
-- -------------------------------------------------------------------------
DO $$
BEGIN
    GRANT SELECT, INSERT, UPDATE ON platform_operation TO awo_app;
    GRANT SELECT, INSERT          ON platform_operation_attempt TO awo_app;
    GRANT SELECT, INSERT          ON platform_operation_requirement TO awo_app;
    GRANT SELECT, INSERT          ON platform_operation_decision TO awo_app;
EXCEPTION
    WHEN undefined_object THEN NULL;
END
$$;
