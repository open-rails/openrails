package merchants

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchantdocs"
)

func TestMerchantCacheTTLAndInvalidation(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	svc := &Service{}
	svc.cache.now = func() time.Time { return now }

	mid := billing.MerchantID(uuid.New())
	paired := billing.MerchantID(uuid.New())
	svc.cache.setDirectory(mid, directoryCacheEntry{
		active:   true,
		env:      billing.MerchantEnvironmentTest,
		pairedID: &paired,
	})
	svc.cache.setIdentities(mid, []gen.BillingPsp{{ID: uuid.New(), Key: "stripe-main", Rail: "stripe"}}, nil)

	entry, ok := svc.cache.getDirectory(mid)
	if !ok || !entry.active || entry.env != billing.MerchantEnvironmentTest || entry.pairedID == nil || *entry.pairedID != paired {
		t.Fatalf("unexpected directory cache hit: ok=%v entry=%+v", ok, entry)
	}
	psps, _, ok := svc.cache.getIdentities(mid)
	if !ok || len(psps) != 1 || psps[0].Key != "stripe-main" {
		t.Fatalf("unexpected identities cache hit: ok=%v psps=%+v", ok, psps)
	}

	// Still valid just before TTL expires.
	now = now.Add(merchantCacheTTL - time.Millisecond)
	if _, ok := svc.cache.getDirectory(mid); !ok {
		t.Fatal("expected directory cache hit before TTL expiry")
	}
	if _, _, ok := svc.cache.getIdentities(mid); !ok {
		t.Fatal("expected identities cache hit before TTL expiry")
	}

	// Expired at TTL boundary.
	now = now.Add(time.Millisecond)
	if _, ok := svc.cache.getDirectory(mid); ok {
		t.Fatal("expected directory cache miss after TTL expiry")
	}
	if _, _, ok := svc.cache.getIdentities(mid); ok {
		t.Fatal("expected identities cache miss after TTL expiry")
	}

	// Re-populate and verify explicit invalidation drops both maps.
	svc.cache.setDirectory(mid, directoryCacheEntry{active: true, env: billing.MerchantEnvironmentLive})
	svc.cache.setIdentities(mid, []gen.BillingPsp{{ID: uuid.New(), Key: "nmi-main", Rail: "nmi"}}, nil)
	svc.InvalidateCache(mid)
	if _, ok := svc.cache.getDirectory(mid); ok {
		t.Fatal("expected directory cache miss after InvalidateCache")
	}
	if _, _, ok := svc.cache.getIdentities(mid); ok {
		t.Fatal("expected identities cache miss after InvalidateCache")
	}
}

func TestLoadCachedUsesRequestJoinedSnapshot(t *testing.T) {
	// Even with nil pool/config (which would error on any DB fallback),
	// loadCached serves from the request-scoped joined snapshot attached by
	// PublicPSPs / ArmedPSPs.
	svc := &Service{}
	mid := billing.MerchantID(uuid.New())
	pspID := uuid.New()
	snap := joined{
		set: merchantdocs.Set{},
		psps: []PSPScope{
			{ID: pspID, Key: "stripe-main", Rail: string(models.RailStripe), AccountID: "acct_123", Declared: true},
		},
	}
	ctx := withJoinedSnapshot(context.Background(), mid, snap)
	got, err := svc.loadCached(ctx, mid)
	if err != nil {
		t.Fatalf("loadCached with snapshot returned error: %v", err)
	}
	if len(got.psps) != 1 || got.psps[0].ID != pspID {
		t.Fatalf("unexpected snapshot result: %+v", got.psps)
	}
	// A different merchant ID must NOT reuse the snapshot.
	if _, ok := joinedFromContext(ctx, billing.MerchantID(uuid.New())); ok {
		t.Fatal("snapshot leaked across merchant IDs")
	}
}
