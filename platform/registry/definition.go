// Package registry provides the module registry entity definitions.
//
// The module registry tracks which business modules are installed and active
// for each tenant. Module activation triggers a provisioning workflow that
// seeds module-specific data (default roles, settings, chart of accounts, etc).
//
// The registry is not to be confused with awo/registry (which manages
// EntityDefinition registration at startup). This is the runtime, per-tenant
// module activation record.
package registry

import (
	"awo.so/awo/def"
)

// ModuleDefinition is the platform_module entity.
// One record per installed module in the entire platform (not per tenant).
var ModuleDefinition = def.SystemDefinition{

	// ScopeSystem: this is a GLOBAL catalogue, not a tenant-scoped table —
	// the applied migration gives it a globally unique key and no tenant_id
	// column, with per-tenant state living in a separate table. Declaring
	// ScopeTenant made every read fail with `column ... tenant_id does not
	// exist`, because contrib/pgx builds its SELECT list from this flag.
	Scope: def.ScopeSystem,

	// NoCustomFields: the applied table has no custom_fields column.
	NoCustomFields: true,

	// ExternalSchema: the table predates the generator contract and carries
	// hand-written RLS; it is listed in the sprint report's exception
	// register rather than generated. See MVP_SPRINT3_SCHEMA_REPORT.md.
	ExternalSchema: true,
	Name:           "module",
	Module:         "platform",
	Label:          "Module",
	LabelPlural:    "Modules",

	Fields: []def.FieldDef{
		{
			Name:      "key",
			Type:      def.FieldTypeData,
			Label:     "Module Key",
			Required:  true,
			Unique:    true,
			Immutable: true,
			MaxLen:    50,
			// Convention: short lowercase slug e.g. "finance", "hr", "crm"
		},
		{
			Name:   "label",
			Type:   def.FieldTypeData,
			Label:  "Label",
			MaxLen: 255,
		},
		{
			Name:  "description",
			Type:  def.FieldTypeSmallText,
			Label: "Description",
		},
		{
			Name:    "version",
			Type:    def.FieldTypeData,
			Label:   "Version",
			MaxLen:  20,
			Default: func() any { return "1.0.0" },
		},
		{
			Name:    "active",
			Type:    def.FieldTypeBool,
			Label:   "Active",
			Default: func() any { return true },
		},
		{
			Name:  "dependencies",
			Type:  def.FieldTypeJSON,
			Label: "Dependencies",
			// Array of module keys this module requires.
		},
	},

	Permissions: def.PermissionSet{
		// Permission identifiers follow "platform.module.{operation}".
		// Role-to-permission mappings seeded in iam_role_permissions:
		//   role:platform-admin → platform.module.{create,read,update,delete}
		//   role:tenant.admin   → platform.module.read
		Create: []string{"platform.module.create"},
		Read:   []string{"platform.module.read"},
		Write:  []string{"platform.module.update"},
		Delete: []string{"platform.module.delete"},
	},
}

// TenantModuleDefinition is the platform_tenant_module entity.
// One record per module per tenant. Tracks activation state.
var TenantModuleDefinition = def.SystemDefinition{

	// NoCustomFields: the applied table has no custom_fields column.
	// Declaring the default (present) made every read of this entity fail
	// with `column ... custom_fields does not exist` — contrib/pgx appends
	// the column to its SELECT list from this flag. Proven by cmd/migrate's
	// column-contract test.
	NoCustomFields: true,
	Name:           "tenant_module",
	Module:         "platform",
	Label:          "Tenant Module",
	LabelPlural:    "Tenant Modules",

	Fields: []def.FieldDef{
		{
			Name:      "module_key",
			Type:      def.FieldTypeData,
			Label:     "Module",
			Required:  true,
			Immutable: true,
			MaxLen:    50,
		},
		{
			Name:    "status",
			Type:    def.FieldTypeSelect,
			Label:   "Status",
			Options: []string{"installing", "active", "suspended", "uninstalling"},
			Default: func() any { return "installing" },
			MaxLen:  20,
			// NOT NULL in the applied column.
			Required: true,
			// Database-level default, as applied.
			DefaultSQL: "'installing'",
		},
		{
			Name:  "installed_at",
			Type:  def.FieldTypeDateTime,
			Label: "Installed At",
		},
		{
			Name:  "config",
			Type:  def.FieldTypeJSON,
			Label: "Module Config",
		},
	},

	Indexes: []def.IndexDef{
		{
			Name:    "platform_tenant_module_unique",
			Columns: []string{"tenant_id", "module_key"},
			Unique:  true,
			Comment: "a module is installed at most once per tenant",
		},
		{Name: "platform_tenant_module_status_idx", Columns: []string{"status"}},
	},

	Permissions: def.PermissionSet{
		// Permission identifiers follow "platform.tenant_module.{operation}".
		// Role-to-permission mappings seeded in iam_role_permissions:
		//   role:platform-admin → platform.tenant_module.{create,read,update,delete}
		//   role:tenant.admin   → platform.tenant_module.{create,read}
		Create: []string{"platform.tenant_module.create"},
		Read:   []string{"platform.tenant_module.read"},
		Write:  []string{"platform.tenant_module.update"},
		Delete: []string{"platform.tenant_module.delete"},
	},
}

func init() {
	def.Register(&ModuleDefinition)
	def.Register(&TenantModuleDefinition)
}
