package def

// ActionDef declares a custom action route on an entity. The framework
// auto-generates the route:
//
//	POST /api/v1/entities/{entity-name}/{id}/{action-name}
//
// Standard CRUD routes are generated automatically from the EntityDefinition.
// ActionDef is only needed for operations that fall outside CRUD semantics
// (e.g. "submit", "approve", "cancel", "send_email").
type ActionDef struct {
	// Name is the stable identifier for this action. Used in the URL path,
	// PermissionGrant action values, and Temporal workflow trigger matching.
	// Convention: lowercase, underscore-separated verb (e.g. "submit",
	// "send_email", "request_approval").
	Name string

	// Method is the HTTP method for this action route. Defaults to POST when
	// empty.
	Method ActionMethod

	// Label is the human-readable button label in the SDUI.
	Label string

	// Description is shown as a tooltip or help text in the SDUI.
	Description string

	// Permission is the permission identifier required to invoke this action.
	// Format: "{module}.{entity}.{operation}" — e.g. "finance.invoice.submit".
	// MUST NOT be a role name. Role-to-permission mapping is managed separately
	// by the IAM module. If empty, the action inherits the entity's Write
	// permission identifier.
	Permission string

	// HandlerFunc is the business logic for this action. It receives a
	// pre-resolved, permission-checked [ActionContext] and returns an
	// [ActionResult].
	//
	// The handler must not open database transactions directly — use the
	// EntityRepository provided via ActionContext.Repo for all persistence.
	HandlerFunc ActionHandlerFunc

	// ConfirmMessage is shown in the SDUI before the action is invoked,
	// prompting the user to confirm. Empty string disables the confirmation
	// dialog.
	ConfirmMessage string

	// Icon is the amis icon class for the action button in the SDUI.
	Icon string

	// Hidden removes the action button from SDUI views. The route is still
	// registered and callable via the API.
	Hidden bool

	// WorkflowEvent is set when this action should fire a WorkflowTrigger
	// with the matching EventType. The runtime executes the trigger after the
	// handler returns a non-error result.
	WorkflowEvent EventType

	// Kind classifies what this action does to the document, so the executor
	// can apply the right checks without matching on the action's name.
	//
	// The zero value is [ActionKindCustom]: an action that declares nothing
	// is business logic the owning module implements, which is what every
	// action already registered is.
	Kind ActionKind

	// From lists the lifecycle states this action may be invoked in. Empty
	// means any state — correct for an action that does not depend on where
	// the document is.
	//
	// The executor checks the document's current state against this before
	// running anything, so a submit cannot be applied twice and a cancel
	// cannot be applied to an already-cancelled document. Each value must be
	// one of the state field's declared options; the compiler rejects a
	// state this entity can never hold.
	From []string

	// To is the state this action moves the document to. Empty means the
	// action does not change state.
	//
	// This is the ONLY way a profiled entity's state field changes. Generic
	// update cannot write it (see [RoleState]), so a lifecycle transition is
	// something a module declares and the executor performs, never something
	// a client asks for by sending a field value.
	To string
}

// ActionHandlerFunc is the function signature for custom action handlers.
// The framework calls this function after RBAC checks pass and the target
// record is verified to exist.
type ActionHandlerFunc func(ctx *ActionContext) (*ActionResult, error)

// ActionKind classifies a custom action for the executor.
//
// It exists so that enforcement keys off declared intent rather than off an
// action's name: a convention like "an action called submit advances the
// lifecycle" is one a module can break silently, and the executor would then
// apply the wrong checks to a real financial operation.
type ActionKind string

const (
	// ActionKindCustom is business logic the owning module implements. The
	// zero value, so every action declared before this existed keeps its
	// behaviour.
	ActionKindCustom ActionKind = ""

	// ActionKindTransition moves the document from one lifecycle state to
	// another. [ActionDef.From] and [ActionDef.To] describe the move, and
	// the executor performs the state change itself.
	ActionKindTransition ActionKind = "transition"
)

// IsValid reports whether k is a defined kind.
func (k ActionKind) IsValid() bool {
	switch k {
	case ActionKindCustom, ActionKindTransition:
		return true
	default:
		return false
	}
}
