package runtime

import (
	"testing"

	"awo.so/awo/compiler"
	"awo.so/awo/def"
)

// Server-side enforcement of the constraints entity metadata already declares.
//
// These were previously enforced only by the generated DDL, which answered a
// bad request with the wrong shape of error: an over-length value surfaced as
// SQLSTATE 22001 → HTTP 500 "internal_error", and an out-of-range Select
// option as a CHECK violation → HTTP 400 naming a constraint
// ("business_expense_category_check") rather than a field. The database stays
// as the backstop; these tests pin the primary gate.

func constraintSchema() *compiler.EntitySchema {
	min, max := 0.0, 1000.0
	fields := []def.FieldDef{
		{Name: "title", Type: def.FieldTypeData, MaxLen: 10},
		{Name: "notes", Type: def.FieldTypeLongText, MaxLen: 20},
		{Name: "category", Type: def.FieldTypeSelect, Options: []string{"a", "b"}},
		{Name: "tags", Type: def.FieldTypeMultiSelect, Options: []string{"x", "y"}},
		{Name: "amount", Type: def.FieldTypeCurrency, Min: &min, Max: &max},
		{Name: "count", Type: def.FieldTypeInt, Min: &min},
		{Name: "freeform", Type: def.FieldTypeSelect}, // no Options declared
		{Name: "owner", Type: def.FieldTypeLink, MaxLen: 5, LinkTarget: "x"},
	}
	byName := make(map[string]def.FieldDef, len(fields))
	for _, f := range fields {
		byName[f.Name] = f
	}
	return &compiler.EntitySchema{
		QualifiedName: "business_thing",
		Fields:        fields,
		FieldsByName:  byName,
	}
}

// check runs the declared-constraint validator over one data map and returns
// the field errors it produced.
func check(data map[string]any) map[string]string {
	ve := &ValidationError{}
	validateDeclaredConstraints(&def.EntityRecord{Data: data}, constraintSchema(), ve)
	return ve.Fields
}

func TestDeclaredConstraints_MaxLen(t *testing.T) {
	t.Run("within the limit passes", func(t *testing.T) {
		if got := check(map[string]any{"title": "0123456789"}); len(got) != 0 {
			t.Errorf("exactly MaxLen characters must be accepted, got %v", got)
		}
	})
	t.Run("over the limit is rejected, naming the field", func(t *testing.T) {
		got := check(map[string]any{"title": "01234567890"})
		if _, named := got["title"]; !named {
			t.Fatalf("expected a title error, got %v", got)
		}
	})
	t.Run("counts characters, not bytes", func(t *testing.T) {
		// Ten multi-byte runes are ten characters. Counting bytes would
		// reject a value PostgreSQL's own VARCHAR(10) accepts, so the
		// application would refuse writes the database would allow.
		if got := check(map[string]any{"title": "ααααααααα"}); len(got) != 0 {
			t.Errorf("nine multi-byte runes are within VARCHAR(10), got %v", got)
		}
	})
	t.Run("applies to long text too", func(t *testing.T) {
		if got := check(map[string]any{"notes": string(make([]byte, 21))}); len(got) == 0 {
			t.Error("a bounded long-text field must enforce its MaxLen")
		}
	})
	t.Run("does not apply to a non-text field type", func(t *testing.T) {
		// MaxLen on a Link field is meaningless — the column is a uuid, and a
		// uuid string is 36 characters. Applying the bound would reject every
		// value such a field can hold.
		if got := check(map[string]any{"owner": "0f0e8ad4-1234-4000-8000-000000000000"}); len(got) != 0 {
			t.Errorf("MaxLen must not be applied to a uuid column, got %v", got)
		}
	})
}

func TestDeclaredConstraints_SelectOptions(t *testing.T) {
	t.Run("a declared option passes", func(t *testing.T) {
		if got := check(map[string]any{"category": "a"}); len(got) != 0 {
			t.Errorf("expected no error, got %v", got)
		}
	})
	t.Run("an undeclared option is rejected, naming the field and the options", func(t *testing.T) {
		got := check(map[string]any{"category": "not-an-option"})
		msg, named := got["category"]
		if !named {
			t.Fatalf("expected a category error, got %v", got)
		}
		if msg == "" || !contains(msg, "a, b") {
			t.Errorf("the message should list the valid options so the client can fix it, got %q", msg)
		}
	})
	t.Run("a Select with no declared Options is unconstrained", func(t *testing.T) {
		if got := check(map[string]any{"freeform": "anything"}); len(got) != 0 {
			t.Errorf("expected no error, got %v", got)
		}
	})
	t.Run("multi-select validates every element", func(t *testing.T) {
		if got := check(map[string]any{"tags": []any{"x", "y"}}); len(got) != 0 {
			t.Errorf("declared options must pass, got %v", got)
		}
		if got := check(map[string]any{"tags": []any{"x", "nope"}}); len(got) == 0 {
			t.Error("one bad element must fail the field")
		}
		// []string, from a Go caller rather than JSON, behaves the same.
		if got := check(map[string]any{"tags": []string{"nope"}}); len(got) == 0 {
			t.Error("a []string multi-select must be validated too")
		}
	})
}

func TestDeclaredConstraints_NumericBounds(t *testing.T) {
	cases := []struct {
		name    string
		data    map[string]any
		wantErr string // "" = expect no error
	}{
		{"within bounds", map[string]any{"amount": 500.0}, ""},
		{"at the minimum", map[string]any{"amount": 0.0}, ""},
		{"at the maximum", map[string]any{"amount": 1000.0}, ""},
		{"below the minimum", map[string]any{"amount": -0.01}, "amount"},
		{"above the maximum", map[string]any{"amount": 1000.01}, "amount"},
		// encoding/json decodes every number as float64; a Go caller may pass
		// a native int. Both must be compared, not silently skipped.
		{"int below the minimum", map[string]any{"count": -1}, "count"},
		{"int64 below the minimum", map[string]any{"count": int64(-1)}, "count"},
		{"int within bounds", map[string]any{"count": 7}, ""},
		// A value of another shape is left to the database's type check
		// rather than coerced here.
		{"non-numeric is not judged", map[string]any{"amount": "abc"}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := check(tc.data)
			if tc.wantErr == "" {
				if len(got) != 0 {
					t.Errorf("expected no error, got %v", got)
				}
				return
			}
			if _, named := got[tc.wantErr]; !named {
				t.Errorf("expected an error on %q, got %v", tc.wantErr, got)
			}
		})
	}
}

func TestDeclaredConstraints_AbsentAndNilValuesAreNotJudged(t *testing.T) {
	// A PATCH that does not mention a field must not be judged on it, and a
	// null value is Required's business, not MaxLen's.
	if got := check(map[string]any{}); len(got) != 0 {
		t.Errorf("an empty patch must produce no constraint errors, got %v", got)
	}
	if got := check(map[string]any{"title": nil, "category": nil, "amount": nil}); len(got) != 0 {
		t.Errorf("explicit nulls must not produce constraint errors, got %v", got)
	}
}

func TestDeclaredConstraints_ReportsEveryOffendingFieldAtOnce(t *testing.T) {
	got := check(map[string]any{
		"title":    "way too long for ten",
		"category": "nope",
		"amount":   -1.0,
	})
	if len(got) != 3 {
		t.Errorf("a client fixing a request should see every problem at once, got %v", got)
	}
}

func contains(haystack, needle string) bool {
	return len(needle) == 0 || (len(haystack) >= len(needle) && indexOf(haystack, needle) >= 0)
}

func indexOf(haystack, needle string) int {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return i
		}
	}
	return -1
}
