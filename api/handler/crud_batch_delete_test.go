package handler_test

// Request-contract tests for EntityHandler.DeleteBatch — the explicit
// {"ids": [...]} JSON body shape, and its validation before anything
// touches EntityService (so these need no database: a nil service never
// gets called for any of the invalid-input cases below, which is itself
// part of what's being verified — an invalid request must fail before
// reaching the delete path at all).

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/fiber/v2/middleware/recover"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"awo.so/awo/api/handler"
	"awo.so/awo/compiler"
	"awo.so/awo/def"
	"awo.so/awo/registry"
)

func batchDeleteTestSchema(t *testing.T) *compiler.EntitySchema {
	t.Helper()
	d := &def.SystemDefinition{
		Name:   "batchdel_probe",
		Module: "test",
		Label:  "Batch Delete Probe",
		Fields: []def.FieldDef{{Name: "status", Type: def.FieldTypeData}},
	}
	reg, err := registry.BuildFrom([]def.EntityDefinition{d})
	require.NoError(t, err)
	schema, err := compiler.Compile(reg)
	require.NoError(t, err)
	es := schema.ByName["test_batchdel_probe"]
	require.NotNil(t, es)
	return es
}

func newBatchDeleteTestApp(t *testing.T) *fiber.App {
	t.Helper()
	// svc/actions are nil: every case tested here must fail validation
	// before the handler ever touches them.
	h := handler.NewEntityHandler(batchDeleteTestSchema(t), nil, nil)
	app := fiber.New()
	// svc is nil above — recover() converts the resulting nil-pointer panic
	// (once request parsing/validation succeeds and the handler tries to
	// actually call svc.WithTx) into a clean 500 instead of crashing the
	// test, so "did validation reject this body" stays distinguishable
	// from "validation passed, something downstream failed".
	app.Use(recover.New())
	app.Delete("/items", h.DeleteBatch)
	return app
}

func TestDeleteBatch_MissingBody_Rejected(t *testing.T) {
	app := newBatchDeleteTestApp(t)
	req := httptest.NewRequest("DELETE", "/items", nil)
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	assert.Equal(t, 400, resp.StatusCode)
}

func TestDeleteBatch_EmptyIDs_Rejected(t *testing.T) {
	app := newBatchDeleteTestApp(t)
	req := httptest.NewRequest("DELETE", "/items", strings.NewReader(`{"records":[]}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	assert.Equal(t, 400, resp.StatusCode, "an empty ids array must be rejected, not treated as a no-op success")
}

func TestDeleteBatch_InvalidUUID_Rejected(t *testing.T) {
	app := newBatchDeleteTestApp(t)
	req := httptest.NewRequest("DELETE", "/items",
		strings.NewReader(`{"records":[{"id":"not-a-uuid","row_version":1}]}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	assert.Equal(t, 400, resp.StatusCode, "a malformed id must be rejected before any delete is attempted")
}

// TestDeleteBatch_UnversionedIDsRefused replaces the two tests that asserted
// the "ids" shape was accepted — as a bare array and as the comma-joined
// string AMIS 6.7.0's bulk-action mapping can produce.
//
// That shape carried no expected row_version, which made batch delete the one
// mutation path able to lose a concurrent update. The executor refuses a
// delete without an expectation by design, so serving "ids" would mean either
// bypassing the executor or weakening it for every caller. It is refused
// instead, with a message naming the shape to send — a visible break rather
// than a silent one.
//
// This is an API change: an AMIS bulk-delete action must now send records
// with a row_version per row.
func TestDeleteBatch_UnversionedIDsRefused(t *testing.T) {
	for name, body := range map[string]string{
		"json array":                        `{"ids":["11111111-1111-1111-1111-111111111111"]}`,
		"comma-joined string (AMIS ${ids})": `{"ids":"11111111-1111-1111-1111-111111111111,22222222-2222-2222-2222-222222222222"}`,
	} {
		t.Run(name, func(t *testing.T) {
			app := newBatchDeleteTestApp(t)
			req := httptest.NewRequest("DELETE", "/items", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			resp, err := app.Test(req)
			require.NoError(t, err)
			assert.Equal(t, 422, resp.StatusCode,
				"an unversioned batch must be refused, not served without a version check")
		})
	}
}

// TestDeleteBatch_MissingRowVersionRefused: one entry without an expectation
// is one unprotected delete inside an otherwise protected batch.
func TestDeleteBatch_MissingRowVersionRefused(t *testing.T) {
	app := newBatchDeleteTestApp(t)
	body := `{"records":[{"id":"11111111-1111-1111-1111-111111111111","row_version":1},` +
		`{"id":"22222222-2222-2222-2222-222222222222"}]}`
	req := httptest.NewRequest("DELETE", "/items", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	assert.Equal(t, 422, resp.StatusCode,
		"every record in the batch must carry an expected row_version")
}

func TestDeleteBatch_TooManyIDs_Rejected(t *testing.T) {
	app := newBatchDeleteTestApp(t)
	recs := make([]string, 201)
	for i := range recs {
		recs[i] = `{"id":"00000000-0000-0000-0000-000000000001","row_version":1}`
	}
	body := `{"records":[` + strings.Join(recs, ",") + `]}`
	req := httptest.NewRequest("DELETE", "/items", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	assert.Equal(t, 400, resp.StatusCode, "an unreasonably large batch must be rejected by the sanity bound")
}
