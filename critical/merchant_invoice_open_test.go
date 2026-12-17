//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/stretchr/testify/require"
)

// openPurchase prepares the customer's checkout for the requested quantity.
func openPurchase(t *testing.T, a *authorityWorld, price billing.PriceID, quantity int) billing.CheckoutSession {
	t.Helper()
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price, Quantity: ptr(quantity)}}})
	require.Equal(t, http.StatusCreated, status, string(raw))
	session := readCheckout(t, raw)
	require.Equal(t, billing.CheckoutSessionOriginCustomer, session.Origin)
	require.False(t, session.ExpiresAt.IsZero())
	return session
}

// billFor is the merchant's bill to alice for price.
func billFor(t *testing.T, a *authorityWorld, key string, price billing.PriceID) *billing.Invoice {
	t.Helper()
	bill, err := a.alphaRemote.Invoices().Create(t.Context(), billing.CreateInvoiceParams{CustomerID: billing.CustomerID(uuid.MustParse(a.alice.ID)), Lines: []billing.LineParams{{PriceID: price}}}, openrails.WithIdempotencyKey(key))
	require.NoError(t, err)
	require.Equal(t, billing.InvoiceOriginMerchant, bill.Origin)
	return bill
}

// myInvoiceList is alice's own list of invoices, filtered by query.
func myInvoiceList(t *testing.T, a *authorityWorld, query string) []billing.InvoiceID {
	t.Helper()
	status, raw := a.request(t, http.MethodGet, "/v1/me/invoices"+query, a.aliceToken, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var page billing.ListPage[billing.Invoice]
	require.NoError(t, json.Unmarshal(raw, &page))
	ids := make([]billing.InvoiceID, len(page.Items))
	for i, invoice := range page.Items {
		ids[i] = invoice.ID
	}
	return ids
}

// pastBothLimits is well past a merchant invoice's old 30-day default and its
// 120-day ceiling.
const pastBothLimits = 121 * 24 * time.Hour

func TestMerchantInvoicesStayOpen(t *testing.T) {
	t.Run("OR-J08-S72/a-merchant-invoice-is-open-and-payable-well-past-30-days", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		fleet := quietFleet(t, a.world)
		_, price := publicSale(t, a, "open-bill", amount("9.99 USD"), nil)
		bill := billFor(t, a, "open-bill", price.ID)
		a.clock.Advance(pastBothLimits)
		require.False(t, runPass(t, fleet))
		open, err := a.alphaRemote.Invoices().Get(t.Context(), bill.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceOpen, open.Status)
		status, raw := a.request(t, http.MethodPost, "/v1/me/invoices/"+bill.ID.String()+"/pay", a.aliceToken,
			billing.PayParams{ExpectedTotal: decUSD(9_990_000), Payment: billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}},
			map[string]string{"Idempotency-Key": "late-bill"})
		require.Equal(t, http.StatusOK, status, string(raw))
		paid, err := a.alphaRemote.Invoices().Get(t.Context(), bill.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, paid.Status)
		require.NotNil(t, paid.Payment.PaymentID)
	})
	t.Run("OR-J08-S73/a-merchant-voids-its-invoice-well-past-30-days", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		fleet := quietFleet(t, a.world)
		_, price := publicSale(t, a, "canceled-bill", amount("9.99 USD"), nil)
		bill := billFor(t, a, "canceled-bill", price.ID)
		a.clock.Advance(pastBothLimits)
		require.False(t, runPass(t, fleet))
		voided, err := invoke[*billing.Invoice](t.Context(), a.alphaRemote, "VoidInvoice", bill.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceVoid, voided.Status)
		require.NotNil(t, voided.VoidedAt)
		require.Empty(t, p.effects(t))
	})
	t.Run("OR-J08-S75/money-on-a-void-bill-is-refunded", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		armDestructive(t, a, true)
		quietFleet(t, a.world)
		_, price := publicSale(t, a, "late-void-bill", amount("9.99 USD"), nil)
		bill := billFor(t, a, "late-void-bill", price.ID)
		require.NotNil(t, bill.Number)
		pay := billing.PayParams{ExpectedTotal: decUSD(9_990_000), Payment: billing.PaymentParams{ReturnURL: alphaSite + "/paid"}}
		status, raw := a.request(t, http.MethodPost, "/v1/me/invoices/"+bill.ID.String()+"/pay", a.aliceToken, pay,
			map[string]string{"Idempotency-Key": "late-void-payment"})
		require.Equal(t, http.StatusOK, status, string(raw))
		var waiting billing.Invoice
		require.NoError(t, json.Unmarshal(raw, &waiting))
		require.NotNil(t, waiting.Payment.NextAction)
		session := strings.TrimPrefix(*waiting.Payment.NextAction.URL, stripemock.CheckoutURL)
		_, err := p.core.CompleteCheckoutSession(t.Context(), session)
		require.ErrorIs(t, err, stripemock.ErrNoWebhook)
		voided, err := invoke[*billing.Invoice](t.Context(), a.alphaRemote, "VoidInvoice", bill.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceVoid, voided.Status)
		require.Equal(t, bill.Number, voided.Number)
		object := p.core.CheckoutSessions()[0]
		body := stripeNotice(t, "evt_void_bill_paid_late", "checkout.session.completed", object)
		status, response := callback(t, a, "acct_e2e", body, stripeSignature(body, "whsec_critical_fixture"))
		require.Equal(t, http.StatusOK, status, response)
		eventually(t, func() bool {
			for _, effect := range p.effects(t) {
				if effect.Kind == "refund" {
					return effect.Amount == 999
				}
			}
			return false
		}, 20*time.Second, 50*time.Millisecond)
		retained, err := a.alphaRemote.Invoices().Get(t.Context(), bill.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceVoid, retained.Status)
		require.Equal(t, bill.Number, retained.Number)
		require.NotNil(t, retained.Payment.PaymentID)
		require.False(t, entitledTo(t, a.alpha, bill.CustomerID, "library:read"))
	})
	t.Run("OR-J08-S89/an-invoice-is-only-a-bill-and-no-purchase-state-is-reachable", func(t *testing.T) {
		a, _ := newPaymentWorld(t)
		_, price := publicSale(t, a, "only-bills", amount("9.99 USD"), nil)
		bill := billFor(t, a, "only-bill", price.ID)
		status, raw := a.request(t, http.MethodGet, "/v1/me/invoices/"+bill.ID.String(), a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var fields map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(raw, &fields))
		for _, gone := range []string{"expires_at", "canceled_at", "expired_at", "checkout"} {
			require.NotContains(t, fields, gone, "a bill reads no purchase field")
		}
		require.Contains(t, fields, "checkout_session_id")

		for _, query := range []string{"?status=canceled", "?status=expired", "?origin=customer"} {
			status, raw := a.request(t, http.MethodGet, "/v1/me/invoices"+query, a.aliceToken, nil)
			require.Equal(t, http.StatusBadRequest, status, string(raw))
			require.Contains(t, string(raw), string(billing.CodeInvalidQuery), query)
		}
		_, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alphaRemote, "ListInvoices", billing.InvoiceListParams{Status: "expired"})
		requireCode(t, err, billing.CodeInvalidQuery)
		_, err = invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alphaRemote, "ListInvoices", billing.InvoiceListParams{Origin: "customer"})
		requireCode(t, err, billing.CodeInvalidQuery)

		// The schema's own domains refuse a purchase state.
		invoices := pgx.Identifier{a.schema, "invoices"}.Sanitize()
		for _, refused := range []struct{ column, value string }{{"status", "canceled"}, {"status", "expired"}, {"origin", "customer"}} {
			_, err := a.pool.Exec(t.Context(), "UPDATE "+invoices+" SET "+refused.column+" = $3 WHERE merchant_id = $1 AND id = $2",
				a.alpha.MerchantID().UUID(), bill.ID.UUID(), refused.value)
			var check *pgconn.PgError
			require.ErrorAs(t, err, &check, "%s %s", refused.column, refused.value)
			require.Equal(t, "23514", check.Code)
			require.Equal(t, "invoices_"+refused.column+"_check", check.ConstraintName, "%s %s", refused.column, refused.value)
		}
		rows, err := a.pool.Query(t.Context(), `SELECT column_name FROM information_schema.columns
			WHERE table_schema = $1 AND table_name = 'invoices' AND column_name = ANY($2) ORDER BY column_name`, a.schema,
			[]string{"expires_at", "canceled_at", "expired_at", "lines_digest", "purchase_number", "opened_at", "submitted_at", "attribution_source", "checkout_invoice_id"})
		require.NoError(t, err)
		stale, err := pgx.CollectRows(rows, pgx.RowTo[string])
		require.NoError(t, err)
		require.Empty(t, stale, "an invoice keeps no purchase column")

		current, err := a.alphaRemote.Invoices().Get(t.Context(), bill.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceOpen, current.Status)
		require.Equal(t, billing.InvoiceOriginMerchant, current.Origin)
	})
	t.Run("OR-J08-S74/the-customer-list-omits-an-expired-purchase-the-merchant-list-keeps-it", func(t *testing.T) {
		a, _ := newPaymentWorld(t)
		fleet := quietFleet(t, a.world)
		_, price := publicSale(t, a, "lapsed-checkout", amount("9.99 USD"), nil)
		purchase := openPurchase(t, a, price.ID, 1)
		bill := billFor(t, a, "kept-bill", price.ID)
		require.Equal(t, []billing.InvoiceID{bill.ID}, myInvoiceList(t, a, ""))
		a.clock.advanceTo(purchase.ExpiresAt.Add(time.Minute))
		path := "/v1/me/checkout-sessions/" + purchase.ID.String()
		status, raw := a.request(t, http.MethodGet, path, a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Equal(t, billing.CheckoutSessionExpired, readCheckout(t, raw).Status)
		require.False(t, runPass(t, fleet))
		require.Equal(t, []billing.InvoiceID{bill.ID}, myInvoiceList(t, a, ""))
		status, raw = a.request(t, http.MethodGet, "/v1/me/checkout-sessions?status=expired", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var mine billing.ListPage[billing.CheckoutSession]
		require.NoError(t, json.Unmarshal(raw, &mine))
		require.Len(t, mine.Items, 1)
		require.Equal(t, purchase.ID, mine.Items[0].ID)
		staff, err := a.alphaRemote.Checkouts().Get(t.Context(), purchase.ID)
		require.NoError(t, err)
		require.Equal(t, billing.CheckoutSessionExpired, staff.Status)
		require.Nil(t, staff.InvoiceID)
	})

	t.Run("OR-J08-S158/imported-invoice-filter-applies-before-pagination", func(t *testing.T) {
		a, _ := newPaymentWorld(t)
		_, price := publicSale(t, a, "imported-bills", amount("9.99 USD"), nil)
		bill := billFor(t, a, "ordinary-bill", price.ID)
		mid := a.alpha.MerchantID().UUID()
		psp := railPSP(t, a.world, "stripe")
		older := bill.CreatedAt.Add(-time.Hour)
		imported, otherImported := uuid.New(), uuid.New()
		_, err := a.pool.Exec(t.Context(), "INSERT INTO "+booksTable(a.world, "invoices")+` (
			merchant_id, id, customer_id, psp_id, origin, status, collection_method, collection_owner,
			currency, subtotal, total, number, payment_status, finalized_at, completed_at, created_at, source_kind, source_key)
			VALUES ($1, $4, $2, $3, 'merchant', 'paid', 'charge_automatically', 'provider', 'USD', 0, 0, 10001, 'succeeded', $6::timestamptz, $6, $6, 'import_payment', 'receipt-one'),
			       ($1, $5, $2, $3, 'merchant', 'paid', 'charge_automatically', 'provider', 'USD', 0, 0, 10002, 'succeeded', $6, $6, $6 - interval '1 second', 'import_receipt', 'receipt-two'),
			       ($1, uuidv7(), $2, $3, 'merchant', 'paid', 'charge_automatically', 'provider', 'USD', 0, 0, 10003, 'succeeded', $6, $6, $6 + interval '1 second', 'importXreceipt', 'receipt-three')`,
			mid, bill.CustomerID.UUID(), psp, imported, otherImported, older)
		require.NoError(t, err)

		page := func(query string) billing.ListPage[billing.Invoice] {
			t.Helper()
			status, raw := a.request(t, http.MethodGet, "/v1/invoices?limit=1"+query, a.alphaKey.Secret, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
			var got billing.ListPage[billing.Invoice]
			require.NoError(t, json.Unmarshal(raw, &got))
			return got
		}
		for _, query := range []string{"", "&imported=false"} {
			unfiltered := page(query)
			require.Len(t, unfiltered.Items, 1)
			require.Equal(t, bill.ID, unfiltered.Items[0].ID)
		}
		first := page("&imported=true&origin=merchant")
		require.Len(t, first.Items, 1)
		require.Equal(t, billing.InvoiceID(imported), first.Items[0].ID)
		require.NotEmpty(t, first.Next)
		second := page("&imported=true&origin=merchant&cursor=" + url.QueryEscape(first.Next))
		require.Len(t, second.Items, 1)
		require.Equal(t, billing.InvoiceID(otherImported), second.Items[0].ID)
		require.Empty(t, second.Next)
		require.Empty(t, page("&imported=true&origin=checkout").Items)
		status, raw := a.request(t, http.MethodGet, "/v1/invoices?origin=imported", a.alphaKey.Secret, nil)
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Contains(t, string(raw), `"code":"invalid_query"`)
	})
}
