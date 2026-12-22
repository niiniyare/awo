package operation

import "fmt"

// Phase is a fixed stage of execution. Every step belongs to exactly one.
// The numeric order is the execution order; comparing two phases with < or >
// is meaningful and is how dependency direction is checked.
type Phase int

const (
	// PhaseValidate checks the shape and invariants of the input. No effects.
	PhaseValidate Phase = iota

	// PhaseEnrich loads and resolves referenced data. No effects.
	PhaseEnrich

	// PhaseCheck runs business controls. No effects.
	PhaseCheck

	// PhaseCompute derives values (tax, accounts, entries). No effects.
	PhaseCompute

	// PhaseGate obtains human or policy approval. No effects.
	PhaseGate

	// PhaseReserve acquires something that can be released again. Effects
	// here MUST be compensatable — see [Compensator].
	PhaseReserve

	// PhaseCommit changes the system of record. One atomic transaction.
	PhaseCommit

	// PhaseDispatch informs and updates the outside world. Idempotent,
	// retried, never compensated.
	PhaseDispatch
)

// phaseNames is indexed by Phase. The strings are the durable form: they are
// written to the journal and to the frozen plan, so they must not change.
var phaseNames = [...]string{
	PhaseValidate: "validate",
	PhaseEnrich:   "enrich",
	PhaseCheck:    "check",
	PhaseCompute:  "compute",
	PhaseGate:     "gate",
	PhaseReserve:  "reserve",
	PhaseCommit:   "commit",
	PhaseDispatch: "dispatch",
}

// PhaseOrder is the complete phase sequence, in execution order.
var PhaseOrder = [...]Phase{
	PhaseValidate, PhaseEnrich, PhaseCheck, PhaseCompute,
	PhaseGate, PhaseReserve, PhaseCommit, PhaseDispatch,
}

// effectFreePhases are the phases that MUST NOT produce an effect (I1) and
// are therefore safe to re-run from the start after a suspension.
var effectFreePhases = [...]Phase{
	PhaseValidate, PhaseEnrich, PhaseCheck, PhaseCompute, PhaseGate,
}

// String returns the durable name of the phase.
func (p Phase) String() string {
	if p < 0 || int(p) >= len(phaseNames) {
		return fmt.Sprintf("phase(%d)", int(p))
	}
	return phaseNames[p]
}

// Valid reports whether p is one of the eight defined phases.
func (p Phase) Valid() bool { return p >= PhaseValidate && p <= PhaseDispatch }

// EffectFree reports whether steps in this phase are forbidden to produce
// effects (I1). These are exactly the phases before RESERVE.
func (p Phase) EffectFree() bool { return p.Valid() && p < PhaseReserve }

// Suspendable reports whether an operation may suspend at this phase (I2).
// Suspension after RESERVE would leave a waiting operation holding something
// that needs releasing.
func (p Phase) Suspendable() bool { return p.EffectFree() }

// ParsePhase converts a durable phase name back into a Phase.
func ParsePhase(name string) (Phase, error) {
	for i, n := range phaseNames {
		if n == name {
			return Phase(i), nil
		}
	}
	return 0, fmt.Errorf("operation: unknown phase %q", name)
}

// MarshalText implements encoding.TextMarshaler so a Phase serialises as its
// durable name rather than an integer that would silently shift if the
// constants were ever reordered.
func (p Phase) MarshalText() ([]byte, error) {
	if !p.Valid() {
		return nil, fmt.Errorf("operation: cannot marshal invalid phase %d", int(p))
	}
	return []byte(p.String()), nil
}

// UnmarshalText implements encoding.TextUnmarshaler.
func (p *Phase) UnmarshalText(b []byte) error {
	parsed, err := ParsePhase(string(b))
	if err != nil {
		return err
	}
	*p = parsed
	return nil
}
