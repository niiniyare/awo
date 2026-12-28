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
	"awo.so/awo/runtime/tenant"
)

// EntityHandler handles CRUD + action operations for a single entity type.
type EntityHandler struct {
	schema  *compiler.EntitySchema
	svc     *service.EntityService
	actions *service.ActionContextFactory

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

// idempotentCreate runs a create under the caller's idempotency key.
//
// Everything happens in ONE transaction: the claim, the insert, its audit
// record, its outbox event and the stored result. repo.WithTx is reentrant,
// so svc.Create joins this transaction rather than opening a second one —
// which is what makes "the business effect and the record of it agree" true
// by construction rather than by timing.
func (h *EntityHandler) idempotentCreate(
	c *fiber.Ctx, body map[string]any, actor *def.Actor, key string,
) error {
	if h.idem == nil {
		return h.handleError(c, &runtime.BusinessError{
			Code: "idempotency.not_configured",
			Message: "this server cannot honour " + idempotencyHeader +
				"; retry without it only if a duplicate is acceptable",
			Status: 501,
		})
	}
	if len(key) > maxIdempotencyKeyLen {
		return h.handleError(c, &runtime.ValidationError{Fields: map[string]string{
			idempotencyHeader: fmt.Sprintf("must be at most %d characters", maxIdempotencyKeyLen),
		}})
	}

	tc, ok := tenant.TryFromContext(c.UserContext())
	if !ok {
		return h.handleError(c, &runtime.BusinessError{
			Code:    "idempotency.no_tenant",
			Message: "idempotency requires a resolved tenant",
			Status:  500,
		})
	}
	if actor == nil || actor.UserID == uuid.Nil {
		// The actor scopes the stored response. Without an authenticated
		// principal there is nothing to scope it to, and replaying across
		// principals is the one thing this must never do.
		return h.handleError(c, &runtime.BusinessError{
			Code:    "idempotency.no_actor",
			Message: "idempotency requires an authenticated principal",
			Status:  401,
		})
	}

	id := idempotency.Identity{
		TenantID: tc.TenantID,
		ActorID:  actor.UserID,
		// Operation, not just entity: the same key against create and
		// cancel are different requests.
		Operation: h.schema.QualifiedName + ":create",
		Key:       key,
	}
	hash := idempotency.Fingerprint(body)

	var (
		created  *def.EntityRecord
		replayed *idempotency.Record
		conflict *idempotency.Record
	)
	err := h.svc.WithTx(c.UserContext(), func(txCtx context.Context) error {
		outcome, rec, err := h.idem.Claim(txCtx, id, hash, idempotency.DefaultTTL)
		if err != nil {
			return err
		}
		switch outcome {
		case idempotency.OutcomeReplay:
			replayed = rec
			return nil
		case idempotency.OutcomeConflict:
			conflict = rec
			return nil
		case idempotency.OutcomeInProgress:
			return &runtime.BusinessError{
				Code:    "idempotency.in_progress",
				Message: "a request with this key is still being processed; retry shortly",
				Status:  409,
			}
		}

		created, err = h.svc.Create(txCtx, body, actor)
		if err != nil {
			return err
		}
		result, err := json.Marshal(h.recordToResponse(created))
		if err != nil {
			return fmt.Errorf("idempotency: encode result: %w", err)
		}
		return h.idem.Complete(txCtx, id, fiber.StatusCreated, result)
	})
	if err != nil {
		return h.handleError(c, err)
	}

	switch {
	case conflict != nil:
		return h.handleError(c, &runtime.ConflictError{
			EntityName: h.schema.QualifiedName,
			ID:         key,
		})
	case replayed != nil:
		// The stored body is replayed verbatim. It was produced by
		// recordToResponse for this same principal, so Sensitive fields were
		// already stripped before storage — a replay cannot widen what the
		// original response disclosed.
		c.Set(replayHeader, "true")
		c.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
		status := replayed.StatusCode
		if status == 0 {
			status = fiber.StatusCreated
		}
		return c.Status(status).Send(replayedEnvelope(replayed.Result))
	}
	return c.Status(fiber.StatusCreated).JSON(response.Success{Data: h.recordToResponse(created)})
}

// replayedEnvelope wraps a stored result in the standard success envelope,
// so a replay is byte-shaped like the original response rather than a
// differently-shaped payload the client has to special-case.
func replayedEnvelope(result []byte) []byte {
	if len(result) == 0 {
		result = []byte("null")
	}
	out := make([]byte, 0, len(result)+12)
	out = append(out, []byte(`{"data":`)...)
	out = append(out, result...)
	out = append(out, '}')
	return out
}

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
	if key := strings.TrimSpace(c.Get(idempotencyHeader)); key != "" {
		return h.idempotentCreate(c, body, actorFromContext(c), key)
	}
	created, err := h.svc.Create(c.UserContext(), body, actorFromContext(c))
	if err != nil {
		return h.handleError(c, err)
	}
	return c.Status(fiber.StatusCreated).JSON(response.Success{Data: h.recordToResponse(created)})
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
	updated, err := h.svc.Update(c.UserContext(), id, body, actorFromContext(c), expected)
	if err != nil {
		return h.handleError(c, err)
	}
	return c.JSON(response.Success{Data: h.recordToResponse(updated)})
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
	if err := h.svc.Delete(c.UserContext(), id, actorFromContext(c), expected); err != nil {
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
		IDs batchIDs `json:"ids"`
	}
	if err := c.BodyParser(&body); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(response.Wrap(&runtime.ValidationError{
			Fields: map[string]string{"ids": "request body must be {\"ids\": [\"<uuid>\", ...]} or {\"ids\": \"<uuid>,<uuid>\"}"},
		}))
	}
	if len(body.IDs) == 0 {
		return c.Status(fiber.StatusBadRequest).JSON(response.Wrap(&runtime.ValidationError{
			Fields: map[string]string{"ids": "at least one id is required"},
		}))
	}
	if len(body.IDs) > maxBatchDeleteIDs {
		return c.Status(fiber.StatusBadRequest).JSON(response.Wrap(&runtime.ValidationError{
			Fields: map[string]string{"ids": "too many ids in one request (max " + strconv.Itoa(maxBatchDeleteIDs) + ")"},
		}))
	}
	seen := make(map[uuid.UUID]bool, len(body.IDs))
	ids := make([]uuid.UUID, 0, len(body.IDs))
	for _, s := range body.IDs {
		id, err := uuid.Parse(s)
		if err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(response.Wrap(&runtime.ValidationError{
				Fields: map[string]string{"ids": "not a valid UUID: " + s},
			}))
		}
		// Dedupe: a repeated id (e.g. a stale duplicated frontend selection)
		// would otherwise delete the row once and then fail on its second
		// occurrence with NotFound inside the same transaction — rolling
		// back every row in the batch, including the one that legitimately
		// succeeded first. See this function's own doc comment on the
		// all-or-nothing transaction.
		if seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}

	actor := actorFromContext(c)
	deleted := 0
	err := h.svc.WithTx(c.UserContext(), func(txCtx context.Context) error {
		for _, id := range ids {
			// Batch delete is a filter-style sweep over explicit IDs with no
			// per-row expectation, matching BulkUpdate: nil skips the check.
			if err := h.svc.Delete(txCtx, id, actor, nil); err != nil {
				return &batchDeleteError{id: id, err: err}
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

// batchIDs unmarshals DeleteBatch's "ids" field from either a real JSON
// array of strings or a single comma-joined string — see DeleteBatch's own
// doc comment for why both are accepted. Empty elements from stray
// whitespace/commas (e.g. a trailing comma) are dropped rather than turned
// into a confusing "not a valid UUID: " error for an empty string.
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
	actionDef, ok := h.schema.ActionsByName[actionName]
	if !ok {
		return c.Status(fiber.StatusNotFound).JSON(response.Wrap(&runtime.BusinessError{
			Code:    "action.not_found",
			Message: "Action not found: " + actionName,
			Status:  404,
		}))
	}

	actor := actorFromContext(c)
	rt, err := h.actions.New(c.UserContext(), h.schema.QualifiedName, id, actor)
	if err != nil {
		slog.Error("failed to construct action runtime",
			"entity", h.schema.QualifiedName, "action", actionName, "err", err)
		return c.Status(fiber.StatusInternalServerError).JSON(response.Wrap(&runtime.BusinessError{
			Code:    "action.runtime_unavailable",
			Message: "Action runtime could not be constructed",
			Status:  500,
		}))
	}

	// One transaction for the whole action (K0-6).
	//
	// The handler used to be called bare. Anything it wrote through
	// ActionContext.Repo committed statement by statement, so a handler that
	// updated two records and failed between them left the first committed —
	// and an action that failed after writing reported the failure while
	// keeping the write. A handler could open its own transaction via
	// Runtime.Tx, but nothing required it, and the ones that did not were
	// indistinguishable from the ones that did.
	//
	// WithTx is reentrant: a handler that still calls Runtime.Tx joins this
	// transaction rather than nesting a second one, so no existing handler
	// changes behaviour beyond gaining atomicity.
	//
	// Not yet covered, and deliberately so: a custom action still writes no
	// audit record of its own and its writes are not row_version-checked
	// (def.ActionEntityRepo passes no expectation — see api/service's
	// action_repo.go). Both belong to the K1 executor, which takes ownership
	// of actions; wiring them here would mean building half an executor in
	// the HTTP layer and then removing it.
	var result any
	txErr := h.svc.WithTx(c.UserContext(), func(txCtx context.Context) error {
		actx := &def.ActionContext{
			Ctx:      txCtx,
			RecordID: id,
			Actor:    actor,
			Body:     c.Body(),
			Runtime:  rt,
		}
		var hErr error
		result, hErr = actionDef.HandlerFunc(actx)
		return hErr
	})
	if txErr != nil {
		return h.handleError(c, txErr)
	}
	return c.JSON(response.Success{Data: result})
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
