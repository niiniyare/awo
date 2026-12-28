// Package handler provides auto-generated CRUD handlers derived from
// CompiledSchema. Module authors never write custom CRUD handlers; the
// framework generates them from EntityDefinition declarations.
package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"

	"awo.so/awo/api/filterparse"
	"awo.so/awo/api/response"
	"awo.so/awo/api/service"
	"awo.so/awo/auth"
	"awo.so/awo/compiler"
	"awo.so/awo/def"
	"awo.so/awo/driver"
	"awo.so/awo/filter"
	"awo.so/awo/idempotency"
	"awo.so/awo/runtime"
)

// EntityHandler handles CRUD + action operations for a single entity type.
type EntityHandler struct {
	schema  *compiler.EntitySchema
	svc     *service.EntityService
	actions *service.ActionContextFactory

	// authz is the policy evaluator, so the executor enforces authorization
	// on every path rather than relying on route middleware alone — a
	// background job or internal caller reaching the executor directly gets
	// the same check an HTTP request does.
	authz auth.PolicyEvaluator

	// executor is built lazily by exec() and cached.
	executor *service.Executor

	// idem is the idempotency store. Nil disables idempotency, which is the
	// correct default for a deployment that has not run the migration yet:
	// a request carrying the header is then refused rather than silently
	// executed twice, because answering "I honoured your key" when nothing
	// recorded it is the one response that cannot be retried safely.
	idem idempotency.Store
}

// NewEntityHandler creates a handler for the given entity schema. actions is
// the shared, router-wide factory that constructs the canonical
// runtime.ActionContext for every action invocation (Phase 2 Step 4) — the
// same factory instance is passed to every entity's handler so any action
// can reach any other registered entity via Repo(entityName).
func NewEntityHandler(schema *compiler.EntitySchema, svc *service.EntityService, actions *service.ActionContextFactory) *EntityHandler {
	return &EntityHandler{schema: schema, svc: svc, actions: actions}
}

// WithIdempotency attaches the store that makes a repeated request produce
// one effect. Returns the handler for chaining.
func (h *EntityHandler) WithIdempotency(store idempotency.Store) *EntityHandler {
	h.idem = store
	h.executor = nil
	return h
}

// WithAuthz attaches the policy evaluator the executor consults.
func (h *EntityHandler) WithAuthz(a auth.PolicyEvaluator) *EntityHandler {
	h.authz = a
	h.executor = nil
	return h
}

// idempotencyHeader is the client-supplied key (ADR-027, unchanged from the
// Redis-backed design it replaces).
const idempotencyHeader = "X-Idempotency-Key"

// replayHeader marks a response served from a stored result rather than
// freshly executed, so a client can tell the two apart.
const replayHeader = "X-Idempotency-Replay"

// maxIdempotencyKeyLen bounds the stored key. The column is VARCHAR(255);
// refusing a longer key with a clear message beats a database error.
const maxIdempotencyKeyLen = 255

// List handles GET /api/v1/entities/:entity
func (h *EntityHandler) List(c *fiber.Ctx) error {
	page := c.QueryInt("page", 1)
	pageSize := c.QueryInt("page_size", 20)

	f, err := filterparse.FromQuery(c)
	if err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(response.Wrap(&runtime.ValidationError{
			Fields: map[string]string{"filter": err.Error()},
		}))
	}

	// AMIS sends orderBy=field&orderDir=asc|desc when the user clicks a column header.
	orderBy := c.Query("orderBy")

	// Every client-named column is checked against the entity's real columns
	// before any SQL is built, so an unknown field is a 400 naming the field
	// rather than a 500 from PostgreSQL. See api/handler/list_query.go.
	if err := validateQueryFields(f, orderBy, h.schema); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(response.Wrap(err))
	}

	// Free-text search: `?q=<term>` matches the entity's compiled SearchFields.
	// This is the one contract generated Link pickers search through, so the
	// same tenant scope, authorization and Sensitive-field stripping apply to
	// a picker's option list as to any other read of this entity.
	if raw, ok := searchTerm(c); ok {
		if len(h.schema.SearchFields) == 0 {
			return c.Status(fiber.StatusBadRequest).JSON(
				response.Wrap(searchUnsupportedError(h.schema)))
		}
		if sf := searchFilter(h.schema, raw); sf != nil {
			if f == nil {
				f = sf
			} else {
				f = filter.And(f, sf)
			}
		}
	}

	queryOpts := []driver.QueryOption{driver.WithPage(page, pageSize)}
	if orderBy != "" {
		queryOpts = append(queryOpts, driver.WithSort(orderBy, c.Query("orderDir") != "desc"))
	}

	records, info, err := h.svc.Query(
		c.UserContext(),
		f,
		queryOpts...,
	)
	if err != nil {
		return h.handleError(c, err)
	}

	data := make([]map[string]any, len(records))
	for i, rec := range records {
		data[i] = h.recordToResponse(rec)
	}
	return c.JSON(response.Success{
		Data: data,
		Meta: &response.Meta{
			Total:    info.Total,
			Page:     info.Page,
			PageSize: info.PageSize,
			HasMore:  info.HasNextPage,
		},
	})
}

// Get handles GET /api/v1/entities/:entity/:id
func (h *EntityHandler) Get(c *fiber.Ctx) error {
	id, err := parseUUID(c, "id")
	if err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(response.Wrap(&runtime.ValidationError{
			Fields: map[string]string{"id": "must be a valid UUID"},
		}))
	}
	rec, err := h.svc.Get(c.UserContext(), id)
	if err != nil {
		return h.handleError(c, err)
	}
	return c.JSON(response.Success{Data: h.recordToResponse(rec)})
}

// Create handles POST /api/v1/entities/:entity
func (h *EntityHandler) Create(c *fiber.Ctx) error {
	var body map[string]any
	if err := json.Unmarshal(c.Body(), &body); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(response.Wrap(&runtime.ValidationError{
			Fields: map[string]string{"_body": "invalid JSON"},
		}))
	}
	res, err := h.exec().Execute(c.UserContext(), service.Command{
		Entity:         h.schema.QualifiedName,
		Operation:      service.OpCreate,
		Data:           body,
		IdempotencyKey: strings.TrimSpace(c.Get(idempotencyHeader)),
		Body:           c.Body(),
	})
	if err != nil {
		return h.handleError(c, err)
	}
	if res.Replayed {
		c.Set(replayHeader, "true")
	}
	return c.Status(fiber.StatusCreated).JSON(response.Success{Data: h.recordToResponse(res.Record)})
}

// rowVersionField is the body field carrying the caller's expected
// row_version on a write. It is required on every API update and delete:
// defaulting a missing value to "no check" would make a forgotten field
// silently restore last-write-wins, which is the behaviour row_version
// exists to remove. Absent or malformed is a 422 naming the field.
const rowVersionField = "row_version"

// takeExpectedRowVersion removes rowVersionField from body and returns it.
// Removing matters: row_version is framework-managed, so leaving it in the
// patch would reach the repository's writable-field check and be refused as
// an unknown field — the caller would be punished for sending exactly what
// this handler asked for.
func takeExpectedRowVersion(body map[string]any) (*int64, error) {
	raw, ok := body[rowVersionField]
	if !ok {
		return nil, &runtime.ValidationError{Fields: map[string]string{
			rowVersionField: "required: send the row_version you read, so a concurrent change is detected",
		}}
	}
	delete(body, rowVersionField)

	var v int64
	switch n := raw.(type) {
	case float64: // encoding/json decodes every number into float64
		v = int64(n)
		if float64(v) != n {
			return nil, &runtime.ValidationError{Fields: map[string]string{
				rowVersionField: "must be a whole number",
			}}
		}
	case int64:
		v = n
	default:
		return nil, &runtime.ValidationError{Fields: map[string]string{
			rowVersionField: "must be a number",
		}}
	}
	if v < 1 {
		return nil, &runtime.ValidationError{Fields: map[string]string{
			rowVersionField: "must be 1 or greater",
		}}
	}
	return &v, nil
}

// Update handles PATCH /api/v1/entities/:entity/:id
func (h *EntityHandler) Update(c *fiber.Ctx) error {
	id, err := parseUUID(c, "id")
	if err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(response.Wrap(&runtime.ValidationError{
			Fields: map[string]string{"id": "must be a valid UUID"},
		}))
	}
	var body map[string]any
	if err := json.Unmarshal(c.Body(), &body); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(response.Wrap(&runtime.ValidationError{
			Fields: map[string]string{"_body": "invalid JSON"},
		}))
	}
	expected, err := takeExpectedRowVersion(body)
	if err != nil {
		return h.handleError(c, err)
	}
	res, err := h.exec().Execute(c.UserContext(), service.Command{
		Entity:             h.schema.QualifiedName,
		Operation:          service.OpUpdate,
		ID:                 id,
		Data:               body,
		ExpectedRowVersion: expected,
		IdempotencyKey:     strings.TrimSpace(c.Get(idempotencyHeader)),
		Body:               c.Body(),
	})
	if err != nil {
		return h.handleError(c, err)
	}
	if res.Replayed {
		c.Set(replayHeader, "true")
	}
	return c.JSON(response.Success{Data: h.recordToResponse(res.Record)})
}

// Delete handles DELETE /api/v1/entities/:entity/:id
func (h *EntityHandler) Delete(c *fiber.Ctx) error {
	id, err := parseUUID(c, "id")
	if err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(response.Wrap(&runtime.ValidationError{
			Fields: map[string]string{"id": "must be a valid UUID"},
		}))
	}
	// DELETE carries a body here. It is unusual but not disallowed, and the
	// alternative — a query parameter — would put a concurrency token in
	// access logs and browser history.
	var body map[string]any
	if len(c.Body()) > 0 {
		if err := json.Unmarshal(c.Body(), &body); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(response.Wrap(&runtime.ValidationError{
				Fields: map[string]string{"_body": "invalid JSON"},
			}))
		}
	} else {
		body = map[string]any{}
	}
	expected, err := takeExpectedRowVersion(body)
	if err != nil {
		return h.handleError(c, err)
	}
	if _, err := h.exec().Execute(c.UserContext(), service.Command{
		Entity:             h.schema.QualifiedName,
		Operation:          service.OpDelete,
		ID:                 id,
		ExpectedRowVersion: expected,
		IdempotencyKey:     strings.TrimSpace(c.Get(idempotencyHeader)),
	}); err != nil {
		return h.handleError(c, err)
	}
	return c.SendStatus(fiber.StatusNoContent)
}

// maxBatchDeleteIDs bounds a single bulk-delete request. Not a backend
// capacity limit — a sanity bound against an accidental or malicious
// request listing an unbounded number of IDs in one call.
const maxBatchDeleteIDs = 200

// DeleteBatch handles DELETE /api/v1/entities/:entity — the ids are always
// in the JSON body, never a query string or path segment, so there is no
// ambiguity with the single-record DELETE /:id route.
//
// The body's "ids" field accepts either a real JSON array of UUID strings
// (`{"ids": ["<uuid>", ...]}`) or a single comma-joined string
// (`{"ids": "<uuid>,<uuid>"}`) — see batchIDs' UnmarshalJSON.
//
// Confirmed against the real amis@6.7.0 SDK source (Table.renderBulkActions:
// `ids: p.map(e => e[primaryField]).filter(Boolean).join(",")`): the
// "${ids}" binding this file's own renderBulkActions (sdui/amis/renderer.go)
// uses always produces a comma-joined string, never a raw array — so the
// comma-string branch is the one every real amis bulk-delete request
// actually takes. The array branch is kept as defensive handling for any
// other caller of this generic endpoint (a non-amis API client sending a
// literal JSON array is a perfectly reasonable request), not dead code.
//
// Deliberately composed from the exact same per-record path as the
// single-record Delete above — EntityService.Delete, unchanged — run once
// per ID inside one outer transaction. This is not a new authorization,
// tenant/org-scope, lifecycle, or audit mechanism: every one of those is
// already enforced inside EntityService.Delete (Get is RLS-filtered by
// tenant/org; RunBeforeDelete enforces any lifecycle-restriction hook;
// RunAuditRecord writes the same audit trail a single delete would). The
// route itself is registered behind the same authz.RequirePermission
// middleware as every other mutation on this entity (api/router/router.go).
//
// All-or-nothing: repo.WithTx's existing InTx() short-circuit
// (contrib/pgx/repo.go) means every per-ID EntityService.Delete call below
// reuses this one outer transaction instead of opening its own — so the
// first ID that fails (not found, cross-tenant, cross-org, unauthorized,
// or lifecycle-restricted — EntityService.Delete returns the same real
// error for all of these as the single-record path already does) rolls
// back every row in the batch, including ones already "deleted" earlier
// in the loop. No partial deletion is possible.
func (h *EntityHandler) DeleteBatch(c *fiber.Ctx) error {
	var body struct {
		// Records is the version-aware form: every entry names the record
		// and the version the caller believes it holds.
		Records []batchDeleteRecord `json:"records"`
		// IDs is the former, unversioned form. Still parsed so that a caller
		// sending it gets a message naming the shape to use, rather than
		// "records is required" against a body that plainly has ids in it.
		IDs batchIDs `json:"ids"`
	}
	if err := c.BodyParser(&body); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(response.Wrap(&runtime.ValidationError{
			Fields: map[string]string{
				"records": `request body must be {"records": [{"id": "<uuid>", "row_version": <n>}, ...]}`,
			},
		}))
	}

	// An unversioned batch is refused rather than served.
	//
	// It used to delete without any expectation, which made it the one
	// mutation path that could lose a concurrent update — and the executor
	// refuses a delete with no expectation by design, so serving this shape
	// would mean either bypassing the executor or weakening it for every
	// caller. Refusing is the only option that keeps both invariants, and it
	// is a visible break rather than a silent one.
	if len(body.Records) == 0 && len(body.IDs) > 0 {
		return c.Status(fiber.StatusUnprocessableEntity).JSON(response.Wrap(&runtime.ValidationError{
			Fields: map[string]string{
				"ids": `unversioned batch delete is no longer accepted: send ` +
					`{"records": [{"id": "<uuid>", "row_version": <n>}, ...]} so each delete ` +
					`can be checked against the version you read`,
			},
		}))
	}
	if len(body.Records) == 0 {
		return c.Status(fiber.StatusBadRequest).JSON(response.Wrap(&runtime.ValidationError{
			Fields: map[string]string{"records": "at least one record is required"},
		}))
	}
	if len(body.Records) > maxBatchDeleteIDs {
		return c.Status(fiber.StatusBadRequest).JSON(response.Wrap(&runtime.ValidationError{
			Fields: map[string]string{
				"records": "too many records in one request (max " + strconv.Itoa(maxBatchDeleteIDs) + ")",
			},
		}))
	}

	type target struct {
		id      uuid.UUID
		version int64
	}
	seen := make(map[uuid.UUID]bool, len(body.Records))
	targets := make([]target, 0, len(body.Records))
	for i, rec := range body.Records {
		field := fmt.Sprintf("records[%d]", i)
		id, err := uuid.Parse(strings.TrimSpace(rec.ID))
		if err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(response.Wrap(&runtime.ValidationError{
				Fields: map[string]string{field + ".id": "not a valid UUID: " + rec.ID},
			}))
		}
		// Every record must carry an expectation. A batch where one entry
		// omits it would be a batch with one unprotected delete in it, which
		// is the whole defect in miniature.
		if rec.RowVersion == nil {
			return c.Status(fiber.StatusUnprocessableEntity).JSON(response.Wrap(&runtime.ValidationError{
				Fields: map[string]string{
					field + ".row_version": "required: send the row_version you read for this record",
				},
			}))
		}
		if *rec.RowVersion < 1 {
			return c.Status(fiber.StatusUnprocessableEntity).JSON(response.Wrap(&runtime.ValidationError{
				Fields: map[string]string{field + ".row_version": "must be 1 or greater"},
			}))
		}
		// Dedupe: a repeated id (a stale duplicated frontend selection)
		// would delete the row once and then fail on its second occurrence
		// with NotFound inside the same transaction, rolling back every row
		// in the batch including the one that legitimately succeeded.
		if seen[id] {
			continue
		}
		seen[id] = true
		targets = append(targets, target{id: id, version: *rec.RowVersion})
	}

	// One transaction for the whole batch, each delete going through the
	// executor so authorization, tenant isolation, the version check, field
	// roles, audit and the outbox event all apply per record exactly as they
	// do for a single delete. WithTx is reentrant, so each Execute joins
	// this transaction rather than opening its own — which is what makes a
	// single stale version roll the entire batch back.
	deleted := 0
	err := h.svc.WithTx(c.UserContext(), func(txCtx context.Context) error {
		for _, t := range targets {
			version := t.version
			if _, err := h.exec().Execute(txCtx, service.Command{
				Entity:             h.schema.QualifiedName,
				Operation:          service.OpDelete,
				ID:                 t.id,
				ExpectedRowVersion: &version,
			}); err != nil {
				return &batchDeleteError{id: t.id, err: err}
			}
			deleted++
		}
		return nil
	})
	if err != nil {
		return h.handleError(c, err)
	}
	return c.JSON(response.Success{Data: map[string]any{"deleted": deleted}})
}

// batchDeleteRecord is one entry of a version-aware batch delete.
type batchDeleteRecord struct {
	ID string `json:"id"`
	// RowVersion is a pointer so that "absent" is distinguishable from
	// "zero": a caller who omits it must be told, not silently given a
	// version no persisted row can hold.
	RowVersion *int64 `json:"row_version"`
}

type batchIDs []string

func (b *batchIDs) UnmarshalJSON(data []byte) error {
	var asArray []string
	if err := json.Unmarshal(data, &asArray); err == nil {
		*b = asArray
		return nil
	}
	var asString string
	if err := json.Unmarshal(data, &asString); err != nil {
		return err
	}
	var out batchIDs
	for _, part := range strings.Split(asString, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	*b = out
	return nil
}

// batchDeleteError names which id in a batch failed, without changing the
// underlying error's type — response.HTTPStatus/response.Wrap still see
// through to the real cause (not found, permission, lifecycle, etc.) via
// Unwrap, so the HTTP status and error code for the batch match exactly
// what that same id would have produced through the single-record route.
type batchDeleteError struct {
	id  uuid.UUID
	err error
}

func (e *batchDeleteError) Error() string {
	return "id " + e.id.String() + ": " + e.err.Error()
}

func (e *batchDeleteError) Unwrap() error { return e.err }

// Action handles POST /api/v1/{module}/{resource}/:id/{action}.
//
// actionName is passed in rather than read from the path. The router mounts
// one literal route per declared action ("/:id/submit"), so there is no
// ":action" path parameter to read — c.Params("action") returned the empty
// string, no entry matched in ActionsByName, and every custom action
// invocation answered 404 "Action not found: ". The defect was invisible
// because nothing exercised an action route over HTTP; the first test that
// did (api/router/action_transaction_pg_test.go) found it immediately.
func (h *EntityHandler) Action(c *fiber.Ctx, actionName string) error {
	id, err := parseUUID(c, "id")
	if err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(response.Wrap(&runtime.ValidationError{
			Fields: map[string]string{"id": "must be a valid UUID"},
		}))
	}

	// A body is optional on an action. When present it is decoded so that an
	// expected row_version can be read out of it, exactly as PATCH does.
	var body map[string]any
	if len(c.Body()) > 0 {
		if err := json.Unmarshal(c.Body(), &body); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(response.Wrap(&runtime.ValidationError{
				Fields: map[string]string{"_body": "invalid JSON"},
			}))
		}
	}

	// A lifecycle action changes the document, so it needs the same
	// concurrency protection as an update: without it, two clients reading
	// the same draft could both submit it. An action that changes no state
	// does not, so the expectation is required only when the declaration
	// says the action moves the document.
	var expected *int64
	if a, ok := h.schema.ActionsByName[actionName]; ok && a.To != "" {
		if body == nil {
			body = map[string]any{}
		}
		expected, err = takeExpectedRowVersion(body)
		if err != nil {
			return h.handleError(c, err)
		}
	}

	res, err := h.exec().Execute(c.UserContext(), service.Command{
		Entity:             h.schema.QualifiedName,
		Operation:          service.OpAction,
		Action:             actionName,
		ID:                 id,
		Data:               body,
		ExpectedRowVersion: expected,
		IdempotencyKey:     strings.TrimSpace(c.Get(idempotencyHeader)),
		Body:               c.Body(),
	})
	if err != nil {
		return h.handleError(c, err)
	}
	if res.Replayed {
		c.Set(replayHeader, "true")
	}
	// The handler's own return value is the action's result when it produced
	// one; otherwise the resulting record, so a pure transition still tells
	// the client what the document now looks like (its new state and its new
	// row_version, which the client needs for its next write).
	if res.ActionResult != nil {
		return c.JSON(response.Success{Data: res.ActionResult})
	}
	return c.JSON(response.Success{Data: h.recordToResponse(res.Record)})
}

// exec returns the executor for this entity, building it on first use from
// the collaborators the handler already holds.
//
// Built here rather than injected so that every route reaches the same
// enforcement boundary without the router having to thread a second object
// through: the executor is a view over the service, the evaluator and the
// idempotency store, not a separate subsystem.
func (h *EntityHandler) exec() *service.Executor {
	if h.executor != nil {
		return h.executor
	}
	x := service.NewExecutor(h.schema, h.svc).WithActions(h.actions)
	if h.authz != nil {
		x = x.WithAuthz(h.authz)
	}
	if h.idem != nil {
		x = x.WithIdempotency(h.idem)
	}
	h.executor = x
	return x
}

// -------------------------------------------------------------------------
// Helpers
// -------------------------------------------------------------------------

func (h *EntityHandler) handleError(c *fiber.Ctx, err error) error {
	status := response.HTTPStatus(err)
	if status >= 500 {
		slog.Error("unhandled error",
			"request_id", c.Locals("request_id"),
			"tenant_id", c.Locals("tenant_id"),
			"entity", h.schema.QualifiedName,
			"err", err,
		)
	}
	return c.Status(status).JSON(response.Wrap(err))
}

// recordToResponse serializes a record for an API response and removes every
// field the entity metadata marks Sensitive.
//
// # Why this exists
//
// def.FieldDef.Sensitive documents itself as excluding the field "from
// structured logs and standard API" responses, and
// platform/iam/migrations/001_iam_user.up.sql states that password_hash is
// "Hidden from API responses (Sensitive=true in EntityDefinition)". Neither
// was true: Sensitive was honoured by the audit sanitizer and the OpenAPI
// generator, but recordToMap copied rec.Data wholesale into the response, so
// a Sensitive field was returned to any caller authorized to read the record
// at all. The compiled schema had carried SensitiveFields all along; nothing
// consumed it on the response path.
//
// Stripping happens here, at the single serialization point shared by List,
// Get, Create and Update, so no generated route can forget it.
//
// Scope, stated plainly: this is read protection for Sensitive fields. It is
// NOT field-level authorization by role — a caller who may read the record
// still sees every non-Sensitive field. FieldDef.Hidden remains a
// presentation hint and is deliberately NOT treated as a security control
// here; see its documentation in def/field.go.
func (h *EntityHandler) recordToResponse(rec *def.EntityRecord) map[string]any {
	m := recordToMap(rec)
	if m == nil || h.schema == nil {
		return m
	}
	for field := range h.schema.SensitiveFields {
		delete(m, field)
	}
	return m
}

func recordToMap(rec *def.EntityRecord) map[string]any {
	if rec == nil {
		return nil
	}
	m := map[string]any{
		"id":         rec.ID,
		"tenant_id":  rec.TenantID,
		"created_at": rec.CreatedAt,
		"updated_at": rec.UpdatedAt,
		// The client cannot send an expected row_version on its next write
		// unless a read gave it one, so every response that carries a record
		// carries its token.
		rowVersionField: rec.RowVersion,
	}
	for k, v := range rec.Data {
		m[k] = v
	}
	for k, v := range rec.CustomFields {
		m[k] = v
	}
	return m
}

func parseUUID(c *fiber.Ctx, param string) (uuid.UUID, error) {
	return uuid.Parse(c.Params(param))
}

func actorFromContext(c *fiber.Ctx) *def.Actor {
	// Use the ViewerContext stored by RequireAuth — it carries the full identity
	// (UserID, ServiceAccountID, TenantID, Roles) rather than just a user_id local.
	viewer, ok := c.Locals("viewer").(auth.ViewerContext)
	if !ok || viewer == nil {
		return nil
	}
	return viewer.Actor()
}
