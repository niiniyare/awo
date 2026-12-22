package audit

import (
	"context"
	"errors"
	"testing"
)

type failingWriter struct{ err error }

func (w failingWriter) Write(context.Context, AuditRecord) error { return w.err }

// TestApply_PropagatesForEveryCategory is the whole of ADR-027's failure
// contract. Under ADR-017 only ADMIN and SECURITY propagated, and entity CRUD
// defaults to CategoryData — so the category that mattered most in practice
// was the one that let a mutation commit unrecorded.
func TestApply_PropagatesForEveryCategory(t *testing.T) {
	t.Parallel()

	want := errors.New("audit table unavailable")
	for _, cat := range []EventCategory{
		CategoryAdmin, CategorySecurity, CategoryData, CategoryAuth,
		CategoryAccess, CategoryWorkflow, CategorySystem, CategoryOutbound,
	} {
		t.Run(string(cat), func(t *testing.T) {
			err := Apply(context.Background(), failingWriter{err: want}, AuditRecord{EventCategory: cat})
			if !errors.Is(err, want) {
				t.Errorf("Apply with category %q returned %v, want the writer error — "+
					"a suppressed audit failure leaves the mutation committed and unrecorded", cat, err)
			}
		})
	}
}

func TestApply_ReturnsNilWhenTheWriteSucceeds(t *testing.T) {
	t.Parallel()

	if err := Apply(context.Background(), failingWriter{err: nil}, AuditRecord{EventCategory: CategoryData}); err != nil {
		t.Errorf("Apply = %v, want nil when the write succeeds", err)
	}
}
