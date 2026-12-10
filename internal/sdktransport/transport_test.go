package sdktransport

import (
	"encoding/json"
	"net/url"
	"testing"
	"time"

	"github.com/open-rails/openrails/billing"
)

func TestFillPath(t *testing.T) {
	got, err := FillPath("/v1/products/{id}", []string{"prod_123"})
	if err != nil || got != "/v1/products/prod_123" {
		t.Fatalf("FillPath valid = (%q, %v), want (/v1/products/prod_123, nil)", got, err)
	}
	got, err = FillPath("/v1/prices/{id}", []string{"a:b:v1"})
	if err != nil || got != "/v1/prices/a:b:v1" {
		t.Fatalf("FillPath price id = (%q, %v)", got, err)
	}
	for _, bad := range []string{"", ".", ".."} {
		if _, err := FillPath("/v1/products/{id}", []string{bad}); err == nil {
			t.Fatalf("FillPath(%q) expected error", bad)
		}
	}
	if _, err := FillPath("/v1/products/{id}", nil); err == nil {
		t.Fatal("FillPath missing arg expected error")
	}
}

func TestItemsAndJoinsTx(t *testing.T) {
	if got := Items(nil); got != 1 {
		t.Fatalf("Items(nil) = %d, want 1", got)
	}
	batch := billing.CreateEntitlementGrantBatchParams{Items: make([]billing.CreateEntitlementGrantParams, 5)}
	if got := Items(batch); got != 5 {
		t.Fatalf("Items(5) = %d, want 5", got)
	}
	huge := billing.CreateEntitlementGrantBatchParams{Items: make([]billing.CreateEntitlementGrantParams, billing.MaxBatchItems+10)}
	if got := Items(huge); got != billing.MaxBatchItems {
		t.Fatalf("Items(huge) = %d, want %d", got, billing.MaxBatchItems)
	}
	if !JoinsTx(RouteStartCharge) || !JoinsTx(RouteStopCharge) || JoinsTx(RouteProducts) {
		t.Fatal("JoinsTx mismatch")
	}
}

func TestDecodeParamsAndWriteResult(t *testing.T) {
	q := url.Values{"limit": {"25"}}
	p, err := DecodeParams[billing.ProductListParams](q)
	if err != nil || p.Limit != 25 {
		t.Fatalf("DecodeParams(url.Values) = (%+v, %v), want limit 25", p, err)
	}

	loc := time.FixedZone("UTC+2", 2*3600)
	in := &billing.Product{Key: "pro", CreatedAt: time.Date(2026, 1, 1, 12, 0, 0, 0, loc)}
	var out *billing.Product
	if err := WriteResult(&out, in); err != nil {
		t.Fatalf("WriteResult typed: %v", err)
	}
	if out == nil || out.Key != "pro" || out.CreatedAt.Location() != time.UTC {
		t.Fatalf("WriteResult typed got %+v", out)
	}

	var outPtr *billing.Product
	if err := WriteResult(&outPtr, *in); err != nil {
		t.Fatalf("WriteResult value to pointer: %v", err)
	}
	if outPtr == nil || outPtr.Key != "pro" || outPtr.CreatedAt.Location() != time.UTC {
		t.Fatalf("WriteResult value to pointer got %+v", outPtr)
	}

	var raw json.RawMessage
	if err := WriteResult(&raw, in); err != nil {
		t.Fatalf("WriteResult json.RawMessage: %v", err)
	}
	if len(raw) == 0 {
		t.Fatal("WriteResult json.RawMessage returned empty")
	}
}
