package handler

import (
	"fmt"
	"sort"
	"strings"

	"github.com/gofiber/fiber/v2"

	"awo.so/awo/compiler"
	"awo.so/awo/filter"
	"awo.so/awo/runtime"
)

// This file owns the read-side query contract of the generated list route:
// which columns a client may filter and sort by, and what `?q=` searches.
//
// # Why validation lives here and not only in the repository
//
// Both layers check, deliberately:
//
//   - The repository (contrib/pgx, via sqlbuild.BuildWithAllowlist) is the
//     structural guarantee. It cannot be bypassed by any caller — action
//     handlers, batch paths, future drivers — and it is what makes "a filter
//     can only ever name a real column of this entity" true of the system
//     rather than of one handler.
//   - This handler owns the HTTP contract, and therefore the error. A bad
//     filter field is a bad request: it must come back as 400 naming the
//     offending field, not as the repository's generic 500. Before this
//     existed, `?filter[nosuchfield][eq]=x` reached PostgreSQL and returned
//     `{"code":"internal_error"}` while logging `column "nosuchfield" does
//     not exist` — an unhelpful answer to the client and a needless
//     schema-probing oracle in the log.

// frameworkColumns are the columns every system entity table carries in
// addition to its declared fields. They are legitimate read-side targets
// (sorting by created_at, filtering by id) even though none of them is a
// writable field. Mirrors sqlbuild.NewAllowlist's own set, which is the
// repository-side check this one pairs with.
var frameworkColumns = []string{"id", "tenant_id", "created_at", "updated_at", "deleted_at"}

// queryableFields returns the set of column names a client may filter or sort
// by for es: the entity's declared fields plus the framework columns.
//
// Synthetic response-only keys are deliberately absent. EntityService adds a
// "<field>_label" to every Link field on the way out; it is not a column, so
// `?filter[owner_label][eq]=…` is a client error and must say so rather than
// reach SQL.
func queryableFields(es *compiler.EntitySchema) map[string]bool {
	out := make(map[string]bool, len(es.Fields)+len(frameworkColumns))
	for _, col := range frameworkColumns {
		out[col] = true
	}
	for _, f := range es.Fields {
		out[f.Name] = true
	}
	for name := range es.FieldsByName {
		out[name] = true
	}
	// A dynamic link's "<field>_type" companion is a real column and a
	// reasonable filter ("everything attached to an invoice"), so it is
	// queryable even though it is not itself a declared field.
	for _, dl := range es.DynamicLookups {
		out[dl.TypeColumn] = true
	}
	return out
}

// validateQueryFields reports every filter or sort field in f/sortField that
// is not a real column of es, as one ValidationError naming all of them — so
// a client fixing a query sees every problem at once rather than one per
// round trip.
//
// Custom-field predicates (KindCustom*) address keys inside the jsonb
// custom_fields column rather than real columns, so they are exempt, exactly
// as sqlbuild.BuildWithAllowlist exempts them.
func validateQueryFields(f *filter.Filter, sortField string, es *compiler.EntitySchema) error {
	allowed := queryableFields(es)
	offenders := make(map[string]bool)
	collectDisallowedFields(f, allowed, offenders)

	ve := &runtime.ValidationError{}
	if sortField != "" && !allowed[sortField] {
		ve.AddField("orderBy", fmt.Sprintf("%q is not a field of %s", sortField, es.QualifiedName))
	}
	if len(offenders) > 0 {
		names := make([]string, 0, len(offenders))
		for name := range offenders {
			names = append(names, name)
		}
		sort.Strings(names) // deterministic message
		for _, name := range names {
			ve.AddField("filter["+name+"]",
				fmt.Sprintf("%q is not a field of %s", name, es.QualifiedName))
		}
	}
	if ve.IsEmpty() {
		return nil
	}
	return ve
}

// collectDisallowedFields walks the filter tree and records every leaf field
// name missing from allowed.
func collectDisallowedFields(f *filter.Filter, allowed, offenders map[string]bool) {
	if f == nil {
		return
	}
	switch f.Kind {
	case filter.KindAnd, filter.KindOr, filter.KindNot:
		for _, sub := range f.Sub {
			collectDisallowedFields(sub, allowed, offenders)
		}
		return
	case filter.KindCustomEq, filter.KindCustomGt, filter.KindCustomLt,
		filter.KindCustomIn, filter.KindCustomNull:
		// Addresses a key inside custom_fields, not a column.
		return
	}
	if f.Field != "" && !allowed[f.Field] {
		offenders[f.Field] = true
	}
}

// searchFilter builds the predicate for `?q=<term>`: a case-insensitive
// substring match against any one of the entity's compiled SearchFields.
//
// The field list comes from entity metadata (compiler.EntitySchema.SearchFields),
// never from the request, so a client cannot widen a search onto a column the
// entity did not open — in particular not onto a Sensitive field, which the
// compiler excludes precisely because a substring search over a withheld
// value reads that value one character at a time.
//
// Returns nil for an empty term, which makes `?q=` with no value a no-op
// rather than a match-nothing filter.
func searchFilter(es *compiler.EntitySchema, term string) *filter.Filter {
	term = strings.TrimSpace(term)
	if term == "" || len(es.SearchFields) == 0 {
		return nil
	}
	preds := make([]*filter.Filter, 0, len(es.SearchFields))
	for _, name := range es.SearchFields {
		preds = append(preds, filter.Contains(name, term))
	}
	if len(preds) == 1 {
		return preds[0]
	}
	return filter.Or(preds...)
}

// searchTerm reports whether the request carries the free-text search
// parameter at all, and its raw value. Presence and emptiness are
// distinguished so that `?q=` with no value is a no-op on an entity that
// supports search, while `?q=anything` on an entity that supports none is
// still rejected.
func searchTerm(c *fiber.Ctx) (string, bool) {
	if !c.Request().URI().QueryArgs().Has(compiler.SearchQueryParam) {
		return "", false
	}
	return c.Query(compiler.SearchQueryParam), true
}

// searchUnsupportedError is returned when a caller sends `?q=` to an entity
// that declares no searchable text field.
//
// Answering 400 rather than ignoring the parameter is the whole point: the
// silent-ignore behaviour is what made every generated Link picker look like
// it searched while actually returning the first unfiltered page, no matter
// what the user typed. A parameter the server cannot honour must fail loudly.
func searchUnsupportedError(es *compiler.EntitySchema) error {
	ve := &runtime.ValidationError{}
	ve.AddField(compiler.SearchQueryParam, fmt.Sprintf(
		"%s declares no searchable text field; use filter[<field>][contains] instead",
		es.QualifiedName))
	return ve
}
