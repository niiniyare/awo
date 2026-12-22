package operation

import (
	"fmt"
	"slices"
	"strings"
)

// PlannedStep is one entry of a frozen plan.
type PlannedStep struct {
	ID      string `json:"id"`
	Version int    `json:"version"`
	Phase   Phase  `json:"phase"`
}

// Plan is the ordered, versioned list of steps for one operation instance.
// It is frozen at acceptance and stored with the instance: a configuration
// change must not alter an instance in flight.
type Plan struct {
	// Key is the operation planned.
	Key OperationKey `json:"key"`

	// Steps is the full execution order, across all phases.
	Steps []PlannedStep `json:"steps"`

	// steps holds the implementations in the same order. It is unexported
	// and is not serialised: a plan read back from the database names step
	// ids and versions, and the registry resolves them again.
	steps []Step
}

// Len returns the number of planned steps.
func (p *Plan) Len() int { return len(p.Steps) }

// IDs returns the planned step ids in execution order.
func (p *Plan) IDs() []string {
	out := make([]string, 0, len(p.Steps))
	for _, s := range p.Steps {
		out = append(out, s.ID)
	}
	return out
}

// InPhase returns the planned implementations for one phase, in order.
func (p *Plan) InPhase(phase Phase) []Step {
	out := make([]Step, 0, 4)
	for i, s := range p.Steps {
		if s.Phase == phase {
			out = append(out, p.steps[i])
		}
	}
	return out
}

// Has reports whether the plan contains a step.
func (p *Plan) Has(id string) bool {
	return slices.ContainsFunc(p.Steps, func(s PlannedStep) bool { return s.ID == id })
}

// CycleError reports a dependency cycle. It is a distinct type so that
// [Registry.Validate] can tell a cycle (always a declaration bug) apart from
// an unplannable configuration (sometimes legitimate).
type CycleError struct {
	Phase Phase
	// Blocked are the steps that could never be scheduled, sorted.
	Blocked []string
}

func (e *CycleError) Error() string {
	return fmt.Sprintf(
		"operation: dependency cycle in phase %s among steps: %s",
		e.Phase, strings.Join(e.Blocked, ", "),
	)
}

type planOptions struct {
	// ignoreMissingCommit lets Validate reuse the planner purely to detect
	// cycles, without failing on an operation whose commit step is behind a
	// feature flag that is off in the empty configuration it plans with.
	ignoreMissingCommit bool
}

// Plan selects and orders the steps for one operation under one configuration.
//
// Planning is deterministic: the same registry, operation key and
// configuration always yield the same order. Ordering comes from declared
// dependencies plus the fixed phase sequence, with ties broken by step id —
// never from numeric priorities, which collide and hide the reason for an
// ordering.
func (r *Registry) Plan(key OperationKey, cfg Config) (*Plan, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.planLocked(key, cfg, planOptions{})
}

func (r *Registry) planLocked(key OperationKey, cfg Config, opts planOptions) (*Plan, error) {
	def, defined := r.ops[key]
	if !defined {
		return nil, fmt.Errorf("operation: no definition registered for %q", key)
	}

	// 1. Select: steps that join this operation and whose feature is on.
	selected := make(map[string]Step)
	for _, id := range sortedKeys(r.steps) {
		s := r.steps[id]
		sp := s.Spec()
		if !slices.Contains(sp.Operations, key) {
			continue
		}
		if sp.Feature != "" && !cfg.Enabled(sp.Feature) {
			continue
		}
		selected[sp.ID] = s
	}

	// 2. Check dependencies against the selection and the phase order.
	for _, id := range sortedKeys(selected) {
		sp := selected[id].Spec()
		for _, dep := range sp.Needs {
			d, planned := selected[dep]
			if !planned {
				if _, known := r.steps[dep]; !known {
					return nil, fmt.Errorf("operation: step %q needs unknown step %q", id, dep)
				}
				return nil, fmt.Errorf(
					"operation: step %q needs %q, which is not planned for %q under this configuration",
					id, dep, key,
				)
			}
			if d.Spec().Phase > sp.Phase {
				return nil, fmt.Errorf(
					"operation: step %q (%s) needs %q in the later phase %s",
					id, sp.Phase, dep, d.Spec().Phase,
				)
			}
		}
		for _, dep := range sp.After {
			d, planned := selected[dep]
			if !planned {
				// An After reference to a step that is not planned is not an
				// error: that is exactly what makes it safe to express an
				// ordering preference about an optional module.
				continue
			}
			if d.Spec().Phase > sp.Phase {
				return nil, fmt.Errorf(
					"operation: step %q (%s) is ordered after %q in the later phase %s",
					id, sp.Phase, dep, d.Spec().Phase,
				)
			}
		}
	}

	// 3. Order: phase by phase, topologically within a phase, ties by id.
	ordered := make([]Step, 0, len(selected))
	done := make(map[string]bool, len(selected))

	// Steps in an earlier phase are complete before a later phase starts, so
	// mark them done as each phase is emitted.
	for _, phase := range PhaseOrder {
		pending := make([]string, 0, 8)
		for _, id := range sortedKeys(selected) {
			if selected[id].Spec().Phase == phase {
				pending = append(pending, id)
			}
		}

		for len(pending) > 0 {
			// sortedKeys already gave ascending id order, and removal below
			// preserves it, so the first ready step is the id-lowest ready
			// step. That is the tie-break rule, and it is what makes the
			// order reproducible.
			idx := -1
			for i, id := range pending {
				if dependenciesSatisfied(selected[id].Spec(), selected, done) {
					idx = i
					break
				}
			}
			if idx < 0 {
				blocked := slices.Clone(pending)
				slices.Sort(blocked)
				return nil, &CycleError{Phase: phase, Blocked: blocked}
			}
			id := pending[idx]
			ordered = append(ordered, selected[id])
			done[id] = true
			pending = slices.Delete(pending, idx, idx+1)
		}
	}

	// 4. An operation that changes the system of record must have a commit.
	if def.ChangesSystemOfRecord && !opts.ignoreMissingCommit {
		hasCommit := slices.ContainsFunc(ordered, func(s Step) bool {
			return s.Spec().Phase == PhaseCommit
		})
		if !hasCommit {
			return nil, fmt.Errorf(
				"operation: %q changes the system of record but no commit step is planned under this configuration",
				key,
			)
		}
	}

	plan := &Plan{Key: key, steps: ordered, Steps: make([]PlannedStep, 0, len(ordered))}
	for _, s := range ordered {
		sp := s.Spec()
		plan.Steps = append(plan.Steps, PlannedStep{ID: sp.ID, Version: sp.Version, Phase: sp.Phase})
	}
	return plan, nil
}

// dependenciesSatisfied reports whether every planned dependency of sp has
// already been emitted. Unplanned dependencies are ignored here: Needs has
// already been proven planned in step 2, and an unplanned After is by
// definition no constraint.
func dependenciesSatisfied(sp Spec, selected map[string]Step, done map[string]bool) bool {
	for _, dep := range slices.Concat(sp.Needs, sp.After) {
		if _, planned := selected[dep]; !planned {
			continue
		}
		if !done[dep] {
			return false
		}
	}
	return true
}
