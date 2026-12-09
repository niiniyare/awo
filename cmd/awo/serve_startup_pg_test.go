package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"awo.so/awo/events"
	"awo.so/awo/migration"
)

// Real-startup-path tests for P0-B (fail-open authentication/authorization in
// `awo serve`) and P1-C (the outbox relay and workflow-trigger subscriber were
// never started by this entrypoint).
//
// These drive startServer itself — the actual function `awo serve` calls — not
// helper functions in isolation. For every security-initialization failure the
// assertion is the same and is the one that matters: startServer returns an
// error, and nothing is listening on the port.
//
// Requires TEST_DATABASE_URL (a privileged role, used only to provision
// throwaway databases and roles) and REDIS_URL.

const serveTestRolePrefix = "awo_serve_t_"

func requireServeTestEnv(t *testing.T) (rootDSN, redisURL string) {
	t.Helper()
	rootDSN = os.Getenv("TEST_DATABASE_URL")
	if rootDSN == "" {
		t.Skip("TEST_DATABASE_URL not set — skipping awo serve startup tests")
	}
	redisURL = os.Getenv("REDIS_URL")
	if redisURL == "" {
		redisURL = "redis://localhost:6379"
	}
	return rootDSN, redisURL
}

// freePort reserves and immediately releases a port, returning its number.
// Startup tests must not collide with each other or with a real server.
func freePort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("freePort: %v", err)
	}
	defer l.Close()
	_, port, err := net.SplitHostPort(l.Addr().String())
	if err != nil {
		t.Fatalf("freePort: split: %v", err)
	}
	return port
}

func portIsListening(port string) bool {
	conn, err := net.DialTimeout("tcp", "127.0.0.1:"+port, 300*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// newServeTestDatabase creates a throwaway database and returns its DSN as
// seen by the privileged role. migrated controls whether the full real
// migration set is applied.
func newServeTestDatabase(t *testing.T, rootDSN string, migrated bool) string {
	t.Helper()
	ctx := context.Background()

	root, err := pgxpool.New(ctx, rootDSN)
	if err != nil {
		t.Fatalf("connect root pool: %v", err)
	}
	defer root.Close()

	dbName := "awo_servetest_" + strings.ReplaceAll(uuid.New().String(), "-", "")
	if _, err := root.Exec(ctx, fmt.Sprintf(`CREATE DATABASE %q`, dbName)); err != nil {
		t.Fatalf("create database: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx := context.Background()
		pool, err := pgxpool.New(cleanupCtx, rootDSN)
		if err != nil {
			t.Logf("cleanup: reconnect: %v", err)
			return
		}
		defer pool.Close()
		if _, err := pool.Exec(cleanupCtx,
			fmt.Sprintf(`DROP DATABASE IF EXISTS %q WITH (FORCE)`, dbName)); err != nil {
			t.Logf("cleanup: drop database %q: %v", dbName, err)
		}
	})

	dsn := rewriteDatabase(t, rootDSN, dbName)

	if migrated {
		// cmd/awo already blank-imports every module's migrations (migrate.go),
		// so BuildFS here is the same set `awo migrate up` applies.
		src, err := iofs.New(migration.BuildFS(), ".")
		if err != nil {
			t.Fatalf("iofs: %v", err)
		}
		m, err := migrate.NewWithSourceInstance("iofs", src, dsn)
		if err != nil {
			t.Fatalf("migrate init: %v", err)
		}
		defer func() { _, _ = m.Close() }()
		if err := m.Up(); err != nil {
			t.Fatalf("migrate up: %v", err)
		}
	}
	return dsn
}

func rewriteDatabase(t *testing.T, dsn, dbName string) string {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse DSN: %v", err)
	}
	u.Path = "/" + dbName
	return u.String()
}

// newRestrictedServingRole creates a role that satisfies
// bootstrap.validateServingRole (NOSUPERUSER NOBYPASSRLS NOCREATEROLE) and
// grants it the privileges a real serving role needs. When
// withRolePermissionsGrant is false the role is deliberately left without
// SELECT on iam_role_permissions, reproducing the permission-denied failure
// that used to silently disable authentication.
//
// The password is generated per role; no reusable literal is baked in.
func newRestrictedServingRole(t *testing.T, rootDSN, targetDSN string, withRolePermissionsGrant bool) string {
	t.Helper()
	ctx := context.Background()

	// Role creation is cluster-wide; grants are per-database.
	root, err := pgxpool.New(ctx, rootDSN)
	if err != nil {
		t.Fatalf("connect root pool: %v", err)
	}
	defer root.Close()

	target, err := pgxpool.New(ctx, targetDSN)
	if err != nil {
		t.Fatalf("connect target pool: %v", err)
	}
	defer target.Close()

	role := serveTestRolePrefix + strings.ReplaceAll(uuid.New().String(), "-", "")[:16]
	password := uuid.New().String()

	if _, err := root.Exec(ctx, fmt.Sprintf(
		`CREATE ROLE %q LOGIN PASSWORD '%s' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOINHERIT`,
		role, password)); err != nil {
		t.Fatalf("create restricted role: %v", err)
	}

	// Cleanup is registered immediately after creation, and deliberately uses
	// its OWN short-lived connections rather than the pools above — those are
	// closed by the deferred Close() calls before t.Cleanup callbacks run,
	// which is exactly the ordering bug that leaked roles in
	// cmd/migrate/completeness_pg_test.go. Errors are reported, not discarded.
	t.Cleanup(func() {
		cleanupCtx := context.Background()

		if tp, err := pgxpool.New(cleanupCtx, targetDSN); err == nil {
			defer tp.Close()
			if _, err := tp.Exec(cleanupCtx, fmt.Sprintf(`DROP OWNED BY %q CASCADE`, role)); err != nil {
				t.Logf("cleanup: DROP OWNED BY %s: %v", role, err)
			}
		} else {
			t.Logf("cleanup: connect target to drop owned objects of %s: %v", role, err)
		}

		rp, err := pgxpool.New(cleanupCtx, rootDSN)
		if err != nil {
			t.Errorf("cleanup: cannot connect to drop role %s — it may leak: %v", role, err)
			return
		}
		defer rp.Close()
		if _, err := rp.Exec(cleanupCtx, fmt.Sprintf(`DROP ROLE IF EXISTS %q`, role)); err != nil {
			t.Errorf("cleanup: DROP ROLE %s failed, the role leaks into the cluster: %v", role, err)
		}
	})

	grants := []string{
		fmt.Sprintf(`GRANT USAGE ON SCHEMA public TO %q`, role),
		fmt.Sprintf(`GRANT ALL PRIVILEGES ON ALL TABLES IN SCHEMA public TO %q`, role),
		fmt.Sprintf(`GRANT ALL PRIVILEGES ON ALL SEQUENCES IN SCHEMA public TO %q`, role),
		fmt.Sprintf(`GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA public TO %q`, role),
	}
	for _, g := range grants {
		if _, err := target.Exec(ctx, g); err != nil {
			t.Fatalf("grant: %v", err)
		}
	}
	if !withRolePermissionsGrant {
		// Reproduce the real-world trigger: the serving role can connect and
		// read most things, but not the RBAC mapping.
		if _, err := target.Exec(ctx,
			fmt.Sprintf(`REVOKE ALL ON iam_role_permissions FROM %q`, role)); err != nil {
			t.Fatalf("revoke iam_role_permissions: %v", err)
		}
	}

	u, err := url.Parse(targetDSN)
	if err != nil {
		t.Fatalf("parse target DSN: %v", err)
	}
	u.User = url.UserPassword(role, password)
	return u.String()
}

// assertStartupRefused runs startServer and requires that it fails without
// ever serving. This is the single assertion that matters for every
// security-initialization failure.
func assertStartupRefused(t *testing.T, cfg ServeConfig, wantErrContains string) {
	t.Helper()

	done := make(chan error, 1)
	go func() { done <- startServer(cfg) }()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("startServer returned nil — it must refuse to start, not serve")
		}
		t.Logf("startup refused as required: %v", err)
		if wantErrContains != "" && !strings.Contains(err.Error(), wantErrContains) {
			t.Errorf("error should mention %q so the operator can act on it; got: %v",
				wantErrContains, err)
		}
	case <-time.After(45 * time.Second):
		t.Fatal("startServer did not return — it appears to be SERVING despite a security " +
			"initialization failure, which is the P0-B defect")
	}

	if portIsListening(cfg.Port) {
		t.Errorf("port %s is accepting connections after a refused startup — "+
			"the server must not become reachable", cfg.Port)
	}
}

// ── P0-B: fail-closed startup ────────────────────────────────────────────────

// Scenario: the serving role cannot read iam_role_permissions. Previously this
// disabled authentication and RBAC and served everything as platform-admin.
func TestStartServer_RolePermissionsPermissionDenied_RefusesToStart(t *testing.T) {
	rootDSN, redisURL := requireServeTestEnv(t)
	dbDSN := newServeTestDatabase(t, rootDSN, true)
	servingDSN := newRestrictedServingRole(t, rootDSN, dbDSN, false)

	assertStartupRefused(t, ServeConfig{
		Port:     freePort(t),
		DB:       servingDSN,
		Redis:    redisURL,
		LogLevel: "error",
		AppName:  "awo-test",
	}, "authorization cannot be enforced")
}

// Scenario: IAM tables do not exist at all (unmigrated database). This is the
// case the original fail-open code was written for; it must now refuse.
func TestStartServer_MissingIAMTables_RefusesToStart(t *testing.T) {
	rootDSN, redisURL := requireServeTestEnv(t)
	dbDSN := newServeTestDatabase(t, rootDSN, false) // no migrations
	servingDSN := newRestrictedServingRole(t, rootDSN, dbDSN, true)

	assertStartupRefused(t, ServeConfig{
		Port:     freePort(t),
		DB:       servingDSN,
		Redis:    redisURL,
		LogLevel: "error",
		AppName:  "awo-test",
	}, "authorization cannot be enforced")
}

// Scenario: an unreachable database. Stands in for a timeout or connection
// failure during security initialization — it must not degrade.
func TestStartServer_DatabaseUnreachable_RefusesToStart(t *testing.T) {
	_, redisURL := requireServeTestEnv(t)

	assertStartupRefused(t, ServeConfig{
		Port: freePort(t),
		// Port 1 is reserved and nothing listens there.
		DB:       "postgres://nobody:nobody@127.0.0.1:1/absent?sslmode=disable&connect_timeout=2",
		Redis:    redisURL,
		LogLevel: "error",
		AppName:  "awo-test",
	}, "")
}

// Scenario: a superuser DSN. Phase 0's bootstrap.validateServingRole must
// reject it before anything is served.
func TestStartServer_UnsafeSuperuserRole_RefusesToStart(t *testing.T) {
	rootDSN, redisURL := requireServeTestEnv(t)
	dbDSN := newServeTestDatabase(t, rootDSN, true)

	assertStartupRefused(t, ServeConfig{
		Port:     freePort(t),
		DB:       dbDSN, // the privileged TEST_DATABASE_URL role
		Redis:    redisURL,
		LogLevel: "error",
		AppName:  "awo-test",
	}, "role safety")
}

// Scenario: insecure development mode requested from a production
// configuration. Must fail before any infrastructure is touched — note this
// test provides a DSN that would never connect, proving the refusal happens
// first.
func TestStartServer_InsecureModeRequestedInProduction_RefusesToStart(t *testing.T) {
	t.Setenv(envAwoEnv, "production")
	t.Setenv(envDevInsecureNoAuth, "true")

	assertStartupRefused(t, ServeConfig{
		Port:     freePort(t),
		DB:       "postgres://unused:unused@127.0.0.1:1/unused?sslmode=disable",
		Redis:    "redis://127.0.0.1:1",
		LogLevel: "error",
		AppName:  "awo-test",
	}, envAwoEnv)
}

// Scenario: the insecure flag set with no AWO_ENV at all — the likeliest
// accident, a flag carried over from a developer's shell into a deployment.
func TestStartServer_InsecureModeWithoutEnvDeclaration_RefusesToStart(t *testing.T) {
	t.Setenv(envAwoEnv, "")
	t.Setenv(envDevInsecureNoAuth, "1")

	assertStartupRefused(t, ServeConfig{
		Port:     freePort(t),
		DB:       "postgres://unused:unused@127.0.0.1:1/unused?sslmode=disable",
		Redis:    "redis://127.0.0.1:1",
		LogLevel: "error",
		AppName:  "awo-test",
	}, envAwoEnv)
}

// ── P0-B + P1-C: the successful secure path, end to end ──────────────────────

// TestStartServer_SecureStartup_ServesAndRunsRelay_PG is the positive case: a
// correctly migrated database and a properly restricted serving role must
// produce a server that becomes ready, enforces authentication, runs the
// outbox relay (P1-C), dispatches workflow-trigger intents through the
// subscribed WorkflowTriggerSubscriber, and shuts down cleanly on SIGTERM.
func TestStartServer_SecureStartup_ServesAndRunsRelay_PG(t *testing.T) {
	rootDSN, redisURL := requireServeTestEnv(t)
	dbDSN := newServeTestDatabase(t, rootDSN, true)
	servingDSN := newRestrictedServingRole(t, rootDSN, dbDSN, true)
	port := freePort(t)

	// Explicitly production posture: no dev escape hatch in play.
	t.Setenv(envAwoEnv, "production")
	t.Setenv(envDevInsecureNoAuth, "")

	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dbDSN)
	if err != nil {
		t.Fatalf("connect admin pool: %v", err)
	}
	defer admin.Close()

	done := make(chan error, 1)
	go func() {
		done <- startServer(ServeConfig{
			Port:     port,
			DB:       servingDSN,
			Redis:    redisURL,
			LogLevel: "info",
			AppName:  "awo-test",
		})
	}()

	// Wait for readiness, failing if startServer exits first.
	readyURL := "http://127.0.0.1:" + port + "/health/ready"
	var ready bool
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			t.Fatalf("startServer exited before becoming ready: %v", err)
		default:
		}
		resp, err := http.Get(readyURL)
		if err == nil {
			code := resp.StatusCode
			resp.Body.Close()
			if code == http.StatusOK {
				ready = true
				break
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	if !ready {
		t.Fatal("server never became ready")
	}
	t.Log("server became ready under a restricted serving role with auth+RBAC enforced")

	t.Run("AuthenticationIsEnforced", func(t *testing.T) {
		// A request with no credentials must be rejected. Before the P0-B fix,
		// a security-init failure would have served this as platform-admin.
		resp, err := http.Get("http://127.0.0.1:" + port + "/api/v1/business/expenses")
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusNotFound {
			t.Errorf("unauthenticated request got %d; expected 401 (or 404 from tenant resolution), "+
				"never a success", resp.StatusCode)
		}
	})

	t.Run("AuditHistoryRejectsUnauthenticatedRequests", func(t *testing.T) {
		// P0-A over the real server: no credentials must never reach audit data.
		resp, err := http.Get("http://127.0.0.1:" + port +
			"/api/v1/business/expenses/" + uuid.New().String() + "/history")
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			t.Error("audit history must not be served to an unauthenticated caller")
		}
	})

	// P1-C: prove the relay is actually running inside this process by giving
	// it real work. A plain event has no subscriber, so deliver() succeeds and
	// the relay marks it delivered — only a running relay can do that.
	// actor_id is written explicitly as uuid.Nil because that is exactly what
	// OutboxWriter.Publish does for a system-actor event (it passes
	// e.ActorID, never NULL). Omitting the column leaves it NULL, which
	// claim's scan cannot handle — see "Remaining risks" in the report.
	t.Run("OutboxRelayIsRunningAndDeliversEvents", func(t *testing.T) {
		tenantID := seedActiveTenant(t, admin)
		eventID := uuid.New()
		if _, err := admin.Exec(ctx, `
			INSERT INTO events_outbox
			  (id, tenant_id, type, entity_name, record_id, actor_id, system_actor,
			   payload, occurred_at, attempts)
			VALUES ($1, $2, 'test.relay.probe', 'business_expense', $3, $4, 'test',
			        '{}'::jsonb, now(), 0)`,
			eventID, tenantID, uuid.New(), uuid.Nil); err != nil {
			t.Fatalf("insert outbox row: %v", err)
		}

		if !waitForOutbox(t, admin, eventID, `delivered_at IS NOT NULL`, 20*time.Second) {
			t.Error("the outbox row was never delivered — the relay is not running in awo serve, " +
				"which is the P1-C defect")
		}
	})

	// P1-C: prove the WorkflowTriggerSubscriber is subscribed. With no
	// TEMPORAL_HOST the executor is workflow.NoopExecutor, so dispatch fails
	// with ErrWorkflowUnavailable — a retry-eligible error. A row whose
	// attempts increment proves the subscriber ran; an undelivered row with
	// attempts still 0 would mean nothing was subscribed for this event type.
	t.Run("WorkflowTriggerSubscriberIsWiredAndRetriesOnFailure", func(t *testing.T) {
		if os.Getenv("TEMPORAL_HOST") != "" {
			t.Skip("TEMPORAL_HOST is set; this test asserts the degraded-mode retry path")
		}
		tenantID := seedActiveTenant(t, admin)
		eventID := uuid.New()
		if _, err := admin.Exec(ctx, `
			INSERT INTO events_outbox
			  (id, tenant_id, type, entity_name, record_id, actor_id, system_actor,
			   payload, occurred_at, attempts)
			VALUES ($1, $2, $5, 'business_expense', $3, $4, 'test',
			        $6::jsonb, now(), 0)`,
			eventID, tenantID, uuid.New(), uuid.Nil,
			string(events.EventWorkflowTriggerFired),
			// def.ActionWorkflowSpec has no JSON tags, so the field names are
			// the Go field names. A well-formed spec means the dispatch failure
			// comes from workflow.NoopExecutor (ErrWorkflowUnavailable) — the
			// real degraded-mode path — rather than an unmarshal error.
			`{"WorkflowFn":"TestWorkflow","TaskQueue":"test-queue","WorkflowID":"test-wf-1"}`,
		); err != nil {
			t.Fatalf("insert workflow-trigger outbox row: %v", err)
		}

		if !waitForOutbox(t, admin, eventID, `attempts > 0`, 20*time.Second) {
			t.Error("the workflow-trigger event was never attempted — WorkflowTriggerSubscriber " +
				"is not subscribed in awo serve")
		}
		var delivered bool
		if err := admin.QueryRow(ctx,
			`SELECT delivered_at IS NOT NULL FROM events_outbox WHERE id = $1`, eventID).Scan(&delivered); err != nil {
			t.Fatalf("read outbox row: %v", err)
		}
		if delivered {
			t.Error("a workflow trigger must NOT be marked delivered while the executor is " +
				"unavailable — it must stay retry-eligible")
		}
	})

	// Graceful shutdown on SIGTERM. signal.NotifyContext is active for the
	// duration of startServer, so the signal is handled rather than fatal.
	t.Run("GracefulShutdownOnSIGTERM", func(t *testing.T) {
		// Only signal while startServer is still running. signal.NotifyContext
		// installs the SIGTERM handler for the duration of startServer and
		// removes it on return (deferred stop()); a SIGTERM delivered after
		// that would terminate the test binary outright, skipping every
		// t.Cleanup and leaking the throwaway database and role. An earlier
		// development run was killed exactly that way.
		select {
		case err := <-done:
			t.Fatalf("server exited before the shutdown test could run: %v", err)
		default:
		}
		if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
			t.Fatalf("send SIGTERM: %v", err)
		}
		select {
		case err := <-done:
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				t.Errorf("graceful shutdown returned an error: %v", err)
			}
		case <-time.After(45 * time.Second):
			t.Fatal("server did not shut down within 45s of SIGTERM")
		}
		if portIsListening(port) {
			t.Error("port is still accepting connections after shutdown")
		}
	})
}

// TestStartServer_ExplicitDevModeStillWorks_PG confirms the development
// convenience was preserved rather than deleted: with both signals set, an
// unmigrated database still yields a usable local server.
func TestStartServer_ExplicitDevModeStillWorks_PG(t *testing.T) {
	rootDSN, redisURL := requireServeTestEnv(t)
	dbDSN := newServeTestDatabase(t, rootDSN, false) // deliberately unmigrated
	servingDSN := newRestrictedServingRole(t, rootDSN, dbDSN, true)
	port := freePort(t)

	t.Setenv(envAwoEnv, "development")
	t.Setenv(envDevInsecureNoAuth, "true")

	done := make(chan error, 1)
	go func() {
		done <- startServer(ServeConfig{
			Port:     port,
			DB:       servingDSN,
			Redis:    redisURL,
			LogLevel: "error",
			AppName:  "awo-test",
		})
	}()

	readyURL := "http://127.0.0.1:" + port + "/health/ready"
	var ready bool
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			t.Fatalf("explicit dev mode must still start, but startServer exited: %v", err)
		default:
		}
		resp, err := http.Get(readyURL)
		if err == nil {
			resp.Body.Close()
			ready = true
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	if !ready {
		t.Fatal("explicit development mode did not become reachable — the dev workflow regressed")
	}

	// As above: never signal after startServer has already returned.
	select {
	case err := <-done:
		t.Fatalf("dev-mode server exited before shutdown could be tested: %v", err)
	default:
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatalf("send SIGTERM: %v", err)
	}
	select {
	case <-done:
	case <-time.After(45 * time.Second):
		t.Fatal("dev-mode server did not shut down within 45s")
	}
}

// ── helpers ──────────────────────────────────────────────────────────────────

func seedActiveTenant(t *testing.T, pool *pgxpool.Pool) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := pool.Exec(context.Background(), `
		INSERT INTO platform_tenant (id, slug, name, status, contact_email)
		VALUES ($1, $2, 'Relay Test Tenant', 'ACTIVE', 'relay@example.test')`,
		id, "relay-"+strings.ReplaceAll(id.String(), "-", "")[:8])
	if err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	return id
}

// waitForOutbox polls one outbox row until cond holds or the timeout expires.
func waitForOutbox(t *testing.T, pool *pgxpool.Pool, id uuid.UUID, cond string, timeout time.Duration) bool {
	t.Helper()
	query := fmt.Sprintf(`SELECT (%s) FROM events_outbox WHERE id = $1`, cond)
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		var ok bool
		if err := pool.QueryRow(context.Background(), query, id).Scan(&ok); err != nil {
			t.Fatalf("poll outbox (%s): %v", cond, err)
		}
		if ok {
			return true
		}
		time.Sleep(250 * time.Millisecond)
	}
	return false
}
