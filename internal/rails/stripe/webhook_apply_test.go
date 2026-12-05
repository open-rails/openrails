package stripe

import (
	"net/url"
	"testing"

	"github.com/google/uuid"
)

func TestStripeOperationID(t *testing.T) {
	id := uuid.MustParse("0193a1b2-c3d4-7e5f-8a6b-7c8d9e0f1a2b")
	other := uuid.MustParse("0193a1b2-c3d4-7e5f-8a6b-7c8d9e0f9999")
	for _, raw := range []string{"pin_" + id.String(), " pin_" + id.String() + " "} {
		if got := parseOperationID(map[string]string{"order_attempt_id": raw}); got != id {
			t.Errorf("parseOperationID(legacy %q) = %v; want %v", raw, got, id)
		}
		if got := parseOperationID(map[string]string{"operation_id": raw}); got != id {
			t.Errorf("parseOperationID(canonical %q) = %v; want %v", raw, got, id)
		}
	}
	// When both canonical and legacy keys are present, prefer canonical.
	if got := parseOperationID(map[string]string{"operation_id": "pin_" + id.String(), "order_attempt_id": "pin_" + other.String()}); got != id {
		t.Errorf("parseOperationID(both) = %v; want canonical %v", got, id)
	}
	// Whitespace-only canonical key falls back to legacy key.
	if got := parseOperationID(map[string]string{"operation_id": "   ", "order_attempt_id": "pin_" + other.String()}); got != other {
		t.Errorf("parseOperationID(blank canonical) = %v; want legacy %v", got, other)
	}
	for _, raw := range []string{"", id.String(), "in_" + id.String(), "cat_" + id.String(), "iat_" + id.String(), "oat_" + id.String(), "pin_" + uuid.Nil.String(), "pin_not-a-uuid"} {
		if got := parseOperationID(map[string]string{"order_attempt_id": raw}); got != uuid.Nil {
			t.Errorf("parseOperationID(legacy %q) = %v; want nil", raw, got)
		}
		if got := parseOperationID(map[string]string{"operation_id": raw}); got != uuid.Nil {
			t.Errorf("parseOperationID(canonical %q) = %v; want nil", raw, got)
		}
	}
	if got := parseOperationID(nil); got != uuid.Nil {
		t.Errorf("parseOperationID(nil) = %v; want nil", got)
	}
}

func TestStripeMetadataInvoiceIDAndInvoicePayment(t *testing.T) {
	opID := uuid.MustParse("0193a1b2-c3d4-7e5f-8a6b-7c8d9e0f1a2b")
	pin := "pin_" + opID.String()

	cases := []struct {
		name     string
		meta     map[string]string
		wantInv  string
		wantPaid bool
	}{
		{
			name:     "canonical only",
			meta:     map[string]string{"invoice_id": "in_canon", "operation_id": pin},
			wantInv:  "in_canon",
			wantPaid: true,
		},
		{
			name:     "legacy only",
			meta:     map[string]string{"order_id": "in_legacy", "order_attempt_id": pin},
			wantInv:  "in_legacy",
			wantPaid: true,
		},
		{
			name:     "both prefer canonical",
			meta:     map[string]string{"invoice_id": " in_canon ", "order_id": "in_legacy", "operation_id": pin, "order_attempt_id": "pin_00000000-0000-0000-0000-000000000001"},
			wantInv:  "in_canon",
			wantPaid: true,
		},
		{
			name:     "blank canonical falls back to legacy",
			meta:     map[string]string{"invoice_id": "  ", "order_id": "in_legacy", "operation_id": " ", "order_attempt_id": pin},
			wantInv:  "in_legacy",
			wantPaid: true,
		},
		{
			name:     "missing invoice id",
			meta:     map[string]string{"operation_id": pin},
			wantInv:  "",
			wantPaid: false,
		},
		{
			name:     "missing operation id",
			meta:     map[string]string{"invoice_id": "in_canon"},
			wantInv:  "in_canon",
			wantPaid: false,
		},
		{
			name:     "nil metadata",
			meta:     nil,
			wantInv:  "",
			wantPaid: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := stripeMetadataInvoiceID(tc.meta); got != tc.wantInv {
				t.Errorf("stripeMetadataInvoiceID() = %q; want %q", got, tc.wantInv)
			}
			if got := invoicePayment(stripeCheckoutSession{Metadata: tc.meta}); got != tc.wantPaid {
				t.Errorf("invoicePayment() = %v; want %v", got, tc.wantPaid)
			}
		})
	}
}

func TestAddStripeCollectionMetadataDualWritesInvoiceID(t *testing.T) {
	values := url.Values{}
	addStripeCollectionMetadata(values, StripeInvoiceCollectionParams{
		IdempotencyKey:      "col:123",
		OpenRailsInvoiceID:  "inv_abc",
		OpenRailsMerchantID: "mer_1",
		OpenRailsCustomerID: "cus_1",
	})
	if got := values.Get("metadata[openrails_invoice_id]"); got != "inv_abc" {
		t.Errorf("metadata[openrails_invoice_id] = %q; want inv_abc", got)
	}
	if got := values.Get("metadata[openrails_order_id]"); got != "inv_abc" {
		t.Errorf("metadata[openrails_order_id] = %q; want inv_abc", got)
	}
	if got := values.Get("metadata[" + StripeCollectionKeyMetadata + "]"); got != "col:123" {
		t.Errorf("metadata[%s] = %q; want col:123", StripeCollectionKeyMetadata, got)
	}
}
