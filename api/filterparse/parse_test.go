package filterparse_test

import (
	"errors"
	"strings"
	"testing"

	"awo.so/awo/api/filterparse"
	"awo.so/awo/filter"
)

func TestParseQueryString_NoFilterParams(t *testing.T) {
	f, err := filterparse.ParseQueryString("page=1&limit=20")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if f != nil {
		t.Error("expected nil filter when no filter params")
	}
}

func TestParseQueryString_Empty(t *testing.T) {
	f, err := filterparse.ParseQueryString("")
	if err != nil {
		t.Fatal(err)
	}
	if f != nil {
		t.Error("expected nil for empty string")
	}
}

func TestParseQueryString_Eq(t *testing.T) {
	f, err := filterparse.ParseQueryString("filter[status][eq]=active")
	if err != nil {
		t.Fatal(err)
	}
	if f == nil {
		t.Fatal("expected non-nil filter")
	}
	if f.Kind != filter.KindEq {
		t.Errorf("expected KindEq, got %v", f.Kind)
	}
	if f.Field != "status" {
		t.Errorf("expected field 'status', got %q", f.Field)
	}
	if f.Value != "active" {
		t.Errorf("expected value 'active', got %v", f.Value)
	}
}

func TestParseQueryString_Neq(t *testing.T) {
	f, err := filterparse.ParseQueryString("filter[status][neq]=archived")
	if err != nil {
		t.Fatal(err)
	}
	if f.Kind != filter.KindNeq {
		t.Errorf("expected KindNeq, got %v", f.Kind)
	}
}

func TestParseQueryString_Gt(t *testing.T) {
	f, err := filterparse.ParseQueryString("filter[amount][gt]=100")
	if err != nil {
		t.Fatal(err)
	}
	if f.Kind != filter.KindGt {
		t.Errorf("expected KindGt, got %v", f.Kind)
	}
}

func TestParseQueryString_Gte(t *testing.T) {
	f, err := filterparse.ParseQueryString("filter[amount][gte]=100")
	if err != nil {
		t.Fatal(err)
	}
	if f.Kind != filter.KindGte {
		t.Errorf("expected KindGte, got %v", f.Kind)
	}
}

func TestParseQueryString_Lt(t *testing.T) {
	f, err := filterparse.ParseQueryString("filter[score][lt]=50")
	if err != nil {
		t.Fatal(err)
	}
	if f.Kind != filter.KindLt {
		t.Errorf("expected KindLt, got %v", f.Kind)
	}
}

func TestParseQueryString_Lte(t *testing.T) {
	f, err := filterparse.ParseQueryString("filter[score][lte]=50")
	if err != nil {
		t.Fatal(err)
	}
	if f.Kind != filter.KindLte {
		t.Errorf("expected KindLte, got %v", f.Kind)
	}
}

func TestParseQueryString_Contains(t *testing.T) {
	f, err := filterparse.ParseQueryString("filter[name][contains]=acme")
	if err != nil {
		t.Fatal(err)
	}
	if f.Kind != filter.KindContains {
		t.Errorf("expected KindContains, got %v", f.Kind)
	}
	if f.Value != "acme" {
		t.Errorf("value mismatch: %v", f.Value)
	}
}

func TestParseQueryString_StartsWith(t *testing.T) {
	f, err := filterparse.ParseQueryString("filter[name][starts_with]=INV-")
	if err != nil {
		t.Fatal(err)
	}
	if f.Kind != filter.KindStartsWith {
		t.Errorf("expected KindStartsWith, got %v", f.Kind)
	}
}

func TestParseQueryString_EndsWith(t *testing.T) {
	f, err := filterparse.ParseQueryString("filter[email][ends_with]=@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if f.Kind != filter.KindEndsWith {
		t.Errorf("expected KindEndsWith, got %v", f.Kind)
	}
}

func TestParseQueryString_IsNull(t *testing.T) {
	f, err := filterparse.ParseQueryString("filter[deleted_at][is_null]=1")
	if err != nil {
		t.Fatal(err)
	}
	if f.Kind != filter.KindIsNull {
		t.Errorf("expected KindIsNull, got %v", f.Kind)
	}
}

func TestParseQueryString_IsNotNull(t *testing.T) {
	f, err := filterparse.ParseQueryString("filter[submitted_at][is_not_null]=1")
	if err != nil {
		t.Fatal(err)
	}
	if f.Kind != filter.KindIsNotNull {
		t.Errorf("expected KindIsNotNull, got %v", f.Kind)
	}
}

func TestParseQueryString_In(t *testing.T) {
	f, err := filterparse.ParseQueryString("filter[status][in]=draft,submitted,paid")
	if err != nil {
		t.Fatal(err)
	}
	if f.Kind != filter.KindIn {
		t.Errorf("expected KindIn, got %v", f.Kind)
	}
	if len(f.In) != 3 {
		t.Errorf("expected 3 in-values, got %d", len(f.In))
	}
}

func TestParseQueryString_NotIn(t *testing.T) {
	f, err := filterparse.ParseQueryString("filter[status][not_in]=archived,deleted")
	if err != nil {
		t.Fatal(err)
	}
	if f.Kind != filter.KindNotIn {
		t.Errorf("expected KindNotIn, got %v", f.Kind)
	}
	if len(f.In) != 2 {
		t.Errorf("expected 2 not_in values, got %d", len(f.In))
	}
}

func TestParseQueryString_Between(t *testing.T) {
	f, err := filterparse.ParseQueryString("filter[created_at][between]=2026-01-01,2026-12-31")
	if err != nil {
		t.Fatal(err)
	}
	if f.Kind != filter.KindBetween {
		t.Errorf("expected KindBetween, got %v", f.Kind)
	}
	if f.Lo != "2026-01-01" {
		t.Errorf("Lo mismatch: %v", f.Lo)
	}
	if f.Hi != "2026-12-31" {
		t.Errorf("Hi mismatch: %v", f.Hi)
	}
}

func TestParseQueryString_MultipleFilters_CombinedWithAnd(t *testing.T) {
	f, err := filterparse.ParseQueryString("filter[status][eq]=active&filter[amount][gte]=100")
	if err != nil {
		t.Fatal(err)
	}
	if f == nil {
		t.Fatal("expected non-nil filter")
	}
	if f.Kind != filter.KindAnd {
		t.Errorf("expected KindAnd for multiple filters, got %v", f.Kind)
	}
	if len(f.Sub) != 2 {
		t.Errorf("expected 2 sub-filters, got %d", len(f.Sub))
	}
}

func TestParseQueryString_SingleFilter_NotWrappedInAnd(t *testing.T) {
	// Single filter should not be wrapped in an AND node.
	f, err := filterparse.ParseQueryString("filter[status][eq]=active")
	if err != nil {
		t.Fatal(err)
	}
	if f.Kind == filter.KindAnd {
		t.Error("single filter should not be wrapped in AND")
	}
}

func TestParseQueryString_InValues_Trimmed(t *testing.T) {
	f, err := filterparse.ParseQueryString("filter[status][in]=draft, submitted , paid")
	if err != nil {
		t.Fatal(err)
	}
	if len(f.In) != 3 {
		t.Errorf("expected 3 values, got %d", len(f.In))
	}
	if f.In[1] != "submitted" {
		t.Errorf("expected trimmed value 'submitted', got %q", f.In[1])
	}
}

// A malformed filter must be an error. Skipping it would return more rows than
// the caller asked for.
func TestParseQueryString_Invalid(t *testing.T) {
	tests := map[string]string{
		"unknown operator":       "filter[name][fuzzy]=smith",
		"one bad among good":     "filter[status][eq]=active&filter[name][fuzzy]=smith",
		"between one value":      "filter[amount][between]=100",
		"between three values":   "filter[amount][between]=1,2,3",
		"between empty bound":    "filter[amount][between]=1,",
		"in empty":               "filter[id][in]=",
		"not_in trailing comma":  "filter[id][not_in]=a,",
		"is_null false":          "filter[deleted_at][is_null]=false",
		"is_not_null zero":       "filter[deleted_at][is_not_null]=0",
		"missing operator":       "filter[status]=active",
		"unclosed operator":      "filter[status][eq=active",
		"empty field":            "filter[][eq]=x",
		"extra bracket group":    "filter[a][b][eq]=x",
		"SQL in field":           "filter[id%29%20OR%201=1--][eq]=x",
		"SQL in encoded field":   "filter%5Bid%29%20OR%201%5D%5Beq%5D=x",
		"bad percent-encoding":   "filter[name][eq]=%zz",
		"too many filters":       strings.Repeat("filter[a][eq]=1&", 51),
		"too many list elements": "filter[a][in]=1" + strings.Repeat(",1", 200),
	}
	for name, qs := range tests {
		t.Run(name, func(t *testing.T) {
			f, err := filterparse.ParseQueryString(qs)
			if !errors.Is(err, filterparse.ErrInvalidFilter) {
				t.Errorf("expected ErrInvalidFilter, got %v", err)
			}
			if f != nil {
				t.Errorf("expected nil filter alongside error, got %+v", f)
			}
		})
	}
}

func TestParseQueryString_Decoding(t *testing.T) {
	tests := map[string]struct{ qs, want string }{
		"encoded brackets":  {"filter%5Bname%5D%5Beq%5D=acme", "acme"},
		"plus and percent":  {"filter[name][eq]=Acme+Ltd%20K", "Acme Ltd K"},
		"encoded ampersand": {"filter[name][eq]=A%26B", "A&B"},
		"equals in value":   {"filter[name][eq]=a=b", "a=b"},
		"empty value":       {"filter[name][eq]=", ""},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			f, err := filterparse.ParseQueryString(tt.qs)
			if err != nil {
				t.Fatal(err)
			}
			if f == nil {
				t.Fatal("expected non-nil filter")
			}
			if f.Kind != filter.KindEq || f.Field != "name" || f.Value != tt.want {
				t.Errorf("got kind=%v field=%q value=%q, want value %q", f.Kind, f.Field, f.Value, tt.want)
			}
		})
	}
}

func TestParseQueryString_NullChecks_AcceptedValues(t *testing.T) {
	kinds := map[string]filter.Kind{
		"is_null":     filter.KindIsNull,
		"is_not_null": filter.KindIsNotNull,
	}
	for op, kind := range kinds {
		for _, suffix := range []string{"", "=", "=1", "=true"} {
			t.Run(op+suffix, func(t *testing.T) {
				f, err := filterparse.ParseQueryString("filter[deleted_at][" + op + "]" + suffix)
				if err != nil {
					t.Fatal(err)
				}
				if f == nil || f.Kind != kind || f.Field != "deleted_at" {
					t.Errorf("got %+v, want kind %v on deleted_at", f, kind)
				}
			})
		}
	}
}
