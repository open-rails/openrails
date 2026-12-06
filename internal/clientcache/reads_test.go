package clientcache

import (
	"context"
	"encoding/json"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/sdktransport"
)

func TestReadsCachesAndForgetsMerchant(t *testing.T) {
	mid := billing.MerchantID(uuid.New())
	var fetches atomic.Int32
	r, refused, err := New(OverHTTP, nil, 0, func(_ context.Context, merchant billing.MerchantID, route string, _ url.Values) ([]byte, error) {
		if merchant != mid || route != sdktransport.RoutePrices {
			t.Fatalf("unexpected fetch (%s, %s)", merchant, route)
		}
		fetches.Add(1)
		return json.Marshal(billing.ListPage[billing.Price]{Items: []billing.Price{}})
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer r.Close()
	if len(refused) != 0 {
		t.Fatalf("unexpected refusals: %v", refused)
	}

	live := func(context.Context, url.Values) (billing.ListPage[billing.Price], error) {
		t.Fatal("live should not be called while cached")
		return billing.ListPage[billing.Price]{}, nil
	}

	if _, err := CachedRead(t.Context(), r, mid, billing.ReadCatalog, sdktransport.RoutePrices, billing.PriceListParams{}, false, nil, live); err != nil {
		t.Fatalf("first CachedRead: %v", err)
	}
	if _, err := CachedRead(t.Context(), r, mid, billing.ReadCatalog, sdktransport.RoutePrices, billing.PriceListParams{}, false, nil, live); err != nil {
		t.Fatalf("second CachedRead: %v", err)
	}
	if got := fetches.Load(); got != 1 {
		t.Fatalf("fetches = %d, want 1", got)
	}

	r.Forget(mid)
	if _, err := CachedRead(t.Context(), r, mid, billing.ReadCatalog, sdktransport.RoutePrices, billing.PriceListParams{}, false, nil, live); err != nil {
		t.Fatalf("post-forget CachedRead: %v", err)
	}
	if got := fetches.Load(); got != 2 {
		t.Fatalf("fetches after Forget = %d, want 2", got)
	}
}

func TestReadPoliciesRefusesInvalidOverrides(t *testing.T) {
	r, refused, err := New(OverHTTP, billing.ReadCache{
		billing.Read("unknown"): {RefreshAfter: time.Second, MaxStale: 2 * time.Second},
		billing.ReadCatalog:     {RefreshAfter: time.Minute, MaxStale: time.Second},
	}, 0, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer r.Close()
	if len(refused) != 2 {
		t.Fatalf("refused = %d, want 2: %v", len(refused), refused)
	}
}
