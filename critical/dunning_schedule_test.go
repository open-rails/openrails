//go:build integration

package critical_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/riverqueue/river"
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
	t.Run("OR-J16-S50/a-monthly-renewal-is-retried-on-days-3-5-7-and-10-then-canceled", func(t *testing.T) {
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
		retries := []time.Duration{2 * day, 4 * day, 6 * day, 9 * day}
		for i, offset := range retries {
			failures := i + 1
			runRegistered(t, fleet, "openrails.billing_pass", 2)
			// A decline is recorded before the case advances: wait for the
			// retry it scheduled, not for the attempt count alone.
			var declined *billing.Subscription
			eventually(t, func() bool {
				var err error
				declined, err = a.alpha.Subscriptions().Get(t.Context(), sub.ID)
				return err == nil && declined.Dunning != nil && declined.Dunning.Attempts == failures &&
					declined.Dunning.NextRetryAt != nil && declined.Dunning.NextRetryAt.Equal(due.Add(offset))
			}, 20*time.Second, 20*time.Millisecond, "failure %d must be counted and its retry scheduled", failures)
			require.Equal(t, billing.SubscriptionStatus("past_due"), declined.Status)
			require.Equal(t, len(retries)-i, *declined.Dunning.RetriesLeft)
			sameInstant(t, due.Add(offset), *declined.Dunning.NextRetryAt)
			sameInstant(t, due.Add(9*day), *declined.Dunning.FinalRetryAt)
			require.Equal(t, billing.DeclineInsufficientFunds, *declined.Dunning.LastFailureReason)
			a.clock.advanceTo(due.Add(offset).Add(-time.Microsecond))
			runRegistered(t, fleet, "openrails.billing_pass", 2)
			require.Len(t, charged(), failures, "retry %d may not run before day %d", failures, int(offset/day)+1)
			a.clock.Advance(time.Microsecond)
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
		// Newest first.
		for i, offset := range []time.Duration{9 * day, 6 * day, 4 * day, 2 * day, 0} {
			require.True(t, attempts[i].AttemptedAt.Equal(due.Add(offset)), "attempt %d ran at %s, want %s", len(attempts)-i, attempts[i].AttemptedAt, due.Add(offset))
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
				eventually(t, func() bool {
					current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
					return err == nil && current.Dunning != nil && current.Dunning.Attempts == attempt && current.Dunning.NextRetryAt != nil
				}, 20*time.Second, 20*time.Millisecond)
				a.clock.Advance(24 * time.Hour)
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
		const day = 24 * time.Hour
		p.core.SetDecline("4242", "insufficient_funds")
		a.clock.advanceTo(due)
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		eventually(t, func() bool {
			current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			return err == nil && current.Dunning != nil && current.Dunning.Attempts == 1 &&
				current.Dunning.NextRetryAt != nil && current.Dunning.NextRetryAt.Equal(due.Add(2*day))
		}, 20*time.Second, 20*time.Millisecond)
		current := subscriptionState(t, a, sub.ID, "past_due")
		require.Equal(t, 4, *current.Dunning.RetriesLeft)
		sameInstant(t, due.Add(9*day), *current.Dunning.FinalRetryAt)
		invoice := myRenewalInvoice(t, a, sub.ID)
		for i := range 3 {
			status, raw := payMyRenewal(t, a, invoice, chargedCard(t, a, sub), fmt.Sprintf("customer-decline-%d", i))
			require.Equal(t, http.StatusPaymentRequired, status, string(raw))
			require.Contains(t, string(raw), `"code":"card_declined"`)
		}
		retried, err := invoke[*billing.ListPage[billing.PaymentAttempt]](t.Context(), a.alpha, "ListPaymentAttempts", billing.PaymentAttemptListParams{SubscriptionID: sub.ID, Kind: []string{"customer_retry"}})
		require.NoError(t, err)
		require.Len(t, retried.Items, 3)
		current = subscriptionState(t, a, sub.ID, "past_due")
		require.Equal(t, 1, current.Dunning.Attempts)
		sameInstant(t, due.Add(2*day), *current.Dunning.NextRetryAt)
		require.Equal(t, 4, *current.Dunning.RetriesLeft)
		sameInstant(t, due.Add(9*day), *current.Dunning.FinalRetryAt)
		status, raw := payMyRenewal(t, a, invoice, chargedCard(t, a, sub), "past-the-cap")
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), `"code":"invoice_not_payable"`)
		a.clock.advanceTo(due.Add(2 * day))
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		eventually(t, func() bool {
			current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			return err == nil && current.Dunning != nil && current.Dunning.Attempts == 2 &&
				current.Dunning.NextRetryAt != nil && current.Dunning.NextRetryAt.Equal(due.Add(4*day))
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
	t.Run("OR-J16-S52/a-dunning-policy-past-the-networks-reattempt-limits-is-refused", func(t *testing.T) {
		a, _ := newPSPWorld(t)
		tiers := func(monthly ...int) []billing.DunningTier {
			return []billing.DunningTier{{MaxCycleHours: 96}, {MaxCycleHours: 672, RetryAfterHours: []int{24, 48}}, {RetryAfterHours: monthly}}
		}
		daily := []int{24, 48, 72, 96, 120, 144, 168, 192, 216, 240}
		patch := func(policy *billing.DunningPolicy) (int, []byte) {
			body := map[string]any{"display_name": "Alpha"}
			if policy != nil {
				body["dunning_policy"] = policy
			}
			return a.request(t, http.MethodPatch, "/v1/configuration", a.alphaKey.Secret, body)
		}
		for _, tc := range []struct {
			name, refusal string
			policy        billing.DunningPolicy
		}{
			// 10 scheduled + 3 transient + 3 customer retries: 16 reattempts.
			{"thirty-days", "in 30 days", billing.DunningPolicy{Tiers: tiers(daily...), TransientRetryMinutes: ptr([]int{5, 30, 60}), CustomerRetries: ptr(3)}},
			// The first failure and 5 hourly retries, then 5 by the customer: 11 attempts in a day.
			{"one-day", "within 24 hours", billing.DunningPolicy{Tiers: tiers(1, 2, 3, 4, 5), TransientRetryMinutes: ptr([]int{}), CustomerRetries: ptr(5)}},
			{"cap", "customer_retries must be between 0 and 9", billing.DunningPolicy{CustomerRetries: ptr(10)}},
			{"negative", "customer_retries must be between 0 and 9", billing.DunningPolicy{CustomerRetries: ptr(-1)}},
		} {
			status, raw := patch(&tc.policy)
			require.Equal(t, http.StatusBadRequest, status, "%s: %s", tc.name, raw)
			require.Contains(t, string(raw), `"code":"invalid_param"`, tc.name)
			require.Contains(t, string(raw), tc.refusal, tc.name)
		}
		var state billing.MerchantConfigurationState
		status, raw := patch(nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.NoError(t, json.Unmarshal(raw, &state))
		require.Nil(t, state.DunningPolicy, "a refused policy is not stored")
		// 10 scheduled + 2 transient + 3 customer retries: 15 reattempts, the limit.
		status, raw = patch(&billing.DunningPolicy{Tiers: tiers(daily...), TransientRetryMinutes: ptr([]int{5, 30}), CustomerRetries: ptr(3)})
		require.Equal(t, http.StatusOK, status, string(raw))
		state = billing.MerchantConfigurationState{}
		require.NoError(t, json.Unmarshal(raw, &state))
		require.NotNil(t, state.DunningPolicy)
		require.NotNil(t, state.DunningPolicy.CustomerRetries)
		require.Equal(t, 3, *state.DunningPolicy.CustomerRetries)
		require.Len(t, state.DunningPolicy.Tiers, 3)
		require.Equal(t, daily, state.DunningPolicy.Tiers[2].RetryAfterHours)
	})
	t.Run("OR-J16-S89/an-omitted-transient-ladder-is-the-built-in-one-and-an-empty-list-is-none", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			policy billing.DunningPolicy
			next   time.Duration
			left   int
		}{
			// A try-again answer is retried five minutes on and spends no retry.
			{"omitted", billing.DunningPolicy{CustomerRetries: ptr(2)}, 5 * time.Minute, 3},
			// With no ladder it is an ordinary failure on the weekly schedule.
			{"empty", billing.DunningPolicy{CustomerRetries: ptr(2), TransientRetryMinutes: ptr([]int{})}, 24 * time.Hour, 2},
		} {
			t.Run(tc.name, func(t *testing.T) {
				a, p, sub := purchasedMembershipWith(t, 7*24, dunningPolicy(tc.policy))
				due := *sub.CurrentPeriodEndsAt
				p.core.SetDecline("4242", "try_again_later")
				a.clock.advanceTo(due)
				fleet := startFleet(t, a.world)
				runRegistered(t, fleet, "openrails.billing_pass", 2)
				declined := subscriptionState(t, a, sub.ID, "past_due")
				require.NotNil(t, declined.Dunning)
				require.Equal(t, 1, declined.Dunning.Attempts)
				sameInstant(t, due.Add(tc.next), *declined.Dunning.NextRetryAt)
				require.Equal(t, tc.left, *declined.Dunning.RetriesLeft)
				require.Len(t, p.effects(t), 1)
			})
		}
	})
	// The owner's examples: open cases follow the merchant's current policy
	// from their next step.
	weekly := func(hours ...int) billing.DunningPolicy {
		return billing.DunningPolicy{Tiers: []billing.DunningTier{{MaxCycleHours: 96}, {MaxCycleHours: 672, RetryAfterHours: hours}, {RetryAfterHours: []int{48, 96, 144, 216}}},
			TransientRetryMinutes: ptr([]int{})}
	}
	// setPolicy changes the declared policy and waits for its follow-up.
	setPolicy := func(t *testing.T, a *authorityWorld, fleet *river.Client[pgx.Tx], policy billing.DunningPolicy) {
		t.Helper()
		redeclare(t, a.world, "alpha", func(m *billing.MerchantDeclaration) { m.DunningPolicy = &policy })
		followed(t, fleet)
	}
	// declineThrough runs the pass at each due retry until the case has
	// charged n declines, each retry spaced as next gives it.
	declineThrough := func(t *testing.T, a *authorityWorld, fleet *river.Client[pgx.Tx], sub *billing.Subscription, n int, next func(int) time.Time) *billing.Subscription {
		t.Helper()
		var current *billing.Subscription
		for failures := 1; failures <= n; failures++ {
			runRegistered(t, fleet, "openrails.billing_pass", 2)
			eventually(t, func() bool {
				var err error
				current, err = a.alpha.Subscriptions().Get(t.Context(), sub.ID)
				return err == nil && current.Dunning != nil && current.Dunning.Attempts == failures &&
					current.Dunning.NextRetryAt != nil && current.Dunning.NextRetryAt.Equal(next(failures))
			}, 20*time.Second, 20*time.Millisecond, "decline %d and its retry", failures)
			require.NotNil(t, current.Dunning.InvoiceID, "the case is on the renewal invoice")
			if failures < n {
				a.clock.advanceTo(*current.Dunning.NextRetryAt)
			}
		}
		return current
	}
	t.Run("OR-J16-S51/a-lowered-policy-drops-a-retry-past-it-and-ends-the-case-when-it-was-due", func(t *testing.T) {
		a, p, sub := purchasedMembershipWith(t, 7*24, dunningPolicy(weekly(12, 24, 36, 48)))
		enableLifecycleMaintenance(t, a)
		due := *sub.CurrentPeriodEndsAt
		p.core.SetDecline("4242", "insufficient_funds")
		a.clock.advanceTo(due)
		fleet := startFleet(t, a.world)
		// The first charge and retries 1 to 3 decline: retry 4 waits.
		waiting := declineThrough(t, a, fleet, sub, 4, func(f int) time.Time { return due.Add(time.Duration(12*f) * time.Hour) })
		charges := p.effects(t)
		// Lowered to three retries: nothing ends when the policy is saved.
		setPolicy(t, a, fleet, weekly(12, 24, 36))
		subscriptionState(t, a, sub.ID, "past_due")
		require.True(t, waiting.Dunning.NextRetryAt.Equal(due.Add(48*time.Hour)))
		a.clock.advanceTo(due.Add(48 * time.Hour).Add(-time.Minute))
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		subscriptionState(t, a, sub.ID, "past_due")
		// When retry 4 was due, the case ends: retry 4 is never attempted.
		a.clock.Advance(2 * time.Minute)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		ended := subscriptionState(t, a, sub.ID, "ended")
		require.Equal(t, billing.EndReasonDunningExhausted, *ended.EndReason)
		require.Equal(t, charges, p.effects(t), "retry 4 never reached the provider")
	})
	t.Run("OR-J16-S53/a-raised-policy-gives-an-open-case-more-retries-at-its-new-spacing", func(t *testing.T) {
		a, p, sub := purchasedMembershipWith(t, 7*24, dunningPolicy(weekly(12, 24, 36, 48)))
		enableLifecycleMaintenance(t, a)
		due := *sub.CurrentPeriodEndsAt
		p.core.SetDecline("4242", "insufficient_funds")
		a.clock.advanceTo(due)
		fleet := startFleet(t, a.world)
		// The first charge and retries 1 and 2 decline: retry 3 waits for
		// due+36h.
		declineThrough(t, a, fleet, sub, 3, func(f int) time.Time { return due.Add(time.Duration(12*f) * time.Hour) })
		// Raised to five retries with shorter gaps: retry 3 moves to the new
		// spacing from the last decline (due+24h), and two more follow it.
		setPolicy(t, a, fleet, weekly(12, 24, 30, 40, 50))
		moved := subscriptionState(t, a, sub.ID, "past_due")
		require.True(t, moved.Dunning.NextRetryAt.Equal(due.Add(30*time.Hour)), "retry 3 at %v", moved.Dunning.NextRetryAt)
		require.Equal(t, 3, *moved.Dunning.RetriesLeft)
		a.clock.advanceTo(due.Add(30 * time.Hour))
		for i, at := range []time.Duration{40 * time.Hour, 50 * time.Hour} {
			runRegistered(t, fleet, "openrails.billing_pass", 2)
			eventually(t, func() bool {
				current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
				return err == nil && current.Dunning != nil && current.Dunning.Attempts == 4+i &&
					current.Dunning.NextRetryAt != nil && current.Dunning.NextRetryAt.Equal(due.Add(at))
			}, 20*time.Second, 20*time.Millisecond, "retry %d declines and the next follows", 3+i)
			a.clock.advanceTo(due.Add(at))
		}
		// Retry 5 declines: the raised schedule is spent.
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		eventually(t, func() bool {
			current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			return err == nil && current.Status == billing.SubscriptionEnded
		}, 20*time.Second, 20*time.Millisecond)
		require.Equal(t, 7, p.core.Attempts(""), "enrollment, the first charge and five retries reached Stripe")
		require.Len(t, p.effects(t), 1, "and only the enrollment was paid")
	})

	t.Run("OR-J16-S203/a-policy-change-followed-by-another-edit-before-its-follow-up-still-moves-open-cases", func(t *testing.T) {
		a, p, sub := purchasedMembershipWith(t, 7*24, dunningPolicy(weekly(12, 24, 36, 48)))
		enableLifecycleMaintenance(t, a)
		due := *sub.CurrentPeriodEndsAt
		p.core.SetDecline("4242", "insufficient_funds")
		a.clock.advanceTo(due)
		fleet := startFleet(t, a.world)
		declineThrough(t, a, fleet, sub, 3, func(f int) time.Time { return due.Add(time.Duration(12*f) * time.Hour) })
		// Both edits are recorded before either follow-up runs.
		require.NoError(t, fleet.QueuePause(t.Context(), queueBilling, nil))
		time.Sleep(time.Second) // the pause reaches the fleet within milliseconds
		policy := weekly(12, 24, 30, 40, 50)
		redeclare(t, a.world, "alpha", func(m *billing.MerchantDeclaration) { m.DunningPolicy = &policy })
		redeclare(t, a.world, "alpha", func(m *billing.MerchantDeclaration) { m.DisplayName = "Alpha renamed" })
		require.NoError(t, fleet.QueueResume(t.Context(), queueBilling, nil))
		followed(t, fleet)
		moved := subscriptionState(t, a, sub.ID, "past_due")
		require.True(t, moved.Dunning.NextRetryAt.Equal(due.Add(30*time.Hour)), "retry 3 moved onto the current policy: %v", moved.Dunning.NextRetryAt)
		require.Equal(t, 3, *moved.Dunning.RetriesLeft)
	})

	t.Run("OR-J16-S90/a-declined-renewal-retries-on-its-invoices-schedule-recovers-and-access-follows", func(t *testing.T) {
		a, p, sub := purchasedMembershipWith(t, 7*24)
		enableLifecycleMaintenance(t, a)
		due := *sub.CurrentPeriodEndsAt
		const day = 24 * time.Hour
		p.core.SetDecline("4242", "insufficient_funds")
		a.clock.advanceTo(due)
		fleet := startFleet(t, a.world)
		invoices := pgx.Identifier{a.schema, "invoices"}.Sanitize()
		caseOf := func(id billing.InvoiceID) (declines int, next *time.Time) {
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT dunning_declines, next_collection_attempt_at FROM "+invoices+" WHERE id = $1", id.UUID()).Scan(&declines, &next))
			return declines, next
		}
		// Two declines: each is charged against the renewal invoice's case and
		// schedules its next retry there, a day and then two after the due.
		var invoice billing.InvoiceID
		for failures, retry := range []time.Duration{day, 2 * day} {
			runRegistered(t, fleet, "openrails.billing_pass", 2)
			var current *billing.Subscription
			eventually(t, func() bool {
				var err error
				current, err = a.alpha.Subscriptions().Get(t.Context(), sub.ID)
				return err == nil && current.Dunning != nil && current.Dunning.Attempts == failures+1 &&
					current.Dunning.NextRetryAt != nil && current.Dunning.NextRetryAt.Equal(due.Add(retry))
			}, 20*time.Second, 20*time.Millisecond, "decline %d", failures+1)
			require.Equal(t, billing.SubscriptionStatus("past_due"), current.Status)
			require.NotNil(t, current.Dunning.InvoiceID)
			invoice = *current.Dunning.InvoiceID
			declines, next := caseOf(invoice)
			require.Equal(t, failures+1, declines, "the invoice carries the case")
			require.True(t, next.Equal(due.Add(retry)))
			require.True(t, entitled(t, a.alpha, sub.CustomerID, "membership:paid"), "dunning keeps access")
			a.clock.advanceTo(due.Add(retry))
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
			Tiers:               []billing.DunningTier{{MaxCycleHours: 96}, {RetryAfterHours: []int{24}}},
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
		subscriptionState(t, a, sub.ID, "ended")
		a.clock.Advance(time.Hour)
		redeclare(t, a.world, "alpha", func(m *billing.MerchantDeclaration) { m.DunningPolicy = nil })
		followed(t, fleet)
		check, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{
			CustomerID: sub.CustomerID, Entitlements: []string{"membership:paid"}, At: due,
		})
		require.NoError(t, err)
		require.False(t, check.Entitlements["membership:paid"])
	})
}
