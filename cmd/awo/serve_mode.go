package main

import (
	"fmt"
	"os"
	"strings"
)

// Environment variables that govern whether `awo serve` is permitted to run
// without authentication and authorization.
const (
	// envAwoEnv selects the deployment posture. Anything other than
	// "development" — including unset — is treated as production.
	//
	// Defaulting to production is the whole point: a forgotten or missing
	// variable must land on the safe side, never the permissive one.
	envAwoEnv = "AWO_ENV"

	// envDevInsecureNoAuth opts in to serving with authentication, RBAC and
	// tenant resolution disabled. It is honoured ONLY when AWO_ENV=development.
	envDevInsecureNoAuth = "AWO_DEV_INSECURE_NO_AUTH"

	envValueDevelopment = "development"
)

// ServeSecurityMode is the resolved decision about how `awo serve` enforces
// authentication and authorization for this process.
type ServeSecurityMode struct {
	// InsecureNoAuth is true only when the operator explicitly asked, in an
	// explicitly non-production environment, for the server to run with no
	// authentication. When true the server injects a platform-admin viewer
	// into every request and registers no auth, RBAC or tenant middleware.
	InsecureNoAuth bool
}

// resolveServeSecurityMode decides whether this process may serve without
// authentication, and refuses ambiguous or dangerous combinations outright.
//
// # Why this exists
//
// `awo serve` previously degraded to unauthenticated, platform-admin-for-
// everyone operation whenever iam.AuthService.LoadRolePermissions returned
// *any* error — not only "IAM tables are missing", but a permission-denied on
// iam_role_permissions, a statement timeout, or a transient connection blip.
// The degraded path disabled RequireAuth, disabled the RBAC evaluator (which
// makes api/router register every route with no permission check at all),
// skipped TenantResolver, and injected a platform-admin viewer — and
// platform-admin bypasses authorization unconditionally. A single transient
// database error was therefore enough to turn a production server into an open
// one, and bootstrap.validateServingRole offered no protection because the
// database role itself was perfectly valid.
//
// The restricted serving role introduced in Phase 0 makes a permission error
// on iam_role_permissions *more* likely than it was under the old superuser
// configuration, which raised a latent footgun into a live one.
//
// # The rules
//
// Fail-closed by default, and make the insecure path impossible to reach by
// accident:
//
//  1. Production (AWO_ENV unset or anything but "development") never serves
//     without authentication, for any reason. Security initialization failures
//     abort startup instead of degrading.
//  2. Insecure mode requires TWO deliberate signals — AWO_ENV=development AND
//     AWO_DEV_INSECURE_NO_AUTH=true. One alone is never enough.
//  3. Asking for insecure mode in production is a hard startup error, not a
//     silently ignored request. A stray AWO_DEV_INSECURE_NO_AUTH left in a
//     production environment must stop the server loudly rather than be
//     quietly dropped — otherwise the operator never learns their deployment
//     tooling is carrying a dangerous flag.
func resolveServeSecurityMode(getenv func(string) string) (ServeSecurityMode, error) {
	env := strings.ToLower(strings.TrimSpace(getenv(envAwoEnv)))
	isDevelopment := env == envValueDevelopment

	requested, err := parseBoolEnv(getenv(envDevInsecureNoAuth))
	if err != nil {
		return ServeSecurityMode{}, fmt.Errorf(
			"%s is set to an unrecognised value: %w — use 'true' or 'false'",
			envDevInsecureNoAuth, err)
	}

	if !requested {
		return ServeSecurityMode{InsecureNoAuth: false}, nil
	}

	if !isDevelopment {
		return ServeSecurityMode{}, fmt.Errorf(
			"%s=true requires %s=%s, but %s is %q. Refusing to start: this combination would serve "+
				"every request as platform-admin with no authentication, no RBAC and no tenant "+
				"resolution. If this really is a development machine, set %s=%s explicitly; "+
				"otherwise remove %s from the environment",
			envDevInsecureNoAuth, envAwoEnv, envValueDevelopment, envAwoEnv, env,
			envAwoEnv, envValueDevelopment, envDevInsecureNoAuth)
	}

	return ServeSecurityMode{InsecureNoAuth: true}, nil
}

// parseBoolEnv interprets an environment variable as a boolean. An empty or
// unset value is false. Anything unrecognised is an error rather than a
// silently-false default: a misspelled value on a security switch must be
// reported, not guessed at.
func parseBoolEnv(raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "0", "false", "no", "off":
		return false, nil
	case "1", "true", "yes", "on":
		return true, nil
	default:
		return false, fmt.Errorf("%q is not a boolean", raw)
	}
}

// osGetenv is the production environment accessor. Tests pass their own.
func osGetenv(key string) string { return os.Getenv(key) }
