package basistheory

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
)

func TestDetokenizingTransportPlaceholders(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/network-tokens/nt_123/cryptogram":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"cryptogram":"cgram_abc","eci":"05"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	provider := NewDetokenizingTransport(nil)
	transport, err := provider(ctx, custodians.DetokenizingTransportOptions{
		Credentials: custodians.Credentials{
			Kind:          "basis_theory",
			Environment:   "test",
			AccountID:     "tenant_1",
			DeploymentURL: srv.URL,
			Secrets:       map[string]string{custodians.SecretAPIKey: "key_test_123"},
		},
	})
	if err != nil {
		t.Fatalf("NewDetokenizingTransport: %v", err)
	}

	t.Run("stored token", func(t *testing.T) {
		p, err := transport.Placeholders(ctx, custodians.ProxyChargeSource{MethodRef: "tok_abc"}, false)
		if err != nil {
			t.Fatalf("Placeholders: %v", err)
		}
		if p.Number != `{{ token: tok_abc | json: "$.data.number" }}` {
			t.Fatalf("unexpected number placeholder: %q", p.Number)
		}
		if p.ExpMonth != `{{ token: tok_abc | json: "$.data.expiration_month" }}` {
			t.Fatalf("unexpected exp_month placeholder: %q", p.ExpMonth)
		}
		if p.ExpMMYY != `{{ token: tok_abc | json: "$.data" | card_exp: "MMYY" }}` {
			t.Fatalf("unexpected exp_mmyy placeholder: %q", p.ExpMMYY)
		}
		if p.ExpYear != `{{ token: tok_abc | json: "$.data.expiration_year" }}` {
			t.Fatalf("unexpected exp_year placeholder: %q", p.ExpYear)
		}
		if p.CVC != "" || p.TokenType != charge.TokenTypePANViaProxy {
			t.Fatalf("unexpected cvc=%q tokenType=%q", p.CVC, p.TokenType)
		}
	})

	t.Run("token intent CIT includes CVC", func(t *testing.T) {
		p, err := transport.Placeholders(ctx, custodians.ProxyChargeSource{TokenIntentID: "ti_xyz"}, true)
		if err != nil {
			t.Fatalf("Placeholders: %v", err)
		}
		if !strings.Contains(p.Number, "token_intent: ti_xyz") || !strings.Contains(p.CVC, "token_intent: ti_xyz") {
			t.Fatalf("expected token_intent placeholders with CVC, got %+v", p)
		}
		if p.TokenType != charge.TokenTypePANViaProxy {
			t.Fatalf("expected pan_proxy, got %q", p.TokenType)
		}
	})

	t.Run("token intent MIT refused", func(t *testing.T) {
		if _, err := transport.Placeholders(ctx, custodians.ProxyChargeSource{TokenIntentID: "ti_xyz"}, false); err == nil {
			t.Fatal("expected MIT with token_intent to be refused")
		}
	})

	t.Run("network token CIT fetches cryptogram", func(t *testing.T) {
		p, err := transport.Placeholders(ctx, custodians.ProxyChargeSource{
			MethodRef:      "tok_abc",
			ChargeVia:      "network_token",
			NetworkTokenID: "nt_123",
		}, true)
		if err != nil {
			t.Fatalf("Placeholders: %v", err)
		}
		if !strings.Contains(p.Number, "network_token: nt_123") || p.Cryptogram != "cgram_abc" || p.ECI != "05" || p.TokenType != charge.TokenTypeNetworkToken {
			t.Fatalf("unexpected network token CIT placeholders: %+v", p)
		}
	})

	t.Run("network token MIT skips cryptogram", func(t *testing.T) {
		p, err := transport.Placeholders(ctx, custodians.ProxyChargeSource{
			MethodRef:      "tok_abc",
			ChargeVia:      "network_token",
			NetworkTokenID: "nt_123",
		}, false)
		if err != nil {
			t.Fatalf("Placeholders: %v", err)
		}
		if !strings.Contains(p.Number, "network_token: nt_123") || p.Cryptogram != "" || p.TokenType != charge.TokenTypeNetworkToken {
			t.Fatalf("unexpected network token MIT placeholders: %+v", p)
		}
	})
}

func TestDetokenizingTransportForwardFormHeaders(t *testing.T) {
	ctx := context.Background()
	var gotHeaders http.Header
	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/proxy" {
			http.NotFound(w, r)
			return
		}
		gotHeaders = r.Header.Clone()
		raw, _ := io.ReadAll(r.Body)
		gotBody = string(raw)
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Idempotency-Key") != "engine:missing-destination-status" {
			w.Header().Set(ProxyDestinationStatusHeader, "200")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "pi_123", "status": "succeeded"})
	}))
	defer srv.Close()

	provider := NewDetokenizingTransport(nil)
	transport, err := provider(ctx, custodians.DetokenizingTransportOptions{
		Credentials: custodians.Credentials{
			Kind:          "basis_theory",
			Environment:   "test",
			AccountID:     "tenant_1",
			DeploymentURL: srv.URL,
			Secrets:       map[string]string{custodians.SecretAPIKey: "key_test_real"},
		},
	})
	if err != nil {
		t.Fatalf("NewDetokenizingTransport: %v", err)
	}

	reqHeaders := http.Header{}
	reqHeaders.Set("Authorization", "Bearer sk_test_123")
	reqHeaders.Set("Idempotency-Key", "engine:op-1")
	reqHeaders.Set("Stripe-Version", "2026-01-28.clover")
	reqHeaders.Set("BT-API-KEY", "attacker_override")
	reqHeaders.Set("BT-PROXY-URL", "https://evil.example")

	resp, err := transport.ForwardForm(ctx, custodians.DetokenizedRequest{
		DestinationURL: "https://api.stripe.com/v1/payment_intents",
		Headers:        reqHeaders,
		Form:           url.Values{"amount": {"1000"}, "currency": {"usd"}},
	})
	if err != nil {
		t.Fatalf("ForwardForm: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unexpected status %d", resp.StatusCode)
	}
	if gotHeaders.Get("BT-API-KEY") != "key_test_real" {
		t.Fatalf("BT-API-KEY was not preserved: %q", gotHeaders.Get("BT-API-KEY"))
	}
	if gotHeaders.Get("BT-PROXY-URL") != "https://api.stripe.com/v1/payment_intents" {
		t.Fatalf("BT-PROXY-URL was not preserved: %q", gotHeaders.Get("BT-PROXY-URL"))
	}
	if gotHeaders.Get("Authorization") != "Bearer sk_test_123" || gotHeaders.Get("Idempotency-Key") != "engine:op-1" || gotHeaders.Get("Stripe-Version") != "2026-01-28.clover" {
		t.Fatalf("expected non-BT headers forwarded, got %+v", gotHeaders)
	}
	if !strings.Contains(gotBody, "amount=1000") || !strings.Contains(gotBody, "currency=usd") {
		t.Fatalf("unexpected body %q", gotBody)
	}
	if !transport.IsPreForwardError(&ProxyError{Status: 400}) {
		t.Fatal("expected Basis Theory ProxyError to be pre-forward")
	}
	if transport.IsPreForwardError(errors.New("plain error")) {
		t.Fatal("plain error should not be pre-forward")
	}
	reqHeaders.Set("Idempotency-Key", "engine:missing-destination-status")
	_, err = transport.ForwardForm(ctx, custodians.DetokenizedRequest{
		DestinationURL: "https://api.stripe.com/v1/payment_intents",
		Headers:        reqHeaders,
		Form:           url.Values{"amount": {"1000"}, "currency": {"usd"}},
	})
	if !IsTransportAmbiguous(err) || transport.IsPreForwardError(err) {
		t.Fatalf("successful proxy reply without destination evidence must be ambiguous, got %T: %v", err, err)
	}
}
