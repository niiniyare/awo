package compiler

import (
	"fmt"
	"sort"
	"strings"

	"awo.so/awo/def"
)

// resolveProfileAndRoles validates an entity's profile and field roles and
// fills the compiled representation's Profile and FieldRoles.
//
// It returns diagnostics rather than an error so that every problem across
// every entity is reported in one pass — a module author fixing three bad
// role assignments should see three messages, not discover them one build at
// a time. Error-severity diagnostics fail the compile at the call site.
//
// Unprofiled entities are reported at INFO and otherwise left completely
// alone: no required-role check, no new restriction. That is the point of the
// migration state — existing definitions keep compiling and behaving exactly
// as they did, while the remaining work stays visible.
func resolveProfileAndRoles(es *EntitySchema) Diagnostics {
	var ds Diagnostics
	entity := es.QualifiedName

	profile := es.Profile
	if profile != "" && !profile.IsValid() {
		ds = append(ds, Diagnostic{
			Severity:   SeverityError,
			EntityName: entity,
			Message: fmt.Sprintf("unknown profile %q: the set is closed — one of %s",
				string(profile), joinProfiles()),
		})
		// Clear it: a rejected profile must not be half-applied.
		es.Profile = ""
		return append(ds, validateFieldRoles(es, "")...)
	}
	ds = append(ds, validateFieldRoles(es, profile)...)
	// After roles: the transition check needs to know which field is state.
	ds = append(ds, validateLifecycleActions(es)...)

	if profile == "" {
		ds = append(ds, Diagnostic{
			Severity:   SeverityInfo,
			EntityName: entity,
			Message: "unprofiled: behaviour is unchanged and audit remains mandatory, but the " +
				"entity has no declared kind. Set SystemDefinition.Profile to classify it " +
				"(unprofiled is a migration state, not Internal)",
		})
		return ds
	}

	// Required roles. Only Document and Master declare any in this slice.
	for _, role := range def.RequiredRoles(profile) {
		if _, ok := es.FieldRoles[role]; !ok {
			ds = append(ds, Diagnostic{
				Severity:   SeverityError,
				EntityName: entity,
				Message: fmt.Sprintf("profile %q requires a field with role %q: the framework "+
					"enumerates this profile's lifecycle, so it must know which field holds the state",
					profile, role),
			})
		}
	}

	return ds
}

// validateFieldRoles checks every declared role on an entity's fields and
// populates es.FieldRoles. It runs for unprofiled entities too, because a
// role assignment that names an unknown role or an incompatible field type is
// wrong regardless of whether a profile reads it — and reporting it only once
// an entity is profiled would surface the error at the least convenient time.
func validateFieldRoles(es *EntitySchema, profile def.Profile) Diagnostics {
	var ds Diagnostics
	entity := es.QualifiedName
	roles := make(map[def.FieldRole]string)

	for _, f := range es.Fields {
		if f.Role == "" {
			continue
		}
		if !f.Role.IsValid() {
			ds = append(ds, Diagnostic{
				Severity:   SeverityError,
				EntityName: entity,
				FieldName:  f.Name,
				Message: fmt.Sprintf("unknown field role %q: one of %s",
					string(f.Role), joinRoles()),
			})
			continue
		}
		if !f.Role.AllowsFieldType(f.Type) {
			ds = append(ds, Diagnostic{
				Severity:   SeverityError,
				EntityName: entity,
				FieldName:  f.Name,
				Message: fmt.Sprintf("role %q cannot be assigned to a %q field: allowed types are %s",
					f.Role, f.Type, joinTypes(f.Role.AllowedFieldTypes())),
			})
			continue
		}
		if existing, dup := roles[f.Role]; dup {
			ds = append(ds, Diagnostic{
				Severity:   SeverityError,
				EntityName: entity,
				FieldName:  f.Name,
				Message: fmt.Sprintf("role %q is already assigned to field %q: a role identifies "+
					"exactly one field, or the executor cannot tell which to read",
					f.Role, existing),
			})
			continue
		}
		roles[f.Role] = f.Name
	}

	es.FieldRoles = roles
	return ds
}

// validateLifecycleActions checks every action's declared transition against
// the entity's own state field.
//
// A transition naming a state the entity can never hold is a bug that would
// otherwise surface as "this action never applies" at runtime, which reads
// as a permission or data problem rather than a typo. Checking it here means
// a bad declaration fails the build, with the valid options named.
func validateLifecycleActions(es *EntitySchema) Diagnostics {
	var ds Diagnostics
	entity := es.QualifiedName

	stateField, hasState := es.FieldRoles[def.RoleState]
	var allowed map[string]bool
	if hasState {
		if f, ok := es.FieldsByName[stateField]; ok {
			allowed = make(map[string]bool, len(f.Options))
			for _, o := range f.Options {
				allowed[o] = true
			}
		}
	}

	for _, a := range es.Actions {
		if !a.Kind.IsValid() {
			ds = append(ds, Diagnostic{
				Severity:   SeverityError,
				EntityName: entity,
				Message:    fmt.Sprintf("action %q: unknown kind %q", a.Name, string(a.Kind)),
			})
			continue
		}
		declaresMove := a.Kind == def.ActionKindTransition || a.To != "" || len(a.From) > 0
		if !declaresMove {
			continue
		}
		if !hasState {
			ds = append(ds, Diagnostic{
				Severity:   SeverityError,
				EntityName: entity,
				Message: fmt.Sprintf("action %q declares a lifecycle transition, but this entity "+
					"has no field with role %q — the executor would have nothing to move",
					a.Name, def.RoleState),
			})
			continue
		}
		if a.Kind == def.ActionKindTransition && a.To == "" {
			ds = append(ds, Diagnostic{
				Severity:   SeverityError,
				EntityName: entity,
				Message: fmt.Sprintf("action %q is a transition but declares no To state: a "+
					"transition that moves nowhere is a custom action", a.Name),
			})
			continue
		}
		for _, from := range a.From {
			if !allowed[from] {
				ds = append(ds, Diagnostic{
					Severity:   SeverityError,
					EntityName: entity,
					FieldName:  stateField,
					Message: fmt.Sprintf("action %q declares From state %q, which %q never holds; "+
						"declared options are %s", a.Name, from, stateField, joinOptions(es, stateField)),
				})
			}
		}
		if a.To != "" && !allowed[a.To] {
			ds = append(ds, Diagnostic{
				Severity:   SeverityError,
				EntityName: entity,
				FieldName:  stateField,
				Message: fmt.Sprintf("action %q declares To state %q, which %q never holds; "+
					"declared options are %s", a.Name, a.To, stateField, joinOptions(es, stateField)),
			})
		}
	}
	return ds
}

func joinOptions(es *EntitySchema, field string) string {
	f, ok := es.FieldsByName[field]
	if !ok {
		return "(none)"
	}
	return strings.Join(f.Options, ", ")
}

func joinProfiles() string {
	names := make([]string, 0, len(def.AllProfiles()))
	for _, p := range def.AllProfiles() {
		names = append(names, string(p))
	}
	return strings.Join(names, ", ")
}

func joinRoles() string {
	names := make([]string, 0, len(def.AllFieldRoles()))
	for _, r := range def.AllFieldRoles() {
		names = append(names, string(r))
	}
	return strings.Join(names, ", ")
}

func joinTypes(ts []def.FieldType) string {
	names := make([]string, 0, len(ts))
	for _, t := range ts {
		names = append(names, string(t))
	}
	return strings.Join(names, ", ")
}

// ProfileReport is a per-entity summary of what compilation resolved, for an
// operator or a module author asking "what did the compiler decide about my
// entities".
//
// It reads the already-compiled schema rather than recording anything during
// compilation, so it cannot drift from what was actually resolved.
type ProfileReport struct {
	Entity     string
	Profile    def.Profile
	Unprofiled bool
	Roles      map[def.FieldRole]string
}

// ProfileReports returns one report per entity, ordered by entity name so
// output is stable across runs and diffable.
func (cs *CompiledSchema) ProfileReports() []ProfileReport {
	out := make([]ProfileReport, 0, len(cs.Entities))
	for _, es := range cs.Entities {
		out = append(out, ProfileReport{
			Entity:     es.QualifiedName,
			Profile:    es.Profile,
			Unprofiled: es.Profile == "",
			Roles:      es.FieldRoles,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Entity < out[j].Entity })
	return out
}

// UnprofiledEntities returns the qualified names of every entity still
// awaiting classification, sorted. This is the migration backlog.
func (cs *CompiledSchema) UnprofiledEntities() []string {
	var out []string
	for _, es := range cs.Entities {
		if es.Profile == "" {
			out = append(out, es.QualifiedName)
		}
	}
	sort.Strings(out)
	return out
}

// String renders one report line: entity, resolved profile, and role
// assignments in a fixed order.
func (r ProfileReport) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s: profile=%s", r.Entity, r.Profile)
	for _, role := range def.AllFieldRoles() {
		if field, ok := r.Roles[role]; ok {
			fmt.Fprintf(&b, " %s=%s", role, field)
		}
	}
	return b.String()
}
