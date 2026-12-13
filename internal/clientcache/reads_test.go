package clientcache

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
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

func TestProductsMalformedBatchDoesNotPoisonValidReads(t *testing.T) {
	mid := billing.MerchantID(uuid.New())
	validID := billing.ProductID(uuid.New())
	validProduct := billing.Product{
		ID:          validID,
		Key:         "pro",
		DisplayName: "Pro",
		CreatedAt:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}

	r, refused, err := New(OverHTTP, nil, 0, func(_ context.Context, merchant billing.MerchantID, route string, q url.Values) ([]byte, error) {
		if merchant != mid || route != sdktransport.RouteProducts {
			t.Fatalf("unexpected fetch (%s, %s)", merchant, route)
		}
		if rawIDs := q.Get("ids"); rawIDs != "" {
			for _, part := range strings.Split(rawIDs, ",") {
				if part == "" {
					return nil, &billing.StatusError{
						Status: http.StatusBadRequest,
						ErrorDetails: billing.ErrorDetails{
							Type:    billing.ErrorTypeInvalidRequest,
							Code:    billing.CodeInvalidParam,
							Message: "ids contains an empty product id",
						},
					}
				}
			}
			return json.Marshal(billing.ListPage[billing.Product]{Items: []billing.Product{validProduct}})
		}
		if keys := q["keys"]; len(keys) > 0 {
			var expanded []string
			for _, raw := range keys {
				expanded = append(expanded, strings.Split(raw, ",")...)
			}
			for _, k := range expanded {
				if strings.TrimSpace(k) == "" || k == "forbidden-key" {
					return nil, &billing.StatusError{
						Status: http.StatusBadRequest,
						ErrorDetails: billing.ErrorDetails{
							Type:    billing.ErrorTypeInvalidRequest,
							Code:    billing.CodeInvalidParam,
							Message: "invalid product key",
						},
					}
				}
			}
			if slices.Contains(expanded, "pro") {
				return json.Marshal(billing.ListPage[billing.Product]{Items: []billing.Product{validProduct}})
			}
		}
		return json.Marshal(billing.ListPage[billing.Product]{Items: []billing.Product{}})
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer r.Close()
	if len(refused) != 0 {
		t.Fatalf("unexpected refusals: %v", refused)
	}

	live := func(context.Context, url.Values) (billing.ListPage[billing.Product], error) {
		t.Fatal("live should not be called when cache is enabled")
		return billing.ListPage[billing.Product]{}, nil
	}

	// 1. {validID, zeroID} returns HTTP 400 and must NOT poison validID.
	_, err = Products(t.Context(), r, mid, billing.ProductListParams{
		IDs: []billing.ProductID{validID, {}},
	}, false, nil, live)
	var statusErr *billing.StatusError
	if !errors.As(err, &statusErr) || statusErr.Status != http.StatusBadRequest {
		t.Fatalf("malformed IDs batch err = %v, want 400 StatusError", err)
	}

	got, err := Products(t.Context(), r, mid, billing.ProductListParams{
		IDs: []billing.ProductID{validID},
	}, false, nil, live)
	if err != nil {
		t.Fatalf("valid IDs batch after malformed batch failed: %v", err)
	}
	if len(got.Items) != 1 || got.Items[0].ID != validID {
		t.Fatalf("got items = %+v, want [%s]", got.Items, validID)
	}

	// 2. Keys batch containing an empty key returns 400 and must NOT poison "pro".
	_, err = Products(t.Context(), r, mid, billing.ProductListParams{
		Keys: []string{"pro", ""},
	}, false, nil, live)
	statusErr = nil
	if !errors.As(err, &statusErr) || statusErr.Status != http.StatusBadRequest {
		t.Fatalf("empty key batch err = %v, want 400 StatusError", err)
	}

	// 3. Keys batch with non-empty values that still triggers a request-wide 4xx
	// inside loadProducts must NOT poison individual item keys ("pro").
	_, err = Products(t.Context(), r, mid, billing.ProductListParams{
		Keys: []string{"pro", "forbidden-key"},
	}, false, nil, live)
	statusErr = nil
	if !errors.As(err, &statusErr) || statusErr.Status != http.StatusBadRequest {
		t.Fatalf("server-refused keys batch err = %v, want 400 StatusError", err)
	}

	got, err = Products(t.Context(), r, mid, billing.ProductListParams{
		Keys: []string{"pro"},
	}, false, nil, live)
	if err != nil {
		t.Fatalf("valid keys batch after 4xx batch failed: %v", err)
	}
	if len(got.Items) != 1 || got.Items[0].Key != "pro" {
		t.Fatalf("got items = %+v, want [pro]", got.Items)
	}
}
