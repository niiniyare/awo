package handler

import (
	"errors"
	"testing"

	"awo.so/awo/runtime"
)

// takeExpectedRowVersion is the gate that makes row_version mandatory on the
// API. The whole mechanism rests on it: if a missing field defaulted to "no
// check", every caller that forgot it would silently get last-write-wins
// back, which is the behaviour row_version exists to remove. These cover the
// gate directly rather than through HTTP, because it is a pure function and
// that is where the decision actually lives.

func TestTakeExpectedRowVersion_MissingIsRefused(t *testing.T) {
	_, err := takeExpectedRowVersion(map[string]any{"status": "submitted"})

	var ve *runtime.ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("expected a ValidationError, got %v", err)
	}
	if _, named := ve.Fields[rowVersionField]; !named {
		t.Errorf("the error must name %q so the caller knows what to send; got %v", rowVersionField, ve.Fields)
	}
}

func TestTakeExpectedRowVersion_AcceptsJSONNumberAndRemovesIt(t *testing.T) {
	// encoding/json decodes every number into float64, which is what a real
	// request body produces.
	body := map[string]any{"status": "submitted", rowVersionField: float64(7)}

	got, err := takeExpectedRowVersion(body)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got == nil || *got != 7 {
		t.Fatalf("expected 7, got %v", got)
	}
	if _, still := body[rowVersionField]; still {
		t.Error("row_version must be removed from the patch: it is framework-managed, " +
			"so leaving it in would be refused by the repository as an unwritable field")
	}
	if body["status"] != "submitted" {
		t.Error("other fields must survive untouched")
	}
}

func TestTakeExpectedRowVersion_RejectsBadValues(t *testing.T) {
	for name, raw := range map[string]any{
		"string":     "7",
		"fractional": float64(1.5),
		"zero":       float64(0),
		"negative":   float64(-3),
		"null":       nil,
		"object":     map[string]any{},
		"bool":       true,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := takeExpectedRowVersion(map[string]any{rowVersionField: raw}); err == nil {
				t.Errorf("%v must be refused, not coerced", raw)
			}
		})
	}
}
