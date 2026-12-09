package middleware

import (
	"log/slog"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"

	"awo.so/awo/api/response"
	"awo.so/awo/auth"
	"awo.so/awo/runtime"
	"awo.so/awo/runtime/tenant"
)

// RequireTenantMatch reconciles the two tenant identities that reach every
// authenticated request and establishes a single authoritative one for
// everything downstream.
//
// # The vulnerability this closes
//
// Two tenant identities arrive at a handler, and they are not equally
// trustworthy:
//
//   - The **session** tenant (auth.ViewerContext.TenantID) is established by
//     AuthService.Login, which sets tenant context from the login request,
//     looks the user up *under that tenant's RLS*, and verifies their
//     password. Passing login therefore proves membership of that tenant.
//     A client cannot choose it.
//   - The **requested** tenant (tenant.TenantContext, set by TenantResolver)
//     comes from the client-supplied X-Tenant-ID header or subdomain. It is
//     verified only to exist and be ACTIVE — never to be a tenant the caller
//     belongs to.
//
// Nothing used to compare them, while the entire data path
// (contrib/pgx.Repository — tenant_id column values and the set_tenant_context
// RLS GUC) used the *requested* one. A user holding an ordinary role in
// tenant A could therefore send "X-Tenant-ID: <tenant B>" and read, list,
// create, update and delete tenant B's records — authorization evaluated
// against A's roles while PostgreSQL RLS ran as B. This was demonstrated
// end to end against real PostgreSQL and verified in the database rows
// (docs/audit/TECHNICAL_DEBT.md P1-7).
//
// # Why this is one central middleware
//
// Fixing it per handler was explicitly rejected: there are 106 generated
// routes plus SDUI, reports and link resolution, and any future route would
// have to remember. Placing the reconciliation in the shared chain makes the
// invariant hold for every route that inherits it, including routes that do
// not exist yet.
//
// # Ordering requirement
//
// This must run AFTER both TenantResolver and RequireAuth. TenantResolver
// cannot be moved after RequireAuth: session recovery from PostgreSQL
// (AuthService.recoverSessionFromDB) reads the RLS-protected iam_session
// table and requires a tenant context to already be present. So the chain
// stays tenant→auth and this middleware closes the gap behind both.
//
// # Behavior
//
//   - No authenticated viewer -> 401. Fail closed; this middleware is only
//     ever mounted behind RequireAuth, so absence means the chain was
//     mis-assembled.
//   - No resolved tenant context -> 403. Fail closed rather than inventing
//     one from the session: downstream code expects the tenant record's
//     status and metadata to have been validated by TenantResolver.
//   - Requested tenant != session tenant -> 403, logged. This is either a
//     deliberate cross-tenant attempt or a pipeline bug, and both deserve to
//     be visible.
//   - Otherwise the tenant context is rebuilt with the session's tenant ID,
//     so "the effective tenant is the authenticated tenant" is true by
//     construction rather than by the two happening to agree.
//
// # Platform administrators
//
// Platform admins are deliberately NOT exempt. A platform-admin role bypasses
// Casbin authorization, but letting it also bypass tenant identity validation
// would reinstate exactly the cross-tenant path this closes, through a role
// that is assigned in ordinary IAM data. Cross-tenant administrative access
// must arrive as an explicit, separately authorized tenant-switching
// mechanism backed by verified membership — which does not exist yet and is
// deliberately not inferred from a header here.
//
// # Multi-tenant users
//
// Awo has no multi-tenant membership model: iam_user is one row *per tenant*
// (unique on tenant_id+email) and iam_user_role is tenant-scoped, so
// "membership" means "login succeeded in that tenant" and a session carries
// exactly one tenant. Supporting a user across tenants therefore requires a
// real membership table plus an audited switch operation, not a header.
func RequireTenantMatch() fiber.Handler {
	return func(c *fiber.Ctx) error {
		ctx := c.UserContext()

		viewer, ok := auth.TryViewerFromContext(ctx)
		if !ok || viewer == nil || viewer.TenantID() == uuid.Nil {
			return c.Status(fiber.StatusUnauthorized).JSON(response.Wrap(&runtime.BusinessError{
				Code:    "tenant.unauthenticated",
				Message: "Authentication is required.",
				Status:  fiber.StatusUnauthorized,
			}))
		}
		sessionTenant := viewer.TenantID()

		tc, ok := tenant.TryFromContext(ctx)
		if !ok {
			return c.Status(fiber.StatusForbidden).JSON(response.Wrap(&runtime.BusinessError{
				Code:    "tenant.unresolved",
				Message: "Tenant could not be determined for this request.",
				Status:  fiber.StatusForbidden,
			}))
		}

		if tc.TenantID != sessionTenant {
			slog.Warn("tenant identity mismatch — refusing cross-tenant request",
				"session_tenant_id", sessionTenant,
				"requested_tenant_id", tc.TenantID,
				"user_id", viewer.UserID(),
				"service_account_id", viewer.ServiceAccountID(),
				"is_platform_admin", viewer.IsPlatformAdmin(),
				"method", c.Method(),
				"path", c.Path(),
				"ip", c.IP(),
			)
			// Deliberately non-disclosing: the response must not confirm
			// whether the requested tenant exists.
			return c.Status(fiber.StatusForbidden).JSON(response.Wrap(&runtime.BusinessError{
				Code:    "tenant.forbidden",
				Message: "This request is not permitted for the authenticated tenant.",
				Status:  fiber.StatusForbidden,
			}))
		}

		// Re-assert the authenticated tenant as the effective one. The IDs are
		// equal at this point, so this changes no behavior today — it makes the
		// invariant explicit and keeps it true if TenantResolver ever changes
		// how it derives its value.
		tc.TenantID = sessionTenant
		c.SetUserContext(tenant.WithContext(ctx, tc))
		c.Locals("tenant_id", sessionTenant.String())
		return c.Next()
	}
}
