//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/stretchr/testify/require"
)

// setDraftLine puts quantity of price (nil: the price's default) in the draft
// of the customer token signs in, as billing-ui's Cart does.
func setDraftLine(t *testing.T, a *authorityWorld, token string, price billing.PriceID, quantity *int) billing.CheckoutSession {
	t.Helper()
	status, raw := a.request(t, http.MethodPut, "/v1/me/checkout-sessions/draft/lines/"+price.String(), token, billing.SetDraftLineParams{Quantity: quantity})
	require.Equal(t, http.StatusOK, status, string(raw))
	draft := readCheckout(t, raw)
	require.Equal(t, billing.CheckoutSessionDraft, draft.Status, string(raw))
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

// freezeDraft starts alice's payment of draft, as she read it, at total: its
// terms freeze.
func freezeDraft(t *testing.T, a *authorityWorld, draft billing.CheckoutSession, total int64, key string) (int, []byte) {
	t.Helper()
	return a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, freezing(draft, total), map[string]string{"Idempotency-Key": key})
}

// freezing is the request that freezes draft, as its customer read it, at
// total.
func freezing(draft billing.CheckoutSession, total int64) billing.CreateMyCheckoutSessionParams {
	return billing.CreateMyCheckoutSessionParams{DraftID: draft.ID, ExpectedRevision: &draft.Revision, ExpectedTotal: ptr(decIn(total, draft.Currency))}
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
		_, book := publicSale(t, a, "draft-book", amount("9.99 USD"), nil)
		_, film := publicSale(t, a, "draft-film", amount("2.5 USD"), nil)
		phone, laptop := a.aliceToken, signIn(t, a.auth, a.alice).AccessToken
		_, found := myDraft(t, a, phone)
		require.False(t, found, "no draft before the first edit")

		// Both devices add a line at once: one draft holds both.
		edit := func(token string, price billing.PriceID, quantity int) func() (int, []byte, error) {
			return func() (int, []byte, error) {
				return a.do(t.Context(), http.MethodPut, "/v1/me/checkout-sessions/draft/lines/"+price.String(), token, billing.SetDraftLineParams{Quantity: ptr(quantity)})
			}
		}
		statuses, ids := race(t, edit(phone, book.ID, 3), edit(laptop, film.ID, 2))
		require.Equal(t, []int{http.StatusOK, http.StatusOK}, statuses)
		require.Equal(t, ids[0], ids[1], "both edits reached one draft")
		onPhone, found := myDraft(t, a, phone)
		require.True(t, found)
		onLaptop, _ := myDraft(t, a, laptop)
		require.Equal(t, onPhone.ID, onLaptop.ID, "one draft per customer")
		require.Equal(t, billing.CheckoutSessionDraft, onPhone.Status)
		require.Equal(t, decUSD(34_970_000), onPhone.Total, "priced on read: 3 × 9.99 + 2 × 2.50")
		require.Len(t, onPhone.Lines, 2)
		require.Equal(t, decUSD(29_970_000), checkoutLineOf(t, onPhone, book.ID).Amount)
		require.Equal(t, decUSD(5_000_000), checkoutLineOf(t, onPhone, film.ID).Amount)

		// The laptop changes the phone's line; the phone reads the change.
		changed := setDraftLine(t, a, laptop, book.ID, ptr(1))
		require.Equal(t, onPhone.ID, changed.ID)
		reread, _ := myDraft(t, a, phone)
		require.Equal(t, decUSD(14_990_000), reread.Total)
		require.Equal(t, 1, *checkoutLineOf(t, reread, book.ID).Quantity)

		// A draft is a checkout session: read by its id, never listed and
		// never paid until it freezes.
		byID := myCheckoutSession(t, a, onPhone.ID)
		require.Equal(t, billing.CheckoutSessionDraft, byID.Status)
		require.Equal(t, decUSD(14_990_000), byID.Total)
		status, raw := a.request(t, http.MethodGet, "/v1/me/checkout-sessions", phone, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var listed billing.ListPage[billing.CheckoutSession]
		require.NoError(t, json.Unmarshal(raw, &listed))
		require.Empty(t, listed.Items, "a list pages purchases")
		pay := billing.PayParams{ExpectedTotal: decUSD(14_990_000), Payment: newCard(p)}
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+onPhone.ID.String()+"/pay", phone, pay, map[string]string{"Idempotency-Key": "draft-pay"})
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), `"code":"checkout_session_not_payable"`)
		require.Empty(t, p.effects(t))
	})

	t.Run("OR-J08-S105/paying-freezes-the-draft-into-its-checkout", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		_, price := publicSale(t, a, "draft-paid", amount("9.99 USD"), nil)
		draft := setDraftLine(t, a, a.aliceToken, price.ID, ptr(3))
		require.Equal(t, decUSD(29_970_000), draft.Total)

		status, raw := freezeDraft(t, a, draft, 19_980_000, "stale-total")
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), `"code":"total_changed"`)
		still, found := myDraft(t, a, a.aliceToken)
		require.True(t, found, "a refused start leaves the draft")
		require.Equal(t, draft.ID, still.ID)

		a.clock.Advance(2 * time.Hour)
		status, raw = freezeDraft(t, a, draft, 29_970_000, "freeze")
		require.Equal(t, http.StatusCreated, status, string(raw))
		frozen := readCheckout(t, raw)
		require.Equal(t, draft.ID, frozen.ID, "the draft is the checkout")
		require.Equal(t, billing.CheckoutSessionOpen, frozen.Status)
		require.Equal(t, decUSD(29_970_000), frozen.Total)
		require.Len(t, frozen.Lines, 1)
		line := frozen.Lines[0]
		require.Equal(t, price.ID, line.PriceID)
		require.Equal(t, 3, *line.Quantity)
		require.Equal(t, decUSD(9_990_000), line.UnitAmount)
		require.Equal(t, decUSD(29_970_000), line.Amount)
		require.Equal(t, "Public contract draft-paid", line.Description)
		sameInstant(t, draft.CreatedAt.Add(2*time.Hour), frozen.CreatedAt, "a checkout is created when its draft freezes")
		sameInstant(t, frozen.CreatedAt.Add(24*time.Hour), frozen.ExpiresAt, "an open checkout's window from its freeze")
		require.Nil(t, frozen.InvoiceID)
		status, raw = freezeDraft(t, a, draft, 29_970_000, "freeze")
		require.Equal(t, http.StatusOK, status, "a replay answers the frozen checkout: %s", raw)
		require.Equal(t, frozen.ID, readCheckout(t, raw).ID)
		_, found = myDraft(t, a, a.aliceToken)
		require.False(t, found, "no draft remains")

		pay := billing.PayParams{ExpectedTotal: decUSD(29_970_000), Payment: newCard(p)}
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+frozen.ID.String()+"/pay", a.aliceToken, pay, map[string]string{"Idempotency-Key": "pay-frozen"})
		require.Equal(t, http.StatusOK, status, string(raw))
		invoice := paidCheckoutInvoice(t, a, raw)
		require.Equal(t, &frozen.ID, invoice.CheckoutSessionID)
		require.Equal(t, decUSD(29_970_000), invoice.Total)
		require.Len(t, invoice.Lines, 1)
		require.Equal(t, &price.ID, invoice.Lines[0].PriceID)
		require.Equal(t, decUSD(9_990_000), invoice.Lines[0].UnitAmount)
		require.Len(t, p.effects(t), 1)
		require.EqualValues(t, 2997, p.effects(t)[0].Amount)
	})

	t.Run("OR-J08-S106/an-edit-after-freezing-starts-a-new-draft", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		_, before := publicSale(t, a, "draft-before", amount("9.99 USD"), nil)
		_, after := publicSale(t, a, "draft-after", amount("2.5 USD"), nil)
		laptop := signIn(t, a.auth, a.alice).AccessToken
		draft := setDraftLine(t, a, a.aliceToken, before.ID, nil)
		status, raw := freezeDraft(t, a, draft, 9_990_000, "freeze")
		require.Equal(t, http.StatusCreated, status, string(raw))
		frozen := readCheckout(t, raw)

		// The laptop, still showing the draft, edits it: the edit starts a
		// new draft and leaves the frozen terms alone.
		next := setDraftLine(t, a, laptop, after.ID, nil)
		require.NotEqual(t, draft.ID, next.ID)
		require.Len(t, next.Lines, 1)
		require.Equal(t, after.ID, next.Lines[0].PriceID)
		require.Equal(t, decUSD(2_500_000), next.Total)
		kept := myCheckoutSession(t, a, frozen.ID)
		require.Equal(t, billing.CheckoutSessionOpen, kept.Status)
		require.Len(t, kept.Lines, 1)
		require.Equal(t, before.ID, kept.Lines[0].PriceID)
		require.Equal(t, decUSD(9_990_000), kept.Total)

		// A frozen session does not freeze again.
		status, raw = freezeDraft(t, a, frozen, 9_990_000, "freeze-again")
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), `"code":"checkout_session_not_draft"`)

		// Deleting the new draft leaves the frozen session; with no draft, a
		// removal finds nothing.
		status, raw = a.request(t, http.MethodDelete, "/v1/me/checkout-sessions/draft", laptop, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		_, found := myDraft(t, a, a.aliceToken)
		require.False(t, found)
		status, raw = a.request(t, http.MethodPut, "/v1/me/checkout-sessions/draft/lines/"+after.ID.String(), laptop, billing.SetDraftLineParams{Quantity: ptr(0)})
		require.Equal(t, http.StatusNotFound, status, string(raw))
		_, found = myDraft(t, a, a.aliceToken)
		require.False(t, found, "a removal starts no draft")
		require.Equal(t, billing.CheckoutSessionOpen, myCheckoutSession(t, a, frozen.ID).Status)
		require.Empty(t, p.effects(t))
	})

	t.Run("OR-J08-S107/a-draft-idle-for-30-days-expires", func(t *testing.T) {
		a, _ := newPaymentWorld(t)
		fleet := startFleet(t, a.world)
		_, price := publicSale(t, a, "draft-idle", amount("9.99 USD"), nil)
		_, later := publicSale(t, a, "draft-later", amount("2.5 USD"), nil)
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
		product, price := publicSale(t, a, "draft-repriced", amount("9.99 USD"), nil)
		draft := setDraftLine(t, a, a.aliceToken, price.ID, ptr(2))
		status, raw := freezeDraft(t, a, draft, 19_980_000, "freeze")
		require.Equal(t, http.StatusCreated, status, string(raw))
		frozen := readCheckout(t, raw)
		// The issuer challenges the card: a decline is set on cards that exist.
		pay := billing.PayParams{ExpectedTotal: decUSD(19_980_000), Payment: newCard(p)}
		p.core.SetDecline("4242", "auth")
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+frozen.ID.String()+"/pay", a.aliceToken, pay, map[string]string{"Idempotency-Key": "pay-challenged"})
		require.Equal(t, http.StatusOK, status, string(raw))
		waiting := readCheckout(t, raw)
		require.Equal(t, billing.PaymentIntentRequiresAction, waiting.Payment.Status)
		require.NotNil(t, waiting.Payment.NextAction)

		// The price changes while the bank challenges the card.
		repriced, err := invoke[*billing.Price](t.Context(), a.alphaRemote, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "draft-repriced", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(12_000_000)}})
		require.NoError(t, err)
		require.NotEqual(t, price.ID, repriced.ID)
		archived, err := invoke[*billing.Price](t.Context(), a.alphaRemote, "GetPrice", price.ID)
		require.NoError(t, err)
		require.True(t, archived.Archived, "the new version archives the old")
		// A draft prices live: the old price is refused, the new one costs more.
		status, raw = a.request(t, http.MethodPut, "/v1/me/checkout-sessions/draft/lines/"+price.ID.String(), a.aliceToken, billing.SetDraftLineParams{})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Contains(t, string(raw), `"code":"unavailable"`)
		current := setDraftLine(t, a, a.aliceToken, repriced.ID, ptr(2))
		require.NotEqual(t, frozen.ID, current.ID)
		require.Equal(t, decUSD(24_000_000), current.Total)
		// The draft's own id reads its frozen terms, not the catalog's.
		mid := myCheckoutSession(t, a, frozen.ID)
		require.Equal(t, billing.CheckoutSessionOpen, mid.Status)
		require.Equal(t, billing.PaymentIntentRequiresAction, mid.Payment.Status)
		require.Equal(t, decUSD(19_980_000), mid.Total)
		require.Len(t, mid.Lines, 1)
		require.Equal(t, price.ID, mid.Lines[0].PriceID)
		require.Equal(t, decUSD(9_990_000), mid.Lines[0].UnitAmount)
		require.Nil(t, mid.Lines[0].Refusal, "a frozen line is not priced again")

		intent, _, ok := strings.Cut(waiting.Payment.NextAction.Payload["client_secret"], "_secret_")
		require.True(t, ok)
		require.True(t, p.core.Authenticate(intent))
		completed := confirmMyCheckoutSession(t, a, frozen.ID)
		require.Equal(t, billing.CheckoutSessionComplete, completed.Status)
		require.Equal(t, decUSD(19_980_000), completed.Total)
		require.NotNil(t, completed.InvoiceID)
		invoice, err := a.alphaRemote.Invoices().Get(t.Context(), *completed.InvoiceID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, invoice.Status)
		require.Equal(t, decUSD(19_980_000), invoice.Total)
		require.Equal(t, &price.ID, invoice.Lines[0].PriceID, "the frozen price, not the current one")
		require.Equal(t, decUSD(9_990_000), invoice.Lines[0].UnitAmount)
		require.Len(t, p.effects(t), 1)
		require.EqualValues(t, 1998, p.effects(t)[0].Amount)
	})

	t.Run("OR-J08-S109/drafts-are-not-checkouts-in-the-archive-metrics-or-dashboard", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		_, price := publicSale(t, a, "draft-left-out", amount("9.99 USD"), nil)
		draft := setDraftLine(t, a, a.aliceToken, price.ID, nil)
		window := &billing.MetricsRange{Last: "7d"}
		checkouts := func() map[string]int64 {
			out := map[string]int64{}
			for _, row := range metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"checkouts"}, By: []string{"step", "outcome"}, Range: window}) {
				if n := whole(t, row["checkouts"]); n != 0 {
					out[fmt.Sprint(row["step"])+"/"+fmt.Sprint(row["outcome"])] = n
				}
			}
			return out
		}
		board, err := invoke[*ops.Dashboard](t.Context(), a.alpha, "GetDashboard")
		require.NoError(t, err)
		require.NotNil(t, board.Profile)
		require.False(t, board.Profile.Checkouts, "a draft is no checkout")
		require.Empty(t, checkouts())

		paid := publicPurchase(t, a, p, price.ID, 1, 9_990_000, "left-out-sale")
		require.NotNil(t, paid.CheckoutSessionID)
		board, err = invoke[*ops.Dashboard](t.Context(), a.alpha, "GetDashboard")
		require.NoError(t, err)
		require.True(t, board.Profile.Checkouts)
		require.Equal(t, map[string]int64{"paid/paid": 1}, checkouts(), "the purchase counts; the draft beside it does not")
		_, found := myDraft(t, a, a.aliceToken)
		require.True(t, found)

		archive := string(archiveBytes(t, a.alpha))
		require.Contains(t, archive, paid.CheckoutSessionID.UUID().String(), "the archive carries the purchase")
		require.NotContains(t, archive, draft.ID.UUID().String(), "and leaves the draft behind")
	})

	t.Run("OR-J08-S110/zero-total-and-unit-drafts-complete-as-they-freeze", func(t *testing.T) {
		s, p := unitPaymentWorld(t)
		a := s.a
		_, free := publicSale(t, a, "draft-free", 0, nil)
		draft := setDraftLine(t, a, a.aliceToken, free.ID, nil)
		require.Equal(t, catalog.Decimal("0"), draft.Total)
		require.Empty(t, draft.PaymentOptions)
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, freezing(draft, 0))
		require.Equal(t, http.StatusCreated, status, string(raw))
		invoice := paidCheckoutInvoice(t, a, raw)
		require.Equal(t, &draft.ID, invoice.CheckoutSessionID)
		require.Equal(t, catalog.Decimal("0"), invoice.Total)
		require.Nil(t, invoice.Payment.PaymentID)
		_, found := myDraft(t, a, a.aliceToken)
		require.False(t, found)

		gold := s.pack(t, "draft-gold", "GOLD", 400, 365, unitPrice{"usd", 20_000_000, "USD"})
		sword := s.item(t, "draft-sword", catalog.OwnershipUnique, 50, "GOLD", "shop:draft-sword")
		s.buy(t, gold["usd"], 20_000_000, "buy-gold")
		draft = setDraftLine(t, a, a.aliceToken, sword, nil)
		require.Equal(t, catalog.Currency("GOLD"), draft.Currency)
		require.Equal(t, catalog.Decimal("50"), draft.Total)
		require.Empty(t, draft.PaymentOptions, "no provider takes a unit")
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, freezing(draft, 50))
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Contains(t, string(raw), `"code":"idempotency_key_required"`)
		still, found := myDraft(t, a, a.aliceToken)
		require.True(t, found, "a refused freeze spends nothing and keeps the draft")
		require.Equal(t, draft.ID, still.ID)
		unitBalance(t, a.alpha, s.alice, "GOLD", 400, 0, 400)
		status, raw = freezeDraft(t, a, draft, 50, "spend-draft")
		require.Equal(t, http.StatusCreated, status, string(raw))
		spent := paidCheckoutInvoice(t, a, raw)
		require.Equal(t, &draft.ID, spent.CheckoutSessionID)
		require.Equal(t, catalog.Currency("GOLD"), spent.Currency)
		require.Equal(t, catalog.Decimal("50"), spent.Total)
		unitBalance(t, a.alpha, s.alice, "GOLD", 350, 0, 350)
		_, found = myDraft(t, a, a.aliceToken)
		require.False(t, found)
		require.Len(t, p.effects(t), 1, "only the pack's card charge")
	})

	t.Run("OR-J08-S111/a-retried-freeze-racing-the-first-answers-its-checkout", func(t *testing.T) {
		a, _ := newPaymentWorld(t)
		_, price := publicSale(t, a, "draft-raced", amount("9.99 USD"), nil)
		draft := setDraftLine(t, a, a.aliceToken, price.ID, nil)
		// The first freeze holds once written; its retry passes the key
		// lookup meanwhile, then takes the draft's lock.
		hold := holdFreeze(t, draft.ID)
		freeze := func() raced {
			status, raw, err := a.do(t.Context(), http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, freezing(draft, 9_990_000), map[string]string{"Idempotency-Key": "raced-freeze"})
			return raced{status, raw, err}
		}
		first, retry := make(chan raced, 1), make(chan raced, 1)
		go func() { first <- freeze() }()
		reached(t, hold.held, "the first freeze is written")
		go func() { retry <- freeze() }()
		reached(t, hold.locking, "the retry passed its key lookup")
		hold.release()
		for _, got := range []struct {
			raced
			want int
		}{{<-first, http.StatusCreated}, {<-retry, http.StatusOK}} {
			require.NoError(t, got.err)
			require.Equal(t, got.want, got.status, string(got.raw))
			require.Equal(t, draft.ID, readCheckout(t, got.raw).ID, "the retry answers the first's checkout")
		}
		status, raw := freezeDraft(t, a, draft, 9_990_000, "another-request")
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), `"code":"checkout_session_not_draft"`)
		sessions, err := invoke[*billing.ListPage[billing.CheckoutSession]](t.Context(), a.alpha, "ListCheckoutSessions", billing.CheckoutSessionListParams{CustomerID: customerOf(a.alice)})
		require.NoError(t, err)
		require.Len(t, sessions.Items, 1)
		require.Equal(t, billing.CheckoutSessionOpen, sessions.Items[0].Status)
	})

	t.Run("OR-J08-S112/an-edit-racing-a-freeze-starts-a-new-draft", func(t *testing.T) {
		a, _ := newPaymentWorld(t)
		_, book := publicSale(t, a, "race-book", amount("9.99 USD"), nil)
		_, film := publicSale(t, a, "race-film", amount("2.5 USD"), nil)
		laptop := signIn(t, a.auth, a.alice).AccessToken
		draft := setDraftLine(t, a, a.aliceToken, book.ID, nil)
		hold := holdFreeze(t, draft.ID)
		froze, edited := make(chan raced, 1), make(chan raced, 1)
		go func() {
			status, raw, err := a.do(t.Context(), http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, freezing(draft, 9_990_000), map[string]string{"Idempotency-Key": "race-freeze"})
			froze <- raced{status, raw, err}
		}()
		reached(t, hold.held, "the freeze is written")
		go func() {
			status, raw, err := a.do(t.Context(), http.MethodPut, "/v1/me/checkout-sessions/draft/lines/"+film.ID.String(), laptop, billing.SetDraftLineParams{})
			edited <- raced{status, raw, err}
		}()
		holds(t, func() bool { return len(edited) == 0 }, 300*time.Millisecond, 20*time.Millisecond, "the edit waits for the freeze's lock")
		hold.release()
		frozenAnswer, editAnswer := <-froze, <-edited
		require.NoError(t, frozenAnswer.err)
		require.Equal(t, http.StatusCreated, frozenAnswer.status, string(frozenAnswer.raw))
		frozen := readCheckout(t, frozenAnswer.raw)
		require.Equal(t, draft.ID, frozen.ID)
		require.NoError(t, editAnswer.err)
		require.Equal(t, http.StatusOK, editAnswer.status, string(editAnswer.raw))
		next := readCheckout(t, editAnswer.raw)
		require.NotEqual(t, draft.ID, next.ID, "the edit started a new draft")
		require.Len(t, next.Lines, 1)
		require.Equal(t, film.ID, next.Lines[0].PriceID)
		kept := myCheckoutSession(t, a, frozen.ID)
		require.Len(t, kept.Lines, 1)
		require.Equal(t, book.ID, kept.Lines[0].PriceID, "the frozen terms never take the edit")
	})

	t.Run("OR-J08-S113/a-freeze-of-a-draft-changed-since-it-was-read-is-refused", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		_, book := publicSale(t, a, "stale-book", amount("9.99 USD"), nil)
		_, other := publicSale(t, a, "stale-other", amount("9.99 USD"), nil)
		laptop := signIn(t, a.auth, a.alice).AccessToken
		onPhone := setDraftLine(t, a, a.aliceToken, book.ID, nil)
		// The laptop swaps the line for another at the same total.
		setDraftLine(t, a, laptop, other.ID, nil)
		swapped := setDraftLine(t, a, laptop, book.ID, ptr(0))
		require.Equal(t, onPhone.ID, swapped.ID)
		require.Equal(t, onPhone.Total, swapped.Total)
		require.Equal(t, onPhone.Revision+2, swapped.Revision)

		status, raw := freezeDraft(t, a, onPhone, 9_990_000, "stale-freeze")
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), `"code":"revision_mismatch"`)
		require.Contains(t, string(raw), `"revision":`+strconv.FormatInt(swapped.Revision, 10))
		unnamed := billing.CreateMyCheckoutSessionParams{DraftID: onPhone.ID, ExpectedTotal: ptr(decUSD(9_990_000))}
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, unnamed, map[string]string{"Idempotency-Key": "unnamed-freeze"})
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Contains(t, string(raw), `"param":"expected_revision"`)
		still, found := myDraft(t, a, a.aliceToken)
		require.True(t, found, "refused freezes leave the draft")
		require.Equal(t, swapped.Revision, still.Revision)

		status, raw = freezeDraft(t, a, still, 9_990_000, "current-freeze")
		require.Equal(t, http.StatusCreated, status, string(raw))
		frozen := readCheckout(t, raw)
		require.Len(t, frozen.Lines, 1)
		require.Equal(t, other.ID, frozen.Lines[0].PriceID, "what the customer read is what froze")
		require.Equal(t, swapped.Revision, frozen.Revision)
		require.Empty(t, p.effects(t))
	})
}

// freezeHold holds the first freeze of a draft once it is written, until
// release, and says when a second reaches the draft's lock.
type freezeHold struct {
	held, locking chan struct{}
	release       func()
}

func holdFreeze(t *testing.T, draft billing.CheckoutSessionID) freezeHold {
	t.Helper()
	h := freezeHold{held: make(chan struct{}), locking: make(chan struct{})}
	release := make(chan struct{})
	var once, heldOnce sync.Once
	h.release = func() { once.Do(func() { close(release) }) }
	var locks atomic.Int32
	remove := failpoint.Set(func(ctx context.Context, site failpoint.Site) error {
		if site.Kind != checkout.FreezeFailpointKind || site.Operation != draft.UUID() {
			return nil
		}
		switch site.Point {
		case failpoint.BeforeLock:
			if locks.Add(1) == 2 {
				close(h.locking)
			}
		case failpoint.BeforeComplete:
			first := false
			heldOnce.Do(func() { first = true; close(h.held) })
			if first {
				select {
				case <-release:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
		}
		return nil
	})
	t.Cleanup(func() { h.release(); remove() })
	return h
}

// reached waits for ch to close.
func reached(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(30 * time.Second):
		require.FailNow(t, "not reached in 30s: "+what)
	}
}

// raced is one request's reply in a race.
type raced struct {
	status int
	raw    []byte
	err    error
}

// race sends requests at once and answers their statuses and checkout ids
// (zero for a refusal), in the order given.
func race(t *testing.T, requests ...func() (int, []byte, error)) ([]int, []billing.CheckoutSessionID) {
	t.Helper()
	start := make(chan struct{})
	answers := make([]chan raced, len(requests))
	for i, send := range requests {
		answers[i] = make(chan raced, 1)
		go func() {
			<-start
			status, raw, err := send()
			answers[i] <- raced{status, raw, err}
		}()
	}
	close(start)
	statuses, ids := make([]int, len(requests)), make([]billing.CheckoutSessionID, len(requests))
	for i := range requests {
		got := <-answers[i]
		require.NoError(t, got.err)
		statuses[i] = got.status
		if got.status < 300 {
			ids[i] = readCheckout(t, got.raw).ID
		}
	}
	return statuses, ids
}
