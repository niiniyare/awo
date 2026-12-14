// Package tenant provides the platform Tenant entity definition.
//
// The Tenant entity is a mandatory system entity — it is accessible before
// per-tenant schemas load and cannot be declared as a CustomDefinition.
// Tenant records are stored in the global (non-RLS) schema and are readable
// by the platform_reader role only.
//
// platform_tenant is an infrastructure boundary only. Organisational hierarchy
// (divisions, departments, branches, teams) lives in the platform/organization
// package — see awo.so/awo/platform/organization.
//
// Lifecycle state machine:
//
//	PENDING → ACTIVE → SUSPENDED → ACTIVE   (payment resolved)
//	PENDING → ARCHIVED                        (abandoned)
//	ACTIVE  → ARCHIVED                        (account deletion)
//	SUSPENDED → ARCHIVED                      (grace period expired)
//
// ARCHIVED is terminal. Transitions are enforced by BeforeUpdate hooks.
package tenant

import (
	"awo.so/awo/def"
)

// Definition is the SystemDefinition for the platform_tenant entity.
// Registered in init() — available immediately at process start.
var Definition = def.SystemDefinition{
	Name:        "tenant",
	Module:      "platform",
	Label:       "Tenant",
	LabelPlural: "Tenants",

	Fields: []def.FieldDef{
		{
			Name:     "name",
			Type:     def.FieldTypeData,
			Label:    "Name",
			Required: true,
			MaxLen:   255,
		},
		{
			Name:      "slug",
			Type:      def.FieldTypeData,
			Label:     "Slug",
			Required:  true,
			Unique:    true,
			Immutable: true, // slug is embedded in URLs and workflow IDs
			MaxLen:    63,
			// The applied constraint's name; see FieldDef.UniqueName.
			UniqueName: "uq_platform_tenant_slug",
		},
		{
			Name:    "status",
			Type:    def.FieldTypeSelect,
			Label:   "Status",
			Options: []string{"PENDING", "ACTIVE", "SUSPENDED", "ARCHIVED"},
			OptionColors: map[string]string{
				"PENDING":   "info",
				"ACTIVE":    "success",
				"SUSPENDED": "warning",
				"ARCHIVED":  "default",
			},
			Default: func() any { return "PENDING" },
			MaxLen:  20,
			// NOT NULL in the applied column.
			Required: true,
			// Database-level default, as applied.
			DefaultSQL: "'PENDING'",
		},
		{
			Name:    "plan",
			Type:    def.FieldTypeSelect,
			Label:   "Subscription Plan",
			Options: []string{"free", "starter", "growth", "enterprise"},
			Default: func() any { return "free" },
			MaxLen:  20,
			// NOT NULL in the applied column.
			Required: true,
			// Database-level default, as applied.
			DefaultSQL: "'free'",
		},
		{
			Name:   "country",
			Type:   def.FieldTypeData,
			Label:  "Country Code",
			MaxLen: 2,
		},
		{
			Name:    "locale",
			Type:    def.FieldTypeData,
			Label:   "Locale",
			MaxLen:  10,
			Default: func() any { return "en-KE" },
			// NOT NULL in the applied column.
			Required: true,
			// Database-level default, as applied.
			DefaultSQL: "'en-KE'",
		},
		{
			Name:    "timezone",
			Type:    def.FieldTypeData,
			Label:   "Timezone",
			MaxLen:  64,
			Default: func() any { return "Africa/Nairobi" },
			// NOT NULL in the applied column.
			Required: true,
			// Database-level default, as applied.
			DefaultSQL: "'Africa/Nairobi'",
		},
		{
			Name:    "currency",
			Type:    def.FieldTypeData,
			Label:   "Currency Code",
			MaxLen:  3,
			Default: func() any { return "KES" },
			// NOT NULL in the applied column.
			Required: true,
			// Database-level default, as applied.
			DefaultSQL: "'KES'",
		},
		{
			Name:     "contact_email",
			Type:     def.FieldTypeData,
			Label:    "Contact Email",
			Required: true,
			MaxLen:   254,
		},
		{
			Name:   "contact_phone",
			Type:   def.FieldTypeData,
			Label:  "Contact Phone",
			MaxLen: 30,
		},
		{
			Name:      "trial_ends_at",
			Type:      def.FieldTypeDateTime,
			Label:     "Trial Ends At",
			Sensitive: true,
		},
		{
			Name:      "suspended_at",
			Type:      def.FieldTypeDateTime,
			Label:     "Suspended At",
			Sensitive: true,
		},
		{
			Name:      "suspension_reason",
			Type:      def.FieldTypeSmallText,
			Label:     "Suspension Reason",
			Sensitive: true,
		},
	},

	// ScopeSystem: platform_tenant is the global, non-RLS table that defines
	// tenants themselves — it has no tenant_id column (a tenant row cannot
	// reference its own tenant) and no RLS policy, exactly as this package's
	// own doc comment already stated. Declaring it here (previously left at
	// the zero value, which defaults to ScopeTenant — contradicting that doc
	// comment) is what lets contrib/pgx.Repository correctly omit tenant_id
	// from generated SQL for this entity; see
	// docs/00-overview/TECHNICAL_FINDINGS_AND_FUTURE_IMPROVEMENTS.md §B.7.
	Scope: def.ScopeSystem,

	// platform_tenant's real migration (001_platform_tenant.up.sql) has no
	// custom_fields column — it predates that convention. See §B.7.
	NoCustomFields: true,

	Hooks: def.HookSet{
		BeforeCreate: []def.BeforeCreateHook{&SlugValidator{}, &StatusValidator{}},
		BeforeUpdate: []def.BeforeUpdateHook{&TransitionGuard{}},
	},

	// Indexes the applied migration carries.
	Indexes: []def.IndexDef{
		{Name: "idx_platform_tenant_status", Columns: []string{"status"}},
		{Name: "idx_platform_tenant_plan", Columns: []string{"plan"}},
	},

	Permissions: def.PermissionSet{
		// Permission identifiers follow the format "platform.tenant.{operation}".
		// Role-to-permission mappings are seeded in iam_role_permissions:
		//   role:platform-admin → platform.tenant.{create,read,update}
		//   role:tenant.admin   → platform.tenant.read
		Create: []string{"platform.tenant.create"},
		Read:   []string{"platform.tenant.read"},
		Write:  []string{"platform.tenant.update"},
		Delete: []string{}, // tenants are never hard-deleted — use ARCHIVED transition
	},
}
