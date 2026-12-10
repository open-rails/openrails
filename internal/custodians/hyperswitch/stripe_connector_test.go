package hyperswitch

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestChargeStripeConnector(t *testing.T) {
	ctx := context.Background()

	t.Run("approved MIT charge carries Stripe connector routing, idempotency key, and network_transaction_id", func(t *testing.T) {
		var gotIdem string
		var gotBody map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.URL.Path != "/v2/payments" {
				http.NotFound(w, r)
				return
			}
			gotIdem = r.Header.Get("Idempotency-Key")
			if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
				t.Fatalf("decode body: %v", err)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"payment_id":               "pay_hs_001",
				"connector_transaction_id": "pi_stripe_001",
				"status":                   "succeeded",
				"network_transaction_id":   "ntid_scheme_001",
			})
		}))
		defer srv.Close()

		client, err := NewClient(Config{
			BaseURL:    srv.URL,
			MerchantID: "merchant_1",
			ProfileID:  "pro_1",
			APIKey:     Secret("hs_key_1"),
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		res, err := client.ChargeStripeConnector(ctx, StripeConnectorRequest{
			AmountMinor:          2500,
			Currency:             "usd",
			CustomerID:           "cus_hs_1",
			PaymentMethodID:      "pm_hs_1",
			IdempotencyKey:       "engine:op-hs-1",
			OrderRef:             "engine:op-hs-1",
			OffSession:           true,
			MITCategory:          "recurring",
			NetworkTransactionID: "ntid_initial_1",
			Metadata:             map[string]string{"openrails_engine_operation": "op-hs-1"},
		})
		if err != nil {
			t.Fatalf("ChargeStripeConnector: %v", err)
		}
		if gotIdem != "engine:op-hs-1" {
			t.Fatalf("expected Idempotency-Key engine:op-hs-1, got %q", gotIdem)
		}
		routing, _ := gotBody["routing"].(map[string]any)
		routingData, _ := routing["data"].(map[string]any)
		if routing["type"] != "single" || routingData["connector"] != "stripe" {
			t.Fatalf("expected single stripe routing, got %#v", routing)
		}
		if gotBody["network_transaction_id"] != "ntid_initial_1" || gotBody["mit_category"] != "recurring" || gotBody["off_session"] != true {
			t.Fatalf("unexpected MIT fields in request: %#v", gotBody)
		}
		if res.ConnectorTransactionID != "pi_stripe_001" || res.NetworkTransactionID != "ntid_scheme_001" || res.Status != "succeeded" {
			t.Fatalf("unexpected response: %+v", res)
		}
	})

	t.Run("readOnly refuses before dispatch", func(t *testing.T) {
		client, err := NewClient(Config{
			BaseURL:    "http://127.0.0.1:1",
			MerchantID: "merchant_1",
			ProfileID:  "pro_1",
			APIKey:     Secret("hs_key_1"),
			ReadOnly:   true,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		_, err = client.ChargeStripeConnector(ctx, StripeConnectorRequest{
			AmountMinor:     1000,
			Currency:        "USD",
			CustomerID:      "cus_1",
			PaymentMethodID: "pm_1",
			IdempotencyKey:  "engine:op-ro",
		})
		if !errors.Is(err, ErrNotDispatched) || !errors.Is(err, ErrReadOnly) {
			t.Fatalf("expected ErrNotDispatched + ErrReadOnly, got %v", err)
		}
	})

	t.Run("PAN in connector response is rejected", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"payment_id":               "pay_hs_pan",
				"connector_transaction_id": "4242424242424242",
				"status":                   "succeeded",
			})
		}))
		defer srv.Close()

		client, err := NewClient(Config{
			BaseURL:    srv.URL,
			MerchantID: "merchant_1",
			ProfileID:  "pro_1",
			APIKey:     Secret("hs_key_1"),
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		_, err = client.ChargeStripeConnector(ctx, StripeConnectorRequest{
			AmountMinor:     1000,
			Currency:        "USD",
			CustomerID:      "cus_1",
			PaymentMethodID: "pm_1",
			IdempotencyKey:  "engine:op-pan",
		})
		if !errors.Is(err, ErrUnknown) {
			t.Fatalf("expected ErrUnknown on PAN in response, got %v", err)
		}
	})
}
