package def_test

import (
	"testing"

	"awo.so/awo/def"
)

func TestAllProfiles_IsTheClosedSetOfSeven(t *testing.T) {
	got := def.AllProfiles()
	want := []def.Profile{
		def.ProfileDocument, def.ProfileTransaction, def.ProfileMaster,
		def.ProfileConfiguration, def.ProfileReference, def.ProfileOperational,
		def.ProfileInternal,
	}
	if len(got) != 7 {
		t.Fatalf("AllProfiles() has %d entries, want exactly 7 — the set is closed", len(got))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("AllProfiles()[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestProfile_IsValid(t *testing.T) {
	for _, p := range def.AllProfiles() {
		if !p.IsValid() {
			t.Errorf("%q must be valid", p)
		}
	}
	for _, p := range []def.Profile{"", "Document", "DOCUMENT", "invoice", "doc"} {
		if p.IsValid() {
			t.Errorf("%q must not be valid: the set is closed and matching is exact", p)
		}
	}
}

// TestProfile_EmptyIsUnprofiledNotInternal pins the distinction the design
// insists on. Treating the zero value as Internal would silently declare that
// every unclassified entity has no lifecycle and no API — a far stronger
// claim than "nobody has classified this yet".
func TestProfile_EmptyIsUnprofiledNotInternal(t *testing.T) {
	var zero def.Profile
	if zero == def.ProfileInternal {
		t.Fatal("the zero Profile must not equal ProfileInternal")
	}
	if zero.String() != "unprofiled" {
		t.Errorf("zero Profile prints %q, want \"unprofiled\" so reports never show an empty kind",
			zero.String())
	}
	if !zero.RequiresAudit() {
		t.Error("audit must remain mandatory for an unprofiled entity")
	}
}

func TestProfile_RequiresAudit_MatchesTheDesignTable(t *testing.T) {
	mandatory := []def.Profile{
		def.ProfileDocument, def.ProfileTransaction, def.ProfileMaster,
		def.ProfileConfiguration, def.ProfileReference,
	}
	for _, p := range mandatory {
		if !p.RequiresAudit() {
			t.Errorf("profile %q: audit is mandatory in the design table", p)
		}
	}
	for _, p := range []def.Profile{def.ProfileOperational, def.ProfileInternal} {
		if p.RequiresAudit() {
			t.Errorf("profile %q: audit is opt-in or absent in the design table", p)
		}
	}
}

// TestProfileOf_UsesTheOptionalInterface confirms an entity that does not
// implement ProfiledDefinition is unprofiled rather than a compile error —
// which is what keeps every existing definition and test double working.
func TestProfileOf_UsesTheOptionalInterface(t *testing.T) {
	profiled := &def.SystemDefinition{Name: "invoice", Module: "finance", Profile: def.ProfileDocument}
	if got := def.ProfileOf(profiled); got != def.ProfileDocument {
		t.Errorf("ProfileOf(declared) = %q, want %q", got, def.ProfileDocument)
	}

	unprofiled := &def.SystemDefinition{Name: "thing", Module: "test"}
	if got := def.ProfileOf(unprofiled); got != "" {
		t.Errorf("ProfileOf(undeclared) = %q, want the empty profile", got)
	}

	// A definition that does not implement ProfiledDefinition at all.
	custom := &def.CustomDefinition{Name: "tenant_thing", Module: "test"}
	if got := def.ProfileOf(custom); got != "" {
		t.Errorf("ProfileOf(non-implementer) = %q, want the empty profile", got)
	}
}

func TestAllFieldRoles_AreTheThreeDefinedSoFar(t *testing.T) {
	got := def.AllFieldRoles()
	want := []def.FieldRole{def.RoleState, def.RoleNumber, def.RoleAmount}
	if len(got) != len(want) {
		t.Fatalf("AllFieldRoles() has %d entries, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("AllFieldRoles()[%d] = %q, want %q", i, got[i], want[i])
		}
	}
	for _, r := range got {
		if !r.IsValid() {
			t.Errorf("%q must be valid", r)
		}
	}
	for _, r := range []def.FieldRole{"", "status", "total", "STATE"} {
		if r.IsValid() {
			t.Errorf("%q must not be valid", r)
		}
	}
}

func TestFieldRole_TypeCompatibility(t *testing.T) {
	cases := []struct {
		role  def.FieldRole
		typ   def.FieldType
		allow bool
		why   string
	}{
		{def.RoleState, def.FieldTypeSelect, true, "states must be enumerable at compile time"},
		{def.RoleState, def.FieldTypeData, false, "a free-text state cannot be validated against declared transitions"},
		{def.RoleState, def.FieldTypeInt, false, ""},
		{def.RoleNumber, def.FieldTypeNamingSeries, true, "the intended carrier"},
		{def.RoleNumber, def.FieldTypeData, true, "an externally supplied identifier"},
		{def.RoleNumber, def.FieldTypeInt, false, ""},
		{def.RoleAmount, def.FieldTypeCurrency, true, "numeric(20,4) is the only exact money type"},
		{def.RoleAmount, def.FieldTypeInt, true, "minor units stored directly"},
		{def.RoleAmount, def.FieldTypeFloat, false, "binary floating point is wrong at an approval threshold"},
	}
	for _, c := range cases {
		if got := c.role.AllowsFieldType(c.typ); got != c.allow {
			t.Errorf("role %q with type %q: allowed=%v, want %v (%s)", c.role, c.typ, got, c.allow, c.why)
		}
	}
}

// TestRequiredRoles_OnlyDocumentAndMaster pins that the other five profiles
// are recognised but get no speculative requirements.
func TestRequiredRoles_OnlyDocumentAndMaster(t *testing.T) {
	for _, p := range []def.Profile{def.ProfileDocument, def.ProfileMaster} {
		got := def.RequiredRoles(p)
		if len(got) != 1 || got[0] != def.RoleState {
			t.Errorf("RequiredRoles(%q) = %v, want [state]", p, got)
		}
	}
	for _, p := range []def.Profile{
		def.ProfileTransaction, def.ProfileConfiguration, def.ProfileReference,
		def.ProfileOperational, def.ProfileInternal, "",
	} {
		if got := def.RequiredRoles(p); len(got) != 0 {
			t.Errorf("RequiredRoles(%q) = %v, want none: only Document and Master carry "+
				"profile-specific behaviour in this slice", p, got)
		}
	}
}
