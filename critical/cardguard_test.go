//go:build integration

package critical_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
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
		for _, table := range []string{"actions", "idempotency_keys"} {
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
		// Exercise an end time PostgreSQL rounds up to the next microsecond.
		ended := iw.clock.Now().Add(-30 * 24 * time.Hour).Truncate(time.Microsecond).Add(750 * time.Nanosecond)
		book := billing.DeclaredBilling{AsOf: iw.clock.Now(), DefaultPSP: billing.PSPRef{Key: "ccbill"}, Customers: []billing.DeclaredCustomer{{Customer: customer}}}
		// CCBill's own ids pass the Luhn check: they are no card numbers.
		references := []string{"510000000000000008", "520000000000000007"}
		for i, ref := range references {
			book.Subscriptions = append(book.Subscriptions, billing.DeclaredSubscription{SourceID: fmt.Sprintf("ccbill-%d", i), Customer: customer, Price: price.ID, Rail: "ccbill", RailSubscriptionID: ref,
				End: &billing.DeclaredEnd{At: ended, EndReason: billing.EndReasonDunningExhausted}})
		}
		result, err := iw.alphaRemote.Merchant().Import(t.Context(), book)
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"ccbill-0", "ccbill-1"}, result.Imported)
		require.Empty(t, result.Blocked)
		result, err = iw.alphaRemote.Merchant().Import(t.Context(), book)
		require.NoError(t, err)
		require.Empty(t, result.Imported)
		require.ElementsMatch(t, []string{"ccbill-0", "ccbill-1"}, result.Skipped, "%+v", result)
		require.Empty(t, result.Updated)
		require.Empty(t, result.Blocked)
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
		for _, field := range []string{"typed-reference", "end-reason", "contact", "method-source"} {
			t.Run(field, func(t *testing.T) {
				refused := book
				refused.Subscriptions = []billing.DeclaredSubscription{book.Subscriptions[0]}
				refused.Subscriptions[0].SourceID = "refused-" + field
				refused.Subscriptions[0].RailSubscriptionID = "not-a-card"
				refused.Subscriptions[0].End = &billing.DeclaredEnd{At: ended}
				switch field {
				case "typed-reference":
					refused.Subscriptions[0].RailSubscriptionID = "5100000000000008"
				case "end-reason":
					refused.Subscriptions[0].End.EndReason = "5200-0000-0000-0007"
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

type syncedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestPCIComplianceDirectCard(t *testing.T) {
	const (
		visaPAN = "4532015112830366"
		visaCVC = "847"
		amexPAN = "378282246310005"
		amexCVC = "8473"
	)
	cardBody := func(number, cvc string) map[string]any {
		return map[string]any{
			"number":    number,
			"exp_month": 12,
			"exp_year":  2035,
			"cvc":       cvc,
		}
	}
	readErrCode := func(t *testing.T, raw []byte) billing.ErrorCode {
		t.Helper()
		var env struct {
			Error struct {
				Code billing.ErrorCode `json:"code"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(raw, &env), string(raw))
		return env.Error.Code
	}

	t.Run("saq_a-default-refuses-direct-card-on-all-four-routes", func(t *testing.T) {
		a, journal := newNMIWorld(t, func(w *world) {
			w.cfg.RateLimits = paymentLimitOnly
		})
		// Public GET /v1/config must not leak pci_compliance.
		status, pubRaw := a.request(t, http.MethodGet, "/v1/config", "", nil)
		require.Equal(t, http.StatusOK, status, string(pubRaw))
		require.NotContains(t, string(pubRaw), "pci_compliance")

		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		psp := psps.Items[0].ID

		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "saqa-item", DisplayName: "SAQ A Item"})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: product.ID, Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000)},
		})
		require.NoError(t, err)

		// Create an open checkout session and an open invoice (without payment)
		// so we can test /pay on both under saq_a.
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines: []billing.LineParams{{PriceID: price.ID}},
		})
		require.Equal(t, http.StatusCreated, status, string(raw))
		openCheckout := readCheckout(t, raw)

		openInvoice, err := a.alpha.Invoices().Create(t.Context(), billing.CreateInvoiceParams{
			CustomerID: customerOf(a.alice),
			Lines:      []billing.LineParams{{PriceID: price.ID}},
		}, openrails.WithIdempotencyKey("saqa-open-inv"))
		require.NoError(t, err)

		callsBefore := len(journal.core.Calls())
		countRows := func(table string) int {
			var n int
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, table}.Sanitize()+" WHERE merchant_id=$1", a.alpha.MerchantID().UUID()).Scan(&n))
			return n
		}
		actionsBefore := countRows("actions")
		idemBefore := countRows("idempotency_keys")
		methodsBefore := countRows("payment_methods")
		paymentsBefore := countRows("payments")
		attemptsBefore := countRows("payment_attempts")

		// 1. POST /v1/me/payment-methods
		status, raw = a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, map[string]any{
			"psp_id":          psp,
			"card":            cardBody(visaPAN, visaCVC),
			"billing_details": billedTo("US", "10001"),
		}, map[string]string{"Idempotency-Key": "saqa-save-card"})
		require.Equal(t, http.StatusForbidden, status, string(raw))
		require.Equal(t, billing.CodeDirectCardNotEnabled, readErrCode(t, raw))
		require.NotContains(t, withoutRequestID(raw), visaPAN)

		// 2. POST /v1/me/checkout-sessions
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, map[string]any{
			"lines":          []billing.LineParams{{PriceID: price.ID}},
			"expected_total": decUSD(10_000_000),
			"payment": map[string]any{
				"card":            cardBody(visaPAN, visaCVC),
				"billing_details": billedTo("US", "10001"),
			},
		}, map[string]string{"Idempotency-Key": "saqa-checkout-create"})
		require.Equal(t, http.StatusForbidden, status, string(raw))
		require.Equal(t, billing.CodeDirectCardNotEnabled, readErrCode(t, raw))
		require.NotContains(t, withoutRequestID(raw), visaPAN)

		// 3. POST /v1/me/checkout-sessions/{id}/pay
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+openCheckout.ID.String()+"/pay", a.aliceToken, map[string]any{
			"expected_total": decUSD(10_000_000),
			"payment": map[string]any{
				"card":            cardBody(visaPAN, visaCVC),
				"billing_details": billedTo("US", "10001"),
			},
		}, map[string]string{"Idempotency-Key": "saqa-checkout-pay"})
		require.Equal(t, http.StatusForbidden, status, string(raw))
		require.Equal(t, billing.CodeDirectCardNotEnabled, readErrCode(t, raw))
		require.NotContains(t, withoutRequestID(raw), visaPAN)

		// 4. POST /v1/me/invoices/{id}/pay
		status, raw = a.request(t, http.MethodPost, "/v1/me/invoices/"+openInvoice.ID.String()+"/pay", a.aliceToken, map[string]any{
			"expected_total": decUSD(10_000_000),
			"payment": map[string]any{
				"card":            cardBody(visaPAN, visaCVC),
				"billing_details": billedTo("US", "10001"),
			},
		}, map[string]string{"Idempotency-Key": "saqa-invoice-pay"})
		require.Equal(t, http.StatusForbidden, status, string(raw))
		require.Equal(t, billing.CodeDirectCardNotEnabled, readErrCode(t, raw))
		require.NotContains(t, withoutRequestID(raw), visaPAN)

		// Zero NMI calls and zero DB mutations from any of the four refusals.
		require.Len(t, journal.core.Calls(), callsBefore, "saq_a refusal must never contact NMI")
		require.Equal(t, actionsBefore, countRows("actions"))
		require.Equal(t, idemBefore, countRows("idempotency_keys"))
		require.Equal(t, methodsBefore, countRows("payment_methods"))
		require.Equal(t, paymentsBefore, countRows("payments"))
		require.Equal(t, attemptsBefore, countRows("payment_attempts"))
	})

	t.Run("saq_d-nmi-without-tokenization-key-end-to-end-and-negative-pci-audit", func(t *testing.T) {
		logs := &syncedBuffer{}
		a, journal := newNMIWorld(t, func(w *world) {
			w.cfg.PCICompliance = billing.PCIComplianceSAQD
			w.cfg.RateLimits = paymentLimitOnly
			w.deps.Logger = slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			m := cfgMerchant(w.cfg, "alpha")
			// Explicitly omit TokenizationKey to verify SAQ D direct-card works without Collect.js.
			m.PSPs = billing.PSPs{
				"nmi": billing.NMIPSP{
					GatewayID:            "critical-gateway",
					Environment:          billing.EnvironmentTest,
					SecurityKey:          "critical-nmi-key",
					WebhookSigningSecret: "critical-nmi-webhook",
				}.PSPConfig(),
			}
			setCfgMerchant(&w.cfg, "alpha", m)
		})

		// Public GET /v1/config must not leak pci_compliance.
		status, pubRaw := a.request(t, http.MethodGet, "/v1/config", "", nil)
		require.Equal(t, http.StatusOK, status, string(pubRaw))
		require.NotContains(t, string(pubRaw), "pci_compliance")

		// Customer GET /v1/me/config advertises NMI with flow="card", direct_card=true, config=nil.
		status, meCfgRaw := a.request(t, http.MethodGet, "/v1/me/config", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(meCfgRaw))
		var meCfg billing.CustomerConfig
		require.NoError(t, json.Unmarshal(meCfgRaw, &meCfg))
		require.Len(t, meCfg.Payment.PSPs, 1)
		pspCfg := meCfg.Payment.PSPs[0]
		require.Equal(t, billing.RailNMI, pspCfg.Rail)
		require.Equal(t, "card", pspCfg.Flow)
		require.True(t, pspCfg.DirectCard)
		require.Nil(t, pspCfg.Config)

		var responses [][]byte
		recordResp := func(raw []byte) { responses = append(responses, raw) }

		// 1. Save card (Amex PAN + 4-digit CVC) via direct-card pass-through.
		status, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, map[string]any{
			"psp_id":          pspCfg.PSPID,
			"card":            cardBody(amexPAN, amexCVC),
			"billing_details": billedTo("US", "10001"),
		}, map[string]string{"Idempotency-Key": "saqd-save-amex"})
		recordResp(raw)
		require.Equal(t, http.StatusCreated, status, string(raw))
		var savedPM billing.PaymentMethod
		require.NoError(t, json.Unmarshal(raw, &savedPM))
		require.Equal(t, billing.PaymentMethodActive, savedPM.Status)
		require.NotNil(t, savedPM.Card)
		require.Equal(t, "amex", *savedPM.Card.Brand)
		require.Equal(t, "0005", *savedPM.Card.Last4)
		require.Equal(t, 12, *savedPM.Card.ExpMonth)
		require.Equal(t, 2035, *savedPM.Card.ExpYear)

		// Create distinct products/prices for one-time checkout, recurring checkout, and invoice pay.
		oneTimeProd1, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "saqd-ot-1", DisplayName: "One-time 1"})
		require.NoError(t, err)
		oneTimePrice, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: oneTimeProd1.ID, Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(12_000_000)},
		})
		require.NoError(t, err)
		oneTimeProd2, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "saqd-ot-2", DisplayName: "One-time 2"})
		require.NoError(t, err)
		oneTimePrice2, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: oneTimeProd2.ID, Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(13_000_000)},
		})
		require.NoError(t, err)
		recProd, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "saqd-rec", DisplayName: "Monthly Plan"})
		require.NoError(t, err)
		recPrice, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: recProd.ID, Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(19_000_000), BillingIntervalHours: ptr(720)},
		})
		require.NoError(t, err)

		// 2. One-time checkout create+pay (purchase-scoped, reusable: false).
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, map[string]any{
			"lines":          []billing.LineParams{{PriceID: oneTimePrice.ID}},
			"expected_total": decUSD(12_000_000),
			"reusable":       false,
			"payment": map[string]any{
				"card":            cardBody(visaPAN, visaCVC),
				"billing_details": billedTo("US", "10001"),
			},
		}, map[string]string{"Idempotency-Key": "saqd-checkout-ot-1"})
		recordResp(raw)
		require.Equal(t, http.StatusCreated, status, string(raw))
		cs1 := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionComplete, cs1.Status)
		require.Equal(t, billing.PaymentIntentSucceeded, cs1.Payment.Status)

		// 3. One-time checkout two-step pay (reusable: true saves the card).
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines: []billing.LineParams{{PriceID: oneTimePrice2.ID}},
		})
		recordResp(raw)
		require.Equal(t, http.StatusCreated, status, string(raw))
		cs2 := readCheckout(t, raw)
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+cs2.ID.String()+"/pay", a.aliceToken, map[string]any{
			"expected_total": decUSD(13_000_000),
			"reusable":       true,
			"payment": map[string]any{
				"card":            cardBody(visaPAN, visaCVC),
				"billing_details": billedTo("US", "10001"),
			},
		}, map[string]string{"Idempotency-Key": "saqd-checkout-ot-2"})
		recordResp(raw)
		require.Equal(t, http.StatusOK, status, string(raw))
		cs2Paid := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionComplete, cs2Paid.Status)
		require.Equal(t, billing.PaymentIntentSucceeded, cs2Paid.Payment.Status)
		require.NotNil(t, cs2Paid.Payment.PaymentMethodID)

		// 4. Recurring checkout pay via direct card.
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, map[string]any{
			"lines":          []billing.LineParams{{PriceID: recPrice.ID}},
			"expected_total": decUSD(19_000_000),
			"payment": map[string]any{
				"card":            cardBody(visaPAN, visaCVC),
				"billing_details": billedTo("US", "10001"),
			},
		}, map[string]string{"Idempotency-Key": "saqd-checkout-rec"})
		recordResp(raw)
		require.Equal(t, http.StatusCreated, status, string(raw))
		csRec := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionComplete, csRec.Status)
		require.Equal(t, billing.PaymentIntentSucceeded, csRec.Payment.Status)
		subs, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), a.alpha, "ListSubscriptions", billing.SubscriptionListParams{CustomerID: customerOf(a.alice)})
		require.NoError(t, err)
		require.Len(t, subs.Items, 1)
		require.Equal(t, billing.SubscriptionActive, subs.Items[0].Status)

		// 5. Merchant invoice pay via direct card.
		invProd, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "saqd-inv-prod", DisplayName: "Invoice Item"})
		require.NoError(t, err)
		invPrice, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: invProd.ID, Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(14_000_000)},
		})
		require.NoError(t, err)
		inv, err := a.alpha.Invoices().Create(t.Context(), billing.CreateInvoiceParams{
			CustomerID: customerOf(a.alice),
			Lines:      []billing.LineParams{{PriceID: invPrice.ID}},
		}, openrails.WithIdempotencyKey("saqd-create-inv"))
		require.NoError(t, err)
		status, raw = a.request(t, http.MethodPost, "/v1/me/invoices/"+inv.ID.String()+"/pay", a.aliceToken, map[string]any{
			"expected_total": decUSD(14_000_000),
			"reusable":       false,
			"payment": map[string]any{
				"card":            cardBody(amexPAN, amexCVC),
				"billing_details": billedTo("US", "10001"),
			},
		}, map[string]string{"Idempotency-Key": "saqd-pay-inv"})
		recordResp(raw)
		require.Equal(t, http.StatusOK, status, string(raw))
		var paidInv billing.Invoice
		require.NoError(t, json.Unmarshal(raw, &paidInv))
		require.Equal(t, billing.InvoicePaid, paidInv.Status)

		// 5b. NMI's read after the vault is created fails once: the card keeps the billing id the vault intent created.
		journal.core.FailRequests(func(r *http.Request) bool {
			return r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/customers/")
		}, http.StatusBadGateway, 1)
		status, raw = a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, map[string]any{
			"psp_id":          pspCfg.PSPID,
			"card":            cardBody(visaPAN, visaCVC),
			"billing_details": billedTo("US", "10001"),
		}, map[string]string{"Idempotency-Key": "saqd-save-read-lost"})
		recordResp(raw)
		require.Equal(t, http.StatusCreated, status, string(raw))
		var lostRead billing.PaymentMethod
		require.NoError(t, json.Unmarshal(raw, &lostRead))
		var vaultRef, methodRef *string
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT rail_customer_ref, rail_method_ref FROM "+pgx.Identifier{a.schema, "payment_methods"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
			a.alpha.MerchantID().UUID(), lostRead.ID.UUID()).Scan(&vaultRef, &methodRef))
		require.NotNil(t, vaultRef)
		require.NotNil(t, methodRef)
		vault := journal.core.Vault(*vaultRef)
		require.NotNil(t, vault)
		require.NotEmpty(t, *methodRef)
		require.Equal(t, vault.BillingID, *methodRef)

		// 6. PAN firewall STILL enforced on non-card fields under saq_d.
		status, raw = a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, map[string]any{
			"psp_id":          pspCfg.PSPID,
			"card":            cardBody(visaPAN, visaCVC),
			"billing_details": map[string]any{"name": visaPAN, "address": map[string]any{"country": "US", "postal_code": "10001"}},
		}, map[string]string{"Idempotency-Key": "saqd-pan-in-name"})
		recordResp(raw)
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Equal(t, billing.CodeInvalidParam, readErrCode(t, raw))

		status, raw = a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, map[string]any{
			"psp_id": pspCfg.PSPID,
			"token":  visaPAN,
		}, map[string]string{"Idempotency-Key": "saqd-pan-in-token"})
		recordResp(raw)
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Equal(t, billing.CodeInvalidParam, readErrCode(t, raw))

		status, raw = a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, map[string]any{
			"psp_id":          pspCfg.PSPID,
			"card":            cardBody(visaPAN, visaCVC),
			"billing_details": billedTo("US", "10001"),
		}, map[string]string{"Idempotency-Key": "key-" + visaPAN})
		recordResp(raw)
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Equal(t, billing.CodeInvalidParam, readErrCode(t, raw))

		// 7. NEGATIVE PCI AUDIT: zero raw PAN or CVV anywhere in HTTP responses,
		// captured slog logs, or Postgres tables.
		// A CVC can be a number or a token in text. Dotted and hyphenated
		// identifiers and timestamp fragments are part of a larger token.
		cvcToken := regexp.MustCompile(`(?:^|[^\pL\pN_.-])` + amexCVC + `(?:$|[^\pL\pN_.-]|\.(?:$|[^\pL\pN_.-]))`)
		assertNoCVC := func(data, source string) {
			dec := json.NewDecoder(strings.NewReader(data))
			dec.UseNumber()
			for {
				token, err := dec.Token()
				if err == io.EOF {
					return
				}
				require.NoError(t, err, "invalid JSON in %s", source)
				switch token.(type) {
				case string, json.Number:
					require.NotRegexp(t, cvcToken, fmt.Sprint(token), "%s leaked Amex CVC", source)
				}
			}
		}
		for i, resp := range responses {
			require.NotContains(t, withoutRequestID(resp), visaPAN, "response %d leaked Visa PAN", i)
			require.NotContains(t, withoutRequestID(resp), amexPAN, "response %d leaked Amex PAN", i)
			assertNoCVC(string(resp), fmt.Sprintf("response %d", i))
		}
		allLogs := logs.String()
		require.NotContains(t, allLogs, visaPAN, "logs leaked Visa PAN")
		require.NotContains(t, allLogs, amexPAN, "logs leaked Amex PAN")
		assertNoCVC(allLogs, "logs")
		require.NotContains(t, allLogs, "ccnumber", "logs leaked ccnumber form key")

		for _, table := range []string{"actions", "idempotency_keys", "payment_methods", "payments", "payment_attempts", "checkout_sessions", "invoices"} {
			rows, err := a.pool.Query(t.Context(), "SELECT row_to_json(t)::text FROM "+pgx.Identifier{a.schema, table}.Sanitize()+" t WHERE merchant_id=$1", a.alpha.MerchantID().UUID())
			require.NoError(t, err, table)
			for rows.Next() {
				var rowJSON string
				require.NoError(t, rows.Scan(&rowJSON))
				require.NotContains(t, rowJSON, visaPAN, "table %s leaked Visa PAN", table)
				require.NotContains(t, rowJSON, amexPAN, "table %s leaked Amex PAN", table)
				assertNoCVC(rowJSON, "table "+table)
				require.NotContains(t, rowJSON, "ccnumber", "table %s leaked ccnumber", table)
			}
			require.NoError(t, rows.Err())
			rows.Close()
		}

		// 8. Merchant archive export + screen succeeds cleanly with zero shape/PAN violations.
		checkBookedSales(t, a)
		archive := archiveBytes(t, a.alphaRemote)
		require.NotContains(t, string(archive), visaPAN)
		require.NotContains(t, string(archive), amexPAN)
		_, restored := archiveTarget(t, a.world)
		_, err = importArchive(t.Context(), restored, bytes.NewReader(archive))
		require.NoError(t, err)
	})

	t.Run("saq_d-dual-mode-nmi-with-tokenization-key", func(t *testing.T) {
		a, journal := newNMIWorld(t, func(w *world) {
			w.cfg.PCICompliance = billing.PCIComplianceSAQD
			w.cfg.RateLimits = paymentLimitOnly
		})
		status, raw := a.request(t, http.MethodGet, "/v1/me/config", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var meCfg billing.CustomerConfig
		require.NoError(t, json.Unmarshal(raw, &meCfg))
		require.Len(t, meCfg.Payment.PSPs, 1)
		psp := meCfg.Payment.PSPs[0]
		require.Equal(t, "tokenize", psp.Flow)
		require.Equal(t, "critical-collect-key", psp.Config["tokenization_key"])
		require.True(t, psp.DirectCard)

		prodTok, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "dual-tok", DisplayName: "Dual Token"})
		require.NoError(t, err)
		priceTok, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: prodTok.ID, Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(11_000_000)},
		})
		require.NoError(t, err)
		prodDirect, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "dual-direct", DisplayName: "Dual Direct"})
		require.NoError(t, err)
		priceDirect, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: prodDirect.ID, Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(15_000_000)},
		})
		require.NoError(t, err)

		// Collect.js token works.
		tok := journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"})
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: priceTok.ID}},
			ExpectedTotal: ptr(decUSD(11_000_000)),
			Reusable:      ptr(false),
			Payment:       &billing.PaymentParams{Token: tok, BillingDetails: billedTo("US", "10001")},
		}, map[string]string{"Idempotency-Key": "dual-token-checkout"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		require.Equal(t, billing.CheckoutSessionComplete, readCheckout(t, raw).Status)

		// Direct card works on the exact same PSP.
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, map[string]any{
			"lines":          []billing.LineParams{{PriceID: priceDirect.ID}},
			"expected_total": decUSD(15_000_000),
			"reusable":       false,
			"payment": map[string]any{
				"card":            cardBody(visaPAN, visaCVC),
				"billing_details": billedTo("US", "10001"),
			},
		}, map[string]string{"Idempotency-Key": "dual-direct-checkout"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		require.Equal(t, billing.CheckoutSessionComplete, readCheckout(t, raw).Status)
	})

	t.Run("saq_d-plain-http-with-live-psp-requires-https", func(t *testing.T) {
		a := newAccountClassWorld(t, billing.PSPs{
			"nmi": billing.NMIPSP{
				GatewayID:            "live-gateway",
				Environment:          billing.EnvironmentLive,
				SecurityKey:          "critical-nmi-key",
				WebhookSigningSecret: "critical-nmi-webhook",
			}.PSPConfig(),
		}, nil, func(w *world) {
			w.cfg.PCICompliance = billing.PCIComplianceSAQD
			w.cfg.RateLimits = paymentLimitOnly
		})
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		pspID := psps.Items[0].ID

		status, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, map[string]any{
			"psp_id":          pspID,
			"card":            cardBody(visaPAN, visaCVC),
			"billing_details": billedTo("US", "10001"),
		}, map[string]string{"Idempotency-Key": "live-http-save"})
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Equal(t, billing.CodeCardRequiresHTTPS, readErrCode(t, raw))
	})

	t.Run("saq_d-stripe-and-custodial-nmi-reject-direct-card", func(t *testing.T) {
		vendor := newMerchantBT(t)
		a, _ := newPaymentWorld(t, func(w *world) {
			w.cfg.PCICompliance = billing.PCIComplianceSAQD
			w.cfg.RateLimits = paymentLimitOnly
			target, err := url.Parse(vendor.server.URL)
			require.NoError(t, err)
			wire := http.DefaultTransport.(*http.Transport).Clone()
			t.Cleanup(wire.CloseIdleConnections)
			w.deps.BasisTheoryTransport = custodianProbeWire{loopback: loopbackWire{target: target, wire: wire}, wire: wire}
			m := cfgMerchant(w.cfg, "alpha")
			m.CardVaults = map[string]billing.CardVaultDeclaration{
				"owned": {
					Kind:        "basis_theory",
					Environment: billing.EnvironmentTest,
					AccountID:   merchantBTTenant,
					Settings:    map[string]any{"public_api_key": "public-merchant"},
					Secrets:     map[string]string{"api_key": "private-merchant"},
				},
			}
			m.PSPs["nmi-custodial"] = billing.NMIPSP{
				GatewayID:            "custodial-gw",
				Environment:          billing.EnvironmentTest,
				CardVault:            "owned",
				SecurityKey:          "critical-nmi-key",
				WebhookSigningSecret: "critical-nmi-webhook",
			}.PSPConfig()
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		var stripeID, custodialID billing.PSPID
		for _, p := range psps.Items {
			switch p.Key {
			case "stripe":
				stripeID = p.ID
			case "nmi-custodial":
				custodialID = p.ID
			}
		}
		require.False(t, stripeID.IsZero())
		require.False(t, custodialID.IsZero())

		// Stripe rejects direct card on save.
		status, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, map[string]any{
			"psp_id":          stripeID,
			"card":            cardBody(visaPAN, visaCVC),
			"billing_details": billedTo("US", "10001"),
		}, map[string]string{"Idempotency-Key": "saqd-stripe-save"})
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Equal(t, billing.CodeInvalidParam, readErrCode(t, raw))

		// Custodial NMI rejects direct card on save.
		status, raw = a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, map[string]any{
			"psp_id":          custodialID,
			"card":            cardBody(visaPAN, visaCVC),
			"billing_details": billedTo("US", "10001"),
		}, map[string]string{"Idempotency-Key": "saqd-custodial-save"})
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Equal(t, billing.CodeInvalidParam, readErrCode(t, raw))

		// Both also reject direct card on checkout session create.
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "saqd-restrict", DisplayName: "Restrict"})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: product.ID, Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000)},
		})
		require.NoError(t, err)
		for name, pspID := range map[string]billing.PSPID{"stripe": stripeID, "custodial": custodialID} {
			status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, map[string]any{
				"lines":          []billing.LineParams{{PriceID: price.ID}},
				"expected_total": decUSD(10_000_000),
				"payment": map[string]any{
					"psp_id":          pspID,
					"card":            cardBody(visaPAN, visaCVC),
					"billing_details": billedTo("US", "10001"),
				},
			}, map[string]string{"Idempotency-Key": "saqd-restrict-" + name})
			require.Equal(t, http.StatusBadRequest, status, "%s: %s", name, raw)
			require.Equal(t, billing.CodeInvalidParam, readErrCode(t, raw), name)
		}
	})

	t.Run("saq_d-worker-pickup-without-card-terminates-cleanly-and-remains-payable", func(t *testing.T) {
		a, journal := newNMIWorld(t, func(w *world) {
			w.cfg.PCICompliance = billing.PCIComplianceSAQD
			w.cfg.RateLimits = paymentLimitOnly
		})
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		pspID := psps.Items[0].ID.UUID()

		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "saqd-worker", DisplayName: "Worker Pickup"})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: product.ID, Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(17_000_000)},
		})
		require.NoError(t, err)

		// Create an open checkout session.
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines: []billing.LineParams{{PriceID: price.ID}},
		})
		require.Equal(t, http.StatusCreated, status, string(raw))
		session := readCheckout(t, raw)

		// Enqueue an unsubmitted direct-card card_sale intent directly (simulating a
		// worker picking up an intent whose originating request died before submission).
		rt := internalengine.Graph(a.engine).Runtime
		mid := a.alpha.MerchantID()
		mctx := merchant.WithID(t.Context(), mid)
		instrument, err := payments.PSPVaultInstrument(mctx, rt.DB.Gen(mctx), mid.UUID(), pspID)
		require.NoError(t, err)
		now := a.clock.Now().UTC().Truncate(time.Microsecond)
		attemptID := uuidutil.NewV7()
		fpSum := sha256.Sum256([]byte("worker-pickup-no-card"))
		payload := payments.NMISalePayload{
			RequestFingerprint: hex.EncodeToString(fpSum[:]),
			Provider:           string(models.RailNMI),
			PSP:                "nmi",
			Amount:             17_000_000,
			Currency:           "USD",
			Description:        "Checkout " + session.ID.String(),
			UserID:             a.alice.ID,
			PaymentMethodID:    uuidutil.NewV7(),
			Instrument:         instrument,
			PaymentID:          uuidutil.NewV7(),
			AcceptedAt:         now,
			CheckoutSessionID:  session.ID.UUID(),
			NewCard:            true,
			DirectCard:         true,
			PurchaseScoped:     true,
			Card:               &models.Card{Brand: "visa", Last4: "0366", ExpMonth: 12, ExpYear: 2035},
		}
		enqueued, err := intents.NewStore(rt.DB).Enqueue(mctx, intents.EnqueueParams{
			MerchantID:     mid.UUID(),
			Provider:       string(models.RailNMI),
			PspID:          pspID,
			IntentType:     payments.TypeCardSale,
			OperationID:    attemptID,
			Payload:        payload,
			IdempotencyKey: checkout.NMISaleIdempotencyKey("order:" + attemptID.String()),
			NextAttemptAt:  now,
			Origin:         intents.OriginUser,
			OriginReason:   "purchase payment",
		})
		require.NoError(t, err)
		// Link the checkout session to this pending collection just like payCard does.
		_, err = rt.DB.Gen(mctx).StartCheckoutActionCollection(mctx, gen.StartCheckoutActionCollectionParams{
			MerchantID: mid.UUID(), ID: session.ID.UUID(), OperationID: enqueued.ID, PspID: pspID, Now: now,
		})
		require.NoError(t, err)

		callsBefore := len(journal.core.Calls())
		// Execute via the real intent runner WITHOUT cardguard.WithCard in context (worker pickup).
		finalAction, err := rt.IntentRunner().ExecuteNowByID(mctx, enqueued.ID)
		require.NoError(t, err)
		require.Len(t, journal.core.Calls(), callsBefore, "worker without card must never contact NMI")
		require.Equal(t, intents.StatusFailedTerminal, finalAction.Status)
		var ev map[string]any
		require.NoError(t, json.Unmarshal(finalAction.ResultEvidence, &ev))
		require.Equal(t, true, ev["not_executed"])
		require.Equal(t, true, ev["reenter_card"])

		// Checkout must return to requires_payment_method and remain payable.
		status, raw = a.request(t, http.MethodGet, "/v1/me/checkout-sessions/"+session.ID.String(), a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		afterWorker := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionOpen, afterWorker.Status)
		require.Equal(t, billing.PaymentIntentRequiresPaymentMethod, afterWorker.Payment.Status)

		// Now pay that exact same checkout session with a direct card and verify success!
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+session.ID.String()+"/pay", a.aliceToken, map[string]any{
			"expected_total": decUSD(17_000_000),
			"reusable":       false,
			"payment": map[string]any{
				"card":            cardBody(visaPAN, visaCVC),
				"billing_details": billedTo("US", "10001"),
			},
		}, map[string]string{"Idempotency-Key": "saqd-after-worker-reenter"})
		require.Equal(t, http.StatusOK, status, string(raw))
		repaid := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionComplete, repaid.Status)
		require.Equal(t, billing.PaymentIntentSucceeded, repaid.Payment.Status)
	})

	t.Run("saq_d-different-card-idempotency-key-conflict", func(t *testing.T) {
		a, journal := newNMIWorld(t, func(w *world) {
			w.cfg.PCICompliance = billing.PCIComplianceSAQD
			w.cfg.RateLimits = paymentLimitOnly
		})
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		pspID := psps.Items[0].ID

		// 1. Save card with Card A, retry same Idempotency-Key with Card B -> 422 idempotency_key_reused.
		status, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, map[string]any{
			"psp_id":          pspID,
			"card":            cardBody(visaPAN, visaCVC),
			"billing_details": billedTo("US", "10001"),
		}, map[string]string{"Idempotency-Key": "idem-diff-save"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		callsAfterSave := len(journal.core.Calls())

		status, raw = a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, map[string]any{
			"psp_id":          pspID,
			"card":            cardBody(amexPAN, amexCVC),
			"billing_details": billedTo("US", "10001"),
		}, map[string]string{"Idempotency-Key": "idem-diff-save"})
		require.Equal(t, http.StatusUnprocessableEntity, status, string(raw))
		require.Equal(t, billing.CodeIdempotencyKeyReused, readErrCode(t, raw))
		require.Len(t, journal.core.Calls(), callsAfterSave, "reused key with different card must not call NMI")

		// 2. Checkout create+pay with Card A, retry same Idempotency-Key with Card B -> 422 idempotency_key_reused.
		prod1, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "idem-cs-1", DisplayName: "Idem CS 1"})
		require.NoError(t, err)
		price1, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: prod1.ID, Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000)},
		})
		require.NoError(t, err)
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, map[string]any{
			"lines":          []billing.LineParams{{PriceID: price1.ID}},
			"expected_total": decUSD(10_000_000),
			"reusable":       false,
			"payment": map[string]any{
				"card":            cardBody(visaPAN, visaCVC),
				"billing_details": billedTo("US", "10001"),
			},
		}, map[string]string{"Idempotency-Key": "idem-diff-cs-create"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		callsAfterCS1 := len(journal.core.Calls())

		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, map[string]any{
			"lines":          []billing.LineParams{{PriceID: price1.ID}},
			"expected_total": decUSD(10_000_000),
			"reusable":       false,
			"payment": map[string]any{
				"card":            cardBody(amexPAN, amexCVC),
				"billing_details": billedTo("US", "10001"),
			},
		}, map[string]string{"Idempotency-Key": "idem-diff-cs-create"})
		require.Equal(t, http.StatusUnprocessableEntity, status, string(raw))
		require.Equal(t, billing.CodeIdempotencyKeyReused, readErrCode(t, raw))
		require.Len(t, journal.core.Calls(), callsAfterCS1)

		// 3. Checkout /pay with Card A, retry same Idempotency-Key with Card B -> 422 idempotency_key_reused.
		prod2, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "idem-cs-2", DisplayName: "Idem CS 2"})
		require.NoError(t, err)
		price2, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: prod2.ID, Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(11_000_000)},
		})
		require.NoError(t, err)
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines: []billing.LineParams{{PriceID: price2.ID}},
		})
		require.Equal(t, http.StatusCreated, status, string(raw))
		cs2 := readCheckout(t, raw)
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+cs2.ID.String()+"/pay", a.aliceToken, map[string]any{
			"expected_total": decUSD(11_000_000),
			"reusable":       false,
			"payment": map[string]any{
				"card":            cardBody(visaPAN, visaCVC),
				"billing_details": billedTo("US", "10001"),
			},
		}, map[string]string{"Idempotency-Key": "idem-diff-cs-pay"})
		require.Equal(t, http.StatusOK, status, string(raw))
		callsAfterCS2 := len(journal.core.Calls())

		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+cs2.ID.String()+"/pay", a.aliceToken, map[string]any{
			"expected_total": decUSD(11_000_000),
			"reusable":       false,
			"payment": map[string]any{
				"card":            cardBody(amexPAN, amexCVC),
				"billing_details": billedTo("US", "10001"),
			},
		}, map[string]string{"Idempotency-Key": "idem-diff-cs-pay"})
		require.Equal(t, http.StatusUnprocessableEntity, status, string(raw))
		require.Equal(t, billing.CodeIdempotencyKeyReused, readErrCode(t, raw))
		require.Len(t, journal.core.Calls(), callsAfterCS2)

		// 4. Invoice /pay with Card A, retry same Idempotency-Key with Card B -> 422 idempotency_key_reused.
		prod3, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "idem-inv-1", DisplayName: "Idem Inv 1"})
		require.NoError(t, err)
		price3, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: prod3.ID, Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(12_000_000)},
		})
		require.NoError(t, err)
		inv, err := a.alpha.Invoices().Create(t.Context(), billing.CreateInvoiceParams{
			CustomerID: customerOf(a.alice),
			Lines:      []billing.LineParams{{PriceID: price3.ID}},
		}, openrails.WithIdempotencyKey("idem-diff-inv-create"))
		require.NoError(t, err)
		status, raw = a.request(t, http.MethodPost, "/v1/me/invoices/"+inv.ID.String()+"/pay", a.aliceToken, map[string]any{
			"expected_total": decUSD(12_000_000),
			"reusable":       false,
			"payment": map[string]any{
				"card":            cardBody(visaPAN, visaCVC),
				"billing_details": billedTo("US", "10001"),
			},
		}, map[string]string{"Idempotency-Key": "idem-diff-inv-pay"})
		require.Equal(t, http.StatusOK, status, string(raw))
		callsAfterInv := len(journal.core.Calls())

		status, raw = a.request(t, http.MethodPost, "/v1/me/invoices/"+inv.ID.String()+"/pay", a.aliceToken, map[string]any{
			"expected_total": decUSD(12_000_000),
			"reusable":       false,
			"payment": map[string]any{
				"card":            cardBody(amexPAN, amexCVC),
				"billing_details": billedTo("US", "10001"),
			},
		}, map[string]string{"Idempotency-Key": "idem-diff-inv-pay"})
		require.Equal(t, http.StatusUnprocessableEntity, status, string(raw))
		require.Equal(t, billing.CodeIdempotencyKeyReused, readErrCode(t, raw))
		require.Len(t, journal.core.Calls(), callsAfterInv)
	})

	t.Run("saq_d-post-submission-timeout-verify-without-card", func(t *testing.T) {
		var dropNextSale atomic.Bool
		a, journal := newNMIWorld(t, func(w *world) {
			w.cfg.PCICompliance = billing.PCIComplianceSAQD
			w.cfg.RateLimits = paymentLimitOnly
			original := w.deps.NMITransport
			w.deps.NMITransport = nmiCheckoutWire(func(r *http.Request) (*http.Response, error) {
				if nmiSaleRequest(r) && dropNextSale.CompareAndSwap(true, false) {
					// Deliver the sale to NMI so the charge succeeds at the gateway,
					// then simulate a connection drop before OpenRails reads the reply.
					resp, err := original.RoundTrip(r)
					if resp != nil && resp.Body != nil {
						_ = resp.Body.Close()
					}
					if err != nil {
						return nil, err
					}
					return nil, errors.New("simulated post-submission timeout")
				}
				return original.RoundTrip(r)
			})
		})

		for _, tc := range []struct {
			name     string
			key      string
			amount   int64
			reusable bool
			pan      string
			cvc      string
			brand    string
			last4    string
		}{
			{name: "reusable-false", key: "timeout-ot-false", amount: 16_000_000, reusable: false, pan: visaPAN, cvc: visaCVC, brand: "visa", last4: "0366"},
			{name: "reusable-true", key: "timeout-ot-true", amount: 18_000_000, reusable: true, pan: amexPAN, cvc: amexCVC, brand: "amex", last4: "0005"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				prod, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: tc.key, DisplayName: tc.name})
				require.NoError(t, err)
				price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
					ProductID: prod.ID, Currency: "USD", Kind: "fixed",
					FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(tc.amount)},
				})
				require.NoError(t, err)

				status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
					Lines: []billing.LineParams{{PriceID: price.ID}},
				})
				require.Equal(t, http.StatusCreated, status, string(raw))
				session := readCheckout(t, raw)

				salesBefore := len(journal.core.Attempts())
				var methodsBefore int
				require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "payment_methods"}.Sanitize()+" WHERE merchant_id=$1 AND customer_id=$2", a.alpha.MerchantID().UUID(), uuid.MustParse(a.alice.ID)).Scan(&methodsBefore))

				// Trigger post-submission transport ambiguity on the direct-card sale.
				dropNextSale.Store(true)
				status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+session.ID.String()+"/pay", a.aliceToken, map[string]any{
					"expected_total": decUSD(tc.amount),
					"reusable":       tc.reusable,
					"payment": map[string]any{
						"card":            cardBody(tc.pan, tc.cvc),
						"billing_details": billedTo("US", "10001"),
					},
				}, map[string]string{"Idempotency-Key": "idem-" + tc.key})
				require.Equal(t, http.StatusOK, status, string(raw))
				pendingCS := readCheckout(t, raw)
				require.Equal(t, billing.CheckoutSessionOpen, pendingCS.Status)
				require.Equal(t, billing.PaymentIntentProcessing, pendingCS.Payment.Status)

				// Verify the intent is in unknown_needs_verify with sale_submitted=true.
				beforeVerify := nmiCheckoutOperationFor(t, a, session.ID.UUID(), false)
				require.Equal(t, intents.StatusUnknownNeedsVerify, beforeVerify.Status)
				var prog map[string]any
				require.NoError(t, json.Unmarshal(beforeVerify.ResultEvidence, &prog))
				require.Equal(t, true, prog["sale_submitted"])
				require.Len(t, journal.core.Attempts(), salesBefore+1, "NMI should have processed exactly one sale")

				// Run background VerifyByID with NO card in context (crash recovery).
				verified := nmiCheckoutOperationFor(t, a, session.ID.UUID(), true)
				require.Equal(t, intents.StatusSucceeded, verified.Status)
				require.Len(t, journal.core.Attempts(), salesBefore+1, "verify must never submit a duplicate sale")

				// Checkout session is now complete & paid.
				status, raw = a.request(t, http.MethodGet, "/v1/me/checkout-sessions/"+session.ID.String(), a.aliceToken, nil)
				require.Equal(t, http.StatusOK, status, string(raw))
				settledCS := readCheckout(t, raw)
				require.Equal(t, billing.CheckoutSessionComplete, settledCS.Status)
				require.Equal(t, billing.PaymentIntentSucceeded, settledCS.Payment.Status)

				// Saved payment_method created iff reusable: true.
				var methodsAfter int
				require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "payment_methods"}.Sanitize()+" WHERE merchant_id=$1 AND customer_id=$2", a.alpha.MerchantID().UUID(), uuid.MustParse(a.alice.ID)).Scan(&methodsAfter))
				if tc.reusable {
					require.Equal(t, methodsBefore+1, methodsAfter, "reusable: true must save the card during verify recovery")
					require.NotNil(t, settledCS.Payment.PaymentMethodID)
					status, raw = a.request(t, http.MethodGet, "/v1/me/payment-methods", a.aliceToken, nil)
					require.Equal(t, http.StatusOK, status, string(raw))
					var pms billing.ListPage[billing.PaymentMethod]
					require.NoError(t, json.Unmarshal(raw, &pms))
					var found *billing.PaymentMethod
					for i := range pms.Items {
						if pms.Items[i].ID == *settledCS.Payment.PaymentMethodID {
							found = &pms.Items[i]
							break
						}
					}
					require.NotNil(t, found, "saved payment method should appear in list")
					require.NotNil(t, found.Card)
					require.Equal(t, tc.brand, *found.Card.Brand)
					require.Equal(t, tc.last4, *found.Card.Last4)
				} else {
					require.Equal(t, methodsBefore, methodsAfter, "reusable: false must not create a saved payment method")
				}
			})
		}
	})
}
