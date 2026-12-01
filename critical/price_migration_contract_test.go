//go:build integration

package critical_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

func membershipAtPrice(t *testing.T, a *authorityWorld, p *providerLedger, price billing.PriceID, token, key string) *billing.Subscription {
	t.Helper()
	input := billing.CreateMyInvoiceParams{Lines: []billing.InvoiceLineParams{{PriceID: price}}, ExpectedTotal: ptr(int64(10_000_000)), Reusable: ptr(true), Payment: &billing.InvoicePaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}
	status, raw := a.request(t, http.MethodPost, "/v1/me/invoices", token, input, map[string]string{"Idempotency-Key": key})
	require.Equal(t, http.StatusCreated, status, string(raw))
	var invoice billing.Invoice
	require.NoError(t, json.Unmarshal(raw, &invoice))
	require.Equal(t, billing.InvoiceComplete, invoice.Status)
	require.Len(t, invoice.Lines, 1)
	require.NotNil(t, invoice.Lines[0].SubscriptionID)
	sub, err := a.alpha.GetSubscription(t.Context(), *invoice.Lines[0].SubscriptionID)
	require.NoError(t, err)
	return sub
}

func migrationPrice(t *testing.T, a *authorityWorld, sub *billing.Subscription, key string, amount int64) *billing.Price {
	t.Helper()
	price, err := a.alpha.CreatePrice(t.Context(), billing.CreatePriceParams{ProductID: sub.ProductID, Key: key, Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: amount, BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24)}})
	require.NoError(t, err)
	return price
}

func TestPriceMigrationContracts(t *testing.T) {
	t.Run("OR-J19-S02/failed-provider-push-is-retried-by-its-operation", func(t *testing.T) {
		a, p, sub := nmiMembership(t, func(s *nmimock.Schedule) { s.Plan, s.Custom = "", true })
		target, err := a.alpha.CreatePrice(t.Context(), billing.CreatePriceParams{ProductID: sub.ProductID, Key: "replacement-weekly", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 20_000_000, BillingIntervalHours: ptr(168), AccessDurationHours: ptr(168)}})
		require.NoError(t, err)
		p.core.FailScheduleUpdates(1)
		migration, err := a.alpha.CreatePriceMigration(t.Context(), billing.CreatePriceMigrationParams{FromPriceID: *sub.PriceID, ToPriceID: target.ID, AcknowledgeShortNotice: true})
		require.NoError(t, err)
		require.Equal(t, 1, migration.Scheduled, "the push is recorded with the move")
		require.Zero(t, migration.Blocked)
		require.False(t, migrationSettled(t, a.world, migration.ID))
		fleet := manualFleet(t, a.world)
		require.Eventually(t, func() bool {
			wakeOperations(t, fleet)
			return len(p.core.ScheduleUpdates(*sub.RailSubscriptionID)) > 0
		}, 20*time.Second, 50*time.Millisecond)
		// The clock moves only once the failed push has recorded its retry.
		require.Eventually(t, func() bool { return operationsIdle(t, fleet) }, 20*time.Second, 50*time.Millisecond)
		a.clock.Advance(time.Hour)
		require.Eventually(t, func() bool {
			wakeOperations(t, fleet)
			result, err := a.alpha.GetPriceMigration(t.Context(), migration.ID)
			return err == nil && result.Applied == 1
		}, 20*time.Second, 50*time.Millisecond)
		result, err := a.alpha.GetPriceMigration(t.Context(), migration.ID)
		require.NoError(t, err)
		require.Zero(t, result.Blocked)
		require.Zero(t, result.Scheduled)
		current, err := a.alpha.GetSubscription(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, target.ID, *current.PriceID)
		require.Equal(t, sub.CurrentPeriodEndsAt, current.CurrentPeriodEndsAt)
		require.Equal(t, "20.00", p.core.Schedule(*sub.RailSubscriptionID).Amount)
		require.Len(t, p.core.ScheduleUpdates(*sub.RailSubscriptionID), 2, "one failed push and one retry")
		require.True(t, migrationSettled(t, a.world, migration.ID), "the command settles with its last move")
		p.money(t, 1, 1000)
	})
	t.Run("OR-J19-S08", func(t *testing.T) {
		for _, c := range []struct {
			name, reason string
			schedule     func(*nmimock.Schedule)
		}{
			{"named-plan", "nmi_named_plan", func(*nmimock.Schedule) {}},
			{"unstated-plan-payments", "nmi_plan_payments_unknown", func(s *nmimock.Schedule) { s.Plan, s.Custom, s.UnstatedPayments = "", true, true }},
		} {
			t.Run(c.name, func(t *testing.T) {
				a, p, sub := nmiMembership(t, c.schedule)
				target, err := a.alpha.CreatePrice(t.Context(), billing.CreatePriceParams{ProductID: sub.ProductID, Key: "unpushable-weekly", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 20_000_000, BillingIntervalHours: ptr(168), AccessDurationHours: ptr(168)}})
				require.NoError(t, err)
				migration, err := a.alpha.CreatePriceMigration(t.Context(), billing.CreatePriceMigrationParams{FromPriceID: *sub.PriceID, ToPriceID: target.ID, AcknowledgeShortNotice: true})
				require.NoError(t, err)
				require.Equal(t, 1, migration.Scheduled)
				fleet := manualFleet(t, a.world)
				require.Eventually(t, func() bool {
					wakeOperations(t, fleet)
					result, err := a.alpha.GetPriceMigration(t.Context(), migration.ID)
					return err == nil && result.Blocked == 1
				}, 20*time.Second, 50*time.Millisecond, "a push NMI can never take blocks its move")
				require.True(t, migrationSettled(t, a.world, migration.ID), "a blocked move is terminal")
				findings, err := a.alpha.ListFindings(t.Context(), billing.FindingListParams{Type: "life.price_migration.blocked"})
				require.NoError(t, err)
				require.Len(t, findings.Items, 1)
				finding := findings.Items[0]
				require.Equal(t, migration.ID.String()+"/"+c.reason, finding.SubjectKey)
				require.Equal(t, c.reason, finding.Evidence["reason"])
				require.Equal(t, sub.ID.String(), finding.Evidence["subscription_id"])
				require.NotNil(t, finding.RecommendedAction)
				// Nothing retries it: time passes and the schedule is never written.
				require.Eventually(t, func() bool { return operationsIdle(t, fleet) }, 20*time.Second, 50*time.Millisecond)
				for range 3 {
					a.clock.Advance(6 * time.Hour)
					wakeOperations(t, fleet)
					require.Eventually(t, func() bool { return operationsIdle(t, fleet) }, 20*time.Second, 50*time.Millisecond)
				}
				require.Empty(t, p.core.ScheduleUpdates(*sub.RailSubscriptionID))
				require.Equal(t, "10.00", p.core.Schedule(*sub.RailSubscriptionID).Amount)
				current, err := a.alpha.GetSubscription(t.Context(), sub.ID)
				require.NoError(t, err)
				require.Equal(t, sub.PriceID, current.PriceID)
				require.Nil(t, current.ScheduledChange)
				result, err := a.alpha.GetPriceMigration(t.Context(), migration.ID)
				require.NoError(t, err)
				require.Equal(t, 1, result.Blocked)
				require.Zero(t, result.Scheduled)
			})
		}
	})
	t.Run("OR-J19-S03", func(t *testing.T) {
		for _, profile := range []string{"pending", "already-applied"} {
			t.Run(profile, func(t *testing.T) {
				a, p, alice := purchasedMembership(t)
				bob := membershipAtPrice(t, a, p, *alice.PriceID, a.bobToken, "ineligible-membership")
				target := migrationPrice(t, a, alice, "cancelable-migration", 30_000_000)
				reserved := upgradePrice(t, a, alice)
				_, err := a.alpha.ChangeSubscription(t.Context(), "ineligible-change", bob.ID, billing.ChangeSubscriptionParams{PriceID: &reserved.ID, Reason: "Retain this accepted change"})
				require.NoError(t, err)
				migration, err := a.alpha.CreatePriceMigration(t.Context(), billing.CreatePriceMigrationParams{FromPriceID: *alice.PriceID, ToPriceID: target.ID, AcknowledgeShortNotice: true})
				require.NoError(t, err)
				require.Equal(t, 1, migration.Scheduled)
				require.Equal(t, 1, migration.Skipped)
				fleet := startFleet(t, a.world)
				if profile == "already-applied" {
					a.clock.Advance(alice.CurrentPeriodEndsAt.Sub(a.clock.Now()))
					runRegistered(t, fleet, "openrails.billing_pass", 2)
					require.Eventually(t, func() bool {
						current, err := a.alpha.GetPriceMigration(t.Context(), migration.ID)
						return err == nil && current.Applied == 1
					}, 20*time.Second, 20*time.Millisecond)
				}
				canceled, err := a.alpha.CancelPriceMigration(t.Context(), migration.ID)
				require.NoError(t, err)
				if profile == "pending" {
					require.Equal(t, 1, canceled.Canceled)
					a.clock.Advance(alice.CurrentPeriodEndsAt.Sub(a.clock.Now()))
				} else {
					require.Zero(t, canceled.Canceled)
					require.Equal(t, 1, canceled.PriceMigration.Applied)
				}
				runRegistered(t, fleet, "openrails.billing_pass", 2)
				alicePrice := *alice.PriceID
				aliceAmount := int64(1000)
				if profile == "already-applied" {
					alicePrice, aliceAmount = target.ID, 3000
				}
				for _, expected := range []struct {
					sub   *billing.Subscription
					price billing.PriceID
				}{{alice, alicePrice}, {bob, reserved.ID}} {
					require.Eventually(t, func() bool {
						current, err := a.alpha.GetSubscription(t.Context(), expected.sub.ID)
						return err == nil && *current.PriceID == expected.price && current.CurrentPeriodStartsAt.Equal(*expected.sub.CurrentPeriodEndsAt)
					}, 20*time.Second, 20*time.Millisecond)
				}
				var amounts []int64
				for _, effect := range p.effects(t) {
					amounts = append(amounts, effect.Amount)
				}
				require.ElementsMatch(t, []int64{1000, 1000, aliceAmount, 2000}, amounts)
				repeated, err := a.alpha.CancelPriceMigration(t.Context(), migration.ID)
				require.NoError(t, err)
				require.Zero(t, repeated.Canceled)
				require.Len(t, p.effects(t), 4)
			})
		}
	})
	t.Run("OR-J19-S04/active-renewal-keeps-its-admitted-price", func(t *testing.T) {
		a, p, sub := purchasedMembership(t)
		target := migrationPrice(t, a, sub, "after-accepted-renewal", 30_000_000)
		due := *sub.CurrentPeriodEndsAt
		gate := &wireGate{arrived: make(chan struct{}), release: make(chan struct{})}
		p.mu.Lock()
		p.responseGate = gate
		p.mu.Unlock()
		defer gate.unblock()
		a.clock.Advance(due.Sub(a.clock.Now()))
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		select {
		case <-gate.arrived:
		case <-time.After(15 * time.Second):
			t.Fatal("renewal did not reach provider acceptance")
		}
		migration, err := a.alpha.CreatePriceMigration(t.Context(), billing.CreatePriceMigrationParams{FromPriceID: *sub.PriceID, ToPriceID: target.ID, AcknowledgeShortNotice: true})
		require.NoError(t, err)
		require.Equal(t, 1, migration.Skipped)
		require.Zero(t, migration.Scheduled)
		require.Zero(t, migration.Applied)
		pending, err := a.alpha.GetSubscription(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Nil(t, pending.ScheduledChange)
		require.Equal(t, sub.PriceID, pending.PriceID)
		gate.unblock()
		renewalSettled(t, a, p, sub, due)
		result, err := a.alpha.GetPriceMigration(t.Context(), migration.ID)
		require.NoError(t, err)
		require.Equal(t, 1, result.Skipped)
		require.Zero(t, result.Applied)
	})
	t.Run("OR-J19-S01/only-eligible-subscription-moves-at-the-paid-boundary", func(t *testing.T) {
		a, p, alice := purchasedMembership(t)
		bob := membershipAtPrice(t, a, p, *alice.PriceID, a.bobToken, "bob-membership")
		target := migrationPrice(t, a, alice, "migration-thirty", 30_000_000)
		reserved := upgradePrice(t, a, alice)
		_, err := a.alpha.ChangeSubscription(t.Context(), "bob-reserved-change", bob.ID, billing.ChangeSubscriptionParams{PriceID: &reserved.ID, Reason: "Already accepted customer change"})
		require.NoError(t, err)
		params := billing.CreatePriceMigrationParams{FromPriceID: *alice.PriceID, ToPriceID: target.ID, EffectiveAt: *alice.CurrentPeriodEndsAt, AcknowledgeShortNotice: true}
		preview, err := a.alpha.PreviewPriceMigration(t.Context(), params)
		require.NoError(t, err)
		require.Equal(t, 2, preview.Matched)
		require.Equal(t, 1, preview.Scheduled)
		require.Equal(t, 1, preview.Skipped)
		migration, err := a.alpha.CreatePriceMigration(t.Context(), params)
		require.NoError(t, err)
		require.Equal(t, 1, migration.Scheduled)
		require.Equal(t, 1, migration.Skipped)
		before, err := a.alpha.GetSubscription(t.Context(), alice.ID)
		require.NoError(t, err)
		require.Equal(t, alice.PriceID, before.PriceID)
		require.NotNil(t, before.ScheduledChange)
		require.Equal(t, migration.ID, *before.ScheduledChange.PriceMigrationID)
		fleet := startFleet(t, a.world)
		a.clock.Advance(alice.CurrentPeriodEndsAt.Sub(a.clock.Now()) - time.Microsecond)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		require.Len(t, p.effects(t), 2, "migration cannot collect early")
		a.clock.Advance(time.Microsecond)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		for _, expected := range []struct {
			sub   *billing.Subscription
			price billing.PriceID
		}{{alice, target.ID}, {bob, reserved.ID}} {
			require.Eventually(t, func() bool {
				current, err := a.alpha.GetSubscription(t.Context(), expected.sub.ID)
				return err == nil && *current.PriceID == expected.price && current.CurrentPeriodStartsAt.Equal(*expected.sub.CurrentPeriodEndsAt)
			}, 20*time.Second, 20*time.Millisecond)
		}
		result, err := a.alpha.GetPriceMigration(t.Context(), migration.ID)
		require.NoError(t, err)
		require.Equal(t, 1, result.Applied)
		require.Zero(t, result.Scheduled)
		require.Equal(t, 1, result.Skipped)
		var amounts []int64
		for _, effect := range p.effects(t) {
			amounts = append(amounts, effect.Amount)
		}
		require.ElementsMatch(t, []int64{1000, 1000, 2000, 3000}, amounts)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		require.Len(t, p.effects(t), 4)
	})
	t.Run("OR-J19-S05/move-that-no-longer-applies-is-skipped-and-settles-its-migration", func(t *testing.T) {
		a, p, sub := nmiMembership(t, func(s *nmimock.Schedule) { s.Plan, s.Custom = "", true })
		target, err := a.alpha.CreatePrice(t.Context(), billing.CreatePriceParams{ProductID: sub.ProductID, Key: "withdrawn-weekly", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 20_000_000, BillingIntervalHours: ptr(168), AccessDurationHours: ptr(168)}})
		require.NoError(t, err)
		migration, err := a.alpha.CreatePriceMigration(t.Context(), billing.CreatePriceMigrationParams{FromPriceID: *sub.PriceID, ToPriceID: target.ID, AcknowledgeShortNotice: true})
		require.NoError(t, err)
		require.Equal(t, 1, migration.Scheduled)
		require.False(t, migrationSettled(t, a.world, migration.ID))
		_, err = a.alpha.UpdatePrice(t.Context(), target.ID, billing.UpdatePriceParams{Archived: catalog.Value(true)})
		require.NoError(t, err)
		fleet := manualFleet(t, a.world)
		require.Eventually(t, func() bool {
			wakeOperations(t, fleet)
			result, err := a.alpha.GetPriceMigration(t.Context(), migration.ID)
			return err == nil && result.Skipped == 1
		}, 20*time.Second, 50*time.Millisecond)
		result, err := a.alpha.GetPriceMigration(t.Context(), migration.ID)
		require.NoError(t, err)
		require.Zero(t, result.Scheduled)
		require.Zero(t, result.Blocked)
		require.Zero(t, result.Applied)
		require.True(t, migrationSettled(t, a.world, migration.ID), "a skipped move is terminal and settles its migration")
		require.Empty(t, p.core.ScheduleUpdates(*sub.RailSubscriptionID))
		current, err := a.alpha.GetSubscription(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, sub.PriceID, current.PriceID)
		require.Nil(t, current.ScheduledChange)
	})
	t.Run("OR-J19-S06/notice-follows-cost-per-unit-of-time", func(t *testing.T) {
		// 10.00 per 24 hours, no seats, inside the default notice window.
		a, p, sub := purchasedMembership(t)
		price := func(key string, amount int64, hours *int, seats *catalog.Quantity) billing.PriceID {
			access := ptr(24)
			if hours != nil {
				access = hours
			}
			created, err := a.alpha.CreatePrice(t.Context(), billing.CreatePriceParams{ProductID: sub.ProductID, Key: key, Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: amount, BillingIntervalHours: hours, AccessDurationHours: access, Quantity: seats}})
			require.NoError(t, err)
			return created.ID
		}
		halfDay := price("half-day", 9_000_000, ptr(12), nil)
		cheaperDay := price("cheaper-day", 9_000_000, ptr(24), nil)
		for _, c := range []struct {
			name   string
			to     billing.PriceID
			notice bool
		}{
			{"lower-amount-shorter-cadence", halfDay, true},
			{"seat-minimum", price("team-day", 5_000_000, ptr(24), &catalog.Quantity{Min: 3, Max: 10}), true},
			{"lower-amount", cheaperDay, false},
			{"equal-cost-per-hour", price("three-days", 30_000_000, ptr(72), nil), false},
			{"higher-amount-lower-cost-per-hour", price("week", 60_000_000, ptr(168), nil), false},
		} {
			preview, err := a.alpha.PreviewPriceMigration(t.Context(), billing.CreatePriceMigrationParams{FromPriceID: *sub.PriceID, ToPriceID: c.to})
			require.NoError(t, err, c.name)
			require.Len(t, preview.Outcomes, 1, c.name)
			if !c.notice {
				require.Equal(t, billing.MigrationScheduled, preview.Outcomes[0].Disposition, c.name)
				continue
			}
			require.Equal(t, billing.MigrationSkipped, preview.Outcomes[0].Disposition, c.name)
			require.Contains(t, *preview.Outcomes[0].Reason, "notice window", c.name)
		}

		oneTime := price("one-time", 1_000_000, nil, nil)
		for _, create := range []bool{false, true} {
			params := billing.CreatePriceMigrationParams{FromPriceID: *sub.PriceID, ToPriceID: oneTime, AcknowledgeShortNotice: true}
			var err error
			if create {
				_, err = a.alpha.CreatePriceMigration(t.Context(), params)
			} else {
				_, err = a.alpha.PreviewPriceMigration(t.Context(), params)
			}
			var refusal *billing.StatusError
			require.ErrorAs(t, err, &refusal)
			require.Equal(t, http.StatusBadRequest, refusal.Status)
			require.Equal(t, billing.CodeInvalidParam, refusal.Code)
		}

		refused, err := a.alpha.CreatePriceMigration(t.Context(), billing.CreatePriceMigrationParams{FromPriceID: *sub.PriceID, ToPriceID: halfDay, ArchiveSource: ptr(false)})
		require.NoError(t, err)
		require.Equal(t, 1, refused.Skipped)
		require.Zero(t, refused.Scheduled)
		current, err := a.alpha.GetSubscription(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Nil(t, current.ScheduledChange)

		moved, err := a.alpha.CreatePriceMigration(t.Context(), billing.CreatePriceMigrationParams{FromPriceID: *sub.PriceID, ToPriceID: cheaperDay})
		require.NoError(t, err)
		require.Equal(t, 1, moved.Scheduled)
		current, err = a.alpha.GetSubscription(t.Context(), sub.ID)
		require.NoError(t, err)
		require.NotNil(t, current.ScheduledChange)
		require.Equal(t, cheaperDay, current.ScheduledChange.PriceID)
		require.Len(t, p.effects(t), 1, "a migration charges nothing")
	})
	t.Run("OR-J19-S07/stripe-push-keeps-the-seats-and-replays-a-lost-schedule-create", func(t *testing.T) {
		s := stripeSeatMembership(t)
		s.stripe.AddPrice(stripemock.Price{ID: "price_gold_v2", Product: "prod_gold", Amount: 2500, Interval: "month"})
		target, err := s.alpha.CreateProviderPrice(t.Context(), billing.CreateProviderPriceParams{ProductID: s.gold.ProductID, Key: "stripe-gold-v2", PSP: "seats", PriceID: "price_gold_v2"})
		require.NoError(t, err)
		// Stripe attaches the first schedule, then its answer is lost.
		var lost atomic.Bool
		s.stripe.Intercept(func(r *http.Request) bool {
			return r.Method == http.MethodPost && r.URL.Path == "/v1/subscription_schedules" && !lost.Load()
		}, func(_ *http.Request, serve func() *http.Response) (*http.Response, error) {
			serve()
			lost.Store(true)
			return nil, errors.New("stripe attached the schedule; its answer was lost")
		})
		migration, err := s.alpha.CreatePriceMigration(t.Context(), billing.CreatePriceMigrationParams{FromPriceID: s.gold.ID, ToPriceID: target.ID, AcknowledgeShortNotice: true})
		require.NoError(t, err)
		require.Equal(t, 1, migration.Scheduled)
		remote := *s.sub.RailSubscriptionID
		fleet := manualFleet(t, s.world)
		require.Eventually(t, func() bool {
			wakeOperations(t, fleet)
			return lost.Load()
		}, 20*time.Second, 50*time.Millisecond)
		// The clock moves only once the push has recorded its retry, if any.
		require.Eventually(t, func() bool { return operationsIdle(t, fleet) }, 20*time.Second, 50*time.Millisecond)
		s.clock.Advance(time.Hour)
		var schedule string
		require.Eventually(t, func() bool {
			wakeOperations(t, fleet)
			schedule, _ = s.stripe.Subscription(remote)["schedule"].(string)
			return schedule != "" && len(s.stripe.Mutations("/v1/subscription_schedules/"+schedule)) > 0
		}, 20*time.Second, 50*time.Millisecond, "the retried push replays the attached schedule and writes its phases")
		creates := s.stripe.Submitted("/v1/subscription_schedules")
		require.Len(t, creates, 2, "the lost create and its replay")
		key, ok := strings.CutSuffix(creates[0].IdempotencyKey, ":schedule")
		require.True(t, ok, creates[0].IdempotencyKey)
		for _, create := range creates {
			require.Equal(t, key+":schedule", create.IdempotencyKey)
			require.Equal(t, url.Values{"from_subscription": {remote}}, create.Form)
		}
		writes := s.stripe.Submitted("/v1/subscription_schedules/" + schedule)
		require.Len(t, writes, 1)
		require.Equal(t, key+":phases", writes[0].IdempotencyKey)
		require.Equal(t, s.phasesForm("price_gold_v2", nil), writes[0].Form, "the new price bills the same three seats from the switch")
		require.Len(t, s.stripe.Mutations("/v1/subscription_schedules"), 2, "Stripe attached one schedule and wrote its phases once")
		result, err := s.alpha.GetPriceMigration(t.Context(), migration.ID)
		require.NoError(t, err)
		require.Zero(t, result.Blocked)
		require.Equal(t, 1, result.Scheduled, "the move waits for Stripe's switch")
	})
}

// manualFleet runs registered workers with no periodic pass.
func manualFleet(t *testing.T, w *world) *river.Client[pgx.Tx] {
	t.Helper()
	fleet := hostFleet(t, w)
	fleet.PeriodicJobs().Clear()
	require.NoError(t, w.engine.Start(t.Context(), openrails.WithRiverClient(fleet)))
	require.NoError(t, fleet.Start(t.Context()))
	return fleet
}

// wakeOperations makes provider operations River scheduled on business time
// available now; each still checks its own due time.
func wakeOperations(t *testing.T, fleet *river.Client[pgx.Tx]) {
	t.Helper()
	jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.provider_operation").States(rivertype.JobStateScheduled, rivertype.JobStateRetryable, rivertype.JobStateAvailable).First(200))
	require.NoError(t, err)
	for _, job := range jobs.Jobs {
		if !jobWaits(job) {
			continue
		}
		_, err = fleet.JobRetry(t.Context(), job.ID)
		require.NoError(t, err)
	}
}

// migrationSettled reports whether the migration's command finished.
func migrationSettled(t *testing.T, w *world, id billing.PriceMigrationID) bool {
	t.Helper()
	var state string
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT a.state FROM "+pgx.Identifier{w.schema, "destructive_actions"}.Sanitize()+" a JOIN "+
		pgx.Identifier{w.schema, "price_migrations"}.Sanitize()+" m ON m.merchant_id = a.merchant_id AND m.destructive_action_id = a.id WHERE m.id = $1", id.UUID()).Scan(&state))
	return state == "succeeded"
}
