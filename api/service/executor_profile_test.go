package service_test

import (
	"testing"

	"awo.so/awo/compiler"
	"awo.so/awo/def"
	"awo.so/awo/registry"
)

// The approved K1-1 contract limits initial profile-specific behaviour to
// Document and Master. An earlier draft of the executor refused update and
// delete on ProfileTransaction — a plausible reading of "posted, then
// reversed; never edited or deleted", but not an approved one.
//
// These tests pin the baseline: all seven profiles compile and resolve, and
// the five without approved behaviour acquire no restriction. They guard
// against the rule being reintroduced by inference rather than by decision.

func compileProfiled(t *testing.T, p def.Profile, fields []def.FieldDef) *compiler.EntitySchema {
	t.Helper()
	d := &def.SystemDefinition{
		Name: "probe", Module: "proftest", Label: "Probe", Profile: p, Fields: fields,
	}
	reg, err := registry.BuildFrom([]def.EntityDefinition{d})
	if err != nil {
		t.Fatalf("BuildFrom(%s): %v", p, err)
	}
	schema, err := compiler.Compile(reg)
	if err != nil {
		t.Fatalf("Compile(%s): %v", p, err)
	}
	es := schema.ByName["proftest_probe"]
	if es == nil {
		t.Fatalf("entity missing for profile %s", p)
	}
	return es
}

// TestAllProfilesCompileAndResolve: recognition is the baseline every profile
// gets. Nothing here asserts behaviour, because five of them have none.
func TestAllProfilesCompileAndResolve(t *testing.T) {
	stateful := []def.FieldDef{
		{Name: "status", Type: def.FieldTypeSelect, Role: def.RoleState,
			Options: []string{"a", "b"}},
	}
	plain := []def.FieldDef{{Name: "name", Type: def.FieldTypeData}}

	for _, p := range def.AllProfiles() {
		t.Run(string(p), func(t *testing.T) {
			// Document and Master require a state role; the others do not.
			fields := plain
			if len(def.RequiredRoles(p)) > 0 {
				fields = stateful
			}
			if got := compileProfiled(t, p, fields).Profile; got != p {
				t.Errorf("resolved profile = %q, want %q", got, p)
			}
		})
	}
}

// TestProfilesWithoutApprovedBehaviourCarryNoRequirements is the regression
// guard. A profile acquiring a required role — or any other obligation — is
// how unapproved behaviour creeps in: the entity stops compiling and the
// module author is told to satisfy a rule nobody agreed to.
func TestProfilesWithoutApprovedBehaviourCarryNoRequirements(t *testing.T) {
	for _, p := range []def.Profile{
		def.ProfileTransaction, def.ProfileConfiguration, def.ProfileReference,
		def.ProfileOperational, def.ProfileInternal,
	} {
		t.Run(string(p), func(t *testing.T) {
			if roles := def.RequiredRoles(p); len(roles) != 0 {
				t.Errorf("profile %q requires %v; only Document and Master carry "+
					"profile-specific behaviour in this stage", p, roles)
			}
			// A plain entity with no state field must compile under this
			// profile — proof the profile imposes nothing.
			compileProfiled(t, p, []def.FieldDef{{Name: "name", Type: def.FieldTypeData}})
		})
	}
}
