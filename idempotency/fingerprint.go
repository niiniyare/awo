package idempotency

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// Fingerprint returns a stable hash of a request payload, used to tell a
// genuine retry from a different request reusing the same key.
//
// # Canonicalization rules
//
// The hash is taken over a canonical rendering, not over the raw bytes,
// because two encodings of the same request must agree:
//
//  1. Object keys are sorted lexicographically. Go's map iteration order is
//     deliberately randomised, so hashing encoding/json's output of a
//     map[string]any would give a different digest on each call and every
//     retry would read as a conflict. This is the rule the whole mechanism
//     rests on.
//  2. Arrays keep their order. Order is meaningful in a request — two
//     invoice lines swapped are a different document.
//  3. Numbers render through strconv.FormatFloat with 'g' and -1 precision,
//     the shortest form that round-trips. JSON has one number type, so 1,
//     1.0 and 1e0 arrive identically and must hash identically.
//  4. Strings are JSON-quoted, so a value containing the separator cannot
//     be confused with structure.
//  5. nil renders as null and is distinct from an absent key: omitting a
//     field and explicitly clearing it are different requests.
//  6. Types are prefixed, so the string "1" and the number 1 cannot collide.
//
// # What is excluded
//
// Only what the caller passes in. Transport metadata — headers, the
// idempotency key itself, request IDs, timestamps, the client's address —
// must never be included: they differ on every retry, which is precisely
// when the fingerprint has to match. The key is part of [Identity], not of
// the payload it identifies.
func Fingerprint(payload map[string]any) string {
	h := sha256.New()
	var b strings.Builder
	writeCanonical(&b, payload)
	h.Write([]byte(b.String()))
	return hex.EncodeToString(h.Sum(nil))
}

// FingerprintJSON canonicalizes a raw JSON body. It exists for callers
// holding bytes rather than a decoded map — a custom action's request body,
// for instance. Invalid JSON falls back to hashing the exact bytes: an
// unparseable body is still a request, and two different unparseable bodies
// must not be treated as the same one.
func FingerprintJSON(body []byte) string {
	if len(body) == 0 {
		return Fingerprint(nil)
	}
	var decoded any
	if err := json.Unmarshal(body, &decoded); err != nil {
		h := sha256.Sum256(append([]byte("raw:"), body...))
		return hex.EncodeToString(h[:])
	}
	h := sha256.New()
	var b strings.Builder
	writeCanonicalValue(&b, decoded)
	h.Write([]byte(b.String()))
	return hex.EncodeToString(h.Sum(nil))
}

func writeCanonical(b *strings.Builder, m map[string]any) {
	if m == nil {
		b.WriteString("null")
		return
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	b.WriteString("o{")
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		writeQuoted(b, k)
		b.WriteByte(':')
		writeCanonicalValue(b, m[k])
	}
	b.WriteByte('}')
}

func writeCanonicalValue(b *strings.Builder, v any) {
	switch t := v.(type) {
	case nil:
		b.WriteString("null")
	case map[string]any:
		writeCanonical(b, t)
	case []any:
		b.WriteString("a[")
		for i, item := range t {
			if i > 0 {
				b.WriteByte(',')
			}
			writeCanonicalValue(b, item)
		}
		b.WriteByte(']')
	case string:
		b.WriteString("s")
		writeQuoted(b, t)
	case bool:
		b.WriteString("b")
		b.WriteString(strconv.FormatBool(t))
	case float64:
		b.WriteString("n")
		b.WriteString(strconv.FormatFloat(t, 'g', -1, 64))
	case float32:
		b.WriteString("n")
		b.WriteString(strconv.FormatFloat(float64(t), 'g', -1, 64))
	case int:
		b.WriteString("n")
		b.WriteString(strconv.FormatFloat(float64(t), 'g', -1, 64))
	case int32:
		b.WriteString("n")
		b.WriteString(strconv.FormatFloat(float64(t), 'g', -1, 64))
	case int64:
		b.WriteString("n")
		b.WriteString(strconv.FormatFloat(float64(t), 'g', -1, 64))
	default:
		// Anything else (time.Time, uuid.UUID, decimal, a typed struct)
		// renders through its JSON form, which is what the wire carries
		// anyway. Prefixed with its Go type so two types with the same JSON
		// rendering cannot silently collide.
		encoded, err := json.Marshal(t)
		if err != nil {
			fmt.Fprintf(b, "x<%T:unencodable>", t)
			return
		}
		fmt.Fprintf(b, "x<%T>", t)
		b.Write(encoded)
	}
}

func writeQuoted(b *strings.Builder, s string) {
	encoded, err := json.Marshal(s)
	if err != nil { // unreachable for a string
		b.WriteString(strconv.Quote(s))
		return
	}
	b.Write(encoded)
}
