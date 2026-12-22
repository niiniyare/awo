package operation

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/google/uuid"
)

// MemoryStore is an in-memory [Store] for unit tests.
//
// It reproduces the behaviour the executor depends on — append-only journal,
// version fencing on every transition — so that executor logic can be tested
// without a database. It does NOT reproduce transactional behaviour: a
// rollback leaves its writes in place. Anything that depends on atomicity,
// row-level security or concurrency must be tested against real PostgreSQL;
// mocks cannot demonstrate it.
type MemoryStore struct {
	mu           sync.Mutex
	instances    map[uuid.UUID]*Instance
	attempts     []Attempt
	requirements map[uuid.UUID][]PersistedRequirement

	// FailTransitionTo makes the transition to this state return an error,
	// to exercise the executor's handling of a store failure.
	FailTransitionTo State
}

// NewMemoryStore returns an empty in-memory store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		instances:    map[uuid.UUID]*Instance{},
		requirements: map[uuid.UUID][]PersistedRequirement{},
	}
}

var _ Store = (*MemoryStore)(nil)

// CreateInstance implements Store.
func (m *MemoryStore) CreateInstance(_ context.Context, inst *Instance) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, dup := m.instances[inst.ID]; dup {
		return fmt.Errorf("operation: MemoryStore: duplicate instance %s", inst.ID)
	}
	if inst.IdempotencyKey != "" {
		for _, existing := range m.instances {
			if existing.TenantID == inst.TenantID &&
				existing.Key == inst.Key &&
				existing.IdempotencyKey == inst.IdempotencyKey {
				return fmt.Errorf(
					"operation: MemoryStore: idempotency key %q already claimed by %s",
					inst.IdempotencyKey, existing.ID,
				)
			}
		}
	}
	clone := *inst
	m.instances[inst.ID] = &clone
	return nil
}

// AppendAttempt implements Store.
func (m *MemoryStore) AppendAttempt(_ context.Context, a Attempt) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, existing := range m.attempts {
		if existing.OperationID == a.OperationID && existing.Seq == a.Seq {
			return fmt.Errorf("operation: MemoryStore: duplicate journal seq %d", a.Seq)
		}
	}
	m.attempts = append(m.attempts, a)
	return nil
}

// SaveRequirements implements Store.
func (m *MemoryStore) SaveRequirements(_ context.Context, operationID, _ uuid.UUID, reqs []PersistedRequirement) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.requirements[operationID] = append(m.requirements[operationID], reqs...)
	return nil
}

// Transition implements Store, including the version fence.
func (m *MemoryStore) Transition(_ context.Context, t StateTransition) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.FailTransitionTo != "" && t.To == m.FailTransitionTo {
		return 0, fmt.Errorf("operation: MemoryStore: injected failure transitioning to %s", t.To)
	}
	inst, ok := m.instances[t.OperationID]
	if !ok {
		return 0, fmt.Errorf("operation: MemoryStore: unknown instance %s", t.OperationID)
	}
	if inst.TenantID != t.TenantID {
		return 0, fmt.Errorf("operation: MemoryStore: tenant mismatch for %s", t.OperationID)
	}
	if inst.Version != t.FromVersion {
		return 0, fmt.Errorf(
			"operation: MemoryStore: %s is at version %d, caller holds %d: %w",
			t.OperationID, inst.Version, t.FromVersion, ErrFenced,
		)
	}
	inst.Version++
	inst.State = t.To
	if t.ErrorCode != "" {
		inst.ErrorCode = t.ErrorCode
	}
	return inst.Version, nil
}

// Instance returns a copy of the stored instance.
func (m *MemoryStore) Instance(id uuid.UUID) (Instance, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	inst, ok := m.instances[id]
	if !ok {
		return Instance{}, false
	}
	return *inst, true
}

// Attempts returns the journal for one operation, in sequence order.
func (m *MemoryStore) Attempts(id uuid.UUID) []Attempt {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Attempt, 0, len(m.attempts))
	for _, a := range m.attempts {
		if a.OperationID == id {
			out = append(out, a)
		}
	}
	slices.SortFunc(out, func(a, b Attempt) int { return int(a.Seq - b.Seq) })
	return out
}

// Requirements returns the requirements saved for one operation.
func (m *MemoryStore) Requirements(id uuid.UUID) []PersistedRequirement {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.requirements[id])
}

// DirectTransactor is a [Transactor] that runs fn with the caller's context
// unchanged. It is for unit tests that pair with [MemoryStore]; it provides
// no atomicity whatsoever and must never be used in production.
type DirectTransactor struct{}

// WithTx implements Transactor by calling fn directly.
func (DirectTransactor) WithTx(ctx context.Context, fn func(context.Context) error) error {
	return fn(ctx)
}

// RecordingDispatch is a [DispatchSink] that records tasks in memory.
type RecordingDispatch struct {
	mu    sync.Mutex
	tasks []DispatchTask

	// Err, when set, is returned by Enqueue.
	Err error
}

// NewRecordingDispatch returns an empty recording sink.
func NewRecordingDispatch() *RecordingDispatch { return &RecordingDispatch{} }

var _ DispatchSink = (*RecordingDispatch)(nil)

// Enqueue implements DispatchSink.
func (r *RecordingDispatch) Enqueue(_ context.Context, task DispatchTask) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.Err != nil {
		return r.Err
	}
	r.tasks = append(r.tasks, task)
	return nil
}

// Tasks returns the enqueued tasks in order.
func (r *RecordingDispatch) Tasks() []DispatchTask {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.tasks)
}
