package operation

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"awo.so/awo/events"
)

// EventOperationDispatch is the outbox event type carrying one operation
// dispatch task.
//
// It is declared here rather than in package events because the dispatch task
// is a pipeline concept: events is a kernel package that knows about entity
// lifecycle and workflow triggers, and should not grow a constant for every
// platform service that uses the outbox.
const EventOperationDispatch events.EventType = "operation.dispatch"

// effectKeyNamespace derives an outbox row id from an effect key.
//
// The id is a UUIDv5 over the effect key, so it is STABLE: the same operation
// and step always produce the same row id, across retries and across a
// recovered execution. events_outbox's primary key then does the deduplication
// — a replayed commit transaction cannot enqueue the same task twice, it
// conflicts and the transaction fails, which is the correct outcome because
// the first commit already happened.
var effectKeyNamespace = uuid.MustParse("6f3b9f4a-1f1e-5a2c-9b6f-0a1d2c3e4f50")

// DispatchEventID returns the deterministic outbox row id for an effect key.
func DispatchEventID(effectKey string) uuid.UUID {
	return uuid.NewSHA1(effectKeyNamespace, []byte(effectKey))
}

// OutboxDispatch enqueues dispatch tasks into Awo's existing transactional
// outbox (events_outbox), inside the caller's transaction.
//
// There is deliberately no second outbox and no independent dispatcher: the
// existing relay (events/outbox.Relay) already claims rows, leases them,
// retries with backoff and dead-letters, and already restores tenant context
// before delivery. A consumer subscribes to [EventOperationDispatch] like any
// other event type.
type OutboxDispatch struct {
	publisher events.Publisher
}

// NewOutboxDispatch adapts an events.Publisher — in production,
// events/outbox.NewWriter(pool) — to [DispatchSink].
func NewOutboxDispatch(p events.Publisher) (*OutboxDispatch, error) {
	if p == nil {
		return nil, errors.New("operation: NewOutboxDispatch: publisher is required")
	}
	return &OutboxDispatch{publisher: p}, nil
}

var _ DispatchSink = (*OutboxDispatch)(nil)

// Enqueue writes one dispatch task to the outbox within the active
// transaction. It must be called inside the commit transaction so the task is
// durable exactly when the business change is.
func (d *OutboxDispatch) Enqueue(ctx context.Context, task DispatchTask) error {
	if task.EffectKey == "" {
		return errors.New("operation: dispatch task has no effect key")
	}
	err := d.publisher.Publish(ctx, events.DomainEvent{
		ID:         DispatchEventID(task.EffectKey),
		TenantID:   task.TenantID,
		Type:       EventOperationDispatch,
		EntityName: task.Subject.Type,
		RecordID:   task.Subject.ID,
		ActionName: task.StepID,
		Payload:    task.Payload,
	})
	if err != nil {
		return fmt.Errorf("operation: enqueue dispatch task %q: %w", task.EffectKey, err)
	}
	return nil
}
