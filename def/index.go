package def

// IndexDef declares a database index or composite unique constraint that a
// single [FieldDef] cannot express.
//
// # Why this exists
//
// Before it, exactly one index-shaped property was declarable:
// [FieldDef.Unique], a single-column flag. Every real index in the applied
// schema was therefore hand-written SQL the metadata knew nothing about —
// `UNIQUE (tenant_id, user_id, organization_id)` on platform_org_assignment,
// the partial unique index `idx_platform_org_assignment_primary`, the
// composite `(tenant_id, status)` lookup index on business_expense. A
// generator that cannot express those cannot be authoritative for the schema:
// it would either omit them (silently weakening uniqueness guarantees the
// database currently enforces) or report every table as drifted.
//
// # Tenant scoping
//
// For a tenant-scoped entity, declare the tenant column explicitly when the
// index needs it. This type does NOT inject `tenant_id` the way
// [FieldDef.Unique] does, because a composite index's column order is
// load-bearing for which queries it can serve, and guessing where to insert a
// column would produce an index that looks right and performs wrong.
type IndexDef struct {
	// Name is the index or constraint identifier. Required, and must be
	// unique within the entity. Keep it stable: renaming it in metadata means
	// dropping and recreating the object in a migration.
	Name string

	// Columns are the indexed columns, in order. Required.
	//
	// They may name declared fields or framework columns (id, tenant_id,
	// created_at, updated_at); anything else is a compile error rather than a
	// runtime SQL failure.
	Columns []string

	// Unique makes this a uniqueness guarantee rather than a lookup index.
	//
	// With Where set it becomes a partial unique index — the only way to
	// express "at most one primary assignment per user" and similar rules,
	// which a table constraint cannot state at all.
	Unique bool

	// Where is an optional partial-index predicate (raw SQL, no leading
	// WHERE). It is emitted verbatim into generated DDL, so it must reference
	// only this table's own columns.
	//
	// Partial unique indexes cannot be expressed as table constraints, so a
	// Unique+Where declaration is always emitted as CREATE UNIQUE INDEX, never
	// as ALTER TABLE ADD CONSTRAINT.
	Where string

	// Method overrides the index method ("btree" when empty). Use "gin" for
	// jsonb containment or trigram search.
	Method string

	// Comment documents why the index exists. Emitted as a SQL comment.
	Comment string
}

// CheckDef declares a table-level CHECK constraint.
//
// Single-column constraints that follow from the field itself — a Select
// option set, a numeric Min/Max bound — are emitted automatically from the
// [FieldDef] and must not be repeated here. This type is for invariants that
// span columns and that no field property can state, such as
// iam_session's "exactly one of user_id and service_account_id is set".
type CheckDef struct {
	// Name is the constraint identifier. Required, and stable: renaming it
	// means dropping and recreating the constraint on every installation.
	Name string

	// Expr is the predicate, as raw SQL without the surrounding CHECK(...).
	// It is emitted verbatim, so it must reference only this table's columns.
	Expr string

	// Comment documents the invariant.
	Comment string
}
