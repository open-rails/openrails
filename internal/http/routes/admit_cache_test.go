package routes

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	httprequest "github.com/open-rails/openrails/internal/http/request"
)

func TestAdmitCacheLRUTTLAndInvalidation(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	cache := newAdmitCache(2, 5*time.Minute)
	cache.now = func() time.Time { return now }

	m1 := billing.MerchantID(uuid.New())
	m2 := billing.MerchantID(uuid.New())
	k1 := admitKey{merchantID: m1, customerID: billing.CustomerID(uuid.New()), issuer: "iss1", signedIn: true}
	k2 := admitKey{merchantID: m1, customerID: billing.CustomerID(uuid.New()), issuer: "iss1", signedIn: true}
	k3 := admitKey{merchantID: m2, customerID: billing.CustomerID(uuid.New()), issuer: "iss2", signedIn: true}

	cache.Add(k1)
	cache.Add(k2)
	// Touch k1 so k2 becomes least-recently used.
	if !cache.Has(k1) {
		t.Fatal("expected k1 hit")
	}
	cache.Add(k3)
	if cache.Has(k2) {
		t.Fatal("expected k2 evicted by LRU bound")
	}
	if !cache.Has(k1) || !cache.Has(k3) {
		t.Fatal("expected k1 and k3 present")
	}

	// Different issuer or signedIn value must miss.
	diffIssuer := k1
	diffIssuer.issuer = "iss-other"
	if cache.Has(diffIssuer) {
		t.Fatal("expected miss for different issuer")
	}
	diffSignedIn := k1
	diffSignedIn.signedIn = false
	if cache.Has(diffSignedIn) {
		t.Fatal("expected miss for different signedIn")
	}

	// Merchant invalidation clears only that merchant.
	cache.InvalidateMerchant(m1)
	if cache.Has(k1) {
		t.Fatal("expected k1 cleared after m1 invalidation")
	}
	if !cache.Has(k3) {
		t.Fatal("expected k3 untouched by m1 invalidation")
	}

	// TTL expiry drops entry.
	now = now.Add(5 * time.Minute)
	if cache.Has(k3) {
		t.Fatal("expected k3 expired at TTL boundary")
	}
}

func TestAdmitOrMemoSkipsReadsOnlyAndRefreshesOnWrites(t *testing.T) {
	mid := billing.MerchantID(uuid.New())
	cid := billing.CustomerID(uuid.New())
	calls := 0
	env := &Env{
		admitMemo: newAdmitCache(16, time.Minute),
		admit: func(context.Context, billing.MerchantID, billing.CustomerID, string, bool) error {
			calls++
			return nil
		},
	}

	req := func(method string) *httprequest.Request {
		return httprequest.New(nil, httptest.NewRecorder(), httptest.NewRequest(method, "/v1/me/entitlements", nil), nil)
	}
	getRoute := Route{Method: http.MethodGet, Path: "/v1/me/entitlements", Auth: AuthCustomer}
	postRoute := Route{Method: http.MethodPost, Path: "/v1/me/purchase", Auth: AuthCustomer}

	// First GET misses memo and calls admit.
	if !env.admitOrMemo(req(http.MethodGet), getRoute, nil, mid, cid, "", true) {
		t.Fatal("first GET admit failed")
	}
	if calls != 1 {
		t.Fatalf("calls after first GET = %d, want 1", calls)
	}

	// Second GET hits memo and skips admit (0 DB writes).
	if !env.admitOrMemo(req(http.MethodGet), getRoute, nil, mid, cid, "", true) {
		t.Fatal("second GET admit failed")
	}
	if calls != 1 {
		t.Fatalf("calls after second GET = %d, want 1", calls)
	}

	// POST always calls admit even when warm.
	if !env.admitOrMemo(req(http.MethodPost), postRoute, nil, mid, cid, "", true) {
		t.Fatal("POST admit failed")
	}
	if calls != 2 {
		t.Fatalf("calls after POST = %d, want 2", calls)
	}

	// Different issuer on GET misses memo and calls admit.
	if !env.admitOrMemo(req(http.MethodGet), getRoute, nil, mid, cid, "https://other.issuer", true) {
		t.Fatal("different issuer GET admit failed")
	}
	if calls != 3 {
		t.Fatalf("calls after different issuer GET = %d, want 3", calls)
	}
}
