package def

// FieldRole marks what a field MEANS to the lifecycle, as opposed to what it
// stores. The executor and the compiler read roles; nothing infers them from
// a field's name, because a convention over names is a convention a module
// can break silently.
//
// Only the roles something in the current stage actually reads are defined.
// Roles are added when a consumer for them exists, not in anticipation.
type FieldRole string

const (
	// RoleState is the field holding the entity's lifecycle state. Generic
	// update must not write it — a state change is an action, not a field
	// edit — and the executor reads it to decide whether an action's declared
	// source states permit the transition.
	RoleState FieldRole = "state"

	// RoleNumber is the field holding the entity's human-readable
	// identifier, allocated from a naming series.
	RoleNumber FieldRole = "number"

	// RoleAmount is the field holding the entity's principal monetary value.
	// It is a material fact: an approval granted against one amount does not
	// survive a change to it.
	RoleAmount FieldRole = "amount"
)

// AllFieldRoles is the set defined so far, in declaration order.
func AllFieldRoles() []FieldRole {
	return []FieldRole{RoleState, RoleNumber, RoleAmount}
}

// IsValid reports whether r is a defined role. The empty role is NOT valid —
// it means the field carries no lifecycle meaning, which is the normal case
// and is handled by the caller rather than by validation.
func (r FieldRole) IsValid() bool {
	for _, known := range AllFieldRoles() {
		if r == known {
			return true
		}
	}
	return false
}

func (r FieldRole) String() string { return string(r) }

// AllowedFieldTypes returns the field types a role may be assigned to.
//
// The restriction is not decoration. A state the framework cannot enumerate
// cannot be validated against an action's declared transitions, and an amount
// held as a float cannot be compared for an approval threshold without
// rounding error — which is why FieldTypeCurrency exists.
func (r FieldRole) AllowedFieldTypes() []FieldType {
	switch r {
	case RoleState:
		// Select only: the lifecycle states must be enumerable at compile
		// time, which is exactly what Select declares and what the generated
		// CHECK constraint enforces in the database.
		return []FieldType{FieldTypeSelect}
	case RoleNumber:
		// NamingSeries is the intended carrier. Data is allowed for an
		// entity whose identifier is supplied by an external system rather
		// than allocated — an imported document already carrying its number.
		return []FieldType{FieldTypeNamingSeries, FieldTypeData}
	case RoleAmount:
		// Currency is the only correct money type (numeric(20,4)). Int is
		// allowed for an entity that stores minor units directly. Float is
		// deliberately excluded: binary floating point cannot represent
		// decimal money exactly, and an approval threshold compared against
		// it is wrong at the boundary.
		return []FieldType{FieldTypeCurrency, FieldTypeInt}
	default:
		return nil
	}
}

// AllowsFieldType reports whether this role may be assigned to type t.
func (r FieldRole) AllowsFieldType(t FieldType) bool {
	for _, allowed := range r.AllowedFieldTypes() {
		if t == allowed {
			return true
		}
	}
	return false
}

// RequiredRoles returns the roles an entity with profile p must declare.
//
// Only Document and Master carry profile-specific behaviour in this slice,
// and both have a lifecycle the framework enumerates, so both must say which
// field holds it. Number and amount stay optional everywhere: plenty of
// documents are not numbered, and plenty carry no single principal amount.
//
// The other five profiles return nothing. They are recognised, and
// deliberately get no speculative requirements until something reads them.
func RequiredRoles(p Profile) []FieldRole {
	switch p {
	case ProfileDocument, ProfileMaster:
		return []FieldRole{RoleState}
	default:
		return nil
	}
}
