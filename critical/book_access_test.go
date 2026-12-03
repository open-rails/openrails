//go:build integration

package critical_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/ccbillmock"
	"github.com/open-rails/openrails/internal/integrations/ccbill"
)

// Access a book supplied a provider-owned subscription is provisional: the
// first read that dates its paid-through ends what runs past it there (a
// live one keeps its renewal grace), keeps the book's end beside it, logs
// it and lists it on one informational finding of the read batch. A comp,
// and access a read cannot date, stay as they were.

// bookWindow is the access a book supplied a subscription, as it now stands.
type bookWindow struct {
	ID                 uuid.UUID
	EndsAt, GrantedEnd *time.Time
	Provisional        bool
}

// bookWindowOf is an ended subscription's one live window: the grace its
// import opened.
func bookWindowOf(t *testing.T, w *world, subscription uuid.UUID) bookWindow {
	t.Helper()
	var b bookWindow
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT id, ends_at, granted_ends_at, provisional FROM "+pgx.Identifier{w.schema, "product_access"}.Sanitize()+
		" WHERE merchant_id = $1 AND source_type = 'grace' AND source_id = $2 AND deleted_at IS NULL AND revoked_at IS NULL",
		w.alpha.MerchantID().UUID(), subscription.String()).Scan(&b.ID, &b.EndsAt, &b.GrantedEnd, &b.Provisional))
	return b
}

// endedAt is when the subscription ends as recorded.
func endedAt(t *testing.T, w *world, subscription uuid.UUID) time.Time {
	t.Helper()
	var at *time.Time
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT ended_at FROM "+pgx.Identifier{w.schema, "subscriptions"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
		w.alpha.MerchantID().UUID(), subscription).Scan(&at))
	require.NotNil(t, at)
	return *at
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
		got, err := w.alpha.Access().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{entitlement}, At: check.at})
		require.NoError(t, err)
		require.Equal(t, check.want, got.Entitlements[entitlement], "%s at %s (end %s)", entitlement, check.at, end)
	}
}

// shortenedRecords are the records of the read batches' findings of
// shortened access, each window once.
func shortenedRecords(t *testing.T, w *world) []string {
	t.Helper()
	page, err := invoke[*billing.ListPage[billing.Finding]](t.Context(), w.alpha, "ListFindings", billing.FindingListParams{Type: "import.access.shortened", Status: "auto_fixed"})
	require.NoError(t, err)
	var keys []string
	for _, f := range page.Items {
		require.Equal(t, billing.FindingClassInfo, f.Class, "an informational finding, out of the bell")
		subjects, err := invoke[*billing.ListPage[billing.FindingSubject]](t.Context(), w.alpha, "ListFindingSubjects", f.ID, billing.FindingSubjectListParams{IncludeCleared: true})
		require.NoError(t, err)
		for _, s := range subjects.Items {
			keys = append(keys, s.SubjectKey)
		}
	}
	return keys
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
			c.subscription(ann, "sub-ann", &billing.DeclaredEnd{At: bookEnd, CanceledAt: &canceled, CancelType: billing.CancelTypeUser})}})
		require.Equal(t, []string{"sub-ann"}, res.Imported, "%v", res.Reasons)
		sub := onlySubscription(t, c.a.alpha, ann.customer).ID.UUID()
		c.accessUntil(t, ann, bookEnd)
		require.True(t, bookWindowOf(t, c.a.world, sub).Provisional, "the book's access waits for a read")
		require.True(t, bookEnd.Equal(endedAt(t, c.a.world, sub)), "the book ends the subscription")
		// The setup's provider price is a catalog change, the only
		// destructive action so far.
		require.Equal(t, 1, c.count(t, "destructive_actions", "kind = 'catalog_change'"))
		actionsBeforeRead := c.count(t, "destructive_actions", "true")
		fleet := quietFleet(t, c.a.world)
		reads := func() {
			require.Eventually(t, func() bool {
				wakeJobs(t, fleet, "openrails.psp_reads")
				return c.stored(t, ann).Read != nil && c.count(t, "psp_reads", "reasons <> '{unverified}'") == 0
			}, 3*time.Minute, 100*time.Millisecond, "a read of NMI settles Ann's subscription")
		}
		reads()
		c.accessUntil(t, ann, paid)
		window := bookWindowOf(t, c.a.world, sub)
		require.NotNil(t, window.EndsAt)
		require.True(t, paid.Equal(*window.EndsAt), "it ends at NMI's paid-through: %s, want %s", window.EndsAt, paid)
		require.NotNil(t, window.GrantedEnd)
		require.True(t, bookEnd.Equal(*window.GrantedEnd), "the book's end is kept beside it")
		require.False(t, window.Provisional, "the read settled it")
		require.True(t, paid.Equal(endedAt(t, c.a.world, sub)), "the subscription ends there too")
		require.True(t, paid.Equal(churnAt(t, c.a.world, ann.customer)), "its churn is dated at the paid-through, not the book's end")
		kinds := c.movementKinds(t, ann.customer)
		require.Equal(t, []string{"churn", "new"}, kindsOf(kinds))
		require.Equal(t, 1, c.count(t, "subscription_changes", "subscription_id = $2 AND kind = 'access' AND decision = 'provider_paid_through' AND from_grace_ends_at = $3 AND to_grace_ends_at = $4",
			sub, bookEnd, paid), "the subscription's change log records it")
		require.Equal(t, []string{"access:" + window.ID.String()}, shortenedRecords(t, c.a.world), "one finding of the read batch lists the window")
		require.Equal(t, 1, c.count(t, "operator_findings", "finding_type = 'import.access.shortened' AND alert_pending_at IS NULL"), "it never alerts")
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
		require.Len(t, shortenedRecords(t, c.a.world), 1)
		require.Equal(t, actionsBeforeRead, c.count(t, "destructive_actions", "true"), "rechecking settled access adds no destructive action")
	})

	t.Run("OR-J61-S31/an-imported-cancel-a-read-cannot-date-keeps-its-books-end", func(t *testing.T) {
		c := newClaimWorld(t)
		// NMI holds Bea's deleted schedule and no charge of it.
		bea := c.schedule(t, c.now.Add(-20*claimDay), c.now.Add(-6*claimDay))
		c.p.core.DeleteSchedule(bea.schedule)
		bookEnd := c.now.Add(200 * claimDay).Truncate(time.Second)
		res := c.post(t, billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{
			c.subscription(bea, "sub-bea", &billing.DeclaredEnd{At: bookEnd, CancelType: billing.CancelTypeUser})}})
		require.Equal(t, []string{"sub-bea"}, res.Imported, "%v", res.Reasons)
		sub := onlySubscription(t, c.a.alpha, bea.customer).ID.UUID()

		c.readAll(t, bea)
		c.accessUntil(t, bea, bookEnd)
		window := bookWindowOf(t, c.a.world, sub)
		require.NotNil(t, window.EndsAt)
		require.True(t, bookEnd.Equal(*window.EndsAt), "the book's end stands")
		require.True(t, window.Provisional, "a later read that dates it may still settle it")
		require.Zero(t, c.count(t, "subscription_changes", "subscription_id = $2 AND kind = 'access'", sub))
		require.Empty(t, shortenedRecords(t, c.a.world))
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
			Subscriptions: []billing.DeclaredSubscription{c.subscription(cal, "sub-cal", &billing.DeclaredEnd{At: bookEnd, CancelType: billing.CancelTypeUser})},
			AdminGrants:   []billing.DeclaredAdminGrant{{Customer: cal.customer, Product: onlySubscriptionProduct(t, c), SourceID: "comp-cal", StartsAt: c.now.Add(-claimDay), EndsAt: &compEnd}}})
		require.ElementsMatch(t, []string{"comp-cal", "sub-cal"}, res.Imported, "%v", res.Reasons)
		sub := onlySubscription(t, c.a.alpha, cal.customer).ID.UUID()

		c.readAll(t, cal)
		window := bookWindowOf(t, c.a.world, sub)
		require.NotNil(t, window.EndsAt)
		require.True(t, paid.Equal(*window.EndsAt), "the book's window ends at the paid-through")
		var grantEnd *time.Time
		var grants int
		require.NoError(t, c.a.pool.QueryRow(t.Context(), "SELECT count(*), max(ends_at) FROM "+pgx.Identifier{c.a.schema, "product_access"}.Sanitize()+
			" WHERE merchant_id = $1 AND customer_id = $2 AND source_type = 'grant' AND revoked_at IS NULL AND deleted_at IS NULL",
			c.a.alpha.MerchantID().UUID(), cal.customer.UUID()).Scan(&grants, &grantEnd))
		require.Equal(t, 1, grants)
		require.NotNil(t, grantEnd)
		require.True(t, compEnd.Equal(*grantEnd), "the comp keeps its end")
		c.accessUntil(t, cal, compEnd)
		require.Equal(t, []string{"access:" + window.ID.String()}, shortenedRecords(t, c.a.world), "only the book's window is listed")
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
			got, err := c.a.alpha.Access().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: dee.customer, Entitlements: []string{"nmi:member"}, At: at})
			require.NoError(t, err)
			require.True(t, got.Entitlements["nmi:member"], "entitled at %s", at)
		}
		require.Zero(t, c.count(t, "subscription_changes", "subscription_id = $2 AND kind = 'access'", sub), "a live member's access is not cut at its paid-through")
		require.Empty(t, shortenedRecords(t, c.a.world))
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
			End: &billing.DeclaredEnd{At: bookEnd, CancelType: billing.CancelTypeUser}}
		importCCBillBook(t, w.alpha, now, row)
		dataLink.AddSignup(ccbillmock.Signup{SubscriptionID: ref, Username: "member601", Email: "member601@critical.invalid", At: now.Add(-55 * ccbillDay),
			Initial: "19.00", InitialDays: 30, Recurring: "19.00", RecurringDays: 30})
		dataLink.AddCancellation(ccbillmock.Cancellation{SubscriptionID: ref, At: now.Add(-25 * ccbillDay), Expires: expires})
		sub := ccbillSubscription(t, w, ref).id
		accessAt(t, w, customer, "ccbill:member", bookEnd, false)
		require.True(t, bookEnd.Equal(endedAt(t, w, sub)), "the book ends the subscription")

		fleet := recoveryFleet(t, w)
		require.Eventually(t, func() bool {
			jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.ccbill_history").States(rivertype.JobStateCompleted))
			require.NoError(t, err)
			return len(jobs.Jobs) == 1
		}, 3*time.Minute, 100*time.Millisecond, "DataLink's history is read back")

		paid := ccbill.DayEnd(expires)
		accessAt(t, w, customer, "ccbill:member", paid, false)
		window := bookWindowOf(t, w, sub)
		require.NotNil(t, window.EndsAt)
		require.True(t, paid.Equal(*window.EndsAt), "it ends at CCBill's expiry: %s, want %s", window.EndsAt, paid)
		require.True(t, bookEnd.Equal(*window.GrantedEnd), "the book's end is kept beside it")
		require.Equal(t, 1, recoveryCount(t, w, "subscription_changes", "subscription_id = $2 AND kind = 'access' AND from_grace_ends_at = $3 AND to_grace_ends_at = $4", sub, bookEnd, paid))
		require.Equal(t, []string{"access:" + window.ID.String()}, shortenedRecords(t, w))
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
}
