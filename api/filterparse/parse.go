// Package filterparse translates HTTP query parameters into filter.Filter trees.
//
// Query parameter format (applied as AND across all params):
//
//	?filter[status][eq]=active
//	?filter[amount][gte]=100
//	?filter[name][contains]=acme
//	?filter[due_date][between]=2026-01-01,2026-12-31
//	?filter[id][in]=uuid1,uuid2,uuid3
//	?filter[deleted_at][is_null]
//
// Operators: eq, neq, gt, gte, lt, lte, between, in, not_in,
// is_null, is_not_null, contains, starts_with, ends_with
//
// Any parameter starting with "filter[" must be valid. Malformed filters are
// errors, never ignored: dropping one would silently widen the result set.
//
// Field names are checked for syntax only. Callers must still check that the
// field exists on the entity and that the user may filter on it.
//
// List values are comma-separated, so list items cannot contain commas.
// Complex OR/NOT trees belong in POST bodies with the explicit filter DSL.
package filterparse

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/gofiber/fiber/v2"

	"awo.so/awo/filter"
)

// ErrInvalidFilter is wrapped by every error this package returns.
// Handlers should map it to 400 Bad Request.
var ErrInvalidFilter = errors.New("invalid filter")

const (
	maxPredicates = 50
	maxListItems  = 200
)

var (
	keyRe   = regexp.MustCompile(`^filter\[([^\[\]]+)\]\[([^\[\]]+)\]$`)
	fieldRe = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
)

// FromQuery extracts filter parameters from a Fiber request context.
// Returns nil if no filter params are present.
func FromQuery(c *fiber.Ctx) (*filter.Filter, error) {
	return ParseQueryString(string(c.Context().URI().QueryString()))
}

// ParseQueryString parses a raw, still percent-encoded query string (without
// the leading "?") and returns the combined AND filter, or nil if there are no
// filter params. Predicates keep the order in which they appear.
func ParseQueryString(qs string) (*filter.Filter, error) {
	var predicates []*filter.Filter
	for _, part := range strings.Split(qs, "&") {
		rawKey, rawVal, _ := strings.Cut(part, "=")
		key, err := url.QueryUnescape(rawKey)
		if err != nil || !strings.HasPrefix(key, "filter[") {
			continue // not one of ours
		}
		m := keyRe.FindStringSubmatch(key)
		if m == nil {
			return nil, fmt.Errorf("%w: %q: expected filter[field][op]", ErrInvalidFilter, key)
		}
		field, op := m[1], m[2]
		if !fieldRe.MatchString(field) {
			return nil, fmt.Errorf("%w: bad field name %q", ErrInvalidFilter, field)
		}
		val, err := url.QueryUnescape(rawVal)
		if err != nil {
			return nil, fmt.Errorf("%w: %s: bad percent-encoding", ErrInvalidFilter, key)
		}
		if len(predicates) == maxPredicates {
			return nil, fmt.Errorf("%w: more than %d filters", ErrInvalidFilter, maxPredicates)
		}
		f, err := buildFilter(field, op, val)
		if err != nil {
			return nil, fmt.Errorf("%w: %s: %w", ErrInvalidFilter, key, err)
		}
		predicates = append(predicates, f)
	}
	if len(predicates) == 0 {
		return nil, nil
	}
	return filter.And(predicates...), nil
}

func buildFilter(field, op, value string) (*filter.Filter, error) {
	switch op {
	case "eq":
		return filter.Eq(field, value), nil
	case "neq":
		return filter.Neq(field, value), nil
	case "gt":
		return filter.Gt(field, value), nil
	case "gte":
		return filter.Gte(field, value), nil
	case "lt":
		return filter.Lt(field, value), nil
	case "lte":
		return filter.Lte(field, value), nil
	case "contains":
		return filter.Contains(field, value), nil
	case "starts_with":
		return filter.StartsWith(field, value), nil
	case "ends_with":
		return filter.EndsWith(field, value), nil
	case "is_null", "is_not_null":
		// "=false" is rejected rather than ignored, which would invert its meaning.
		if value != "" && value != "1" && value != "true" {
			return nil, fmt.Errorf("value must be empty, \"1\" or \"true\", got %q", value)
		}
		if op == "is_null" {
			return filter.IsNull(field), nil
		}
		return filter.IsNotNull(field), nil
	case "in", "not_in":
		vals, err := splitList(value)
		if err != nil {
			return nil, err
		}
		if op == "in" {
			return filter.In(field, vals...), nil
		}
		return filter.NotIn(field, vals...), nil
	case "between":
		vals, err := splitList(value)
		if err != nil {
			return nil, err
		}
		if len(vals) != 2 {
			return nil, fmt.Errorf("needs exactly 2 values, got %d", len(vals))
		}
		return filter.Between(field, vals[0], vals[1]), nil
	default:
		return nil, fmt.Errorf("unknown operator %q", op)
	}
}

func splitList(value string) ([]any, error) {
	parts := strings.Split(value, ",")
	if len(parts) > maxListItems {
		return nil, fmt.Errorf("more than %d values", maxListItems)
	}
	vals := make([]any, len(parts))
	for i, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			return nil, errors.New("empty value in list")
		}
		vals[i] = p
	}
	return vals, nil
}
