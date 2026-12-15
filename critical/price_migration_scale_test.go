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
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/destructive"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/eventlog"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

// recordMigrationNotices runs the notice stage without starting workers for
// the provider operations that the test itself is driving.
func recordMigrationNotices(t *testing.T, w *world, id billing.PriceMigrationID) {
	t.Helper()
	ctx := merchant.WithID(t.Context(), w.alpha.MerchantID())
	_, done, err := internalengine.Graph(w.engine).Runtime.PriceMigrationService.Notify(ctx, id, uuid.Nil, nil)
	require.NoError(t, err)
	require.True(t, done)
}

// noticesTold waits until every price migration notice job the fleet holds
// has finished.
func noticesTold(t *testing.T, fleet *river.Client[pgx.Tx]) {
	t.Helper()
	eventually(t, func() bool {
		jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.price_migration_notices").
			States(rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning, rivertype.JobStateRetryable, rivertype.JobStateScheduled))
		return err == nil && len(jobs.Jobs) == 0
	}, 30*time.Second, 50*time.Millisecond, "the migration's notice jobs finish")
}

// noticeJobs are the notice jobs of a migration in the fleet, in any state.
func noticeJobs(t *testing.T, fleet *river.Client[pgx.Tx], id billing.PriceMigrationID) []*rivertype.JobRow {
	t.Helper()
	jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.price_migration_notices").First(100))
	require.NoError(t, err)
	var out []*rivertype.JobRow
	for _, job := range jobs.Jobs {
		var args struct {
			PriceMigrationID string `json:"price_migration_id"`
		}
		require.NoError(t, json.Unmarshal(job.EncodedArgs, &args))
		if args.PriceMigrationID == id.UUID().String() {
			out = append(out, job)
		}
	}
	return out
}

// scheduledNotices are the customer's internal notification facts of one type.
func scheduledNotices(t *testing.T, client *openrails.Client, eventType string, customer billing.CustomerID) []billing.NotificationData {
	t.Helper()
	rawWorld, ok := worldsByMerchant.Load(client.MerchantID())
	require.True(t, ok, "merchant world registered")
	w := rawWorld.(*world)
	rows, err := w.pool.Query(t.Context(), "SELECT data FROM "+pgx.Identifier{w.schema, "eventlog_events"}.Sanitize()+
		" WHERE merchant_id = $1 AND source = 'notification' AND event_type = $2 AND subject_id = $3 AND erased_at IS NULL ORDER BY position",
		client.MerchantID().UUID(), eventType, customer.String())
	require.NoError(t, err)
	defer rows.Close()
	var out []billing.NotificationData
	for rows.Next() {
		var raw []byte
		require.NoError(t, rows.Scan(&raw))
		wire, err := eventlog.WireData(currency.Registry{}, raw)
		require.NoError(t, err)
		var data billing.NotificationData
		require.NoError(t, json.Unmarshal(wire, &data))
		out = append(out, data)
	}
	require.NoError(t, rows.Err())
	return out
}

// nmiScheduleMembers lands n members of c's weekly NMI price through a
// host's book, each a schedule paid at its start two days ago, and reads
// them from NMI with no fleet: active, billed by NMI. named keeps each on
// NMI's weekly plan; otherwise each bills a custom amount, which a
// migration can move.
func nmiScheduleMembers(t *testing.T, c *claimWorld, n int, named bool) []claimed {
	t.Helper()
	book := billing.DeclaredBilling{}
	var members []claimed
	for range n {
		m := c.schedule(t, c.now.Add(-2*claimDay), c.now.Add(5*claimDay))
		if !named {
			c.p.core.EditSchedule(m.schedule, func(s *nmimock.Schedule) { s.Plan, s.Custom = "", true })
		}
		c.p.core.AddScheduleSale(m.schedule, m.start)
		book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: m.customer})
		book.Subscriptions = append(book.Subscriptions, c.subscription(m, "member-"+m.schedule, nil))
		members = append(members, m)
	}
	res := c.post(t, book)
	require.Len(t, res.Imported, n, "%v", res.Reasons)
	readNMI(t, c)
	return members
}

// weeklyTarget is a 12.00 weekly price on source's product: NMI moves a
// schedule's amount within its cycle.
func weeklyTarget(t *testing.T, c *claimWorld, source billing.PriceID, key string) billing.PriceID {
	t.Helper()
	price, err := invoke[*billing.Price](t.Context(), c.a.alpha, "GetPrice", source)
	require.NoError(t, err)
	target, err := invoke[*billing.Price](t.Context(), c.a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: price.ProductID, Key: key, Currency: "USD", Kind: "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(12_000_000), BillingIntervalHours: ptr(168), AccessDurationHours: ptr(168)}})
	require.NoError(t, err)
	return target.ID
}

func TestPriceMigrationScale(t *testing.T) {
	t.Run("OR-J19-S09/a-file-merchants-migration-leaves-archiving-its-source-to-the-file", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		catalogFromFile(t, a.world)
		document := func(archived bool) *catalog.Application {
			doc, err := catalog.ParseApplicationJSON([]byte(`{"schema_version":1,"products":{"plans":{"display_name":"Plans","entitlements":["plans:member"],"prices":{` +
				`"basic":{"kind":"fixed","fixed":{"amount":"10 USD","billing_interval_hours":24,"access_duration_hours":24},"archived":` + fmt.Sprint(archived) + `},` +
				`"basic-v2":{"kind":"fixed","fixed":{"amount":"12 USD","billing_interval_hours":24,"access_duration_hours":24}}}}}}`))
			require.NoError(t, err)
			return doc
		}
		_, err := a.alpha.Catalog().Apply(t.Context(), document(false))
		require.NoError(t, err)
		prices := map[string]billing.PriceID{}
		for _, price := range collect(t, a.alpha.Catalog().ListPrices(t.Context(), billing.PriceListParams{ProductKey: "plans"})) {
			prices[price.Key] = price.ID
		}
		sub := membershipAtPrice(t, a, p, prices["basic"], a.aliceToken, "documented-membership")
		migration, err := a.alpha.Catalog().Migrate(t.Context(), billing.CreatePriceMigrationParams{FromPriceID: *sub.PriceID, ToPriceID: prices["basic-v2"], AcknowledgeShortNotice: true})
		require.NoError(t, err)
		require.Equal(t, 1, migration.Scheduled)
		require.Len(t, migration.Warnings, 1)
		require.Contains(t, migration.Warnings[0], "comes from a file", "the file archives its prices")
		source, err := invoke[*billing.Price](t.Context(), a.alpha, "GetPrice", prices["basic"])
		require.NoError(t, err)
		require.False(t, source.Archived)

		// The file archives the source; the migration stands.
		receipt, err := a.alpha.Catalog().Apply(t.Context(), document(true))
		require.NoError(t, err)
		require.Len(t, receipt.Changes, 1)
		source, err = invoke[*billing.Price](t.Context(), a.alpha, "GetPrice", prices["basic"])
		require.NoError(t, err)
		require.True(t, source.Archived)
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.NotNil(t, current.ScheduledChange)
		require.Equal(t, prices["basic-v2"], current.ScheduledChange.PriceID)
	})

	t.Run("OR-J19-S20/a-cohort-larger-than-the-breaker-quota-is-created-and-applies", func(t *testing.T) {
		const members = 25
		c := newClaimWorld(t)
		a := c.a
		source := c.price
		target := weeklyTarget(t, c, source, "nmi-weekly-v2")
		cohort := nmiScheduleMembers(t, c, members, false)
		// The merchant's one destructive action this hour is spent.
		a.setLimits(func(l *destructive.Limits) { l.Merchant.Hour = flat(1) })
		spent := weeklyTarget(t, c, source, "unrelated-weekly")
		_, err := invoke[*billing.Price](t.Context(), a.alpha, "UpdatePrice", spent, billing.UpdatePriceParams{Archived: catalog.Value(true)})
		require.NoError(t, err)
		// Staff's; the host's own would count the same.
		migration, err := a.alphaRemote.Catalog().Migrate(t.Context(), billing.CreatePriceMigrationParams{FromPriceID: source, ToPriceID: target, AcknowledgeShortNotice: true})
		require.NoError(t, err, "a migration admits nothing per subscriber")
		require.Equal(t, members, migration.Matched)
		require.Equal(t, members, migration.Scheduled)
		require.Len(t, migration.Warnings, 1, "its source's archive is a catalog edit, held by the spent quota")
		archived, err := invoke[*billing.Price](t.Context(), a.alpha, "GetPrice", source)
		require.NoError(t, err)
		require.False(t, archived.Archived)
		fleet := manualFleet(t, a.world)
		eventually(t, func() bool {
			wakeOperations(t, fleet)
			result, err := invoke[*billing.PriceMigration](t.Context(), a.alpha, "GetPriceMigration", migration.ID)
			return err == nil && result.Applied == members
		}, 60*time.Second, 100*time.Millisecond, "each schedule's amount is pushed and its subscription moves")
		for _, m := range cohort {
			require.Equal(t, "12.00", c.p.core.Schedule(m.schedule).Amount)
		}
		result, err := invoke[*billing.PriceMigration](t.Context(), a.alpha, "GetPriceMigration", migration.ID)
		require.NoError(t, err)
		require.Zero(t, result.Scheduled)
		require.Zero(t, result.Blocked)
	})

	t.Run("OR-J19-S21/a-ccbill-subscriber-reads-blocked", func(t *testing.T) {
		a := ccbillWebhookWorld(t)
		price := ccbillMemberPrice(t, a.alpha)
		alice := customerOf(a.alice)
		now := a.clock.Now().UTC().Truncate(time.Second)
		importLegacyCCBill(t, a, now)(legacyCCBillMember(alice, price, "0556677889900118801", "0812233445566718801", ccbillPaidThrough(now.Add(10*24*time.Hour))))
		sub := onlySubscription(t, a.alpha, alice)
		require.Equal(t, billing.SubscriptionActive, sub.Status)
		source, err := invoke[*billing.Price](t.Context(), a.alpha, "GetPrice", price)
		require.NoError(t, err)
		target, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: source.ProductID, Key: "ccbill-monthly-v2", Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(12_000_000), BillingIntervalHours: ptr(720), AccessDurationHours: ptr(720)}})
		require.NoError(t, err)
		params := billing.CreatePriceMigrationParams{FromPriceID: price, ToPriceID: target.ID, AcknowledgeShortNotice: true, ArchiveSource: ptr(false)}
		preview, err := a.alpha.Catalog().PreviewMigration(t.Context(), params)
		require.NoError(t, err)
		require.Equal(t, 1, preview.Blocked)
		require.Equal(t, 1, preview.ByRail["ccbill"].RequiresAction)
		migration, err := a.alpha.Catalog().Migrate(t.Context(), params)
		require.NoError(t, err)
		require.Equal(t, 1, migration.Matched)
		require.Equal(t, 1, migration.Blocked, "only the customer's own CCBill redirect moves it")
		require.Zero(t, migration.Scheduled)
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, price, *current.PriceID)
		require.Nil(t, current.ScheduledChange)
		noticesTold(t, manualFleet(t, a.world))
		require.Empty(t, scheduledNotices(t, a.alpha, "subscription_reprice_scheduled", alice), "no one is told of a move that will not happen")
	})

	t.Run("OR-J19-S22/counts-read-correctly", func(t *testing.T) {
		c := newClaimWorld(t)
		a := c.a
		source := c.price
		target := weeklyTarget(t, c, source, "nmi-weekly-counted")
		movable := nmiScheduleMembers(t, c, 3, false)
		named := nmiScheduleMembers(t, c, 1, true)
		params := billing.CreatePriceMigrationParams{FromPriceID: source, ToPriceID: target, AcknowledgeShortNotice: true, ArchiveSource: ptr(false)}
		preview, err := a.alpha.Catalog().PreviewMigration(t.Context(), params)
		require.NoError(t, err)
		require.Equal(t, 4, preview.Matched)
		require.Equal(t, 4, preview.Scheduled, "NMI refuses a named plan only when pushed")
		migration, err := a.alpha.Catalog().Migrate(t.Context(), params)
		require.NoError(t, err)
		require.Equal(t, 4, migration.Matched)
		require.Equal(t, 4, migration.Scheduled)
		require.Zero(t, migration.Applied+migration.Blocked+migration.Pushed+migration.Canceled)
		fleet := manualFleet(t, a.world)
		eventually(t, func() bool {
			wakeOperations(t, fleet)
			result, err := invoke[*billing.PriceMigration](t.Context(), a.alpha, "GetPriceMigration", migration.ID)
			return err == nil && result.Applied == 3 && result.Blocked == 1
		}, 30*time.Second, 50*time.Millisecond)
		require.Equal(t, "10.00", c.p.core.Schedule(named[0].schedule).Amount)
		for _, m := range movable {
			require.Equal(t, "12.00", c.p.core.Schedule(m.schedule).Amount)
		}
		// Every read counts the same.
		got, err := invoke[*billing.PriceMigration](t.Context(), a.alpha, "GetPriceMigration", migration.ID)
		require.NoError(t, err)
		listed, err := invoke[*billing.ListPage[billing.PriceMigration]](t.Context(), a.alpha, "ListPriceMigrations", billing.PriceMigrationListParams{})
		require.NoError(t, err)
		require.Len(t, listed.Items, 1)
		byID, err := invoke[*billing.ListPage[billing.PriceMigration]](t.Context(), a.alpha, "ListPriceMigrations", billing.PriceMigrationListParams{IDs: []billing.PriceMigrationID{migration.ID}})
		require.NoError(t, err)
		require.Len(t, byID.Items, 1)
		for _, m := range []billing.PriceMigration{*got, listed.Items[0], byID.Items[0]} {
			require.Equal(t, 4, m.Matched)
			require.Equal(t, 3, m.Applied)
			require.Equal(t, 1, m.Blocked)
			require.Zero(t, m.Scheduled)
			require.Zero(t, m.Pushed)
			require.Zero(t, m.Canceled)
		}
		// A cancel stops nothing made: the blocked one was never moving.
		canceled, err := invoke[*billing.PriceMigrationCancel](t.Context(), a.alpha, "CancelPriceMigration", migration.ID)
		require.NoError(t, err)
		require.Zero(t, canceled.Canceled)
		require.Equal(t, 3, canceled.PriceMigration.Applied)
		require.Zero(t, canceled.PriceMigration.Blocked)
		require.Equal(t, 3, canceled.PriceMigration.Matched)
	})

	t.Run("OR-J19-S23/the-same-create-answers-the-live-migration-and-an-overlapping-one-is-refused", func(t *testing.T) {
		a, p, alice := purchasedMembership(t)
		membershipAtPrice(t, a, p, *alice.PriceID, a.bobToken, "repeated-bob")
		target := migrationPrice(t, a, alice, "repeated-target", amount("30 USD"))
		other := migrationPrice(t, a, alice, "other-target", amount("40 USD"))
		params := billing.CreatePriceMigrationParams{FromPriceID: *alice.PriceID, ToPriceID: target.ID, EffectiveAt: *alice.CurrentPeriodEndsAt, AcknowledgeShortNotice: true}
		first, err := a.alpha.Catalog().Migrate(t.Context(), params)
		require.NoError(t, err)
		again, err := a.alpha.Catalog().Migrate(t.Context(), params)
		require.NoError(t, err)
		require.Equal(t, first.ID, again.ID, "the same request answers the migration it recorded")
		require.Equal(t, 2, again.Scheduled)
		overlapping := params
		overlapping.ToPriceID = other.ID
		_, err = a.alpha.Catalog().Migrate(t.Context(), overlapping)
		var refused *billing.StatusError
		require.ErrorAs(t, err, &refused)
		require.Equal(t, http.StatusConflict, refused.Status)
		require.Equal(t, billing.CodePriceMigrationInProgress, refused.Code)
		migrations, err := invoke[*billing.ListPage[billing.PriceMigration]](t.Context(), a.alpha, "ListPriceMigrations", billing.PriceMigrationListParams{})
		require.NoError(t, err)
		require.Len(t, migrations.Items, 1)
		// The repeated create tells once; a canceled migration tells no one
		// more, so its notices go out first.
		fleet := manualFleet(t, a.world)
		noticesTold(t, fleet)
		require.Len(t, notices(t, a, alice), 1, "the same create tells its subscribers once")
		// Once canceled, its prices are free to move elsewhere.
		_, err = invoke[*billing.PriceMigrationCancel](t.Context(), a.alpha, "CancelPriceMigration", first.ID)
		require.NoError(t, err)
		next, err := a.alpha.Catalog().Migrate(t.Context(), overlapping)
		require.NoError(t, err)
		require.NotEqual(t, first.ID, next.ID)
		require.Equal(t, 2, next.Scheduled)
		noticesTold(t, fleet)
		require.Len(t, notices(t, a, alice), 2, "each migration tells its subscribers once")
		require.Len(t, p.effects(t), 2, "a migration charges nothing")
	})

	t.Run("OR-J19-S27/a-migration-made-while-the-business-clock-leads-the-database-moves-everyone-subscribed-before-it", func(t *testing.T) {
		c := newClaimWorld(t)
		a := c.a
		source := c.price
		target := weeklyTarget(t, c, source, "nmi-weekly-ahead")
		early := nmiScheduleMembers(t, c, 1, false)
		// The business clock now leads PostgreSQL's: a member lands, and the
		// rule is made, hours past the database's now.
		a.clock.Advance(6 * time.Hour)
		late := nmiScheduleMembers(t, c, 1, false)
		made := a.clock.Now().Truncate(time.Microsecond)
		migration, err := a.alpha.Catalog().Migrate(t.Context(), billing.CreatePriceMigrationParams{FromPriceID: source, ToPriceID: target, AcknowledgeShortNotice: true, ArchiveSource: ptr(false)})
		require.NoError(t, err)
		sameInstant(t, made, migration.CreatedAt, "the rule is dated by the business clock its cohort is")
		require.Equal(t, 2, migration.Matched, "both members landed before the rule")
		fleet := manualFleet(t, a.world)
		eventually(t, func() bool {
			wakeOperations(t, fleet)
			result, err := invoke[*billing.PriceMigration](t.Context(), a.alpha, "GetPriceMigration", migration.ID)
			return err == nil && result.Applied == 2
		}, 30*time.Second, 50*time.Millisecond)
		for _, m := range append(early, late...) {
			require.Equal(t, "12.00", c.p.core.Schedule(m.schedule).Amount, "each member's schedule is pushed")
		}
	})

	t.Run("OR-J19-S25/notices-are-a-job-committed-with-the-migration-not-the-request", func(t *testing.T) {
		a, p, alice := purchasedMembership(t)
		bob := membershipAtPrice(t, a, p, *alice.PriceID, a.bobToken, "told-bob")
		target := migrationPrice(t, a, alice, "told-target", amount("30 USD"))
		// The request's context ends the moment it answers: nothing after
		// the commit tells anyone.
		ctx, cancel := context.WithCancel(t.Context())
		migration, err := a.alpha.Catalog().Migrate(ctx, billing.CreatePriceMigrationParams{FromPriceID: *alice.PriceID, ToPriceID: target.ID, AcknowledgeShortNotice: true})
		cancel()
		require.NoError(t, err)
		require.Equal(t, 2, migration.Scheduled)
		fleet := hostFleet(t, a.world)
		jobs := noticeJobs(t, fleet, migration.ID)
		require.Len(t, jobs, 1, "the notice job commits with the migration")
		require.Equal(t, rivertype.JobStateAvailable, jobs[0].State)
		for _, sub := range []*billing.Subscription{alice, bob} {
			require.Empty(t, notices(t, a, sub), "the request tells no one")
		}
		fleet.PeriodicJobs().Clear()
		require.NoError(t, a.engine.Start(t.Context()))
		require.NoError(t, fleet.Start(t.Context()))
		noticesTold(t, fleet)
		for _, sub := range []*billing.Subscription{alice, bob} {
			told := notices(t, a, sub)
			require.Len(t, told, 1, "the job tells each subscriber")
			require.Equal(t, migration.ID, told[0].PriceMigrationID)
			require.Equal(t, target.ID, told[0].ToPriceID)
		}
		// A retried job sends only what is missing: nothing.
		_, err = fleet.JobRetry(t.Context(), jobs[0].ID)
		require.NoError(t, err)
		eventually(t, func() bool {
			again := noticeJobs(t, fleet, migration.ID)
			return len(again) == 1 && again[0].State == rivertype.JobStateCompleted && again[0].Attempt == 2
		}, 30*time.Second, 50*time.Millisecond)
		for _, sub := range []*billing.Subscription{alice, bob} {
			require.Len(t, notices(t, a, sub), 1, "each subscriber is told once")
		}
	})

	t.Run("OR-J19-S11/a-solana-subscription-is-blocked-and-nothing-is-sent", func(t *testing.T) {
		s := newSolanaWorld(t, true)
		_, sub := s.subscribe(t)
		target, err := invoke[*billing.Price](t.Context(), s.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: sub.ProductID, Key: "chain-weekly-v2", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(12_000_000),
			SellVia: []catalog.SellVia{catalog.SellViaSolana}, BillingIntervalHours: ptr(168), AccessDurationHours: ptr(168)}})
		require.NoError(t, err)
		sent := s.wire.sends()
		migration, err := s.alpha.Catalog().Migrate(t.Context(), billing.CreatePriceMigrationParams{FromPriceID: *sub.PriceID, ToPriceID: target.ID, AcknowledgeShortNotice: true, ArchiveSource: ptr(false)})
		require.NoError(t, err)
		require.Equal(t, 1, migration.Blocked)
		require.Zero(t, migration.Scheduled)
		require.Equal(t, sent, s.wire.sends(), "the customer's own signature moves a Solana plan: nothing is sent")
		current, err := s.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, sub.PriceID, current.PriceID)
		require.Nil(t, current.ScheduledChange)
	})

	t.Run("OR-J19-S12/by-key-and-cross-product-moves-send-their-notices-and-apply-at-renewal", func(t *testing.T) {
		a, p, alice := purchasedMembership(t)
		// The key's next version: bob subscribes to it.
		second, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: alice.ProductID, Key: "membership-day", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(11_000_000), BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24)}})
		require.NoError(t, err)
		require.NotEqual(t, *alice.PriceID, second.ID)
		input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: second.ID}}, ExpectedTotal: ptr(decUSD(11_000_000)), Reusable: ptr(true),
			Payment: &billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.bobToken, input, map[string]string{"Idempotency-Key": "bob-second-version"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		invoice := paidCheckoutInvoice(t, a, raw)
		bob, err := a.alpha.Subscriptions().Get(t.Context(), *invoice.Lines[0].SubscriptionID)
		require.NoError(t, err)

		// By key: before the version they move to exists, both are counted.
		byKey := billing.CreatePriceMigrationParams{ProductKey: "membership", PriceKey: "membership-day"}
		counted, err := a.alpha.Catalog().PreviewMigration(t.Context(), byKey)
		require.NoError(t, err)
		require.Equal(t, 2, counted.Matched)
		require.Nil(t, counted.ToPriceID)
		third, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: alice.ProductID, Key: "membership-day", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(12_000_000), BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24)}})
		require.NoError(t, err)
		byKey.ToPriceID, byKey.AcknowledgeShortNotice, byKey.EffectiveAt = third.ID, true, *bob.CurrentPeriodEndsAt
		migration, err := a.alpha.Catalog().Migrate(t.Context(), byKey)
		require.NoError(t, err)
		require.Equal(t, 2, migration.Scheduled)
		require.Equal(t, ptr("membership"), migration.ProductKey)
		require.Equal(t, ptr("membership-day"), migration.PriceKey)
		require.Nil(t, migration.FromPriceID)
		for _, versions := range []*billing.Price{second} {
			archived, err := invoke[*billing.Price](t.Context(), a.alpha, "GetPrice", versions.ID)
			require.NoError(t, err)
			require.True(t, archived.Archived, "every source version stops selling")
		}
		fleet := startFleet(t, a.world)
		noticesTold(t, fleet)
		notices := scheduledNotices(t, a.alpha, "subscription_reprice_scheduled", customerOf(a.bob))
		require.Len(t, notices, 1, "a same-product move is a price change")
		require.Equal(t, second.ID, notices[0].FromPriceID)
		require.Equal(t, third.ID, notices[0].ToPriceID)
		require.Equal(t, decUSD(11_000_000), *notices[0].OldAmount)
		require.Equal(t, decUSD(12_000_000), *notices[0].NewAmount)
		require.Equal(t, migration.ID, notices[0].PriceMigrationID)
		require.Empty(t, scheduledNotices(t, a.alpha, "subscription_plan_change_scheduled", customerOf(a.bob)))

		// Across products: alice's move is a plan change, named so.
		_, err = invoke[*billing.PriceMigrationCancel](t.Context(), a.alpha, "CancelPriceMigration", migration.ID)
		require.NoError(t, err)
		higher := upgradePrice(t, a, alice)
		cross, err := a.alpha.Catalog().Migrate(t.Context(), billing.CreatePriceMigrationParams{FromPriceID: *alice.PriceID, ToPriceID: higher.ID, AcknowledgeShortNotice: true, EffectiveAt: *alice.CurrentPeriodEndsAt})
		require.NoError(t, err)
		require.Equal(t, 1, cross.Scheduled)
		noticesTold(t, fleet)
		plan := scheduledNotices(t, a.alpha, "subscription_plan_change_scheduled", customerOf(a.alice))
		require.Len(t, plan, 1)
		require.Equal(t, higher.ProductID, plan[0].ToProductID)
		require.Equal(t, "Higher membership", plan[0].ToProductName)
		require.Equal(t, decUSD(20_000_000), *plan[0].NewAmount)
		a.clock.advanceTo(*alice.CurrentPeriodEndsAt)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		eventually(t, func() bool {
			current, err := a.alpha.Subscriptions().Get(t.Context(), alice.ID)
			return err == nil && *current.PriceID == higher.ID && current.ProductID == higher.ProductID
		}, 20*time.Second, 20*time.Millisecond, "the renewal applies the plan change")
		result, err := invoke[*billing.PriceMigration](t.Context(), a.alpha, "GetPriceMigration", cross.ID)
		require.NoError(t, err)
		require.Equal(t, 1, result.Applied)
		history, err := invoke[*billing.SubscriptionHistory](t.Context(), a.alpha, "GetSubscriptionHistory", alice.ID, billing.PageRequest{})
		require.NoError(t, err)
		var moved *billing.SubscriptionHistoryChange
		for _, event := range history.Events.Items {
			if event.Change != nil && event.Change.Kind == "price" {
				moved = event.Change
			}
		}
		require.NotNil(t, moved, "the applied move is the subscription's price change")
		require.Equal(t, cross.ID, *moved.PriceMigrationID)
		require.Equal(t, alice.PriceID, moved.From.PriceID)
		require.Equal(t, higher.ID, *moved.To.PriceID)
	})

	t.Run("OR-J19-S13/canceling-a-pushed-stripe-move-releases-the-schedule-it-tagged", func(t *testing.T) {
		s := stripeSeatMembership(t)
		s.stripe.AddPrice(stripemock.Price{ID: "price_gold_v3", Product: "prod_gold", Amount: 2500, Interval: "month"})
		target, err := invoke[*billing.Price](t.Context(), s.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: s.gold.ProductID, Key: "stripe-gold-v3", PSP: "seats", PriceID: "price_gold_v3"})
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
		}, 20*time.Second, 50*time.Millisecond, "the move is pushed as a Stripe schedule")
		eventually(t, func() bool {
			result, err := invoke[*billing.PriceMigration](t.Context(), s.alpha, "GetPriceMigration", migration.ID)
			return err == nil && result.Pushed == 1
		}, 20*time.Second, 50*time.Millisecond)
		canceled, err := invoke[*billing.PriceMigrationCancel](t.Context(), s.alpha, "CancelPriceMigration", migration.ID)
		require.NoError(t, err)
		require.Equal(t, 1, canceled.Canceled)
		require.Empty(t, canceled.RailReleaseRequired, "Stripe schedule release is queued automatically")
		require.Equal(t, 1, canceled.PriceMigration.Canceled)
		require.Zero(t, canceled.PriceMigration.Pushed)
		require.NotNil(t, canceled.PriceMigration.CanceledAt)
		releaseID := subscriptionOperation(t, s.world, intents.TypePriceMigrationRelease, s.sub.ID)
		runner := internalengine.Graph(s.engine).Runtime.IntentRunner()
		mctx := merchant.WithID(t.Context(), s.alpha.MerchantID())
		eventually(t, func() bool {
			wakeOperations(t, fleet)
			row, err := runner.Store.Get(mctx, releaseID)
			return err == nil && row.Status == intents.StatusSucceeded
		}, 20*time.Second, 50*time.Millisecond, "the cancel queues and executes the Stripe schedule release")
		require.Len(t, s.stripe.Mutations("/v1/subscription_schedules/"+schedule+"/release"), 1)
		require.Nil(t, s.stripe.Subscription(remote)["schedule"], "Stripe schedule is detached from the subscription")
		require.Equal(t, "released", s.stripe.Schedule(schedule)["status"])
		current, err := s.alpha.Subscriptions().Get(t.Context(), s.sub.ID)
		require.NoError(t, err)
		require.Nil(t, current.ScheduledChange)
	})
}

// notices are every price-change notice a customer was sent.
func notices(t *testing.T, a *authorityWorld, customer *billing.Subscription) []billing.NotificationData {
	t.Helper()
	return append(scheduledNotices(t, a.alpha, "subscription_reprice_scheduled", customer.CustomerID),
		scheduledNotices(t, a.alpha, "subscription_plan_change_scheduled", customer.CustomerID)...)
}
