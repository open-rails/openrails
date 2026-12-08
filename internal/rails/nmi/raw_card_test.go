package nmi

import (
	"context"
	"strings"
	"testing"

	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

func TestBuildRawCardForm(t *testing.T) {
	ctx := context.Background()
	placeholders := custodians.CardPlaceholders{
		Number:     "{{ token: tok_1 | json: '$.number' }}",
		ExpMMYY:    "{{ token: tok_1 | json: '$.expiration_month' | pad_left: 2, '0' }}{{ token: tok_1 | json: '$.expiration_year' | slice: -2 }}",
		CVC:        "{{ token_intent: ti_1 | json: '$.cvc' }}",
		Cryptogram: "cgram_1",
		ECI:        "05",
		TokenType:  charge.TokenTypeNetworkToken,
	}

	t.Run("CIT storing with CVC and cryptogram", func(t *testing.T) {
		req := charge.Request{
			AmountMinor: moneyutil.Cents(1500),
			Currency:    "USD",
			OrderRef:    "ord-123",
			Description: "Pro Plan",
			Context: charge.Context{
				Initiator: charge.InitiatorCustomer,
				Agreement: charge.AgreementRecurring,
			},
		}
		form, err := BuildRawCardForm(ctx, req, placeholders, "sec_key_1", nil, "sale")
		if err != nil {
			t.Fatalf("BuildRawCardForm: %v", err)
		}
		if form.Get("type") != "sale" || form.Get("security_key") != "sec_key_1" || form.Get("amount") != "15.00" || form.Get("currency") != "USD" || form.Get("orderid") != "ord-123" {
			t.Fatalf("unexpected core fields: %v", form)
		}
		if form.Get("ccnumber") != placeholders.Number || form.Get("ccexp") != placeholders.ExpMMYY || form.Get("cvv") != placeholders.CVC {
			t.Fatalf("unexpected card placeholders: %v", form)
		}
		if form.Get("cavv") != "cgram_1" || form.Get("eci") != "05" || form.Get("initiated_by") != "customer" || form.Get("stored_credential_indicator") != "stored" {
			t.Fatalf("unexpected stored credential / NT fields: %v", form)
		}
	})

	t.Run("MIT cites initial transaction", func(t *testing.T) {
		mitPlaceholders := placeholders
		mitPlaceholders.CVC = ""
		req := charge.Request{
			AmountMinor: moneyutil.Cents(2000),
			Currency:    "USD",
			OrderRef:    "ren-456",
			Context: charge.Context{
				Initiator: charge.InitiatorMerchant,
				Agreement: charge.AgreementRecurring,
				Cites: &charge.Mandate{
					Kind:                 charge.AgreementRecurring,
					InitialTransactionID: "nmi_init_1",
				},
			},
		}
		form, err := BuildRawCardForm(ctx, req, mitPlaceholders, "sec_key_1", nil, "sale")
		if err != nil {
			t.Fatalf("BuildRawCardForm: %v", err)
		}
		if form.Get("cvv") != "" {
			t.Fatalf("MIT must not send cvv, got %q", form.Get("cvv"))
		}
		if form.Get("initiated_by") != "merchant" || form.Get("stored_credential_indicator") != "used" || form.Get("initial_transaction_id") != "nmi_init_1" {
			t.Fatalf("unexpected MIT fields: %v", form)
		}
	})

	t.Run("validate requires zero amount", func(t *testing.T) {
		req := charge.Request{
			Currency: "USD",
			OrderRef: "val-1",
			Context:  charge.Customer(charge.AgreementCardOnFile, nil),
		}
		form, err := BuildRawCardForm(ctx, req, placeholders, "sec_key_1", nil, "validate")
		if err != nil {
			t.Fatalf("BuildRawCardForm validate: %v", err)
		}
		if form.Get("type") != "validate" || form.Get("amount") != "0.00" {
			t.Fatalf("unexpected validate form: %v", form)
		}
	})

	t.Run("orderRef over 50 chars refused", func(t *testing.T) {
		req := charge.Request{
			AmountMinor: moneyutil.Cents(1000),
			Currency:    "USD",
			OrderRef:    strings.Repeat("x", 51),
			Context:     charge.Context{Initiator: charge.InitiatorCustomer, Agreement: charge.AgreementNone},
		}
		if _, err := BuildRawCardForm(ctx, req, placeholders, "sec_key_1", nil, "sale"); err == nil {
			t.Fatal("expected overlong orderRef to fail")
		}
	})
}
