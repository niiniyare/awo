package idempotency_test

import (
	"encoding/json"
	"testing"

	"awo.so/awo/idempotency"
)

// The fingerprint decides retry-versus-conflict. If it is unstable, every
// legitimate retry reads as a conflict; if it is too loose, a changed request
// is silently answered with the old result. Both are worse than no
// idempotency at all, so the properties are pinned rather than assumed.

// TestFingerprint_StableAcrossMapIterationOrder is the property the whole
// mechanism rests on. Go randomises map iteration deliberately, so hashing
// encoding/json's output of a map would give a different digest per call.
func TestFingerprint_StableAcrossMapIterationOrder(t *testing.T) {
	payload := map[string]any{
		"customer": "acme", "amount": 100.0, "currency": "KES",
		"lines": []any{
			map[string]any{"sku": "A", "qty": 2.0},
			map[string]any{"sku": "B", "qty": 1.0},
		},
		"note": nil, "draft": true,
	}
	want := idempotency.Fingerprint(payload)
	for i := 0; i < 200; i++ {
		if got := idempotency.Fingerprint(payload); got != want {
			t.Fatalf("fingerprint changed between calls on iteration %d: %s != %s — "+
				"map iteration order is leaking into the hash", i, got, want)
		}
	}
}

// TestFingerprint_KeyOrderIrrelevantValueOrderSignificant: an object is a set
// of fields, an array is a sequence. Two invoice lines swapped are a
// different document.
func TestFingerprint_KeyOrderIrrelevantValueOrderSignificant(t *testing.T) {
	a := map[string]any{"x": 1.0, "y": 2.0}
	b := map[string]any{"y": 2.0, "x": 1.0}
	if idempotency.Fingerprint(a) != idempotency.Fingerprint(b) {
		t.Error("key order must not affect the fingerprint")
	}

	first := map[string]any{"lines": []any{"A", "B"}}
	second := map[string]any{"lines": []any{"B", "A"}}
	if idempotency.Fingerprint(first) == idempotency.Fingerprint(second) {
		t.Error("array order must affect the fingerprint: reordered lines are a different request")
	}
}

func TestFingerprint_DetectsEveryKindOfChange(t *testing.T) {
	base := map[string]any{"amount": 100.0, "customer": "acme"}
	baseHash := idempotency.Fingerprint(base)

	for name, changed := range map[string]map[string]any{
		"changed value":           {"amount": 101.0, "customer": "acme"},
		"added field":             {"amount": 100.0, "customer": "acme", "note": "x"},
		"removed field":           {"amount": 100.0},
		"explicit null vs absent": {"amount": 100.0, "customer": "acme", "note": nil},
		"string vs number":        {"amount": "100", "customer": "acme"},
	} {
		if idempotency.Fingerprint(changed) == baseHash {
			t.Errorf("%s was not detected: the request changed but the fingerprint did not", name)
		}
	}
}

// TestFingerprint_NumbersRoundTripIdentically: JSON has one number type, so a
// client sending 100, 100.0 or 1e2 sends the same request. A retry that
// re-encoded its own payload must not read as a conflict.
func TestFingerprint_NumbersRoundTripIdentically(t *testing.T) {
	direct := idempotency.Fingerprint(map[string]any{"amount": 100.0})

	var decoded map[string]any
	if err := json.Unmarshal([]byte(`{"amount": 1e2}`), &decoded); err != nil {
		t.Fatal(err)
	}
	if got := idempotency.Fingerprint(decoded); got != direct {
		t.Errorf("1e2 and 100.0 produced different fingerprints (%s vs %s): a retry that "+
			"re-encoded its payload would be refused as a conflict", got, direct)
	}
}

// TestFingerprint_NilAndEmptyAreDistinct guards a collision that would make
// "no body" and "empty body" interchangeable.
func TestFingerprint_NilAndEmptyAreDistinct(t *testing.T) {
	if idempotency.Fingerprint(nil) == idempotency.Fingerprint(map[string]any{}) {
		t.Error("a nil payload and an empty object must hash differently")
	}
}

func TestFingerprintJSON_MatchesTheDecodedForm(t *testing.T) {
	body := []byte(`{"b": 2, "a": "x"}`)
	reordered := []byte(`{"a":"x","b":2}`)
	if idempotency.FingerprintJSON(body) != idempotency.FingerprintJSON(reordered) {
		t.Error("the same JSON object written with different key order must hash the same")
	}

	var decoded map[string]any
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatal(err)
	}
	if idempotency.FingerprintJSON(body) != idempotency.Fingerprint(decoded) {
		t.Error("FingerprintJSON must agree with Fingerprint on the decoded value, or a " +
			"handler reading bytes and a service reading a map would disagree about the same request")
	}
}

// TestFingerprintJSON_InvalidBodiesStayDistinct: an unparseable body is still
// a request, and two different ones must not be treated as the same.
func TestFingerprintJSON_InvalidBodiesStayDistinct(t *testing.T) {
	if idempotency.FingerprintJSON([]byte("not json")) == idempotency.FingerprintJSON([]byte("also not json")) {
		t.Error("two different unparseable bodies must hash differently")
	}
}
