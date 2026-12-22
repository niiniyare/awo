package pgx

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	pgxlib "github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"awo.so/awo/compiler"
	"awo.so/awo/contrib/pgx/sqlbuild"
	"awo.so/awo/def"
	"awo.so/awo/driver"
	"awo.so/awo/filter"
	"awo.so/awo/internal/dberr"
	"awo.so/awo/runtime"
	"awo.so/awo/runtime/tenant"
	"awo.so/awo/tx"
)

// Repository implements driver.EntityRepository[*def.EntityRecord] for
// PostgreSQL via pgx v5.
//
// TenantID is always sourced from the TenantContext in ctx — the driver never
// accepts it as a parameter. RLS enforces tenant isolation at the database
// level; this is a defence-in-depth measure.
type Repository struct {
	pool   *pgxpool.Pool
	schema *compiler.EntitySchema

	// allow is the read-side column allowlist every WHERE clause this
	// repository builds is checked against. Built once at construction: it is
	// derived purely from the compiled schema, so it never changes, and
	// rebuilding it per query would allocate a map on every list request.
	//
	// It is the structural half of the guarantee that a client-supplied
	// filter can only ever name a real column of this entity. The HTTP layer
	// checks the same thing first so the client gets a 400 naming the field
	// (api/handler/list_query.go); this one cannot be bypassed by any caller,
	// including action handlers and any future transport.
	allow *sqlbuild.Allowlist

	// linkTargets caches the Link/LinkList field → target table mapping used
	// by the tenant-scoped reference check on write. Derived from the
	// compiled schema, so it is computed at most once per repository.
	// See link_references.go.
	linkTargets []linkFieldTarget
}

// NewRepository creates a Repository for the given entity schema.
func NewRepository(pool *pgxpool.Pool, schema *compiler.EntitySchema) *Repository {
	return &Repository{pool: pool, schema: schema, allow: sqlbuild.NewAllowlist(schema)}
}

// Ensure compile-time interface satisfaction.
var _ driver.EntityRepository[*def.EntityRecord] = (*Repository)(nil)

// -------------------------------------------------------------------------
// Read operations
// -------------------------------------------------------------------------

// Get fetches a single record by primary key.
func (r *Repository) Get(ctx context.Context, id uuid.UUID, opts ...driver.QueryOption) (*def.EntityRecord, error) {
	qo := driver.ResolveOptions(opts)

	var rec *def.EntityRecord
	err := r.withReadTx(ctx, func(txCtx context.Context) error {
		conn := connFromContext(txCtx, r.pool)
		cols, scan := r.columnsAndScanner()
		sql := fmt.Sprintf(
			`SELECT %s FROM "%s" WHERE "id" = $1 LIMIT 1`,
			cols, r.schema.TableName,
		)
		if qo.ForUpdate {
			sql += " FOR UPDATE"
		}

		got, err := scan(conn.db().QueryRow(txCtx, sql, id))
		if err != nil {
			if err == pgxlib.ErrNoRows {
				return &runtime.NotFoundError{EntityName: r.schema.TableName, ID: id.String()}
			}
			return dberr.Parse(err, r.schema.TableName+".Get")
		}
		rec = got
		return nil
	})
	if err != nil {
		return nil, err
	}
	return rec, nil
}

// Query returns records matching f with pagination and sorting.
func (r *Repository) Query(ctx context.Context, f *filter.Filter, opts ...driver.QueryOption) ([]*def.EntityRecord, driver.PageInfo, error) {
	qo := driver.ResolveOptions(opts)

	var records []*def.EntityRecord
	info := driver.PageInfo{
		HasPrevPage: qo.Page > 1,
		Page:        qo.Page,
		PageSize:    qo.PageSize,
		Total:       -1, // skipped by default
	}

	err := r.withReadTx(ctx, func(txCtx context.Context) error {
		conn := connFromContext(txCtx, r.pool)

		where, err := sqlbuild.BuildWithAllowlist(f, 0, r.allow)
		if err != nil {
			return fmt.Errorf("%s.Query: build filter: %w", r.schema.TableName, err)
		}

		cols, scan := r.columnsAndScanner()

		var sb strings.Builder
		sb.WriteString(fmt.Sprintf(`SELECT %s FROM "%s"`, cols, r.schema.TableName))
		if where.Clause != "" {
			sb.WriteString(` WHERE ` + where.Clause)
		}
		if qo.SortField != "" {
			// SortField ultimately originates from the HTTP ?orderBy= query
			// parameter (api/handler/crud.go) with no upstream validation, so
			// it must be checked against the entity's real columns here — the
			// same allowlist WHERE-clause fields are checked against — before
			// use. It is not enough to quote it: unlike quoteIdent (used for
			// every WHERE-clause field), a naively interpolated identifier
			// lets a value containing `"` break out of the quotes entirely.
			if err := r.allow.Check(qo.SortField); err != nil {
				return fmt.Errorf("%s.Query: sort field: %w", r.schema.TableName, err)
			}
			dir := "DESC"
			if qo.SortAsc {
				dir = "ASC"
			}
			sb.WriteString(fmt.Sprintf(` ORDER BY %s %s`, sqlbuild.QuoteIdent(qo.SortField), dir))
		}
		pageSize := qo.PageSize
		offset := 0
		if qo.Page > 1 {
			offset = (qo.Page - 1) * pageSize
		}
		// Fetch pageSize+1 to detect HasNextPage without a separate COUNT.
		sb.WriteString(fmt.Sprintf(` LIMIT %d OFFSET %d`, pageSize+1, offset))

		rows, err := conn.db().Query(txCtx, sb.String(), where.Args...)
		if err != nil {
			return dberr.Parse(err, r.schema.TableName+".Query")
		}
		defer rows.Close()

		for rows.Next() {
			rec, err := scan(rows)
			if err != nil {
				return dberr.Parse(err, r.schema.TableName+".Query.scan")
			}
			records = append(records, rec)
		}
		if rows.Err() != nil {
			return dberr.Parse(rows.Err(), r.schema.TableName+".Query.rows")
		}

		hasNext := len(records) > pageSize
		if hasNext {
			records = records[:pageSize]
		}
		info.HasNextPage = hasNext
		info.PageSize = pageSize

		if !qo.SkipCount {
			// Same transaction/connection as the query above — countLocked
			// (not the public Count) so this doesn't try to open a second
			// read transaction on top of the one withReadTx already holds.
			count, err := r.countLocked(txCtx, f)
			if err == nil {
				info.Total = count
			}
		}
		return nil
	})
	if err != nil {
		return nil, driver.PageInfo{}, err
	}
	return records, info, nil
}

// Exists reports whether any record matches f.
func (r *Repository) Exists(ctx context.Context, f *filter.Filter) (bool, error) {
	var exists bool
	err := r.withReadTx(ctx, func(txCtx context.Context) error {
		conn := connFromContext(txCtx, r.pool)
		where, err := sqlbuild.BuildWithAllowlist(f, 0, r.allow)
		if err != nil {
			return fmt.Errorf("%s.Exists: %w", r.schema.TableName, err)
		}
		sql := fmt.Sprintf(`SELECT EXISTS(SELECT 1 FROM "%s"`, r.schema.TableName)
		if where.Clause != "" {
			sql += ` WHERE ` + where.Clause
		}
		sql += `)`
		return dberr.Parse(conn.db().QueryRow(txCtx, sql, where.Args...).Scan(&exists), r.schema.TableName+".Exists")
	})
	return exists, err
}

// Count returns the number of matching rows.
func (r *Repository) Count(ctx context.Context, f *filter.Filter) (int64, error) {
	var count int64
	err := r.withReadTx(ctx, func(txCtx context.Context) error {
		var err error
		count, err = r.countLocked(txCtx, f)
		return err
	})
	return count, err
}

// countLocked runs the COUNT query directly against whatever connection ctx
// already carries — a transaction that has already had tenant context
// established, either by withReadTx (called from Count) or by Query's own
// withReadTx block reusing it for the paginated result's Total. Never call
// this with a ctx that hasn't already gone through withReadTx/WithTx.
func (r *Repository) countLocked(ctx context.Context, f *filter.Filter) (int64, error) {
	conn := connFromContext(ctx, r.pool)
	where, err := sqlbuild.BuildWithAllowlist(f, 0, r.allow)
	if err != nil {
		return 0, fmt.Errorf("%s.Count: %w", r.schema.TableName, err)
	}
	sql := fmt.Sprintf(`SELECT COUNT(*) FROM "%s"`, r.schema.TableName)
	if where.Clause != "" {
		sql += ` WHERE ` + where.Clause
	}
	var count int64
	err = conn.db().QueryRow(ctx, sql, where.Args...).Scan(&count)
	return count, dberr.Parse(err, r.schema.TableName+".Count")
}

// Aggregate runs an aggregation query against matching rows.
func (r *Repository) Aggregate(ctx context.Context, f *filter.Filter, spec driver.AggregateSpec) (driver.AggregateResult, error) {
	var result driver.AggregateResult
	err := r.withReadTx(ctx, func(txCtx context.Context) error {
		conn := connFromContext(txCtx, r.pool)
		where, err := sqlbuild.BuildWithAllowlist(f, 0, r.allow)
		if err != nil {
			return fmt.Errorf("%s.Aggregate: %w", r.schema.TableName, err)
		}

		al := r.allow
		exprs := make([]string, len(spec.Functions))
		for i, fn := range spec.Functions {
			if !isValidAggregateFn(fn.Fn) {
				return fmt.Errorf("%s.Aggregate: unsupported aggregate function %q", r.schema.TableName, fn.Fn)
			}
			alias := fn.Alias
			if alias == "" {
				alias = fmt.Sprintf("%s_%s", fn.Fn, fn.Field)
			}
			if fn.Fn == driver.AggregateFnCount {
				exprs[i] = fmt.Sprintf(`COUNT(*) AS %s`, sqlbuild.QuoteIdent(alias))
			} else {
				if err := al.Check(fn.Field); err != nil {
					return fmt.Errorf("%s.Aggregate: %w", r.schema.TableName, err)
				}
				exprs[i] = fmt.Sprintf(`%s(%s) AS %s`, strings.ToUpper(string(fn.Fn)), sqlbuild.QuoteIdent(fn.Field), sqlbuild.QuoteIdent(alias))
			}
		}

		sql := fmt.Sprintf(`SELECT %s FROM "%s"`, strings.Join(exprs, ", "), r.schema.TableName)
		if where.Clause != "" {
			sql += ` WHERE ` + where.Clause
		}
		if spec.GroupBy != "" {
			if err := al.Check(spec.GroupBy); err != nil {
				return fmt.Errorf("%s.Aggregate: group by: %w", r.schema.TableName, err)
			}
			sql += fmt.Sprintf(` GROUP BY %s`, sqlbuild.QuoteIdent(spec.GroupBy))
		}

		rows, err := conn.db().Query(txCtx, sql, where.Args...)
		if err != nil {
			return dberr.Parse(err, r.schema.TableName+".Aggregate")
		}
		defer rows.Close()

		result = driver.AggregateResult{Values: make(map[string]any)}
		if !rows.Next() {
			return rows.Err()
		}
		vals, err := rows.Values()
		if err != nil {
			return dberr.Parse(err, r.schema.TableName+".Aggregate.scan")
		}
		for i, fn := range spec.Functions {
			alias := fn.Alias
			if alias == "" {
				alias = fmt.Sprintf("%s_%s", fn.Fn, fn.Field)
			}
			if i < len(vals) {
				result.Values[alias] = vals[i]
			}
		}
		return nil
	})
	return result, err
}

// isValidAggregateFn reports whether fn is one of the SQL aggregate functions
// Aggregate knows how to emit. driver.AggregateFn is a plain string type, not
// a compiler-enforced enum, so a caller can construct any value — fn is
// interpolated directly into the SQL as a bare function-name token (it can't
// be identifier-quoted the way a column name can, since quoting would make
// it a column reference instead of a function call), so this exact-match
// check against the known set is the only defense against it carrying
// arbitrary SQL.
func isValidAggregateFn(fn driver.AggregateFn) bool {
	switch fn {
	case driver.AggregateFnCount, driver.AggregateFnSum, driver.AggregateFnAvg, driver.AggregateFnMin, driver.AggregateFnMax:
		return true
	default:
		return false
	}
}

// -------------------------------------------------------------------------
// Write operations
// -------------------------------------------------------------------------

// Create inserts a new record. TenantID is sourced from TenantContext in ctx.
func (r *Repository) Create(ctx context.Context, input driver.CreateInput) (*def.EntityRecord, error) {
	tc := tenant.FromContext(ctx) // panics if no TenantContext — intentional
	id := uuid.New()              // TODO: switch to UUIDv7 when available
	now := time.Now().UTC()

	// WithTx joins the caller's transaction when there is one and opens one
	// otherwise, so validation and the INSERT are always in the same
	// transaction and the probe's row locks survive until it commits. The
	// service layer already wraps this call (api/service.EntityService.Create);
	// establishing it here as well is what makes the guarantee a property of
	// the repository rather than of whoever happens to call it.
	var created *def.EntityRecord
	err := r.WithTx(ctx, func(txCtx context.Context) error {
		// Every Link/LinkList value must name a row this tenant can see.
		// Checked on the same connection the INSERT will use, so the
		// visibility test is the request's own RLS scope — the foreign key
		// cannot do this, because PostgreSQL evaluates FK checks with RLS
		// bypassed. See link_references.go.
		if err := r.checkLinkReferences(txCtx, input.Data); err != nil {
			return err
		}
		if err := r.checkDynamicLinkReferences(txCtx, input.Data); err != nil {
			return err
		}

		conn := connFromContext(txCtx, r.pool)
		var cerr error
		if r.schema.IsSystem {
			created, cerr = r.createSystem(txCtx, conn.db(), id, tc.TenantID, input, now)
		} else {
			created, cerr = r.createCustom(txCtx, conn.db(), id, tc.TenantID, input, now)
		}
		return cerr
	})
	if err != nil {
		return nil, err
	}
	return created, nil
}

func (r *Repository) createSystem(ctx context.Context, db execer, id, tenantID uuid.UUID, input driver.CreateInput, now time.Time) (*def.EntityRecord, error) {
	fieldNames := r.sortedFieldNames()
	hasTenantID := r.schema.Scope != def.ScopeSystem
	hasUpdatedAt := r.schema.HasUpdatedAt
	hasCustomFields := r.schema.HasCustomFields

	cols := make([]string, 0, 4+len(fieldNames)+1)
	args := make([]any, 0, 4+len(fieldNames)+1)
	cols = append(cols, `"id"`)
	args = append(args, id)
	if hasTenantID {
		cols = append(cols, `"tenant_id"`)
		args = append(args, tenantID)
	}
	cols = append(cols, `"created_at"`)
	args = append(args, now)
	if hasUpdatedAt {
		cols = append(cols, `"updated_at"`)
		args = append(args, now)
	}

	for _, name := range fieldNames {
		cols = append(cols, fmt.Sprintf(`"%s"`, name))
		args = append(args, input.Data[name])
	}
	if len(input.CustomFields) > 0 {
		if !hasCustomFields {
			return nil, fmt.Errorf("%s.Create: entity does not support custom_fields (no such column on this table)", r.schema.TableName)
		}
		cfJSON, err := json.Marshal(input.CustomFields)
		if err != nil {
			return nil, fmt.Errorf("%s.Create: marshal custom_fields: %w", r.schema.TableName, err)
		}
		cols = append(cols, `"custom_fields"`)
		args = append(args, cfJSON)
	}

	placeholders := make([]string, len(args))
	for i := range args {
		placeholders[i] = fmt.Sprintf("$%d", i+1)
	}

	sql := fmt.Sprintf(
		`INSERT INTO "%s" (%s) VALUES (%s)`,
		r.schema.TableName,
		strings.Join(cols, ", "),
		strings.Join(placeholders, ", "),
	)
	if _, err := db.Exec(ctx, sql, args...); err != nil {
		return nil, dberr.Parse(err, r.schema.TableName+".Create")
	}
	return r.getWithDB(ctx, db, id)
}

func (r *Repository) createCustom(ctx context.Context, db execer, id, tenantID uuid.UUID, input driver.CreateInput, now time.Time) (*def.EntityRecord, error) {
	dataJSON, err := json.Marshal(input.Data)
	if err != nil {
		return nil, fmt.Errorf("%s.Create: marshal data: %w", r.schema.TableName, err)
	}
	sql := fmt.Sprintf(
		`INSERT INTO "%s" (id, tenant_id, data, created_at, updated_at) VALUES ($1, $2, $3, $4, $5)`,
		r.schema.TableName,
	)
	if _, err := db.Exec(ctx, sql, id, tenantID, dataJSON, now, now); err != nil {
		return nil, dberr.Parse(err, r.schema.TableName+".Create")
	}
	return r.getWithDB(ctx, db, id)
}

// Update applies a partial patch to an existing record.
func (r *Repository) Update(ctx context.Context, id uuid.UUID, input driver.UpdateInput) (*def.EntityRecord, error) {
	now := time.Now().UTC()

	// Same transaction guarantee as Create — see its comment.
	var updated *def.EntityRecord
	err := r.WithTx(ctx, func(txCtx context.Context) error {
		// Same tenant-scoped reference checks as Create — see their comments there.
		if err := r.checkLinkReferences(txCtx, input.Data); err != nil {
			return err
		}
		if err := r.checkDynamicLinkReferences(txCtx, input.Data); err != nil {
			return err
		}

		conn := connFromContext(txCtx, r.pool)
		var uerr error
		if r.schema.IsSystem {
			updated, uerr = r.updateSystem(txCtx, conn.db(), id, input, now)
		} else {
			updated, uerr = r.updateCustom(txCtx, conn.db(), id, input, now)
		}
		return uerr
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

func (r *Repository) updateSystem(ctx context.Context, db execer, id uuid.UUID, input driver.UpdateInput, now time.Time) (*def.EntityRecord, error) {
	if len(input.Data) == 0 && len(input.CustomFields) == 0 {
		return r.getWithDB(ctx, db, id)
	}
	var sets []string
	var args []any
	if r.schema.HasUpdatedAt {
		sets = append(sets, `"updated_at" = $1`)
		args = append(args, now)
	}
	for field, val := range input.Data {
		if err := r.checkWritableField(field); err != nil {
			return nil, fmt.Errorf("%s.Update: %w", r.schema.TableName, err)
		}
		args = append(args, val)
		sets = append(sets, fmt.Sprintf(`%s = $%d`, sqlbuild.QuoteIdent(field), len(args)))
	}
	if len(input.CustomFields) > 0 {
		if !r.schema.HasCustomFields {
			return nil, fmt.Errorf("%s.Update: entity does not support custom_fields (no such column on this table)", r.schema.TableName)
		}
		cfJSON, err := json.Marshal(input.CustomFields)
		if err != nil {
			return nil, fmt.Errorf("%s.Update: marshal custom_fields: %w", r.schema.TableName, err)
		}
		args = append(args, cfJSON)
		sets = append(sets, fmt.Sprintf(`"custom_fields" = "custom_fields" || $%d`, len(args)))
	}
	if len(sets) == 0 {
		// Nothing left to set (e.g. a no-op Data-less Update on a table with
		// no updated_at to bump) — avoid emitting "UPDATE t SET WHERE ...".
		//
		// A stale expectation is still refused here. Returning the current
		// record would report success against a version the caller no longer
		// holds, which is the one answer optimistic concurrency must never
		// give, however little the statement would have changed.
		if input.ExpectedRowVersion != nil {
			cur, err := r.getWithDB(ctx, db, id)
			if err != nil {
				return nil, err
			}
			if cur.RowVersion != *input.ExpectedRowVersion {
				return nil, &runtime.ConflictError{
					EntityName: r.schema.TableName,
					ID:         id.String(),
					Expected:   *input.ExpectedRowVersion,
					Actual:     cur.RowVersion,
				}
			}
			return cur, nil
		}
		return r.getWithDB(ctx, db, id)
	}
	// Always bump the token, so a concurrent reader's expectation goes stale
	// the moment this row changes — whether or not THIS caller asked for a
	// check. An update that skipped the increment would let the next writer
	// succeed against a version that no longer describes the row.
	sets = append(sets, `"row_version" = "row_version" + 1`)

	args = append(args, id)
	where := fmt.Sprintf(`"id" = $%d`, len(args))
	if input.ExpectedRowVersion != nil {
		args = append(args, *input.ExpectedRowVersion)
		where += fmt.Sprintf(` AND "row_version" = $%d`, len(args))
	}
	sql := fmt.Sprintf(`UPDATE "%s" SET %s WHERE %s`, r.schema.TableName, strings.Join(sets, ", "), where)
	tag, err := db.Exec(ctx, sql, args...)
	if err != nil {
		return nil, dberr.Parse(err, r.schema.TableName+".Update")
	}
	if tag.RowsAffected() == 0 {
		return nil, r.explainNoMatch(ctx, db, id, input.ExpectedRowVersion, "Update")
	}
	return r.getWithDB(ctx, db, id)
}

// checkWritableField reports an error unless field is one of the entity's own
// declared business fields (r.schema.FieldsByName).
//
// This is deliberately narrower than sqlbuild.NewAllowlist, which also
// permits the standard framework columns (id, tenant_id, created_at,
// updated_at, deleted_at) — that is correct for a read context (ORDER BY,
// GROUP BY: sorting/grouping by tenant_id or created_at is legitimate), but
// wrong for a write context. updateSystem/BulkUpdate build their SET clause
// directly from client-supplied map keys (input.Data / patch.Set — for
// Update, that map ultimately originates from the raw JSON body of
// PATCH /api/v1/entities/:entity/:id with no key restriction upstream), so
// letting "tenant_id" or "id" through this check would let a caller
// reassign a record's tenant or primary key via a normal field update,
// regardless of whether the identifier itself is safely quoted. Excluding
// them here removes that as a possibility structurally, rather than relying
// solely on RLS's WITH CHECK to reject the resulting cross-tenant row after
// the fact.
//
// The rejection is a *runtime.ValidationError naming the field, not a bare
// error. Sending an unknown or framework-managed key is a bad request, and a
// bad request must come back as a 422 the caller can act on — before this,
// `PATCH {"tenant_id": "<other tenant>"}` was correctly refused but answered
// with `{"code":"internal_error"}`, which reads as "the server broke" rather
// than "you may not write that field".
func (r *Repository) checkWritableField(field string) error {
	if _, ok := r.schema.FieldsByName[field]; ok {
		return nil
	}
	// A dynamic link's companion type column is as writable as its value
	// column: refusing it would make the pair unsettable and the reference
	// meaningless.
	for _, dl := range r.schema.DynamicLookups {
		if field == dl.TypeColumn {
			return nil
		}
	}
	for _, f := range r.schema.Fields {
		if f.Name == field {
			return nil
		}
	}
	return &runtime.ValidationError{Fields: map[string]string{
		field: fmt.Sprintf("%q is not a writable field on %s", field, r.schema.QualifiedName),
	}}
}

func (r *Repository) updateCustom(ctx context.Context, db execer, id uuid.UUID, input driver.UpdateInput, now time.Time) (*def.EntityRecord, error) {
	if len(input.Data) == 0 {
		return r.getWithDB(ctx, db, id)
	}
	// Same allowlist as updateSystem's checkWritableField calls below — a
	// custom entity's jsonb "data" column is just as much a declared-fields
	// write target as a system entity's real columns are, and skipping this
	// check here (unlike updateSystem) would let any unknown key merge into
	// "data" and persist forever, including synthetic "<field>_label" keys
	// that EntityService.resolveLinkLabels adds to every GET/Query response
	// — a client that PATCHes a GET response back verbatim must get the same
	// clear error a system entity would, not silent data pollution.
	for field := range input.Data {
		if err := r.checkWritableField(field); err != nil {
			return nil, fmt.Errorf("%s.Update: %w", r.schema.TableName, err)
		}
	}
	patchJSON, err := json.Marshal(input.Data)
	if err != nil {
		return nil, fmt.Errorf("%s.Update: marshal patch: %w", r.schema.TableName, err)
	}
	args := []any{patchJSON, now, id}
	sql := fmt.Sprintf(
		`UPDATE "%s" SET "data" = "data" || $1, "updated_at" = $2, "row_version" = "row_version" + 1 WHERE "id" = $3`,
		r.schema.TableName)
	if input.ExpectedRowVersion != nil {
		args = append(args, *input.ExpectedRowVersion)
		sql += ` AND "row_version" = $4`
	}
	tag, err := db.Exec(ctx, sql, args...)
	if err != nil {
		return nil, dberr.Parse(err, r.schema.TableName+".Update")
	}
	if tag.RowsAffected() == 0 {
		return nil, r.explainNoMatch(ctx, db, id, input.ExpectedRowVersion, "Update")
	}
	return r.getWithDB(ctx, db, id)
}

// Delete removes a record by ID.
func (r *Repository) Delete(ctx context.Context, id uuid.UUID, expectedRowVersion *int64) error {
	conn := connFromContext(ctx, r.pool)
	args := []any{id}
	sql := fmt.Sprintf(`DELETE FROM "%s" WHERE "id" = $1`, r.schema.TableName)
	if expectedRowVersion != nil {
		args = append(args, *expectedRowVersion)
		sql += ` AND "row_version" = $2`
	}
	tag, err := conn.db().Exec(ctx, sql, args...)
	if err != nil {
		return dberr.Parse(err, r.schema.TableName+".Delete")
	}
	if tag.RowsAffected() == 0 {
		return r.explainNoMatch(ctx, conn.db(), id, expectedRowVersion, "Delete")
	}
	return nil
}

// explainNoMatch turns "the statement matched no rows" into the error that
// says why, which the two cases need to be told apart for: a conflict is
// retryable after re-reading, a missing record is not. Reporting a conflict
// as 404 would tell someone editing a live record that it had been deleted.
//
// The extra SELECT runs only on the failure path, inside the same
// transaction, so it sees the row as the failed statement saw it.
func (r *Repository) explainNoMatch(
	ctx context.Context, db execer, id uuid.UUID, expected *int64, op string,
) error {
	notFound := &runtime.NotFoundError{EntityName: r.schema.TableName, ID: id.String()}
	if expected == nil {
		return notFound
	}
	var actual int64
	err := db.QueryRow(ctx,
		fmt.Sprintf(`SELECT "row_version" FROM "%s" WHERE "id" = $1`, r.schema.TableName), id,
	).Scan(&actual)
	if err != nil {
		// No row (or unreadable under RLS): absent, as far as this caller is
		// concerned. Never report a conflict we cannot evidence.
		return notFound
	}
	return &runtime.ConflictError{
		EntityName: r.schema.TableName,
		ID:         id.String(),
		Expected:   *expected,
		Actual:     actual,
	}
}

// BulkCreate inserts multiple records atomically using a single pgx.Batch round
// trip followed by one SELECT to fetch all inserted rows.
//
// All records are inserted in the same transaction. If any insert fails the
// entire batch is rolled back. Hooks do not run — BulkCreate is a direct
// repository operation for bulk-load and import scenarios.
//
// The empty-slice case returns (nil, nil) without touching the database.
func (r *Repository) BulkCreate(ctx context.Context, inputs []driver.CreateInput) ([]*def.EntityRecord, error) {
	if len(inputs) == 0 {
		return nil, nil
	}
	tc := tenant.FromContext(ctx)
	var results []*def.EntityRecord
	err := r.WithTx(ctx, func(txCtx context.Context) error {
		conn := connFromContext(txCtx, r.pool)
		db := conn.db()
		now := time.Now().UTC()
		// Same tenant-scoped Link/LinkList reference check the single-record
		// write performs — an import must not be a way around it.
		for _, in := range inputs {
			if err := r.checkLinkReferences(txCtx, in.Data); err != nil {
				return err
			}
			if err := r.checkDynamicLinkReferences(txCtx, in.Data); err != nil {
				return err
			}
		}
		var err error
		if r.schema.IsSystem {
			results, err = r.bulkCreateSystem(txCtx, db, tc.TenantID, inputs, now)
		} else {
			results, err = r.bulkCreateCustom(txCtx, db, tc.TenantID, inputs, now)
		}
		return err
	})
	return results, err
}

// bulkCreateSystem sends all system-entity INSERTs in one pgx.Batch, then
// fetches inserted rows with a single WHERE id = ANY($1) query.
func (r *Repository) bulkCreateSystem(ctx context.Context, db execer, tenantID uuid.UUID, inputs []driver.CreateInput, now time.Time) ([]*def.EntityRecord, error) {
	fieldNames := r.sortedFieldNames()

	// Determine whether any input carries custom_fields.
	hasCustomFields := false
	for _, inp := range inputs {
		if len(inp.CustomFields) > 0 {
			hasCustomFields = true
			break
		}
	}

	// Column list is constant across all rows.
	cols := make([]string, 0, 4+len(fieldNames)+1)
	cols = append(cols, `"id"`, `"tenant_id"`, `"created_at"`, `"updated_at"`)
	for _, name := range fieldNames {
		cols = append(cols, fmt.Sprintf(`"%s"`, name))
	}
	if hasCustomFields {
		cols = append(cols, `"custom_fields"`)
	}
	colList := strings.Join(cols, ", ")

	batch := &pgxlib.Batch{}
	ids := make([]uuid.UUID, len(inputs))

	for i, input := range inputs {
		id := uuid.New()
		ids[i] = id

		args := make([]any, 0, 4+len(fieldNames)+1)
		args = append(args, id, tenantID, now, now)
		for _, name := range fieldNames {
			args = append(args, input.Data[name])
		}
		if hasCustomFields {
			cfJSON, err := json.Marshal(input.CustomFields)
			if err != nil {
				return nil, fmt.Errorf("%s.BulkCreate[%d]: marshal custom_fields: %w", r.schema.TableName, i, err)
			}
			args = append(args, cfJSON)
		}

		placeholders := make([]string, len(args))
		for j := range args {
			placeholders[j] = fmt.Sprintf("$%d", j+1)
		}
		sql := fmt.Sprintf(`INSERT INTO "%s" (%s) VALUES (%s)`,
			r.schema.TableName, colList, strings.Join(placeholders, ", "))
		batch.Queue(sql, args...)
	}

	if err := r.sendBatch(ctx, db, batch, len(inputs), r.schema.TableName+".BulkCreate"); err != nil {
		return nil, err
	}
	return r.getByIDs(ctx, db, ids)
}

// bulkCreateCustom sends all custom-entity INSERTs in one pgx.Batch.
func (r *Repository) bulkCreateCustom(ctx context.Context, db execer, tenantID uuid.UUID, inputs []driver.CreateInput, now time.Time) ([]*def.EntityRecord, error) {
	insertSQL := fmt.Sprintf(
		`INSERT INTO "%s" (id, tenant_id, data, created_at, updated_at) VALUES ($1, $2, $3, $4, $5)`,
		r.schema.TableName,
	)

	batch := &pgxlib.Batch{}
	ids := make([]uuid.UUID, len(inputs))

	for i, input := range inputs {
		id := uuid.New()
		ids[i] = id
		dataJSON, err := json.Marshal(input.Data)
		if err != nil {
			return nil, fmt.Errorf("%s.BulkCreate[%d]: marshal data: %w", r.schema.TableName, i, err)
		}
		batch.Queue(insertSQL, id, tenantID, dataJSON, now, now)
	}

	if err := r.sendBatch(ctx, db, batch, len(inputs), r.schema.TableName+".BulkCreate"); err != nil {
		return nil, err
	}
	return r.getByIDs(ctx, db, ids)
}

// sendBatch sends b and drains n Exec results. Any error stops draining and
// closes the BatchResults before returning.
func (r *Repository) sendBatch(ctx context.Context, db execer, b *pgxlib.Batch, n int, op string) error {
	br := db.SendBatch(ctx, b)
	for i := range n {
		if _, err := br.Exec(); err != nil {
			_ = br.Close()
			return dberr.Parse(err, fmt.Sprintf("%s[%d]", op, i))
		}
	}
	return br.Close()
}

// getByIDs fetches all records whose id is in the ids slice.
// Order matches insertion order (ORDER BY created_at, id for stability).
func (r *Repository) getByIDs(ctx context.Context, db execer, ids []uuid.UUID) ([]*def.EntityRecord, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	cols, scan := r.columnsAndScanner()
	sql := fmt.Sprintf(
		`SELECT %s FROM "%s" WHERE "id" = ANY($1) ORDER BY "created_at", "id"`,
		cols, r.schema.TableName,
	)
	rows, err := db.Query(ctx, sql, ids)
	if err != nil {
		return nil, dberr.Parse(err, r.schema.TableName+".BulkCreate.fetch")
	}
	defer rows.Close()
	results := make([]*def.EntityRecord, 0, len(ids))
	for rows.Next() {
		rec, err := scan(rows)
		if err != nil {
			return nil, dberr.Parse(err, r.schema.TableName+".BulkCreate.scan")
		}
		results = append(results, rec)
	}
	return results, rows.Err()
}

// BulkUpdate patches all records matching f. Hooks do not run.
func (r *Repository) BulkUpdate(ctx context.Context, f *filter.Filter, patch driver.Patch) (int64, error) {
	var affected int64
	err := r.WithTx(ctx, func(txCtx context.Context) error {
		n, err := r.bulkUpdateInTx(txCtx, f, patch)
		affected = n
		return err
	})
	return affected, err
}

// bulkUpdateInTx is BulkUpdate's body, always running inside a transaction.
//
// A bulk patch applies one set of values to every matching row, so any
// Link/LinkList/DynamicLink value it carries is known up front and is validated
// exactly once, against the same transaction that performs the UPDATE. Before
// this, BulkUpdate validated only that each patched field was writable
// (checkWritableField), which deliberately permits Link fields and a
// DynamicLink's companion type column — so a bulk patch was the one write path
// that could set a reference with no tenant-scoped check at all. The foreign key
// would still have caught a nonexistent target, but an FK is evaluated with RLS
// bypassed and so would have accepted another tenant's row; a DynamicLink had
// only its type CHECK and would have accepted any id.
//
// No HTTP route reaches BulkUpdate today and its two in-tree callers patch
// timestamps rather than references, so this closed a latent hole, not a live
// one. It is closed anyway because "unreachable today" is not a property the
// next caller inherits.
func (r *Repository) bulkUpdateInTx(ctx context.Context, f *filter.Filter, patch driver.Patch) (int64, error) {
	conn := connFromContext(ctx, r.pool)
	where, err := sqlbuild.BuildWithAllowlist(f, 0, r.allow)
	if err != nil {
		return 0, fmt.Errorf("%s.BulkUpdate: %w", r.schema.TableName, err)
	}

	// Validated in the same transaction as the UPDATE below, so the probe's
	// FOR KEY SHARE locks hold until this transaction ends. checkDynamicLink-
	// References also rejects a patch that sets only one half of a polymorphic
	// pair, which is what stops a bulk patch leaving a torn reference.
	if err := r.checkLinkReferences(ctx, patch.Set); err != nil {
		return 0, err
	}
	if err := r.checkDynamicLinkReferences(ctx, patch.Set); err != nil {
		return 0, err
	}

	now := time.Now().UTC()

	if r.schema.IsSystem {
		// BulkUpdate carries no per-row expectation — a filter-driven sweep
		// has not read any particular row — so it skips the check but still
		// increments, which is what keeps a concurrent single-row writer's
		// expectation from surviving a sweep that changed the row underneath
		// it (K0-5).
		sets := []string{`"updated_at" = $1`, `"row_version" = "row_version" + 1`}
		args := []any{now}
		for field, val := range patch.Set {
			if err := r.checkWritableField(field); err != nil {
				return 0, fmt.Errorf("%s.BulkUpdate: %w", r.schema.TableName, err)
			}
			args = append(args, val)
			sets = append(sets, fmt.Sprintf(`%s = $%d`, sqlbuild.QuoteIdent(field), len(args)))
		}
		// Shift where args after the SET args.
		whereArgs := make([]any, len(where.Args))
		copy(whereArgs, where.Args)
		whereOffset := len(args)
		shiftedClause := shiftParams(where.Clause, whereOffset)
		args = append(args, whereArgs...)

		sql := fmt.Sprintf(`UPDATE "%s" SET %s`, r.schema.TableName, strings.Join(sets, ", "))
		if shiftedClause != "" {
			sql += ` WHERE ` + shiftedClause
		}
		tag, err2 := conn.db().Exec(ctx, sql, args...)
		return tag.RowsAffected(), dberr.Parse(err2, r.schema.TableName+".BulkUpdate")
	}

	// Custom entity: merge patch into jsonb.
	patchJSON, err := json.Marshal(patch.Set)
	if err != nil {
		return 0, fmt.Errorf("%s.BulkUpdate: marshal patch: %w", r.schema.TableName, err)
	}
	// $1 = patchJSON, $2 = now; where args shift by 2.
	args := []any{patchJSON, now}
	shiftedClause := shiftParams(where.Clause, 2)
	args = append(args, where.Args...)
	// Increments without checking, for the same reason as the system branch.
	sql := fmt.Sprintf(
		`UPDATE "%s" SET "data" = "data" || $1, "updated_at" = $2, "row_version" = "row_version" + 1`,
		r.schema.TableName)
	if shiftedClause != "" {
		sql += ` WHERE ` + shiftedClause
	}
	tag, err2 := conn.db().Exec(ctx, sql, args...)
	return tag.RowsAffected(), dberr.Parse(err2, r.schema.TableName+".BulkUpdate")
}

// requireTx reports an error unless ctx carries an open transaction.
//
// It exists to make one contract explicit rather than incidental: an operation
// whose correctness depends on a row lock surviving until commit must run in
// the caller's transaction, not in one of its own. Reference validation is that
// operation — it probes target rows with FOR KEY SHARE (see
// link_references.go visibleIDs), and a lock taken in a transaction that then
// commits is a lock that is gone before the write it was meant to guard.
//
// Before this check, validation ran through withReadTx, which joins an existing
// transaction but otherwise opens and COMMITS one of its own. On the
// service-wrapped paths that was harmless, because EntityService.Create and
// Update already wrap the repository call in WithTx. On any path that did not,
// the probe's lock was released before the INSERT — the guarantee looked
// present and was not. Failing closed here means such a path is a loud error
// instead of a silent hole; Create, Update and BulkUpdate each establish the
// transaction themselves, so the error is unreachable from them by construction.
func (r *Repository) requireTx(ctx context.Context, op string) error {
	if tx.InTransaction(ctx) {
		return nil
	}
	return fmt.Errorf(
		"%s: %s requires an enclosing transaction (call Repository.WithTx): "+
			"a row lock taken outside the write transaction does not survive to its commit",
		r.schema.TableName, op)
}

// WithTx executes fn inside a database transaction.
func (r *Repository) WithTx(ctx context.Context, fn func(ctx context.Context) error) error {
	return withTenantWriteTx(ctx, r.pool, fn)
}

// withTenantWriteTx is WithTx's actual implementation, extracted as a
// package-level function for the same reason withTenantReadTx was (see its
// comment): it never touches a Repository's schema, only its pool. Transactor
// — the write boundary a platform service that owns its own tables needs,
// having no EntitySchema and no *Repository to call WithTx through — shares
// this exact path rather than reimplementing transaction lifecycle, panic
// safety and tenant-context establishment a second time.
func withTenantWriteTx(ctx context.Context, pool *pgxpool.Pool, fn func(ctx context.Context) error) error {
	existing := connFromContext(ctx, pool)
	if existing.InTx() {
		return fn(ctx)
	}

	pgxTx, err := pool.BeginTx(ctx, pgxlib.TxOptions{})
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}

	// committed guards the deferred rollback below. BeginTx checked out a
	// physical connection from the pool that only pgxTx.Commit or
	// pgxTx.Rollback returns to it (pgxpool's Tx wraps Release internally) —
	// if fn panics (e.g. tenant.FromContext's intentional panic on a missing
	// TenantContext, or any other caller bug), neither of the two explicit
	// call sites below would ever run, and the connection would stay
	// checked out forever, invisible to everything else using this pool.
	// This defer runs during panic unwinding regardless of whether it
	// recovers anything, so the rollback (which releases the connection)
	// always happens; because it does not call recover(), the panic
	// continues propagating normally afterward — this is deliberate: a
	// panic here means a real bug, and the caller should still see it as a
	// panic, not have it silently downgraded to an error return.
	committed := false
	defer func() {
		if !committed {
			_ = pgxTx.Rollback(ctx)
		}
	}()

	conn := &pgConn{pool: pool, txn: pgxTx}
	txCtx := tx.WithConn(ctx, conn)

	if tc, ok := tenant.TryFromContext(ctx); ok {
		if err := setTenantContext(txCtx, conn.db(), tc.TenantID.String()); err != nil {
			return fmt.Errorf("set_tenant_context: %w", err)
		}
	}

	if err := fn(txCtx); err != nil {
		return err
	}

	if err := pgxTx.Commit(ctx); err != nil {
		return err
	}
	committed = true
	return nil
}

// withReadTx executes fn — a read-only operation (Get/Query/Exists/Count/
// Aggregate) — on a connection that has correctly established the caller's
// tenant context, without weakening RLS and without depending on any
// ambient/previous state on a pooled connection (Phase 2 Step 7a).
//
// # Why this exists
//
// The production set_tenant_context() (migration/bootstrap/002_utilities.up.sql)
// sets the "awo.tenant_id" RLS GUC with set_config(..., true) — PostgreSQL's
// SET LOCAL semantics: the value is scoped to whichever single transaction
// set it, and is gone the instant that transaction ends. WithTx already
// gets this right for mutations: it opens a transaction, calls
// setTenantContext inside it, then runs its callback in that same
// transaction. Get/Query/Exists/Count/Aggregate, when called standalone
// (i.e. ctx carries no existing transaction — the common case for
// EntityService.Get/Query/Count/Exists, the HTTP GET/list handlers, and
// EntityService.Update/Delete's own opening Get), previously ran directly
// against the bare pool (pgx's own per-statement auto-commit) with no
// transaction of their own to carry that GUC into — meaning current_tenant_id()
// read NULL, and RLS's `tenant_id = current_tenant_id()` was never true for
// any row. Under RLS this fails closed (empty results), never leaks another
// tenant's data — but it also hides the caller's OWN, correctly-scoped
// records, which is a live correctness/availability defect, not just a
// theoretical one (empirically reproduced against the real, transaction-
// scoped production function with a multi-connection pool).
//
// # What this does
//
//   - If ctx already carries an active transaction (fn is being called from
//     inside WithTx, or a nested withReadTx/WithTx call, or a custom
//     action's own Tx) — run fn directly on it. Tenant context was already
//     established by whoever opened that transaction; opening a second one
//     here would be redundant and would NOT share the first one's GUC value
//     regardless (transactions don't nest their SET LOCAL scope).
//   - Otherwise, if ctx carries a tenant.TenantContext, open a short-lived
//     transaction, call setTenantContext inside it (exactly as WithTx does),
//     run fn, then commit — mirroring WithTx's own panic-safe
//     commit/rollback pattern so a panic in fn cannot leak the checked-out
//     connection.
//   - Otherwise (no tenant context at all — a genuinely tenant-less/system
//     call), run fn directly against the bare pool, unchanged from prior
//     behavior: current_tenant_id() reads NULL and RLS fails closed (zero
//     rows) for every tenant-scoped table — this is the existing, already-
//     tested "no ambient tenant → nothing visible, never everything visible"
//     contract (missing_tenant_context_test.go), preserved exactly, not
//     reinterpreted as "run the query for every tenant."
//
// This never trusts a caller-supplied tenant ID from request/record data —
// it only ever uses tenant.TryFromContext(ctx), the same context source
// WithTx uses. RLS remains the sole security boundary; this method only
// ensures the GUC RLS reads is actually set before the query that depends on
// it runs, on the same connection, within the same transaction — it does not
// add, remove, or duplicate any tenant_id predicate of its own.
//
// CORRECTION: an earlier version of this comment called tenant.TenantContext
// "the same authenticated context source". That was false and the false
// premise mattered. TenantResolver builds TenantContext from the
// client-supplied X-Tenant-ID header or subdomain and verifies only that the
// tenant exists and is ACTIVE — never that the caller belongs to it. Nothing
// reconciled it against the session's tenant, so a user holding an ordinary
// role in one tenant could read and write another tenant's rows by changing
// one header, with RLS faithfully enforcing the attacker's chosen tenant.
//
// That reconciliation now exists in api/middleware.RequireTenantMatch, which
// runs in the shared /api/v1 chain and rejects any request whose resolved
// tenant differs from its authenticated session tenant. So TenantContext IS
// authenticated for requests that arrive through that chain — but it is
// authenticated *there*, not here. Any caller that constructs a
// TenantContext outside that middleware (a background job, a test, a future
// entrypoint) is responsible for its provenance; this method cannot tell the
// difference and does not try to.
func (r *Repository) withReadTx(ctx context.Context, fn func(ctx context.Context) error) error {
	return withTenantReadTx(ctx, r.pool, fn)
}

// withTenantReadTx is withReadTx's actual implementation, extracted as a
// package-level function (it never touches a Repository's schema, only its
// pool) so LinkResolver.ResolveLinkLabels — which has no EntitySchema and no
// *Repository of its own to call withReadTx through — can share the exact
// same tenant-context-setting read path instead of reimplementing it, or
// worse, querying straight off the pool with no tenant context at all and
// relying on whichever role happens to be running to make that safe.
func withTenantReadTx(ctx context.Context, pool *pgxpool.Pool, fn func(ctx context.Context) error) error {
	existing := connFromContext(ctx, pool)
	if existing.InTx() {
		return fn(ctx)
	}

	tc, ok := tenant.TryFromContext(ctx)
	if !ok {
		return fn(ctx)
	}

	pgxTx, err := pool.BeginTx(ctx, pgxlib.TxOptions{})
	if err != nil {
		return fmt.Errorf("begin read transaction: %w", err)
	}

	// Same panic-safety pattern as WithTx (see its own comment): the defer
	// runs on panic unwinding regardless of recover(), so the connection is
	// always released back to the pool; it never recovers, so a panic in fn
	// still propagates to the caller as a panic.
	committed := false
	defer func() {
		if !committed {
			_ = pgxTx.Rollback(ctx)
		}
	}()

	conn := &pgConn{pool: pool, txn: pgxTx}
	txCtx := tx.WithConn(ctx, conn)

	if err := setTenantContext(txCtx, conn.db(), tc.TenantID.String()); err != nil {
		return fmt.Errorf("set_tenant_context: %w", err)
	}

	if err := fn(txCtx); err != nil {
		return err
	}

	if err := pgxTx.Commit(ctx); err != nil {
		return err
	}
	committed = true
	return nil
}

// -------------------------------------------------------------------------
// Internal helpers
// -------------------------------------------------------------------------

type rowScanner interface {
	Scan(dest ...any) error
}

func (r *Repository) columnsAndScanner() (string, func(rowScanner) (*def.EntityRecord, error)) {
	if r.schema.IsSystem {
		return r.systemColumnsAndScanner()
	}
	return r.customColumnsAndScanner()
}

// systemColumnsAndScanner builds the SELECT column list and row-scan
// destinations for a system entity, consulting the entity's actual declared
// column contract rather than assuming every system table has an identical
// set of framework-managed columns.
//
// Three framework-managed columns are conditional, each for a real,
// confirmed reason (see docs/00-overview/TECHNICAL_FINDINGS_AND_FUTURE_IMPROVEMENTS.md
// §B.7 for the evidence trail that found this):
//   - tenant_id: absent for ScopeSystem entities (platform_tenant — a tenant
//     row cannot reference its own tenant_id). hasTenantID below.
//   - updated_at: absent for entities that declare NoUpdatedAt — genuinely
//     immutable-after-create tables (iam_user_role, iam_api_token,
//     iam_session, iam_login_audit). hasUpdatedAt below.
//   - custom_fields: absent for entities that declare NoCustomFields —
//     hand-written platform tables (platform_tenant, every platform/iam
//     system entity) that predate the awo/generator convention of always
//     including one. hasCustomFields below.
func (r *Repository) systemColumnsAndScanner() (string, func(rowScanner) (*def.EntityRecord, error)) {
	table := r.schema.TableName
	fieldNames := r.sortedFieldNames()
	hasTenantID := r.schema.Scope != def.ScopeSystem
	hasUpdatedAt := r.schema.HasUpdatedAt
	hasCustomFields := r.schema.HasCustomFields

	colExprs := make([]string, 0, 4+len(fieldNames)+1)
	colExprs = append(colExprs, fmt.Sprintf(`"%s"."id"`, table))
	if hasTenantID {
		colExprs = append(colExprs, fmt.Sprintf(`"%s"."tenant_id"`, table))
	}
	colExprs = append(colExprs, fmt.Sprintf(`"%s"."created_at"`, table))
	if hasUpdatedAt {
		colExprs = append(colExprs, fmt.Sprintf(`"%s"."updated_at"`, table))
	}
	// row_version is on every entity table (migration/rowversion), so it is
	// read unconditionally: a caller cannot echo back an expectation it was
	// never given.
	colExprs = append(colExprs, fmt.Sprintf(`"%s"."row_version"`, table))
	for _, name := range fieldNames {
		colExprs = append(colExprs, fmt.Sprintf(`"%s"."%s"`, table, name))
	}
	if hasCustomFields {
		colExprs = append(colExprs, fmt.Sprintf(`"%s"."custom_fields"`, table))
	}

	scan := func(row rowScanner) (*def.EntityRecord, error) {
		rec := &def.EntityRecord{
			EntityName: table,
			Data:       make(map[string]any, len(fieldNames)),
		}
		dest := make([]any, 0, 4+len(fieldNames)+1)
		dest = append(dest, &rec.ID)
		if hasTenantID {
			dest = append(dest, &rec.TenantID)
		}
		dest = append(dest, &rec.CreatedAt)
		if hasUpdatedAt {
			dest = append(dest, &rec.UpdatedAt)
		}
		dest = append(dest, &rec.RowVersion)

		// R.8/§B.9: a generic `var v any` destination makes pgx/v5 decode a
		// uuid column as [16]byte, which encoding/json then marshals as 16
		// plain integers (fixed-size arrays get no special treatment, unlike
		// a []byte slice's automatic base64 encoding) — not a UUID string.
		// FieldTypeLink is the one case with live, confirmed evidence (the
		// Expense demo's submitted_by) and a real def.EntityRecord contract
		// to honor (def/record.go: "FieldTypeLink → uuid.UUID"), so it gets a
		// typed pgtype.UUID destination instead. FieldTypeLinkList has no
		// real entity using it anywhere in this repository (confirmed via
		// repository-wide search) and is deliberately NOT touched here —
		// fixing it without a real column to verify against would not meet
		// this fix's own "root cause and regression tests are clear" bar.
		// FieldTypeDynamicLink's value column is a uuid too, and gets the same
		// typed destination for the same reason: scanned into a bare `any`,
		// pgx/v5 decodes a uuid as [16]byte, which encoding/json marshals as
		// sixteen integers rather than a UUID string. The companion
		// "<field>_type" column is text and is absent from FieldsByName, so it
		// falls through to the generic destination, which is correct for it.
		isLink := make([]bool, len(fieldNames))
		for i, name := range fieldNames {
			switch r.schema.FieldsByName[name].Type {
			case def.FieldTypeLink, def.FieldTypeDynamicLink:
				isLink[i] = true
			}
		}
		fieldPtrs := make([]any, len(fieldNames))
		for i := range fieldNames {
			if isLink[i] {
				fieldPtrs[i] = &pgtype.UUID{}
			} else {
				var v any
				fieldPtrs[i] = &v
			}
			dest = append(dest, fieldPtrs[i])
		}
		var cfRaw []byte
		if hasCustomFields {
			dest = append(dest, &cfRaw)
		}

		if err := row.Scan(dest...); err != nil {
			return nil, err
		}
		if !hasUpdatedAt {
			// No updated_at column exists at all for this immutable-by-design
			// table — created_at is the only truthful "last modified" value.
			rec.UpdatedAt = rec.CreatedAt
		}
		for i, name := range fieldNames {
			if isLink[i] {
				pu := fieldPtrs[i].(*pgtype.UUID)
				if pu.Valid {
					rec.Data[name] = uuid.UUID(pu.Bytes)
				} else {
					rec.Data[name] = nil
				}
				continue
			}
			rec.Data[name] = *(fieldPtrs[i].(*any))
		}
		if hasCustomFields && len(cfRaw) > 0 {
			_ = json.Unmarshal(cfRaw, &rec.CustomFields)
		}
		return rec, nil
	}
	return strings.Join(colExprs, ", "), scan
}

func (r *Repository) customColumnsAndScanner() (string, func(rowScanner) (*def.EntityRecord, error)) {
	table := r.schema.TableName
	cols := fmt.Sprintf(
		`"%s"."id", "%s"."tenant_id", "%s"."data", "%s"."created_at", "%s"."updated_at", "%s"."row_version"`,
		table, table, table, table, table, table,
	)
	scan := func(row rowScanner) (*def.EntityRecord, error) {
		rec := &def.EntityRecord{EntityName: table}
		var dataRaw []byte
		if err := row.Scan(&rec.ID, &rec.TenantID, &dataRaw, &rec.CreatedAt, &rec.UpdatedAt, &rec.RowVersion); err != nil {
			return nil, err
		}
		if len(dataRaw) > 0 {
			_ = json.Unmarshal(dataRaw, &rec.Data)
		}
		if rec.Data == nil {
			rec.Data = make(map[string]any)
		}
		return rec, nil
	}
	return cols, scan
}

// sortedFieldNames returns the COLUMN names of this entity's declared fields,
// in a deterministic order (alphabetical). Consistent column order is required
// for INSERT/SELECT to match correctly.
//
// Columns, not field names: a FieldTypeDynamicLink field owns two columns —
// the value column, named after the field, and a "<field>_type" companion
// holding the target entity's qualified name. Both must appear in every
// SELECT and INSERT or a stored id does not reliably identify what it points
// at, which is the partial implementation the sprint brief forbids.
//
// The companion appears in def.EntityRecord.Data under its own column name,
// so a client reads and writes "attached_to" and "attached_to_type" as two
// ordinary fields. That keeps the API surface honest about what is stored
// without a second naming convention for callers to learn.
func (r *Repository) sortedFieldNames() []string {
	names := make([]string, 0, len(r.schema.FieldsByName)+2)
	for name := range r.schema.FieldsByName {
		names = append(names, name)
	}
	for _, dl := range r.schema.DynamicLookups {
		names = append(names, dl.TypeColumn)
	}
	// Simple insertion sort — field count is tiny (< 100).
	for i := 1; i < len(names); i++ {
		key := names[i]
		j := i - 1
		for j >= 0 && names[j] > key {
			names[j+1] = names[j]
			j--
		}
		names[j+1] = key
	}
	return names
}

// getWithDB fetches a record using a specific execer (useful inside transactions).
func (r *Repository) getWithDB(ctx context.Context, db execer, id uuid.UUID) (*def.EntityRecord, error) {
	cols, scan := r.columnsAndScanner()
	sql := fmt.Sprintf(`SELECT %s FROM "%s" WHERE "id" = $1 LIMIT 1`, cols, r.schema.TableName)
	rec, err := scan(db.QueryRow(ctx, sql, id))
	if err != nil {
		if err == pgxlib.ErrNoRows {
			return nil, &runtime.NotFoundError{EntityName: r.schema.TableName, ID: id.String()}
		}
		return nil, dberr.Parse(err, r.schema.TableName+".get")
	}
	return rec, nil
}

// shiftParams rewrites $1,$2,... in clause to $1+offset,$2+offset,...
// Used when prepending SET arguments before WHERE arguments.
func shiftParams(clause string, offset int) string {
	if clause == "" || offset == 0 {
		return clause
	}
	// Walk backwards through large-numbered params first to avoid double-replace.
	// Simple approach: use strings.Builder with character scanning.
	var sb strings.Builder
	i := 0
	for i < len(clause) {
		if clause[i] == '$' && i+1 < len(clause) {
			j := i + 1
			for j < len(clause) && clause[j] >= '0' && clause[j] <= '9' {
				j++
			}
			if j > i+1 {
				var n int
				fmt.Sscanf(clause[i+1:j], "%d", &n)
				sb.WriteString(fmt.Sprintf("$%d", n+offset))
				i = j
				continue
			}
		}
		sb.WriteByte(clause[i])
		i++
	}
	return sb.String()
}
