package main

import (
	"strings"
	"testing"
)

// Regression tests for P0-B: `awo serve` previously failed OPEN. Any error
// from LoadRolePermissions disabled authentication, disabled the RBAC
// evaluator (which makes api/router register every route with no permission
// check), skipped TenantResolver, and injected a platform-admin viewer into
// every request.
//
// These tests pin the configuration gate: insecure operation requires two
// deliberate signals, production never reaches it, and an ambiguous or
// misspelled value is an error rather than a guess.

// envMap builds a getenv func over a fixed map, so tests never touch the real
// process environment and can run in parallel.
func envMap(kv map[string]string) func(string) string {
	return func(k string) string { return kv[k] }
}

func TestResolveServeSecurityMode_DefaultsToSecure(t *testing.T) {
	// The most important case: a completely empty environment — which is what
	// a production container looks like when nobody set anything — must be
	// secure, not permissive.
	mode, err := resolveServeSecurityMode(envMap(nil))
	if err != nil {
		t.Fatalf("an empty environment must be valid, got error: %v", err)
	}
	if mode.InsecureNoAuth {
		t.Fatal("an empty environment must NOT enable insecure no-auth mode")
	}
}

func TestResolveServeSecurityMode_DevelopmentAloneIsNotEnough(t *testing.T) {
	// AWO_ENV=development on its own must not disable authentication. A
	// developer running against real data still gets a secure server.
	mode, err := resolveServeSecurityMode(envMap(map[string]string{
		envAwoEnv: "development",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if mode.InsecureNoAuth {
		t.Fatal("AWO_ENV=development alone must not enable insecure no-auth mode")
	}
}

func TestResolveServeSecurityMode_InsecureFlagInProductionIsHardError(t *testing.T) {
	// A stray AWO_DEV_INSECURE_NO_AUTH in a production environment must stop
	// the server loudly. Silently ignoring it would leave the operator unaware
	// that their deployment tooling carries a dangerous flag.
	for _, env := range []string{"", "production", "prod", "staging", "DEVELOPMENTX"} {
		t.Run("AWO_ENV="+env, func(t *testing.T) {
			mode, err := resolveServeSecurityMode(envMap(map[string]string{
				envAwoEnv:            env,
				envDevInsecureNoAuth: "true",
			}))
			if err == nil {
				t.Fatal("expected a hard error when insecure mode is requested outside development")
			}
			if mode.InsecureNoAuth {
				t.Fatal("insecure mode must never be enabled on an error")
			}
			if !strings.Contains(err.Error(), envAwoEnv) {
				t.Errorf("error should name %s so the operator can fix it: %v", envAwoEnv, err)
			}
		})
	}
}

func TestResolveServeSecurityMode_BothSignalsEnableInsecureMode(t *testing.T) {
	// The one supported way in. Both signals, explicitly.
	mode, err := resolveServeSecurityMode(envMap(map[string]string{
		envAwoEnv:            "development",
		envDevInsecureNoAuth: "true",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !mode.InsecureNoAuth {
		t.Fatal("AWO_ENV=development + AWO_DEV_INSECURE_NO_AUTH=true must enable insecure mode")
	}
}

func TestResolveServeSecurityMode_CaseAndWhitespaceTolerantForDevelopment(t *testing.T) {
	mode, err := resolveServeSecurityMode(envMap(map[string]string{
		envAwoEnv:            "  Development ",
		envDevInsecureNoAuth: " TRUE ",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !mode.InsecureNoAuth {
		t.Fatal("expected insecure mode for a case/whitespace variant of the explicit opt-in")
	}
}

func TestResolveServeSecurityMode_ExplicitFalseIsSecure(t *testing.T) {
	for _, v := range []string{"false", "0", "no", "off", ""} {
		mode, err := resolveServeSecurityMode(envMap(map[string]string{
			envAwoEnv:            "development",
			envDevInsecureNoAuth: v,
		}))
		if err != nil {
			t.Fatalf("value %q: unexpected error: %v", v, err)
		}
		if mode.InsecureNoAuth {
			t.Fatalf("value %q must not enable insecure mode", v)
		}
	}
}

func TestResolveServeSecurityMode_UnrecognisedValueIsRefused(t *testing.T) {
	// A misspelling on a security switch must not silently resolve to either
	// side. "flase" must not read as false any more than as true.
	// Note: surrounding whitespace is trimmed, so " TRUE " is a valid true and
	// is covered by TestResolveServeSecurityMode_CaseAndWhitespaceTolerant...
	// The values below are genuinely unrecognisable tokens.
	for _, v := range []string{"flase", "yes please", "maybe", "TRUE!", "2", "enabled"} {
		t.Run(v, func(t *testing.T) {
			mode, err := resolveServeSecurityMode(envMap(map[string]string{
				envAwoEnv:            "development",
				envDevInsecureNoAuth: v,
			}))
			if err == nil {
				t.Fatalf("value %q must be refused, not guessed at", v)
			}
			if mode.InsecureNoAuth {
				t.Fatal("insecure mode must never be enabled on a parse error")
			}
		})
	}
}

// The production-posture matrix, stated as one table so the whole policy is
// readable in one place and a future edit that weakens it is obvious.
func TestResolveServeSecurityMode_PolicyMatrix(t *testing.T) {
	for _, tc := range []struct {
		name        string
		awoEnv      string
		insecure    string
		wantErr     bool
		wantInsecre bool
	}{
		{"unset everything", "", "", false, false},
		{"production implicit", "", "false", false, false},
		{"production explicit", "production", "false", false, false},
		{"production with insecure requested", "production", "true", true, false},
		{"implicit production with insecure requested", "", "true", true, false},
		{"development secure", "development", "false", false, false},
		{"development insecure", "development", "true", false, true},
		{"development bad value", "development", "sure", true, false},
		// Any environment that is not literally "development" must refuse the
		// flag. These two cover the cases a deployment is most likely to hit:
		// a named non-production environment that is still not a developer's
		// machine, and a correctly-named production environment that differs
		// only in case.
		{"staging with insecure requested", "staging", "true", true, false},
		{"uppercase production with insecure requested", "PRODUCTION", "true", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mode, err := resolveServeSecurityMode(envMap(map[string]string{
				envAwoEnv:            tc.awoEnv,
				envDevInsecureNoAuth: tc.insecure,
			}))
			if tc.wantErr && err == nil {
				t.Fatal("expected an error")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if mode.InsecureNoAuth != tc.wantInsecre {
				t.Fatalf("InsecureNoAuth = %v, want %v", mode.InsecureNoAuth, tc.wantInsecre)
			}
		})
	}
}
