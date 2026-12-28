# Naming Series Specification

**Classification:** Specification — Tier 1
**Owner:** `07-naming/NAMING_SERIES_SPEC.md`
**Status:** Frozen at v1.0
**Package:** `awo.so/awo/naming`

---

## Purpose

This document specifies the naming series subsystem: pattern syntax, token semantics, counter key derivation, allocation protocol, and tenant override behavior.

---

## 1. What Is a Naming Series

A naming series produces human-readable, unique, sequential identifiers for entity records. Examples:

```
INV-2026-00042      (Invoice #42 of 2026)
ORD-07-2026-000001  (Order #1 of July 2026)
PO-2026-00001       (Purchase Order #1 of 2026)
```

The value is `NULL` on record creation and assigned by an `AfterCreateHook` within the same transaction.

---

## 2. Field Declaration

```go
{
    Name:   "number",
    Type:   def.FieldTypeNamingSeries,
    Series: "INV-{YYYY}-{SEQ:5}",
    Label:  "Invoice Number",
}
```

The `Series` field contains the pattern string. The pattern is validated at compile time by `naming.Validate(pattern)`.

---

## 3. Pattern Syntax

A pattern is a string containing literal text interspersed with tokens enclosed in `{}`.

### Tokens

| Token | Description | Example output |
|-------|-------------|----------------|
| `{YYYY}` | 4-digit calendar year | `2026` |
| `{MM}` | 2-digit month (01–12) | `07` |
| `{DD}` | 2-digit day (01–31) | `20` |
| `{SEQ:N}` | Zero-padded sequence counter, N digits | `{SEQ:5}` → `00042` |

### Rules

- At least one `{SEQ:N}` token MUST appear in every pattern.
- N in `{SEQ:N}` MUST be between 1 and 9.
- Patterns are case-sensitive: `{YYYY}` is correct; `{yyyy}` is invalid.
- Literal text may contain any printable ASCII character except `{` and `}`.

### Valid Pattern Examples

```
INV-{YYYY}-{SEQ:5}          → INV-2026-00042
ORD-{MM}-{YYYY}-{SEQ:6}     → ORD-07-2026-000001
{YYYY}/{MM}/{SEQ:4}         → 2026/07/0042
PO{YYYY}{SEQ:6}             → PO202600001
```

### Invalid Pattern Examples

```
INV-2026-00042              (no {SEQ} token)
INV-{YYYY}-{SEQ:10}        ({SEQ} N > 9)
INV-{yyyy}-{SEQ:5}         (lowercase token)
INV-{YYYY}-{seq:5}         (lowercase token)
```

---

## 4. Counter Key Derivation

The counter is stored in Redis as an integer. The key uniquely identifies one counter for one tenant and one time period.

```
naming:{pattern_hash}:{tenant_id}:{period}
```

Where:
- `pattern_hash` = SHA-256 hex of the `Series` string, truncated to 16 characters
- `tenant_id` = UUID of the owning tenant
- `period` = derived from the reset token:
  - Pattern contains `{MM}` → `{YYYY}-{MM}` (monthly reset)
  - Pattern contains `{YYYY}` but not `{MM}` → `{YYYY}` (yearly reset)
  - Pattern contains neither → `global` (never resets)

**Example keys:**
```
naming:a3f1b2c4d5e6f7a8:550e8400-e29b-41d4-a716-446655440000:2026-07
naming:b4c5d6e7f8a9b0c1:550e8400-e29b-41d4-a716-446655440000:2026
```

---

## 5. Allocation Protocol

The `NamingSeriesService.Allocate()` method is called from an `AfterCreateHook` within the entity transaction:

```go
type AllocateInput struct {
    Pattern  string
    TenantID uuid.UUID
    Now      time.Time   // wall clock at allocation time; use ActionRuntime.Clock()
}

func (s *NamingSeriesService) Allocate(ctx context.Context, input AllocateInput) (string, error)
```

**Atomicity:** Uses Redis `INCR {key}` — atomic, returns the new counter value. No race condition between concurrent allocations.

**Transaction behavior:** The allocation happens in the `AfterCreateHook` stage (inside the entity's PostgreSQL transaction). If the PostgreSQL transaction rolls back, the Redis counter is NOT rolled back — counter values are consumed regardless of entity persistence. This means sequence numbers may have gaps. This is acceptable. Gaps are preferable to duplicate numbers.

**Failure semantics:** If Redis is unavailable during `Allocate`, the hook returns an error, causing the entire entity transaction to roll back. The entity record is not created. This is the correct behavior — an entity record without a series number violates the naming invariant.

### 5.1 Naming-series identifiers are not fiscal document numbers

Added during K0 closure, because the two were being conflated and the
difference decides whether gaps are a defect or not.

**Naming-series identifier (what this spec describes).** A human-readable
handle for a record — `EXP-0042`, `SO-2026-0117`. Its only hard requirements
are uniqueness within its counter scope and monotonicity. **Gaps are
expected and acceptable**, exactly as §5 and `NAMING_SERIES_EXAMPLES.md` §
"Gaps in Sequences" already state, and that decision stands: a gap costs
nothing, a duplicate corrupts the record set. Redis `INCR` is the right
mechanism for this and does not need replacing.

**Official fiscal or statutory document number.** A number a tax authority or
statute requires to be issued in an unbroken sequence per legal entity and
period — the VAT-style sequential invoice number many jurisdictions mandate,
and in this project's first application the KRA eTIMS invoice number. Here a
gap is not cosmetic: it is the shape of a deleted or suppressed invoice, and
an auditor is entitled to ask what was in it. This kind of number has
different requirements and must not be served by the Redis counter.

The two are **different capabilities on the same entity**. An invoice can
legitimately carry both: an internal handle allocated at draft creation, and a
fiscal number allocated at submit. Nothing in the framework provides the
second today.

### 5.2 Lifecycle of a fiscal number (specification, not yet implemented)

Recorded before implementation so the legal and audit consequences are
settled first, rather than discovered after rows exist.

| Point | Behaviour | Why |
|---|---|---|
| Draft creation | **No fiscal number.** The internal naming-series identifier may be allocated here. | A draft is not a document; numbering it would consume a legal sequence position for something that may never exist. |
| Submit / post | Allocate, inside the same transaction as the state change. | The number must be assigned exactly when the document becomes legally issued, and must commit or roll back with it. |
| Rollback of submit | No number consumed. | Requires a counter that participates in the PostgreSQL transaction — Redis `INCR` cannot, which is the whole reason this needs a different mechanism. |
| Cancellation / void | **Number is retained, never reused, never deleted.** The document is marked cancelled and remains in the sequence. | A cancelled invoice is part of the audit trail. Reusing or removing its number produces either a duplicate or a gap, both of which an auditor reads as concealment. |
| Amendment | New document, new number, referencing the original — never an edit in place. | Documents are immutable once issued (see the Transaction and Document profiles). |
| Period or entity rollover | New counter scope, restarting as the jurisdiction requires. | Sequences are per legal entity and period, not global. |

**Implementation consequence.** A gap-free fiscal number requires a
PostgreSQL-backed counter row incremented inside the mutation transaction —
proposed as K1-1. Its scope is deliberately narrow:

- It is an **additional, opt-in capability for entities that legally need
  it**, not a replacement for the Redis naming-series counter.
- It must not be applied to ordinary naming series, where it would trade a
  harmless gap for lock contention on a single row under concurrent
  allocation.
- It serialises allocation within a counter scope. That is acceptable for
  invoice issuance rates and unacceptable as a general-purpose identifier
  mechanism, which is the second reason the two stay separate.

**Known code/design divergence.** §5 above says allocation happens in an
`AfterCreateHook`. The implementation allocates in the pre-persist stage
(`runtime.Pipeline.RunBeforeCreate`, stage 1b), now inside the create
transaction, with `CreateBatch` deferring to `Pipeline.AllocateNamingSeries`
within its flush. The failure semantics §5 describes — allocator unavailable
means the mutation fails rather than persisting an unnumbered record — are
implemented as specified. The stage name in §5 is stale; the guarantees are
not.

---

## 6. Tenant Override

When a field has `TenantOverridable: true`:

```go
{
    Name:             "number",
    Type:             def.FieldTypeNamingSeries,
    Series:           "INV-{YYYY}-{SEQ:5}",
    TenantOverridable: true,
}
```

A tenant administrator may configure a custom prefix via the Settings module. The override replaces the literal prefix of the pattern while keeping the token structure.

Example: Default pattern `INV-{YYYY}-{SEQ:5}`, tenant override prefix `ACME-INV` → produces `ACME-INV-2026-00042`.

The override is stored in the Settings module under key `naming_series_prefix:{entity_name}:{field_name}`.

---

## 7. Preview and Validation

```go
// Preview returns what the next allocation would look like without
// actually incrementing the counter.
func (s *NamingSeriesService) Preview(pattern string, now time.Time, tenantID uuid.UUID) (string, error)

// Validate checks that a pattern is syntactically valid.
// Returns a non-nil error with a descriptive message on failure.
func (s *NamingSeriesService) Validate(pattern string) error
```

---

## 8. Implementation in an AfterCreateHook

```go
type InvoiceNumberAssigner struct {
    Naming *naming.NamingSeriesService
}

func (h *InvoiceNumberAssigner) AfterCreate(ctx context.Context, rec *def.EntityRecord) error {
    value, err := h.Naming.Allocate(ctx, naming.AllocateInput{
        Pattern:  "INV-{YYYY}-{SEQ:5}",
        TenantID: rec.TenantID,
        Now:      time.Now(),  // use ActionRuntime.Clock() in action handlers
    })
    if err != nil {
        return fmt.Errorf("InvoiceNumberAssigner.AfterCreate: %w", err)
    }
    rec.Set("number", value)
    // The runtime will UPDATE the persisted record with the assigned number
    // within the open transaction
    return nil
}
```

---

## References

- `awo/naming/service.go` — NamingSeriesService implementation
- [`07-naming/NAMING_SERIES_EXAMPLES.md`](NAMING_SERIES_EXAMPLES.md) — More examples
- [`02-pipeline/HOOK_CONTRACT.md`](../02-pipeline/HOOK_CONTRACT.md) — AfterCreateHook interface
