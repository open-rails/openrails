//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/stretchr/testify/require"
)

// dunningPolicy declares alpha's dunning policy.
func dunningPolicy(policy billing.DunningPolicy) func(*world) {
	return func(w *world) {
		m := cfgMerchant(w.cfg, "alpha")
		m.MerchantSettings.DunningPolicy = &policy
		setCfgMerchant(&w.cfg, "alpha", m)
	}
}

func TestDunningSchedule(t *testing.T) {
	t.Run("OR-J16-S50/a-monthly-renewal-takes-four-smart-retries-then-cancels", func(t *testing.T) {
		a, p, sub := purchasedMembershipWith(t, 30*24)
		enableLifecycleMaintenance(t, a)
		due := *sub.CurrentPeriodEndsAt
		p.core.SetDecline("4242", "insufficient_funds")
		a.clock.advanceTo(due)
		fleet := startFleet(t, a.world)
		charged := func() []billing.PaymentAttempt {
			attempts, err := invoke[*billing.ListPage[billing.PaymentAttempt]](t.Context(), a.alpha, "ListPaymentAttempts", billing.PaymentAttemptListParams{SubscriptionID: sub.ID, Kind: []string{"rebill", "dunning_retry"}})
			require.NoError(t, err)
			return attempts.Items
		}
		const day = 24 * time.Hour
		var scheduled []time.Time
		lastAttempt := due
		for i := range 4 {
			failures := i + 1
			runRegistered(t, fleet, "openrails.billing_pass", 2)
			// A decline is recorded before the case advances: wait for the
			// smart retry it scheduled, not for the attempt count alone.
			var declined *billing.Subscription
			eventually(t, func() bool {
				var err error
				declined, err = a.alpha.Subscriptions().Get(t.Context(), sub.ID)
				return err == nil && declined.Dunning != nil && declined.Dunning.Attempts == failures &&
					declined.Dunning.NextRetryAt != nil && declined.Dunning.NextRetryAt.After(lastAttempt)
			}, 20*time.Second, 20*time.Millisecond, "failure %d must be counted and its smart retry scheduled", failures)
			require.Equal(t, billing.SubscriptionStatus("past_due"), declined.Status)
			require.Equal(t, 4-i, *declined.Dunning.RetriesLeft)
			// Insufficient funds aims at the next payday; once the 15-day
			// window ends before it, the retry names the morning it uses.
			require.NotNil(t, declined.Dunning.RetryReason)
			require.NotNil(t, declined.Dunning.ScheduledWindow)
			if i == 0 {
				require.Equal(t, billing.DunningRetryReasonPaydayWindow, *declined.Dunning.RetryReason)
			}
			switch *declined.Dunning.RetryReason {
			case billing.DunningRetryReasonPaydayWindow:
				require.Contains(t, *declined.Dunning.ScheduledWindow, "(payday)")
			case billing.DunningRetryReasonBusinessHoursShift:
				require.Contains(t, *declined.Dunning.ScheduledWindow, "(business_hours)")
			default:
				t.Fatalf("retry %d has reason %q", failures, *declined.Dunning.RetryReason)
			}
			require.Equal(t, billing.DeclineInsufficientFunds, *declined.Dunning.LastFailureReason)
			nextRetry := *declined.Dunning.NextRetryAt
			require.True(t, nextRetry.Sub(lastAttempt) > day, "retry %d must exceed 24h after prior attempt", failures)
			require.False(t, nextRetry.After(due.Add(15*day)), "retry %d must not exceed 15-day ceiling", failures)
			require.True(t, nextRetry.Before(due.Add(30*day)), "retry %d must fit inside the billing cycle", failures)
			scheduled = append(scheduled, nextRetry)
			a.clock.advanceTo(nextRetry.Add(-time.Microsecond))
			runRegistered(t, fleet, "openrails.billing_pass", 2)
			require.Len(t, charged(), failures, "retry %d may not run before its smart window", failures)
			a.clock.Advance(time.Microsecond)
			lastAttempt = nextRetry
		}
		// The fifth failure spends the schedule.
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		ended := subscriptionState(t, a, sub.ID, "ended")
		require.NotNil(t, ended.CanceledAt)
		require.Nil(t, ended.Dunning)
		access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"membership:paid"}})
		require.NoError(t, err)
		require.False(t, access.Entitlements["membership:paid"])
		attempts := charged()
		require.Len(t, attempts, 5)
		// Newest first: retries 4..1 then the initial rebill at due.
		expectedTimes := []time.Time{scheduled[3], scheduled[2], scheduled[1], scheduled[0], due}
		for i, want := range expectedTimes {
			require.True(t, attempts[i].AttemptedAt.Equal(want), "attempt %d ran at %s, want %s", len(attempts)-i, attempts[i].AttemptedAt, want)
		}
		require.Equal(t, "rebill", attempts[4].Kind)
		require.Len(t, p.effects(t), 1, "five declines collect nothing")
		p.core.SetDecline("4242", "")
		a.clock.Advance(4 * day)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		require.Len(t, charged(), 5, "a canceled subscription is not charged again")
		require.Len(t, p.effects(t), 1)
	})
	t.Run("OR-J16-S56/a-held-engine-case-ends-once-the-merchant-is-armed", func(t *testing.T) {
		// An engine-billed subscription has no external provider schedule to
		// cancel: exhausting its dunning schedule ends it locally immediately
		// even while destructive_armed=false, with zero ControlDisarmed hold.
		a, p, sub := purchasedMembershipWith(t, 7*24)
		enableLifecycleMaintenance(t, a)
		armWorldDestructive(t, a.world, false)
		p.core.SetDecline("4242", "insufficient_funds")
		a.clock.advanceTo(*sub.CurrentPeriodEndsAt)
		fleet := startFleet(t, a.world)
		for attempt := 1; attempt <= 3; attempt++ {
			runRegistered(t, fleet, "openrails.billing_pass", 2)
			if attempt < 3 {
				var current *billing.Subscription
				eventually(t, func() bool {
					var err error
					current, err = a.alpha.Subscriptions().Get(t.Context(), sub.ID)
					return err == nil && current.Dunning != nil && current.Dunning.Attempts == attempt && current.Dunning.NextRetryAt != nil
				}, 20*time.Second, 20*time.Millisecond)
				a.clock.advanceTo(*current.Dunning.NextRetryAt)
			}
		}
		ended := subscriptionState(t, a, sub.ID, "ended")
		require.Equal(t, billing.EndReasonDunningExhausted, *ended.EndReason)
		require.Empty(t, incidentsOf(t, a.alpha, incidents.HoldControls, incidents.ControlDisarmed, ""))
		access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"membership:paid"}})
		require.NoError(t, err)
		require.False(t, access.Entitlements["membership:paid"])
		creates, effects := paymentIntentCreates(p), p.effects(t)
		a.clock.Advance(24 * time.Hour)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		require.Equal(t, creates, paymentIntentCreates(p), "ended subscription is not charged again")
		require.Equal(t, effects, p.effects(t))
	})
	t.Run("OR-J16-S57/a-customers-own-declined-payments-spend-no-scheduled-retry", func(t *testing.T) {
		a, p, sub := purchasedMembershipWith(t, 30*24)
		enableLifecycleMaintenance(t, a)
		due := *sub.CurrentPeriodEndsAt
		p.core.SetDecline("4242", "insufficient_funds")
		a.clock.advanceTo(due)
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		var first *billing.Subscription
		eventually(t, func() bool {
			var err error
			first, err = a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			return err == nil && first.Dunning != nil && first.Dunning.Attempts == 1 && first.Dunning.NextRetryAt != nil
		}, 20*time.Second, 20*time.Millisecond)
		firstRetry := *first.Dunning.NextRetryAt
		firstFinal := *first.Dunning.FinalRetryAt
		require.Equal(t, billing.SubscriptionStatus("past_due"), first.Status)
		require.Equal(t, 4, *first.Dunning.RetriesLeft)
		invoice := myRenewalInvoice(t, a, sub.ID)
		for i := range 3 {
			status, raw := payMyRenewal(t, a, invoice, chargedCard(t, a, sub), fmt.Sprintf("customer-decline-%d", i))
			require.Equal(t, http.StatusPaymentRequired, status, string(raw))
			require.Contains(t, string(raw), `"code":"card_declined"`)
		}
		retried, err := invoke[*billing.ListPage[billing.PaymentAttempt]](t.Context(), a.alpha, "ListPaymentAttempts", billing.PaymentAttemptListParams{SubscriptionID: sub.ID, Kind: []string{"customer_retry"}})
		require.NoError(t, err)
		require.Len(t, retried.Items, 3)
		current := subscriptionState(t, a, sub.ID, "past_due")
		require.Equal(t, 1, current.Dunning.Attempts)
		sameInstant(t, firstRetry, *current.Dunning.NextRetryAt)
		require.Equal(t, 4, *current.Dunning.RetriesLeft)
		sameInstant(t, firstFinal, *current.Dunning.FinalRetryAt)
		status, raw := payMyRenewal(t, a, invoice, chargedCard(t, a, sub), "past-the-cap")
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), `"code":"invoice_not_payable"`)
		a.clock.advanceTo(firstRetry)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		eventually(t, func() bool {
			current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			return err == nil && current.Dunning != nil && current.Dunning.Attempts == 2 &&
				current.Dunning.NextRetryAt != nil && current.Dunning.NextRetryAt.After(firstRetry)
		}, 20*time.Second, 20*time.Millisecond)
	})
	t.Run("OR-J16-S88/a-merchants-customer-retry-cap-is-honoured", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			setting *int
			limit   int
		}{
			{"none", ptr(0), 0},
			{"default", nil, 3},
			{"raised", ptr(4), 4},
		} {
			t.Run(tc.name, func(t *testing.T) {
				a, p, sub := purchasedMembershipWith(t, 7*24, dunningPolicy(billing.DunningPolicy{CustomerRetries: tc.setting}))
				card := chargedCard(t, a, sub)
				p.core.SetDecline("4242", "incorrect_zip")
				a.clock.advanceTo(*sub.CurrentPeriodEndsAt)
				fleet := startFleet(t, a.world)
				runRegistered(t, fleet, "openrails.billing_pass", 1)
				subscriptionSubState(t, a, sub.ID, "past_due", "awaiting_method")
				invoice := myRenewalInvoice(t, a, sub.ID)
				for i := range tc.limit {
					status, raw := payMyRenewal(t, a, invoice, card, fmt.Sprintf("corrected-address-%d", i))
					require.Equal(t, http.StatusPaymentRequired, status, string(raw))
					require.Contains(t, string(raw), `"code":"card_declined"`)
				}
				retried, err := invoke[*billing.ListPage[billing.PaymentAttempt]](t.Context(), a.alpha, "ListPaymentAttempts", billing.PaymentAttemptListParams{SubscriptionID: sub.ID, Kind: []string{"customer_retry"}})
				require.NoError(t, err)
				require.Len(t, retried.Items, tc.limit)
				creates := paymentIntentCreates(p)
				status, raw := payMyRenewal(t, a, invoice, card, "past-the-cap")
				require.Equal(t, http.StatusConflict, status, string(raw))
				require.Contains(t, string(raw), `"code":"invoice_not_payable"`)
				require.Equal(t, creates, paymentIntentCreates(p), "past the cap the card never reaches the provider")
				subscriptionSubState(t, a, sub.ID, "past_due", "awaiting_method")
				require.Len(t, p.effects(t), 1)
				// Another card is admitted whatever the cap.
				replacement := saveMethod(t, a, p, a.aliceToken, "5556")
				status, raw = payMyRenewal(t, a, invoice, replacement.ID, "replacement-card")
				require.Equal(t, http.StatusOK, status, string(raw))
				var paid billing.Invoice
				require.NoError(t, json.Unmarshal(raw, &paid))
				require.Equal(t, billing.InvoicePaid, paid.Status)
				subscriptionState(t, a, sub.ID, "active")
				require.Len(t, p.effects(t), 2, "enrollment and the renewal on the new card")
			})
		}
	})
	t.Run("OR-J16-S52/a-dunning-policy-past-the-networks-reattempt-limits-or-naming-retired-schedule-keys-is-refused", func(t *testing.T) {
		a, _ := newPSPWorld(t)
		patchRaw := func(dunning any) (int, []byte) {
			body := map[string]any{"display_name": "Alpha"}
			if dunning != nil {
				body["dunning_policy"] = dunning
			}
			return a.request(t, http.MethodPatch, "/v1/configuration", a.alphaKey.Secret, body)
		}
		for _, tc := range []struct {
			name, code, refusal string
			dunning             any
		}{
			{"cap", "invalid_param", "customer_retries must be between 0 and 5", billing.DunningPolicy{CustomerRetries: ptr(6)}},
			{"negative", "invalid_param", "customer_retries must be between 0 and 5", billing.DunningPolicy{CustomerRetries: ptr(-1)}},
			{"retired-strategy", "unknown_field", "unknown field retry_strategy", map[string]any{"retry_strategy": "fixed"}},
			{"retired-tiers", "unknown_field", "unknown field tiers", map[string]any{"tiers": []map[string]any{{"retry_after_hours": []int{24}}}}},
			{"retired-transient", "unknown_field", "unknown field transient_retry_minutes", map[string]any{"transient_retry_minutes": []int{5, 30}}},
		} {
			status, raw := patchRaw(tc.dunning)
			require.Equal(t, http.StatusBadRequest, status, "%s: %s", tc.name, raw)
			require.Contains(t, string(raw), fmt.Sprintf(`"code":%q`, tc.code), tc.name)
			require.Contains(t, string(raw), tc.refusal, tc.name)
		}
		var state billing.MerchantConfigurationState
		status, raw := patchRaw(nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.NoError(t, json.Unmarshal(raw, &state))
		require.Nil(t, state.DunningPolicy, "a refused policy is not stored")
		// Valid policy (customer_retries within 0..5 and access control) succeeds.
		status, raw = patchRaw(&billing.DunningPolicy{CustomerRetries: ptr(5), AccessDuringDunning: billing.DunningAccessSuspend})
		require.Equal(t, http.StatusOK, status, string(raw))
		state = billing.MerchantConfigurationState{}
		require.NoError(t, json.Unmarshal(raw, &state))
		require.NotNil(t, state.DunningPolicy)
		require.NotNil(t, state.DunningPolicy.CustomerRetries)
		require.Equal(t, 5, *state.DunningPolicy.CustomerRetries)
		require.Equal(t, billing.DunningAccessSuspend, state.DunningPolicy.AccessDuringDunning)
	})
	t.Run("OR-J16-S89/a-transient-decline-automatically-takes-the-built-in-outage-backoff-without-spending-a-retry", func(t *testing.T) {
		a, p, sub := purchasedMembershipWith(t, 7*24, dunningPolicy(billing.DunningPolicy{CustomerRetries: ptr(2)}))
		due := *sub.CurrentPeriodEndsAt
		p.core.SetDecline("4242", "try_again_later")
		a.clock.advanceTo(due)
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		declined := subscriptionState(t, a, sub.ID, "past_due")
		require.NotNil(t, declined.Dunning)
		require.Equal(t, 1, declined.Dunning.Attempts)
		require.NotNil(t, declined.Dunning.NextRetryAt)
		gap := declined.Dunning.NextRetryAt.Sub(due)
		require.GreaterOrEqual(t, gap, time.Hour, "first smart transient backoff step is 1h + jitter")
		require.Less(t, gap, time.Hour+15*time.Minute)
		require.NotNil(t, declined.Dunning.RetryReason)
		require.Equal(t, billing.DunningRetryReasonIssuerOutageBackoff, *declined.Dunning.RetryReason)
		require.Equal(t, 3, *declined.Dunning.RetriesLeft, "transient retry does not spend dunning failures")
		require.Len(t, p.effects(t), 1)
	})

	t.Run("OR-J16-S90/a-declined-renewal-retries-on-its-invoices-schedule-recovers-and-access-follows", func(t *testing.T) {
		a, p, sub := purchasedMembershipWith(t, 7*24)
		enableLifecycleMaintenance(t, a)
		due := *sub.CurrentPeriodEndsAt
		p.core.SetDecline("4242", "insufficient_funds")
		a.clock.advanceTo(due)
		fleet := startFleet(t, a.world)
		invoices := pgx.Identifier{a.schema, "invoices"}.Sanitize()
		caseOf := func(id billing.InvoiceID) (declines int, next *time.Time) {
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT dunning_declines, next_collection_attempt_at FROM "+invoices+" WHERE id = $1", id.UUID()).Scan(&declines, &next))
			return declines, next
		}
		// Two declines: each is charged against the renewal invoice's case and
		// schedules its next smart retry there.
		var invoice billing.InvoiceID
		lastAttempt := due
		for failures := range 2 {
			runRegistered(t, fleet, "openrails.billing_pass", 2)
			var current *billing.Subscription
			eventually(t, func() bool {
				var err error
				current, err = a.alpha.Subscriptions().Get(t.Context(), sub.ID)
				return err == nil && current.Dunning != nil && current.Dunning.Attempts == failures+1 &&
					current.Dunning.NextRetryAt != nil && current.Dunning.NextRetryAt.After(lastAttempt)
			}, 20*time.Second, 20*time.Millisecond, "decline %d", failures+1)
			require.Equal(t, billing.SubscriptionStatus("past_due"), current.Status)
			require.NotNil(t, current.Dunning.InvoiceID)
			invoice = *current.Dunning.InvoiceID
			declines, next := caseOf(invoice)
			require.Equal(t, failures+1, declines, "the invoice carries the case")
			require.True(t, next.Equal(*current.Dunning.NextRetryAt))
			require.True(t, entitled(t, a.alpha, sub.CustomerID, "membership:paid"), "dunning keeps access")
			lastAttempt = *current.Dunning.NextRetryAt
			a.clock.advanceTo(lastAttempt)
		}
		// The second retry is paid: the invoice is, its schedule clears, and the
		// member renews into the next period with access.
		p.core.SetDecline("4242", "")
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		renewed := subscriptionState(t, a, sub.ID, "active")
		require.Nil(t, renewed.Dunning)
		require.True(t, renewed.CurrentPeriodEndsAt.After(due))
		paid, err := a.alpha.Invoices().Get(t.Context(), invoice)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, paid.Status)
		declines, next := caseOf(invoice)
		require.Equal(t, 2, declines, "the counts stay as evidence")
		require.Nil(t, next)
		require.True(t, entitled(t, a.alpha, sub.CustomerID, "membership:paid"))
		// History still shows each try, every one naming the renewal invoice.
		named := 0
		for page := (billing.PageRequest{Limit: 50}); ; {
			history, err := invoke[*billing.SubscriptionHistory](t.Context(), a.alpha, "GetSubscriptionHistory", sub.ID, page)
			require.NoError(t, err)
			for _, e := range history.Events.Items {
				if e.Attempt != nil && e.Attempt.InvoiceID != nil && *e.Attempt.InvoiceID == invoice {
					named++
				}
				if e.Change != nil {
					require.NotEqual(t, "retry_schedule", e.Change.Kind)
				}
			}
			if history.Events.Next == "" {
				break
			}
			page.Cursor = history.Events.Next
		}
		require.Equal(t, 3, named, "two declines and the paid retry")
	})

}

// readersAgreeWithCheck requires that usage rating's held plans and the
// allowance levels' history hold key at each instant exactly when Check does,
// under today's policy (keep). The level history reads an allowance with a
// level of key, declared here.
func readersAgreeWithCheck(t *testing.T, a *authorityWorld, customer billing.CustomerID, product billing.ProductID, key string, instants ...time.Time) {
	t.Helper()
	_, err := invoke[*billing.Meter](t.Context(), a.alpha, "SetMeter", "access-reads", billing.SetMeterParams{EventType: "access-read", Aggregation: catalog.AggregationCount})
	require.NoError(t, err)
	_, err = invoke[*billing.Allowance](t.Context(), a.alpha, "SetAllowance", "access-reads", billing.SetAllowanceParams{
		Meter: "access-reads", Amount: "1", Levels: []catalog.AllowanceLevel{{Entitlement: key, Amount: "2"}},
		UsagePeriod: &catalog.UsagePeriod{Interval: "1 month"},
	})
	require.NoError(t, err)
	within := func(at, from time.Time, until *time.Time) bool {
		return !at.Before(from) && (until == nil || at.Before(*until))
	}
	for _, at := range instants {
		check, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{key}, At: at})
		require.NoError(t, err)
		var rated, leveled bool
		require.NoError(t, booksTx(t, a.world, func(ctx context.Context, q *gen.Queries) error {
			windows, err := q.ListHeldProductWindows(ctx, gen.ListHeldProductWindowsParams{
				MerchantID: a.alpha.MerchantID().UUID(), CustomerIds: []uuid.UUID{customer.UUID()}, ProductIds: []uuid.UUID{product.UUID()},
				Since: at, Until: at,
			})
			if err != nil {
				return err
			}
			for _, w := range windows {
				end := w.EndsAt
				if w.RevokedAt != nil && (end == nil || w.RevokedAt.Before(*end)) {
					end = w.RevokedAt
				}
				rated = rated || within(at, w.StartsAt, end)
			}
			history, err := q.ListCustomersProductEntitlementIntervals(ctx, gen.ListCustomersProductEntitlementIntervalsParams{
				MerchantID: a.alpha.MerchantID().UUID(), CustomerIds: []uuid.UUID{customer.UUID()}, HeldFrom: at, Now: a.clock.Now(),
			})
			if err != nil {
				return err
			}
			for _, h := range history {
				leveled = leveled || (h.Entitlement == key && within(at, h.StartsAt, h.EndsAt))
			}
			return nil
		}))
		require.Equal(t, check.Entitlements[key], rated, "rating at %s", at)
		require.Equal(t, check.Entitlements[key], leveled, "level history at %s", at)
	}
}

func TestHistoricalDunningAccess(t *testing.T) {
	t.Run("OR-J16-S230/keep-grace-survives-exhaustion-up-to-the-actual-final-decline", func(t *testing.T) {
		a, p, sub := purchasedMembershipWith(t, 7*24, atMicrosecond)
		enableLifecycleMaintenance(t, a)
		fleet := quietFleet(t, a.world)
		due := *sub.CurrentPeriodEndsAt
		const key = "membership:paid"
		check := func(at time.Time, allowed bool) {
			t.Helper()
			got, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{
				CustomerID: sub.CustomerID, Entitlements: []string{key}, Prefixes: []string{"membership:"}, At: at,
			})
			require.NoError(t, err)
			require.Equal(t, allowed, got.Entitlements[key], at.String())
			if allowed {
				require.Equal(t, []string{key}, got.Held["membership:"].Keys)
			} else {
				require.Empty(t, got.Held["membership:"].Keys)
			}
		}

		p.core.SetDecline("4242", "insufficient_funds")
		a.clock.advanceTo(due)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		first := dunnedOnce(t, a, sub.ID)
		a.clock.advanceTo(*first.Dunning.NextRetryAt)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		var scheduled time.Time
		eventually(t, func() bool {
			current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			if err != nil || current.Dunning == nil || current.Dunning.Attempts != 2 || current.Dunning.NextRetryAt == nil {
				return false
			}
			scheduled = *current.Dunning.NextRetryAt
			require.True(t, scheduled.After(a.clock.Now()), "the second decline and its next retry must be visible together")
			return true
		}, 20*time.Second, 20*time.Millisecond, "the final retry is scheduled")
		actual := scheduled.Add(time.Hour)
		a.clock.advanceTo(actual)
		subscriptionState(t, a, sub.ID, "past_due")
		check(actual, true)
		check(due.Add(time.Hour), true)
		live, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{
			CustomerID: sub.CustomerID, Entitlements: []string{key}, IncludeValidity: true,
		})
		require.NoError(t, err)
		require.True(t, live.Entitlements[key])
		require.Nil(t, live.ValidUntil)

		runRegistered(t, fleet, "openrails.billing_pass", 1)
		ended := subscriptionState(t, a, sub.ID, "ended")
		require.Equal(t, billing.EndReasonDunningExhausted, *ended.EndReason)
		sameInstant(t, actual, *ended.EndedAt)
		check(due.Add(time.Hour), true)
		check(scheduled, true)
		check(actual.Add(-time.Microsecond), true)
		check(actual, false)

		holders, err := invoke[*billing.ListPage[billing.CustomerEntitlement]](t.Context(), a.alpha, "ListEntitlements", billing.EntitlementListParams{
			Entitlements: []string{key}, At: scheduled,
		})
		require.NoError(t, err)
		require.Equal(t, []billing.CustomerEntitlement{{CustomerID: sub.CustomerID, Entitlement: key}}, holders.Items)
		tenure, err := invoke[*billing.AccessTenure](t.Context(), a.alpha, "GetAccessTenure", sub.CustomerID, billing.GetAccessTenureParams{
			Entitlements: []string{key}, At: actual,
		})
		require.NoError(t, err)
		require.Equal(t, int64(actual.Sub(*sub.CurrentPeriodStartsAt)/time.Second), tenure.Seconds[key])
		readersAgreeWithCheck(t, a, sub.CustomerID, sub.ProductID, key,
			due.Add(-time.Microsecond), due.Add(time.Microsecond), actual.Add(-time.Microsecond), actual.Add(time.Microsecond))

		compStarts := actual.Add(time.Hour)
		a.clock.advanceTo(compStarts)
		_, err = a.alpha.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{{
			CustomerID: sub.CustomerID, ProductID: sub.ProductID, Hours: ptr(1), Reason: billing.GrantReasonComp,
		}}, openrails.WithIdempotencyKey("comp-after-dunning"))
		require.NoError(t, err)
		check(actual, false)
		check(compStarts, true)
	})
	t.Run("OR-J16-S231/a-renewal-suspended-throughout-dunning-gains-no-historical-grace", func(t *testing.T) {
		policy := billing.DunningPolicy{
			AccessDuringDunning: billing.DunningAccessSuspend,
		}
		a, p, sub := purchasedMembershipWith(t, 7*24, atMicrosecond, dunningPolicy(policy))
		enableLifecycleMaintenance(t, a)
		fleet := quietFleet(t, a.world)
		due := *sub.CurrentPeriodEndsAt
		p.core.SetDecline("4242", "insufficient_funds")
		a.clock.advanceTo(due)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		first := dunnedOnce(t, a, sub.ID)
		require.False(t, entitled(t, a.alpha, sub.CustomerID, "membership:paid"))
		a.clock.advanceTo(*first.Dunning.NextRetryAt)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		var second *billing.Subscription
		eventually(t, func() bool {
			var err error
			second, err = a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			return err == nil && second.Dunning != nil && second.Dunning.Attempts == 2 && second.Dunning.NextRetryAt != nil
		}, 20*time.Second, 20*time.Millisecond, "second retry scheduled")
		a.clock.advanceTo(*second.Dunning.NextRetryAt)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		ended := subscriptionState(t, a, sub.ID, "ended")
		a.clock.Advance(time.Hour)
		redeclare(t, a.world, "alpha", func(m *billing.MerchantDeclaration) { m.DunningPolicy = nil })
		followed(t, fleet)
		check, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{
			CustomerID: sub.CustomerID, Entitlements: []string{"membership:paid"}, At: due,
		})
		require.NoError(t, err)
		require.False(t, check.Entitlements["membership:paid"])
		readersAgreeWithCheck(t, a, sub.CustomerID, sub.ProductID, "membership:paid",
			due.Add(-time.Microsecond), due.Add(time.Microsecond), ended.EndedAt.Add(-time.Microsecond), ended.EndedAt.Add(time.Microsecond))
	})
}
