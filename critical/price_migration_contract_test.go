//go:build integration

package critical_test

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/eventlog"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

func membershipAtPrice(t *testing.T, a *authorityWorld, p *providerLedger, price billing.PriceID, token, key string) *billing.Subscription {
	t.Helper()
	input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price}}, ExpectedTotal: ptr(decUSD(10_000_000)), Reusable: ptr(true), Payment: &billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", token, input, map[string]string{"Idempotency-Key": key})
	require.Equal(t, http.StatusCreated, status, string(raw))
	invoice := paidCheckoutInvoice(t, a, raw)
	require.Equal(t, billing.InvoicePaid, invoice.Status)
	require.Len(t, invoice.Lines, 1)
	require.NotNil(t, invoice.Lines[0].SubscriptionID)
	sub, err := a.alpha.Subscriptions().Get(t.Context(), *invoice.Lines[0].SubscriptionID)
	require.NoError(t, err)
	return sub
}

func migrationPrice(t *testing.T, a *authorityWorld, sub *billing.Subscription, key string, amount int64) *billing.Price {
	t.Helper()
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: sub.ProductID, Key: key, Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(amount), BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24)}})
	require.NoError(t, err)
	return price
}

// effectAmounts are the provider's charges, in cents.
func effectAmounts(t *testing.T, p *providerLedger) []int64 {
	t.Helper()
	var amounts []int64
	for _, effect := range p.effects(t) {
		amounts = append(amounts, effect.Amount)
	}
	return amounts
}

// renewTo advances to at and runs the billing pass until each subscription
// renewed onto its price.
func renewTo(t *testing.T, a *authorityWorld, fleet *river.Client[pgx.Tx], at time.Time, want map[billing.SubscriptionID]billing.PriceID) {
	t.Helper()
	a.clock.advanceTo(at)
	runRegistered(t, fleet, "openrails.billing_pass", 2)
	for id, price := range want {
		eventually(t, func() bool {
			current, err := a.alpha.Subscriptions().Get(t.Context(), id)
			return err == nil && *current.PriceID == price && current.CurrentPeriodStartsAt.Equal(at)
		}, 20*time.Second, 20*time.Millisecond, "%s renews on %s at %s", id, price, at)
	}
}

func TestPriceMigrationContracts(t *testing.T) {
	t.Run("OR-J19-S29/a-renewal-keeps-its-price-until-its-notice-is-recorded", func(t *testing.T) {
		a, p, sub := purchasedMembershipWith(t, 24, func(w *world) {
			m := cfgMerchant(w.cfg, "alpha")
			m.RepriceNoticeWindowDays = ptr(1)
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		target := migrationPrice(t, a, sub, "delayed-thirty", amount("30 USD"))
		migration, err := a.alpha.Catalog().Migrate(t.Context(), billing.CreatePriceMigrationParams{FromPriceID: *sub.PriceID, ToPriceID: target.ID})
		require.NoError(t, err)
		first := *sub.CurrentPeriodEndsAt
		require.NotNil(t, migration.NoticeEndsAt)
		require.False(t, migration.NoticeEndsAt.After(first))

		fleet := hostFleet(t, a.world)
		jobs := noticeJobs(t, fleet, migration.ID)
		require.Len(t, jobs, 1)
		_, err = a.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{a.schema + "_river", "river_job"}.Sanitize()+
			" SET state = 'scheduled', scheduled_at = now() + interval '30 days' WHERE id = $1", jobs[0].ID)
		require.NoError(t, err)
		require.Empty(t, notices(t, a, sub))
		fleet.PeriodicJobs().Clear()
		require.NoError(t, a.engine.Start(t.Context()))
		require.NoError(t, fleet.Start(t.Context()))
		renewTo(t, a, fleet, first, map[billing.SubscriptionID]billing.PriceID{sub.ID: *sub.PriceID})
		require.Equal(t, []int64{1000, 1000}, effectAmounts(t, p))

		_, err = fleet.JobRetry(t.Context(), jobs[0].ID)
		require.NoError(t, err)
		noticesTold(t, fleet)
		told := notices(t, a, sub)
		require.Len(t, told, 1)
		require.Equal(t, migration.ID, told[0].PriceMigrationID)
		renewTo(t, a, fleet, first.Add(24*time.Hour), map[billing.SubscriptionID]billing.PriceID{sub.ID: target.ID})
		require.Equal(t, []int64{1000, 1000, 3000}, effectAmounts(t, p))
	})

	t.Run("OR-J19-S30/stripe-migration-counts-use-the-subscriptions-account", func(t *testing.T) {
		a, accounts, sub := stripeMembership(t, func(w *world) {
			m := cfgMerchant(w.cfg, "alpha")
			m.PSPs["new"] = stripePSP("acct_new", "sk_test_new", false)
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		ctx := t.Context()
		targetFor := func(psp string) billing.PriceID {
			key := "target-" + psp
			mock := accounts.accounts["sk_test_"+psp].core
			mock.AddProduct("prod_"+psp, key)
			mock.AddPrice(stripemock.Price{ID: "price_" + psp + "_target", Product: "prod_" + psp, Amount: 2000, Interval: "month"})
			price, err := invoke[*billing.Price](ctx, a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: sub.ProductID, Key: key, PSP: psp, PriceID: "price_" + psp + "_target"})
			require.NoError(t, err)
			return price.ID
		}
		params := billing.CreatePriceMigrationParams{FromPriceID: *sub.PriceID, ToPriceID: targetFor("new"), EffectiveAt: sub.CurrentPeriodEndsAt.Add(time.Hour), AcknowledgeShortNotice: true, ArchiveSource: ptr(false)}
		preview, err := a.alpha.Catalog().PreviewMigration(ctx, params)
		require.NoError(t, err)
		require.Equal(t, 1, preview.Matched)
		require.Equal(t, 1, preview.Blocked)
		require.Zero(t, preview.Scheduled)
		require.Equal(t, 1, preview.ByRail["stripe"].RequiresAction)
		migration, err := a.alpha.Catalog().Migrate(ctx, params)
		require.NoError(t, err)
		read, err := invoke[*billing.PriceMigration](ctx, a.alpha, "GetPriceMigration", migration.ID)
		require.NoError(t, err)
		listed := collect(t, a.alpha.Catalog().ListMigrations(ctx, billing.PriceMigrationListParams{IDs: []billing.PriceMigrationID{migration.ID}}))
		require.Len(t, listed, 1)
		for _, result := range []billing.PriceMigration{*migration, *read, listed[0]} {
			require.Equal(t, 1, result.Matched)
			require.Equal(t, 1, result.Blocked)
			require.Zero(t, result.Scheduled)
		}
		current, err := a.alpha.Subscriptions().Get(ctx, sub.ID)
		require.NoError(t, err)
		require.Nil(t, current.ScheduledChange)
		params.ToPriceID = targetFor("old")
		preview, err = a.alpha.Catalog().PreviewMigration(ctx, params)
		require.NoError(t, err)
		require.Equal(t, 1, preview.Scheduled)
		require.Equal(t, 1, preview.ByRail["stripe"].Auto)
	})

	t.Run("OR-J19-S31/an-archived-destination-product-stops-a-pending-move", func(t *testing.T) {
		a, p, sub := purchasedMembership(t)
		target := upgradePrice(t, a, sub)
		params := billing.CreatePriceMigrationParams{FromPriceID: *sub.PriceID, ToPriceID: target.ID, AcknowledgeShortNotice: true}
		migration, err := a.alpha.Catalog().Migrate(t.Context(), params)
		require.NoError(t, err)
		require.Equal(t, 1, migration.Scheduled)
		fleet := manualFleet(t, a.world)
		noticesTold(t, fleet)
		require.Len(t, notices(t, a, sub), 1)
		filter := billing.SubscriptionListParams{ScheduledChangeBefore: *sub.CurrentPeriodEndsAt}
		pending, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), a.alpha, "ListSubscriptions", filter)
		require.NoError(t, err)
		require.Len(t, pending.Items, 1)

		_, err = invoke[*billing.Product](t.Context(), a.alpha, "UpdateProduct", target.ProductID, billing.UpdateProductParams{Archived: catalog.Value(true)})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "GetPrice", target.ID)
		require.NoError(t, err)
		require.False(t, price.Archived)
		result, err := invoke[*billing.PriceMigration](t.Context(), a.alpha, "GetPriceMigration", migration.ID)
		require.NoError(t, err)
		require.Equal(t, 1, result.Blocked)
		require.Zero(t, result.Scheduled)
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Nil(t, current.ScheduledChange)
		pending, err = invoke[*billing.ListPage[billing.Subscription]](t.Context(), a.alpha, "ListSubscriptions", filter)
		require.NoError(t, err)
		require.Empty(t, pending.Items)
		renewTo(t, a, fleet, *sub.CurrentPeriodEndsAt, map[billing.SubscriptionID]billing.PriceID{sub.ID: *sub.PriceID})
		require.Equal(t, []int64{1000, 1000}, effectAmounts(t, p))

		_, err = a.alphaRemote.Catalog().PreviewMigration(t.Context(), params)
		requireCode(t, err, billing.CodePriceChangeTargetArchived)
		_, err = a.alphaRemote.Catalog().Migrate(t.Context(), params)
		requireCode(t, err, billing.CodePriceChangeTargetArchived)
	})

	t.Run("OR-J19-S32/a-provider-push-waits-for-the-subscribers-notice", func(t *testing.T) {
		a, p, sub := nmiMembership(t, func(s *nmimock.Schedule) { s.Plan, s.Custom = "", true })
		target, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: sub.ProductID, Key: "notified-weekly", Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(20_000_000), BillingIntervalHours: ptr(168), AccessDurationHours: ptr(168)}})
		require.NoError(t, err)
		migration, err := a.alpha.Catalog().Migrate(t.Context(), billing.CreatePriceMigrationParams{FromPriceID: *sub.PriceID, ToPriceID: target.ID, AcknowledgeShortNotice: true})
		require.NoError(t, err)
		require.Equal(t, 1, migration.Scheduled)
		require.Empty(t, notices(t, a, sub))
		var staged bool
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT EXISTS (SELECT 1 FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+
			" WHERE merchant_id = $1 AND subscription_id = $2 AND intent_type = 'price_migration_push')", a.alpha.MerchantID().UUID(), sub.ID.UUID()).Scan(&staged))
		require.False(t, staged)
		require.Equal(t, "10.00", p.core.Schedule(*sub.RailSubscriptionID).Amount)

		fleet := manualFleet(t, a.world)
		noticesTold(t, fleet)
		told := notices(t, a, sub)
		require.Len(t, told, 1)
		require.Equal(t, migration.ID, told[0].PriceMigrationID)
		eventually(t, func() bool {
			wakeOperations(t, fleet)
			result, err := invoke[*billing.PriceMigration](t.Context(), a.alpha, "GetPriceMigration", migration.ID)
			return err == nil && result.Applied == 1
		}, 20*time.Second, 50*time.Millisecond)
		require.Equal(t, "20.00", p.core.Schedule(*sub.RailSubscriptionID).Amount)
		require.Len(t, p.core.ScheduleUpdates(*sub.RailSubscriptionID), 1)
	})

	t.Run("OR-J19-S33/a-resumed-subscriber-missed-by-the-notice-scan-can-still-move", func(t *testing.T) {
		a, p, sub := purchasedMembership(t)
		customerCancel(t, a, sub.ID)
		target := migrationPrice(t, a, sub, "resumed-thirty", amount("30 USD"))
		migration, err := a.alpha.Catalog().Migrate(t.Context(), billing.CreatePriceMigrationParams{
			FromPriceID: *sub.PriceID, ToPriceID: target.ID, AcknowledgeShortNotice: true, ArchiveSource: ptr(false),
		})
		require.NoError(t, err)
		require.Zero(t, migration.Matched)
		fleet := manualFleet(t, a.world)
		noticesTold(t, fleet)
		require.Empty(t, notices(t, a, sub))

		_, err = invoke[*billing.Subscription](t.Context(), a.alpha, "ResumeSubscription", sub.ID)
		require.NoError(t, err)
		first := *sub.CurrentPeriodEndsAt
		renewTo(t, a, fleet, first, map[billing.SubscriptionID]billing.PriceID{sub.ID: *sub.PriceID})
		noticesTold(t, fleet)
		told := notices(t, a, sub)
		require.Len(t, told, 1)
		require.Equal(t, migration.ID, told[0].PriceMigrationID)
		renewTo(t, a, fleet, first.Add(24*time.Hour), map[billing.SubscriptionID]billing.PriceID{sub.ID: target.ID})
		require.Equal(t, []int64{1000, 1000, 3000}, effectAmounts(t, p))
	})

	t.Run("OR-J19-S34/a-pending-move-survives-pruning-its-notice-fact", func(t *testing.T) {
		a, p, sub := purchasedMembership(t, 100*24)
		due := *sub.CurrentPeriodEndsAt
		target := migrationPrice(t, a, sub, "after-notice-retention", amount("30 USD"))
		migration, err := a.alpha.Catalog().Migrate(t.Context(), billing.CreatePriceMigrationParams{
			FromPriceID: *sub.PriceID, ToPriceID: target.ID, EffectiveAt: due, AcknowledgeShortNotice: true,
		})
		require.NoError(t, err)
		fleet := manualFleet(t, a.world)
		noticesTold(t, fleet)
		told := notices(t, a, sub)
		require.Len(t, told, 1)
		require.Equal(t, migration.ID, told[0].PriceMigrationID)

		a.clock.advanceTo(sub.CurrentPeriodStartsAt.Add(91 * 24 * time.Hour))
		database := internalengine.Graph(a.engine).Runtime.DB
		pruned, err := eventlog.Prune(t.Context(), database, a.clock.Now(), 1000)
		require.NoError(t, err)
		require.Positive(t, pruned)
		require.Empty(t, notices(t, a, sub))

		renewTo(t, a, fleet, due, map[billing.SubscriptionID]billing.PriceID{sub.ID: target.ID})
		require.Equal(t, []int64{1000, 3000}, effectAmounts(t, p))
		require.Empty(t, notices(t, a, sub))
	})

	t.Run("OR-J19-S01/an-engine-renewal-moves-on-or-after-the-date", func(t *testing.T) {
		a, p, alice := purchasedMembership(t)
		bob := membershipAtPrice(t, a, p, *alice.PriceID, a.bobToken, "bob-membership")
		target := migrationPrice(t, a, alice, "migration-thirty", amount("30 USD"))
		reserved := upgradePrice(t, a, alice)
		_, err := invoke[*billing.SubscriptionChange](t.Context(), a.alpha, "ChangeSubscription", "bob-reserved-change", bob.ID, billing.ChangeSubscriptionParams{PriceID: &reserved.ID, Reason: "Already accepted customer change"})
		require.NoError(t, err)
		first, second := *alice.CurrentPeriodEndsAt, alice.CurrentPeriodEndsAt.Add(24*time.Hour)
		// After the first renewal's boundary: it bills the old price.
		params := billing.CreatePriceMigrationParams{FromPriceID: *alice.PriceID, ToPriceID: target.ID, EffectiveAt: first.Add(time.Hour), AcknowledgeShortNotice: true}
		preview, err := a.alpha.Catalog().PreviewMigration(t.Context(), params)
		require.NoError(t, err)
		require.Equal(t, 2, preview.Matched)
		require.Equal(t, 2, preview.Scheduled, "bob's own change only defers his move")
		migration, err := a.alpha.Catalog().Migrate(t.Context(), params)
		require.NoError(t, err)
		require.Equal(t, 2, migration.Scheduled)
		require.Nil(t, migration.NoticeEndsAt)
		before, err := a.alpha.Subscriptions().Get(t.Context(), alice.ID)
		require.NoError(t, err)
		require.Equal(t, alice.PriceID, before.PriceID)
		require.NotNil(t, before.ScheduledChange)
		require.Equal(t, billing.ScheduledChangeMigration, before.ScheduledChange.Source)
		require.Equal(t, migration.ID, *before.ScheduledChange.PriceMigrationID)
		require.Equal(t, target.ID, before.ScheduledChange.PriceID)
		require.True(t, before.ScheduledChange.EffectiveAt.Equal(first.Add(time.Hour)))
		bobs, err := a.alpha.Subscriptions().Get(t.Context(), bob.ID)
		require.NoError(t, err)
		require.Equal(t, billing.ScheduledChangeChange, bobs.ScheduledChange.Source, "his own change comes first")
		fleet := startFleet(t, a.world)
		noticesTold(t, fleet)
		a.clock.advanceTo(first.Add(-time.Microsecond))
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		require.Len(t, p.effects(t), 2, "a migration never collects early")
		renewTo(t, a, fleet, first, map[billing.SubscriptionID]billing.PriceID{alice.ID: *alice.PriceID, bob.ID: reserved.ID})
		renewTo(t, a, fleet, second, map[billing.SubscriptionID]billing.PriceID{alice.ID: target.ID, bob.ID: reserved.ID})
		result, err := invoke[*billing.PriceMigration](t.Context(), a.alpha, "GetPriceMigration", migration.ID)
		require.NoError(t, err)
		require.Equal(t, 1, result.Applied)
		require.Zero(t, result.Scheduled)
		require.Equal(t, 1, result.Matched, "bob left for his own price")
		require.ElementsMatch(t, []int64{1000, 1000, 1000, 2000, 3000, 2000}, effectAmounts(t, p))
	})
	t.Run("OR-J19-S02/failed-provider-push-is-retried-by-its-operation", func(t *testing.T) {
		a, p, sub := nmiMembership(t, func(s *nmimock.Schedule) { s.Plan, s.Custom = "", true })
		target, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: sub.ProductID, Key: "replacement-weekly", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(20_000_000), BillingIntervalHours: ptr(168), AccessDurationHours: ptr(168)}})
		require.NoError(t, err)
		p.core.FailScheduleUpdates(1)
		migration, err := a.alpha.Catalog().Migrate(t.Context(), billing.CreatePriceMigrationParams{FromPriceID: *sub.PriceID, ToPriceID: target.ID, AcknowledgeShortNotice: true})
		require.NoError(t, err)
		require.Equal(t, 1, migration.Scheduled)
		require.Zero(t, migration.Blocked)
		fleet := manualFleet(t, a.world)
		eventually(t, func() bool {
			wakeOperations(t, fleet)
			return len(p.core.ScheduleUpdates(*sub.RailSubscriptionID)) > 0
		}, 20*time.Second, 50*time.Millisecond)
		// The clock moves only once the failed push has recorded its retry.
		eventually(t, func() bool { return operationsIdle(t, fleet) }, 20*time.Second, 50*time.Millisecond)
		a.clock.Advance(time.Hour)
		eventually(t, func() bool {
			wakeOperations(t, fleet)
			result, err := invoke[*billing.PriceMigration](t.Context(), a.alpha, "GetPriceMigration", migration.ID)
			return err == nil && result.Applied == 1
		}, 20*time.Second, 50*time.Millisecond)
		result, err := invoke[*billing.PriceMigration](t.Context(), a.alpha, "GetPriceMigration", migration.ID)
		require.NoError(t, err)
		require.Zero(t, result.Blocked)
		require.Zero(t, result.Scheduled)
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, target.ID, *current.PriceID)
		same(t, sub.CurrentPeriodEndsAt, current.CurrentPeriodEndsAt)
		require.Nil(t, current.ScheduledChange)
		require.Equal(t, "20.00", p.core.Schedule(*sub.RailSubscriptionID).Amount)
		require.Len(t, p.core.ScheduleUpdates(*sub.RailSubscriptionID), 2, "one failed push and one retry")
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
				target, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: sub.ProductID, Key: "unpushable-weekly", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(20_000_000), BillingIntervalHours: ptr(168), AccessDurationHours: ptr(168)}})
				require.NoError(t, err)
				migration, err := a.alpha.Catalog().Migrate(t.Context(), billing.CreatePriceMigrationParams{FromPriceID: *sub.PriceID, ToPriceID: target.ID, AcknowledgeShortNotice: true})
				require.NoError(t, err)
				require.Equal(t, 1, migration.Scheduled)
				fleet := manualFleet(t, a.world)
				eventually(t, func() bool {
					wakeOperations(t, fleet)
					result, err := invoke[*billing.PriceMigration](t.Context(), a.alpha, "GetPriceMigration", migration.ID)
					return err == nil && result.Blocked == 1
				}, 20*time.Second, 50*time.Millisecond, "a push NMI can never take blocks its move")
				blocked := incidentsOf(t, a.alpha, incidents.ConfigInvalid, subscriptions.MigrationBlocked, "")
				require.Len(t, blocked, 1)
				incident := blocked[0]
				require.Equal(t, migration.ID.String()+"/"+c.reason, incident.ItemKey)
				require.Equal(t, c.reason, incident.Evidence["reason"])
				require.Equal(t, sub.ID.String(), incident.Evidence["subscription_id"])
				require.NotNil(t, incident.Action)
				// Nothing retries it: time passes and the schedule is never written.
				eventually(t, func() bool { return operationsIdle(t, fleet) }, 20*time.Second, 50*time.Millisecond)
				for range 3 {
					a.clock.Advance(6 * time.Hour)
					wakeOperations(t, fleet)
					eventually(t, func() bool { return operationsIdle(t, fleet) }, 20*time.Second, 50*time.Millisecond)
				}
				require.Empty(t, p.core.ScheduleUpdates(*sub.RailSubscriptionID))
				require.Equal(t, "10.00", p.core.Schedule(*sub.RailSubscriptionID).Amount)
				current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
				require.NoError(t, err)
				require.Equal(t, sub.PriceID, current.PriceID)
				require.Nil(t, current.ScheduledChange, "a blocked move is no pending change")
				result, err := invoke[*billing.PriceMigration](t.Context(), a.alpha, "GetPriceMigration", migration.ID)
				require.NoError(t, err)
				require.Equal(t, 1, result.Blocked)
				require.Zero(t, result.Scheduled)
			})
		}
	})
	t.Run("OR-J19-S03", func(t *testing.T) {
		for _, profile := range []string{"before-renewal", "after-renewal"} {
			t.Run(profile, func(t *testing.T) {
				a, p, alice := purchasedMembership(t)
				bob := membershipAtPrice(t, a, p, *alice.PriceID, a.bobToken, "cancelable-bob")
				target := migrationPrice(t, a, alice, "cancelable-migration", amount("30 USD"))
				migration, err := a.alpha.Catalog().Migrate(t.Context(), billing.CreatePriceMigrationParams{FromPriceID: *alice.PriceID, ToPriceID: target.ID, AcknowledgeShortNotice: true})
				require.NoError(t, err)
				require.Equal(t, 2, migration.Scheduled)
				fleet := startFleet(t, a.world)
				first, second := *alice.CurrentPeriodEndsAt, alice.CurrentPeriodEndsAt.Add(24*time.Hour)
				price := *alice.PriceID
				if profile == "after-renewal" {
					noticesTold(t, fleet)
					renewTo(t, a, fleet, first, map[billing.SubscriptionID]billing.PriceID{alice.ID: target.ID, bob.ID: target.ID})
					price = target.ID
				}
				canceled, err := invoke[*billing.PriceMigrationCancel](t.Context(), a.alpha, "CancelPriceMigration", migration.ID)
				require.NoError(t, err)
				require.NotNil(t, canceled.PriceMigration.CanceledAt)
				require.Empty(t, canceled.RailReleaseRequired)
				if profile == "before-renewal" {
					require.Equal(t, 2, canceled.Canceled, "both moves stop")
					require.Zero(t, canceled.PriceMigration.Applied)
					for _, sub := range []*billing.Subscription{alice, bob} {
						current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
						require.NoError(t, err)
						require.Nil(t, current.ScheduledChange)
					}
					renewTo(t, a, fleet, first, map[billing.SubscriptionID]billing.PriceID{alice.ID: price, bob.ID: price})
					require.ElementsMatch(t, []int64{1000, 1000, 1000, 1000}, effectAmounts(t, p), "everyone renews at the old price")
				} else {
					require.Zero(t, canceled.Canceled, "both moves were made")
					require.Equal(t, 2, canceled.PriceMigration.Applied)
				}
				renewTo(t, a, fleet, second, map[billing.SubscriptionID]billing.PriceID{alice.ID: price, bob.ID: price})
				repeated, err := invoke[*billing.PriceMigrationCancel](t.Context(), a.alpha, "CancelPriceMigration", migration.ID)
				require.NoError(t, err)
				require.Zero(t, repeated.Canceled, "a second cancel stops nothing")
				same(t, canceled.PriceMigration.CanceledAt, repeated.PriceMigration.CanceledAt)
			})
		}
	})
	t.Run("OR-J19-S04/active-renewal-keeps-its-admitted-price", func(t *testing.T) {
		a, p, sub := purchasedMembership(t)
		target := migrationPrice(t, a, sub, "after-accepted-renewal", amount("30 USD"))
		due := *sub.CurrentPeriodEndsAt
		gate := &wireGate{arrived: make(chan struct{}), release: make(chan struct{})}
		p.mu.Lock()
		p.responseGate = gate
		p.mu.Unlock()
		defer gate.unblock()
		a.clock.advanceTo(due)
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		select {
		case <-gate.arrived:
		case <-time.After(15 * time.Second):
			t.Fatal("renewal did not reach provider acceptance")
		}
		migration, err := a.alpha.Catalog().Migrate(t.Context(), billing.CreatePriceMigrationParams{FromPriceID: *sub.PriceID, ToPriceID: target.ID, AcknowledgeShortNotice: true})
		require.NoError(t, err)
		require.Equal(t, 1, migration.Scheduled)
		gate.unblock()
		renewalSettled(t, a, p, sub, due)
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, sub.PriceID, current.PriceID, "the accepted renewal bills what it admitted")
		require.NotNil(t, current.ScheduledChange, "the move waits for the next renewal")
		noticesTold(t, fleet)
		renewTo(t, a, fleet, due.Add(24*time.Hour), map[billing.SubscriptionID]billing.PriceID{sub.ID: target.ID})
		result, err := invoke[*billing.PriceMigration](t.Context(), a.alpha, "GetPriceMigration", migration.ID)
		require.NoError(t, err)
		require.Equal(t, 1, result.Applied)
		require.Equal(t, []int64{1000, 1000, 3000}, effectAmounts(t, p))
	})
	t.Run("OR-J19-S05/a-target-archived-since-moves-no-one", func(t *testing.T) {
		a, p, sub := nmiMembership(t, func(s *nmimock.Schedule) { s.Plan, s.Custom = "", true })
		target, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: sub.ProductID, Key: "withdrawn-weekly", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(20_000_000), BillingIntervalHours: ptr(168), AccessDurationHours: ptr(168)}})
		require.NoError(t, err)
		migration, err := a.alpha.Catalog().Migrate(t.Context(), billing.CreatePriceMigrationParams{FromPriceID: *sub.PriceID, ToPriceID: target.ID, AcknowledgeShortNotice: true})
		require.NoError(t, err)
		require.Equal(t, 1, migration.Scheduled)
		_, err = invoke[*billing.Price](t.Context(), a.alpha, "UpdatePrice", target.ID, billing.UpdatePriceParams{Archived: catalog.Value(true)})
		require.NoError(t, err)
		result, err := invoke[*billing.PriceMigration](t.Context(), a.alpha, "GetPriceMigration", migration.ID)
		require.NoError(t, err)
		require.Equal(t, 1, result.Blocked, "an archived target takes no one")
		require.Zero(t, result.Scheduled)
		fleet := manualFleet(t, a.world)
		noticesTold(t, fleet)
		eventually(t, func() bool {
			wakeOperations(t, fleet)
			return operationsIdle(t, fleet)
		}, 20*time.Second, 50*time.Millisecond)
		require.Empty(t, p.core.ScheduleUpdates(*sub.RailSubscriptionID))
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, sub.PriceID, current.PriceID)
		require.Nil(t, current.ScheduledChange)
	})
	t.Run("OR-J19-S06", func(t *testing.T) {
		// 10.00 per 24 hours; a 30.00 day raises it, inside a one-day notice
		// window that ends just after the first renewal.
		for _, c := range []struct {
			name         string
			acknowledged bool
		}{{"unacknowledged-moves-a-renewal-later", false}, {"acknowledged-moves-at-the-next-renewal", true}} {
			t.Run(c.name, func(t *testing.T) {
				a, p, sub := purchasedMembershipWith(t, 24, func(w *world) {
					m := cfgMerchant(w.cfg, "alpha")
					m.RepriceNoticeWindowDays = ptr(1)
					setCfgMerchant(&w.cfg, "alpha", m)
				})
				target := migrationPrice(t, a, sub, "thirty-day", amount("30 USD"))
				// An hour into the period: the window ends an hour past its renewal.
				a.clock.Advance(time.Hour)
				migration, err := a.alpha.Catalog().Migrate(t.Context(), billing.CreatePriceMigrationParams{FromPriceID: *sub.PriceID, ToPriceID: target.ID, AcknowledgeShortNotice: c.acknowledged})
				require.NoError(t, err)
				require.Equal(t, 1, migration.Scheduled, "a short notice defers, never skips")
				require.Equal(t, c.acknowledged, migration.AcknowledgedShortNotice)
				first, second := *sub.CurrentPeriodEndsAt, sub.CurrentPeriodEndsAt.Add(24*time.Hour)
				moves := first
				if !c.acknowledged {
					require.NotNil(t, migration.NoticeEndsAt)
					require.True(t, migration.NoticeEndsAt.After(first) && migration.NoticeEndsAt.Before(second), "%s", migration.NoticeEndsAt)
					moves = second
				} else {
					require.Nil(t, migration.NoticeEndsAt)
				}
				current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
				require.NoError(t, err)
				require.NotNil(t, current.ScheduledChange)
				fleet := startFleet(t, a.world)
				noticesTold(t, fleet)
				price := target.ID
				if !c.acknowledged {
					price = *sub.PriceID
				}
				renewTo(t, a, fleet, first, map[billing.SubscriptionID]billing.PriceID{sub.ID: price})
				renewTo(t, a, fleet, second, map[billing.SubscriptionID]billing.PriceID{sub.ID: target.ID})
				amounts := []int64{1000, 3000, 3000}
				if moves == second {
					amounts = []int64{1000, 1000, 3000}
				}
				require.Equal(t, amounts, effectAmounts(t, p))
			})
		}
		t.Run("a-lower-price-needs-no-notice-and-a-one-time-target-is-refused", func(t *testing.T) {
			a, _, sub := purchasedMembership(t)
			price := func(key string, amount int64, hours *int, seats *catalog.Quantity) billing.PriceID {
				access := ptr(24)
				if hours != nil {
					access = hours
				}
				created, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: sub.ProductID, Key: key, Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(amount), BillingIntervalHours: hours, AccessDurationHours: access, Quantity: seats}})
				require.NoError(t, err)
				return created.ID
			}
			for _, c := range []struct {
				name   string
				to     billing.PriceID
				notice bool
			}{
				{"lower-amount-shorter-cadence", price("half-day", 9_000_000, ptr(12), nil), true},
				{"seat-minimum", price("team-day", 5_000_000, ptr(24), &catalog.Quantity{Min: 3, Max: 10}), true},
				{"lower-amount", price("cheaper-day", 9_000_000, ptr(24), nil), false},
				{"equal-cost-per-hour", price("three-days", 30_000_000, ptr(72), nil), false},
				{"higher-amount-lower-cost-per-hour", price("week", 60_000_000, ptr(168), nil), false},
			} {
				preview, err := a.alpha.Catalog().PreviewMigration(t.Context(), billing.CreatePriceMigrationParams{FromPriceID: *sub.PriceID, ToPriceID: c.to})
				require.NoError(t, err, c.name)
				require.Equal(t, 1, preview.Scheduled, c.name)
				require.Equal(t, c.notice, preview.NoticeEndsAt != nil, c.name)
			}
			oneTime := price("one-time", 1_000_000, nil, nil)
			for _, create := range []bool{false, true} {
				params := billing.CreatePriceMigrationParams{FromPriceID: *sub.PriceID, ToPriceID: oneTime, AcknowledgeShortNotice: true}
				var err error
				if create {
					_, err = a.alpha.Catalog().Migrate(t.Context(), params)
				} else {
					_, err = a.alpha.Catalog().PreviewMigration(t.Context(), params)
				}
				var refusal *billing.StatusError
				require.ErrorAs(t, err, &refusal)
				require.Equal(t, http.StatusBadRequest, refusal.Status)
				require.Equal(t, billing.CodeInvalidParam, refusal.Code)
			}
		})
	})
	t.Run("OR-J19-S07/stripe-push-keeps-the-seats-and-replays-a-lost-schedule-create", func(t *testing.T) {
		s := stripeSeatMembership(t)
		s.stripe.AddPrice(stripemock.Price{ID: "price_gold_v2", Product: "prod_gold", Amount: 2500, Interval: "month"})
		target, err := invoke[*billing.Price](t.Context(), s.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: s.gold.ProductID, Key: "stripe-gold-v2", PSP: "seats", PriceID: "price_gold_v2"})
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
		migration, err := s.alpha.Catalog().Migrate(t.Context(), billing.CreatePriceMigrationParams{FromPriceID: s.gold.ID, ToPriceID: target.ID, AcknowledgeShortNotice: true})
		require.NoError(t, err)
		require.Equal(t, 1, migration.Scheduled)
		remote := *s.sub.RailSubscriptionID
		fleet := manualFleet(t, s.world)
		eventually(t, func() bool {
			wakeOperations(t, fleet)
			return lost.Load()
		}, 20*time.Second, 50*time.Millisecond)
		// The clock moves only once the push has recorded its retry, if any.
		eventually(t, func() bool { return operationsIdle(t, fleet) }, 20*time.Second, 50*time.Millisecond)
		s.clock.Advance(time.Hour)
		var schedule string
		eventually(t, func() bool {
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
		require.Equal(t, key+":tagged-phases", writes[0].IdempotencyKey)
		// The schedule carries its move's key, the writes' key, so a cancel
		// releases only it.
		require.Equal(t, migration.ID.UUID().String()+":"+s.sub.ID.UUID().String(), key)
		move := url.Values{"metadata[openrails_price_migration]": {key}}
		require.Equal(t, s.phasesForm("price_gold_v2", move), writes[0].Form, "the new price bills the same three seats from the switch")
		require.Len(t, s.stripe.Mutations("/v1/subscription_schedules"), 2, "Stripe attached one schedule and wrote its phases once")
		eventually(t, func() bool { return operationsIdle(t, fleet) }, 20*time.Second, 50*time.Millisecond)
		result, err := invoke[*billing.PriceMigration](t.Context(), s.alpha, "GetPriceMigration", migration.ID)
		require.NoError(t, err)
		require.Zero(t, result.Blocked)
		require.Zero(t, result.Scheduled)
		require.Equal(t, 1, result.Pushed, "the move waits for Stripe's switch")
	})
	t.Run("OR-J19-S28/a-stripe-push-to-a-quarterly-price-bills-a-quarter-after-the-switch", func(t *testing.T) {
		s := stripeSeatMembership(t)
		s.stripe.AddPrice(stripemock.Price{ID: "price_gold_quarterly", Product: "prod_gold", Amount: 5400, Interval: "month", Count: 3})
		target, err := invoke[*billing.Price](t.Context(), s.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: s.gold.ProductID, Key: "stripe-gold-quarterly", PSP: "seats", PriceID: "price_gold_quarterly"})
		require.NoError(t, err)
		migration, err := s.alpha.Catalog().Migrate(t.Context(), billing.CreatePriceMigrationParams{FromPriceID: s.gold.ID, ToPriceID: target.ID, AcknowledgeShortNotice: true})
		require.NoError(t, err)
		require.Equal(t, 1, migration.Scheduled)
		remote := *s.sub.RailSubscriptionID
		fleet := manualFleet(t, s.world)
		var schedule string
		eventually(t, func() bool {
			wakeOperations(t, fleet)
			schedule, _ = s.stripe.Subscription(remote)["schedule"].(string)
			return schedule != "" && len(s.stripe.Mutations("/v1/subscription_schedules/"+schedule)) > 0
		}, 20*time.Second, 50*time.Millisecond, "the push writes the schedule's phases")
		writes := s.stripe.Submitted("/v1/subscription_schedules/" + schedule)
		require.Len(t, writes, 1)
		require.Equal(t, s.phasesForm("price_gold_quarterly", url.Values{"phases[1][duration][interval_count]": {"3"},
			"metadata[openrails_price_migration]": {migration.ID.UUID().String() + ":" + s.sub.ID.UUID().String()}}), writes[0].Form,
			"after the switch the quarterly price bills one quarter, not a month")
	})
	t.Run("OR-J19-S24/an-nmi-amount-is-pushed-in-the-last-period-and-the-subscription-moves", func(t *testing.T) {
		a, p, sub := nmiMembership(t, func(s *nmimock.Schedule) { s.Plan, s.Custom = "", true })
		target, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: sub.ProductID, Key: "next-period-weekly", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(20_000_000), BillingIntervalHours: ptr(168), AccessDurationHours: ptr(168)}})
		require.NoError(t, err)
		due := *sub.CurrentPeriodEndsAt
		// The move is past the current period: NMI's next rebill keeps the old
		// amount, so nothing is pushed yet.
		migration, err := a.alpha.Catalog().Migrate(t.Context(), billing.CreatePriceMigrationParams{FromPriceID: *sub.PriceID, ToPriceID: target.ID, EffectiveAt: due.Add(time.Hour), AcknowledgeShortNotice: true})
		require.NoError(t, err)
		require.Equal(t, 1, migration.Scheduled)
		require.Empty(t, p.core.ScheduleUpdates(*sub.RailSubscriptionID))
		// NMI rebills at the old amount; the renewed period is the last before
		// the move.
		p.core.AddScheduleSale(*sub.RailSubscriptionID, due)
		p.core.EditSchedule(*sub.RailSubscriptionID, func(s *nmimock.Schedule) { s.NextBilling = due.Add(7 * 24 * time.Hour) })
		require.NoError(t, p.persist(t.Context()))
		a.clock.advanceTo(due.Add(25 * time.Hour))
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		nmiRenewalReadback(t, a, p, sub)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		eventually(t, func() bool {
			result, err := invoke[*billing.PriceMigration](t.Context(), a.alpha, "GetPriceMigration", migration.ID)
			return err == nil && result.Applied == 1
		}, 20*time.Second, 50*time.Millisecond, "the push lands in the last period and the subscription moves")
		require.Equal(t, "20.00", p.core.Schedule(*sub.RailSubscriptionID).Amount)
		require.Len(t, p.core.ScheduleUpdates(*sub.RailSubscriptionID), 1)
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, target.ID, *current.PriceID)
		require.True(t, current.CurrentPeriodEndsAt.Equal(due.Add(7*24*time.Hour)), "the rebill date never moves")
	})
}

// manualFleet runs registered workers with no periodic pass.
func manualFleet(t *testing.T, w *world) *river.Client[pgx.Tx] {
	t.Helper()
	fleet := quietFleet(t, w)
	return fleet
}

// wakeOperations makes provider operations River scheduled on business time
// available now; each still checks its own due time.
func wakeOperations(t *testing.T, fleet *river.Client[pgx.Tx]) {
	t.Helper()
	jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.provider_operation").States(rivertype.JobStateScheduled, rivertype.JobStateRetryable, rivertype.JobStateAvailable).First(200))
	require.NoError(t, err)
	for _, job := range jobs.Jobs {
		if !jobWaits(fleet, job) {
			continue
		}
		_, err = fleet.JobRetry(t.Context(), job.ID)
		require.NoError(t, err)
	}
}
