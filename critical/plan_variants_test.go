//go:build integration

package critical_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/billing/ops"
)

// A plan sold through several PSPs is one plan: its provider prices on its
// terms are its variants.
func TestPlanVariants(t *testing.T) {
	t.Run("OR-J53-S32/a-providers-price-on-a-plans-terms-is-that-plan", providerVariants)
}

// The member product sells $10 a month as the merchant's own price and as
// two CCBill FlexForms on the same terms: one plan, so the overview has no
// Plans section, and a member who joins on a FlexForm begins on the
// merchant's plan and holds it. A FlexForm at $15 is a second plan.
func providerVariants(t *testing.T) {
	day := 24 * time.Hour
	// Full writes: a merchant takes new payments only under them.
	a := ccbillWebhookWorld(t, fullWrites)
	flex := ccbillMemberPrice(t, a.alpha)
	read, err := invoke[*billing.Price](t.Context(), a.alpha, "GetPrice", flex)
	require.NoError(t, err)
	_, err = invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: read.ProductID, Key: "member-monthly", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000),
		BillingIntervalHours: ptr(720), AccessDurationHours: ptr(720)}})
	require.NoError(t, err)
	_, err = invoke[*billing.Price](t.Context(), a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: read.ProductID, Key: "ccbill-monthly-b", PSP: "ccbill", FlexID: "critical-flex-b",
		Currency: "USD", UnitAmount: ptr(decUSD(10_000_000)), BillingIntervalHours: ptr(720)})
	require.NoError(t, err)
	plans := func() bool {
		t.Helper()
		board, err := invoke[*ops.Dashboard](t.Context(), a.alpha, "GetDashboard")
		require.NoError(t, err)
		for _, w := range board.Widgets {
			if w.ID == "section-plans" || strings.HasPrefix(w.ID, "kpi-net-expansion") || w.ID == "entry-plans" {
				return true
			}
		}
		return false
	}
	require.False(t, plans(), "one plan sold three ways: no Plans section")

	// Bob joins on the first FlexForm; six days on he still holds it.
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.bobToken, billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: flex}},
		ExpectedTotal: ptr(decUSD(10_000_000)), Payment: &billing.PaymentParams{ReturnURL: alphaSite + "/paid"}}, map[string]string{"Idempotency-Key": "ccbill-bob-member"})
	require.Equal(t, http.StatusCreated, status, string(raw))
	session := readCheckout(t, raw)
	require.Nil(t, session.InvoiceID)
	require.NotNil(t, session.Payment.NextAction, string(raw))
	form, err := url.Parse(*session.Payment.NextAction.URL)
	require.NoError(t, err)
	status, body := ccbillNotice(t, a, "NewSaleSuccess", map[string]any{"subscriptionId": "0910000000000005001", "transactionId": "0810000000000005001",
		"reservationId": form.Query().Get("reservationId"), "flexId": "critical-flex", "username": a.bob.Username, "billedInitialPrice": "10.00", "billedRecurringPrice": "10.00",
		"billedCurrencyCode": "840", "nextRenewalDate": a.clock.Now().UTC().Add(720 * time.Hour).Format(time.DateOnly), "cardType": "VISA", "last4": "1111"})
	require.Equal(t, http.StatusOK, status, body)
	invoice := waitForCheckoutInvoice(t, a, session.ID)
	require.Len(t, invoice.Lines, 1)
	sub := onlySubscription(t, a.alpha, customerOf(a.bob))
	require.Equal(t, &sub.ID, invoice.Lines[0].SubscriptionID)
	require.NotNil(t, sub.PriceID)
	require.Equal(t, flex, *sub.PriceID, "on the FlexForm")
	a.clock.Advance(6 * day)

	now := a.clock.Now().UTC().Truncate(time.Second)
	month := &billing.MetricsRange{From: now.Add(-30 * day).Format(time.RFC3339), To: now.Add(time.Hour).Format(time.RFC3339)}
	entry := only(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"entries"}, By: []string{"plan"}, Range: month, Filters: usdOnly}))
	require.Equal(t, "ccbill-member:member-monthly", entry["plan"], "began on the merchant's plan, not its FlexForm")
	require.EqualValues(t, 1, whole(t, entry["entries"]))
	since := &billing.MetricsRange{From: now.Add(-5 * day).Format(time.RFC3339), To: now.Add(time.Hour).Format(time.RFC3339)}
	held := only(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"plan_move_rate"}, By: []string{"from_plan"}, Range: since}))
	require.Equal(t, "ccbill-member:member-monthly", held["from_plan"])
	require.InDelta(t, 0, fraction(t, held["plan_move_rate"]), 1e-9)

	_, err = invoke[*billing.Price](t.Context(), a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: read.ProductID, Key: "ccbill-monthly-15", PSP: "ccbill", FlexID: "critical-flex-15",
		Currency: "USD", UnitAmount: ptr(decUSD(15_000_000)), BillingIntervalHours: ptr(720)})
	require.NoError(t, err)
	require.True(t, plans(), "a second price point is a second plan")
}
