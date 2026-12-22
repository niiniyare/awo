package iam

import (
	"strings"
	"testing"

	"awo.so/awo/audit"
	"awo.so/awo/def"
)

// Audit is unconditional from ADR-027, so every IAM mutation now produces a
// platform_audit_log row where some previously produced none. That makes
// redaction load-bearing in places it was not before: a credential reaching
// the audit table is worse than the missing trail the switch used to cause,
// because platform_audit_log is append-only and widely readable (ADR-018).
//
// These tests pin the secrets that must never survive the sanitizer, through
// the real registered definitions and audit configs rather than a fixture, so
// a field renamed in definition.go without a matching Sensitive flag fails
// here.

// secretsByEntity lists, per entity, the field names that must be redacted.
// iam_session is included explicitly: it carries token_hash but — unlike
// iam_user and iam_api_token — declares no AdditionalSensitiveFields, so it
// rests entirely on the FieldDef.Sensitive flag. If that flag is ever
// dropped, nothing else is covering it.
var secretsByEntity = map[string][]string{
	"iam_user":      {"password_hash", "totp_secret"},
	"iam_api_token": {"token_hash", "token"},
	"iam_session":   {"token_hash"},
}

func TestAuditSanitizer_RedactsEveryIAMSecret(t *testing.T) {
	sanitizer := audit.NewSanitizer()

	for entity, secrets := range secretsByEntity {
		t.Run(entity, func(t *testing.T) {
			snapshot := map[string]any{"id": "11111111-1111-1111-1111-111111111111"}
			for _, f := range secrets {
				snapshot[f] = "$argon2id$v=19$m=65536,t=3,p=4$c2FsdA$aGFzaA"
			}

			// Mirror how runtime.Pipeline calls the sanitizer: the compiled
			// schema's Sensitive set is passed alongside the registry's own.
			got := sanitizer.StripWith(entity, declaredSensitiveFields(t, entity), snapshot)

			for _, f := range secrets {
				v, present := got[f]
				if !present {
					continue // dropped entirely is at least as safe as redacted
				}
				if s, _ := v.(string); !strings.Contains(s, "REDACTED") {
					t.Errorf("%s.%s survived the sanitizer as %q — a credential would be "+
						"written to platform_audit_log, which is append-only", entity, f, s)
				}
			}
			if got["id"] != snapshot["id"] {
				t.Errorf("%s.id was altered; only sensitive fields may be touched", entity)
			}
		})
	}
}

// TestIAMSecretFields_AreDeclaredSensitive checks the declaration rather than
// the behaviour, so the failure names the definition that regressed instead of
// a redaction symptom somewhere downstream.
func TestIAMSecretFields_AreDeclaredSensitive(t *testing.T) {
	for entity, secrets := range secretsByEntity {
		d := def.Lookup(entity)
		if d == nil {
			t.Fatalf("entity %q is not registered — init() ordering changed?", entity)
		}
		declared := map[string]bool{}
		for _, f := range d.EntityFields() {
			if f.Sensitive {
				declared[f.Name] = true
			}
		}
		for _, name := range secrets {
			if hasField(d, name) && !declared[name] {
				t.Errorf("%s.%s is not declared Sensitive: true — it would reach "+
					"platform_audit_log in clear", entity, name)
			}
		}
	}
}

func hasField(d def.EntityDefinition, name string) bool {
	for _, f := range d.EntityFields() {
		if f.Name == name {
			return true
		}
	}
	return false
}

func declaredSensitiveFields(t *testing.T, entity string) []string {
	t.Helper()
	d := def.Lookup(entity)
	if d == nil {
		t.Fatalf("entity %q is not registered", entity)
	}
	var out []string
	for _, f := range d.EntityFields() {
		if f.Sensitive {
			out = append(out, f.Name)
		}
	}
	return out
}
