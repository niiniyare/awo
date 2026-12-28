package flags

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"awo.so/awo/testing/fakecache"
)

// Invalidate exists so that flipping a flag takes effect now rather than
// whenever the cached evaluation happens to expire. It built its delete
// prefix from a different hash than the one the write used:
//
//	write:      "eval:" + hex(sha256(flagKey ‖ tenantID ‖ userID))
//	invalidate: "eval:" + hex(sha256(flagKey)[:4])  as a prefix
//
// sha256(flagKey)[:4] is not a prefix of sha256(flagKey‖tenant‖user), so
// DeletePrefix matched nothing, ever. Invalidate returned nil and cleared
// none of the entries it was called to clear, which is why the defect was
// invisible: both the call and the flag change appeared to succeed, and the
// stale value simply persisted for the rest of the TTL.

func TestInvalidate_ClearsTheKeysIsEnabledWrote(t *testing.T) {
	ctx := context.Background()
	const flagKey = "feature.invoice_approval"

	c := fakecache.New()
	svc := NewService(nil, nil, c)

	// Three evaluations of one flag, as IsEnabled would cache them: two
	// tenants, and two users within the first tenant.
	tenantA, tenantB := uuid.New(), uuid.New()
	userA1, userA2 := uuid.New(), uuid.New()
	cached := []string{
		evalCacheKey(flagKey, tenantA, userA1),
		evalCacheKey(flagKey, tenantA, userA2),
		evalCacheKey(flagKey, tenantB, userA1),
	}
	for _, k := range cached {
		if err := c.Set(ctx, k, true, flagCacheTTL); err != nil {
			t.Fatalf("seed %s: %v", k, err)
		}
	}
	// A second flag's entry must survive: invalidating one flag may not
	// evict the whole namespace.
	otherKey := evalCacheKey("feature.something_else", tenantA, userA1)
	if err := c.Set(ctx, otherKey, true, flagCacheTTL); err != nil {
		t.Fatalf("seed other: %v", err)
	}

	if err := svc.Invalidate(ctx, flagKey); err != nil {
		t.Fatalf("Invalidate: %v", err)
	}

	for _, k := range cached {
		var v bool
		if err := c.Get(ctx, k, &v); err == nil {
			t.Errorf("entry %s survived Invalidate: a flag change would not take "+
				"effect until the %s TTL expired", k, flagCacheTTL)
		}
	}
	var survivor bool
	if err := c.Get(ctx, otherKey, &survivor); err != nil {
		t.Errorf("invalidating %q also evicted another flag's entry: %v", flagKey, err)
	}
}

// TestEvalCacheKey_IsPrefixedByTheInvalidationPrefix states the invariant the
// two functions have to share, so a future change to either one fails here
// rather than silently going back to deleting nothing.
func TestEvalCacheKey_IsPrefixedByTheInvalidationPrefix(t *testing.T) {
	const flagKey = "feature.x"
	prefix := invalidationPrefix(flagKey)
	got := evalCacheKey(flagKey, uuid.New(), uuid.New())

	if len(got) <= len(prefix) || got[:len(prefix)] != prefix {
		t.Errorf("evalCacheKey(%q, ...) = %q, which does not start with the "+
			"invalidation prefix %q — DeletePrefix would match nothing",
			flagKey, got, prefix)
	}
}
