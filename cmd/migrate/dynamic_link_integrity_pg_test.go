package main

// Sprint 3.1 §1 — Dynamic Link (polymorphic reference) integrity.
//
// These tests live in cmd/migrate because the populated fixture they need
// already does: setupPopulated builds a migrated, two-tenant, populated table
// carrying a DynamicLink (business_popcheck.attached_to → iam_user |
// platform_tenant) and restrictedPool connects to it as a role RLS actually
// applies to. Duplicating that fixture into contrib/pgx to relocate the tests
// would copy more than it clarified.
//
// # What the design guarantees, and what it does not
//
// A polymorphic reference cannot carry a foreign key — one column cannot
// reference several tables — so referential integrity is split:
//
//   - The DATABASE enforces the target TYPE is one of the declared set
//     (CHECK "<f>_type" IN (...)) and that the pair is both-or-neither
//     (CHECK ("<f>" IS NULL) = ("<f>_type" IS NULL)). Both are emitted by
//     dbschema.appendDynamicLink. It also indexes (type, id) so "what points
//     at this row" is answerable.
//   - The APPLICATION enforces, at write time only, that the type is a
//     permitted target of THIS field and that the id names a row the current
//     tenant's RLS lets it see (contrib/pgx.checkDynamicLinkReferences).
//   - NOTHING enforces that the target still exists afterwards. There is no
//     FK, Repository.Delete takes no reverse-reference lock, and the
//     write-time probe (visibleIDs) is an unlocked SELECT.
//
// The tests below assert the first two and CHARACTERISE the third against
// real PostgreSQL rather than asserting a guarantee the design never made.
// Where an invariant does not hold, the test records exactly what happens so
// the trade-off is visible instead of assumed; see
// docs/audit/MVP_SPRINT3_1_VERIFICATION_REPORT.md for the analysis and the
// alternatives considered. No architectural change is made here.

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"awo.so/awo/compiler"
	contribpgx "awo.so/awo/contrib/pgx"
	"awo.so/awo/dbschema"
	"awo.so/awo/def"
	"awo.so/awo/driver"
	"awo.so/awo/registry"
	"awo.so/awo/runtime"
	"awo.so/awo/runtime/tenant"
)

// dlFixture couples the populated fixture with a repository running under the
// restricted role, which is the only configuration in which a statement about
// tenant-scoped reference visibility means anything.
type dlFixture struct {
	*popFixture
	restricted *pgxpool.Pool
	repo       *contribpgx.Repository
	schema     *compiler.EntitySchema
	ctxA       context.Context
	ctxB       context.Context
}

func setupDynamicLink(t *testing.T, d *def.SystemDefinition) *dlFixture {
	t.Helper()
	f := setupPopulated(t)
	if d == nil {
		d = popDef()
	}
	reg, err := registry.BuildFrom([]def.EntityDefinition{d, &iamUserDef, &platformTenantDef})
	if err != nil {
		t.Fatalf("BuildFrom: %v", err)
	}
	cs, err := compiler.Compile(reg)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	es := cs.ByName["business_popcheck"]
	if es == nil {
		t.Fatal("business_popcheck did not compile")
	}
	restricted := f.restrictedPool(t)

	// The target-deletion cases need both actors to be the restricted role,
	// not one restricted and one superuser — otherwise the race being measured
	// is not the one the application can actually run into.
	if _, err := f.pool.Exec(f.ctx, `GRANT DELETE, INSERT ON iam_user TO awo_app`); err != nil {
		t.Fatalf("grant delete on iam_user: %v", err)
	}

	return &dlFixture{
		popFixture: f,
		restricted: restricted,
		repo:       contribpgx.NewRepository(restricted, es),
		schema:     es,
		ctxA:       tenant.WithContext(context.Background(), tenant.TenantContext{TenantID: f.tenantA}),
		ctxB:       tenant.WithContext(context.Background(), tenant.TenantContext{TenantID: f.tenantB}),
	}
}

// newTargetUser inserts an iam_user in the given tenant that nothing references
// yet, so it can be deleted without tripping business_popcheck.owner's real
// foreign key (which is a Link, not a DynamicLink, and therefore genuinely
// protected — the contrast is the point).
func (f *dlFixture) newTargetUser(t *testing.T, tenantID uuid.UUID, email string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	if _, err := f.pool.Exec(f.ctx, `
INSERT INTO iam_user (id, tenant_id, email, full_name, status, email_verified)
VALUES ($1,$2,$3,'Target User','active',true)`, id, tenantID, email); err != nil {
		t.Fatalf("create target user: %v", err)
	}
	return id
}

// createWith runs a Create through the real repository in its own transaction.
func (f *dlFixture) createWith(ctx context.Context, data map[string]any) (*def.EntityRecord, error) {
	var rec *def.EntityRecord
	err := f.repo.WithTx(ctx, func(txCtx context.Context) error {
		var e error
		rec, e = f.repo.Create(txCtx, driver.CreateInput{Data: data})
		return e
	})
	return rec, err
}

// baseRow is the minimum a business_popcheck row needs, less the polymorphic
// pair the case under test supplies.
func baseRow(code string) map[string]any {
	return map[string]any{"code": code, "label": "DL " + code, "quantity": int64(1)}
}

// fieldErrors returns the per-field messages of a ValidationError, or nil.
func fieldErrors(err error) map[string]string {
	var ve *runtime.ValidationError
	if !errors.As(err, &ve) {
		return nil
	}
	return ve.Fields
}

// storedTarget reads a row's polymorphic pair as the table owner (ground
// truth, RLS bypassed).
func (f *dlFixture) storedTarget(t *testing.T, id uuid.UUID) (target *uuid.UUID, targetType *string) {
	t.Helper()
	if err := f.pool.QueryRow(f.ctx,
		`SELECT attached_to, attached_to_type FROM business_popcheck WHERE id = $1`, id).
		Scan(&target, &targetType); err != nil {
		t.Fatalf("read stored target: %v", err)
	}
	return target, targetType
}

// ── Cases 1-4, 10, 11: write-time validation ─────────────────────────────────

func TestDynamicLink_WriteTimeValidation_PG(t *testing.T) {
	f := setupDynamicLink(t, nil)

	t.Run("1. valid target is accepted and stored as a pair", func(t *testing.T) {
		rec, err := f.createWith(f.ctxA, withPair(baseRow("DL-VALID"), f.userA.String(), "iam_user"))
		if err != nil {
			t.Fatalf("a permitted, visible target must be accepted: %v", err)
		}
		gotID, gotType := f.storedTarget(t, rec.ID)
		if gotID == nil || *gotID != f.userA {
			t.Errorf("stored target id = %v, want %s", gotID, f.userA)
		}
		if gotType == nil || *gotType != "iam_user" {
			t.Errorf("stored target type = %v, want iam_user", gotType)
		}
	})

	t.Run("2. target type outside the permitted set is refused", func(t *testing.T) {
		_, err := f.createWith(f.ctxA, withPair(baseRow("DL-BADTYPE"), f.userA.String(), "business_popcheck"))
		if err == nil {
			t.Fatal("a type outside LinkTargets must be refused")
		}
		fe := fieldErrors(err)
		msg, ok := fe["attached_to_type"]
		if !ok {
			t.Fatalf("expected a field error on attached_to_type, got: %v (%T)", err, err)
		}
		// The operator must be told what IS permitted, not merely what is not.
		for _, want := range []string{"not a permitted target", "iam_user", "platform_tenant"} {
			if !strings.Contains(msg, want) {
				t.Errorf("message must mention %q, got %q", want, msg)
			}
		}
	})

	t.Run("3. permitted type but nonexistent id is refused", func(t *testing.T) {
		ghost := uuid.New()
		_, err := f.createWith(f.ctxA, withPair(baseRow("DL-GHOST"), ghost.String(), "iam_user"))
		if err == nil {
			t.Fatal("a nonexistent target must be refused")
		}
		if msg := fieldErrors(err)["attached_to"]; !strings.Contains(msg, "does not exist or is not accessible") {
			t.Errorf("expected a nonexistent-target message, got %q (err: %v)", msg, err)
		}
	})

	t.Run("4. another tenant's target is refused", func(t *testing.T) {
		// userB is a real, existing iam_user row — in tenant B. Tenant A must
		// not be able to point at it, and the refusal must not disclose that
		// it exists.
		_, err := f.createWith(f.ctxA, withPair(baseRow("DL-XTENANT"), f.userB.String(), "iam_user"))
		if err == nil {
			t.Fatal("tenant A must not reference tenant B's record")
		}
		msg := fieldErrors(err)["attached_to"]
		if !strings.Contains(msg, "does not exist or is not accessible") {
			t.Errorf("expected the same refusal as a nonexistent target, got %q", msg)
		}
		// Confirm the premise: the row really does exist, so this was RLS and
		// not a typo in the test.
		var exists bool
		if err := f.pool.QueryRow(f.ctx,
			`SELECT EXISTS(SELECT 1 FROM iam_user WHERE id=$1)`, f.userB).Scan(&exists); err != nil {
			t.Fatalf("verify userB exists: %v", err)
		}
		if !exists {
			t.Fatal("test premise broken: userB does not exist, so nothing was proven about RLS")
		}
	})

	t.Run("10. clearing both value and type is allowed", func(t *testing.T) {
		rec, err := f.createWith(f.ctxA, withPair(baseRow("DL-CLEAR"), f.userA.String(), "iam_user"))
		if err != nil {
			t.Fatalf("seed: %v", err)
		}
		err = f.repo.WithTx(f.ctxA, func(txCtx context.Context) error {
			_, e := f.repo.Update(txCtx, rec.ID, driver.UpdateInput{Data: map[string]any{
				"attached_to": nil, "attached_to_type": nil,
			}})
			return e
		})
		if err != nil {
			t.Fatalf("clearing both halves must be allowed: %v", err)
		}
		gotID, gotType := f.storedTarget(t, rec.ID)
		if gotID != nil || gotType != nil {
			t.Errorf("both halves must be NULL, got id=%v type=%v", gotID, gotType)
		}
	})

	t.Run("11. only the value, or only the type, is refused", func(t *testing.T) {
		cases := []struct {
			name      string
			data      map[string]any
			wantField string
		}{
			{"value without type", mergeInto(baseRow("DL-IDONLY"),
				map[string]any{"attached_to": f.userA.String()}), "attached_to_type"},
			{"type without value", mergeInto(baseRow("DL-TYPEONLY"),
				map[string]any{"attached_to_type": "iam_user"}), "attached_to"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := f.createWith(f.ctxA, tc.data)
				if err == nil {
					t.Fatal("half a polymorphic reference must be refused")
				}
				if msg := fieldErrors(err)[tc.wantField]; !strings.Contains(msg, "must be set together with") {
					t.Errorf("expected a pair-completeness error on %q, got %q (err: %v)",
						tc.wantField, msg, err)
				}
			})
		}
	})
}

func withPair(m map[string]any, id, typ string) map[string]any {
	m["attached_to"] = id
	m["attached_to_type"] = typ
	return m
}

func mergeInto(m, extra map[string]any) map[string]any {
	for k, v := range extra {
		m[k] = v
	}
	return m
}

// ── Cases 5, 6: target deletion ──────────────────────────────────────────────

// TestDynamicLink_TargetDeletion_PG establishes the central asymmetry of the
// design: a Link field (real FK) is protected by the database, a DynamicLink
// field (no FK possible) is not.
//
// This test does not assert that deleting a referenced target is prevented,
// because the design does not prevent it. It asserts what actually happens, so
// the consequence is on the record rather than assumed either way.
func TestDynamicLink_TargetDeletion_PG(t *testing.T) {
	f := setupDynamicLink(t, nil)

	t.Run("6. deleting an unreferenced target succeeds", func(t *testing.T) {
		victim := f.newTargetUser(t, f.tenantA, "unreferenced@example.test")
		tag, err := f.pool.Exec(f.ctx, `DELETE FROM iam_user WHERE id = $1`, victim)
		if err != nil {
			t.Fatalf("deleting an unreferenced target must succeed: %v", err)
		}
		if tag.RowsAffected() != 1 {
			t.Errorf("expected 1 row deleted, got %d", tag.RowsAffected())
		}
	})

	t.Run("5a. Link (real FK) blocks deletion of a referenced target", func(t *testing.T) {
		// business_popcheck.owner REFERENCES iam_user(id). userA is referenced
		// by the three seeded rows, so PostgreSQL itself must refuse.
		_, err := f.pool.Exec(f.ctx, `DELETE FROM iam_user WHERE id = $1`, f.userA)
		if err == nil {
			t.Fatal("a foreign key must prevent deleting a referenced target")
		}
		t.Logf("Link FK correctly refused: %v", err)
	})

	t.Run("5b. DynamicLink does NOT block deletion — the reference is left dangling",
		func(t *testing.T) {
			// A target referenced ONLY polymorphically: a fresh user, pointed
			// at by attached_to but never by owner (which has the real FK).
			victim := f.newTargetUser(t, f.tenantA, "dl-only@example.test")
			rec, err := f.createWith(f.ctxA,
				withPair(baseRow("DL-DANGLE"), victim.String(), "iam_user"))
			if err != nil {
				t.Fatalf("seed a polymorphic-only reference: %v", err)
			}

			// Nothing in the database or the repository prevents this.
			if _, err := f.pool.Exec(f.ctx, `DELETE FROM iam_user WHERE id = $1`, victim); err != nil {
				t.Fatalf("no FK exists, so this delete is expected to succeed: %v", err)
			}

			// The referencing row survives, still pointing at a row that is gone.
			gotID, gotType := f.storedTarget(t, rec.ID)
			if gotID == nil || *gotID != victim {
				t.Fatalf("the referencing row must still hold the stale id, got %v", gotID)
			}
			if gotType == nil || *gotType != "iam_user" {
				t.Fatalf("the stale type must also remain, got %v", gotType)
			}
			var targetExists bool
			if err := f.pool.QueryRow(f.ctx,
				`SELECT EXISTS(SELECT 1 FROM iam_user WHERE id=$1)`, victim).Scan(&targetExists); err != nil {
				t.Fatalf("re-check the target: %v", err)
			}
			if targetExists {
				t.Fatal("test premise broken: the target was not actually deleted")
			}
			t.Logf("CHARACTERISED: business_popcheck %s still references the deleted "+
				"iam_user %s — a dangling polymorphic reference, by design (no FK is "+
				"possible on a polymorphic column). See the verification report.",
				rec.ID, victim)

			// And the dangling row is still readable — it does not error or
			// disappear, which is what makes the condition quiet.
			got, err := f.repo.Get(f.ctxA, rec.ID)
			if err != nil || got == nil {
				t.Errorf("a row with a dangling reference must still be readable, got err=%v", err)
			}

			// It is, however, DETECTABLE — the (type, id) index exists exactly
			// so this query is cheap. This is the documented remediation path.
			var dangling int
			if err := f.pool.QueryRow(f.ctx, `
SELECT count(*) FROM business_popcheck b
WHERE b.attached_to_type = 'iam_user'
  AND b.attached_to IS NOT NULL
  AND NOT EXISTS (SELECT 1 FROM iam_user u WHERE u.id = b.attached_to)`).Scan(&dangling); err != nil {
				t.Fatalf("scan for dangling references: %v", err)
			}
			if dangling != 1 {
				t.Errorf("the dangling reference must be detectable by an audit query, found %d", dangling)
			}
		})
}

// ── Cases 7, 8, 9: changing the permitted target set ─────────────────────────

// TestDynamicLink_PermittedTypeChanges_PG covers migration of the declared
// target set, which is enforced by a database CHECK and therefore interacts
// with existing rows.
func TestDynamicLink_PermittedTypeChanges_PG(t *testing.T) {
	// The permitted-set CHECK is NEVER auto-applied, in either direction.
	// BuildMigration classifies a changed CHECK expression as
	// expression_mismatch / warning, places it in Review, and emits NO SQL —
	// the generated migration comments it out (verified by dumping a real
	// plan: APPLIED=[], REVIEW=[expression_mismatch …], SQL empty). The
	// reason is in TestPopulatedMigration_ChangeDynamicLinkTargets_PG: a
	// CHECK can only be changed by dropping and recreating it, and the window
	// between the two accepts anything. So the operator applies it by hand,
	// and PostgreSQL then validates it against the existing rows — which is
	// where widening succeeds and narrowing fails.

	t.Run("9. widening is reported for review, then applies by hand", func(t *testing.T) {
		f := setupDynamicLink(t, nil)
		d := popDef()
		for i := range d.Fields {
			if d.Fields[i].Name == "attached_to" {
				d.Fields[i].LinkTargets = []string{"iam_user", "platform_tenant", "business_popcheck"}
			}
		}

		// Before anything, the new type is refused — by the runtime, because
		// the unmodified metadata does not permit it.
		if _, err := f.createWith(f.ctxA,
			withPair(baseRow("DL-W-BEFORE"), f.rows[0].String(), "business_popcheck")); err == nil {
			t.Fatal("before widening, the new type must be refused")
		}

		// The change is surfaced, and surfaced as review-only.
		plan := dbschema.BuildMigration(f.diffAgainst(t, d), "widen_targets")
		assertCheckChangeIsReviewOnly(t, plan, "business_popcheck_attached_to_type_check")

		// The operator applies it. Widening is safe against existing rows:
		// every value already stored remains permitted.
		if _, err := f.pool.Exec(f.ctx, `
ALTER TABLE business_popcheck DROP CONSTRAINT business_popcheck_attached_to_type_check;
ALTER TABLE business_popcheck ADD CONSTRAINT business_popcheck_attached_to_type_check
  CHECK (attached_to_type IN ('business_popcheck','iam_user','platform_tenant'))`); err != nil {
			t.Fatalf("widening must succeed against existing data: %v", err)
		}

		// Now a row of the newly-permitted type is accepted, through a
		// repository built on the widened metadata.
		wrepo := repoFor(t, f, d)
		var rec *def.EntityRecord
		err := wrepo.WithTx(f.ctxA, func(txCtx context.Context) error {
			var e error
			rec, e = wrepo.Create(txCtx, driver.CreateInput{Data: withPair(
				baseRow("DL-W-AFTER"), f.rows[0].String(), "business_popcheck")})
			return e
		})
		if err != nil {
			t.Fatalf("after widening, the new type must be accepted: %v", err)
		}
		if _, gotType := f.storedTarget(t, rec.ID); gotType == nil || *gotType != "business_popcheck" {
			t.Errorf("stored type = %v, want business_popcheck", gotType)
		}

		// And parity is restored: metadata and database now agree.
		if after := f.diffAgainst(t, d); !after.Empty() {
			t.Errorf("after the operator applied the widening, parity must hold:\n%s", after.Summary())
		}
	})

	t.Run("8. narrowing is reported for review and PostgreSQL refuses it by hand",
		func(t *testing.T) {
			f := setupDynamicLink(t, nil)
			d := popDef()
			for i := range d.Fields {
				if d.Fields[i].Name == "attached_to" {
					d.Fields[i].LinkTargets = []string{"platform_tenant"}
				}
			}

			// Reported, and never auto-applied — the key safety property: a
			// narrowing that would invalidate existing rows must not be in
			// plan.Applied.
			plan := dbschema.BuildMigration(f.diffAgainst(t, d), "narrow_targets")
			assertCheckChangeIsReviewOnly(t, plan, "business_popcheck_attached_to_type_check")

			// Every seeded row references an iam_user, so the narrowed
			// constraint cannot be installed over this data even by hand.
			_, err := f.pool.Exec(f.ctx, `
ALTER TABLE business_popcheck DROP CONSTRAINT business_popcheck_attached_to_type_check;
ALTER TABLE business_popcheck ADD CONSTRAINT business_popcheck_attached_to_type_check
  CHECK (attached_to_type IN ('platform_tenant'))`)
			if err == nil {
				t.Error("narrowing below referenced types must be rejected by PostgreSQL")
				return
			}
			t.Logf("PostgreSQL refused the narrowing against existing data: %v", err)

			// The refusal rolled back, so the original constraint still stands
			// and the table is not left unprotected.
			var expr string
			if qerr := f.pool.QueryRow(f.ctx, `
SELECT pg_get_constraintdef(oid) FROM pg_constraint
WHERE conrelid = 'business_popcheck'::regclass
  AND conname = 'business_popcheck_attached_to_type_check'`).Scan(&expr); qerr != nil {
				t.Fatalf("the original CHECK must survive a failed narrowing: %v", qerr)
			}
			if !strings.Contains(expr, "iam_user") {
				t.Errorf("the original CHECK must still permit iam_user, got: %s", expr)
			}
		})

	t.Run("7. a type removed from the set is refused for new writes", func(t *testing.T) {
		f := setupDynamicLink(t, nil)
		// Narrow the metadata only (no migration), and confirm the runtime
		// refuses the removed type even while the old CHECK still permits it.
		// This is the application half of the contract, independent of DDL.
		d := popDef()
		for i := range d.Fields {
			if d.Fields[i].Name == "attached_to" {
				d.Fields[i].LinkTargets = []string{"platform_tenant"}
			}
		}
		nreg, err := registry.BuildFrom([]def.EntityDefinition{d, &iamUserDef, &platformTenantDef})
		if err != nil {
			t.Fatalf("BuildFrom: %v", err)
		}
		ncs, err := compiler.Compile(nreg)
		if err != nil {
			t.Fatalf("Compile: %v", err)
		}
		nrepo := contribpgx.NewRepository(f.restricted, ncs.ByName["business_popcheck"])
		err = nrepo.WithTx(f.ctxA, func(txCtx context.Context) error {
			_, e := nrepo.Create(txCtx, driver.CreateInput{Data: withPair(
				baseRow("DL-REMOVED"), f.userA.String(), "iam_user")})
			return e
		})
		if err == nil {
			t.Fatal("a type no longer in LinkTargets must be refused for new writes")
		}
		if msg := fieldErrors(err)["attached_to_type"]; !strings.Contains(msg, "not a permitted target") {
			t.Errorf("expected a permitted-target error, got %q (err: %v)", msg, err)
		}
	})
}

// ── Cases 12, 13, 14: concurrency and rollback, against real PostgreSQL ──────
//
// These use genuine concurrent connections and genuine transactions. Nothing
// here is mocked or simulated: each goroutine acquires its own pooled
// connection, establishes its own tenant context, and commits or rolls back for
// real. A simulated race would prove nothing about whether PostgreSQL's own
// locking closes the window.

// TestDynamicLink_ConcurrentCreateAndTargetDelete_PG is the TOCTOU case the
// brief asks about directly: what happens when a target is deleted after
// validation but before the referencing row commits.
//
// The two operations are interleaved deliberately rather than merely run at the
// same time, because a plain race would pass or fail by timing and prove
// nothing.
//
// # What changed (P1)
//
// This test previously CHARACTERISED an orphan: the probe was an unlocked
// SELECT, so the delete committed inside the validation window and the
// referencing row was left pointing at nothing. Reference validation now locks
// its probe rows FOR KEY SHARE and runs in the write's own transaction
// (contrib/pgx/link_references.go visibleIDs, contrib/pgx/repo.go requireTx),
// so the delete can no longer commit in that window. The test now ASSERTS the
// window is closed instead of describing it.
//
// Determinism comes from lock_timeout rather than from waiting: the deleting
// transaction is given a bounded timeout, so "it blocked" is observable as
// SQLSTATE 55P03 instead of as a hang. An earlier version of this test
// deadlocked precisely because the delete genuinely blocks now — the referencing
// transaction was waiting for the delete to finish while the delete waited for
// the referencing transaction's lock.
//
// # What this does NOT prove
//
// Only the time-of-check/time-of-use window is closed. Once the referencing
// transaction commits and releases its lock, nothing stops a later DELETE of a
// still-referenced target: a DynamicLink carries no foreign key, and Delete has
// no reverse-reference guard. That is the RestrictAlways work in
// docs/audit/DELETION_AND_RETENTION_ARCHITECTURE.md §8.2, deliberately outside
// P1. The final assertion below therefore checks the pair is intact and the
// target still present at the end of THIS interleaving, not that the target is
// permanently undeletable.
func TestDynamicLink_ConcurrentCreateAndTargetDelete_PG(t *testing.T) {
	f := setupDynamicLink(t, nil)
	victim := f.newTargetUser(t, f.tenantA, "toctou@example.test")

	validated := make(chan struct{})
	release := make(chan struct{})
	var createErr error
	var createdID uuid.UUID

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		createErr = f.repo.WithTx(f.ctxA, func(txCtx context.Context) error {
			rec, e := f.repo.Create(txCtx, driver.CreateInput{Data: withPair(
				baseRow("DL-TOCTOU"), victim.String(), "iam_user")})
			if e != nil {
				return e
			}
			createdID = rec.ID
			// Validation has passed, its FOR KEY SHARE lock is held, and the
			// INSERT is in this transaction but not yet committed.
			close(validated)
			<-release
			return nil
		})
	}()

	<-validated

	// A genuinely separate connection tries to delete the target inside the
	// window. It must not be able to: bounded by lock_timeout so the block is
	// reported rather than waited on.
	delErr := func() error {
		conn, err := f.restricted.Acquire(f.ctx)
		if err != nil {
			return err
		}
		defer conn.Release()
		tx, err := conn.Begin(f.ctx)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback(f.ctx) }()
		if _, err := tx.Exec(f.ctx, `SELECT set_tenant_context($1)`, f.tenantA); err != nil {
			return err
		}
		if _, err := tx.Exec(f.ctx, `SET LOCAL lock_timeout = '2s'`); err != nil {
			return err
		}
		if _, err := tx.Exec(f.ctx, `DELETE FROM iam_user WHERE id = $1`, victim); err != nil {
			return err
		}
		return tx.Commit(f.ctx)
	}()

	// The delete must have been refused while the reference was being written.
	if delErr == nil {
		close(release)
		wg.Wait()
		t.Fatal("REGRESSION: a target was deleted inside the reference-validation " +
			"window — the FOR KEY SHARE probe did not hold. This is the orphan " +
			"window this test exists to keep closed.")
	}
	var pgErr *pgconn.PgError
	if errors.As(delErr, &pgErr) && pgErr.Code == "55P03" {
		t.Logf("the delete was blocked by the reference validation lock, as required: %v", delErr)
	} else {
		t.Fatalf("expected the delete to block (SQLSTATE 55P03 lock_not_available), got: %v", delErr)
	}

	close(release)
	wg.Wait()

	if createErr != nil {
		t.Fatalf("the reference write should have succeeded: %v", createErr)
	}

	// Final database state: the pair is intact and the target it names exists.
	var targetExists bool
	if err := f.pool.QueryRow(f.ctx,
		`SELECT EXISTS(SELECT 1 FROM iam_user WHERE id=$1)`, victim).Scan(&targetExists); err != nil {
		t.Fatalf("re-check target: %v", err)
	}
	if !targetExists {
		t.Error("the target must still exist: its deletion was refused")
	}
	gotID, gotType := f.storedTarget(t, createdID)
	if gotID == nil || *gotID != victim {
		t.Errorf("stored target id = %v, want %v", gotID, victim)
	}
	if gotType == nil || *gotType != "iam_user" {
		t.Errorf("stored target type = %v, want iam_user", gotType)
	}

	// No orphan: the reference resolves to a row that is really there.
	var orphans int
	if err := f.pool.QueryRow(f.ctx, `
SELECT count(*) FROM business_popcheck b
WHERE b.attached_to_type = 'iam_user' AND b.attached_to IS NOT NULL
  AND NOT EXISTS (SELECT 1 FROM iam_user u WHERE u.id = b.attached_to)`).Scan(&orphans); err != nil {
		t.Fatalf("orphan audit: %v", err)
	}
	if orphans != 0 {
		t.Errorf("orphaned polymorphic references = %d, want 0", orphans)
	}

	// Whatever happened, tenant isolation must be untouched — the thing that
	// must never regress under concurrency.
	assertTenantScopeIntact(t, f)
}

// TestDynamicLink_ConcurrentReferenceUpdates_PG runs real concurrent updates
// that each repoint the same row's polymorphic reference, and asserts the
// result is one of the submitted values with a coherent (type, id) pair — never
// a torn pair combining one writer's type with another's id.
func TestDynamicLink_ConcurrentReferenceUpdates_PG(t *testing.T) {
	f := setupDynamicLink(t, nil)

	rec, err := f.createWith(f.ctxA, withPair(baseRow("DL-CONC"), f.userA.String(), "iam_user"))
	if err != nil {
		t.Fatalf("seed: %v", err)
	}

	// Two legitimate, permitted targets of different types. tenantA is a
	// visible platform_tenant row for tenant A, so both are valid writes.
	type candidate struct {
		id  uuid.UUID
		typ string
	}
	candidates := []candidate{
		{f.userA, "iam_user"},
		{f.tenantA, "platform_tenant"},
	}

	const writers = 8
	var wg sync.WaitGroup
	errs := make([]error, writers)
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			c := candidates[i%len(candidates)]
			errs[i] = f.repo.WithTx(f.ctxA, func(txCtx context.Context) error {
				_, e := f.repo.Update(txCtx, rec.ID, driver.UpdateInput{Data: map[string]any{
					"attached_to": c.id.String(), "attached_to_type": c.typ,
				}})
				return e
			})
		}(i)
	}
	wg.Wait()

	for i, e := range errs {
		if e != nil {
			// A serialization failure is an acceptable outcome; a validation
			// failure on a legitimate target is not.
			t.Logf("writer %d returned: %v", i, e)
			if fe := fieldErrors(e); len(fe) > 0 {
				t.Errorf("writer %d: a permitted, visible target must not fail validation: %v", i, fe)
			}
		}
	}

	// The pair must be coherent: exactly one of the submitted combinations.
	gotID, gotType := f.storedTarget(t, rec.ID)
	if gotID == nil || gotType == nil {
		t.Fatalf("after concurrent updates the pair must still be set, got id=%v type=%v", gotID, gotType)
	}
	matched := false
	for _, c := range candidates {
		if *gotID == c.id && *gotType == c.typ {
			matched = true
			break
		}
	}
	if !matched {
		t.Errorf("TORN PAIR: stored (%s, %s) is not any submitted combination %v — "+
			"the two columns were written from different writers", *gotID, *gotType, candidates)
	} else {
		t.Logf("final pair is coherent: (%s, %s)", *gotID, *gotType)
	}

	// The pair-completeness CHECK must still hold for every row.
	var broken int
	if err := f.pool.QueryRow(f.ctx, `
SELECT count(*) FROM business_popcheck
WHERE (attached_to IS NULL) <> (attached_to_type IS NULL)`).Scan(&broken); err != nil {
		t.Fatalf("check pair completeness: %v", err)
	}
	if broken != 0 {
		t.Errorf("%d row(s) carry half a polymorphic reference", broken)
	}

	assertTenantScopeIntact(t, f)
}

// TestDynamicLink_RollbackAfterFailedValidation_PG asserts that a failed
// polymorphic validation inside a transaction leaves nothing behind — neither
// the offending row nor any earlier write in the same transaction.
func TestDynamicLink_RollbackAfterFailedValidation_PG(t *testing.T) {
	f := setupDynamicLink(t, nil)
	before := f.rowCount(t)

	// One transaction: a valid create, then a create whose target is invalid.
	// The whole transaction must roll back, including the valid first write.
	err := f.repo.WithTx(f.ctxA, func(txCtx context.Context) error {
		if _, e := f.repo.Create(txCtx, driver.CreateInput{Data: withPair(
			baseRow("DL-RB-OK"), f.userA.String(), "iam_user")}); e != nil {
			return e
		}
		_, e := f.repo.Create(txCtx, driver.CreateInput{Data: withPair(
			baseRow("DL-RB-BAD"), uuid.New().String(), "iam_user")})
		return e
	})
	if err == nil {
		t.Fatal("the transaction must fail: its second create names a nonexistent target")
	}
	if fe := fieldErrors(err); len(fe) == 0 {
		t.Errorf("expected a validation error, got %v (%T)", err, err)
	}

	if got := f.rowCount(t); got != before {
		t.Errorf("the transaction must have rolled back entirely: row count %d → %d", before, got)
	}
	for _, code := range []string{"DL-RB-OK", "DL-RB-BAD"} {
		var exists bool
		if qerr := f.pool.QueryRow(f.ctx,
			`SELECT EXISTS(SELECT 1 FROM business_popcheck WHERE code=$1)`, code).Scan(&exists); qerr != nil {
			t.Fatalf("check %s: %v", code, qerr)
		}
		if exists {
			t.Errorf("row %q survived a rolled-back transaction", code)
		}
	}
}

// TestDynamicLink_RepositoryAndDatabaseAgree_PG covers case 15: the repository
// and the database must not disagree about what is permitted. Anything the
// repository accepts, the database's CHECK must also accept; anything the
// database would reject outright, the repository must reject first with a
// field-level message rather than letting a raw constraint violation surface.
func TestDynamicLink_RepositoryAndDatabaseAgree_PG(t *testing.T) {
	f := setupDynamicLink(t, nil)

	// What the database itself permits, read from the live CHECK constraint.
	var checkExpr string
	if err := f.pool.QueryRow(f.ctx, `
SELECT pg_get_constraintdef(oid) FROM pg_constraint
WHERE conrelid = 'business_popcheck'::regclass
  AND conname = 'business_popcheck_attached_to_type_check'`).Scan(&checkExpr); err != nil {
		t.Fatalf("read the type CHECK: %v", err)
	}
	t.Logf("database CHECK: %s", checkExpr)
	for _, declared := range []string{"iam_user", "platform_tenant"} {
		if !strings.Contains(checkExpr, declared) {
			t.Errorf("the CHECK must permit the declared target %q, got: %s", declared, checkExpr)
		}
	}

	t.Run("the repository refuses before the database has to", func(t *testing.T) {
		// A type the CHECK would also reject. The caller must get a 422-shaped
		// field error, not a raw 23514 constraint violation.
		_, err := f.createWith(f.ctxA, withPair(baseRow("DL-AGREE"), f.userA.String(), "not_an_entity"))
		if err == nil {
			t.Fatal("an undeclared type must be refused")
		}
		if fe := fieldErrors(err); len(fe) == 0 {
			t.Errorf("must be a field-level validation error, not a raw database error: %v (%T)", err, err)
		}
		if strings.Contains(err.Error(), "23514") || strings.Contains(err.Error(), "violates check constraint") {
			t.Errorf("the raw constraint violation leaked to the caller: %v", err)
		}
	})

	t.Run("the database still backstops a write that bypasses the repository", func(t *testing.T) {
		// Defence in depth: direct SQL with an undeclared type must fail even
		// though no application validation ran.
		_, err := f.pool.Exec(f.ctx, `
INSERT INTO business_popcheck (tenant_id, code, label, quantity, attached_to, attached_to_type)
VALUES ($1,'DL-RAW','raw',1,$2,'not_an_entity')`, f.tenantA, f.userA)
		if err == nil {
			t.Error("the database CHECK must reject an undeclared target type")
		} else {
			t.Logf("database backstop held: %v", err)
		}
	})

	t.Run("the database backstops half a pair", func(t *testing.T) {
		_, err := f.pool.Exec(f.ctx, `
INSERT INTO business_popcheck (tenant_id, code, label, quantity, attached_to)
VALUES ($1,'DL-HALF','half',1,$2)`, f.tenantA, f.userA)
		if err == nil {
			t.Error("the pair CHECK must reject an id with no type")
		} else {
			t.Logf("pair CHECK held: %v", err)
		}
	})
}

// assertTenantScopeIntact re-asserts the tenant boundary after an operation
// that could plausibly have disturbed it. A dangling reference is a known
// trade-off; a tenant leak never is, and the brief names any tenant-isolation
// regression as a stop condition.
func assertTenantScopeIntact(t *testing.T, f *dlFixture) {
	t.Helper()
	a, _, err := f.repo.Query(f.ctxA, nil)
	if err != nil {
		t.Fatalf("tenant A query: %v", err)
	}
	b, _, err := f.repo.Query(f.ctxB, nil)
	if err != nil {
		t.Fatalf("tenant B query: %v", err)
	}
	var totalA, totalB int
	if err := f.pool.QueryRow(f.ctx,
		`SELECT count(*) FROM business_popcheck WHERE tenant_id=$1`, f.tenantA).Scan(&totalA); err != nil {
		t.Fatalf("ground truth A: %v", err)
	}
	if err := f.pool.QueryRow(f.ctx,
		`SELECT count(*) FROM business_popcheck WHERE tenant_id=$1`, f.tenantB).Scan(&totalB); err != nil {
		t.Fatalf("ground truth B: %v", err)
	}
	if len(a) != totalA {
		t.Errorf("tenant A sees %d rows, ground truth is %d", len(a), totalA)
	}
	if len(b) != totalB {
		t.Errorf("tenant B sees %d rows, ground truth is %d", len(b), totalB)
	}
	if len(a)+len(b) != totalA+totalB {
		t.Errorf("tenant scope is broken: A=%d B=%d, totals A=%d B=%d", len(a), len(b), totalA, totalB)
	}
	t.Logf("tenant scope intact: A sees %d/%d, B sees %d/%d", len(a), totalA, len(b), totalB)
}

// repoFor builds a repository over the given definition, on the fixture's
// restricted pool.
func repoFor(t *testing.T, f *dlFixture, d *def.SystemDefinition) *contribpgx.Repository {
	t.Helper()
	reg, err := registry.BuildFrom([]def.EntityDefinition{d, &iamUserDef, &platformTenantDef})
	if err != nil {
		t.Fatalf("BuildFrom: %v", err)
	}
	cs, err := compiler.Compile(reg)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	es := cs.ByName["business_popcheck"]
	if es == nil {
		t.Fatal("business_popcheck did not compile")
	}
	return contribpgx.NewRepository(f.restricted, es)
}

// assertCheckChangeIsReviewOnly asserts the named CHECK constraint's change was
// surfaced to the operator and placed in Review with no executable SQL — never
// in Applied.
//
// This is the safety property the design rests on: a CHECK can only be changed
// by dropping and recreating it, and the window between the two accepts
// anything, so the generator must never do it unattended — in either direction.
func assertCheckChangeIsReviewOnly(t *testing.T, plan *dbschema.MigrationPlan, constraint string) {
	t.Helper()
	for _, c := range plan.Applied {
		if c.Object == constraint {
			t.Errorf("a CHECK change must never be auto-applied, found in Applied: %+v", c)
		}
	}
	found := false
	for _, c := range plan.Review {
		if c.Object == constraint {
			found = true
			if c.SQL != "" {
				t.Errorf("a review-only change must carry no executable SQL, got: %s", c.SQL)
			}
		}
	}
	for _, c := range plan.Refused {
		if c.Object == constraint {
			found = true
		}
	}
	if !found {
		t.Errorf("the change to %q must be surfaced in Review or Refused; "+
			"applied=%+v review=%+v refused=%+v",
			constraint, plan.Applied, plan.Review, plan.Refused)
	}
}
