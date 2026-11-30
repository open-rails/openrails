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

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/ccbillmock"
	"github.com/open-rails/openrails/internal/nmimock"
)

// accessReport starts the merchant's access report, waits for its job to
// read every subscription holding access, and answers it with its lines.
func accessReport(t *testing.T, client *openrails.Client) (*billing.AccessReport, map[billing.SubscriptionID]billing.AccessReportLine) {
	t.Helper()
	started, err := client.StartAccessReport(t.Context())
	require.NoError(t, err)
	require.Equal(t, billing.AccessReportRunning, started.Status)
	var report *billing.AccessReport
	require.Eventually(t, func() bool {
		report, err = client.GetAccessReport(t.Context())
		return err == nil && report.Status != billing.AccessReportRunning
	}, 30*time.Second, 50*time.Millisecond, "the report's job reads every subscription")
	require.Equal(t, billing.AccessReportCompleted, report.Status, "%v", report.Failure)
	lines := map[billing.SubscriptionID]billing.AccessReportLine{}
	params := billing.AccessReportLineListParams{PageRequest: billing.PageRequest{Limit: 100}}
	for {
		page, err := client.ListAccessReportLines(t.Context(), params)
		require.NoError(t, err)
		for _, l := range page.Items {
			lines[l.SubscriptionID] = l
		}
		if page.Next == "" {
			return report, lines
		}
		params.Cursor = page.Next
	}
}

// verdictCount is how many lines the report counts under v.
func verdictCount(r *billing.AccessReport, v billing.AccessVerdict) int {
	for _, t := range r.Totals.Verdicts {
		if t.Verdict == v {
			return t.Count
		}
	}
	return 0
}

// jobsQuiet waits until no job is due or running: what the import and the
// fleet's start queued has run.
func jobsQuiet(t *testing.T, fleet *river.Client[pgx.Tx]) {
	t.Helper()
	require.Eventually(t, func() bool {
		jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().States(rivertype.JobStateAvailable, rivertype.JobStatePending,
			rivertype.JobStateRetryable, rivertype.JobStateRunning))
		return err == nil && len(jobs.Jobs) == 0
	}, 30*time.Second, 50*time.Millisecond, "the fleet settles")
}

// rowImage is what a report must leave of a subscription: its state, its
// paid period and its end.
type rowImage struct {
	status     string
	periodE    *time.Time
	endedAt    *time.Time
	cancelType *string
}

// rowImages are the merchant's subscriptions as a report must leave them,
// and each one's row version.
func rowImages(t *testing.T, w *world, mid uuid.UUID) (map[uuid.UUID]rowImage, map[uuid.UUID]int64) {
	t.Helper()
	rows, err := w.pool.Query(t.Context(), "SELECT id, status, current_period_ends_at, ended_at, cancel_type, row_version FROM "+pgx.Identifier{w.schema, "subscriptions"}.Sanitize()+
		" WHERE merchant_id = $1", mid)
	require.NoError(t, err)
	defer rows.Close()
	out, versions := map[uuid.UUID]rowImage{}, map[uuid.UUID]int64{}
	for rows.Next() {
		var id uuid.UUID
		var r rowImage
		var version int64
		require.NoError(t, rows.Scan(&id, &r.status, &r.periodE, &r.endedAt, &r.cancelType, &version))
		out[id], versions[id] = r, version
	}
	require.NoError(t, rows.Err())
	return out, versions
}

func TestAccessReport(t *testing.T) {
	t.Run("OR-J54-S01/an-access-report-sorts-nmi-subscriptions-by-nmis-record-changes-nothing-and-its-proposals-apply-through-pending-actions", func(t *testing.T) {
		c := newClaimWorld(t)
		now := c.now
		// current: NMI's schedule is live and next charges in four days, as
		// the book says.
		current := c.schedule(t, now.Add(-3*claimDay), now.Add(4*claimDay))
		// ended: the book's live member whose schedule NMI no longer holds.
		gone := c.schedule(t, now.Add(-3*claimDay), now.Add(4*claimDay))
		// conflict: NMI next charges tomorrow; the book says paid four days on.
		early := c.schedule(t, now.Add(-3*claimDay), now.Add(claimDay))
		// runway: canceled by its member, the book keeping access 200 days on
		// though nothing was paid since the sale 20 days ago.
		runway := c.schedule(t, now.Add(-20*claimDay), now.Add(-13*claimDay))
		for _, m := range []claimed{current, gone, early} {
			c.importBook(t, c.liveBook(m, m.start.Add(7*claimDay)))
		}
		end, decided := now.Add(200*claimDay), now.Add(-10*claimDay)
		book := c.liveBook(runway, end)
		book.Subscriptions[0].End = &billing.DeclaredEnd{At: end, Reason: billing.EndUserCanceled, CanceledAt: &decided}
		res := c.importBook(t, book)
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		// unheld: the book names a schedule NMI never held under this key.
		unheld := claimed{customer: billing.CustomerID(uuid.New()), schedule: "unheld-" + uuid.NewString()[:8], vault: c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"}), start: now.Add(-3 * claimDay)}
		paid := unheld.start.Add(7 * claimDay)
		vault := c.p.core.Vault(unheld.vault)
		res = c.importBook(t, billing.DeclaredBilling{AsOf: now, DefaultPSP: billing.PSPRef{Key: "nmi"},
			Customers: []billing.DeclaredCustomer{{Customer: unheld.customer}},
			PaymentMethods: []billing.DeclaredPaymentMethod{{Customer: unheld.customer, Rail: "nmi", RailCustomerRef: unheld.vault, RailMethodRef: vault.BillingID, CreatedAt: unheld.start,
				Card: &billing.CardDetails{Brand: ptr("visa"), Last4: ptr("4242")}}},
			Subscriptions: []billing.DeclaredSubscription{{SourceID: "legacy-" + unheld.schedule, Customer: unheld.customer, Price: c.price, Rail: "nmi", RailSubscriptionID: unheld.schedule,
				StartedAt: unheld.start, PaidThrough: &paid, PaymentMethod: &billing.PaymentMethodRef{Rail: "nmi", RailCustomerRef: unheld.vault, RailMethodRef: vault.BillingID},
				AcceptedSchedule: c.weekly(unheld)}},
			Transactions: []billing.DeclaredTransaction{{RailSubscriptionID: unheld.schedule, TransactionID: unheld.schedule + "-sale", Type: "sale", Success: true,
				Amount: 10_000_000, Currency: "USD", OccurredAt: unheld.start}},
		})
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		c.p.core.DeleteSchedule(gone.schedule)
		c.p.core.DeleteSchedule(runway.schedule)
		require.NoError(t, c.p.persist(t.Context()))
		subs := map[string]billing.Subscription{}
		for name, m := range map[string]claimed{"current": current, "gone": gone, "early": early, "runway": runway, "unheld": unheld} {
			subs[name] = onlySubscription(t, c.a.alpha, m.customer)
		}
		require.Equal(t, billing.SubscriptionCanceled, subs["runway"].Status)
		require.True(t, entitled(t, c.a.alpha, runway.customer, "nmi:member"), "its runway holds access until its end")

		fleet := quietFleet(t, c.a.world)
		catchUpsSettled(t, fleet)
		jobsQuiet(t, fleet)
		mid := c.a.alpha.MerchantID().UUID()
		before, versions := rowImages(t, c.a.world, mid)
		intents := c.count(t, "provider_intents", "true")
		sales := len(c.p.core.Sales())

		report, lines := accessReport(t, c.a.alpha)
		require.Equal(t, 5, report.Lines, "every subscription holding access is read")
		line := func(name string) billing.AccessReportLine {
			l, ok := lines[subs[name].ID]
			require.True(t, ok, "%s is in the report", name)
			return l
		}
		l := line("current")
		require.Equal(t, billing.AccessCurrent, l.Verdict, l.Reason)
		require.Equal(t, billing.AccessSourceNMISchedule, l.Provider.Source)
		require.Equal(t, billing.AccessProviderLive, l.Provider.Status)
		require.Equal(t, current.schedule, *l.Provider.ObjectID, "it names the provider's object")
		require.NotNil(t, l.Provider.ReadAt, "and when it read it")
		require.True(t, l.Provider.NextChargeAt.Equal(now.Add(4*claimDay)))
		require.Nil(t, l.Change)
		require.Nil(t, l.Proposal)

		l = line("gone")
		require.Equal(t, billing.AccessEnded, l.Verdict, l.Reason)
		require.Equal(t, billing.AccessProviderEnded, l.Provider.Status)
		require.Equal(t, billing.AccessChangeEnd, *l.Change, "a live subscription its provider ended is proposed to end")
		require.True(t, l.AccessEndsAt.Equal(*subs["gone"].CurrentPeriodEndsAt), "its access running to what was paid")
		require.NotNil(t, l.Proposal)

		l = line("early")
		require.Equal(t, billing.AccessConflict, l.Verdict, l.Reason)
		require.Equal(t, billing.AccessChangeShorten, *l.Change, "NMI's record wins")
		require.True(t, l.Provider.PaidThrough.Equal(now.Add(claimDay)), "paid through NMI's next charge: %s", l.Provider.PaidThrough)
		require.True(t, l.AccessEndsAt.Equal(now.Add(claimDay)))
		require.True(t, l.Recorded.AccessThrough.Equal(now.Add(4*claimDay)), "beside what the book said")

		l = line("runway")
		require.Equal(t, billing.AccessEnded, l.Verdict, l.Reason)
		require.Equal(t, billing.AccessChangeShorten, *l.Change, "no payment covers the runway the book kept")
		require.True(t, l.Recorded.AccessThrough.Equal(end))
		require.False(t, l.AccessEndsAt.After(now.Add(time.Minute)), "its access would end at once: %s", l.AccessEndsAt)

		l = line("unheld")
		require.Equal(t, billing.AccessUnread, l.Verdict, "E_NOT_FOUND is no evidence that NMI ended it: %s", l.Reason)
		require.Contains(t, l.Reason, "proves nothing")
		require.Nil(t, l.Change)
		require.Nil(t, l.Proposal)

		require.Equal(t, 1, verdictCount(report, billing.AccessCurrent))
		require.Equal(t, 1, verdictCount(report, billing.AccessUnread))
		require.Equal(t, 2, verdictCount(report, billing.AccessEnded))
		require.Equal(t, 1, verdictCount(report, billing.AccessConflict))
		require.Len(t, report.Totals.ConfirmedMRR, 1)
		require.Equal(t, subs["current"].MRR.Amount, report.Totals.ConfirmedMRR[0].Amount, "only the current subscription's MRR is confirmed")
		require.Equal(t, 1, report.Totals.Ends)
		require.Equal(t, 2, report.Totals.Shortened)
		require.Equal(t, 1, report.Totals.AccessLostNow)
		require.Len(t, report.PSPs, 1)
		require.Nil(t, report.PSPs[0].Unread)

		// Nor does any other plane act on NMI's E_NOT_FOUND for the unheld.
		images, moved := rowImages(t, c.a.world, mid)
		require.Equal(t, before, images, "the report changes no subscription")
		for name, sub := range subs {
			if moved[sub.ID.UUID()] != versions[sub.ID.UUID()] {
				t.Logf("%s's row moved from version %d to %d during the report", name, versions[sub.ID.UUID()], moved[sub.ID.UUID()])
			}
		}
		require.Equal(t, intents, c.count(t, "provider_intents", "true"), "and queues no provider write")
		require.Len(t, c.p.core.Sales(), sales, "nor charges anyone")
		require.True(t, c.p.core.ScheduleLive(current.schedule))
		require.True(t, c.p.core.ScheduleLive(early.schedule))

		// Its proposals are the pending actions' to decide.
		ids := []billing.FindingID{*line("gone").Proposal, *line("early").Proposal, *line("runway").Proposal}
		open, err := c.a.alpha.ListProposals(t.Context(), billing.ProposalListParams{Source: billing.ProposalSourceVerification, PageRequest: billing.PageRequest{Limit: 100}})
		require.NoError(t, err)
		require.Len(t, open.Items, 4, "the report's three, and the unheld member's note")
		for _, f := range open.Items {
			if f.Type == "pull.subscription.provider_absent" {
				require.Equal(t, "subscription:"+subs["unheld"].ID.UUID().String(), f.SubjectKey, "NMI holds no such schedule: the merchant is told, nothing is proposed")
				require.Nil(t, f.Recommendation)
			}
		}
		held, err := c.a.alpha.ApprovePendingActions(t.Context(), billing.PendingActionDecisionParams{Proposals: ids, Reason: "access report"})
		require.NoError(t, err)
		for _, r := range held.Proposals {
			require.Equal(t, billing.ProposalHeld, r.Outcome, "disarmed destructive actions hold an end of access")
		}
		require.True(t, entitled(t, c.a.alpha, runway.customer, "nmi:member"), "a held change ends no access")

		armDestructive(t, c.a, true)
		approved, err := c.a.alpha.ApprovePendingActions(t.Context(), billing.PendingActionDecisionParams{Proposals: ids, Reason: "access report"})
		require.NoError(t, err)
		require.Len(t, approved.Proposals, 3)
		for _, r := range approved.Proposals {
			require.Equal(t, billing.ProposalApproved, r.Outcome, "%+v", r.Error)
		}
		after := onlySubscription(t, c.a.alpha, gone.customer)
		require.Equal(t, billing.SubscriptionCanceled, after.Status, "its provider ended it")
		require.True(t, after.EndedAt.Equal(*subs["gone"].CurrentPeriodEndsAt), "with the time paid for: %s", after.EndedAt)
		require.True(t, entitled(t, c.a.alpha, gone.customer, "nmi:member"))
		after = onlySubscription(t, c.a.alpha, early.customer)
		require.Equal(t, billing.SubscriptionActive, after.Status)
		require.True(t, after.CurrentPeriodEndsAt.Equal(now.Add(claimDay)), "paid through NMI's next charge: %s", after.CurrentPeriodEndsAt)
		after = onlySubscription(t, c.a.alpha, runway.customer)
		require.Equal(t, billing.SubscriptionCanceled, after.Status)
		require.False(t, after.EndedAt.After(c.a.clock.Now()), "the runway no payment covered is gone: %s", after.EndedAt)
		require.False(t, entitled(t, c.a.alpha, runway.customer, "nmi:member"))
		require.Zero(t, c.count(t, "provider_intents", "intent_type = 'nmi_delete_subscription'"), "an end NMI already made sends NMI nothing")

		// Read again, nothing is left to change.
		report, lines = accessReport(t, c.a.alpha)
		require.Zero(t, report.Totals.Ends+report.Totals.Shortened)
		require.Equal(t, billing.AccessCurrent, lines[subs["early"].ID].Verdict, lines[subs["early"].ID].Reason)
		require.Equal(t, billing.AccessUnread, lines[subs["unheld"].ID].Verdict)
		require.NotEqual(t, billing.SubscriptionCanceled, onlySubscription(t, c.a.alpha, unheld.customer).Status, "nothing ended what NMI never held")
		require.True(t, entitled(t, c.a.alpha, unheld.customer, "nmi:member"), "nor its access")
	})

	t.Run("OR-J54-S02/a-psp-without-credentials-is-unread-until-they-are-armed", func(t *testing.T) {
		a, p := newNMIWorld(t, unconnectedNMI)
		b := importNMIBook(t, a, p, 10*24*time.Hour)
		fleet := quietFleet(t, a.world)
		report, lines := accessReport(t, a.alpha)
		l := lines[b.subs[0]]
		require.Equal(t, billing.AccessUnread, l.Verdict)
		require.Contains(t, l.Reason, "unknown: no provider read")
		require.Nil(t, l.Provider.ReadAt, "nothing was read")
		require.Nil(t, l.Proposal, "nor is anything guessed")
		require.Len(t, report.PSPs, 1)
		require.NotNil(t, report.PSPs[0].Unread, "the PSP says why")
		require.Contains(t, *report.PSPs[0].Unread, "unknown: no provider read")
		require.Empty(t, report.Totals.ConfirmedMRR)
		require.Len(t, report.Totals.UnconfirmedMRR, 1, "its MRR is unconfirmed")

		fleet = connectNMI(t, a, fleet)
		catchUpsSettled(t, fleet)
		report, lines = accessReport(t, a.alpha)
		l = lines[b.subs[0]]
		require.Equal(t, billing.AccessCurrent, l.Verdict, l.Reason)
		require.Equal(t, b.schedules[0], *l.Provider.ObjectID)
		require.True(t, l.Provider.NextChargeAt.Equal(b.dues[0]))
		require.Nil(t, report.PSPs[0].Unread)
		require.Len(t, report.Totals.ConfirmedMRR, 1, "once read, NMI confirms it")
		require.Empty(t, report.Totals.UnconfirmedMRR)
	})

	t.Run("OR-J54-S03/an-access-report-reads-each-ccbill-member-by-its-status", func(t *testing.T) {
		dataLink := ccbillmock.New()
		t.Cleanup(dataLink.Close)
		w := newWorld(t, func(w *world) { declareCCBill(w, dataLink.URL()) })
		now := w.clock.Now().Truncate(time.Second)
		dataLink.SetClock(w.clock.Now)
		price := ccbillMemberPrice(t, w.alpha)
		land := importLegacyCCBill(t, w.alpha, now)
		rebill, expires, lapsed := now.Add(10*claimDay), now.Add(10*claimDay), now.Add(-2*claimDay)
		members := map[string]billing.CustomerID{}
		member := func(name, ref string, paid time.Time) {
			members[name] = billing.CustomerID(uuid.New())
			land(legacyCCBillMember(members[name], price, ref, ref+"-sale", paid))
		}
		// rebilling (2), not rebilling with time left (1), lapsed two days
		// ago though the book says paid 20 days on, and unknown at CCBill.
		dataLink.AddMember(ccbillmock.Member{SubscriptionID: "0101", Signup: now.Add(-20 * claimDay), Rebill: &rebill})
		member("rebilling", "0101", rebill)
		dataLink.AddMember(ccbillmock.Member{SubscriptionID: "0102", Signup: now.Add(-20 * claimDay), Expiry: &expires})
		member("ending", "0102", expires)
		dataLink.AddMember(ccbillmock.Member{SubscriptionID: "0103", Signup: now.Add(-40 * claimDay), Expiry: &lapsed})
		member("lapsed", "0103", now.Add(20*claimDay))
		member("unknown", "0104", now.Add(5*claimDay))

		fleet := quietFleet(t, w)
		catchUpsSettled(t, fleet)
		report, lines := accessReport(t, w.alpha)
		verdict := func(name string) billing.AccessReportLine {
			return lines[onlySubscription(t, w.alpha, members[name]).ID]
		}
		l := verdict("rebilling")
		require.Equal(t, billing.AccessCurrent, l.Verdict, l.Reason)
		require.Equal(t, billing.AccessSourceCCBillStatus, l.Provider.Source)
		require.Equal(t, "2", *l.Provider.RawStatus)
		l = verdict("ending")
		require.Equal(t, billing.AccessCurrent, l.Verdict, "status 1 with its date ahead: %s", l.Reason)
		require.Equal(t, "1", *l.Provider.RawStatus)
		l = verdict("lapsed")
		require.Equal(t, billing.AccessEnded, l.Verdict, l.Reason)
		require.Equal(t, billing.AccessChangeShorten, *l.Change, "CCBill's paid-through wins")
		require.True(t, l.Provider.PaidThrough.Equal(lapsed), "%s", l.Provider.PaidThrough)
		require.NotNil(t, l.Proposal)
		l = verdict("unknown")
		require.Equal(t, billing.AccessUnread, l.Verdict, "a read CCBill answers with no record decides nothing: %s", l.Reason)
		require.Nil(t, l.Proposal)
		require.Equal(t, 2, verdictCount(report, billing.AccessCurrent))
		require.Equal(t, 1, report.Totals.AccessLostNow)
		require.Empty(t, dataLink.Mutations(), "the report cancels nothing at CCBill")
		require.Empty(t, dataLink.Unexpected())
	})
}
