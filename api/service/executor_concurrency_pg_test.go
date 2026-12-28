package service_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"awo.so/awo/api/service"
	"awo.so/awo/audit"
	"awo.so/awo/auth"
	"awo.so/awo/compiler"
	contribpgx "awo.so/awo/contrib/pgx"
	"awo.so/awo/def"
	"awo.so/awo/events/outbox"
	"awo.so/awo/registry"
	"awo.so/awo/runtime"
	"awo.so/awo/runtime/tenant"
	testdb "awo.so/awo/testutil/db"
)

// Genuine contention on a lifecycle transition, through the real executor.
//
// The HTTP-level test cannot prove this: SetupTestDB pins its pool to one
// connection (pool_max_conns=1, so session SET ROLE and the tenant GUC
// behave), which serialises requests instead of letting them contend. Here
// each goroutine gets its own connection from OpenConcurrentPool, so the
// transactions genuinely race on the same row — which is the only
// arrangement in which "exactly one transition succeeds" means anything.
//
// This drives Executor.Execute and the declared transition, not the SQL
// predicate underneath it, so what is proved is the behaviour callers get.

const lcxEntity = "svcx_lifecycle"

const lcxDDL = `
CREATE TABLE ` + lcxEntity + ` (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id     uuid NOT NULL,
    created_at    timestamptz NOT NULL DEFAULT NOW(),
    updated_at    timestamptz NOT NULL DEFAULT NOW(),
    label         varchar(100) NOT NULL,
    status        varchar(20)  NOT NULL DEFAULT 'draft',
    custom_fields jsonb NOT NULL DEFAULT '{}',
    row_version   bigint NOT NULL DEFAULT 1
);
ALTER TABLE ` + lcxEntity + ` ENABLE ROW LEVEL SECURITY;
ALTER TABLE ` + lcxEntity + ` FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON ` + lcxEntity + ` USING (tenant_id = current_tenant_id());
GRANT SELECT, INSERT, UPDATE, DELETE ON ` + lcxEntity + ` TO awo_app;
`

func lcxDef() *def.SystemDefinition {
	return &def.SystemDefinition{
		Name:    "lifecycle",
		Module:  "svcx",
		Label:   "SvcxLifecycle",
		Profile: def.ProfileDocument,
		Fields: []def.FieldDef{
			{Name: "label", Type: def.FieldTypeData, Required: true, MaxLen: 100},
			{Name: "status", Type: def.FieldTypeSelect, Role: def.RoleState, MaxLen: 20,
				Options: []string{"draft", "submitted"},
				Default: func() any { return "draft" }},
		},
		Permissions: def.PermissionSet{
			Write:   []string{"svcx.lifecycle.update"},
			Actions: map[string][]string{"submit": {"svcx.lifecycle.update"}},
		},
		Actions: []def.ActionDef{
			{Name: "submit", Label: "Submit", Kind: def.ActionKindTransition,
				From: []string{"draft"}, To: "submitted",
				Permission: "svcx.lifecycle.update"},
		},
	}
}

// allowAll is a permissive evaluator: authorization is covered by its own
// tests, and a denial here would mask the contention this one measures.
type allowAll struct{}

func (allowAll) CanPerform(context.Context, auth.ViewerContext, string, string) (bool, error) {
	return true, nil
}

func TestExecutor_PG_ConcurrentTransitionsOnSeparateConnections(t *testing.T) {
	base := testdb.SetupTestDB(t)
	testdb.InstallTenantLifecycle(t, base)
	testdb.ApplySQL(t, base, lcxDDL)
	testdb.ApplySQL(t, base, platformAuditLogTestDDL)
	testdb.ApplySQL(t, base, readOutboxMigrationSQL(t))

	d := lcxDef()
	reg, err := registry.BuildFrom([]def.EntityDefinition{d})
	require.NoError(t, err)
	schema, err := compiler.Compile(reg)
	require.NoError(t, err)
	es := schema.ByName[lcxEntity]
	require.NotNil(t, es)
	if def.Lookup(lcxEntity) == nil {
		def.Register(d)
	}
	audit.Register(audit.EntityAuditConfig{EntityName: lcxEntity, Category: audit.CategoryData})

	tenantID := testdb.CreateTenant(t, base, "ACTIVE")
	testdb.ActivateTenant(t, base, tenantID)

	// Seed one draft through the single-connection pool.
	seedSvc := service.NewEntityService(es, contribpgx.NewRepository(base, es),
		runtime.NewPipeline(schema, audit.NewPostgresWriter(contribpgx.NewPoolQuerier(base)))).
		WithPublisher(outbox.NewWriter(base))
	actor := &def.Actor{UserID: uuid.New(), TenantID: tenantID}
	ctx := viewerCtx(tenantID, actor.UserID)
	created, err := seedSvc.Create(ctx, map[string]any{"label": "contended"}, actor)
	require.NoError(t, err)
	require.EqualValues(t, 1, created.RowVersion)

	// Now a genuinely multi-connection pool, and an executor over it.
	pool := testdb.OpenConcurrentPool(t, base)
	svc := service.NewEntityService(es, contribpgx.NewRepository(pool, es),
		runtime.NewPipeline(schema, audit.NewPostgresWriter(contribpgx.NewPoolQuerier(pool)))).
		WithPublisher(outbox.NewWriter(pool))
	exec := service.NewExecutor(es, svc).
		WithActions(service.NewActionContextFactory(outbox.NewWriter(pool))).
		WithAuthz(allowAll{})

	const racers = 4
	held := created.RowVersion

	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		succeeded int
		refused   int
		other     []error
	)
	start := make(chan struct{})
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			expected := held
			_, err := exec.Execute(ctx, service.Command{
				Entity:             lcxEntity,
				Operation:          service.OpAction,
				Action:             "submit",
				ID:                 created.ID,
				ExpectedRowVersion: &expected,
			})
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				succeeded++
			case isTransitionRefusal(err):
				refused++
			default:
				other = append(other, err)
			}
		}()
	}
	close(start)
	wg.Wait()

	for _, err := range other {
		t.Logf("unexpected error (not a conflict or transition refusal): %v", err)
	}

	assert.Equal(t, 1, succeeded,
		"exactly one of %d contending transitions may succeed; got %d succeeded, %d refused, "+
			"%d other", racers, succeeded, refused, len(other))
	assert.Equal(t, racers-1, refused,
		"every loser must get a conflict or an invalid-transition error, not a silent success")

	var state string
	var version int64
	require.NoError(t, testdb.QueryRowSQL(t, base,
		`SELECT status, row_version FROM `+lcxEntity+` WHERE id = $1`, created.ID).
		Scan(&state, &version))
	assert.Equal(t, "submitted", state, "the document must end in the transition's target state")
	assert.Equal(t, held+1, version,
		"row_version must advance exactly once, not once per contender")

	// Exactly one audit record for the transition itself: the create wrote
	// one too, so the transition is identified by its after-state.
	var transitionAudits int
	require.NoError(t, testdb.QueryRowSQL(t, base,
		`SELECT COUNT(*) FROM platform_audit_log
		  WHERE record_id = $1 AND after_data::text LIKE '%submitted%'`, created.ID).
		Scan(&transitionAudits))
	assert.Equal(t, 1, transitionAudits,
		"the transition must be audited exactly once; %d records would mean a loser also wrote one",
		transitionAudits)

	var updateEvents int
	require.NoError(t, testdb.QueryRowSQL(t, base,
		`SELECT COUNT(*) FROM events_outbox WHERE record_id = $1 AND type = 'entity.updated'`,
		created.ID).Scan(&updateEvents))
	assert.Equal(t, 1, updateEvents,
		"exactly one outbox event may describe the transition; a duplicate would make a "+
			"consumer act on it twice")
}

// isTransitionRefusal reports whether err is one of the two legitimate ways a
// loser can be told no: its held version was superseded, or by the time it
// looked the document had already left the state the action applies in.
// Which one it gets depends on where it lost the race, and both are correct.
func isTransitionRefusal(err error) bool {
	var conflict *runtime.ConflictError
	var transition *runtime.InvalidTransitionError
	return errors.As(err, &conflict) || errors.As(err, &transition)
}

func viewerCtx(tenantID, userID uuid.UUID) context.Context {
	ctx := tenant.WithContext(context.Background(), tenant.TenantContext{TenantID: tenantID})
	return auth.WithViewer(ctx, auth.NewViewer(&auth.Session{
		TenantID: tenantID,
		UserID:   userID,
		Roles:    []string{"role:tenant.user"},
	}))
}
