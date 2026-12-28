package compiler_test

import (
	"strings"
	"testing"

	"awo.so/awo/compiler"
	"awo.so/awo/def"
	"awo.so/awo/registry"
)

// compileDefs compiles the given definitions and returns the schema or the
// error, without the test needing to know the registry/compiler two-step.
func compileDefs(t *testing.T, defs ...def.EntityDefinition) (*compiler.CompiledSchema, error) {
	t.Helper()
	reg, err := registry.BuildFrom(defs)
	if err != nil {
		return nil, err
	}
	return compiler.Compile(reg)
}

func mustCompileDefs(t *testing.T, defs ...def.EntityDefinition) *compiler.CompiledSchema {
	t.Helper()
	schema, err := compileDefs(t, defs...)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	return schema
}

// documentDef is a minimal valid Document: a state field, plus a number and
// an amount to exercise the optional roles.
func documentDef() *def.SystemDefinition {
	return &def.SystemDefinition{
		Name:    "invoice",
		Module:  "profiletest",
		Label:   "Invoice",
		Profile: def.ProfileDocument,
		Fields: []def.FieldDef{
			{Name: "status", Type: def.FieldTypeSelect, Role: def.RoleState,
				Options: []string{"draft", "submitted", "cancelled"}},
			{Name: "number", Type: def.FieldTypeNamingSeries, Role: def.RoleNumber, Series: "INV-{SEQ:4}"},
			{Name: "total", Type: def.FieldTypeCurrency, Role: def.RoleAmount},
		},
	}
}

func masterDef() *def.SystemDefinition {
	return &def.SystemDefinition{
		Name:    "customer",
		Module:  "profiletest",
		Label:   "Customer",
		Profile: def.ProfileMaster,
		Fields: []def.FieldDef{
			{Name: "state", Type: def.FieldTypeSelect, Role: def.RoleState,
				Options: []string{"active", "archived"}},
			{Name: "name", Type: def.FieldTypeData},
		},
	}
}

func TestCompile_DocumentProfileAndRoles(t *testing.T) {
	schema := mustCompileDefs(t, documentDef())
	es := schema.ByName["profiletest_invoice"]
	if es == nil {
		t.Fatal("entity missing from compiled schema")
	}
	if es.Profile != def.ProfileDocument {
		t.Errorf("Profile = %q, want %q", es.Profile, def.ProfileDocument)
	}
	for role, wantField := range map[def.FieldRole]string{
		def.RoleState: "status", def.RoleNumber: "number", def.RoleAmount: "total",
	} {
		if got := es.FieldRoles[role]; got != wantField {
			t.Errorf("FieldRoles[%q] = %q, want %q", role, got, wantField)
		}
	}
}

func TestCompile_MasterProfileWithOnlyTheRequiredRole(t *testing.T) {
	schema := mustCompileDefs(t, masterDef())
	es := schema.ByName["profiletest_customer"]
	if es.Profile != def.ProfileMaster {
		t.Errorf("Profile = %q, want %q", es.Profile, def.ProfileMaster)
	}
	if got := es.FieldRoles[def.RoleState]; got != "state" {
		t.Errorf("FieldRoles[state] = %q, want \"state\"", got)
	}
	if _, has := es.FieldRoles[def.RoleNumber]; has {
		t.Error("number must stay optional and unset when not declared")
	}
}

// TestCompile_OtherProfilesAreRecognisedWithoutRequirements covers the five
// profiles that carry no behaviour yet: they must compile, and must not
// acquire a required-role check.
func TestCompile_OtherProfilesAreRecognisedWithoutRequirements(t *testing.T) {
	for _, p := range []def.Profile{
		def.ProfileTransaction, def.ProfileConfiguration, def.ProfileReference,
		def.ProfileOperational, def.ProfileInternal,
	} {
		t.Run(string(p), func(t *testing.T) {
			d := &def.SystemDefinition{
				Name: "thing", Module: "profiletest", Label: "Thing", Profile: p,
				Fields: []def.FieldDef{{Name: "name", Type: def.FieldTypeData}},
			}
			schema := mustCompileDefs(t, d)
			if got := schema.ByName["profiletest_thing"].Profile; got != p {
				t.Errorf("Profile = %q, want %q", got, p)
			}
		})
	}
}

// TestCompile_UnprofiledIsBackwardCompatible is the compatibility guarantee:
// an entity declaring nothing compiles, keeps an empty profile, and gains no
// restriction.
func TestCompile_UnprofiledIsBackwardCompatible(t *testing.T) {
	d := &def.SystemDefinition{
		Name: "legacy", Module: "profiletest", Label: "Legacy",
		Fields: []def.FieldDef{{Name: "name", Type: def.FieldTypeData}},
	}
	schema := mustCompileDefs(t, d)
	es := schema.ByName["profiletest_legacy"]
	if es.Profile != "" {
		t.Errorf("Profile = %q, want empty (unprofiled)", es.Profile)
	}
	if len(es.FieldRoles) != 0 {
		t.Errorf("FieldRoles = %v, want empty", es.FieldRoles)
	}
}

func TestCompile_UnprofiledAppearsInTheReport(t *testing.T) {
	schema := mustCompileDefs(t,
		documentDef(),
		&def.SystemDefinition{Name: "legacy", Module: "profiletest", Label: "Legacy",
			Fields: []def.FieldDef{{Name: "name", Type: def.FieldTypeData}}},
	)

	unprofiled := schema.UnprofiledEntities()
	if len(unprofiled) != 1 || unprofiled[0] != "profiletest_legacy" {
		t.Fatalf("UnprofiledEntities() = %v, want [profiletest_legacy]", unprofiled)
	}

	var sawInfo bool
	for _, diag := range schema.Diagnostics {
		if diag.EntityName == "profiletest_legacy" && strings.Contains(diag.Message, "unprofiled") {
			sawInfo = true
			if diag.Severity != compiler.SeverityInfo {
				t.Errorf("the unprofiled diagnostic is %s, want INFO: it reports a migration "+
					"state, not a defect", diag.Severity)
			}
		}
	}
	if !sawInfo {
		t.Error("no diagnostic reported the unprofiled entity")
	}

	reports := schema.ProfileReports()
	if len(reports) != 2 {
		t.Fatalf("ProfileReports() has %d entries, want 2", len(reports))
	}
	// Sorted by entity name: invoice before legacy.
	if reports[0].Entity != "profiletest_invoice" || reports[0].Unprofiled {
		t.Errorf("report[0] = %+v, want the profiled invoice", reports[0])
	}
	if reports[1].Entity != "profiletest_legacy" || !reports[1].Unprofiled {
		t.Errorf("report[1] = %+v, want the unprofiled legacy entity", reports[1])
	}
	if line := reports[0].String(); !strings.Contains(line, "profile=document") ||
		!strings.Contains(line, "state=status") {
		t.Errorf("report line %q must name the resolved profile and role assignments", line)
	}
}

func TestCompile_RejectsInvalidDeclarations(t *testing.T) {
	cases := []struct {
		name     string
		def      *def.SystemDefinition
		contains string
	}{
		{
			name: "unknown profile",
			def: &def.SystemDefinition{Name: "x", Module: "profiletest", Profile: "invoice",
				Fields: []def.FieldDef{{Name: "name", Type: def.FieldTypeData}}},
			contains: "unknown profile",
		},
		{
			name: "unknown field role",
			def: &def.SystemDefinition{Name: "x", Module: "profiletest",
				Fields: []def.FieldDef{{Name: "name", Type: def.FieldTypeData, Role: "total"}}},
			contains: "unknown field role",
		},
		{
			name: "role on an incompatible field type",
			def: &def.SystemDefinition{Name: "x", Module: "profiletest", Profile: def.ProfileDocument,
				Fields: []def.FieldDef{{Name: "status", Type: def.FieldTypeData, Role: def.RoleState}}},
			contains: "cannot be assigned to a",
		},
		{
			name: "duplicate role",
			def: &def.SystemDefinition{Name: "x", Module: "profiletest", Profile: def.ProfileDocument,
				Fields: []def.FieldDef{
					{Name: "status", Type: def.FieldTypeSelect, Role: def.RoleState, Options: []string{"a"}},
					{Name: "stage", Type: def.FieldTypeSelect, Role: def.RoleState, Options: []string{"a"}},
				}},
			contains: "already assigned to field",
		},
		{
			name: "Document missing the required state role",
			def: &def.SystemDefinition{Name: "x", Module: "profiletest", Profile: def.ProfileDocument,
				Fields: []def.FieldDef{{Name: "name", Type: def.FieldTypeData}}},
			contains: `requires a field with role "state"`,
		},
		{
			name: "Master missing the required state role",
			def: &def.SystemDefinition{Name: "x", Module: "profiletest", Profile: def.ProfileMaster,
				Fields: []def.FieldDef{{Name: "name", Type: def.FieldTypeData}}},
			contains: `requires a field with role "state"`,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := compileDefs(t, c.def)
			if err == nil {
				t.Fatal("compilation succeeded; the declaration is invalid and must be refused")
			}
			if !strings.Contains(err.Error(), c.contains) {
				t.Errorf("error %q does not explain the problem; want it to contain %q",
					err.Error(), c.contains)
			}
		})
	}
}

// TestCompile_UnprofiledStillValidatesRoleAssignments: a role naming an
// unknown role or an incompatible type is wrong whether or not a profile
// reads it, and must not wait for classification to surface.
func TestCompile_UnprofiledStillValidatesRoleAssignments(t *testing.T) {
	_, err := compileDefs(t, &def.SystemDefinition{
		Name: "x", Module: "profiletest",
		Fields: []def.FieldDef{{Name: "amount", Type: def.FieldTypeFloat, Role: def.RoleAmount}},
	})
	if err == nil {
		t.Fatal("an amount role on a float field must be refused even on an unprofiled entity")
	}
}
