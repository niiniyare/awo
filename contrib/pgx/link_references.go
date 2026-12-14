package pgx

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/google/uuid"

	"awo.so/awo/def"
	"awo.so/awo/runtime"
)

// Tenant-scoped validation of Link and LinkList values on write.
//
// # The hole this closes
//
// A Link column is a plain uuid with a foreign key to the target entity's
// table. PostgreSQL evaluates a foreign-key check with the referenced table
// owner's privileges and **bypasses row-level security** while doing it — by
// design, because an FK must see the whole table to be sound. The practical
// consequence for a shared-schema multi-tenant database is that the FK is no
// tenant check at all: a tenant-A caller could POST
// `{"owner": "<a tenant-B user id>"}` and the row was accepted.
//
// Nothing downstream exposed tenant B's data because of it — label resolution
// is RLS-scoped and returns the raw id for anything it cannot see
// (link_resolver_rls_test.go) — but the reference itself crossed the tenant
// boundary, which is exactly what "the user can only select records permitted
// by tenant scope" must not allow. A picker that hides cross-tenant options
// is presentation; this is the enforcement.
//
// # Why here
//
// Checking in the repository, inside the caller's own transaction, is what
// makes it unconditional:
//
//   - It runs with the request's tenant GUC already set, so the visibility
//     test is literally the same RLS predicate a read of the target entity
//     would apply. There is no second definition of "visible" to drift.
//   - It covers every write path — generated CRUD, custom actions, batch
//     import — rather than one handler.
//   - It needs no optional component to be wired. A check that only happens
//     when some resolver was passed in is a check you cannot rely on.
//
// It is NOT a replacement for the foreign key: the FK still guarantees the
// target row exists at all, and still fires if the row is deleted later.

// linkFieldTargets returns the Link/LinkList fields of this entity paired with
// the table each one references, in field declaration order so that a write
// touching several link fields reports them deterministically.
func (r *Repository) linkFieldTargets() []linkFieldTarget {
	if r.linkTargets != nil {
		return r.linkTargets
	}
	var out []linkFieldTarget
	for _, f := range r.schema.Fields {
		if f.Type != def.FieldTypeLink && f.Type != def.FieldTypeLinkList {
			continue
		}
		target := r.schema.LinkTargets[f.Name]
		if target == nil {
			// An unresolvable LinkTarget is a compile-time error
			// (registry.BuildFrom rejects it), so this only happens for a
			// hand-built schema in a test. Nothing to validate against.
			continue
		}
		out = append(out, linkFieldTarget{
			field: f.Name,
			list:  f.Type == def.FieldTypeLinkList,
			table: target.TableName,
		})
	}
	r.linkTargets = out
	return out
}

type linkFieldTarget struct {
	field string
	list  bool
	table string
}

// checkLinkReferences verifies that every Link/LinkList id present in data
// names a row the caller's tenant can actually see.
//
// It runs through withReadTx, which reuses the write's own transaction when
// there is one (the normal path: EntityService calls Create/Update inside
// repo.WithTx) and otherwise opens a short-lived read transaction with the
// tenant GUC set. Either way the visibility test is evaluated under the
// request's own RLS scope — the same mistake LinkResolver.ResolveLinkLabels
// documents (an autocommit query has no transaction for set_config's local
// scope, so current_tenant_id() reads NULL) is avoided by construction rather
// than by assuming a caller already set it up.
//
// Returns a *runtime.ValidationError naming each offending field, so an
// out-of-scope reference comes back as a 422 the client can act on rather
// than a foreign-key or RLS error.
func (r *Repository) checkLinkReferences(ctx context.Context, data map[string]any) error {
	if len(data) == 0 {
		return nil
	}
	targets := r.linkFieldTargets()
	if len(targets) == 0 {
		return nil
	}

	// Collect the ids to check first, so a malformed value is reported
	// without a database round trip.
	ve := &runtime.ValidationError{}
	type pending struct {
		lt  linkFieldTarget
		ids []uuid.UUID
	}
	var checks []pending
	for _, lt := range targets {
		raw, present := data[lt.field]
		if !present || raw == nil {
			continue
		}
		ids, err := linkIDsOf(raw, lt.list)
		if err != nil {
			ve.AddField(lt.field, err.Error())
			continue
		}
		if len(ids) > 0 {
			checks = append(checks, pending{lt: lt, ids: ids})
		}
	}
	if !ve.IsEmpty() {
		return ve
	}
	if len(checks) == 0 {
		return nil
	}

	err := r.withReadTx(ctx, func(txCtx context.Context) error {
		db := connFromContext(txCtx, r.pool).db()
		for _, c := range checks {
			visible, err := r.visibleIDs(txCtx, db, c.lt.table, c.ids)
			if err != nil {
				return err
			}
			missing := make([]string, 0, len(c.ids))
			for _, id := range c.ids {
				if !visible[id] {
					missing = append(missing, id.String())
				}
			}
			if len(missing) > 0 {
				sort.Strings(missing) // deterministic message
				ve.AddField(c.lt.field, fmt.Sprintf(
					"references a record that does not exist or is not accessible: %s",
					joinUpTo(missing, 3)))
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if ve.IsEmpty() {
		return nil
	}
	return ve
}

// visibleIDs returns the subset of ids present in targetTable under the
// caller's current tenant context. targetTable comes from compile-time schema
// metadata (EntitySchema.TableName), never from request input — the same
// convention every other interpolated table name in this package follows.
func (r *Repository) visibleIDs(ctx context.Context, db execer, targetTable string, ids []uuid.UUID) (map[uuid.UUID]bool, error) {
	rows, err := db.Query(ctx,
		fmt.Sprintf(`SELECT "id" FROM "%s" WHERE "id" = ANY($1)`, targetTable), ids)
	if err != nil {
		return nil, fmt.Errorf("%s: link reference check against %q: %w",
			r.schema.TableName, targetTable, err)
	}
	defer rows.Close()

	out := make(map[uuid.UUID]bool, len(ids))
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("%s: link reference check against %q: %w",
				r.schema.TableName, targetTable, err)
		}
		out[id] = true
	}
	return out, rows.Err()
}

// linkIDsOf normalises a Link or LinkList value to the ids it references.
//
// A Link value may arrive as a uuid.UUID (a Go caller) or a string (JSON), and
// a LinkList as a slice of either. An unparseable value is reported as a
// field-level validation message rather than left for the database's own type
// error, which would surface as a 500.
func linkIDsOf(raw any, list bool) ([]uuid.UUID, error) {
	if !list {
		id, err := toUUID(raw)
		if err != nil {
			return nil, err
		}
		if id == uuid.Nil {
			return nil, nil
		}
		return []uuid.UUID{id}, nil
	}

	var elems []any
	switch t := raw.(type) {
	case []any:
		elems = t
	case []string:
		for _, s := range t {
			elems = append(elems, s)
		}
	case []uuid.UUID:
		out := make([]uuid.UUID, 0, len(t))
		for _, id := range t {
			if id != uuid.Nil {
				out = append(out, id)
			}
		}
		return out, nil
	default:
		return nil, fmt.Errorf("must be a list of record ids")
	}

	out := make([]uuid.UUID, 0, len(elems))
	for _, e := range elems {
		id, err := toUUID(e)
		if err != nil {
			return nil, err
		}
		if id != uuid.Nil {
			out = append(out, id)
		}
	}
	return out, nil
}

func toUUID(raw any) (uuid.UUID, error) {
	switch t := raw.(type) {
	case uuid.UUID:
		return t, nil
	case string:
		if t == "" {
			return uuid.Nil, nil
		}
		id, err := uuid.Parse(t)
		if err != nil {
			return uuid.Nil, fmt.Errorf("must be a valid record id")
		}
		return id, nil
	case []byte:
		id, err := uuid.ParseBytes(t)
		if err != nil {
			return uuid.Nil, fmt.Errorf("must be a valid record id")
		}
		return id, nil
	default:
		return uuid.Nil, fmt.Errorf("must be a valid record id")
	}
}

// joinUpTo renders at most n ids, summarising the rest, so an error message
// stays readable when a LinkList write names many out-of-scope records.
func joinUpTo(vals []string, n int) string {
	if len(vals) <= n {
		s := ""
		for i, v := range vals {
			if i > 0 {
				s += ", "
			}
			s += v
		}
		return s
	}
	return joinUpTo(vals[:n], n) + fmt.Sprintf(" (and %d more)", len(vals)-n)
}

// ── Polymorphic references ───────────────────────────────────────────────────

// checkDynamicLinkReferences validates every FieldTypeDynamicLink value in data.
//
// A polymorphic reference cannot have a foreign key — a column cannot reference
// several tables — so the database enforces only that the stored type is one of
// the permitted set (a CHECK the generator emits) and that the id/type pair is
// both-or-neither. Everything else is this function's job:
//
//   - the submitted type must be a permitted target of THIS field. The type
//     arrives as a client-supplied string, and it is never used to build SQL:
//     it is looked up in compiled metadata
//     (compiler.CompiledDynamicLookup.TargetsByName) and the TABLE NAME comes
//     from the schema, never from the request.
//   - the submitted id must name a row that target table's RLS lets this
//     tenant see — the same check Link fields get, for the same reason: an FK
//     would not have provided it, and here there is no FK at all.
//   - the pair must be complete. An id with no type is an identifier that does
//     not identify anything.
func (r *Repository) checkDynamicLinkReferences(ctx context.Context, data map[string]any) error {
	if len(data) == 0 || len(r.schema.DynamicLookups) == 0 {
		return nil
	}

	ve := &runtime.ValidationError{}
	type pending struct {
		field string
		table string
		id    uuid.UUID
	}
	var checks []pending

	// Deterministic order, so a write touching several polymorphic fields
	// reports them the same way every time.
	fields := make([]string, 0, len(r.schema.DynamicLookups))
	for name := range r.schema.DynamicLookups {
		fields = append(fields, name)
	}
	sort.Strings(fields)

	for _, name := range fields {
		dl := r.schema.DynamicLookups[name]
		rawID, hasID := data[dl.Field]
		rawType, hasType := data[dl.TypeColumn]

		idSet := hasID && rawID != nil && rawID != ""
		typeSet := hasType && rawType != nil && rawType != ""

		// Neither mentioned: nothing to validate. A PATCH that does not touch
		// the field must not be judged on it.
		if !hasID && !hasType {
			continue
		}
		// Explicitly clearing both is legitimate.
		if (hasID || hasType) && !idSet && !typeSet {
			continue
		}

		if idSet != typeSet {
			missing, present := dl.TypeColumn, dl.Field
			if !idSet {
				missing, present = dl.Field, dl.TypeColumn
			}
			ve.AddField(missing, fmt.Sprintf(
				"must be set together with %s: a polymorphic reference needs both the target "+
					"id and its type, or neither", present))
			continue
		}

		typeName, ok := rawType.(string)
		if !ok {
			ve.AddField(dl.TypeColumn, "must be the qualified name of a permitted target entity")
			continue
		}
		target, permitted := dl.TargetsByName[typeName]
		if !permitted {
			ve.AddField(dl.TypeColumn, fmt.Sprintf(
				"%q is not a permitted target of %s (expected one of: %s)",
				typeName, dl.Field, strings.Join(dl.TargetNames(), ", ")))
			continue
		}

		id, err := toUUID(rawID)
		if err != nil {
			ve.AddField(dl.Field, err.Error())
			continue
		}
		if id == uuid.Nil {
			ve.AddField(dl.Field, "must be a valid record id")
			continue
		}
		checks = append(checks, pending{field: dl.Field, table: target.TableName, id: id})
	}

	if !ve.IsEmpty() {
		return ve
	}
	if len(checks) == 0 {
		return nil
	}

	err := r.withReadTx(ctx, func(txCtx context.Context) error {
		db := connFromContext(txCtx, r.pool).db()
		for _, c := range checks {
			visible, err := r.visibleIDs(txCtx, db, c.table, []uuid.UUID{c.id})
			if err != nil {
				return err
			}
			if !visible[c.id] {
				ve.AddField(c.field, fmt.Sprintf(
					"references a record that does not exist or is not accessible: %s", c.id))
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if ve.IsEmpty() {
		return nil
	}
	return ve
}
