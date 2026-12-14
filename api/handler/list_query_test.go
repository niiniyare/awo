package handler

import (
	"testing"

	"awo.so/awo/compiler"
	"awo.so/awo/def"
	"awo.so/awo/filter"
	"awo.so/awo/runtime"
)

// schemaFor builds a minimal EntitySchema for the read-side query contract.
// Only the fields queryableFields and searchFilter read are populated.
func schemaFor(fields []def.FieldDef, searchFields []string) *compiler.EntitySchema {
	byName := make(map[string]def.FieldDef, len(fields))
	for _, f := range fields {
		byName[f.Name] = f
	}
	return &compiler.EntitySchema{
		QualifiedName: "business_thing",
		Fields:        fields,
		FieldsByName:  byName,
		SearchFields:  searchFields,
	}
}

func TestQueryableFields_IncludesDeclaredAndFrameworkColumns(t *testing.T) {
	es := schemaFor([]def.FieldDef{
		{Name: "title", Type: def.FieldTypeData},
		{Name: "owner", Type: def.FieldTypeLink, LinkTarget: "iam_user"},
	}, nil)

	allowed := queryableFields(es)
	for _, name := range []string{"title", "owner", "id", "tenant_id", "created_at", "updated_at"} {
		if !allowed[name] {
			t.Errorf("%q must be filterable/sortable", name)
		}
	}
	// A synthetic response-only key is not a column and must not be allowed:
	// EntityService adds "<link>_label" on the way out, and a filter naming it
	// would otherwise reach SQL as a nonexistent column.
	if allowed["owner_label"] {
		t.Error(`"owner_label" is a response-only key, not a column — it must not be filterable`)
	}
	if allowed["nosuchfield"] {
		t.Error("an undeclared field must not be filterable")
	}
}

func TestValidateQueryFields(t *testing.T) {
	es := schemaFor([]def.FieldDef{{Name: "title", Type: def.FieldTypeData}}, nil)

	t.Run("accepts declared and framework columns", func(t *testing.T) {
		f := filter.And(filter.Eq("title", "x"), filter.Gte("created_at", "2026-01-01"))
		if err := validateQueryFields(f, "updated_at", es); err != nil {
			t.Fatalf("expected no error, got %v", err)
		}
	})

	t.Run("rejects an unknown filter field, naming it", func(t *testing.T) {
		err := validateQueryFields(filter.Eq("nosuchfield", "x"), "", es)
		ve, ok := err.(*runtime.ValidationError)
		if !ok {
			t.Fatalf("expected *runtime.ValidationError (→ HTTP 400 naming the field), got %T: %v", err, err)
		}
		if _, named := ve.Fields["filter[nosuchfield]"]; !named {
			t.Errorf("the error must name the offending field, got %v", ve.Fields)
		}
	})

	t.Run("rejects an unknown sort field", func(t *testing.T) {
		err := validateQueryFields(nil, "nosuchfield", es)
		ve, ok := err.(*runtime.ValidationError)
		if !ok {
			t.Fatalf("expected *runtime.ValidationError, got %T", err)
		}
		if _, named := ve.Fields["orderBy"]; !named {
			t.Errorf("expected an orderBy error, got %v", ve.Fields)
		}
	})

	t.Run("walks nested combinators", func(t *testing.T) {
		// An unknown field hidden inside an OR under an AND must still be
		// caught — a tree walk that only checked the root would let it
		// through to PostgreSQL.
		f := filter.And(
			filter.Eq("title", "x"),
			filter.Or(filter.Eq("title", "y"), filter.Eq("sneaky", "z")),
		)
		err := validateQueryFields(f, "", es)
		ve, ok := err.(*runtime.ValidationError)
		if !ok {
			t.Fatalf("expected *runtime.ValidationError, got %T", err)
		}
		if _, named := ve.Fields["filter[sneaky]"]; !named {
			t.Errorf("a nested unknown field must be reported, got %v", ve.Fields)
		}
	})

	t.Run("reports every offender at once", func(t *testing.T) {
		f := filter.And(filter.Eq("aaa", "1"), filter.Eq("bbb", "2"))
		err := validateQueryFields(f, "ccc", es)
		ve := err.(*runtime.ValidationError)
		if len(ve.Fields) != 3 {
			t.Errorf("expected all three offenders in one response, got %v", ve.Fields)
		}
	})

	t.Run("exempts custom-field predicates", func(t *testing.T) {
		// KindCustom* addresses a key inside the jsonb custom_fields column,
		// not a real column, exactly as sqlbuild.BuildWithAllowlist exempts it.
		f := &filter.Filter{Kind: filter.KindCustomEq, Field: "anything_at_all", Value: "x"}
		if err := validateQueryFields(f, "", es); err != nil {
			t.Fatalf("a custom-field predicate must not be rejected, got %v", err)
		}
	})
}

func TestSearchFilter(t *testing.T) {
	es := schemaFor([]def.FieldDef{
		{Name: "title", Type: def.FieldTypeData, Searchable: true},
		{Name: "code", Type: def.FieldTypeData},
		{Name: "secret", Type: def.FieldTypeData, Sensitive: true},
	}, []string{"title", "code"})

	t.Run("ORs a contains predicate over every search field", func(t *testing.T) {
		f := searchFilter(es, "acme")
		if f == nil {
			t.Fatal("expected a filter")
		}
		if f.Kind != filter.KindOr {
			t.Fatalf("expected an OR across search fields, got %q", f.Kind)
		}
		if len(f.Sub) != 2 {
			t.Fatalf("expected one predicate per search field, got %d", len(f.Sub))
		}
		// Declaration order, so the generated SQL is deterministic.
		if f.Sub[0].Field != "title" || f.Sub[1].Field != "code" {
			t.Errorf("search fields must keep declaration order, got %q then %q",
				f.Sub[0].Field, f.Sub[1].Field)
		}
		for _, sub := range f.Sub {
			if sub.Kind != filter.KindContains {
				t.Errorf("free-text search must be a substring match, got %q", sub.Kind)
			}
			if sub.Value != "acme" {
				t.Errorf("expected the search term as the value, got %v", sub.Value)
			}
		}
	})

	t.Run("never searches a field outside SearchFields", func(t *testing.T) {
		f := searchFilter(es, "x")
		for _, sub := range f.Sub {
			if sub.Field == "secret" {
				t.Fatal("a Sensitive field must never be searchable: a substring " +
					"search over a withheld value reads it one character at a time")
			}
		}
	})

	t.Run("a single search field needs no OR wrapper", func(t *testing.T) {
		one := schemaFor([]def.FieldDef{{Name: "title", Type: def.FieldTypeData}}, []string{"title"})
		f := searchFilter(one, "x")
		if f == nil || f.Kind != filter.KindContains || f.Field != "title" {
			t.Fatalf("expected a bare contains predicate, got %+v", f)
		}
	})

	t.Run("an empty or whitespace term is a no-op", func(t *testing.T) {
		for _, term := range []string{"", "   ", "\t"} {
			if f := searchFilter(es, term); f != nil {
				t.Errorf("term %q must not produce a filter (it would match nothing), got %+v", term, f)
			}
		}
	})

	t.Run("an entity with no search fields produces nothing", func(t *testing.T) {
		none := schemaFor([]def.FieldDef{{Name: "code", Type: def.FieldTypeData}}, nil)
		if f := searchFilter(none, "x"); f != nil {
			t.Errorf("expected no filter, got %+v", f)
		}
	})
}

func TestSearchUnsupportedError_NamesTheParameter(t *testing.T) {
	es := schemaFor([]def.FieldDef{{Name: "code", Type: def.FieldTypeData}}, nil)
	err := searchUnsupportedError(es)
	ve, ok := err.(*runtime.ValidationError)
	if !ok {
		t.Fatalf("expected *runtime.ValidationError, got %T", err)
	}
	if _, named := ve.Fields[compiler.SearchQueryParam]; !named {
		t.Errorf("the error must name the %q parameter, got %v", compiler.SearchQueryParam, ve.Fields)
	}
}
