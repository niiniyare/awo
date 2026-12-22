package operation_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"awo.so/awo/platform/operation"
)

type lineItem struct {
	SKU      string          `json:"sku"`
	Quantity int64           `json:"quantity"`
	Price    operation.Money `json:"price"`
}

var (
	keyTotal = operation.Key[operation.Money]("demo.producer.total")
	keyLines = operation.Key[[]lineItem]("demo.producer.lines")
	keyName  = operation.Key[string]("demo.producer.name")
)

func TestFacts_PutAndGetRoundTrip(t *testing.T) {
	out := operation.NewOutput()
	want := operation.Money{Minor: 125_00, Currency: "KES"}
	if err := operation.PutFact(out, keyTotal, want); err != nil {
		t.Fatalf("PutFact: %v", err)
	}

	facts := operation.NewFacts(out)
	got, err := operation.GetFact(facts, keyTotal)
	if err != nil {
		t.Fatalf("GetFact: %v", err)
	}
	if got != want {
		t.Fatalf("round trip: got %+v want %+v", got, want)
	}
}

func TestFacts_MissingFactIsAnError_NotAZeroValue(t *testing.T) {
	facts := operation.NewFacts(nil)
	got, err := operation.GetFact(facts, keyTotal)
	if err == nil {
		t.Fatalf("reading an absent fact returned %+v and no error; a step would silently treat it as empty", got)
	}
	if !strings.Contains(err.Error(), "not present") {
		t.Fatalf("error does not say the fact is absent: %v", err)
	}
}

func TestFacts_TypeMismatchIsAnExplicitError(t *testing.T) {
	// A producer wrote a string where the consumer's typed key expects an
	// object. The old design type-asserted and panicked on resume.
	out := operation.NewOutput()
	if err := operation.PutFact(out, keyName, "not money"); err != nil {
		t.Fatalf("PutFact: %v", err)
	}
	facts := operation.NewFacts(out)

	mistyped := operation.Key[operation.Money]("demo.producer.name")
	if _, err := operation.GetFact(facts, mistyped); err == nil {
		t.Fatal("decoding a string fact as a struct succeeded; a type mismatch must be an error")
	} else if !strings.Contains(err.Error(), "demo.producer.name") {
		t.Fatalf("error does not name the fact: %v", err)
	}
}

func TestFacts_WithDoesNotMutateTheReceiver(t *testing.T) {
	base := operation.NewFacts(nil)
	out := operation.NewOutput()
	if err := operation.PutFact(out, keyName, "first"); err != nil {
		t.Fatalf("PutFact: %v", err)
	}

	derived := base.With(out)
	if base.Len() != 0 {
		t.Fatalf("With mutated the receiver: it now holds %d fact(s)", base.Len())
	}
	if derived.Len() != 1 {
		t.Fatalf("derived facts hold %d, want 1", derived.Len())
	}
}

func TestFacts_NewFactsCopiesTheSourceMap(t *testing.T) {
	src := map[string]json.RawMessage{"demo.producer.name": json.RawMessage(`"first"`)}
	facts := operation.NewFacts(src)

	// Mutating the caller's map must not reach into the Facts value: the
	// whole point of the type is that a step cannot change shared state.
	src["demo.producer.name"] = json.RawMessage(`"second"`)

	got, err := operation.GetFact(facts, keyName)
	if err != nil {
		t.Fatalf("GetFact: %v", err)
	}
	if got != "first" {
		t.Fatalf("Facts observed a later mutation of the source map: %q", got)
	}
}

func TestFacts_NamesAreSorted(t *testing.T) {
	out := operation.NewOutput()
	mustPut(t, out, keyName, "x")
	mustPut(t, out, keyTotal, operation.Money{Minor: 1, Currency: "KES"})
	mustPut(t, out, keyLines, []lineItem{{SKU: "A"}})

	names := operation.NewFacts(out).Names()
	if !slices.IsSorted(names) {
		t.Fatalf("Names() is not sorted: %v", names)
	}
}

func TestFacts_SliceFactRoundTrips(t *testing.T) {
	out := operation.NewOutput()
	want := []lineItem{
		{SKU: "A", Quantity: 2, Price: operation.Money{Minor: 500, Currency: "KES"}},
		{SKU: "B", Quantity: 1, Price: operation.Money{Minor: 125, Currency: "KES"}},
	}
	mustPut(t, out, keyLines, want)

	got, err := operation.GetFact(operation.NewFacts(out), keyLines)
	if err != nil {
		t.Fatalf("GetFact: %v", err)
	}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("slice fact: got %+v want %+v", got, want)
	}
}

func mustPut[T any](t *testing.T, o operation.Output, k operation.Key[T], v T) {
	t.Helper()
	if err := operation.PutFact(o, k, v); err != nil {
		t.Fatalf("PutFact %s: %v", string(k), err)
	}
}

func TestDigest_IsStableAndSensitive(t *testing.T) {
	type subject struct {
		Amount   int64  `json:"amount"`
		Currency string `json:"currency"`
	}
	a, err := operation.Digest(subject{75_000, "KES"})
	if err != nil {
		t.Fatalf("Digest: %v", err)
	}
	again, err := operation.Digest(subject{75_000, "KES"})
	if err != nil {
		t.Fatalf("Digest: %v", err)
	}
	if a != again {
		t.Fatal("the same subject produced two different digests")
	}

	changed, err := operation.Digest(subject{75_001, "KES"})
	if err != nil {
		t.Fatalf("Digest: %v", err)
	}
	if a == changed {
		t.Fatal("changing the amount did not change the digest; an approval would still apply")
	}
}

func TestHash_TextRoundTrip(t *testing.T) {
	h, err := operation.Digest("anything")
	if err != nil {
		t.Fatalf("Digest: %v", err)
	}
	text, err := h.MarshalText()
	if err != nil {
		t.Fatalf("MarshalText: %v", err)
	}
	var back operation.Hash
	if err := back.UnmarshalText(text); err != nil {
		t.Fatalf("UnmarshalText: %v", err)
	}
	if back != h {
		t.Fatalf("digest round trip: %s != %s", back, h)
	}
}
