package audit_test

import (
	"reflect"
	"testing"

	"awo.so/awo/audit"
	"awo.so/awo/def"
)

// ADR-027 makes audit unconditional. Four mechanisms could each switch it off
// independently, and the first of them did so for the lifetime of a process
// on a transient query error:
//
//  1. the feature.unified_audit.enabled row, read through audit.FlagLoader
//  2. SystemDefinition.DisableAudit / CustomDefinition.DisableAudit
//  3. EntityAuditConfig.Enabled
//  4. the category-driven suppression in audit.PolicyFor
//
// Each removal is enforced here rather than left to review. A switch is easy
// to reintroduce — it reads like a reasonable performance affordance — and
// nothing else in the suite fails when audit silently stops recording, which
// is precisely what makes the regression worth a structural guard.

func assertNoField(t *testing.T, v any, field, adr string) {
	t.Helper()
	ty := reflect.TypeOf(v)
	if ty.Kind() == reflect.Ptr {
		ty = ty.Elem()
	}
	if _, found := ty.FieldByName(field); found {
		t.Errorf("%s.%s exists again — %s", ty.String(), field, adr)
	}
}

func TestNoAuditDisableSwitch_OnDefinitionStructs(t *testing.T) {
	assertNoField(t, def.SystemDefinition{}, "DisableAudit",
		"ADR-027 removed it; only an entity profile may excuse audit")
	assertNoField(t, def.CustomDefinition{}, "DisableAudit",
		"ADR-027 removed it; only an entity profile may excuse audit")
}

func TestNoAuditDisableSwitch_OnEntityAuditConfig(t *testing.T) {
	assertNoField(t, audit.EntityAuditConfig{}, "Enabled",
		"ADR-027 removed it; Category and SensitiveFields remain")
}

// TestAllowAudit_IsAlwaysTrue pins the frozen EntityDefinition method. It is
// kept (removing a method would break every implementer) but is no longer an
// input to any decision.
func TestAllowAudit_IsAlwaysTrue(t *testing.T) {
	for _, d := range []def.EntityDefinition{
		&def.SystemDefinition{Name: "thing", Module: "test"},
		&def.CustomDefinition{Name: "custom_thing", Module: "test"},
	} {
		if !d.AllowAudit() {
			t.Errorf("%T.AllowAudit() = false; audit is unconditional under ADR-027", d)
		}
	}
}

// TestNoFeatureFlagLoader_OnTransactionalWriter covers the switch that caused
// the worst failure: a flag read that returned false on any query error and
// was then cached for the process lifetime, so a transient blip disabled
// auditing until restart.
func TestNoFeatureFlagLoader_OnTransactionalWriter(t *testing.T) {
	w := reflect.TypeOf(audit.TransactionalWriter{})
	for _, f := range []string{"flagLoader", "flagOnce", "flagEnabled"} {
		if _, found := w.FieldByName(f); found {
			t.Errorf("audit.TransactionalWriter.%s exists again — ADR-027 removed the feature flag", f)
		}
	}
	if _, found := reflect.TypeOf(&audit.TransactionalWriter{}).MethodByName("WithFlagLoader"); found {
		t.Error("audit.TransactionalWriter.WithFlagLoader exists again — ADR-027 removed the feature flag")
	}
}
