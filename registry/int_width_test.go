package registry_test

// IntWidth validation. A width that silently does nothing is worse than one
// that is refused: an author who writes IntWidth on a currency field has a
// wrong mental model, and compile time is the only moment to correct it.

import (
	"strings"
	"testing"

	"awo.so/awo/def"
	"awo.so/awo/registry"
)

func intField(f def.FieldDef) *def.SystemDefinition {
	return &def.SystemDefinition{
		Name: "thing", Module: "business",
		Label: "Thing", LabelPlural: "Things",
		Fields: []def.FieldDef{f},
	}
}

func buildErr(t *testing.T, d *def.SystemDefinition) string {
	t.Helper()
	_, err := registry.BuildFrom([]def.EntityDefinition{d})
	if err == nil {
		return ""
	}
	return err.Error()
}

func TestIntWidth_SupportedWidthsAreAccepted(t *testing.T) {
	for _, w := range []int{0, 32, 64} {
		if e := buildErr(t, intField(def.FieldDef{
			Name: "n", Type: def.FieldTypeInt, IntWidth: w,
		})); e != "" {
			t.Errorf("IntWidth %d must be accepted, got %v", w, e)
		}
	}
}

func TestIntWidth_UnsupportedWidthsAreRejected(t *testing.T) {
	for _, w := range []int{8, 16, 128, -32, 1} {
		e := buildErr(t, intField(def.FieldDef{
			Name: "n", Type: def.FieldTypeInt, IntWidth: w,
		}))
		if e == "" {
			t.Errorf("IntWidth %d has no PostgreSQL mapping and must be refused", w)
			continue
		}
		if !strings.Contains(e, "IntWidth") {
			t.Errorf("the error must name the property, got %v", e)
		}
	}
}

// Setting a width on a type whose width is fixed means the author expected
// something that will not happen.
func TestIntWidth_OnANonIntegerFieldIsRejected(t *testing.T) {
	for _, ft := range []def.FieldType{
		def.FieldTypeCurrency, def.FieldTypeFloat, def.FieldTypeData, def.FieldTypeBool,
	} {
		d := intField(def.FieldDef{Name: "n", Type: ft, IntWidth: 32})
		if ft == def.FieldTypeData {
			d.Fields[0].MaxLen = 10
		}
		e := buildErr(t, d)
		if e == "" {
			t.Errorf("IntWidth on %s does nothing and must be refused", ft)
		}
	}
}

// A bound the chosen width cannot hold is a metadata contradiction: the
// generated CHECK would be unsatisfiable, because no value of an integer
// column can exceed 2147483647.
func TestIntWidth_BoundsOutsideThe32BitRangeAreRejected(t *testing.T) {
	over := 3000000000.0   // > int32 max
	under := -3000000000.0 // < int32 min

	t.Run("Max above int32", func(t *testing.T) {
		e := buildErr(t, intField(def.FieldDef{
			Name: "n", Type: def.FieldTypeInt, IntWidth: 32, Max: &over,
		}))
		if e == "" || !strings.Contains(e, "Max") {
			t.Errorf("a Max an integer column cannot hold must be refused, got %q", e)
		}
	})

	t.Run("Min below int32", func(t *testing.T) {
		e := buildErr(t, intField(def.FieldDef{
			Name: "n", Type: def.FieldTypeInt, IntWidth: 32, Min: &under,
		}))
		if e == "" || !strings.Contains(e, "Min") {
			t.Errorf("a Min an integer column cannot hold must be refused, got %q", e)
		}
	})

	t.Run("the same bounds are fine at 64 bits", func(t *testing.T) {
		if e := buildErr(t, intField(def.FieldDef{
			Name: "n", Type: def.FieldTypeInt, Max: &over, Min: &under,
		})); e != "" {
			t.Errorf("bigint holds these comfortably, got %v", e)
		}
	})
}

// Exactly at the boundary must be accepted: 2147483647 IS representable.
func TestIntWidth_BoundaryValuesAreAccepted(t *testing.T) {
	maxI32 := 2147483647.0
	minI32 := -2147483648.0
	if e := buildErr(t, intField(def.FieldDef{
		Name: "n", Type: def.FieldTypeInt, IntWidth: 32, Min: &minI32, Max: &maxI32,
	})); e != "" {
		t.Errorf("the exact int32 bounds are representable and must be accepted, got %v", e)
	}
}
