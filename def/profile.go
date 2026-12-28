package def

// Profile declares what kind of thing an entity is, and with it the lifecycle
// and audit stance the framework applies.
//
// The set is closed, exactly one profile applies to an entity, and there is no
// inheritance. The names and meanings come from
// docs/design/kernel-composition.md; they are not reinterpreted here.
//
// # Unprofiled is not a profile
//
// An entity that declares nothing is "unprofiled", which is a migration state
// rather than a kind. It keeps its current behaviour — audit stays mandatory,
// API, UI and validation are unchanged — and the compiler reports it so the
// remaining migration is visible rather than forgotten. [ProfileInternal] is
// NOT the default: Internal is a deliberate statement that an entity has no
// lifecycle and no API or UI unless declared, which is a much stronger claim
// than "nobody has classified this yet".
type Profile string

const (
	// ProfileDocument is a business document that moves through draft,
	// pending approval, submitted and cancelled, and is editable only while
	// it is a draft. Audit is mandatory.
	ProfileDocument Profile = "document"

	// ProfileTransaction is a posted financial or stock movement: posted,
	// then reversed. Never edited and never deleted. Audit is mandatory.
	ProfileTransaction Profile = "transaction"

	// ProfileMaster is long-lived reference data a tenant maintains —
	// customers, items, accounts: active, then archived. Audit is mandatory.
	ProfileMaster Profile = "master"

	// ProfileConfiguration is tenant-level configuration that is itself
	// versioned: draft, active, archived. Audit is mandatory.
	ProfileConfiguration Profile = "configuration"

	// ProfileReference is system-or-admin-maintained reference data —
	// currencies, country codes, tax rates: active, then archived. Audit is
	// mandatory.
	ProfileReference Profile = "reference"

	// ProfileOperational is high-volume operational data whose lifecycle its
	// owning module defines. Audit is opt-in.
	ProfileOperational Profile = "operational"

	// ProfileInternal is framework bookkeeping with no lifecycle and no API
	// or UI unless explicitly declared. Audit does not apply.
	ProfileInternal Profile = "internal"
)

// AllProfiles is the closed set, in the order the design presents them.
// Exported so a compiler report, a CLI listing or a test can enumerate the
// profiles without restating them.
func AllProfiles() []Profile {
	return []Profile{
		ProfileDocument,
		ProfileTransaction,
		ProfileMaster,
		ProfileConfiguration,
		ProfileReference,
		ProfileOperational,
		ProfileInternal,
	}
}

// IsValid reports whether p is one of the seven profiles. The empty profile
// is NOT valid — it is the absence of a declaration, which callers must
// handle as "unprofiled" rather than pass through validation.
func (p Profile) IsValid() bool {
	for _, known := range AllProfiles() {
		if p == known {
			return true
		}
	}
	return false
}

// String returns the profile's wire value, or "unprofiled" for the empty one,
// so diagnostics and reports never print an empty string where a kind belongs.
func (p Profile) String() string {
	if p == "" {
		return "unprofiled"
	}
	return string(p)
}

// RequiresAudit reports whether audit is mandatory for this profile.
//
// It is informational in this slice: ADR-027 made audit unconditional for
// everything, and nothing consults this yet. It exists so the profile table's
// audit column has one authoritative expression in code, for the stage that
// introduces the Operational opt-out and the Internal exemption.
func (p Profile) RequiresAudit() bool {
	switch p {
	case ProfileOperational, ProfileInternal:
		return false
	default:
		// Includes the unprofiled case: audit stays mandatory for an entity
		// nobody has classified.
		return true
	}
}

// ProfiledDefinition is implemented by an [EntityDefinition] that declares a
// profile.
//
// It is an optional interface, detected by type assertion, rather than a new
// method on EntityDefinition — that interface is a frozen contract (see the
// decision register) and adding a method would break every implementer,
// including every test double. An entity that does not implement this is
// unprofiled, which is exactly the migration state the compiler reports.
type ProfiledDefinition interface {
	EntityProfile() Profile
}

// ProfileOf returns d's declared profile, or the empty Profile when d
// declares none. One helper so that "unprofiled" is decided in a single place
// rather than by each caller's own type assertion.
func ProfileOf(d EntityDefinition) Profile {
	if pd, ok := d.(ProfiledDefinition); ok {
		return pd.EntityProfile()
	}
	return ""
}
