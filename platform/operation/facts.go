package operation

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// Key is a typed fact name. The type parameter is what makes a fact read
// explicit rather than a type assertion that panics on resume: [GetFact]
// decodes through it, so a producer/consumer type mismatch surfaces as an
// error naming the fact.
//
// A Key's string value MUST be `{step_id}.{name}` — the executor refuses any
// fact written outside the producing step's own namespace.
type Key[T any] string

// Money is the pipeline's money representation. Minor units plus a currency,
// never binary floating point: a float64 cannot hold 0.1 and an invoice total
// that is wrong in the eighth decimal is still wrong.
type Money struct {
	Minor    int64  `json:"minor"`
	Currency string `json:"currency"`
}

// Output is the mutable fact map a single step builds and returns. It belongs
// to that step alone — the executor validates, copies and discards it. Shared,
// accumulated facts are the immutable [Facts] type instead.
type Output map[string]json.RawMessage

// NewOutput returns an empty Output ready for [PutFact].
func NewOutput() Output { return make(Output, 4) }

// PutFact encodes v under k. It is a free function rather than a method
// because Go does not allow type parameters on methods.
func PutFact[T any](o Output, k Key[T], v T) error {
	if o == nil {
		return fmt.Errorf("operation: PutFact %s: nil output map", string(k))
	}
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("operation: PutFact %s: %w", string(k), err)
	}
	o[string(k)] = b
	return nil
}

// Facts is an immutable, namespaced view of everything produced so far.
//
// It is a value type wrapping an unexported map, so a step that receives one
// cannot write to it even by accident: there is no exported map to range over
// and assign into, and [Facts.With] returns a new value rather than mutating
// the receiver. That is a structural guarantee, not a convention — concurrent
// writes to a shared fact map are a defect even when the keys differ.
type Facts struct {
	m map[string]json.RawMessage
}

// NewFacts returns a Facts holding a defensive copy of m. A nil or empty map
// yields an empty Facts, which is usable (its zero value is too).
func NewFacts(m map[string]json.RawMessage) Facts {
	if len(m) == 0 {
		return Facts{}
	}
	return Facts{m: maps.Clone(m)}
}

// Len returns the number of facts present.
func (f Facts) Len() int { return len(f.m) }

// Names returns every fact name, sorted. Sorted rather than map order so that
// anything derived from it — a digest, a journal entry, a test assertion — is
// reproducible.
func (f Facts) Names() []string {
	names := make([]string, 0, len(f.m))
	for n := range f.m {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

// Has reports whether a fact of this name is present.
func (f Facts) Has(name string) bool {
	_, ok := f.m[name]
	return ok
}

// Raw returns the encoded fact. The returned bytes must not be modified;
// prefer [GetFact], which decodes through a typed key.
func (f Facts) Raw(name string) (json.RawMessage, bool) {
	b, ok := f.m[name]
	return b, ok
}

// With returns a new Facts containing the receiver's facts plus out's. The
// receiver is unchanged. Names already present are overwritten, which the
// executor prevents from happening across steps by namespacing.
func (f Facts) With(out Output) Facts {
	if len(out) == 0 {
		return f
	}
	merged := make(map[string]json.RawMessage, len(f.m)+len(out))
	maps.Copy(merged, f.m)
	maps.Copy(merged, out)
	return Facts{m: merged}
}

// Snapshot returns a copy of the underlying map, for persistence and digests.
func (f Facts) Snapshot() map[string]json.RawMessage {
	if len(f.m) == 0 {
		return map[string]json.RawMessage{}
	}
	return maps.Clone(f.m)
}

// MarshalJSON encodes the facts as a plain JSON object.
func (f Facts) MarshalJSON() ([]byte, error) {
	if len(f.m) == 0 {
		return []byte(`{}`), nil
	}
	return json.Marshal(f.m)
}

// GetFact decodes the fact named by k.
//
// A missing fact is an error, never a zero value: a step that silently treats
// an absent upstream fact as "empty" is a control that silently stopped
// controlling. A type mismatch is likewise an error naming the fact.
func GetFact[T any](f Facts, k Key[T]) (T, error) {
	var v T
	b, ok := f.m[string(k)]
	if !ok {
		return v, fmt.Errorf("operation: fact %q is not present", string(k))
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return v, fmt.Errorf("operation: fact %q: decode: %w", string(k), err)
	}
	return v, nil
}

// -------------------------------------------------------------------------
// Declaration and validation
// -------------------------------------------------------------------------

// FactKind is the JSON shape a declared fact must have. Declaring it lets the
// executor reject a mis-encoded fact at the boundary where it was produced,
// naming the step, instead of at some later consumer's decode.
type FactKind string

const (
	KindObject FactKind = "object"
	KindArray  FactKind = "array"
	KindString FactKind = "string"
	KindNumber FactKind = "number"
	KindBool   FactKind = "bool"
)

// FactSpec declares one fact a step may produce.
type FactSpec struct {
	// Name is the fact's full name, including the producing step's namespace:
	// `{step_id}.{name}`.
	Name string

	// Kind is the required JSON shape.
	Kind FactKind
}

// kindOf reports the JSON kind of an encoded value.
func kindOf(b json.RawMessage) (FactKind, error) {
	trimmed := strings.TrimLeft(string(b), " \t\r\n")
	if trimmed == "" {
		return "", fmt.Errorf("empty value")
	}
	switch c := trimmed[0]; {
	case c == '{':
		return KindObject, nil
	case c == '[':
		return KindArray, nil
	case c == '"':
		return KindString, nil
	case c == 't' || c == 'f':
		return KindBool, nil
	case c == '-' || (c >= '0' && c <= '9'):
		return KindNumber, nil
	case c == 'n':
		return "", fmt.Errorf("null is not a fact value")
	default:
		return "", fmt.Errorf("not valid JSON")
	}
}

// factNamespace returns the namespace prefix a step's facts must carry.
func factNamespace(stepID string) string { return stepID + "." }

// validateFactName checks that name lies inside stepID's namespace and that
// the trailing segment is a single well-formed identifier.
func validateFactName(stepID, name string) error {
	prefix := factNamespace(stepID)
	if !strings.HasPrefix(name, prefix) {
		return fmt.Errorf(
			"operation: step %q wrote fact %q outside its own namespace %q",
			stepID, name, prefix,
		)
	}
	leaf := name[len(prefix):]
	if !segmentPattern.MatchString(leaf) {
		return fmt.Errorf(
			"operation: step %q wrote fact %q: name %q after the namespace must match %s",
			stepID, name, leaf, segmentPattern.String(),
		)
	}
	return nil
}

// validateOutput checks a step's returned facts against its namespace and,
// when the step declares any, against its declarations.
//
// Declaring Produces turns two further classes of mistake into explicit
// errors: a fact nobody declared (typically a typo that would make every
// consumer's GetFact fail far from the cause), and a fact whose encoding does
// not match the declared shape.
func validateOutput(sp Spec, out Output) error {
	declared := make(map[string]FactKind, len(sp.Produces))
	for _, d := range sp.Produces {
		declared[d.Name] = d.Kind
	}

	for name, raw := range out {
		if err := validateFactName(sp.ID, name); err != nil {
			return err
		}
		if !json.Valid(raw) {
			return fmt.Errorf("operation: step %q wrote fact %q: not valid JSON", sp.ID, name)
		}
		if len(declared) == 0 {
			continue
		}
		want, ok := declared[name]
		if !ok {
			return fmt.Errorf(
				"operation: step %q wrote undeclared fact %q (declared: %s)",
				sp.ID, name, strings.Join(declaredNames(sp), ", "),
			)
		}
		got, err := kindOf(raw)
		if err != nil {
			return fmt.Errorf("operation: step %q wrote fact %q: %v", sp.ID, name, err)
		}
		if got != want {
			return fmt.Errorf(
				"operation: step %q wrote fact %q as %s, declared %s",
				sp.ID, name, got, want,
			)
		}
	}
	return nil
}

func declaredNames(sp Spec) []string {
	names := make([]string, 0, len(sp.Produces))
	for _, d := range sp.Produces {
		names = append(names, d.Name)
	}
	slices.Sort(names)
	return names
}
