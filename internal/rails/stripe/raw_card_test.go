package stripe

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/providerposture"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/stripemock"
)

func TestBuildRawCardPaymentIntentForm(t *testing.T) {
	ctx := context.Background()
	placeholders := custodians.CardPlaceholders{
		Number:    "{{ token: tok_1 | json: '$.number' }}",
		ExpMonth:  "{{ token: tok_1 | json: '$.expiration_month' | pad_left: 2, '0' }}",
		ExpYear:   "{{ token: tok_1 | json: '$.expiration_year' }}",
		CVC:       "{{ token_intent: ti_1 | json: '$.cvc' }}",
		TokenType: charge.TokenTypePANViaProxy,
	}

	t.Run("one-off CIT", func(t *testing.T) {
		req := charge.Request{
			AmountMinor: moneyutil.Cents(1250),
			Currency:    "USD",
			OrderRef:    "engine:op-1",
			Context:     charge.Context{Initiator: charge.InitiatorCustomer, Agreement: charge.AgreementNone},
		}
		form, err := BuildRawCardPaymentIntentForm(ctx, req, placeholders, map[string]string{"openrails_engine_operation": "op-1"})
		if err != nil {
			t.Fatalf("BuildRawCardPaymentIntentForm: %v", err)
		}
		if form.Get("amount") != "1250" || form.Get("currency") != "usd" || form.Get("confirm") != "true" {
			t.Fatalf("unexpected core fields: %v", form)
		}
		if form.Get("payment_method_data[type]") != "card" || form.Get("payment_method_data[card][number]") != placeholders.Number || form.Get("payment_method_data[card][cvc]") != placeholders.CVC {
			t.Fatalf("unexpected card fields: %v", form)
		}
		if form.Get("off_session") != "false" || form.Get("setup_future_usage") != "" {
			t.Fatalf("one-off CIT flags mismatch: off_session=%q setup_future_usage=%q", form.Get("off_session"), form.Get("setup_future_usage"))
		}
		if form.Get("metadata[openrails_engine_operation]") != "op-1" {
			t.Fatalf("expected metadata passthrough, got %v", form)
		}
	})

	t.Run("storing CIT sets setup_future_usage", func(t *testing.T) {
		req := charge.Request{
			AmountMinor: moneyutil.Cents(2500),
			Currency:    "USD",
			Context:     charge.Context{Initiator: charge.InitiatorCustomer, Agreement: charge.AgreementRecurring},
		}
		form, err := BuildRawCardPaymentIntentForm(ctx, req, placeholders, nil)
		if err != nil {
			t.Fatalf("BuildRawCardPaymentIntentForm: %v", err)
		}
		if form.Get("off_session") != "false" || form.Get("setup_future_usage") != "off_session" {
			t.Fatalf("storing CIT flags mismatch: off_session=%q setup_future_usage=%q", form.Get("off_session"), form.Get("setup_future_usage"))
		}
	})

	t.Run("MIT sends mit_exemption network_transaction_id from instrument", func(t *testing.T) {
		mitPlaceholders := placeholders
		mitPlaceholders.CVC = ""
		req := charge.Request{
			Instrument:  charge.Instrument{NetworkTransactionID: "ntid_card_from_nmi"},
			AmountMinor: moneyutil.Cents(3000),
			Currency:    "USD",
			Context: charge.Context{
				Initiator: charge.InitiatorMerchant,
				Agreement: charge.AgreementRecurring,
				Cites:     &charge.Mandate{Kind: charge.AgreementRecurring, InitialTransactionID: "pi_init"},
			},
		}
		form, err := BuildRawCardPaymentIntentForm(ctx, req, mitPlaceholders, nil)
		if err != nil {
			t.Fatalf("BuildRawCardPaymentIntentForm: %v", err)
		}
		if form.Get("off_session") != "true" {
			t.Fatalf("expected off_session=true, got %q", form.Get("off_session"))
		}
		if form.Get("payment_method_options[card][mit_exemption][network_transaction_id]") != "ntid_card_from_nmi" {
			t.Fatalf("expected cross-rail network_transaction_id in mit_exemption, got %q", form.Get("payment_method_options[card][mit_exemption][network_transaction_id]"))
		}
	})
}

type mockDetokenizingTransport struct {
	mock   *stripemock.Mock
	number string
	month  string
	year   string
	cvc    string
}

func (m *mockDetokenizingTransport) Placeholders(_ context.Context, src custodians.ProxyChargeSource, customerPresent bool) (custodians.CardPlaceholders, error) {
	p := custodians.CardPlaceholders{
		Number:    "{{card_number}}",
		ExpMonth:  "{{exp_month}}",
		ExpYear:   "{{exp_year}}",
		TokenType: charge.TokenTypePANViaProxy,
	}
	if customerPresent && src.TokenIntentID != "" {
		p.CVC = "{{cvc}}"
	}
	return p, nil
}

func (m *mockDetokenizingTransport) ForwardForm(ctx context.Context, req custodians.DetokenizedRequest) (custodians.DetokenizedResponse, error) {
	resolved := url.Values{}
	for k, vs := range req.Form {
		for _, v := range vs {
			v = strings.ReplaceAll(v, "{{card_number}}", m.number)
			v = strings.ReplaceAll(v, "{{exp_month}}", m.month)
			v = strings.ReplaceAll(v, "{{exp_year}}", m.year)
			v = strings.ReplaceAll(v, "{{cvc}}", m.cvc)
			resolved.Add(k, v)
		}
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, req.DestinationURL, strings.NewReader(resolved.Encode()))
	if err != nil {
		return custodians.DetokenizedResponse{}, err
	}
	for k, vs := range req.Headers {
		for _, v := range vs {
			httpReq.Header.Add(k, v)
		}
	}
	httpReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := m.mock.RoundTrip(httpReq)
	if err != nil {
		return custodians.DetokenizedResponse{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return custodians.DetokenizedResponse{}, err
	}
	return custodians.DetokenizedResponse{StatusCode: resp.StatusCode, Body: body}, nil
}

func (*mockDetokenizingTransport) IsPreForwardError(error) bool { return false }
func (*mockDetokenizingTransport) FallbackPAN(error) bool       { return false }

type writablePosture struct{}

func (writablePosture) Posture(context.Context, uuid.UUID) controls.Posture {
	return controls.Posture{Mode: controls.Full}
}

func TestStripeRawCardChargeVerifyAndProbe(t *testing.T) {
	mid, pspID := uuid.New(), uuid.New()
	ctx := merchant.WithID(context.Background(), billing.MerchantID(mid))
	mock := stripemock.NewUnstarted(stripemock.Options{})
	secret := "sk_test_raw_card_unit"

	factory := stripeapi.NewFactory(mock, writablePosture{})
	rail := New(Deps{StripeClients: factory})

	// Probe succeeds when raw card access is enabled (default on stripemock).
	if err := factory.ProbeRawCardAccess(ctx, secret); err != nil {
		t.Fatalf("ProbeRawCardAccess(enabled): unexpected error: %v", err)
	}
	// Arm raw-card posture on factory.
	decl := "unit:" + pspID.String()
	factory.RegisterRawCardPosture(decl, mid, pspID, "acct_unit", secret)
	t.Cleanup(func() { factory.DropPosture(decl) })
	if status := factory.VerifyRawCardPosture(ctx, mid, pspID, "acct_unit", secret); status.Verdict != providerposture.Simulated {
		t.Fatalf("VerifyRawCardPosture: expected simulated, got %+v", status)
	}
	if err := factory.RequireRawCardArmed(ctx, secret); err != nil {
		t.Fatalf("RequireRawCardArmed: %v", err)
	}

	target := rails.PSPTarget{
		Rail:    "stripe",
		Secrets: map[string]string{"secret_key": secret},
	}

	t.Run("approved charge extracts network_transaction_id and passes idempotency key", func(t *testing.T) {
		tr := &mockDetokenizingTransport{mock: mock, number: "4242424242424242", month: "12", year: "2035", cvc: "123"}
		res, err := rail.ChargeRawCard(ctx, rails.RawCardChargeRequest{
			Target:         target,
			Transport:      tr,
			Source:         custodians.ProxyChargeSource{TokenIntentID: "ti_1"},
			IdempotencyKey: "engine:op-approve",
			Metadata:       map[string]string{"openrails_engine_operation": "op-approve"},
			Request: charge.Request{
				AmountMinor: moneyutil.Cents(1999),
				Currency:    "USD",
				Context:     charge.Context{Initiator: charge.InitiatorCustomer, Agreement: charge.AgreementRecurring},
			},
		})
		if err != nil {
			t.Fatalf("ChargeRawCard: %v", err)
		}
		if !strings.HasPrefix(res.PaymentIntentID, "pi_") || !strings.HasPrefix(res.ChargeID, "ch_") {
			t.Fatalf("expected pi_ and ch_ ids, got %+v", res)
		}
		if !strings.HasPrefix(res.NetworkTransactionID, "ntid_") || res.Result.NetworkTransactionID != res.NetworkTransactionID {
			t.Fatalf("expected network_transaction_id captured, got %+v", res)
		}
		if res.Result.CapturedRef != res.PaymentIntentID {
			t.Fatalf("storing charge should set CapturedRef=%q, got %q", res.PaymentIntentID, res.Result.CapturedRef)
		}
		calls := mock.Submitted("/v1/payment_intents")
		last := calls[len(calls)-1]
		if last.IdempotencyKey != "engine:op-approve" {
			t.Fatalf("expected Idempotency-Key engine:op-approve, got %q", last.IdempotencyKey)
		}
	})

	t.Run("3DS requires_action returns client_secret", func(t *testing.T) {
		mock.SetRawCardDecline("4000000000003155", "auth")
		tr := &mockDetokenizingTransport{mock: mock, number: "4000000000003155", month: "12", year: "2035"}
		res, err := rail.ChargeRawCard(ctx, rails.RawCardChargeRequest{
			Target:         target,
			Transport:      tr,
			Source:         custodians.ProxyChargeSource{MethodRef: "tok_3ds"},
			IdempotencyKey: "engine:op-3ds",
			Request: charge.Request{
				AmountMinor: moneyutil.Cents(1500),
				Currency:    "USD",
				Context:     charge.Context{Initiator: charge.InitiatorCustomer, Agreement: charge.AgreementNone},
			},
		})
		if err != nil {
			t.Fatalf("ChargeRawCard 3DS: %v", err)
		}
		if !res.RequiresAction || !strings.HasPrefix(res.PaymentIntentID, "pi_") || !strings.HasPrefix(res.ClientSecret, res.PaymentIntentID+"_secret_") {
			t.Fatalf("expected requires_action with client_secret, got %+v", res)
		}
	})

	t.Run("card decline returns structured refusal", func(t *testing.T) {
		mock.SetRawCardDecline("4000000000000002", "insufficient_funds")
		tr := &mockDetokenizingTransport{mock: mock, number: "4000000000000002", month: "12", year: "2035"}
		res, err := rail.ChargeRawCard(ctx, rails.RawCardChargeRequest{
			Target:         target,
			Transport:      tr,
			Source:         custodians.ProxyChargeSource{MethodRef: "tok_declined"},
			IdempotencyKey: "engine:op-decline",
			Request: charge.Request{
				AmountMinor: moneyutil.Cents(1500),
				Currency:    "USD",
				Context:     charge.Context{Initiator: charge.InitiatorCustomer, Agreement: charge.AgreementNone},
			},
		})
		if err != nil {
			t.Fatalf("ChargeRawCard decline: %v", err)
		}
		if !res.Result.Declined || res.Refusal == nil || res.Refusal.DeclineCode != "insufficient_funds" {
			t.Fatalf("expected insufficient_funds refusal, got %+v", res)
		}
	})

	t.Run("VerifyRawCard creates succeeded SetupIntent", func(t *testing.T) {
		tr := &mockDetokenizingTransport{mock: mock, number: "4242424242424242", month: "12", year: "2035", cvc: "123"}
		siID, err := rail.VerifyRawCard(ctx, target, tr, custodians.ProxyChargeSource{TokenIntentID: "ti_verify"}, "verify-1", false)
		if err != nil {
			t.Fatalf("VerifyRawCard: %v", err)
		}
		if !strings.HasPrefix(siID, "seti_") {
			t.Fatalf("expected seti_ id, got %q", siID)
		}
		// Recurring verification also accepts a newly collected token intent (for $0 first-cycle recurring).
		recSI, err := rail.VerifyRawCard(ctx, target, tr, custodians.ProxyChargeSource{TokenIntentID: "ti_verify_rec"}, "verify-rec-1", true)
		if err != nil {
			t.Fatalf("VerifyRawCard(recurring, TokenIntentID): %v", err)
		}
		if !strings.HasPrefix(recSI, "seti_") {
			t.Fatalf("expected seti_ id for recurring token intent, got %q", recSI)
		}
		// Passing both MethodRef and TokenIntentID must be rejected.
		if _, err := rail.VerifyRawCard(ctx, target, tr, custodians.ProxyChargeSource{MethodRef: "tok_1", TokenIntentID: "ti_1"}, "verify-both", true); err == nil {
			t.Fatal("expected VerifyRawCard with both MethodRef and TokenIntentID to fail")
		}
	})

	t.Run("disabled raw card access fails probe and refuses charge before dispatch", func(t *testing.T) {
		mock.SetRawCardAccess(false)
		defer mock.SetRawCardAccess(true)
		if err := factory.ProbeRawCardAccess(ctx, secret); !errors.Is(err, rails.ErrRawCardDataNotEnabled) {
			t.Fatalf("expected rails.ErrRawCardDataNotEnabled from probe, got %v", err)
		}
		tr := &mockDetokenizingTransport{mock: mock, number: "4242424242424242", month: "12", year: "2035"}
		_, err := rail.ChargeRawCard(ctx, rails.RawCardChargeRequest{
			Target:         target,
			Transport:      tr,
			Source:         custodians.ProxyChargeSource{MethodRef: "tok_1"},
			IdempotencyKey: "engine:op-blocked",
			Request: charge.Request{
				AmountMinor: moneyutil.Cents(1000),
				Currency:    "USD",
				Context:     charge.Context{Initiator: charge.InitiatorCustomer, Agreement: charge.AgreementNone},
			},
		})
		if !errors.Is(err, charge.ErrNotDispatched) || !errors.Is(err, rails.ErrRawCardDataNotEnabled) {
			t.Fatalf("expected ErrNotDispatched + ErrRawCardDataNotEnabled, got %v", err)
		}
	})
}
