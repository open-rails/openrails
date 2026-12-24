//go:build integration

package critical_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/ccbillmock"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/reconcile/converge"
)

// Access a book supplied a provider-owned subscription is provisional: the
// first read that dates its paid-through ends what runs past it there (a
// live one keeps its renewal grace), keeps the book's end beside it and logs
// it. A comp, and access a read cannot date, stay as they were.

// bookWindow is the access a book supplied a subscription, as it now stands.
type bookWindow struct {
	ID                 uuid.UUID
	EndsAt, GrantedEnd *time.Time
}

// bookWindowOf is an ended subscription's live derived grace window opened by its import.
func bookWindowOf(t *testing.T, w *world, subscription uuid.UUID) bookWindow {
	t.Helper()
	var custID uuid.UUID
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT customer_id FROM "+pgx.Identifier{w.schema, "subscriptions"}.Sanitize()+
		" WHERE merchant_id = $1 AND id = $2", w.alpha.MerchantID().UUID(), subscription).Scan(&custID))
	page, err := invoke[*billing.ListPage[billing.EntitlementGrant]](t.Context(), w.alpha, "ListEntitlementGrants", billing.EntitlementGrantListParams{
		CustomerIDs: []billing.CustomerID{billing.CustomerID(custID)},
	})
	require.NoError(t, err)
	wantSourceID := billing.SubscriptionID(subscription).String()
	for _, g := range page.Items {
		if g.SourceType == billing.EntitlementGrantSourceGrace && g.SourceID == wantSourceID && g.RevokedAt == nil {
			return bookWindow{ID: g.ID.UUID(), EndsAt: g.EndsAt, GrantedEnd: g.EndsAt}
		}
	}
	t.Fatalf("no derived grace window found for subscription %s", subscription)
	return bookWindow{}
}

// graceGrantsFor returns all non-revoked derived grace grants for a subscription.
func graceGrantsFor(t *testing.T, w *world, customer billing.CustomerID, subscription uuid.UUID) []billing.EntitlementGrant {
	t.Helper()
	page, err := invoke[*billing.ListPage[billing.EntitlementGrant]](t.Context(), w.alpha, "ListEntitlementGrants", billing.EntitlementGrantListParams{
		CustomerIDs: []billing.CustomerID{customer},
	})
	require.NoError(t, err)
	var out []billing.EntitlementGrant
	wantSourceID := billing.SubscriptionID(subscription).String()
	for _, g := range page.Items {
		if g.SourceType == billing.EntitlementGrantSourceGrace && g.SourceID == wantSourceID && g.RevokedAt == nil {
			out = append(out, g)
		}
	}
	return out
}

// endedAt is when the canceled subscription ends as recorded: ended_at when
// already ended, or current_period_ends_at when active with cancel_at_period_end
// (future-dated cancellations stay active + cancel_at_period_end until then).
func endedAt(t *testing.T, w *world, subscription uuid.UUID) time.Time {
	t.Helper()
	var status string
	var cancelAtPeriodEnd bool
	var ended, periodEnd *time.Time
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT status, cancel_at_period_end, ended_at, current_period_ends_at FROM "+pgx.Identifier{w.schema, "subscriptions"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
		w.alpha.MerchantID().UUID(), subscription).Scan(&status, &cancelAtPeriodEnd, &ended, &periodEnd))
	if status == "active" && cancelAtPeriodEnd {
		require.Nil(t, ended, "scheduled period-end cancel keeps ended_at unset")
		require.NotNil(t, periodEnd)
		return *periodEnd
	}
	require.Equal(t, "ended", status)
	require.NotNil(t, ended)
	return *ended
}

// churnAt is when the customer's MRR churns, of its one churn movement.
func churnAt(t *testing.T, w *world, customer billing.CustomerID) time.Time {
	t.Helper()
	at, err := pgx.CollectRows(mrrDerived(t, w, w.alpha.MerchantID().UUID(), settledBy(t, w),
		"SELECT occurred_at FROM mrr_mv WHERE customer_id = $2 AND kind = 'churn'", customer.UUID()), pgx.RowTo[time.Time])
	require.NoError(t, err)
	require.Len(t, at, 1, "one churn")
	return at[0]
}

// accessAt checks the customer's entitlement just before and an hour after
// end.
func accessAt(t *testing.T, w *world, customer billing.CustomerID, entitlement string, end time.Time, after bool) {
	t.Helper()
	for _, check := range []struct {
		at   time.Time
		want bool
	}{{end.Add(-time.Minute), true}, {end.Add(time.Hour), after}} {
		got, err := w.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{entitlement}, At: check.at})
		require.NoError(t, err)
		require.Equal(t, check.want, got.Entitlements[entitlement], "%s at %s (end %s)", entitlement, check.at, end)
	}
}

func TestBookAccess(t *testing.T) {
	t.Run("OR-J61-S30/an-imported-cancels-far-book-end-ends-at-nmis-paid-through", func(t *testing.T) {
		c := newClaimWorld(t)
		// Ann paid two weeks and left; NMI deleted her schedule. Her source
		// kept re-adding time: its book ends her ten months out.
		start := c.now.Add(-10 * claimDay).Truncate(time.Second)
		ann := c.schedule(t, start, start.Add(14*claimDay))
		c.p.core.AddScheduleSale(ann.schedule, start)
		c.p.core.AddScheduleSale(ann.schedule, start.Add(7*claimDay))
		c.p.core.DeleteSchedule(ann.schedule)
		paid := start.Add(14 * claimDay)
		bookEnd, canceled := c.now.Add(300*claimDay).Truncate(time.Second), c.now.Add(-2*claimDay)
		res := c.post(t, billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{
			c.subscription(ann, "sub-ann", &billing.DeclaredEnd{At: bookEnd, CanceledAt: &canceled, EndReason: billing.EndReasonUser})}})
		require.Equal(t, []string{"sub-ann"}, res.Imported, "%v", res.Reasons)
		sub := onlySubscription(t, c.a.alpha, ann.customer).ID.UUID()
		c.accessUntil(t, ann, bookEnd)
		require.True(t, bookEnd.Equal(*bookWindowOf(t, c.a.world, sub).EndsAt), "the book's access holds until a read")
		require.True(t, bookEnd.Equal(endedAt(t, c.a.world, sub)), "the book ends the subscription")
		// The setup's provider price is a catalog change, the only
		// destructive action so far.
		require.Equal(t, 1, c.count(t, "destructive_actions", "kind = 'catalog_change'"))
		actionsBeforeRead := c.count(t, "destructive_actions", "true")
		fleet := quietFleet(t, c.a.world)
		reads := func() {
			eventually(t, func() bool {
				wakeJobs(t, fleet, "openrails.psp_reads")
				return c.stored(t, ann).Read != nil && c.count(t, "psp_reads", "reasons <> '{unverified}'") == 0
			}, 3*time.Minute, 100*time.Millisecond, "a read of NMI settles Ann's subscription")
		}
		reads()
		c.accessUntil(t, ann, paid)
		// Paid NMI invoices project subscription windows through paid, replacing
		// the unread book grace window cleanly.
		require.Empty(t, graceGrantsFor(t, c.a.world, ann.customer, sub),
			"paid subscription windows supersede book grace")
		require.True(t, paid.Equal(endedAt(t, c.a.world, sub)), "the subscription ends there too")
		require.True(t, paid.Equal(churnAt(t, c.a.world, ann.customer)), "its churn is dated at the paid-through, not the book's end")
		kinds := c.movementKinds(t, ann.customer)
		require.Equal(t, []string{"churn", "new"}, kindsOf(kinds))
		require.Equal(t, 1, c.count(t, "subscription_changes", "subscription_id = $2 AND kind = 'access' AND decision = 'provider_paid_through' AND from_grace_ends_at = $3 AND to_grace_ends_at = $4",
			sub, bookEnd, paid), "the subscription's change log records it")
		require.Equal(t, actionsBeforeRead, c.count(t, "destructive_actions", "true"), "settling a book's access adds no destructive action")

		// A later read dates it again and changes nothing.
		settle(t, fleet, "openrails.psp_reads")
		read := c.stored(t, ann).Read
		c.a.clock.Advance(time.Hour)
		_, err := invoke[*billing.ProviderReadRequest](t.Context(), c.a.alpha, "CreateProviderRead", billing.CreateProviderReadParams{PSP: onlyPSP(t, c.a.alpha), Subscriptions: []billing.SubscriptionID{billing.SubscriptionID(sub)}})
		require.NoError(t, err)
		reads()
		require.True(t, c.stored(t, ann).Read.After(*read), "read again")
		c.accessUntil(t, ann, paid)
		require.True(t, paid.Equal(endedAt(t, c.a.world, sub)))
		require.True(t, paid.Equal(churnAt(t, c.a.world, ann.customer)))
		require.Equal(t, 1, c.count(t, "subscription_changes", "subscription_id = $2 AND kind = 'access'", sub))
		require.Equal(t, actionsBeforeRead, c.count(t, "destructive_actions", "true"), "rechecking settled access adds no destructive action")
	})

	t.Run("OR-J61-S31/an-imported-cancel-a-read-cannot-date-keeps-its-books-end", func(t *testing.T) {
		c := newClaimWorld(t)
		// NMI holds Bea's deleted schedule and no charge of it.
		bea := c.schedule(t, c.now.Add(-20*claimDay), c.now.Add(-6*claimDay))
		c.p.core.DeleteSchedule(bea.schedule)
		bookEnd := c.now.Add(200 * claimDay).Truncate(time.Second)
		res := c.post(t, billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{
			c.subscription(bea, "sub-bea", &billing.DeclaredEnd{At: bookEnd, EndReason: billing.EndReasonUser})}})
		require.Equal(t, []string{"sub-bea"}, res.Imported, "%v", res.Reasons)
		sub := onlySubscription(t, c.a.alpha, bea.customer).ID.UUID()

		c.readAll(t, bea)
		c.accessUntil(t, bea, bookEnd)
		window := bookWindowOf(t, c.a.world, sub)
		require.NotNil(t, window.EndsAt)
		require.True(t, bookEnd.Equal(*window.EndsAt), "the book's end stands")
		require.Zero(t, c.count(t, "subscription_changes", "subscription_id = $2 AND kind = 'access'", sub))
	})

	t.Run("OR-J61-S32/a-comp-running-past-the-paid-through-is-untouched", func(t *testing.T) {
		c := newClaimWorld(t)
		start := c.now.Add(-10 * claimDay).Truncate(time.Second)
		cal := c.schedule(t, start, start.Add(14*claimDay))
		c.p.core.AddScheduleSale(cal.schedule, start)
		c.p.core.AddScheduleSale(cal.schedule, start.Add(7*claimDay))
		c.p.core.DeleteSchedule(cal.schedule)
		paid := start.Add(14 * claimDay)
		bookEnd, compEnd := c.now.Add(300*claimDay).Truncate(time.Second), c.now.Add(100*claimDay).Truncate(time.Second)
		// Cal was also comped the product, manually, past his paid time.
		res := c.post(t, billing.DeclaredBilling{Customers: []billing.DeclaredCustomer{{Customer: cal.customer}},
			Subscriptions: []billing.DeclaredSubscription{c.subscription(cal, "sub-cal", &billing.DeclaredEnd{At: bookEnd, EndReason: billing.EndReasonUser})},
			AdminGrants:   []billing.DeclaredAdminGrant{{Customer: cal.customer, Product: onlySubscriptionProduct(t, c), SourceID: "comp-cal", StartsAt: c.now.Add(-claimDay), EndsAt: &compEnd}}})
		require.ElementsMatch(t, []string{"comp-cal", "sub-cal"}, res.Imported, "%v", res.Reasons)
		sub := onlySubscription(t, c.a.alpha, cal.customer).ID.UUID()

		c.readAll(t, cal)
		require.True(t, paid.Equal(endedAt(t, c.a.world, sub)), "the subscription ends at NMI's paid-through")
		var grantEnd *time.Time
		var grants int
		require.NoError(t, c.a.pool.QueryRow(t.Context(), "SELECT count(*), max(ends_at) FROM "+pgx.Identifier{c.a.schema, "product_access"}.Sanitize()+
			" WHERE merchant_id = $1 AND customer_id = $2 AND source_type = 'grant' AND revoked_at IS NULL AND deleted_at IS NULL",
			c.a.alpha.MerchantID().UUID(), cal.customer.UUID()).Scan(&grants, &grantEnd))
		require.Equal(t, 1, grants)
		require.NotNil(t, grantEnd)
		require.True(t, compEnd.Equal(*grantEnd), "the comp keeps its end")
		c.accessUntil(t, cal, compEnd)
	})

	t.Run("OR-J61-S33/a-live-import-a-read-dates-keeps-its-renewal-grace", func(t *testing.T) {
		c := newClaimWorld(t)
		// Dee is live at NMI: charged three days ago, billed again in four.
		start := c.now.Add(-3 * claimDay).Truncate(time.Second)
		dee := c.schedule(t, start, start.Add(7*claimDay))
		c.p.core.AddScheduleSale(dee.schedule, start)
		res := c.post(t, billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{c.subscription(dee, "sub-dee", nil)}})
		require.Equal(t, []string{"sub-dee"}, res.Imported, "%v", res.Reasons)
		sub := onlySubscription(t, c.a.alpha, dee.customer).ID.UUID()

		c.readAll(t, dee)
		s := c.stored(t, dee)
		require.Equal(t, "active", s.Status, "NMI's charge pays a period")
		require.NotNil(t, s.PeriodEnd)
		// Paid through the period, then renewal grace: open-ended while NMI
		// runs its renewals.
		for _, at := range []time.Time{s.PeriodEnd.Add(-time.Minute), s.PeriodEnd.Add(16 * time.Hour), s.PeriodEnd.Add(3 * claimDay)} {
			got, err := c.a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: dee.customer, Entitlements: []string{"nmi:member"}, At: at})
			require.NoError(t, err)
			require.True(t, got.Entitlements["nmi:member"], "entitled at %s", at)
		}
		require.Zero(t, c.count(t, "subscription_changes", "subscription_id = $2 AND kind = 'access'", sub), "a live member's access is not cut at its paid-through")
	})

	t.Run("OR-J61-S48/a-books-cancel-of-a-live-nmi-schedule-goes-to-staff-review", func(t *testing.T) {
		c := newClaimWorld(t)
		start := c.now.Add(-3 * claimDay).Truncate(time.Second)
		paid := start.Add(7 * claimDay)
		dee := c.schedule(t, start, paid)
		dee.customer = customerOf(c.a.alice)
		c.p.core.AddScheduleSale(dee.schedule, start)
		canceled := c.now.Add(-claimDay)
		res := c.post(t, billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{
			c.subscription(dee, "sub-dee", &billing.DeclaredEnd{At: paid, CanceledAt: &canceled, EndReason: billing.EndReasonUser})}})
		require.Equal(t, []string{"sub-dee"}, res.Imported, "%v", res.Reasons)
		sub := onlySubscription(t, c.a.alpha, dee.customer).ID
		armWorldDestructive(t, c.a.world, true)

		mid := c.a.alpha.MerchantID()
		psp := onlyPSP(t, c.a.alpha)
		staleKey := intents.NMIDeleteIdempotencyKey(sub.UUID(), psp.UUID(), dee.schedule)
		_, err := c.a.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{c.a.schema, "subscriptions"}.Sanitize()+
			" SET deletion_scheduled_at = $3 WHERE merchant_id = $1 AND id = $2", mid.UUID(), sub.UUID(), c.a.clock.Now())
		require.NoError(t, err)
		var id uuid.UUID
		err = c.a.pool.QueryRow(t.Context(), "INSERT INTO "+pgx.Identifier{c.a.schema, "actions"}.Sanitize()+`
			(merchant_id, rail, intent_type, subscription_id, customer_id, psp_id, payload, idempotency_key, next_attempt_at, origin, status)
			VALUES ($1, 'nmi', 'provider_cancel', $2, $3, $4,
				jsonb_build_object('user_id', $3::uuid::text, 'rail_subscription_id', $5::text), $6, $7, 'system', 'pending')
			RETURNING id`,
			mid.UUID(), sub.UUID(), dee.customer.UUID(), psp.UUID(), dee.schedule, staleKey, c.a.clock.Now()).Scan(&id)
		require.NoError(t, err)

		fleet := quietFleet(t, c.a.world)
		_, err = fleet.Insert(t.Context(), jobargs.ProviderOperationArgs{MerchantID: mid.UUID(), IntentID: id}, jobargs.ProviderOperationOpts(c.a.clock.Now()))
		require.NoError(t, err)
		wakeOperations(t, fleet)
		settleOperations(t, fleet)
		require.Equal(t, 1, c.count(t, "actions", "idempotency_key = $2 AND status = 'superseded'", staleKey))
		require.Empty(t, c.p.core.CallsTo(http.MethodDelete, "/subscriptions/", nil))

		eventually(t, func() bool {
			wakeJobs(t, fleet, "openrails.psp_reads")
			return c.stored(t, dee).Read != nil && c.count(t, "psp_reads", "reasons <> '{unverified}'") == 0
		}, 3*time.Minute, 100*time.Millisecond, "a read of NMI settles Dee's subscription")
		c.a.clock.advanceTo(start.Add(5*claimDay + time.Hour))
		database := internalengine.Graph(c.a.engine).Runtime.DB
		observe := func() {
			require.NoError(t, database.RunInMerchantConn(merchant.WithID(t.Context(), mid), func(ctx context.Context) error {
				_, err := converge.NewConvergeEngine(database, c.a.clock).ObserveStillBilling(ctx, mid)
				return err
			}))
		}
		observe()
		wakeOperations(t, fleet)
		settleOperations(t, fleet)

		s := c.stored(t, dee)
		require.Equal(t, "active", s.Status)
		require.True(t, s.CancelAtPeriodEnd)
		require.Zero(t, c.count(t, "subscriptions", "id = $2 AND deletion_scheduled_at IS NOT NULL", sub.UUID()))
		require.Equal(t, 1, c.count(t, "actions", "idempotency_key = $2 AND status = 'superseded'", staleKey))
		require.Zero(t, c.count(t, "actions", "subscription_id = $2 AND intent_type = 'provider_cancel' AND status <> 'superseded'", sub.UUID()))
		require.Empty(t, c.p.core.CallsTo(http.MethodDelete, "/subscriptions/", nil))
		open := incidentsOf(t, c.a.alpha, incidents.DriftStillBillingCanceled, stillBillingSubjectPrefix+sub.UUID().String(), billing.IncidentOpen)
		require.Len(t, open, 1)
		items, err := invoke[*billing.ListPage[billing.IncidentItem]](t.Context(), c.a.alpha, "ListIncidentItems", open[0].ID, billing.IncidentItemListParams{})
		require.NoError(t, err)
		require.Len(t, items.Items, 1)
		local := items.Items[0].Body["local"].(map[string]any)
		require.Equal(t, sub.String(), local["subscription_id"])
		c.accessUntil(t, dee, paid)

		mine := mySubscription(t, c.a, sub)
		require.True(t, mine.CancelAtPeriodEnd)
		require.Equal(t, ptr(true), mine.CanCancel, "the book's end leaves a fresh cancel available")

		stop := c.p.core.Hold(func(r *http.Request) bool { return r.Method == http.MethodDelete }, nmimock.HoldRequest)
		defer stop.Release()
		status, raw := c.a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.String()+"/cancel", c.a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Equal(t, ptr(false), mySubscription(t, c.a, sub).CanCancel)
		wakeOperations(t, fleet)
		select {
		case <-stop.Arrived():
		case <-time.After(20 * time.Second):
			t.Fatal("the authenticated stop never reached NMI")
		}
		observe()
		require.Len(t, incidentsOf(t, c.a.alpha, incidents.DriftStillBillingCanceled, stillBillingSubjectPrefix+sub.UUID().String(), billing.IncidentOpen), 1, "the incident stays open while the stop is in flight")
		stop.Release()
		settleOperations(t, fleet)
		require.Len(t, c.p.core.CallsTo(http.MethodDelete, "/subscriptions/", nil), 1, "the fresh cancel stops NMI")
		c.accessUntil(t, dee, paid)
		observe()
		require.Empty(t, incidentsOf(t, c.a.alpha, incidents.DriftStillBillingCanceled, stillBillingSubjectPrefix+sub.UUID().String(), billing.IncidentOpen))
	})

	t.Run("OR-J61-S49/a-lapsed-imports-first-read-stays-dark-until-nmi-is-paid", func(t *testing.T) {
		c := newClaimWorld(t)
		day := c.now.Truncate(claimDay)
		started := day.Add(-21 * claimDay)
		next := day.Add(7 * claimDay)
		m := c.schedule(t, started, next)
		c.p.core.AddScheduleSale(m.schedule, started)
		c.p.core.AddScheduleSale(m.schedule, started.Add(7*claimDay))
		declined := c.p.core.AddScheduleSale(m.schedule, started.Add(14*claimDay))
		c.p.core.EditSale(declined.TransactionID, func(s *nmimock.Sale) { s.Declined = "202" })
		// The issuer also declines any off-schedule recovery attempts.
		c.p.core.SetDecline("4242", "202")

		decl := c.subscription(m, "sub-lapsed-read", nil)
		decl.StartedAt = &started
		decl.History = []billing.DeclaredAccessWindow{{StartsAt: started, EndsAt: started.Add(14 * claimDay)}}
		res := c.post(t, billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{decl}})
		require.Equal(t, []string{"sub-lapsed-read"}, res.Imported, "%v", res.Reasons)
		sub := onlySubscription(t, c.a.alpha, m.customer).ID
		require.False(t, entitled(t, c.a.alpha, m.customer, "nmi:member"), "the book shows that access lapsed")

		fleet := quietFleet(t, c.a.world)
		reads := func() {
			at := c.a.clock.Now()
			eventually(t, func() bool {
				wakeJobs(t, fleet, "openrails.psp_reads")
				return c.count(t, "subscriptions", "id = $2 AND provider_read_at = $3", sub.UUID(), at) == 1 &&
					c.count(t, "psp_reads", "subscription_id = $2 AND reasons <> '{unverified}'", sub.UUID()) == 0
			}, 3*time.Minute, 100*time.Millisecond, "a read of NMI settles the lapsed subscription")
			settleBookReadJobs(t, fleet)
			settleOperations(t, fleet)
		}
		readAgain := func() {
			_, err := invoke[*billing.ProviderReadRequest](t.Context(), c.a.alpha, "CreateProviderRead", billing.CreateProviderReadParams{
				PSP: onlyPSP(t, c.a.alpha), Subscriptions: []billing.SubscriptionID{sub},
			})
			require.NoError(t, err)
			reads()
		}

		reads()
		require.Equal(t, "past_due", c.stored(t, m).Status)
		require.False(t, entitled(t, c.a.alpha, m.customer, "nmi:member"), "the first read preserves the lapse")

		members := metricTable(t, c.a.alpha, billing.QueryMetricsParams{
			Measures: []string{"members"},
			Range: &billing.MetricsRange{
				From: c.now.Add(-time.Hour).Format(time.RFC3339),
				To:   c.now.Add(time.Minute).Format(time.RFC3339),
			},
		})
		require.Zero(t, whole(t, only(t, members)["members"]), "the lapse also excludes the customer from membership metrics")

		declined = c.p.core.AddScheduleSale(m.schedule, next)
		c.p.core.EditSale(declined.TransactionID, func(s *nmimock.Sale) { s.Declined = "202" })
		c.p.core.EditSchedule(m.schedule, func(s *nmimock.Schedule) { s.NextBilling = next.Add(7 * claimDay) })
		require.NoError(t, c.p.persist(t.Context()))
		c.a.clock.advanceTo(next.Add(2 * time.Hour))
		readAgain()
		require.Equal(t, "past_due", c.stored(t, m).Status)
		require.False(t, entitled(t, c.a.alpha, m.customer, "nmi:member"), "a declined rebill preserves the lapse")

		following := next.Add(7 * claimDay)
		c.p.core.AddScheduleSale(m.schedule, following)
		c.p.core.EditSchedule(m.schedule, func(s *nmimock.Schedule) { s.NextBilling = next.Add(14 * claimDay) })
		require.NoError(t, c.p.persist(t.Context()))
		c.a.clock.advanceTo(following.Add(2 * time.Hour))
		readAgain()
		require.Equal(t, "active", c.stored(t, m).Status)
		require.True(t, entitled(t, c.a.alpha, m.customer, "nmi:member"), "a paid rebill restores access")
	})

	t.Run("OR-J61-S39/a-live-import-a-read-dates-keeps-open-grace-under-suspend", func(t *testing.T) {
		// Suspend stops only renewals OpenRails sends; NMI runs this one.
		c := newClaimWorld(t, suspendHeld)
		start := c.now.Add(-3 * claimDay).Truncate(time.Second)
		dee := c.schedule(t, start, start.Add(7*claimDay))
		c.p.core.AddScheduleSale(dee.schedule, start)
		res := c.post(t, billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{c.subscription(dee, "sub-dee", nil)}})
		require.Equal(t, []string{"sub-dee"}, res.Imported, "%v", res.Reasons)
		sub := onlySubscription(t, c.a.alpha, dee.customer).ID.UUID()
		c.readAll(t, dee)
		s := c.stored(t, dee)
		require.Equal(t, "active", s.Status)
		require.NotNil(t, s.PeriodEnd)
		got, err := c.a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: dee.customer, Entitlements: []string{"nmi:member"}, At: s.PeriodEnd.Add(3 * claimDay)})
		require.NoError(t, err)
		require.True(t, got.Entitlements["nmi:member"], "a late NMI renewal keeps access under suspend")
		require.Zero(t, c.count(t, "subscription_changes", "subscription_id = $2 AND kind = 'access'", sub), "a live member's access is not cut at its paid-through")
	})
	t.Run("OR-J61-S34/an-imported-ccbill-cancel-ends-at-ccbills-expiry", func(t *testing.T) {
		dataLink := ccbillmock.New()
		t.Cleanup(dataLink.Close)
		w := newWorld(t, func(w *world) { declareCCBill(w, dataLink.URL()); dataLink.SetClock(w.clock.Now) })
		_, prices := ccbillOptions(t, w.alpha, ccbillOption{key: "option-19", option: "0000000601", amount: 19_000_000, days: 30})
		now := w.clock.Now().UTC().Truncate(time.Second)
		// Eve signed up at 19.00 a month and canceled at CCBill, keeping her
		// time until it expires in five days; her source's book ends her ten
		// months out.
		ref, customer := "0223344556600000601", billing.CustomerID(uuid.New())
		bookEnd, expires := now.Add(300*ccbillDay), now.Add(5*ccbillDay)
		row := billing.DeclaredSubscription{SourceID: ref, Customer: customer, Price: prices["option-19"], Rail: "ccbill", RailSubscriptionID: ref,
			End: &billing.DeclaredEnd{At: bookEnd, EndReason: billing.EndReasonUser}}
		importCCBillBook(t, w.alpha, now, row)
		dataLink.AddSignup(ccbillmock.Signup{SubscriptionID: ref, Username: "member601", Email: "member601@critical.invalid", At: now.Add(-55 * ccbillDay),
			Initial: "19.00", InitialDays: 30, Recurring: "19.00", RecurringDays: 30})
		dataLink.AddCancellation(ccbillmock.Cancellation{SubscriptionID: ref, At: now.Add(-25 * ccbillDay), Expires: expires})
		sub := ccbillSubscription(t, w, ref).id
		accessAt(t, w, customer, "ccbill:member", bookEnd, false)
		require.True(t, bookEnd.Equal(endedAt(t, w, sub)), "the book ends the subscription")

		fleet := recoveryFleet(t, w)
		eventually(t, func() bool {
			jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.ccbill_history").States(rivertype.JobStateCompleted))
			require.NoError(t, err)
			return len(jobs.Jobs) == 1
		}, 3*time.Minute, 100*time.Millisecond, "DataLink's history is read back")

		paid := ccbill.DayEnd(expires)
		accessAt(t, w, customer, "ccbill:member", paid, false)
		window := bookWindowOf(t, w, sub)
		require.NotNil(t, window.EndsAt)
		require.True(t, paid.Equal(*window.EndsAt), "it ends at CCBill's expiry: %s, want %s", window.EndsAt, paid)
		require.Equal(t, 1, recoveryCount(t, w, "subscription_changes", "subscription_id = $2 AND kind = 'access' AND from_grace_ends_at = $3 AND to_grace_ends_at = $4", sub, bookEnd, paid))
		require.True(t, paid.Equal(endedAt(t, w, sub)), "the subscription ends at CCBill's expiry too")
		require.NotNil(t, ccbillSubscription(t, w, ref).startedAt, "her signup dates her start")
		require.True(t, paid.Equal(churnAt(t, w, customer)), "her churn is dated at the expiry, not the book's end")

		// The same book again moves neither her end nor her access back.
		res, err := w.alpha.Merchant().Import(t.Context(), billing.DeclaredBilling{AsOf: now, DefaultPSP: billing.PSPRef{Key: "ccbill"},
			Customers: []billing.DeclaredCustomer{{Customer: customer}}, Subscriptions: []billing.DeclaredSubscription{row}})
		require.NoError(t, err)
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		require.True(t, paid.Equal(endedAt(t, w, sub)), "a book never moves an end its provider dated")
		accessAt(t, w, customer, "ccbill:member", paid, false)
		require.True(t, paid.Equal(churnAt(t, w, customer)))
		require.Empty(t, dataLink.Mutations(), "nothing is written to CCBill")
	})

	t.Run("OR-J61-S41/an-import-with-expired-access-history-opens-no-provisional-grace", func(t *testing.T) {
		c := newClaimWorld(t)
		asOf := c.now.Add(-2 * claimDay).Truncate(time.Second)
		histStart := asOf.Add(-60 * claimDay)
		expiredEnd := asOf.Add(-10 * claimDay)

		lapsed := c.schedule(t, histStart, asOf.Add(5*claimDay))
		current := c.schedule(t, histStart, asOf.Add(5*claimDay))

		lapsedDecl := c.subscription(lapsed, "sub-lapsed", nil)
		lapsedDecl.StartedAt = &histStart
		lapsedDecl.History = []billing.DeclaredAccessWindow{{StartsAt: histStart, EndsAt: expiredEnd}}

		currentDecl := c.subscription(current, "sub-current", nil)
		currentDecl.StartedAt = &histStart
		currentDecl.History = []billing.DeclaredAccessWindow{{StartsAt: histStart, EndsAt: asOf}}

		require.NoError(t, c.p.persist(t.Context()))
		res, err := c.a.alpha.Merchant().Import(t.Context(), billing.DeclaredBilling{
			AsOf:          asOf,
			DefaultPSP:    billing.PSPRef{Key: "nmi"},
			Subscriptions: []billing.DeclaredSubscription{lapsedDecl, currentDecl},
		})
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"sub-lapsed", "sub-current"}, res.Imported, "%v", res.Reasons)

		lapsedSub := onlySubscription(t, c.a.alpha, lapsed.customer).ID.UUID()
		currentSub := onlySubscription(t, c.a.alpha, current.customer).ID.UUID()

		require.Empty(t, graceGrantsFor(t, c.a.world, lapsed.customer, lapsedSub),
			"history ending before book.AsOf must not open grace")
		require.False(t, entitled(t, c.a.alpha, lapsed.customer, "nmi:member"), "lapsed member holds no live access before provider read")

		currentGrace := graceGrantsFor(t, c.a.world, current.customer, currentSub)
		require.Len(t, currentGrace, 1, "history reaching book.AsOf hands off to open-ended grace")
		require.Nil(t, currentGrace[0].EndsAt, "provisional grace is open-ended")
		require.True(t, entitled(t, c.a.alpha, current.customer, "nmi:member"), "current member keeps access while awaiting provider read")
	})

	t.Run("OR-J61-S57/an-undated-book-does-not-grant-access-before-cutover", func(t *testing.T) {
		c := newClaimWorld(t)
		cutover := c.now.Add(-2 * claimDay).Truncate(time.Second)
		m := c.schedule(t, cutover.Add(-30*claimDay), cutover.Add(5*claimDay))
		require.NoError(t, c.p.persist(t.Context()))

		res, err := c.a.alpha.Merchant().Import(t.Context(), billing.DeclaredBilling{
			AsOf: cutover, DefaultPSP: billing.PSPRef{Key: "nmi"},
			Subscriptions: []billing.DeclaredSubscription{c.subscription(m, "undated", nil)},
		})
		require.NoError(t, err)
		require.Equal(t, []string{"undated"}, res.Imported)
		sub := onlySubscription(t, c.a.alpha, m.customer)
		grace := graceGrantsFor(t, c.a.world, m.customer, sub.ID.UUID())
		require.Len(t, grace, 1)
		sameInstant(t, cutover, grace[0].StartsAt)

		for _, at := range []time.Time{cutover.Add(-time.Hour), cutover} {
			check, err := c.a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{
				CustomerID: m.customer, Entitlements: []string{"nmi:member"}, At: at,
			})
			require.NoError(t, err)
			require.Equal(t, !at.Before(cutover), check.Entitlements["nmi:member"])
		}
		readersAgreeWithCheck(t, c.a, m.customer, sub.ProductID, "nmi:member",
			cutover.Add(-time.Hour), cutover.Add(-time.Microsecond), cutover, cutover.Add(time.Microsecond))
	})

	t.Run("OR-J61-S45/a-redeclared-unread-import-keeps-its-open-grace", func(t *testing.T) {
		// Fay's active unread NMI schedule is re-sent unchanged in a later book;
		// provisional access holds in both A->B and B->A arrival orders with no
		// materialized grace rows.
		c := newClaimWorld(t)
		asOf1 := c.now.Add(-2 * claimDay).Truncate(time.Second)
		asOf2 := c.now.Add(-claimDay).Truncate(time.Second)
		histStart := asOf1.Add(-60 * claimDay)

		fay := c.schedule(t, histStart, asOf1.Add(5*claimDay))
		decl := c.subscription(fay, "sub-fay", nil)
		decl.StartedAt = &histStart
		decl.History = []billing.DeclaredAccessWindow{{StartsAt: histStart, EndsAt: asOf1}}

		fayRev := c.schedule(t, histStart, asOf1.Add(5*claimDay))
		declRev := c.subscription(fayRev, "sub-fay-rev", nil)
		declRev.StartedAt = &histStart
		declRev.History = []billing.DeclaredAccessWindow{{StartsAt: histStart, EndsAt: asOf1}}

		require.NoError(t, c.p.persist(t.Context()))

		// Order A -> B: asOf1 lands first, then asOf2 re-declares unchanged.
		res1, err := c.a.alpha.Merchant().Import(t.Context(), billing.DeclaredBilling{
			AsOf:          asOf1,
			DefaultPSP:    billing.PSPRef{Key: "nmi"},
			Subscriptions: []billing.DeclaredSubscription{decl},
		})
		require.NoError(t, err)
		require.Equal(t, []string{"sub-fay"}, res1.Imported, "%v", res1.Reasons)

		sub := onlySubscription(t, c.a.alpha, fay.customer).ID.UUID()
		grace1 := graceGrantsFor(t, c.a.world, fay.customer, sub)
		require.Len(t, grace1, 1)
		require.Nil(t, grace1[0].EndsAt)
		require.True(t, grace1[0].StartsAt.Equal(asOf1))
		require.True(t, entitled(t, c.a.alpha, fay.customer, "nmi:member"))

		res2, err := c.a.alpha.Merchant().Import(t.Context(), billing.DeclaredBilling{
			AsOf:          asOf2,
			DefaultPSP:    billing.PSPRef{Key: "nmi"},
			Subscriptions: []billing.DeclaredSubscription{decl},
		})
		require.NoError(t, err)
		require.Empty(t, res2.Blocked, "%v", res2.Reasons)

		grace2 := graceGrantsFor(t, c.a.world, fay.customer, sub)
		require.Len(t, grace2, 1, "re-declared unread import keeps derived open-ended grace")
		require.Equal(t, grace1[0].ID, grace2[0].ID)
		require.Nil(t, grace2[0].EndsAt)
		require.True(t, grace2[0].StartsAt.Equal(asOf1))
		require.True(t, entitled(t, c.a.alpha, fay.customer, "nmi:member"))
		midCheck, err := c.a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{
			CustomerID: fay.customer, Entitlements: []string{"nmi:member"}, At: asOf1.Add(12 * time.Hour),
		})
		require.NoError(t, err)
		require.True(t, midCheck.Entitlements["nmi:member"], "no gap between book_history and derived grace")

		// Order B -> A: asOf2 arrives first, then older active asOf1 arrives second.
		resRev1, err := c.a.alpha.Merchant().Import(t.Context(), billing.DeclaredBilling{
			AsOf:          asOf2,
			DefaultPSP:    billing.PSPRef{Key: "nmi"},
			Subscriptions: []billing.DeclaredSubscription{declRev},
		})
		require.NoError(t, err)
		require.Equal(t, []string{"sub-fay-rev"}, resRev1.Imported, "%v", resRev1.Reasons)

		resRev2, err := c.a.alpha.Merchant().Import(t.Context(), billing.DeclaredBilling{
			AsOf:          asOf1,
			DefaultPSP:    billing.PSPRef{Key: "nmi"},
			Subscriptions: []billing.DeclaredSubscription{declRev},
		})
		require.NoError(t, err)
		require.Empty(t, resRev2.Blocked, "%v", resRev2.Reasons)

		subRev := onlySubscription(t, c.a.alpha, fayRev.customer).ID.UUID()
		graceRev := graceGrantsFor(t, c.a.world, fayRev.customer, subRev)
		require.Len(t, graceRev, 1, "older active book anchors first_active_as_of via LEAST")
		require.Nil(t, graceRev[0].EndsAt)
		require.True(t, graceRev[0].StartsAt.Equal(asOf1))
		require.True(t, entitled(t, c.a.alpha, fayRev.customer, "nmi:member"))
		require.Zero(t, c.count(t, "product_access", "source_type = 'grace'"), "derived grace never materializes rows")
	})

	t.Run("OR-J61-S46/a-moved-schedule-keeps-the-new-subscriptions-grace", func(t *testing.T) {
		// Gus moves to a new NMI schedule; a later book ends the old one and re-sends the new one unchanged.
		c := newClaimWorld(t)
		asOf1 := c.now.Add(-2 * claimDay).Truncate(time.Second)
		movedAt := asOf1.Add(12 * time.Hour)
		asOf2 := c.now.Add(-claimDay).Truncate(time.Second)
		asOf3 := c.now.Add(-12 * time.Hour).Truncate(time.Second)
		histStart := asOf1.Add(-60 * claimDay)

		oldSch := c.schedule(t, histStart, asOf1.Add(5*claimDay))
		newSch := c.schedule(t, movedAt, asOf2.Add(5*claimDay))
		newSch.customer = oldSch.customer
		require.NoError(t, c.p.persist(t.Context()))

		oldDecl := c.subscription(oldSch, "sub-old", nil)
		oldDecl.StartedAt = &histStart
		oldDecl.History = []billing.DeclaredAccessWindow{{StartsAt: histStart, EndsAt: asOf1}}

		res1, err := c.a.alpha.Merchant().Import(t.Context(), billing.DeclaredBilling{
			AsOf:          asOf1,
			DefaultPSP:    billing.PSPRef{Key: "nmi"},
			Subscriptions: []billing.DeclaredSubscription{oldDecl},
		})
		require.NoError(t, err)
		require.Equal(t, []string{"sub-old"}, res1.Imported, "%v", res1.Reasons)

		newDecl := c.subscription(newSch, "sub-new", nil)
		newDecl.StartedAt = &movedAt
		newDecl.History = []billing.DeclaredAccessWindow{{StartsAt: movedAt, EndsAt: asOf2}}

		res2, err := c.a.alpha.Merchant().Import(t.Context(), billing.DeclaredBilling{
			AsOf:          asOf2,
			DefaultPSP:    billing.PSPRef{Key: "nmi"},
			Subscriptions: []billing.DeclaredSubscription{oldDecl, newDecl},
		})
		require.NoError(t, err)
		require.Empty(t, res2.Blocked, "%v", res2.Reasons)
		require.Contains(t, res2.Imported, "sub-new", "%v", res2.Reasons)

		var newSub uuid.UUID
		require.NoError(t, c.a.pool.QueryRow(t.Context(),
			"SELECT id FROM "+pgx.Identifier{c.a.schema, "subscriptions"}.Sanitize()+" WHERE merchant_id = $1 AND rail_subscription_id = $2",
			c.a.alpha.MerchantID().UUID(), newSch.schedule).Scan(&newSub))
		graceBefore := graceGrantsFor(t, c.a.world, oldSch.customer, newSub)
		require.Len(t, graceBefore, 1)
		require.Nil(t, graceBefore[0].EndsAt)
		require.True(t, graceBefore[0].StartsAt.Equal(asOf2))

		oldEnded := oldDecl
		oldEnded.End = &billing.DeclaredEnd{At: movedAt, EndReason: billing.EndReasonUser}
		res3, err := c.a.alpha.Merchant().Import(t.Context(), billing.DeclaredBilling{
			AsOf:          asOf3,
			DefaultPSP:    billing.PSPRef{Key: "nmi"},
			Subscriptions: []billing.DeclaredSubscription{oldEnded, newDecl},
		})
		require.NoError(t, err)
		require.Empty(t, res3.Blocked, "%v", res3.Reasons)

		graceAfter := graceGrantsFor(t, c.a.world, oldSch.customer, newSub)
		require.Len(t, graceAfter, 1, "re-sent new schedule keeps its derived open-ended grace")
		require.Equal(t, graceBefore[0].ID, graceAfter[0].ID)
		require.Nil(t, graceAfter[0].EndsAt)
		require.True(t, graceAfter[0].StartsAt.Equal(asOf2))
		require.True(t, entitled(t, c.a.alpha, oldSch.customer, "nmi:member"))
		require.Zero(t, c.count(t, "product_access", "source_type = 'grace'"), "derived grace never materializes rows")
	})

	t.Run("OR-J61-S42/a-verified-past-due-import-settles-provisional-grace-by-dunning-policy", func(t *testing.T) {
		suspendDunning := func(w *world) {
			m := cfgMerchant(w.cfg, "alpha")
			m.MerchantSettings.DunningPolicy = &billing.DunningPolicy{AccessDuringDunning: billing.DunningAccessSuspend}
			setCfgMerchant(&w.cfg, "alpha", m)
		}

		// Under access_during_dunning=suspend, a verified past_due NMI import
		// ends book grace at now (no open-ended grace) both on read and when
		// Converge heals an already-verified row carrying stale grace.
		c := newClaimWorld(t, suspendDunning)
		day := c.now.Truncate(claimDay)
		started, next := day.Add(-21*claimDay), day.Add(7*claimDay)
		m := c.schedule(t, started, next)
		c.p.core.AddScheduleSale(m.schedule, started)
		c.p.core.AddScheduleSale(m.schedule, started.Add(7*claimDay))
		decl := c.p.core.AddScheduleSale(m.schedule, started.Add(14*claimDay))
		c.p.core.EditSale(decl.TransactionID, func(s *nmimock.Sale) { s.Declined = "202" })
		c.p.core.SetDecline("4242", "202")

		res := c.post(t, billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{c.subscription(m, "sub-suspend-pd", nil)}})
		require.Equal(t, []string{"sub-suspend-pd"}, res.Imported, "%v", res.Reasons)
		sub := onlySubscription(t, c.a.alpha, m.customer).ID.UUID()
		require.True(t, entitled(t, c.a.alpha, m.customer, "nmi:member"), "book grace holds before read")

		fleet := c.readAll(t, m)
		settleBookReadJobs(t, fleet)
		settleOperations(t, fleet)
		require.Equal(t, "past_due", c.stored(t, m).Status)
		require.False(t, entitled(t, c.a.alpha, m.customer, "nmi:member"), "suspend dunning ends grace once verified past_due")
		require.Empty(t, graceGrantsFor(t, c.a.world, m.customer, sub))

		// Derived access cannot persist stale grace rows into product_access;
		// the schema rejects them and Converge keeps access suspended.
		staleStart := c.now.Add(-2 * claimDay)
		_, err := c.a.pool.Exec(t.Context(),
			"INSERT INTO "+pgx.Identifier{c.a.schema, "product_access"}.Sanitize()+
				" (merchant_id, customer_id, product_id, source_type, source_id, starts_at, ends_at)"+
				" VALUES ($1, $2, $3, 'grace', $4, $5, NULL)",
			c.a.alpha.MerchantID().UUID(), m.customer.UUID(), onlySubscriptionProduct(t, c).UUID(), sub.String(), staleStart)
		require.Error(t, err, "product_access schema rejects derived grace rows")

		database := internalengine.Graph(c.a.engine).Runtime.DB
		custID := m.customer.UUID()
		_, err = converge.NewConvergeEngine(database, c.a.clock).Converge(
			merchant.WithID(t.Context(), c.a.alpha.MerchantID()),
			converge.Scope{Merchant: c.a.alpha.MerchantID(), Customer: &custID},
		)
		require.NoError(t, err)
		require.False(t, entitled(t, c.a.alpha, m.customer, "nmi:member"), "converge keeps verified past_due sub suspended under suspend")
		require.Empty(t, graceGrantsFor(t, c.a.world, m.customer, sub))

		// Under default access_during_dunning=keep, a verified past_due NMI
		// import keeps open-ended dunning grace.
		cKeep := newClaimWorld(t)
		dayKeep := cKeep.now.Truncate(claimDay)
		startKeep, nextKeep := dayKeep.Add(-21*claimDay), dayKeep.Add(7*claimDay)
		mk := cKeep.schedule(t, startKeep, nextKeep)
		cKeep.p.core.AddScheduleSale(mk.schedule, startKeep)
		cKeep.p.core.AddScheduleSale(mk.schedule, startKeep.Add(7*claimDay))
		declKeep := cKeep.p.core.AddScheduleSale(mk.schedule, startKeep.Add(14*claimDay))
		cKeep.p.core.EditSale(declKeep.TransactionID, func(s *nmimock.Sale) { s.Declined = "202" })
		cKeep.p.core.SetDecline("4242", "202")

		resKeep := cKeep.post(t, billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{cKeep.subscription(mk, "sub-keep-pd", nil)}})
		require.Equal(t, []string{"sub-keep-pd"}, resKeep.Imported, "%v", resKeep.Reasons)
		subKeep := onlySubscription(t, cKeep.a.alpha, mk.customer).ID.UUID()

		fleetKeep := cKeep.readAll(t, mk)
		settleBookReadJobs(t, fleetKeep)
		settleOperations(t, fleetKeep)
		require.Equal(t, "past_due", cKeep.stored(t, mk).Status)
		require.True(t, entitled(t, cKeep.a.alpha, mk.customer, "nmi:member"), "keep dunning retains access while past_due")
		keepGrace := graceGrantsFor(t, cKeep.a.world, mk.customer, subKeep)
		require.Len(t, keepGrace, 1, "verified past_due under keep retains open-ended grace")
		require.Nil(t, keepGrace[0].EndsAt)
		require.Zero(t, cKeep.count(t, "subscription_changes", "subscription_id = $2 AND kind = 'access'", subKeep),
			"keep-policy dunning logs no access cut")
	})
}
