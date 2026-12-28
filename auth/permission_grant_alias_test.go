package auth_test

import (
	"reflect"
	"testing"

	"awo.so/awo/auth"
)

// CapabilityGrant was renamed to PermissionGrant because "capability" was
// given a distinct, much larger meaning by the kernel composition work — a
// module's bundle of controls, contributions, consumers and facets. One word
// for both would make every later discussion ambiguous.
//
// The rename must stay source-compatible: CapabilityGrant is a type ALIAS,
// not a second struct. If someone later turns it into a defined type, values
// stop being interchangeable and every external caller breaks at a distance,
// so the aliasing is asserted rather than assumed.

func TestCapabilityGrant_IsAnAliasNotASeparateType(t *testing.T) {
	if reflect.TypeOf(auth.CapabilityGrant{}) != reflect.TypeOf(auth.PermissionGrant{}) {
		t.Fatal("CapabilityGrant is no longer an alias of PermissionGrant: existing callers " +
			"would still compile but values would stop being interchangeable")
	}

	// Assignable in both directions without conversion — the property a
	// deprecated alias exists to provide.
	var viaOldName auth.CapabilityGrant = auth.PermissionGrant{
		Permission: "finance.invoice.submit", Entity: "finance_invoice", Action: "submit",
	}
	var viaNewName auth.PermissionGrant = viaOldName
	if viaNewName.Permission != "finance.invoice.submit" {
		t.Errorf("Permission = %q, want it preserved across the alias", viaNewName.Permission)
	}
}

// TestPermissionGrant_FieldsUnchanged pins the three fields the evaluator and
// the SDUI grant index both read positionally in spirit. A rename that also
// quietly reshaped the struct would pass the alias check above.
func TestPermissionGrant_FieldsUnchanged(t *testing.T) {
	ty := reflect.TypeOf(auth.PermissionGrant{})
	for _, name := range []string{"Permission", "Entity", "Action"} {
		f, ok := ty.FieldByName(name)
		if !ok {
			t.Errorf("PermissionGrant.%s is missing", name)
			continue
		}
		if f.Type.Kind() != reflect.String {
			t.Errorf("PermissionGrant.%s is %s, want string", name, f.Type.Kind())
		}
	}
}
