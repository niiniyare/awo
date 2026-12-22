package operation

import (
	"errors"
	"fmt"
	"slices"
	"sync"
)

// Definition declares an operation. A module registers one for each business
// action it owns; other modules contribute steps to it without editing it.
type Definition struct {
	// Key is the operation key, `{module}.{resource}.{action}`.
	Key OperationKey

	// SubjectType is the entity name of the record acted upon. Submissions
	// naming a different subject type are refused.
	SubjectType string

	// ChangesSystemOfRecord marks an operation that must change durable
	// state. Planning fails when such an operation has no COMMIT step —
	// otherwise a misconfigured tenant gets an operation that reports
	// success having changed nothing.
	ChangesSystemOfRecord bool

	// Description is operator-facing text.
	Description string
}

// Registry holds step and operation declarations and validates them before
// anything executes.
//
// # Module boundaries
//
// Registration is the only coupling between modules. A module declares its
// own steps and, for its own operations, a Definition; it never names another
// module's step except in Needs/After, and never edits another module's code
// to extend an operation. Extension is by phase, not by anchoring to a
// neighbour's step name — an "after step X" hook fails silently when X is
// renamed, disabled, or absent from an operation, while every operation has a
// GATE phase ahead of its commit.
//
// A Registry is safe for concurrent use. After [Registry.Seal] no further
// registration is accepted, so the step set a running process plans against
// cannot change under it.
type Registry struct {
	mu     sync.RWMutex
	sealed bool
	steps  map[string]Step
	ops    map[OperationKey]Definition
}

// NewRegistry returns an empty, unsealed Registry.
func NewRegistry() *Registry {
	return &Registry{
		steps: make(map[string]Step),
		ops:   make(map[OperationKey]Definition),
	}
}

// ErrSealed is returned by registration calls made after Seal.
var ErrSealed = errors.New("operation: registry is sealed; register during init, before startup validation")

// RegisterOperation declares an operation.
func (r *Registry) RegisterOperation(d Definition) error {
	if err := d.Key.Validate(); err != nil {
		return err
	}
	if d.SubjectType == "" {
		return fmt.Errorf("operation: definition %q: SubjectType is required", d.Key)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sealed {
		return ErrSealed
	}
	if _, dup := r.ops[d.Key]; dup {
		return fmt.Errorf("operation: duplicate operation definition %q", d.Key)
	}
	r.ops[d.Key] = d
	return nil
}

// RegisterStep adds a step.
//
// Shape errors that can be decided from the spec alone are reported here, so
// that the stack names the registering module. Errors that need the whole
// registry — unknown dependencies, cycles — are reported by [Registry.Validate].
func (r *Registry) RegisterStep(s Step) error {
	if s == nil {
		return errors.New("operation: RegisterStep: step is nil")
	}
	sp := s.Spec()
	if err := validateSpecShape(s, sp); err != nil {
		return err
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sealed {
		return ErrSealed
	}
	if existing, dup := r.steps[sp.ID]; dup {
		return fmt.Errorf(
			"operation: duplicate step id %q (already registered at version %d)",
			sp.ID, existing.Spec().Version,
		)
	}
	r.steps[sp.ID] = s
	return nil
}

// MustRegisterStep registers s and panics on error. Intended for a module's
// init(), matching def.Register and migration.Register: a malformed step
// declaration is a programming error that must stop the process, not a
// condition to be handled at runtime.
func (r *Registry) MustRegisterStep(s Step) {
	if err := r.RegisterStep(s); err != nil {
		panic(err.Error())
	}
}

// MustRegisterOperation registers d and panics on error.
func (r *Registry) MustRegisterOperation(d Definition) {
	if err := r.RegisterOperation(d); err != nil {
		panic(err.Error())
	}
}

// Steps returns every registered step, ordered by id.
func (r *Registry) Steps() []Step {
	r.mu.RLock()
	defer r.mu.RUnlock()
	ids := make([]string, 0, len(r.steps))
	for id := range r.steps {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	out := make([]Step, 0, len(ids))
	for _, id := range ids {
		out = append(out, r.steps[id])
	}
	return out
}

// Operation returns a registered definition.
func (r *Registry) Operation(key OperationKey) (Definition, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	d, ok := r.ops[key]
	return d, ok
}

// Sealed reports whether registration is closed.
func (r *Registry) Sealed() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.sealed
}

// Validate runs the startup checks. It returns every problem found, joined,
// rather than the first: a deployment with three bad declarations should need
// one restart, not three.
//
// The registry MUST refuse to start on:
//   - a duplicate step id (rejected at registration);
//   - a Needs or After reference to an unknown step;
//   - a RESERVE step without compensation;
//   - a control with on_error=continue;
//   - a step with no timeout;
//   - a dependency on a step in a later phase;
//   - a dependency cycle within a phase;
//   - a step naming an operation key that is not a valid key.
func (r *Registry) Validate() error {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.validateLocked()
}

func (r *Registry) validateLocked() error {
	var problems []error

	for _, id := range sortedKeys(r.steps) {
		s := r.steps[id]
		sp := s.Spec()

		if err := validateSpecShape(s, sp); err != nil {
			problems = append(problems, err)
		}

		for _, dep := range slices.Concat(sp.Needs, sp.After) {
			d, known := r.steps[dep]
			if !known {
				problems = append(problems, fmt.Errorf(
					"operation: step %q references unknown step %q", sp.ID, dep,
				))
				continue
			}
			if dep == sp.ID {
				problems = append(problems, fmt.Errorf(
					"operation: step %q depends on itself", sp.ID,
				))
				continue
			}
			if d.Spec().Phase > sp.Phase {
				problems = append(problems, fmt.Errorf(
					"operation: step %q (%s) depends on %q in the later phase %s",
					sp.ID, sp.Phase, dep, d.Spec().Phase,
				))
			}
		}

		for _, key := range sp.Operations {
			if err := key.Validate(); err != nil {
				problems = append(problems, fmt.Errorf("operation: step %q: %w", sp.ID, err))
			}
		}
	}

	// A cycle is only detectable across the whole set. Check it per
	// operation key, which is the set the planner actually orders.
	for _, key := range sortedOpKeys(r.ops) {
		if _, err := r.planLocked(key, Config{}, planOptions{ignoreMissingCommit: true}); err != nil {
			var cyc *CycleError
			if errors.As(err, &cyc) {
				problems = append(problems, err)
			}
		}
	}

	return errors.Join(problems...)
}

// Seal validates the registry and closes it to further registration. Call it
// once at startup, after every module's init() has run and before the first
// request is served.
func (r *Registry) Seal() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sealed {
		return nil
	}
	if err := r.validateLocked(); err != nil {
		return err
	}
	r.sealed = true
	return nil
}

// validateSpecShape reports the problems decidable from one spec plus the
// interfaces its implementation satisfies.
func validateSpecShape(s Step, sp Spec) error {
	var problems []error

	if err := validateStepID(sp.ID); err != nil {
		problems = append(problems, err)
	}
	if sp.Version < 1 {
		problems = append(problems, fmt.Errorf("operation: step %q: Version must be >= 1", sp.ID))
	}
	if !sp.Phase.Valid() {
		problems = append(problems, fmt.Errorf("operation: step %q: invalid phase %d", sp.ID, int(sp.Phase)))
	}
	if len(sp.Operations) == 0 {
		problems = append(problems, fmt.Errorf("operation: step %q: Operations must name at least one operation key", sp.ID))
	}
	if sp.Timeout <= 0 {
		problems = append(problems, fmt.Errorf("operation: step %q: Timeout is required (a step with no deadline cannot fail closed)", sp.ID))
	}

	// I5: a control that malfunctions must never be treated as passed.
	if sp.OnError == Continue && sp.Control {
		problems = append(problems, fmt.Errorf(
			"operation: step %q is a control and must use on_error=abort, not continue", sp.ID,
		))
	}
	// I3: the commit is atomic; a commit step that continues on error would
	// commit half of it.
	if sp.OnError == Continue && sp.Phase == PhaseCommit {
		problems = append(problems, fmt.Errorf(
			"operation: step %q is in the commit phase and must abort on error", sp.ID,
		))
	}
	// A reserve step holds something; without a compensator nothing can
	// release it.
	if sp.Phase == PhaseReserve {
		if _, ok := s.(Compensator); !ok {
			problems = append(problems, fmt.Errorf(
				"operation: step %q is in the reserve phase and must implement Compensator", sp.ID,
			))
		}
	}

	for _, f := range sp.Produces {
		if err := validateFactName(sp.ID, f.Name); err != nil {
			problems = append(problems, err)
		}
		switch f.Kind {
		case KindObject, KindArray, KindString, KindNumber, KindBool:
		default:
			problems = append(problems, fmt.Errorf(
				"operation: step %q declares fact %q with unknown kind %q", sp.ID, f.Name, f.Kind,
			))
		}
	}

	return errors.Join(problems...)
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func sortedOpKeys[V any](m map[OperationKey]V) []OperationKey {
	out := make([]OperationKey, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// -------------------------------------------------------------------------
// Default registry
// -------------------------------------------------------------------------

// Default is the process-wide registry modules register into from init(),
// mirroring def.Register / migration.Register / audit.Register. A composition
// root that wants isolation — a test, or a second pipeline in one process —
// builds its own with [NewRegistry] instead.
var Default = NewRegistry()

// RegisterStep adds a step to [Default].
func RegisterStep(s Step) error { return Default.RegisterStep(s) }

// MustRegisterStep adds a step to [Default] and panics on error.
func MustRegisterStep(s Step) { Default.MustRegisterStep(s) }

// RegisterOperation declares an operation on [Default].
func RegisterOperation(d Definition) error { return Default.RegisterOperation(d) }

// MustRegisterOperation declares an operation on [Default] and panics on error.
func MustRegisterOperation(d Definition) { Default.MustRegisterOperation(d) }

// Seal validates and closes [Default]. Call once at startup.
func Seal() error { return Default.Seal() }
