package runtime_test

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"

	"awo.so/awo/audit"
	"awo.so/awo/compiler"
	"awo.so/awo/def"
	"awo.so/awo/naming"
	"awo.so/awo/registry"
	"awo.so/awo/runtime"
	"awo.so/awo/runtime/tenant"
	"awo.so/awo/testing/fakecache"
)

// Naming series allocation had two independent faults, either of which alone
// made the feature dead:
//
//   - Pipeline.WithNamingService had no callers anywhere, so p.naming was
//     always nil and the allocation step was skipped outright.
//   - applyNamingSeries returns early when record.TenantID is zero, and
//     RunBeforeCreate never set it — the record it builds carries no tenant.
//     So even with a service attached, nothing was ever allocated.
//
// An entity declaring a NamingSeries field therefore persisted an empty
// identifier, with no error and no log line. These tests cover the second
// fault, which is the one inside the pipeline; the wiring is covered by the
// serve path.

func namingSchema(t *testing.T) *compiler.CompiledSchema {
	t.Helper()
	d := &def.SystemDefinition{
		Name:   "namingprobe",
		Module: "test",
		Label:  "NamingProbe",
		Fields: []def.FieldDef{
			{Name: "code", Type: def.FieldTypeNamingSeries, Label: "Code", Series: "INV-{SEQ:4}"},
			{Name: "label", Type: def.FieldTypeData, Label: "Label"},
		},
	}
	reg, err := registry.BuildFrom([]def.EntityDefinition{d})
	if err != nil {
		t.Fatalf("BuildFrom: %v", err)
	}
	schema, err := compiler.Compile(reg)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	return schema
}

func TestRunBeforeCreate_AllocatesNamingSeriesFromTheContextTenant(t *testing.T) {
	schema := namingSchema(t)
	p := runtime.NewPipeline(schema, audit.NoopAuditWriter{}).
		WithNamingService(newTestNamingService(t))

	tenantID := uuid.New()
	ctx := tenant.WithContext(context.Background(), tenant.TenantContext{TenantID: tenantID})

	rec, err := p.RunBeforeCreate(&runtime.CreateContext{
		Ctx:        ctx,
		EntityName: "test_namingprobe",
		Data:       map[string]any{"label": "x"},
		Actor:      &def.Actor{UserID: uuid.New(), TenantID: tenantID},
	})
	if err != nil {
		t.Fatalf("RunBeforeCreate: %v", err)
	}

	got := rec.GetString("code")
	if got == "" {
		t.Fatal("the NamingSeries field was left empty: the record would persist with no " +
			"identifier, silently, because the tenant was never put on the record")
	}
	if got == "INV-{SEQ:4}" {
		t.Fatalf("allocated the literal pattern %q: the SEQ token was never expanded", got)
	}
	if !strings.HasPrefix(got, "INV-") || len(got) != len("INV-0001") {
		t.Errorf("allocated %q, want INV- followed by a four-digit sequence", got)
	}
	if rec.TenantID != tenantID {
		t.Errorf("record.TenantID = %v, want %v: allocation must be scoped to the "+
			"calling tenant, or two tenants share a counter", rec.TenantID, tenantID)
	}
}

// TestRunBeforeCreate_KeepsAManuallySuppliedSeriesValue guards the override
// path, which must keep working now that allocation actually runs.
func TestRunBeforeCreate_KeepsAManuallySuppliedSeriesValue(t *testing.T) {
	schema := namingSchema(t)
	p := runtime.NewPipeline(schema, audit.NoopAuditWriter{}).
		WithNamingService(newTestNamingService(t))

	ctx := tenant.WithContext(context.Background(), tenant.TenantContext{TenantID: uuid.New()})
	rec, err := p.RunBeforeCreate(&runtime.CreateContext{
		Ctx:        ctx,
		EntityName: "test_namingprobe",
		Data:       map[string]any{"code": "INV-9999", "label": "x"},
	})
	if err != nil {
		t.Fatalf("RunBeforeCreate: %v", err)
	}
	if got := rec.GetString("code"); got != "INV-9999" {
		t.Errorf("code = %q, want the caller's own INV-9999 to be preserved", got)
	}
}

func newTestNamingService(t *testing.T) *naming.NamingSeriesService {
	t.Helper()
	return naming.NewNamingSeriesService(fakecache.New())
}

// ── Deferred allocation (CreateBatch) ───────────────────────────────────────
//
// CreateBatch must validate every row before deciding what to insert, so its
// validation pass cannot run inside the insert transaction. Allocation does
// not have to follow it there: deferring means a row validation rejects has
// taken no identifier. Before this, assembling a batch allocated a number per
// row during validation, so dropping invalid rows burned their numbers.

func TestRunBeforeCreate_DeferNamingSeries_AllocatesNothing(t *testing.T) {
	schema := namingSchema(t)
	p := runtime.NewPipeline(schema, audit.NoopAuditWriter{}).
		WithNamingService(newTestNamingService(t))

	tenantID := uuid.New()
	ctx := tenant.WithContext(context.Background(), tenant.TenantContext{TenantID: tenantID})

	rec, err := p.RunBeforeCreate(&runtime.CreateContext{
		Ctx:               ctx,
		EntityName:        "test_namingprobe",
		Data:              map[string]any{"label": "x"},
		DeferNamingSeries: true,
	})
	if err != nil {
		t.Fatalf("RunBeforeCreate: %v", err)
	}
	if got := rec.GetString("code"); got != "" {
		t.Errorf("code = %q, want empty: allocation was deferred, so a row this pass "+
			"might still reject must not have taken a number", got)
	}
	if rec.TenantID != tenantID {
		t.Errorf("record.TenantID = %v, want %v: the deferred allocation still needs it",
			rec.TenantID, tenantID)
	}
}

func TestAllocateNamingSeries_NumbersADeferredRecord(t *testing.T) {
	schema := namingSchema(t)
	p := runtime.NewPipeline(schema, audit.NoopAuditWriter{}).
		WithNamingService(newTestNamingService(t))

	tenantID := uuid.New()
	ctx := tenant.WithContext(context.Background(), tenant.TenantContext{TenantID: tenantID})

	rec, err := p.RunBeforeCreate(&runtime.CreateContext{
		Ctx:               ctx,
		EntityName:        "test_namingprobe",
		Data:              map[string]any{"label": "x"},
		DeferNamingSeries: true,
	})
	if err != nil {
		t.Fatalf("RunBeforeCreate: %v", err)
	}

	if err := p.AllocateNamingSeries(ctx, rec); err != nil {
		t.Fatalf("AllocateNamingSeries: %v", err)
	}
	if got := rec.GetString("code"); !strings.HasPrefix(got, "INV-") {
		t.Errorf("code = %q, want a value following the declared series INV-{SEQ:4}", got)
	}
}

// TestAllocateNamingSeries_OnlyNumbersTheRowsItIsGiven is the property that
// makes the deferral worth having: numbers go to surviving rows only.
func TestAllocateNamingSeries_OnlyNumbersTheRowsItIsGiven(t *testing.T) {
	schema := namingSchema(t)
	p := runtime.NewPipeline(schema, audit.NoopAuditWriter{}).
		WithNamingService(newTestNamingService(t))

	tenantID := uuid.New()
	ctx := tenant.WithContext(context.Background(), tenant.TenantContext{TenantID: tenantID})

	// Three rows assembled, one of which a caller drops before the flush.
	var assembled []*def.EntityRecord
	for i := 0; i < 3; i++ {
		rec, err := p.RunBeforeCreate(&runtime.CreateContext{
			Ctx:               ctx,
			EntityName:        "test_namingprobe",
			Data:              map[string]any{"label": "x"},
			DeferNamingSeries: true,
		})
		if err != nil {
			t.Fatalf("RunBeforeCreate row %d: %v", i, err)
		}
		assembled = append(assembled, rec)
	}
	surviving := []*def.EntityRecord{assembled[0], assembled[2]}

	for _, rec := range surviving {
		if err := p.AllocateNamingSeries(ctx, rec); err != nil {
			t.Fatalf("AllocateNamingSeries: %v", err)
		}
	}

	if got := assembled[1].GetString("code"); got != "" {
		t.Errorf("the dropped row holds code %q: it must have taken no identifier", got)
	}
	seen := map[string]bool{}
	for _, rec := range surviving {
		code := rec.GetString("code")
		if code == "" {
			t.Fatal("a surviving row was not numbered")
		}
		if seen[code] {
			t.Errorf("duplicate identifier %q across a batch", code)
		}
		seen[code] = true
	}
}
