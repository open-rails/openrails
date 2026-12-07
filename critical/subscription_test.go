//go:build integration

package critical_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/stretchr/testify/require"
)

func purchasedMembership(t *testing.T, intervalHours ...int) (*authorityWorld, *providerLedger, *billing.Subscription) {
	t.Helper()
	hours := 24
	if len(intervalHours) > 0 {
		hours = intervalHours[0]
	}
	return purchasedMembershipWith(t, hours)
}

func purchasedMembershipWith(t *testing.T, hours int, configure ...func(*world)) (*authorityWorld, *providerLedger, *billing.Subscription) {
	t.Helper()
	a, provider := newPaymentWorld(t, configure...)
	sub := buyMembership(t, a, a.alpha, provider, hours)
	effects := provider.effects(t)
	require.Len(t, effects, 1)
	require.Equal(t, "charge", effects[0].Kind)
	require.EqualValues(t, 1000, effects[0].Amount)
	return a, provider, sub
}

// buyMembership is alice buying a membership with a kept card at client's
// merchant, the one her sign-in is bound to; the engine renews it.
func buyMembership(t *testing.T, a *authorityWorld, client *openrails.Client, provider *providerLedger, hours int) *billing.Subscription {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), client, "CreateProduct", billing.CreateProductParams{Key: "membership", DisplayName: "Membership", Entitlements: []string{"membership:paid"}})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), client, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "membership-day", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), BillingIntervalHours: ptr(hours), AccessDurationHours: ptr(hours)}})
	require.NoError(t, err)
	token := provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})
	input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(decUSD(10_000_000)), Reusable: ptr(true), Payment: &billing.PaymentParams{Token: token}}
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "membership-purchase"})
	require.Equal(t, http.StatusCreated, status, string(raw))
	invoice := paidCheckoutInvoiceOf(t, client, raw)
	require.Equal(t, billing.InvoicePaid, invoice.Status)
	require.Len(t, invoice.Lines, 1)
	require.NotNil(t, invoice.Lines[0].SubscriptionID)
	require.NotNil(t, invoice.Payment.PaymentID)
	payment, err := client.Payments().Get(t.Context(), *invoice.Payment.PaymentID)
	require.NoError(t, err)
	require.Equal(t, decUSD(10_000_000), payment.Amount)
	require.Equal(t, billing.PaymentSucceeded, payment.Status)
	sub, err := client.Subscriptions().Get(t.Context(), *invoice.Lines[0].SubscriptionID)
	require.NoError(t, err)
	require.NotNil(t, sub.CurrentPeriodStartsAt)
	require.NotNil(t, sub.CurrentPeriodEndsAt)
	require.Equal(t, time.Duration(hours)*time.Hour, sub.CurrentPeriodEndsAt.Sub(*sub.CurrentPeriodStartsAt))
	return sub
}

func TestSubscriptions(t *testing.T) {
	t.Run("OR-J13-S01/paid-enrollment-has-one-charge-and-period", func(t *testing.T) {
		a, provider, sub := purchasedMembership(t)
		require.Equal(t, "active", string(sub.Status))
		customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
		require.Equal(t, customer, sub.CustomerID)
		access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{"membership:paid"}})
		require.NoError(t, err)
		require.True(t, access.Entitlements["membership:paid"])
		facts, err := invoke[*billing.EventPage](t.Context(), a.alpha, "ListEvents", billing.EventListParams{Types: []string{"payment.settled", "invoice.paid"}, Limit: 100})
		require.NoError(t, err)
		settled, completed := 0, 0
		for _, event := range facts.Data {
			if event.Type == "payment.settled" {
				settled++
			}
			if event.Type == "invoice.paid" {
				completed++
			}
		}
		require.Equal(t, 1, settled)
		require.Equal(t, 1, completed)
		paid, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: sub.ID})
		require.NoError(t, err)
		require.Len(t, paid.Items, 1)
		require.NotNil(t, paid.Items[0].Card, "the payment names the card it charged")
		require.Equal(t, "visa", *paid.Items[0].Card.Brand)
		require.Equal(t, "4242", *paid.Items[0].Card.Last4)
		require.Empty(t, provider.core.Unexpected())
	})
	t.Run("OR-J17-S01/cancel-resume-keeps-the-purchased-window", func(t *testing.T) {
		a, provider, sub := purchasedMembership(t)
		mrr := func() int64 {
			result, err := invoke[*billing.MetricsResult](t.Context(), a.alpha, "QueryMetrics", billing.QueryMetricsParams{Measures: []string{"mrr"},
				Range: &billing.MetricsRange{From: a.clock.Now().Add(-time.Hour).Format(time.RFC3339), To: a.clock.Now().Add(time.Second).Format(time.RFC3339)}})
			require.NoError(t, err)
			var total int64
			for _, row := range result.Rows {
				if cell := row[len(row)-1]; cell != nil {
					total += parseUSD(t, catalog.Decimal(fmt.Sprint(cell)))
				}
			}
			return total
		}
		renewing := mrr()
		require.Positive(t, renewing)
		end := *sub.CurrentPeriodEndsAt
		status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/cancel", a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))
		var canceled billing.Subscription
		require.NoError(t, json.Unmarshal(raw, &canceled))
		require.True(t, canceled.Resumable, "an ordinary customer cancellation remains reversible within the paid period")
		require.Equal(t, "active", string(canceled.Status))
		require.True(t, canceled.CancelAtPeriodEnd)
		sameInstant(t, end, *canceled.CurrentPeriodEndsAt)
		require.Equal(t, renewing, mrr(), "a subscription canceled at period end adds its MRR until its end")
		scheduled, err := invoke[*billing.MetricsResult](t.Context(), a.alpha, "QueryMetrics", billing.QueryMetricsParams{Measures: []string{"scheduled_mrr"}, By: []string{"movement"},
			Range: &billing.MetricsRange{From: a.clock.Now().Format(time.RFC3339), To: end.Add(time.Second).Format(time.RFC3339)}})
		require.NoError(t, err)
		require.Len(t, scheduled.Rows, 1)
		require.Equal(t, "churn", scheduled.Rows[0][0], "the cancel schedules its churn at the end")
		for _, sample := range []struct {
			at      time.Time
			allowed bool
		}{{a.clock.Now(), true}, {end.Add(-time.Microsecond), true}, {end, false}} {
			access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"membership:paid"}, At: sample.at})
			require.NoError(t, err)
			require.Equal(t, sample.allowed, access.Entitlements["membership:paid"], sample.at.String())
		}
		resumed, err := invoke[*billing.Subscription](t.Context(), a.alpha, "ResumeSubscription", sub.ID)
		require.NoError(t, err)
		require.Equal(t, "active", string(resumed.Status))
		require.False(t, resumed.CancelAtPeriodEnd)
		sameInstant(t, end, *resumed.CurrentPeriodEndsAt)
		require.Equal(t, renewing, mrr())
		require.Len(t, provider.effects(t), 1, "cancel/resume inside the paid period does not buy another period")
		// A merchant revocation is a different decision and may not be undone
		// by treating it as an ordinary customer pause.
		adminCanceled, err := a.alpha.Subscriptions().Cancel(t.Context(), sub.ID, billing.CancelSubscriptionParams{Reason: "Merchant ends future service"})
		require.NoError(t, err)
		require.False(t, adminCanceled.Resumable)
		status, raw = a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/resume", a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Contains(t, string(raw), `"code":"invalid_param"`)
		require.Len(t, provider.effects(t), 1)

	})
	t.Run("OR-J17-S24/a-customers-cancel-stores-none-of-their-words", func(t *testing.T) {
		a, _, sub := purchasedMembership(t)
		path := "/v1/me/subscriptions/" + sub.ID.String() + "/cancel"
		// Owner decision (2026-12-05, #1935): customer cancel accepts an optional
		// bounded "reason" (tested in customer_sessions_test.go), while unknown
		// feedback fields remain rejected and no feedback columns exist in schema.
		status, raw := a.request(t, http.MethodPost, path, a.aliceToken, map[string]any{"feedback": "Too expensive for me"})
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Contains(t, string(raw), `"code":"unknown_field"`)
		require.Contains(t, string(raw), `"param":"feedback"`)
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, current.Status)
		require.False(t, current.CancelAtPeriodEnd)

		status, raw = a.request(t, http.MethodPost, path, a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var canceled map[string]any
		require.NoError(t, json.Unmarshal(raw, &canceled))
		require.Equal(t, "active", canceled["status"])
		require.Equal(t, true, canceled["cancel_at_period_end"])
		require.NotContains(t, canceled, "cancel_feedback")
		// Its billing facts stay: a member's cancel, decided by her, no reason when omitted.
		decisions := cancelDecisions(t, a.world, a.alpha.MerchantID().UUID(), sub.ID.UUID())
		require.Len(t, decisions, 1)
		require.Equal(t, "user", decisions[0].CancelType)
		require.Empty(t, decisions[0].Reason)
		require.NotEmpty(t, decisions[0].Actor)
		var columns int
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM information_schema.columns WHERE table_schema = $1 AND column_name LIKE '%feedback%'", a.schema).Scan(&columns))
		require.Zero(t, columns, "no table of OpenRails' holds a customer's feedback")
	})
}
