//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/stretchr/testify/require"
)

// checkoutDraft is a checkout session's status while its customer edits it.
const checkoutDraft = billing.CheckoutSessionStatus("draft")

// setDraftLine puts quantity of price (nil: the price's default) in the draft
// of the customer token signs in, as billing-ui's Cart does.
func setDraftLine(t *testing.T, a *authorityWorld, token string, price billing.PriceID, quantity *int) billing.CheckoutSession {
	t.Helper()
	body := map[string]any{}
	if quantity != nil {
		body["quantity"] = *quantity
	}
	status, raw := a.request(t, http.MethodPut, "/v1/me/checkout-sessions/draft/lines/"+price.String(), token, body)
	require.Equal(t, http.StatusOK, status, string(raw))
	draft := readCheckout(t, raw)
	require.Equal(t, checkoutDraft, draft.Status, string(raw))
	return draft
}

// myDraft reads the customer's draft; false when there is none.
func myDraft(t *testing.T, a *authorityWorld, token string) (billing.CheckoutSession, bool) {
	t.Helper()
	status, raw := a.request(t, http.MethodGet, "/v1/me/checkout-sessions/draft", token, nil)
	if status == http.StatusNotFound {
		require.Contains(t, string(raw), `"code":"resource_not_found"`)
		return billing.CheckoutSession{}, false
	}
	require.Equal(t, http.StatusOK, status, string(raw))
	return readCheckout(t, raw), true
}

// freezeDraft starts alice's payment of draft at total: its terms freeze.
func freezeDraft(t *testing.T, a *authorityWorld, draft billing.CheckoutSessionID, total int64, key string) (int, []byte) {
	t.Helper()
	return a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken,
		map[string]any{"draft_id": draft, "expected_total": strconv.FormatInt(total, 10)}, map[string]string{"Idempotency-Key": key})
}

// checkoutLineOf is session's line of price.
func checkoutLineOf(t *testing.T, session billing.CheckoutSession, price billing.PriceID) billing.CheckoutSessionLine {
	t.Helper()
	for _, line := range session.Lines {
		if line.PriceID == price {
			return line
		}
	}
	require.Failf(t, "no line", "%s has no line of %s", session.ID, price)
	return billing.CheckoutSessionLine{}
}

func newCard(p *providerLedger) billing.PaymentParams {
	return billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}
}

func TestCheckoutDraft(t *testing.T) {
	t.Run("OR-J08-S104/a-draft-edited-from-two-devices-is-one-draft", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		_, book := publicSale(t, a, "draft-book", 9_990_000, nil)
		_, film := publicSale(t, a, "draft-film", 2_500_000, nil)
		phone, laptop := a.aliceToken, signIn(t, a.auth, a.alice).AccessToken
		_, found := myDraft(t, a, phone)
		require.False(t, found, "no draft before the first edit")

		// Both devices add a line at once: one draft holds both.
		type answer struct {
			status int
			raw    []byte
			err    error
		}
		start, done := make(chan struct{}), make(chan answer, 2)
		for _, edit := range []struct {
			token    string
			price    billing.PriceID
			quantity int
		}{{phone, book.ID, 3}, {laptop, film.ID, 2}} {
			go func() {
				<-start
				status, raw, err := a.do(t.Context(), http.MethodPut, "/v1/me/checkout-sessions/draft/lines/"+edit.price.String(), edit.token, map[string]any{"quantity": edit.quantity})
				done <- answer{status, raw, err}
			}()
		}
		close(start)
		for range 2 {
			got := <-done
			require.NoError(t, got.err)
			require.Equal(t, http.StatusOK, got.status, string(got.raw))
		}
		onPhone, found := myDraft(t, a, phone)
		require.True(t, found)
		onLaptop, _ := myDraft(t, a, laptop)
		require.Equal(t, onPhone.ID, onLaptop.ID, "one draft per customer")
		require.Equal(t, checkoutDraft, onPhone.Status)
		require.EqualValues(t, 34_970_000, onPhone.Total, "priced on read: 3 × 9.99 + 2 × 2.50")
		require.Len(t, onPhone.Lines, 2)
		require.EqualValues(t, 29_970_000, checkoutLineOf(t, onPhone, book.ID).Amount)
		require.EqualValues(t, 5_000_000, checkoutLineOf(t, onPhone, film.ID).Amount)

		// The laptop changes the phone's line; the phone reads the change.
		changed := setDraftLine(t, a, laptop, book.ID, ptr(1))
		require.Equal(t, onPhone.ID, changed.ID)
		reread, _ := myDraft(t, a, phone)
		require.EqualValues(t, 14_990_000, reread.Total)
		require.Equal(t, 1, *checkoutLineOf(t, reread, book.ID).Quantity)

		// A draft is a checkout session: read by its id, never listed and
		// never paid until it freezes.
		byID := myCheckoutSession(t, a, onPhone.ID)
		require.Equal(t, checkoutDraft, byID.Status)
		require.EqualValues(t, 14_990_000, byID.Total)
		status, raw := a.request(t, http.MethodGet, "/v1/me/checkout-sessions", phone, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var listed billing.ListPage[billing.CheckoutSession]
		require.NoError(t, json.Unmarshal(raw, &listed))
		require.Empty(t, listed.Items, "a list pages purchases")
		pay := billing.PayParams{ExpectedTotal: 14_990_000, Payment: newCard(p)}
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+onPhone.ID.String()+"/pay", phone, pay, map[string]string{"Idempotency-Key": "draft-pay"})
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), `"code":"checkout_session_not_payable"`)
		require.Empty(t, p.effects(t))
	})

	t.Run("OR-J08-S105/paying-freezes-the-draft-into-its-checkout", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		_, price := publicSale(t, a, "draft-paid", 9_990_000, nil)
		draft := setDraftLine(t, a, a.aliceToken, price.ID, ptr(3))
		require.EqualValues(t, 29_970_000, draft.Total)

		status, raw := freezeDraft(t, a, draft.ID, 19_980_000, "stale-total")
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), `"code":"total_changed"`)
		still, found := myDraft(t, a, a.aliceToken)
		require.True(t, found, "a refused start leaves the draft")
		require.Equal(t, draft.ID, still.ID)

		status, raw = freezeDraft(t, a, draft.ID, 29_970_000, "freeze")
		require.Equal(t, http.StatusCreated, status, string(raw))
		frozen := readCheckout(t, raw)
		require.Equal(t, draft.ID, frozen.ID, "the draft is the checkout")
		require.Equal(t, billing.CheckoutSessionOpen, frozen.Status)
		require.EqualValues(t, 29_970_000, frozen.Total)
		require.Len(t, frozen.Lines, 1)
		line := frozen.Lines[0]
		require.Equal(t, price.ID, line.PriceID)
		require.Equal(t, 3, *line.Quantity)
		require.EqualValues(t, 9_990_000, line.UnitAmount)
		require.EqualValues(t, 29_970_000, line.Amount)
		require.Equal(t, "Public contract draft-paid", line.Description)
		sameInstant(t, frozen.CreatedAt.Add(24*time.Hour), frozen.ExpiresAt, "an open checkout's window from its freeze")
		require.Nil(t, frozen.InvoiceID)
		status, raw = freezeDraft(t, a, draft.ID, 29_970_000, "freeze")
		require.Equal(t, http.StatusOK, status, "a replay answers the frozen checkout: %s", raw)
		require.Equal(t, frozen.ID, readCheckout(t, raw).ID)
		_, found = myDraft(t, a, a.aliceToken)
		require.False(t, found, "no draft remains")

		pay := billing.PayParams{ExpectedTotal: 29_970_000, Payment: newCard(p)}
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+frozen.ID.String()+"/pay", a.aliceToken, pay, map[string]string{"Idempotency-Key": "pay-frozen"})
		require.Equal(t, http.StatusOK, status, string(raw))
		invoice := paidCheckoutInvoice(t, a, raw)
		require.Equal(t, &frozen.ID, invoice.CheckoutSessionID)
		require.EqualValues(t, 29_970_000, invoice.Total)
		require.Len(t, invoice.Lines, 1)
		require.Equal(t, &price.ID, invoice.Lines[0].PriceID)
		require.EqualValues(t, 9_990_000, invoice.Lines[0].UnitAmount)
		require.Len(t, p.effects(t), 1)
		require.EqualValues(t, 2997, p.effects(t)[0].Amount)
	})

	t.Run("OR-J08-S106/an-edit-after-freezing-starts-a-new-draft", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		_, before := publicSale(t, a, "draft-before", 9_990_000, nil)
		_, after := publicSale(t, a, "draft-after", 2_500_000, nil)
		laptop := signIn(t, a.auth, a.alice).AccessToken
		draft := setDraftLine(t, a, a.aliceToken, before.ID, nil)
		status, raw := freezeDraft(t, a, draft.ID, 9_990_000, "freeze")
		require.Equal(t, http.StatusCreated, status, string(raw))
		frozen := readCheckout(t, raw)

		// The laptop, still showing the draft, edits it: the edit starts a
		// new draft and leaves the frozen terms alone.
		next := setDraftLine(t, a, laptop, after.ID, nil)
		require.NotEqual(t, draft.ID, next.ID)
		require.Len(t, next.Lines, 1)
		require.Equal(t, after.ID, next.Lines[0].PriceID)
		require.EqualValues(t, 2_500_000, next.Total)
		kept := myCheckoutSession(t, a, frozen.ID)
		require.Equal(t, billing.CheckoutSessionOpen, kept.Status)
		require.Len(t, kept.Lines, 1)
		require.Equal(t, before.ID, kept.Lines[0].PriceID)
		require.EqualValues(t, 9_990_000, kept.Total)

		// A frozen session does not freeze again.
		status, raw = freezeDraft(t, a, frozen.ID, 9_990_000, "freeze-again")
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), `"code":"checkout_session_not_draft"`)

		// Deleting the new draft leaves the frozen session; with no draft, a
		// removal finds nothing.
		status, raw = a.request(t, http.MethodDelete, "/v1/me/checkout-sessions/draft", laptop, nil)
		require.Equal(t, http.StatusNoContent, status, string(raw))
		_, found := myDraft(t, a, a.aliceToken)
		require.False(t, found)
		status, raw = a.request(t, http.MethodPut, "/v1/me/checkout-sessions/draft/lines/"+after.ID.String(), laptop, map[string]any{"quantity": 0})
		require.Equal(t, http.StatusNotFound, status, string(raw))
		_, found = myDraft(t, a, a.aliceToken)
		require.False(t, found, "a removal starts no draft")
		require.Equal(t, billing.CheckoutSessionOpen, myCheckoutSession(t, a, frozen.ID).Status)
		require.Empty(t, p.effects(t))
	})

	t.Run("OR-J08-S107/a-draft-idle-for-30-days-expires", func(t *testing.T) {
		a, _ := newPaymentWorld(t)
		fleet := startFleet(t, a.world)
		_, price := publicSale(t, a, "draft-idle", 9_990_000, nil)
		_, later := publicSale(t, a, "draft-later", 2_500_000, nil)
		const day = 24 * time.Hour
		draft := setDraftLine(t, a, a.aliceToken, price.ID, nil)
		sameInstant(t, draft.CreatedAt.Add(30*day), draft.ExpiresAt, "30 days after its last change")

		// A change keeps it 30 days from then.
		a.clock.Advance(29 * day)
		changed := setDraftLine(t, a, a.aliceToken, price.ID, ptr(2))
		require.Equal(t, draft.ID, changed.ID)
		sameInstant(t, draft.ExpiresAt.Add(29*day), changed.ExpiresAt)
		a.clock.Advance(29 * day)
		_, found := myDraft(t, a, a.aliceToken)
		require.True(t, found, "a day before its expiry")

		a.clock.Advance(day)
		_, found = myDraft(t, a, a.aliceToken)
		require.False(t, found, "30 days idle")
		status, raw := a.request(t, http.MethodGet, "/v1/me/checkout-sessions/"+draft.ID.String(), a.aliceToken, nil)
		require.Equal(t, http.StatusNotFound, status, string(raw))
		runRegistered(t, fleet, "openrails.cleanup_expired_data", 1)
		var rows int
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+booksTable(a.world, "checkout_sessions")+" WHERE id = $1", draft.ID.UUID()).Scan(&rows))
		require.Zero(t, rows, "the cleanup deletes it")

		// The next edit starts a new draft without the lapsed lines.
		fresh := setDraftLine(t, a, a.aliceToken, later.ID, nil)
		require.NotEqual(t, draft.ID, fresh.ID)
		require.Len(t, fresh.Lines, 1)
		require.Equal(t, later.ID, fresh.Lines[0].PriceID)
	})

	t.Run("OR-J08-S108/frozen-terms-survive-a-price-change-mid-payment", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		product, price := publicSale(t, a, "draft-repriced", 9_990_000, nil)
		draft := setDraftLine(t, a, a.aliceToken, price.ID, ptr(2))
		status, raw := freezeDraft(t, a, draft.ID, 19_980_000, "freeze")
		require.Equal(t, http.StatusCreated, status, string(raw))
		frozen := readCheckout(t, raw)
		p.core.SetDecline("4242", "auth")
		pay := billing.PayParams{ExpectedTotal: 19_980_000, Payment: newCard(p)}
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+frozen.ID.String()+"/pay", a.aliceToken, pay, map[string]string{"Idempotency-Key": "pay-challenged"})
		require.Equal(t, http.StatusOK, status, string(raw))
		waiting := readCheckout(t, raw)
		require.Equal(t, billing.PaymentIntentRequiresAction, waiting.Payment.Status)
		require.NotNil(t, waiting.Payment.NextAction)

		// The price changes while the bank challenges the card.
		repriced, err := invoke[*billing.Price](t.Context(), a.alphaRemote, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "draft-repriced", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 12_000_000}})
		require.NoError(t, err)
		require.NotEqual(t, price.ID, repriced.ID)
		archived, err := invoke[*billing.Price](t.Context(), a.alphaRemote, "GetPrice", price.ID)
		require.NoError(t, err)
		require.True(t, archived.Archived, "the new version archives the old")
		// A draft prices live: the old price is refused, the new one costs more.
		status, raw = a.request(t, http.MethodPut, "/v1/me/checkout-sessions/draft/lines/"+price.ID.String(), a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Contains(t, string(raw), `"code":"unavailable"`)
		current := setDraftLine(t, a, a.aliceToken, repriced.ID, ptr(2))
		require.NotEqual(t, frozen.ID, current.ID)
		require.EqualValues(t, 24_000_000, current.Total)

		intent, _, ok := strings.Cut(waiting.Payment.NextAction.Payload["client_secret"], "_secret_")
		require.True(t, ok)
		require.True(t, p.core.Authenticate(intent))
		completed := confirmMyCheckoutSession(t, a, frozen.ID)
		require.Equal(t, billing.CheckoutSessionComplete, completed.Status)
		require.EqualValues(t, 19_980_000, completed.Total)
		require.NotNil(t, completed.InvoiceID)
		invoice, err := a.alphaRemote.Invoices().Get(t.Context(), *completed.InvoiceID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, invoice.Status)
		require.EqualValues(t, 19_980_000, invoice.Total)
		require.Equal(t, &price.ID, invoice.Lines[0].PriceID, "the frozen price, not the current one")
		require.EqualValues(t, 9_990_000, invoice.Lines[0].UnitAmount)
		require.Len(t, p.effects(t), 1)
		require.EqualValues(t, 1998, p.effects(t)[0].Amount)
	})
}
