package manage

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/merchant"
)

func TestPublicPricingCacheHitIsolationTTLAndValueCopySharing(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	svc := New(nil, Deps{})
	svc.publicPricing.now = func() time.Time { return now }

	mid := billing.MerchantID(uuid.New())
	orig := &billing.PublicPricingTable{
		MerchantSlug: "acme",
		MerchantName: "Acme Corp",
		Products: []billing.PublicPricingProduct{
			{
				Key:          "pro",
				DisplayName:  "Pro",
				Entitlements: []string{"ent.pro"},
				Prices:       []billing.PublicPricingPrice{{Key: "pro_monthly"}},
			},
		},
	}
	svc.publicPricing.set(mid, "acme", orig)

	// GetPublicPricing serves from cache without requiring a DB handle.
	got, err := svc.GetPublicPricing(merchant.WithID(t.Context(), mid), "acme")
	if err != nil {
		t.Fatalf("GetPublicPricing cache hit failed: %v", err)
	}
	if got.MerchantName != "Acme Corp" || len(got.Products) != 1 || got.Products[0].Key != "pro" {
		t.Fatalf("unexpected cached table: %+v", got)
	}

	// Mutating the returned copy must not corrupt the cached entry.
	got.Products[0].Key = "mutated"
	got.Products[0].Entitlements[0] = "mutated"
	got2, err := svc.GetPublicPricing(merchant.WithID(t.Context(), mid), "acme")
	if err != nil {
		t.Fatalf("second GetPublicPricing cache hit failed: %v", err)
	}
	if got2.Products[0].Key != "pro" || got2.Products[0].Entitlements[0] != "ent.pro" {
		t.Fatalf("cache was mutated by caller: %+v", got2.Products[0])
	}

	// Value copies (as catalogMutation creates via `scoped := *s`) share the
	// same underlying pointer cache and invalidations propagate immediately.
	scoped := *svc
	scoped.InvalidatePublicPricing(mid)
	if _, ok := svc.publicPricing.get(mid, "acme"); ok {
		t.Fatal("expected cache miss after InvalidatePublicPricing on value copy")
	}

	// TTL expiry drops entry.
	svc.publicPricing.set(mid, "acme", orig)
	now = now.Add(publicPricingCacheTTL)
	if _, ok := svc.publicPricing.get(mid, "acme"); ok {
		t.Fatal("expected cache miss after TTL expiry")
	}
}
