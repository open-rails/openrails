//go:build integration

package critical_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/cardguard"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/stretchr/testify/require"
)

// paymentLimitOnly limits the payment bucket alone.
var paymentLimitOnly = billing.RateLimitsConfig{Purchase: &billing.RateLimit{}, Payment: &billing.RateLimit{RequestsPerMinute: 40},
	Subscribe: &billing.RateLimit{}, Webhook: &billing.RateLimit{}}

func TestCardGuard(t *testing.T) {
	t.Run("OR-J12-S23/an-ipv6-client-is-limited-by-its-64-not-by-each-address", func(t *testing.T) {
		a, _ := newPaymentWorld(t, func(w *world) {
			w.cfg.TrustedProxies = []string{"127.0.0.1/32", "::1/128"}
			w.cfg.RateLimits = billing.RateLimitsConfig{Purchase: &billing.RateLimit{RequestsPerMinute: 3}, Payment: &billing.RateLimit{},
				Subscribe: &billing.RateLimit{}, Webhook: &billing.RateLimit{}}
		})
		// Windows are minute-aligned: count them on the world's clock, which
		// stands still.
		internalengine.Graph(a.engine).Runtime.AbuseState.SetClock(a.clock.Now)
		buy := func(from string) (int, []byte) {
			return a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{},
				map[string]string{"Idempotency-Key": uuid.NewString(), "X-Forwarded-For": from})
		}
		// One subscriber's /64 spends the limit, whichever address in it asks.
		for i := 1; i <= 3; i++ {
			status, raw := buy(fmt.Sprintf("2001:db8:7:1::%x", i))
			require.NotEqual(t, http.StatusTooManyRequests, status, "request %d: %s", i, raw)
		}
		status, raw := buy("2001:db8:7:1:ffff:ee:dd:1")
		require.Equal(t, http.StatusTooManyRequests, status, "a fresh address in the same /64 is the same client: %s", raw)
		// Another /64 is another client.
		status, raw = buy("2001:db8:7:2::1")
		require.NotEqual(t, http.StatusTooManyRequests, status, string(raw))
	})
	t.Run("OR-J12-S12/mastercard-length-rule-keeps-real-cards-blocked", func(t *testing.T) {
		for _, tc := range []struct {
			name, value string
			blocked     bool
		}{
			{"mastercard-51", "5100000000000008", true},
			{"mastercard-52", "5200000000000007", true},
			{"mastercard-53", "5300000000000006", true},
			{"mastercard-54", "5400000000000005", true},
			{"mastercard-55", "5500000000000004", true},
			{"reference-51", "510000000000000008", false},
			{"reference-52", "520000000000000007", false},
			{"reference-53", "530000000000000006", false},
			{"reference-54", "540000000000000005", false},
			{"reference-55", "550000000000000004", false},
			{"mastercard-grouped", "5100 0000 0000 0008", true},
			{"mastercard-dashes", "5200-0000-0000-0007", true},
			{"mastercard-in-text", "reference=5300000000000006", true},
			{"bad-check-digit", "5100000000000009", false},
			{"maestro-50", "500000000000000009", true},
			{"maestro-56", "560000000000000003", true},
			{"visa", "4111111111111111", true},
			{"amex", "378282246310005", true},
			{"mastercard-two-series", "2223000048400011", true},
			{"discover", "6011111111111117", true},
			{"jcb", "3530111333300000", true},
			{"uuid", "550e8400-e29b-41d4-a716-446655440000", false},
		} {
			t.Run(tc.name, func(t *testing.T) { require.Equal(t, tc.blocked, cardguard.ContainsPAN(tc.value)) })
		}
	})
	t.Run("OR-J12-S14/a-card-number-in-any-field-of-a-card-save-or-invoice-payment-is-refused", func(t *testing.T) {
		// Each refusal below is its own purchase request; the purchase limit is
		// not under test.
		a, journal := newNMIWorld(t, func(w *world) {
			w.cfg.RateLimits = paymentLimitOnly
		})
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		psp := psps.Items[0].ID
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "firewalled", DisplayName: "Firewalled"})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000)}})
		require.NoError(t, err)
		checkout := func(payment billing.PaymentParams, reusable *bool) billing.CreateMyCheckoutSessionParams {
			return billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(decUSD(10_000_000)), Payment: &payment, Reusable: reusable}
		}
		const pan = "4111 1111 1111 1111"
		holding := func(field, value string) *billing.BillingDetails {
			details, address := &billing.BillingDetails{}, &billing.BillingAddress{}
			*map[string]**string{"name": &details.Name, "email": &details.Email, "phone": &details.Phone,
				"address.line1": &address.Line1, "address.line2": &address.Line2, "address.city": &address.City,
				"address.state": &address.State, "address.postal_code": &address.PostalCode, "address.country": &address.Country}[field] = ptr(value)
			if *address != (billing.BillingAddress{}) {
				details.Address = address
			}
			return details
		}
		refused := func(path string, body any, param string, headers ...map[string]string) {
			t.Helper()
			status, raw := a.request(t, http.MethodPost, path, a.aliceToken, body, headers...)
			require.Equal(t, http.StatusBadRequest, status, "%s: %s", param, raw)
			var answer struct {
				Error struct {
					Code  billing.ErrorCode `json:"code"`
					Param *string           `json:"param"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal(raw, &answer))
			require.Equal(t, billing.CodeInvalidParam, answer.Error.Code, param)
			require.Equal(t, ptr(param), answer.Error.Param)
			require.NotContains(t, withoutRequestID(raw), "4111", "the refusal never echoes the number")
			require.NotContains(t, withoutRequestID(raw), "378282246310005", "the refusal never echoes the number")
		}
		calls := len(journal.core.Calls())
		// A token save carries no card, and an invoice payment names a token:
		// neither exempts any billing detail.
		for _, field := range []string{"name", "email", "phone", "address.line1", "address.line2", "address.city", "address.state", "address.postal_code", "address.country"} {
			token := journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"})
			refused("/v1/me/payment-methods", billing.CreatePaymentMethodParams{PSPID: psp, Token: token, BillingDetails: holding(field, pan)}, "billing_details."+field)
			refused("/v1/me/checkout-sessions", checkout(billing.PaymentParams{Token: token, BillingDetails: holding(field, pan)}, ptr(false)), "payment.billing_details."+field, map[string]string{"Idempotency-Key": "firewall-" + field})
		}
		// An Amex number behind a + is no phone number, in the phone too.
		for _, field := range []string{"name", "email", "phone", "address.line1", "address.line2", "address.city", "address.state", "address.postal_code", "address.country"} {
			const plusPAN = "+378282246310005"
			token := journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"})
			refused("/v1/me/payment-methods", billing.CreatePaymentMethodParams{PSPID: psp, Token: token, BillingDetails: holding(field, plusPAN)}, "billing_details."+field, map[string]string{"Idempotency-Key": "firewall-plus-save-" + field})
			refused("/v1/me/checkout-sessions", checkout(billing.PaymentParams{Token: token, BillingDetails: holding(field, plusPAN)}, ptr(false)), "payment.billing_details."+field, map[string]string{"Idempotency-Key": "firewall-plus-invoice-" + field})
		}
		for _, table := range []string{"provider_intents", "idempotency_keys"} {
			var count int
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, table}.Sanitize()+" WHERE merchant_id=$1", a.alpha.MerchantID().UUID()).Scan(&count))
			require.Zero(t, count, table)
		}
		refused("/v1/me/payment-methods", billing.CreatePaymentMethodParams{PSPID: psp, Token: "4111111111111111"}, "token")
		refused("/v1/me/checkout-sessions", checkout(billing.PaymentParams{ReturnURL: alphaSite + "/return?card=4111111111111111"}, nil), "payment.return_url", map[string]string{"Idempotency-Key": "firewall-return-url"})
		refused("/v1/me/checkout-sessions", checkout(billing.PaymentParams{TokenSymbol: pan}, nil), "payment.token_symbol", map[string]string{"Idempotency-Key": "firewall-token-symbol"})

		require.Len(t, journal.core.Calls(), calls, "nothing reached NMI")
		require.Empty(t, journal.core.Vaults())
		status, raw := a.request(t, http.MethodGet, "/v1/me/payment-methods", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var methods billing.ListPage[billing.PaymentMethod]
		require.NoError(t, json.Unmarshal(raw, &methods))
		require.Empty(t, methods.Items, "nothing was stored")
		invoices, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: billing.CustomerID(uuid.MustParse(a.alice.ID))})
		require.NoError(t, err)
		require.Empty(t, invoices.Items)
	})
	t.Run("OR-J12-S16/legitimate-values-pass-the-firewall-on-every-card-route", func(t *testing.T) {
		a, journal := newNMIWorld(t, func(w *world) {
			w.cfg.RateLimits = paymentLimitOnly
		})
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		psp := psps.Items[0].ID
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "firewall-legit", DisplayName: "Firewall legit"})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.

			// A German mobile in E.164 is 13 digits that pass Luhn; a UUID, a Solana
			// address and a long numeric order id hold no card either.
			FixedPriceTerms{UnitAmount: decUSD(10_000_000)}})
		require.NoError(t, err)

		const phone, solana, invoiceRef = "+4915112345678", "4Nd1mBQtrMJVYVfKf2PJy9NZUZdTAsp7D4xWLs4gDB4T", "1234567890123456789"
		reference := uuid.NewString()
		legit := &billing.BillingDetails{Name: ptr("Alice Buyer"), Phone: ptr(phone), Address: &billing.BillingAddress{Line1: ptr(solana), Line2: ptr(reference), Country: ptr("DE")}}
		const firewall = "a card number is accepted only in a card field"
		type answer struct {
			Error struct {
				Code    billing.ErrorCode `json:"code"`
				Message string            `json:"message"`
				Param   *string           `json:"param"`
			} `json:"error"`
		}
		read := func(raw []byte) answer {
			var out answer
			_ = json.Unmarshal(raw, &out)
			return out
		}
		refused := func(method, path string, body any, param string, headers ...map[string]string) {
			t.Helper()
			status, raw := a.request(t, method, path, a.aliceToken, body, headers...)
			require.Equal(t, http.StatusBadRequest, status, "%s %s: %s", method, param, raw)
			got := read(raw)
			require.Equal(t, firewall, got.Error.Message, param)
			require.Equal(t, ptr(param), got.Error.Param)
			require.NotContains(t, withoutRequestID(raw), "4111")
		}
		passed := func(status int, raw []byte) {
			t.Helper()
			require.NotEqual(t, firewall, read(raw).Error.Message, "%d: %s", status, raw)
		}

		status, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, billing.CreatePaymentMethodParams{PSPID: psp,
			Token: journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"}), BillingDetails: legit})
		require.Equal(t, http.StatusCreated, status, "legitimate billing details are saved: %s", raw)
		var method billing.PaymentMethod
		require.NoError(t, json.Unmarshal(raw, &method))
		status, raw = a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, billing.CreatePaymentMethodParams{PSPID: psp,
			Token: journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4343", Exp: "1235"}), BillingDetails: &billing.BillingDetails{Phone: ptr("+4915112345678"), Address: legit.Address}})
		require.Equal(t, http.StatusCreated, status, "an E.164 phone is saved, Luhn-valid or not: %s", raw)
		refused(http.MethodPatch, "/v1/me/payment-methods/"+method.ID.String(), billing.UpdatePaymentMethodParams{BillingDetails: &billing.BillingDetails{Phone: ptr("4111 1111 1111 1111")}}, "billing_details.phone")
		status, raw = a.request(t, http.MethodPatch, "/v1/me/payment-methods/"+method.ID.String(), a.aliceToken, billing.UpdatePaymentMethodParams{BillingDetails: legit})
		passed(status, raw)
		refused(http.MethodPost, "/v1/me/payment-methods/"+method.ID.String()+"/confirm", billing.ConfirmPaymentMethodParams{Capture: &billing.CardVaultCaptureReference{CardVaultID: reference, SessionID: "ps_" + solana, Token: "4111111111111111"}}, "capture.token")
		status, raw = a.request(t, http.MethodPost, "/v1/me/payment-methods/"+method.ID.String()+"/confirm", a.aliceToken, billing.ConfirmPaymentMethodParams{Capture: &billing.CardVaultCaptureReference{CardVaultID: reference, SessionID: "ps_" + solana, Token: "pm_" + solana}})
		passed(status, raw)

		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}})
		require.Contains(t, []int{http.StatusOK, http.StatusCreated}, status, string(raw))
		invoice := readCheckout(t, raw)
		pay := "/v1/me/checkout-sessions/" + invoice.ID.String() + "/pay"
		token := journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"})
		refused(http.MethodPost, pay, billing.PayParams{Payment: billing.PaymentParams{Token: token, BillingDetails: &billing.BillingDetails{Phone: ptr("4111111111111111")}}, ExpectedTotal: decUSD(10_000_000), Reusable: ptr(false)}, "payment.billing_details.phone", map[string]string{"Idempotency-Key": "firewall-pay-refused"})
		status, raw = a.request(t, http.MethodPost, pay, a.aliceToken, billing.PayParams{Payment: billing.PaymentParams{Token: token, BillingDetails: legit}, ExpectedTotal: decUSD(10_000_000), Reusable: ptr(false)}, map[string]string{"Idempotency-Key": "firewall-pay"})
		require.Equal(t, http.StatusOK, status, "legitimate billing details pay: %s", raw)
		status, raw = a.request(t, http.MethodPost, pay, a.aliceToken, billing.PayParams{Payment: billing.PaymentParams{ReturnURL: alphaSite + "/return?invoice=" + invoiceRef}, ExpectedTotal: decUSD(10_000_000)}, map[string]string{"Idempotency-Key": "firewall-pay-return"})
		passed(status, raw)

		// A card number as an unknown field's name is not echoed, and a test
		// header is never stored on the card.
		status, raw = a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, map[string]any{"psp_id": psp, "4111111111111111": "x"})
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Equal(t, billing.CodeUnknownField, read(raw).Error.Code)
		require.NotContains(t, withoutRequestID(raw), "4111")
		status, raw = a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, billing.CreatePaymentMethodParams{PSPID: psp,
			Token: journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4343", Exp: "1235"}), BillingDetails: legit}, map[string]string{"X-E2E-Run-ID": "run-4111111111111111"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		var tagged billing.PaymentMethod
		require.NoError(t, json.Unmarshal(raw, &tagged))
		var details []byte
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT billing_details FROM "+pgx.Identifier{a.schema, "payment_methods"}.Sanitize()+" WHERE merchant_id=$1 AND id=$2", a.alpha.MerchantID().UUID(), tagged.ID.UUID()).Scan(&details))
		require.NotContains(t, string(details), "4111")
		require.NotContains(t, string(details), "e2e_run_id")
	})
	t.Run("OR-J12-S216/a-card-number-in-a-merchant-invoice-is-refused-and-creates-nothing", func(t *testing.T) {
		a, _ := newPaymentWorld(t, func(w *world) { declareCheckoutPage(t, &w.cfg, &w.deps) })
		price := hostProduct(t, a.alpha, "pan-invoice")
		customer := customerOf(a.alice)
		create := func(remote bool, key string, pay billing.InvoicePayURLParams) error {
			params := billing.CreateInvoiceParams{CustomerID: customer, Lines: []billing.LineParams{{PriceID: price.ID}}, PayURL: &pay}
			var err error
			if remote {
				_, err = a.alphaRemote.Invoices().Create(t.Context(), params, openrails.WithIdempotencyKey(key))
			} else {
				_, err = a.alpha.Invoices().Create(t.Context(), params, openrails.WithIdempotencyKey(key))
			}
			return err
		}
		// Each return URL is on alpha's own site: only the number refuses it.
		for i, tc := range []struct {
			param string
			pay   billing.InvoicePayURLParams
		}{
			{"pay_url.success_url", billing.InvoicePayURLParams{SuccessURL: alphaSite + "/done?card=4111111111111111"}},
			{"pay_url.cancel_url", billing.InvoicePayURLParams{SuccessURL: alphaSite + "/done", CancelURL: ptr(alphaSite + "/cart?card=4111-1111-1111-1111")}},
		} {
			// Over HTTP and in process alike.
			for _, remote := range []bool{true, false} {
				err := create(remote, fmt.Sprintf("pan-invoice-%d-%t", i, remote), tc.pay)
				var refused *billing.StatusError
				require.ErrorAs(t, err, &refused, "%s remote=%t", tc.param, remote)
				require.Equal(t, http.StatusBadRequest, refused.Status)
				require.Equal(t, billing.CodeInvalidParam, refused.Code)
				require.Equal(t, ptr(tc.param), refused.Param)
				require.NotContains(t, refused.Message, "4111", "the refusal never echoes the number")
			}
		}
		invoices, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Empty(t, invoices.Items, "nothing was created")
		require.NoError(t, create(true, "pan-free-invoice", billing.InvoicePayURLParams{SuccessURL: alphaSite + "/done?invoice={INVOICE_ID}", CancelURL: ptr(alphaSite + "/cart")}),
			"the same return URLs without the number are the merchant's own")
	})
	t.Run("OR-J38-S36/ccbill-references-import-and-export-unchanged", func(t *testing.T) {
		iw := bootImportWorld(t, "ccbill")
		product, err := invoke[*billing.Product](t.Context(), iw.alphaRemote, "CreateProduct", billing.CreateProductParams{Key: "legacy-ccbill", DisplayName: "Legacy CCBill", Entitlements: []string{"legacy:member"}})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), iw.alphaRemote, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product.ID, Key: "legacy-monthly", PSP: "ccbill", FlexID: "681cb38f-afb9-4665-931f-2b896072178a", RecurringBillingOptionID: "0000000023", UnitAmount: ptr(decUSD(23_000_000)), Currency: "USD", BillingIntervalHours: ptr(720), Archived: true})
		require.NoError(t, err)
		customer := billing.CustomerID(uuid.MustParse(iw.alice.ID))
		ended := iw.clock.Now().Add(-30 * 24 * time.Hour)
		book := billing.DeclaredBilling{AsOf: iw.clock.Now(), DefaultPSP: billing.PSPRef{Key: "ccbill"}, Customers: []billing.DeclaredCustomer{{Customer: customer}}}
		// CCBill's own ids pass the Luhn check: they are no card numbers.
		references := []string{"510000000000000008", "520000000000000007"}
		for i, ref := range references {
			book.Subscriptions = append(book.Subscriptions, billing.DeclaredSubscription{SourceID: fmt.Sprintf("ccbill-%d", i), Customer: customer, Price: price.ID, Rail: "ccbill", RailSubscriptionID: ref,
				End: &billing.DeclaredEnd{At: ended, CancelType: billing.CancelTypeExpired}})
		}
		result, err := iw.alphaRemote.Merchant().Import(t.Context(), book)
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"ccbill-0", "ccbill-1"}, result.Imported)
		require.Empty(t, result.Blocked)
		result, err = iw.alphaRemote.Merchant().Import(t.Context(), book)
		require.NoError(t, err)
		require.Empty(t, result.Imported)
		require.ElementsMatch(t, []string{"ccbill-0", "ccbill-1"}, result.Skipped)
		subscriptions, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), iw.alphaRemote, "ListSubscriptions", billing.SubscriptionListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Len(t, subscriptions.Items, 2)
		found := make([]string, 0, 2)
		for _, sub := range subscriptions.Items {
			require.NotNil(t, sub.RailSubscriptionID)
			found = append(found, *sub.RailSubscriptionID)
		}
		require.ElementsMatch(t, references, found)
		// The archive carries them out and in again; a card number in their
		// place refuses the restore.
		archive := archiveBytes(t, iw.alphaRemote)
		_, restored := archiveTarget(t, iw.world)
		forged := forgedArchive(t, archive, "subscriptions", func(row map[string]*string) {
			if v := row["rail_subscription_id"]; v != nil && *v == references[0] {
				row["rail_subscription_id"] = new("5100000000000008")
			}
		})
		require.NotEqual(t, archive, forged)
		_, err = importArchive(t.Context(), restored, bytes.NewReader(forged))
		var refusedArchive *billing.StatusError
		require.ErrorAs(t, err, &refusedArchive)
		require.Equal(t, billing.CodeBillingArchiveInvalidArtifact, refusedArchive.Code)
		require.Equal(t, "subscriptions", refusedArchive.Metadata["table"])
		_, err = importArchive(t.Context(), restored, bytes.NewReader(archive))
		require.NoError(t, err, "archive validation must accept the same provider references")
		kept, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), restored, "ListSubscriptions", billing.SubscriptionListParams{CustomerID: customer})
		require.NoError(t, err)
		found = found[:0]
		for _, sub := range kept.Items {
			found = append(found, *sub.RailSubscriptionID)
		}
		require.ElementsMatch(t, references, found)
		for _, field := range []string{"typed-reference", "cancel-type", "contact", "method-source"} {
			t.Run(field, func(t *testing.T) {
				refused := book
				refused.Subscriptions = []billing.DeclaredSubscription{book.Subscriptions[0]}
				refused.Subscriptions[0].SourceID = "refused-" + field
				refused.Subscriptions[0].RailSubscriptionID = "not-a-card"
				refused.Subscriptions[0].End = &billing.DeclaredEnd{At: ended}
				switch field {
				case "typed-reference":
					refused.Subscriptions[0].RailSubscriptionID = "5100000000000008"
				case "cancel-type":
					refused.Subscriptions[0].End.CancelType = "5200-0000-0000-0007"
				case "contact":
					refused.Customers = []billing.DeclaredCustomer{{Customer: customer, Contact: &billing.DeclaredContact{Name: "card 5200 0000 0000 0007"}}}
				case "method-source":
					refused.PaymentMethods = []billing.DeclaredPaymentMethod{{SourceID: "5200000000000007", Customer: customer, Rail: billing.RailCCBill, RailCustomerRef: "not-a-card", RailMethodRef: "not-a-card"}}
				}
				_, err := iw.alphaRemote.Merchant().Import(t.Context(), refused)
				require.Error(t, err)
				var apiErr *billing.StatusError
				require.ErrorAs(t, err, &apiErr)
				require.Equal(t, http.StatusBadRequest, apiErr.Status)
				require.Equal(t, billing.CodeInvalidParam, apiErr.Code)
				require.Contains(t, apiErr.Message, "card-number-shaped")
				require.False(t, strings.Contains(apiErr.Message, "5100000000000008"))
				after, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), iw.alphaRemote, "ListSubscriptions", billing.SubscriptionListParams{CustomerID: customer})
				require.NoError(t, err)
				require.Len(t, after.Items, 2, "a refused book must not write a subscription")
			})
		}
	})
}

// requestIDField is an answer's random request id, which can hold "4111" by
// chance: echo checks read the answer without it.
var requestIDField = regexp.MustCompile(`"request_id":"[^"]*"`)

func withoutRequestID(raw []byte) string { return requestIDField.ReplaceAllString(string(raw), "") }
