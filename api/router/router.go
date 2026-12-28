// Package router registers all auto-generated CRUD and action routes derived
// from the CompiledSchema onto a Fiber app.
//
// Route pattern (per entity, using EntitySchema.RoutePrefix):
//   - GET    /api/v1/{module}/{resource}          → List
//   - GET    /api/v1/{module}/{resource}/:id      → Get
//   - POST   /api/v1/{module}/{resource}          → Create
//   - PATCH  /api/v1/{module}/{resource}/:id      → Update
//   - DELETE /api/v1/{module}/{resource}/:id      → Delete
//   - DELETE /api/v1/{module}/{resource}          → DeleteBatch (body: {"ids": [...]})
//   - POST   /api/v1/{module}/{resource}/:id/:action → Action handler
//
// Permission checks use EntitySchema.PermissionNamespace as the Casbin object.
// No entity name or path is constructed at runtime — all values come from
// the compiled EntitySchema.
package router

import (
	"fmt"
	"strings"

	goredis "github.com/go-redis/redis/v8"
	"github.com/gofiber/fiber/v2"
	pgxlib "github.com/jackc/pgx/v5/pgxpool"

	"awo.so/awo/api/authz"
	"awo.so/awo/api/handler"
	api_meta "awo.so/awo/api/meta"
	"awo.so/awo/api/middleware"
	api_sdui "awo.so/awo/api/sdui"
	"awo.so/awo/api/service"
	"awo.so/awo/audit"
	"awo.so/awo/auth"
	"awo.so/awo/cache"
	"awo.so/awo/compiler"
	contrib "awo.so/awo/contrib/pgx"
	contribredis "awo.so/awo/contrib/redis"
	"awo.so/awo/def"
	"awo.so/awo/driver"
	"awo.so/awo/events"
	"awo.so/awo/naming"
	"awo.so/awo/runtime"
	sdui_engine "awo.so/awo/sdui/engine"
)

// RegisterOptions carries dependencies needed to build handlers.
type RegisterOptions struct {
	Pool  *pgxlib.Pool
	Redis *goredis.Client
	// IAM provides session and API token validation. The interface type keeps
	// the router decoupled from the concrete *iam.AuthService implementation,
	// which is important for framework extraction readiness.
	// IAM, Tenants and Authz are the three halves of the security contract and
	// are REQUIRED unless InsecureDisableSecurity is explicitly set. See
	// [RegisterOptions.Validate] for why nil is no longer a silent default.
	IAM     middleware.SessionValidator                // authentication (RequireAuth)
	Tenants driver.EntityRepository[*def.EntityRecord] // tenant resolution + isolation
	Authz   auth.PolicyEvaluator                       // authorization (per-route permissions)

	// InsecureDisableSecurity registers every entity route with NO
	// authentication, NO authorization and NO tenant resolution. Every request
	// then reaches the handlers unchecked.
	//
	// It exists because a local sandbox against an unmigrated database is a
	// legitimate workflow, and deleting that capability would push developers
	// toward worse workarounds. But it must be *chosen*, never inherited from
	// a nil field: before this existed, omitting Authz silently registered all
	// six CRUD routes per entity with no permission check at all, and omitting
	// IAM silently dropped authentication — a consumer could ship an entirely
	// open API and only discover it in production.
	//
	// Serving entrypoints gate this behind their own explicit, two-signal
	// development mode (AWO_ENV=development plus AWO_DEV_INSECURE_NO_AUTH),
	// so it cannot be reached from a production configuration.
	InsecureDisableSecurity bool
	// Note: there is deliberately no Temporal field here (Phase 2 Step 6).
	// EntityService never calls Temporal directly — a WorkflowTrigger firing
	// publishes a durable workflow-start intent through EventPublisher below,
	// dispatched independently by the outbox relay's WorkflowTriggerSubscriber,
	// which is wired at process bootstrap directly against the relay, not
	// through this router.
	//
	// AuditWriter is the production audit implementation. When nil, auditing is
	// disabled and audit.NoopAuditWriter{} is used automatically. In production,
	// pass audit.NewTransactionalWriter(contrib.NewPoolQuerier(pool)).
	AuditWriter audit.AuditWriter

	// AuditSigningSecret is the HMAC-SHA256 key used to derive a non-reversible
	// SessionID for audit records. Set from the AUDIT_SIGNING_SECRET env var.
	// An empty string disables session correlation (acceptable in dev/test).
	AuditSigningSecret string

	// SDUIEngine drives SDUI endpoint generation at /api/v1/ui/{module}/{resource}/...
	// and the /api/v1/ui/nav navigation endpoint.
	// When nil, the /api/v1/ui/* endpoints are not registered.
	SDUIEngine *sdui_engine.Engine

	// AuditQueryer provides audit history reads for the
	// GET /api/v1/{module}/{resource}/:id/history route.
	// When nil, audit.NoopQueryer is used (history endpoints return empty).
	// In production, pass a *audit.PoolQueryer backed by the pool, or the
	// *audit.PostgresWriter (which implements both AuditWriter and Queryer).
	AuditQueryer audit.Queryer

	// EventPublisher writes durable domain events — lifecycle events AND
	// workflow-trigger intents (Phase 2 Step 6) — to the transactional
	// outbox for every Create/Update/Delete/CreateBatch mutation
	// (PHASE2_ARCHITECTURE_PLAN.md §6, ADR-025 §5/§10/§14). When nil,
	// events.NoopPublisher{} is used automatically (no events published —
	// matches this option's existing degraded-mode convention for
	// AuditWriter). In production, pass events/outbox.NewWriter(pool).
	EventPublisher events.Publisher

	// LinkResolver resolves human-readable labels for FieldTypeLink fields
	// (see [driver.LinkLabelResolver]) so list/detail responses carry a
	// "<field>_label" value instead of forcing UI layers to display a bare
	// UUID. When nil, every linked field still gets "<field>_label" as a
	// raw-id fallback (EntityService.resolveLinkLabels), just never upgraded
	// to a real display name. In production, pass contrib.NewLinkResolver(pool).
	LinkResolver driver.LinkLabelResolver
}

// Validate enforces the router's security contract.
//
// # Why this is a hard error rather than a default
//
// Authentication, tenant resolution and authorization used to be optional:
// each nil field simply skipped its middleware, and a nil Authz additionally
// switched every generated CRUD route to a no-permission-check variant. The
// failure mode was silent and total — a framework consumer who forgot one
// field got a fully open API with no startup warning, no log line and no
// behavioural hint until someone exercised it in production. "Fail open" is
// never an acceptable default for an authorization gate.
//
// So all three are now required, and running without them must be stated out
// loud via InsecureDisableSecurity. Validate returns one error naming every
// missing piece, so a misconfiguration is fixed in one pass rather than
// discovered one field at a time.
//
// # Public routes
//
// Every route Register mounts lives under /api/v1 and is protected. Routes
// that are intentionally public — health, metrics, OpenAPI — are deliberately
// NOT registered here; serving entrypoints mount those on the bare app, above
// this group. That separation is the declaration: if a route is reachable
// without credentials, it is because it was never put inside this group.
func (o RegisterOptions) Validate() error {
	if o.InsecureDisableSecurity {
		return nil
	}
	var missing []string
	if o.IAM == nil {
		missing = append(missing, "IAM (authentication: no session validation would run)")
	}
	if o.Tenants == nil {
		missing = append(missing, "Tenants (tenant resolution: requests would carry no tenant context)")
	}
	if o.Authz == nil {
		missing = append(missing, "Authz (authorization: every CRUD route would register with no permission check)")
	}
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf(
		"router.Register: refusing to mount an unprotected API — missing required security "+
			"components: %s. Supply them, or set RegisterOptions.InsecureDisableSecurity "+
			"explicitly if you really intend an unauthenticated sandbox",
		strings.Join(missing, "; "))
}

// Register mounts the full auto-generated API onto app under /api/v1/entities/.
// The API group has the full middleware pipeline applied
// (tenant→auth→tenant-identity→ratelimit).
//
// It returns an error when [RegisterOptions.Validate] rejects the
// configuration. Callers MUST treat that as fatal: on error nothing is
// mounted, and continuing would serve a schema with no routes rather than an
// unprotected one — but the configuration bug is still real and must stop
// startup.
func Register(app *fiber.App, schema *compiler.CompiledSchema, opts RegisterOptions) error {
	if err := opts.Validate(); err != nil {
		return err
	}
	// Build a Redis-backed rate-limit counter.
	var counter cache.Counter
	if opts.Redis != nil {
		counter = contribredis.New(opts.Redis)
	} else {
		counter = cache.NoopCounter{}
	}

	// Shared middleware applied once at the /api/v1 group level.
	// Each entity group inherits these; individual route groups are mounted
	// directly at their RoutePrefix paths.
	api := app.Group("/api/v1")
	if opts.Tenants != nil {
		api.Use(middleware.TenantResolver(opts.Tenants))
	}
	if opts.IAM != nil {
		api.Use(middleware.RequireAuth(opts.IAM, opts.AuditSigningSecret))
	}
	// Tenant identity reconciliation. MUST come after both TenantResolver
	// (which derives a tenant from the client-supplied X-Tenant-ID header or
	// subdomain) and RequireAuth (which derives one from the validated
	// session). Until this existed nothing compared the two, while the data
	// path used the header's value — a confirmed cross-tenant read/write
	// bypass. See middleware.RequireTenantMatch for the full analysis.
	//
	// It is mounted only when both halves are present, because with either
	// missing there is no pair to reconcile: without IAM there is no
	// authenticated identity (the explicitly-insecure development mode, which
	// serving entrypoints gate behind two deliberate signals), and without
	// Tenants there is no resolved tenant at all.
	if opts.IAM != nil && opts.Tenants != nil {
		api.Use(middleware.RequireTenantMatch())
	}
	api.Use(middleware.RateLimit(counter, middleware.DefaultRateLimit))

	// One pipeline shared across all entity handlers — it holds the compiled
	// schema and performs O(1) entity lookup by QualifiedName.
	// NewPipeline panics on nil auditWriter; guard here so callers don't need to.
	aw := opts.AuditWriter
	if aw == nil {
		aw = audit.NoopAuditWriter{}
	}
	pipeline := runtime.NewPipeline(schema, aw)

	// Wire naming-series allocation (K0-7). WithNamingService had no callers
	// anywhere, so every entity declaring a NamingSeries field persisted an
	// empty identifier — silently, since the allocation step was skipped
	// whenever the service was nil.
	//
	// Only a real counter is attached. cache.NoopCounter always returns 0,
	// so attaching it would hand every record the same number, which is worse
	// than refusing: duplicate document identifiers are not recoverable by
	// retrying. With no counter the pipeline refuses a create that needs an
	// allocation and says why, and leaves every entity without a series
	// field working normally.
	if opts.Redis != nil {
		pipeline = pipeline.WithNamingService(naming.NewNamingSeriesService(contribredis.New(opts.Redis)))
	}

	// Resolve the audit queryer once; used for all history routes.
	aq := opts.AuditQueryer
	if aq == nil {
		aq = audit.NoopQueryer{}
	}

	// Resolve the event publisher once; shared across all entity services.
	pub := opts.EventPublisher
	if pub == nil {
		pub = events.NoopPublisher{}
	}

	// One ActionContextFactory shared across every entity's handler — it
	// wires runtime.ActionContext's TxFn/RepoFn/Publish to real
	// infrastructure (Phase 2 Step 4), so def.ActionContext.Runtime is
	// non-nil and genuinely functional for every real action invocation.
	// Every entity's EntityService is registered on it below before any
	// route can be reached, so any action can reach any other entity via
	// Repo(entityName), not just the entity its own route is declared on.
	actionRuntimes := service.NewActionContextFactory(pub)

	for _, es := range schema.Entities {
		repo := contrib.NewRepository(opts.Pool, es)
		svc := service.NewEntityService(es, repo, pipeline).WithPublisher(pub).WithLinkResolver(opts.LinkResolver)
		actionRuntimes.Register(svc)
		h := handler.NewEntityHandler(es, svc, actionRuntimes)
		// Idempotency needs a pool to reach platform_idempotency_key. With
		// no pool the handler refuses a request carrying the header rather
		// than executing it unguarded — see EntityHandler.idempotentCreate.
		if opts.Pool != nil {
			h = h.WithIdempotency(contrib.NewIdempotencyStore(opts.Pool))
		}
		// The executor consults the evaluator itself, so authorization holds
		// on every path into it — not only on requests that passed through
		// the route middleware.
		if opts.Authz != nil {
			h = h.WithAuthz(opts.Authz)
		}

		// RoutePrefix is already the full path "/api/v1/{module}/{resource}".
		// Fiber groups interpret the path relative to the app, not the parent group,
		// when an absolute path is given. Use the compiled prefix directly.
		perm := es.PermissionNamespace // Casbin object — equals QualifiedName
		entity := api.Group("/" + es.Module + "/" + es.APIResource)

		// Apply RBAC per HTTP method if an evaluator is wired.
		if opts.Authz != nil {
			entity.Get("/", authz.RequirePermission(opts.Authz, perm, "read"), h.List)
			entity.Post("/", authz.RequirePermission(opts.Authz, perm, "create"), h.Create)
			entity.Get("/:id", authz.RequirePermission(opts.Authz, perm, "read"), h.Get)
			entity.Patch("/:id", authz.RequirePermission(opts.Authz, perm, "write"), h.Update)
			entity.Delete("/:id", authz.RequirePermission(opts.Authz, perm, "delete"), h.Delete)
			entity.Delete("/", authz.RequirePermission(opts.Authz, perm, "delete"), h.DeleteBatch)
		} else {
			entity.Get("/", h.List)
			entity.Post("/", h.Create)
			entity.Get("/:id", h.Get)
			entity.Patch("/:id", h.Update)
			entity.Delete("/:id", h.Delete)
			entity.Delete("/", h.DeleteBatch)
		}

		// Register action routes from the compiled Actions slice.
		for _, action := range es.Actions {
			actionName := action.Name // capture loop var
			if opts.Authz != nil {
				entity.Post("/:id/"+actionName, authz.RequirePermission(opts.Authz, perm, actionName), func(c *fiber.Ctx) error {
					return h.Action(c, actionName)
				})
			} else {
				entity.Post("/:id/"+actionName, func(c *fiber.Ctx) error {
					return h.Action(c, actionName)
				})
			}
		}

		// Register audit history route for entities with AllowAudit: true.
		// GET /:id/history returns the ordered mutation timeline for a record.
		// Guarded by the entity's read permission (same as GET /:id).
		if es.AllowAudit {
			hh := handler.NewHistoryHandler(es, aq)
			if opts.Authz != nil {
				entity.Get("/:id/history", authz.RequirePermission(opts.Authz, perm, "read"), hh.Handle)
			} else {
				entity.Get("/:id/history", hh.Handle)
			}
		}
	}

	// SDUI engine endpoints: /api/v1/ui/{module}/{resource}/... and /api/v1/ui/nav.
	// Shares the /api/v1 middleware group (tenant + auth + ratelimit).
	if opts.SDUIEngine != nil {
		h := api_sdui.New(schema, opts.SDUIEngine, opts.Authz)
		uiGroup := api.Group("/ui")
		h.Register(uiGroup)
	}

	return nil
}

// RegisterMeta mounts the Metadata API at /api/v1/meta/... on app.
// No authentication required — entity schema is not sensitive.
// Must be called before Register so the /api/v1/meta group is not shadowed
// by the authenticated /api/v1 group.
func RegisterMeta(app *fiber.App, schema *compiler.CompiledSchema) {
	h := api_meta.New(schema)
	meta := app.Group("/api/v1/meta")
	h.Register(meta)
}

// RegisterMiddleware applies the global (pre-auth) middleware pipeline to app.
// Must be called before Register. CORSConfig is applied at the global level so
// preflight OPTIONS requests are answered before the auth middleware runs.
func RegisterMiddleware(app *fiber.App, corsCfg middleware.CORSConfig) {
	app.Use(middleware.RequestID())
	app.Use(middleware.Logger())
	app.Use(middleware.Recovery())
	app.Use(middleware.CORS(corsCfg))
}
