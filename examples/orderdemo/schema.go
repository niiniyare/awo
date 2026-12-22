package orderdemo

// SchemaDDL creates the tables this example's steps read and write.
//
// It is a Go constant applied by the integration test rather than a
// registered migration.Source: these are demonstration tables and must not
// enter the production migration chain. The pipeline's own tables
// (platform_operation and friends) ARE a registered migration — they are real
// platform infrastructure.
//
// RLS matches the framework convention: FORCE ROW LEVEL SECURITY with a
// tenant_isolation policy on current_tenant_id(), and privileges granted to
// awo_app so integration tests exercise the restricted role rather than
// proving isolation as a superuser that bypasses RLS entirely.
const SchemaDDL = `
CREATE TABLE demo_customer (
    id            uuid          PRIMARY KEY,
    tenant_id     uuid          NOT NULL,
    name          varchar(255)  NOT NULL,
    credit_limit_minor bigint   NOT NULL,
    outstanding_minor  bigint   NOT NULL DEFAULT 0,
    currency      char(3)       NOT NULL
);

CREATE TABLE demo_order (
    id            uuid          PRIMARY KEY,
    tenant_id     uuid          NOT NULL,
    reference     varchar(40)   NOT NULL,
    customer_id   uuid          NOT NULL,
    sku           varchar(60)   NOT NULL,
    quantity      bigint        NOT NULL,
    total_minor   bigint        NOT NULL,
    currency      char(3)       NOT NULL,
    operation_id  uuid          NOT NULL,
    created_at    timestamptz   NOT NULL DEFAULT now(),

    CONSTRAINT demo_order_reference_unique UNIQUE (tenant_id, reference)
);

-- Business uniqueness is enforced by the database, not by a duplicate-check
-- step: a check improves the error message, the constraint provides the
-- guarantee.
CREATE UNIQUE INDEX demo_order_per_operation
    ON demo_order (tenant_id, operation_id);

CREATE TABLE demo_stock_reservation (
    effect_key    text          PRIMARY KEY,
    tenant_id     uuid          NOT NULL,
    sku           varchar(60)   NOT NULL,
    quantity      bigint        NOT NULL,
    reserved_at   timestamptz   NOT NULL DEFAULT now()
);

ALTER TABLE demo_customer           ENABLE ROW LEVEL SECURITY;
ALTER TABLE demo_customer           FORCE  ROW LEVEL SECURITY;
ALTER TABLE demo_order              ENABLE ROW LEVEL SECURITY;
ALTER TABLE demo_order              FORCE  ROW LEVEL SECURITY;
ALTER TABLE demo_stock_reservation  ENABLE ROW LEVEL SECURITY;
ALTER TABLE demo_stock_reservation  FORCE  ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON demo_customer
    AS PERMISSIVE FOR ALL TO PUBLIC USING (tenant_id = current_tenant_id());
CREATE POLICY tenant_isolation ON demo_order
    AS PERMISSIVE FOR ALL TO PUBLIC USING (tenant_id = current_tenant_id());
CREATE POLICY tenant_isolation ON demo_stock_reservation
    AS PERMISSIVE FOR ALL TO PUBLIC USING (tenant_id = current_tenant_id());

GRANT SELECT, INSERT, UPDATE, DELETE ON demo_customer          TO awo_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON demo_order             TO awo_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON demo_stock_reservation TO awo_app;
`
