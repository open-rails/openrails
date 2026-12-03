//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/findings"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/reconcile"
	riverjobs "github.com/open-rails/openrails/internal/river"
	"github.com/open-rails/openrails/internal/stripemock"
)

// A finding is one cause: the records it affects are listed behind it, the
// bell counts findings, and an episode alerts once.
func TestFindingIncidents(t *testing.T) {
	t.Run("OR-J06-S11/one-unmapped-price-with-many-subscriptions-is-one-finding-and-one-alert", func(t *testing.T) {
		tw := newTrailWorld(t, "stripe")
		tw.stripe.AddProduct("prod_gold", "Gold")
		tw.stripe.AddPrice(stripemock.Price{ID: "price_gold", Product: "prod_gold", Amount: 1500, Interval: "month"})
		start := tw.clock.Now().Add(-time.Hour)
		var subs []string
		for _, user := range []struct{ id, email string }{{tw.alice.ID, tw.alice.Email}, {tw.bob.ID, tw.bob.Email}} {
			customer := tw.stripe.AddCustomer(user.email, "Member", nil)
			for range 2 {
				sub := tw.stripe.AddSubscription(customer, "pm_"+user.id, "price_gold", 1500, start, start.AddDate(0, 1, 0))
				tw.stripe.TagSubscription(sub, "user_id", user.id, start)
				subs = append(subs, sub)
			}
		}
		for _, sub := range subs {
			tw.invoicePaid(t, sub)
		}
		completedOnce(t, tw.fleet, kindConverge)

		page, err := invoke[*billing.ListPage[billing.Finding]](t.Context(), tw.alpha, "ListFindings", billing.FindingListParams{Type: "catalog.price.unmapped"})
		require.NoError(t, err)
		require.Len(t, page.Items, 1, "one finding for the one unmapped price")
		finding := page.Items[0]
		require.Equal(t, "price.unmapped:"+tw.psp(t, "stripe").UUID().String()+":price_gold", finding.CauseKey)
		records := findingRecords(t, tw.alpha, finding.ID)
		for _, sub := range subs {
			require.Contains(t, records, "subscription:"+sub, "each waiting subscription is a record of the price's finding")
		}
		unlinked, err := invoke[*billing.ListPage[billing.Finding]](t.Context(), tw.alpha, "ListFindings", billing.FindingListParams{Type: "life.customer.unlinked"})
		require.NoError(t, err)
		require.Empty(t, unlinked.Items, "the unmapped price is the one cause")

		database := incidentDB(t, tw.world)
		sweepAlerts(t, tw.world, database)
		sweepAlerts(t, tw.world, database)
		require.Equal(t, 1, fleetFindingAlerts(t, tw.fleet, finding.ID), "one alert for the cause, however many subscriptions wait on it")
	})

	t.Run("OR-J06-S12/an-ended-subscription-raises-nothing-and-leaves-its-finding", func(t *testing.T) {
		tw := newTrailWorld(t, "stripe")
		tw.stripe.AddProduct("prod_gold", "Gold")
		tw.stripe.AddPrice(stripemock.Price{ID: "price_gold", Product: "prod_gold", Amount: 1500, Interval: "month"})
		start := tw.clock.Now().Add(-time.Hour)
		customer := tw.stripe.AddCustomer(tw.alice.Email, "Alice", nil)
		live := tw.stripe.AddSubscription(customer, "pm_alice", "price_gold", 1500, start, start.AddDate(0, 1, 0))
		tw.stripe.TagSubscription(live, "user_id", tw.alice.ID, start)
		ended := tw.stripe.AddSubscription(customer, "pm_alice", "price_gold", 1500, start, start.AddDate(0, 1, 0))
		tw.stripe.TagSubscription(ended, "user_id", tw.alice.ID, start)
		tw.invoicePaid(t, live)
		tw.invoicePaid(t, ended)
		completedOnce(t, tw.fleet, kindConverge)
		finding := tw.findings(t, "catalog.price.unmapped")["price_gold"]
		require.Contains(t, findingRecords(t, tw.alpha, finding.ID), "subscription:"+ended)

		tw.send(t, "customer.subscription.deleted", tw.stripe.EndSubscription(ended, "cancellation_requested"))
		completedOnce(t, tw.fleet, kindConverge)
		records := findingRecords(t, tw.alpha, finding.ID)
		require.NotContains(t, records, "subscription:"+ended, "an ended subscription leaves its cause's finding")
		require.Contains(t, records, "subscription:"+live)
		for _, kind := range []string{"catalog.price.unmapped", "life.customer.unlinked", "life.subscription.unattributed"} {
			page, err := invoke[*billing.ListPage[billing.Finding]](t.Context(), tw.alpha, "ListFindings", billing.FindingListParams{Type: kind})
			require.NoError(t, err)
			for _, f := range page.Items {
				require.NotContains(t, findingRecords(t, tw.alpha, f.ID), "subscription:"+ended, "an ended subscription raises nothing")
			}
		}
	})

	t.Run("OR-J06-S13/a-reopened-finding-alerts-again", func(t *testing.T) {
		a := newAuthorityWorld(t)
		fleet := hostFleet(t, a.world)
		database := incidentDB(t, a.world)
		subscription := uuid.NewString()
		raise(t, a.world, database, findings.Observation{FindingType: "life.due_pass.refused", SubjectKey: subscription})
		id := onlyFinding(t, a.world, "life.due_pass.refused").ID
		sweepAlerts(t, a.world, database)
		sweepAlerts(t, a.world, database)
		require.Equal(t, 1, fleetFindingAlerts(t, fleet, id))

		clearRecord(t, a.world, database, "life.due_pass.refused", subscription)
		closed, err := invoke[*billing.Finding](t.Context(), a.alpha, "GetFinding", id)
		require.NoError(t, err)
		require.NotNil(t, closed.ResolvedAt, "its last record cleared: the finding closed")

		raise(t, a.world, database, findings.Observation{FindingType: "life.due_pass.refused", SubjectKey: subscription})
		reopened, err := invoke[*billing.Finding](t.Context(), a.alpha, "GetFinding", id)
		require.NoError(t, err)
		require.EqualValues(t, 2, reopened.Episode, "seen again, it opens a new episode")
		sweepAlerts(t, a.world, database)
		require.Equal(t, 2, fleetFindingAlerts(t, fleet, id), "a reopened finding alerts again")
	})

	t.Run("OR-J06-S14/a-flapping-threshold-does-not-re-email", func(t *testing.T) {
		a := newAuthorityWorld(t)
		fleet := hostFleet(t, a.world)
		database := incidentDB(t, a.world)
		subject := "psp:psp_" + uuid.NewString() + ":owner:engine"
		raise(t, a.world, database, findings.Observation{FindingType: "life.payments.system_errors", SubjectKey: subject})
		id := onlyFinding(t, a.world, "life.payments.system_errors").ID
		sweepAlerts(t, a.world, database)
		require.Equal(t, 1, fleetFindingAlerts(t, fleet, id))
		for range 3 {
			clearRecord(t, a.world, database, "life.payments.system_errors", subject)
			raise(t, a.world, database, findings.Observation{FindingType: "life.payments.system_errors", SubjectKey: subject})
			sweepAlerts(t, a.world, database)
		}
		flapped, err := invoke[*billing.Finding](t.Context(), a.alpha, "GetFinding", id)
		require.NoError(t, err)
		require.EqualValues(t, 4, flapped.Episode)
		require.Equal(t, 1, fleetFindingAlerts(t, fleet, id), "a threshold crossing back and forth within a day alerts once")
	})

	t.Run("OR-J06-S15/the-bell-counts-findings-not-records-and-no-informational-one", func(t *testing.T) {
		a := newAuthorityWorld(t)
		hostFleet(t, a.world)
		database := incidentDB(t, a.world)
		for range 5 {
			raise(t, a.world, database, findings.Observation{FindingType: "life.due_pass.refused", SubjectKey: uuid.NewString()})
		}
		raise(t, a.world, database, findings.Observation{FindingType: "credits.dispute_credit", SubjectKey: "payment:" + uuid.NewString()})
		summary, err := invoke[*billing.FindingSummary](t.Context(), a.alpha, "GetFindingSummary")
		require.NoError(t, err)
		require.EqualValues(t, 1, summary.NeedsAttention, "five records of one cause are one issue; an informational finding is none")
		issues, err := invoke[*billing.ListPage[billing.Finding]](t.Context(), a.alpha, "ListFindings", billing.FindingListParams{})
		require.NoError(t, err)
		require.Len(t, issues.Items, 1)
		require.EqualValues(t, 5, issues.Items[0].SubjectCount)
		require.Equal(t, billing.FindingClassIssue, issues.Items[0].Class)
		records, err := invoke[*billing.ListPage[billing.FindingSubject]](t.Context(), a.alpha, "ListFindingSubjects", issues.Items[0].ID, billing.FindingSubjectListParams{PageRequest: billing.PageRequest{Limit: 2}})
		require.NoError(t, err)
		require.Len(t, records.Items, 2)
		require.NotEmpty(t, records.Next, "the records page")
		info, err := invoke[*billing.ListPage[billing.Finding]](t.Context(), a.alpha, "ListFindings", billing.FindingListParams{Class: billing.FindingClassInfo})
		require.NoError(t, err)
		require.Len(t, info.Items, 1)
		require.Equal(t, "credits.dispute_credit", info.Items[0].Type)
	})

	t.Run("OR-J06-S16/acknowledge-and-snooze-hold-an-episode-and-a-new-one-needs-its-own", func(t *testing.T) {
		a := newAuthorityWorld(t)
		fleet := hostFleet(t, a.world)
		database := incidentDB(t, a.world)
		subscription := uuid.NewString()
		raise(t, a.world, database, findings.Observation{FindingType: "life.due_pass.refused", SubjectKey: subscription})
		id := onlyFinding(t, a.world, "life.due_pass.refused").ID
		acknowledged, err := invoke[*billing.FindingResults](t.Context(), a.alpha, "AcknowledgeFindings", billing.AcknowledgeFindingsParams{IDs: []billing.FindingID{id}})
		require.NoError(t, err)
		require.Len(t, acknowledged.Findings, 1)
		require.NotNil(t, acknowledged.Findings[0].AcknowledgedAt)
		needing(t, a.world, 0, "an acknowledged episode leaves the bell")
		sweepAlerts(t, a.world, database)
		require.Zero(t, fleetFindingAlerts(t, fleet, id), "and is not alerted")

		clearRecord(t, a.world, database, "life.due_pass.refused", subscription)
		raise(t, a.world, database, findings.Observation{FindingType: "life.due_pass.refused", SubjectKey: subscription})
		needing(t, a.world, 1, "a new episode needs its own acknowledgement")

		until := a.clock.Now().Add(time.Hour)
		snoozed, err := invoke[*billing.FindingResults](t.Context(), a.alpha, "SnoozeFindings", billing.SnoozeFindingsParams{IDs: []billing.FindingID{id}, Until: &until})
		require.NoError(t, err)
		require.Len(t, snoozed.Findings, 1)
		needing(t, a.world, 0, "a snoozed episode leaves the bell")
		hidden, err := invoke[*billing.ListPage[billing.Finding]](t.Context(), a.alpha, "ListFindings", billing.FindingListParams{})
		require.NoError(t, err)
		require.Empty(t, hidden.Items, "and the queue")
		shown, err := invoke[*billing.ListPage[billing.Finding]](t.Context(), a.alpha, "ListFindings", billing.FindingListParams{IncludeSnoozed: true})
		require.NoError(t, err)
		require.Len(t, shown.Items, 1)
		sweepAlerts(t, a.world, database)
		require.Zero(t, fleetFindingAlerts(t, fleet, id), "its alert waits for the snooze's end")
	})

	t.Run("OR-J06-S150/a-findings-count-latest-record-and-status-follow-its-records", func(t *testing.T) {
		a := newAuthorityWorld(t)
		hostFleet(t, a.world)
		database := incidentDB(t, a.world)
		const kind = "life.due_pass.refused"
		get := func() billing.Finding {
			t.Helper()
			f, err := invoke[*billing.Finding](t.Context(), a.alpha, "GetFinding", onlyFindingOf(t, a.world, kind).ID)
			require.NoError(t, err)
			return *f
		}
		listed := func(status billing.FindingStatus) int {
			t.Helper()
			page, err := invoke[*billing.ListPage[billing.Finding]](t.Context(), a.alpha, "ListFindings", billing.FindingListParams{Type: kind, Status: status})
			require.NoError(t, err)
			return len(page.Items)
		}

		raise(t, a.world, database, findings.Observation{FindingType: kind, SubjectKey: "sub-A", Status: findings.StatusReconcileRequired})
		f := get()
		require.Equal(t, billing.FindingStatus("reconcile_required"), f.Status, "OpenRails is repairing it")
		require.EqualValues(t, 1, f.SubjectCount)
		require.Equal(t, "sub-A", f.SubjectKey)
		require.Equal(t, 1, listed("reconcile_required"))
		require.Zero(t, listed("requires_review"))

		raise(t, a.world, database, findings.Observation{FindingType: kind, SubjectKey: "sub-B"})
		f = get()
		require.Equal(t, billing.FindingStatus("requires_review"), f.Status, "a record that needs a person makes the episode need one")
		require.EqualValues(t, 2, f.SubjectCount)
		require.Equal(t, "sub-B", f.SubjectKey)
		require.Equal(t, 1, listed("requires_review"))
		require.Equal(t, 1, listed(""), "the open list holds it")

		// A record repaired as it was seen is cleared at once: it neither
		// counts nor names the finding.
		raise(t, a.world, database, findings.Observation{FindingType: kind, SubjectKey: "sub-C", Status: findings.StatusAutoFixed})
		f = get()
		require.Equal(t, billing.FindingStatus("requires_review"), f.Status)
		require.EqualValues(t, 2, f.SubjectCount)
		require.Equal(t, "sub-B", f.SubjectKey, "a finding names an open record of its own")

		clearRecord(t, a.world, database, kind, "sub-B")
		f = get()
		require.EqualValues(t, 1, f.SubjectCount)
		require.Equal(t, "sub-A", f.SubjectKey)
		require.Nil(t, f.ResolvedAt)

		clearRecord(t, a.world, database, kind, "sub-A")
		f = get()
		require.NotNil(t, f.ResolvedAt, "its last record cleared: it closed")
		require.Equal(t, billing.FindingStatus("fixed"), f.Status)
		require.Equal(t, "auto_vanished", *f.Resolution)
		require.Zero(t, f.SubjectCount)
		require.Equal(t, "sub-C", f.SubjectKey, "closed, it names the record it saw last")
		require.Zero(t, listed(""))
		require.Equal(t, 1, listed("fixed"))
		require.Zero(t, listed("auto_fixed"))

		raise(t, a.world, database, findings.Observation{FindingType: kind, SubjectKey: "sub-A"})
		f = get()
		require.Nil(t, f.ResolvedAt)
		require.EqualValues(t, 2, f.Episode, "seen again, a new episode")
		require.Equal(t, billing.FindingStatus("requires_review"), f.Status)
		require.EqualValues(t, 1, f.SubjectCount)
		require.Equal(t, "sub-A", f.SubjectKey)
		require.Zero(t, listed("fixed"))
	})

	t.Run("OR-J06-S124/a-dismissed-record-stays-dismissed-and-a-dismissed-proposal-returns-only-on-other-evidence", func(t *testing.T) {
		a := newAuthorityWorld(t)
		fleet := hostFleet(t, a.world)
		database := incidentDB(t, a.world)
		issue := findings.Observation{FindingType: "life.due_pass.refused", SubjectKey: "sub-A"}
		raise(t, a.world, database, issue)
		id := onlyFinding(t, a.world, issue.FindingType).ID
		sweepAlerts(t, a.world, database)
		require.Equal(t, 1, fleetFindingAlerts(t, fleet, id))

		dismissed, err := invoke[*billing.FindingResolution](t.Context(), a.alpha, "ResolveFinding", id, billing.ResolveFindingParams{
			Outcome: billing.FindingDismiss, SubjectKey: issue.SubjectKey, Notes: "needs no addressing",
		})
		require.NoError(t, err)
		require.Equal(t, billing.FindingStatus("fixed"), dismissed.Finding.Status)
		require.NotNil(t, dismissed.Finding.ResolvedBy, "the last record closed as the person's")

		raise(t, a.world, database, issue)
		closed, err := invoke[*billing.Finding](t.Context(), a.alpha, "GetFinding", id)
		require.NoError(t, err)
		require.Equal(t, billing.FindingStatus("fixed"), closed.Status, "a dismissed record seen again raises nothing")
		require.EqualValues(t, 1, closed.Episode)
		records, err := invoke[*billing.ListPage[billing.FindingSubject]](t.Context(), a.alpha, "ListFindingSubjects", id, billing.FindingSubjectListParams{IncludeCleared: true})
		require.NoError(t, err)
		require.Len(t, records.Items, 1)
		require.NotNil(t, records.Items[0].ClearedAt)
		require.NotNil(t, records.Items[0].DismissedAt, "it stays the person's")
		require.NotNil(t, records.Items[0].DismissedBy)
		sweepAlerts(t, a.world, database)
		require.Equal(t, 1, fleetFindingAlerts(t, fleet, id), "nothing new alerts")

		// Another subject is a new observation.
		raise(t, a.world, database, findings.Observation{FindingType: issue.FindingType, SubjectKey: "sub-B"})
		reopened, err := invoke[*billing.Finding](t.Context(), a.alpha, "GetFinding", id)
		require.NoError(t, err)
		require.Equal(t, billing.FindingStatus("requires_review"), reopened.Status)
		require.EqualValues(t, 2, reopened.Episode)
		require.Equal(t, []string{"sub-B"}, findingRecords(t, a.alpha, id), "the dismissed record stays closed beside it")
		sweepAlerts(t, a.world, database)
		require.Equal(t, 2, fleetFindingAlerts(t, fleet, id), "the new observation alerts")

		change := reconcile.Change{FindingChange: billing.FindingChange{Kind: billing.ChangeAdoptSubscription}}
		raw, err := json.Marshal(change)
		require.NoError(t, err)
		proposal := findings.Observation{FindingType: "pull.subscription.mismatch", SubjectKey: "sub-A",
			Change: raw, Source: ptr(string(billing.ProposalSourcePull)), EvidenceDigest: ptr(change.Digest())}
		raise(t, a.world, database, proposal)
		proposalID := onlyFinding(t, a.world, proposal.FindingType).ID
		result, err := invoke[*billing.ProposalResults](t.Context(), a.alpha, "DismissProposals", billing.DismissProposalsParams{IDs: []billing.FindingID{proposalID}, Notes: "keep these terms"})
		require.NoError(t, err)
		require.Len(t, result.Data, 1)
		require.Equal(t, billing.ProposalDismissed, result.Data[0].Outcome)
		raise(t, a.world, database, proposal)
		ignored, err := invoke[*billing.Finding](t.Context(), a.alpha, "GetFinding", proposalID)
		require.NoError(t, err)
		require.Equal(t, billing.FindingStatus("ignored"), ignored.Status, "unchanged proposal evidence stays dismissed")
		require.EqualValues(t, 1, ignored.Episode)
		require.Empty(t, findingRecords(t, a.alpha, proposalID))

		// The provider states other facts: a new proposal.
		other := change
		other.Evidence.Provider = map[string]any{"status": "canceled"}
		raw, err = json.Marshal(other)
		require.NoError(t, err)
		proposal.Change, proposal.EvidenceDigest = raw, ptr(other.Digest())
		raise(t, a.world, database, proposal)
		proposed, err := invoke[*billing.Finding](t.Context(), a.alpha, "GetFinding", proposalID)
		require.NoError(t, err)
		require.Equal(t, billing.FindingStatus("requires_review"), proposed.Status, "other evidence is proposed again")
		require.EqualValues(t, 2, proposed.Episode)
		require.Equal(t, []string{"sub-A"}, findingRecords(t, a.alpha, proposalID))
	})

	t.Run("OR-J06-S121/clearing-and-raising-records-concurrently-never-deadlocks", func(t *testing.T) {
		a := newAuthorityWorld(t)
		database := incidentDB(t, a.world)
		ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
		mid := a.alpha.MerchantID().UUID()

		raise(t, a.world, database, findings.Observation{FindingType: "life.due_pass.refused", SubjectKey: "seen-again"})
		require.NoError(t, database.RunInMerchantConn(ctx, func(ctx context.Context) error {
			n, err := findings.ClearWith(ctx, database.Gen(ctx), mid, func(q *gen.Queries) ([]gen.BillingOperatorFindingRecord, error) {
				rows, err := q.ListFindingSubjectToClear(ctx, gen.ListFindingSubjectToClearParams{MerchantID: mid, FindingType: "life.due_pass.refused", SubjectKey: "seen-again"})
				if err != nil {
					return nil, err
				}
				require.Len(t, rows, 1)
				// Another pass sees the record after this pass selected it.
				raise(t, a.world, database, findings.Observation{FindingType: "life.due_pass.refused", SubjectKey: "seen-again"})
				return rows, nil
			})
			require.Zero(t, n, "a record seen again after selection must stay open")
			return err
		}))
		require.Contains(t, findingRecords(t, a.alpha, onlyFinding(t, a.world, "life.due_pass.refused").ID), "seen-again")
		clearRecord(t, a.world, database, "life.due_pass.refused", "seen-again")

		t.Run("clear-and-raise", func(t *testing.T) {
			for i := range 5 {
				raise(t, a.world, database, findings.Observation{FindingType: "life.due_pass.refused", SubjectKey: fmt.Sprintf("record_%d", i)})
			}
			id := onlyFinding(t, a.world, "life.due_pass.refused").ID
			for batch := range 6 {
				var wg sync.WaitGroup
				errs := make(chan error, 10)
				start := make(chan struct{})
				for j := range 10 {
					i := batch*10 + j
					wg.Go(func() {
						errs <- database.RunInMerchantConn(ctx, func(ctx context.Context) error {
							<-start
							subject := fmt.Sprintf("record_%d", i%5)
							if i%2 == 0 {
								_, err := findings.Clear(ctx, database.Gen(ctx), mid, "life.due_pass.refused", subject)
								return err
							}
							_, err := findings.Raise(ctx, database.Gen(ctx), findings.Observation{MerchantID: mid, FindingType: "life.due_pass.refused", SubjectKey: subject})
							return err
						})
					})
				}
				close(start)
				wg.Wait()
				close(errs)
				for err := range errs {
					require.NoError(t, err, "clearing and raising a record must not deadlock")
				}
			}
			finding, err := invoke[*billing.Finding](t.Context(), a.alpha, "GetFinding", id)
			require.NoError(t, err)
			require.EqualValues(t, len(findingRecords(t, a.alpha, finding.ID)), finding.SubjectCount)
		})

		t.Run("opposite-moves", func(t *testing.T) {
			for round := range 30 {
				x, y := fmt.Sprintf("x_%d", round), fmt.Sprintf("y_%d", round)
				raise(t, a.world, database, findings.Observation{FindingType: "life.schedule.unresolved", CauseKey: "c2", SubjectKey: x})
				raise(t, a.world, database, findings.Observation{FindingType: "life.schedule.unresolved", CauseKey: "c1", SubjectKey: y})
				var wg sync.WaitGroup
				errs := make(chan error, 2)
				start := make(chan struct{})
				for _, o := range []findings.Observation{
					{MerchantID: mid, FindingType: "life.schedule.unresolved", CauseKey: "c1", SubjectKey: x},
					{MerchantID: mid, FindingType: "life.schedule.unresolved", CauseKey: "c2", SubjectKey: y},
				} {
					wg.Go(func() {
						errs <- database.RunInMerchantConn(ctx, func(ctx context.Context) error {
							<-start
							_, err := findings.Raise(ctx, database.Gen(ctx), o)
							return err
						})
					})
				}
				close(start)
				wg.Wait()
				close(errs)
				for err := range errs {
					require.NoError(t, err, "opposite cause moves must not deadlock, round %d", round)
				}
				page, err := invoke[*billing.ListPage[billing.Finding]](t.Context(), a.alpha, "ListFindings", billing.FindingListParams{Type: "life.schedule.unresolved"})
				require.NoError(t, err)
				require.Len(t, page.Items, 2)
				for _, finding := range page.Items {
					records := findingRecords(t, a.alpha, finding.ID)
					if finding.CauseKey == "c1" {
						require.Contains(t, records, x)
						require.NotContains(t, records, y)
					} else {
						require.Equal(t, "c2", finding.CauseKey)
						require.Contains(t, records, y)
						require.NotContains(t, records, x)
					}
				}
			}
		})
	})
}

// findingStatusSQL is a finding's status as findings.Status reads it, in a
// query of operator_findings.
const findingStatusSQL = `CASE WHEN resolved_at IS NULL THEN CASE WHEN requires_review THEN 'requires_review' ELSE 'reconcile_required' END
	WHEN resolution = 'enforced' THEN 'auto_fixed' WHEN resolution IN ('dismissed', 'foreign') THEN 'ignored' ELSE 'fixed' END`

// incidentDB is a handle on w's database that queues jobs, as the sweep does.
func incidentDB(t *testing.T, w *world) *db.DB {
	t.Helper()
	database, err := producerDB(w.pool, w.schema)
	require.NoError(t, err)
	return database
}

// raise records o on alpha's finding of its cause.
func raise(t *testing.T, w *world, database *db.DB, o findings.Observation) {
	t.Helper()
	o.MerchantID = w.alpha.MerchantID().UUID()
	require.NoError(t, database.RunInMerchantConn(merchant.WithID(t.Context(), w.alpha.MerchantID()), func(ctx context.Context) error {
		_, err := findings.Raise(ctx, database.Gen(ctx), o)
		return err
	}))
}

// clearRecord clears alpha's record subject of findingType.
func clearRecord(t *testing.T, w *world, database *db.DB, findingType, subject string) {
	t.Helper()
	require.NoError(t, database.RunInMerchantConn(merchant.WithID(t.Context(), w.alpha.MerchantID()), func(ctx context.Context) error {
		_, err := findings.Clear(ctx, database.Gen(ctx), w.alpha.MerchantID().UUID(), findingType, subject)
		return err
	}))
}

// onlyFindingOf is alpha's one finding of findingType, open or closed.
func onlyFindingOf(t *testing.T, w *world, findingType string) billing.Finding {
	t.Helper()
	var out []billing.Finding
	for _, status := range []billing.FindingStatus{"", "auto_fixed", "fixed", "ignored"} {
		page, err := invoke[*billing.ListPage[billing.Finding]](t.Context(), w.alpha, "ListFindings", billing.FindingListParams{Type: findingType, Status: status})
		require.NoError(t, err)
		out = append(out, page.Items...)
	}
	require.Len(t, out, 1)
	return out[0]
}

func onlyFinding(t *testing.T, w *world, findingType string) billing.Finding {
	t.Helper()
	page, err := invoke[*billing.ListPage[billing.Finding]](t.Context(), w.alpha, "ListFindings", billing.FindingListParams{Type: findingType})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	return page.Items[0]
}

// sweepAlerts sends the alerts due, as the sweep does after its digest window.
func sweepAlerts(t *testing.T, w *world, database *db.DB) {
	t.Helper()
	require.NoError(t, riverjobs.SweepFindingAlerts(t.Context(), database, time.Nanosecond, w.clock.Now()))
}

func needing(t *testing.T, w *world, n int64, why string) {
	t.Helper()
	summary, err := invoke[*billing.FindingSummary](t.Context(), w.alpha, "GetFindingSummary")
	require.NoError(t, err)
	require.Equal(t, n, summary.NeedsAttention, why)
}

// findingRecords are the keys of a finding's open records.
func findingRecords(t *testing.T, client *openrails.Client, id billing.FindingID) []string {
	t.Helper()
	page, err := invoke[*billing.ListPage[billing.FindingSubject]](t.Context(), client, "ListFindingSubjects", id, billing.FindingSubjectListParams{PageRequest: billing.PageRequest{Limit: 100}})
	require.NoError(t, err)
	out := make([]string, 0, len(page.Items))
	for _, record := range page.Items {
		out = append(out, record.SubjectKey)
	}
	return out
}

// fleetFindingAlerts counts the operator alerts queued for a finding on fleet.
func fleetFindingAlerts(t *testing.T, fleet *river.Client[pgx.Tx], id billing.FindingID) int {
	t.Helper()
	jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.operator_alert").First(100))
	require.NoError(t, err)
	n := 0
	for _, job := range jobs.Jobs {
		if alertNames(job.EncodedArgs, id) {
			n++
		}
	}
	return n
}

// alertNames reports whether an operator alert's fanout names the finding.
func alertNames(args []byte, id billing.FindingID) bool {
	var a struct {
		Finding *struct {
			ID uuid.UUID `json:"id"`
		} `json:"finding"`
		Channel json.RawMessage `json:"channel"`
	}
	return json.Unmarshal(args, &a) == nil && a.Finding != nil && a.Finding.ID == id.UUID() && a.Channel == nil
}
