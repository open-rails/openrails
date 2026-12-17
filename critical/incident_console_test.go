//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit"
	"github.com/open-rails/authkit/authtest"
	"github.com/open-rails/authkit/iam"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/reconcile/recommend"
	"github.com/open-rails/openrails/internal/retention"
)

// raised raises in in alpha with items and names the incident.
func raised(t *testing.T, a *authorityWorld, in incidents.Incident, items ...incidents.Item) billing.IncidentID {
	t.Helper()
	database := incidentDB(t, a.world)
	in.Merchant = a.alpha.MerchantID().UUID()
	var id uuid.UUID
	require.NoError(t, database.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
		row, err := incidents.Raise(ctx, database.Gen(ctx), in, items...)
		id = row.ID
		return err
	}))
	return billing.IncidentID(id)
}

// listed are the ids a list of alpha's incidents answers token with query.
func listed(t *testing.T, a *authorityWorld, token, query string) []billing.IncidentID {
	t.Helper()
	status, raw := a.request(t, http.MethodGet, "/v1/incidents?limit=100&"+query, token, nil)
	require.Equal(t, http.StatusOK, status, "%s: %s", query, raw)
	var page billing.ListPage[billing.Incident]
	require.NoError(t, json.Unmarshal(raw, &page))
	ids := make([]billing.IncidentID, 0, len(page.Items))
	for _, f := range page.Items {
		ids = append(ids, f.ID)
	}
	return ids
}

func TestIncidentFilters(t *testing.T) {
	t.Run("OR-J06-S170/the-list-keeps-what-needs-a-person-and-what-no-one-acknowledged", func(t *testing.T) {
		a := newAuthorityWorld(t)
		database := incidentDB(t, a.world)
		config := raised(t, a, incidents.Incident{Type: incidents.ConfigInvalid, Subject: merchantdocs.UndeclaredAccountSubject + "accounts/nmi/1111111"})
		taken := raised(t, a, incidents.Incident{Type: incidents.NoticesRefused})
		repairing := raised(t, a, incidents.Incident{Type: incidents.OperationUnsettled, Subject: incidents.OperationStuck, Repairing: true},
			incidents.Item{Key: "operation-1"})
		closed := raised(t, a, incidents.Incident{Type: incidents.LedgerUnbooked}, incidents.Item{Key: "event-1"})
		// Snoozed when it resolves: closed, it is snoozed no more.
		status, raw := a.request(t, http.MethodPost, "/v1/incidents/"+closed.String()+"/snooze", a.aliceToken,
			billing.SnoozeIncidentParams{Until: ptr(a.clock.Now().Add(24 * time.Hour))})
		require.Equal(t, http.StatusOK, status, string(raw))
		clearItem(t, a.world, database, incidents.LedgerUnbooked, "event-1")
		resolved := incidentByID(t, a.alpha, closed)
		require.Equal(t, billing.IncidentResolved, resolved.Status)
		require.Nil(t, resolved.SnoozedUntil)
		status, raw = a.request(t, http.MethodPost, "/v1/incidents/"+taken.String()+"/acknowledge", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))

		// Every open one, unfiltered.
		all := listed(t, a, a.aliceToken, "")
		for _, id := range []billing.IncidentID{config, taken, repairing} {
			require.Contains(t, all, id)
		}
		require.NotContains(t, all, closed)
		// needs_person leaves out the one OpenRails is repairing.
		needing := listed(t, a, a.aliceToken, "needs_person=true")
		require.Contains(t, needing, config)
		require.Contains(t, needing, taken)
		require.NotContains(t, needing, repairing)
		// acknowledged=false leaves out the one a person took: the bell's.
		bell := listed(t, a, a.aliceToken, "needs_person=true&acknowledged=false")
		require.Contains(t, bell, config)
		require.NotContains(t, bell, taken)
		require.NotContains(t, bell, repairing)
		require.Equal(t, []billing.IncidentID{taken}, listed(t, a, a.aliceToken, "acknowledged=true"))
		// A closed incident needs no one.
		require.Empty(t, listed(t, a, a.aliceToken, "status=resolved&needs_person=true"))
		require.Contains(t, listed(t, a, a.aliceToken, "status=resolved"), closed)
		// The in-process client takes the same.
		page, err := invoke[*billing.ListPage[billing.Incident]](t.Context(), a.alpha, "ListIncidents",
			billing.IncidentListParams{NeedsPerson: true, Acknowledged: ptr(false), PageRequest: billing.PageRequest{Limit: 100}})
		require.NoError(t, err)
		var ids []billing.IncidentID
		for _, f := range page.Items {
			ids = append(ids, f.ID)
		}
		require.Contains(t, ids, config)
		require.NotContains(t, ids, taken)
		status, raw = a.request(t, http.MethodGet, "/v1/incidents?acknowledged=perhaps", a.aliceToken, nil)
		require.Equal(t, http.StatusBadRequest, status, string(raw))
	})
}

// itemOf is incident id's one item as token reads it over HTTP.
func itemOf(t *testing.T, a *authorityWorld, token string, id billing.IncidentID) billing.IncidentItem {
	t.Helper()
	status, raw := a.request(t, http.MethodGet, "/v1/incidents/"+id.String()+"/items?include_cleared=true", token, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var page billing.ListPage[billing.IncidentItem]
	require.NoError(t, json.Unmarshal(raw, &page))
	require.Len(t, page.Items, 1)
	return page.Items[0]
}

// orphanedSchedule is alice's NMI membership canceled here while NMI still bills its
// schedule, raised as a provider read raises an orphaned schedule.
type orphanedSchedule struct {
	a        *authorityWorld
	p        *nmiJournal
	sub      *billing.Subscription
	schedule string
	incident billing.IncidentID
}

// newOrphanedSchedule cancels the membership as its merchant; canceled, the stop that
// cancel queued is canceled before it runs. No worker runs until stopsRun.
func newOrphanedSchedule(t *testing.T, canceled bool) *orphanedSchedule {
	t.Helper()
	a, p := newNMIWorld(t)
	o := &orphanedSchedule{a: a, p: p, sub: nmiMembershipOn(t, a, p, catalog.Field[int]{})}
	o.schedule = *o.sub.RailSubscriptionID
	armDestructive(t, a, true)
	status, raw := a.request(t, http.MethodPost, "/v1/subscriptions/"+o.sub.ID.String()+"/cancel", a.alphaKey.Secret, map[string]any{"reason": "Customer left", "revoke_access": true})
	require.Equal(t, http.StatusOK, status, string(raw))
	require.Len(t, o.stops(t), 1)
	if canceled {
		o.cancel(t, o.stops(t))
	}
	require.True(t, p.core.ScheduleLive(o.schedule))
	psp := o.sub.PSPID.UUID()
	body, err := json.Marshal(recommend.Single(recommend.ActionCancelProviderSchedule, recommend.CancelProviderScheduleParams(o.sub.PSPID, o.schedule, o.sub.ID)).Map())
	require.NoError(t, err)
	o.incident = raised(t, a, incidents.Incident{Type: incidents.DriftStillBillingCanceled, PSP: &psp, Subject: o.sub.ID.UUID().String(), Evidence: body})
	return o
}

// stops are the provider stops of the membership, oldest first.
func (o *orphanedSchedule) stops(t *testing.T) []billing.ProviderOperationID {
	t.Helper()
	return providerStops(t, o.a, o.sub.ID)
}

// providerStops are sub's provider stops, oldest first.
func providerStops(t *testing.T, a *authorityWorld, sub billing.SubscriptionID) []billing.ProviderOperationID {
	t.Helper()
	rows, err := a.pool.Query(t.Context(), "SELECT id FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+
		" WHERE merchant_id = $1 AND subscription_id = $2 AND intent_type = 'provider_cancel' ORDER BY id", a.alpha.MerchantID().UUID(), sub.UUID())
	require.NoError(t, err)
	out, err := pgx.CollectRows(rows, pgx.RowTo[billing.ProviderOperationID])
	require.NoError(t, err)
	return out
}

// cancel cancels ops as alice, before they run.
func (o *orphanedSchedule) cancel(t *testing.T, ops []billing.ProviderOperationID) {
	t.Helper()
	status, raw := o.a.request(t, http.MethodPost, "/v1/provider-operations/cancel", o.a.aliceToken, billing.CancelProviderOperationsParams{IDs: ops, Reason: "not now"})
	require.Equal(t, http.StatusOK, status, string(raw))
}

// approve approves the schedule's stop as alice.
func (o *orphanedSchedule) approve(t *testing.T) (int, []byte) {
	t.Helper()
	return actOn(t, o.a, o.a.aliceToken, o.incident, incidents.ActionCancelProviderSchedule, billing.IncidentActionParams{Reason: "it still bills"})
}

// approved is what an approval of the stop did to its record.
func (o *orphanedSchedule) approved(t *testing.T) billing.IncidentActionDone {
	t.Helper()
	status, raw := o.approve(t)
	require.Equal(t, http.StatusOK, status, string(raw))
	var out billing.IncidentActionResult
	require.NoError(t, json.Unmarshal(raw, &out))
	require.Len(t, out.Done, 1)
	return out.Done[0]
}

// stopsRun turns writes on and runs the waiting stops: NMI deletes the
// schedule, once.
func (o *orphanedSchedule) stopsRun(t *testing.T) {
	t.Helper()
	setWritePosture(t, o.a.world, "full", o.a.alpha.MerchantID())
	fleet := startFleet(t, o.a.world)
	eventually(t, func() bool {
		wakeJobs(t, fleet, "openrails.provider_operation")
		return !o.p.core.ScheduleLive(o.schedule)
	}, time.Minute, 50*time.Millisecond, "NMI deletes the schedule")
	settleOperations(t, fleet)
	require.Equal(t, 1, o.p.core.ScheduleDeletes(o.schedule), "the schedule is deleted once")
}

func TestIncidentItemActions(t *testing.T) {
	t.Run("OR-J06-S173/a-failed-refund-approval-is-offered-again-and-its-retry-sends-one-new-refund", func(t *testing.T) {
		a, p, incident, payment := refundIncident(t)
		refund := []string{string(incidents.ActionRefundCharge)}
		approve := func() billing.IncidentActionDone {
			t.Helper()
			status, raw, err := refundAction(t, a, a.aliceToken, incident)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, status, string(raw))
			var out billing.IncidentActionResult
			require.NoError(t, json.Unmarshal(raw, &out))
			require.Len(t, out.Done, 1)
			return out.Done[0]
		}
		// Undecided, it offers the refund its recommendation names.
		require.Equal(t, refund, itemOf(t, a, a.aliceToken, incident).Actions)
		// Approved while writes are read-only, its refund waits: nothing more
		// is offered.
		setWritePosture(t, a.world, "readonly", a.alpha.MerchantID())
		require.Equal(t, billing.IncidentActionQueued, approve().Outcome)
		waiting := itemOf(t, a, a.aliceToken, incident)
		require.Len(t, waiting.Operations, 1)
		require.Empty(t, waiting.Actions, "its work may still run")
		require.False(t, waiting.ActionFailed)
		// A person cancels the waiting refund: the approval failed, and the
		// record is offered again.
		status, raw := a.request(t, http.MethodPost, "/v1/provider-operations/cancel", a.aliceToken,
			billing.CancelProviderOperationsParams{IDs: waiting.Operations, Reason: "not now"})
		require.Equal(t, http.StatusOK, status, string(raw))
		failed := itemOf(t, a, a.aliceToken, incident)
		require.True(t, failed.ActionFailed)
		require.Equal(t, refund, failed.Actions)
		// Approved again, it reserves a refund of its own; approved a third
		// time while that one waits, it queues nothing more.
		retry := approve()
		require.Equal(t, billing.IncidentActionQueued, retry.Outcome)
		require.Len(t, retry.Operations, 1)
		require.NotEqual(t, waiting.Operations, retry.Operations, "a new refund, not the canceled one")
		again := approve()
		require.Equal(t, billing.IncidentActionQueued, again.Outcome)
		require.Equal(t, retry.Operations, again.Operations, "the waiting retry answers as itself")
		require.Empty(t, itemOf(t, a, a.aliceToken, incident).Actions)
		sent, queued := refundsAsked(t, a, p)
		require.Zero(t, sent, "read-only: nothing is sent yet")
		require.Equal(t, 2, queued, "the canceled refund and the retry's")
		// Writes on, the retry's refund goes out once and the record clears.
		setWritePosture(t, a.world, "full", a.alpha.MerchantID())
		refundsRun(t, a, p, 1000)
		sent, queued = refundsAsked(t, a, p)
		require.Equal(t, 1, sent, "NMI is asked once")
		require.Equal(t, 2, queued)
		done := itemOf(t, a, a.aliceToken, incident)
		require.NotNil(t, done.ClearedAt, "its refund succeeded")
		require.Empty(t, done.Actions)
		require.False(t, done.ActionFailed)
		// A dismissed incident offers nothing on a record it holds open.
		other := raiseRecommendation(t, a, "ownership:refund", recommend.RefundChargeOffer(payment.ID, 0, billing.RefundDuplicate))
		require.Equal(t, refund, itemOf(t, a, a.aliceToken, other).Actions)
		status, raw = a.request(t, http.MethodPost, "/v1/incidents/"+other.String()+"/dismiss", a.aliceToken,
			billing.DismissIncidentParams{Reason: "settled with the customer"})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Empty(t, itemOf(t, a, a.aliceToken, other).Actions)
		// The deployment's incident offers nothing, even to root.
		database := incidentDB(t, a.world)
		row, err := incidents.Raise(t.Context(), database.GenDirectory(), incidents.Incident{Type: incidents.ReplicasDisagree, Merchant: uuid.Nil},
			incidents.Item{Key: "replica-1"})
		require.NoError(t, err)
		authtest.GrantRole(t, a.auth, iam.RootGroup(), iam.UserSubject(a.alice.ID), iam.RootPersona().OwnerRole())
		require.Empty(t, itemOf(t, a, a.aliceToken, billing.IncidentID(row.ID)).Actions)
	})

	t.Run("OR-J06-S179/a-failed-schedule-stop-is-offered-again-and-its-retry-stops-the-schedule-once", func(t *testing.T) {
		t.Run("already-pruned", func(t *testing.T) {
			o := newOrphanedSchedule(t, true)
			mid := o.a.alpha.MerchantID()
			setWritePosture(t, o.a.world, "readonly", mid)
			first := o.approved(t)
			require.Equal(t, billing.IncidentActionQueued, first.Outcome)
			require.Len(t, first.Operations, 1)
			o.cancel(t, first.Operations)
			tag, err := o.a.pool.Exec(t.Context(), "DELETE FROM "+pgx.Identifier{o.a.schema, "actions"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2", mid.UUID(), first.Operations[0].UUID())
			require.NoError(t, err)
			require.EqualValues(t, 1, tag.RowsAffected())
			require.True(t, o.p.core.ScheduleLive(o.schedule))

			retry := o.approved(t)
			require.Equal(t, billing.IncidentActionQueued, retry.Outcome, "a missing stop cannot complete the approval")
			require.Len(t, retry.Operations, 1)
			require.NotEqual(t, first.Operations, retry.Operations)
			o.stopsRun(t)
		})

		o := newOrphanedSchedule(t, true)
		setWritePosture(t, o.a.world, "readonly", o.a.alpha.MerchantID())
		stop := []string{string(incidents.ActionCancelProviderSchedule)}
		require.Equal(t, stop, itemOf(t, o.a, o.a.aliceToken, o.incident).Actions)

		// Approved while writes are read-only, its stop waits; canceled, the
		// approval failed and the record is offered again.
		first := o.approved(t)
		require.Equal(t, billing.IncidentActionQueued, first.Outcome)
		require.Len(t, first.Operations, 1)
		require.Empty(t, itemOf(t, o.a, o.a.aliceToken, o.incident).Actions, "its stop may still run")
		o.cancel(t, first.Operations)
		failed := itemOf(t, o.a, o.a.aliceToken, o.incident)
		require.True(t, failed.ActionFailed)
		require.Equal(t, first.Operations, failed.FailedOperations)
		require.Equal(t, stop, failed.Actions)
		database := incidentDB(t, o.a.world)
		mid := o.a.alpha.MerchantID()
		ctx := merchant.WithID(t.Context(), mid)
		cleanupAt := o.a.clock.Now().Add(retention.ProviderWrites + 24*time.Hour)
		sweep := func() {
			t.Helper()
			_, err := database.Gen(ctx).DeleteFinishedOutboxIntentsBefore(ctx, gen.DeleteFinishedOutboxIntentsBeforeParams{
				MerchantID: mid.UUID(), Cutoff: cleanupAt.Add(-retention.ProviderWrites), RowLimit: 100,
			})
			require.NoError(t, err)
		}
		for _, op := range opsOf(t, o.a.world, "provider_cancel") {
			require.True(t, cleanupAt.After(op.UpdatedAt.Add(retention.ProviderWrites)))
		}
		sweep()
		failed = itemOf(t, o.a, o.a.aliceToken, o.incident)
		assert.True(t, failed.ActionFailed, "retention keeps the open item's failed stop")
		assert.Equal(t, first.Operations, failed.FailedOperations)
		assert.Equal(t, stop, failed.Actions)

		// Approved again it queues a stop of its own; approved a third time
		// while that one waits, it answers it and queues nothing.
		retry := o.approved(t)
		require.Equal(t, billing.IncidentActionQueued, retry.Outcome)
		require.Len(t, retry.Operations, 1)
		require.NotEqual(t, first.Operations, retry.Operations, "a new stop, not the canceled one")
		again := o.approved(t)
		require.Equal(t, retry.Operations, again.Operations)
		require.ElementsMatch(t, append(first.Operations, retry.Operations...), o.stops(t))
		require.Empty(t, itemOf(t, o.a, o.a.aliceToken, o.incident).Actions)

		// Writes on: NMI deletes the schedule once, and the record clears as
		// its approver's.
		o.stopsRun(t)
		done := itemOf(t, o.a, o.a.aliceToken, o.incident)
		require.NotNil(t, done.ClearedAt, "its stop succeeded")
		f := incidentByID(t, o.a.alpha, o.incident)
		require.Equal(t, billing.IncidentResolved, f.Status)
		require.NotNil(t, f.ResolvedBy, "as its approver's")
		sweep()
		require.Empty(t, o.stops(t), "finished stops are reclaimable after the item resolves")
	})

	t.Run("OR-J06-S180/a-schedule-stop-is-refused-while-another-stop-of-it-may-still-run", func(t *testing.T) {
		// The merchant's cancel queued its stop, which waits: NMI still bills
		// the schedule, and a person's stop would be a second delete.
		o := newOrphanedSchedule(t, false)
		waiting := o.stops(t)
		require.Len(t, waiting, 1)
		status, raw := o.approve(t)
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), `"code":"incident_facts_moved"`)
		require.Contains(t, string(raw), waiting[0].String(), "it names the stop that waits")
		require.Equal(t, waiting, o.stops(t), "nothing more is queued")
		item := itemOf(t, o.a, o.a.aliceToken, o.incident)
		require.Nil(t, item.Action, "nothing was approved")
		// The waiting stop runs: NMI deletes the schedule once.
		o.stopsRun(t)
	})

	t.Run("OR-J06-S181/a-stop-of-a-stripe-subscription-stripe-canceled-is-refused-as-no-longer-billing", func(t *testing.T) {
		a, accounts, sub := stripeMembership(t)
		armDestructive(t, a, true)
		remote := *sub.RailSubscriptionID
		// Canceled here, its stop canceled before it runs; then Stripe cancels
		// the subscription itself. Stripe still answers it, as canceled.
		status, raw := a.request(t, http.MethodPost, "/v1/subscriptions/"+sub.ID.String()+"/cancel", a.alphaKey.Secret, map[string]any{"reason": "Customer left", "revoke_access": true})
		require.Equal(t, http.StatusOK, status, string(raw))
		stops := providerStops(t, a, sub.ID)
		require.NotEmpty(t, stops)
		status, raw = a.request(t, http.MethodPost, "/v1/provider-operations/cancel", a.aliceToken, billing.CancelProviderOperationsParams{IDs: stops, Reason: "not now"})
		require.Equal(t, http.StatusOK, status, string(raw))
		accounts.accounts["sk_test_old"].core.CancelSubscription(remote)
		psp := sub.PSPID.UUID()
		body, err := json.Marshal(recommend.Single(recommend.ActionCancelProviderSchedule, recommend.CancelProviderScheduleParams(sub.PSPID, remote, sub.ID)).Map())
		require.NoError(t, err)
		incident := raised(t, a, incidents.Incident{Type: incidents.DriftStillBillingCanceled, PSP: &psp, Subject: sub.ID.UUID().String(), Evidence: body})

		status, raw = actOn(t, a, a.aliceToken, incident, incidents.ActionCancelProviderSchedule, billing.IncidentActionParams{Reason: "it still bills"})
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), `"code":"incident_facts_moved"`)
		require.Contains(t, string(raw), "no longer bills schedule "+remote)
		require.Equal(t, stops, providerStops(t, a, sub.ID), "no stop is queued")
		require.Nil(t, itemOf(t, a, a.aliceToken, incident).Action, "nothing was approved")
	})

	t.Run("OR-J06-S182/a-vanished-pull-incident-whose-approved-stop-may-still-run-stays-open-for-its-work", func(t *testing.T) {
		o := newOrphanedSchedule(t, true)
		setWritePosture(t, o.a.world, "readonly", o.a.alpha.MerchantID())
		approved := o.approved(t)
		require.Equal(t, billing.IncidentActionQueued, approved.Outcome)
		database, err := producerDB(o.a.pool, o.a.schema)
		require.NoError(t, err)
		ctx, mid, psp := merchant.WithID(t.Context(), o.a.alpha.MerchantID()), o.a.alpha.MerchantID().UUID(), o.sub.PSPID.UUID()
		store := &reconcile.PGStore{DB: database}
		waits := func(by string) {
			t.Helper()
			f := incidentByID(t, o.a.alpha, o.incident)
			require.Equal(t, billing.IncidentOpen, f.Status, "%s leaves it open while its stop may run", by)
			item := itemOf(t, o.a, o.a.aliceToken, o.incident)
			require.Nil(t, item.ClearedAt, by)
			require.Equal(t, approved.Operations, item.Operations, by)
		}
		// A read that no longer sees the orphan, a cause that no longer
		// holds, and a vanished finding each resolve no incident whose
		// approved stop may still run.
		require.NoError(t, database.RunInMerchantConn(ctx, func(ctx context.Context) error {
			_, err := store.AutoResolveVanished(ctx, psp, uuid.New(), []reconcile.FindingType{reconcile.FindingOrphanedSchedule})
			return err
		}))
		waits("a read that no longer sees it")
		require.NoError(t, database.RunInMerchantConn(ctx, func(ctx context.Context) error {
			_, err := incidents.Resolve(ctx, database.Gen(ctx), mid, incidents.DriftStillBillingCanceled, &psp, o.sub.ID.UUID().String())
			return err
		}))
		waits("a cause that no longer holds")
		require.NoError(t, database.RunInMerchantConn(ctx, func(ctx context.Context) error {
			return store.MarkFindingVanished(ctx, o.incident.UUID())
		}))
		waits("a vanished finding")

		// Its stop runs: the record clears, and the incident resolves as its
		// approver's.
		o.stopsRun(t)
		f := incidentByID(t, o.a.alpha, o.incident)
		require.Equal(t, billing.IncidentResolved, f.Status)
		require.NotNil(t, f.ResolvedBy, "as its approver's")
	})

	t.Run("OR-J06-S174/a-record-raised-again-after-its-approval-cleared-is-approved-afresh", func(t *testing.T) {
		a := newAuthorityWorld(t)
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "regranted", DisplayName: "Regranted"})
		require.NoError(t, err)
		customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
		rec := recommend.GrantAccessOffer(customer, product.ID, "legitimize")
		live := func() []billing.EntitlementGrant {
			t.Helper()
			page, err := invoke[*billing.ListPage[billing.EntitlementGrant]](t.Context(), a.alpha, "ListEntitlementGrants",
				billing.EntitlementGrantListParams{CustomerIDs: []billing.CustomerID{customer}, ProductIDs: []billing.ProductID{product.ID}, LiveOnly: true})
			require.NoError(t, err)
			return page.Items
		}
		grant := func(id billing.IncidentID) billing.IncidentActionResult {
			t.Helper()
			status, raw := actOn(t, a, a.aliceToken, id, incidents.ActionGrantAccess, billing.IncidentActionParams{Reason: "legitimize"})
			require.Equal(t, http.StatusOK, status, string(raw))
			var out billing.IncidentActionResult
			require.NoError(t, json.Unmarshal(raw, &out))
			require.Len(t, out.Done, 1)
			return out
		}
		id := raiseRecommendationOn(t, a, incidents.AccessUnjustified, "ownership:grant", rec)
		require.Equal(t, billing.IncidentActionCompleted, grant(id).Done[0].Outcome)
		require.Len(t, live(), 1)
		require.NotNil(t, itemOf(t, a, a.aliceToken, id).ClearedAt, "granted, it cleared")

		// The customer loses it; the same record is raised again.
		require.NoError(t, revokeAccess(t.Context(), a.alphaRemote, live()[0]))
		require.Empty(t, live())
		require.Equal(t, id, raiseRecommendationOn(t, a, incidents.AccessUnjustified, "ownership:grant", rec))
		again := itemOf(t, a, a.aliceToken, id)
		require.Nil(t, again.ClearedAt)
		require.Nil(t, again.Action, "its earlier approval is forgotten")
		require.Nil(t, again.ActedBy)
		require.Empty(t, again.Operations)
		require.Equal(t, []string{string(incidents.ActionGrantAccess)}, again.Actions)
		// Approved again, it grants again.
		require.Equal(t, billing.IncidentActionCompleted, grant(id).Done[0].Outcome)
		require.Len(t, live(), 1, "access is granted again")
	})
}

func TestIncidentConsole(t *testing.T) {
	t.Run("OR-J38-S155/console-incidents-filter-by-state-severity-type-and-need", func(t *testing.T) {
		a := newAuthorityWorld(t)
		database := incidentDB(t, a.world)
		fixture := map[string]any{
			"config":    raised(t, a, incidents.Incident{Type: incidents.ConfigInvalid, Subject: merchantdocs.UndeclaredAccountSubject + "accounts/nmi/1111111"}).String(),
			"repairing": raised(t, a, incidents.Incident{Type: incidents.OperationUnsettled, Subject: incidents.OperationStuck, Repairing: true}, incidents.Item{Key: "operation-1"}).String(),
			"messages":  raised(t, a, incidents.Incident{Type: incidents.NoticesRefused}).String(),
			"resolved":  raised(t, a, incidents.Incident{Type: incidents.LedgerUnbooked}, incidents.Item{Key: "event-1"}).String(),
			"snoozed":   raised(t, a, incidents.Incident{Type: incidents.ProviderUnapplied}, incidents.Item{Key: "fact-1"}).String(),
		}
		clearItem(t, a.world, database, incidents.LedgerUnbooked, "event-1")
		// A person took one; another was snoozed when it resolved.
		for path, body := range map[string]any{
			"/v1/incidents/" + fixture["messages"].(string) + "/acknowledge": nil,
			"/v1/incidents/" + fixture["snoozed"].(string) + "/snooze":       billing.SnoozeIncidentParams{Until: ptr(a.clock.Now().Add(24 * time.Hour))},
		} {
			status, raw := a.request(t, http.MethodPost, path, a.aliceToken, body)
			require.Equal(t, http.StatusOK, status, "%s: %s", path, raw)
		}
		clearItem(t, a.world, database, incidents.ProviderUnapplied, "fact-1")
		fixture["tokens"] = map[string]string{"staff": consoleStaff(t, a, "console-incidents", billing.MerchantConfigRead)}
		counts := consoleBrowser(t, a, fixture, nil, "console-incidents-filter-by-state-severity-type-and-need")
		require.NotZero(t, counts["GET /v1/incidents"])
		require.Empty(t, writes(counts), "filtering writes nothing")
	})

	t.Run("OR-J38-S156/console-incident-page-shows-what-was-seen-and-is-acknowledged-and-snoozed", func(t *testing.T) {
		a := newAuthorityWorld(t)
		body := func(sub uuid.UUID) []byte {
			raw, err := json.Marshal(map[string]any{"subscription_id": billing.SubscriptionID(sub).String(), "amount": "15000000", "currency": "USD"})
			require.NoError(t, err)
			return raw
		}
		first, second := "subscription:"+uuid.NewString(), "subscription:"+uuid.NewString()
		// Evidence names amounts in several currencies: one beside its own,
		// one in its object's, one in the enclosing object's.
		evidence := []byte(`{"refused":2,"currency":"USD","amount":"1000000","expected_amount":"2000000","expected_currency":"EUR","lines":[{"amount":"500000"}]}`)
		id := raised(t, a, incidents.Incident{Type: incidents.RenewalStalled, Subject: incidents.RenewalRefused, Evidence: evidence},
			incidents.Item{Key: first, Body: body(uuid.New())}, incidents.Item{Key: second, Body: body(uuid.New())})
		staff := consoleStaff(t, a, "console-incident", billing.MerchantConfigRead, billing.MerchantConfigManage)
		counts := consoleBrowser(t, a, map[string]any{"tokens": map[string]string{"staff": staff}, "incident": id.String(), "items": []string{first, second}},
			nil, "console-incident-page-shows-what-was-seen-and-is-acknowledged-and-snoozed")
		require.Equal(t, 1, counts["POST /v1/incidents/"+id.String()+"/acknowledge"])
		require.Equal(t, 2, counts["POST /v1/incidents/"+id.String()+"/snooze"], "snoozed, then woken")
		f := incidentByID(t, a.alpha, id)
		require.NotNil(t, f.AcknowledgedAt)
		require.Nil(t, f.SnoozedUntil, "woken")
		require.Equal(t, billing.IncidentOpen, f.Status)
	})

	t.Run("OR-J38-S157/console-hold-releases-the-count-it-holds", func(t *testing.T) {
		w := newPendingWorld(t)
		waiting := w.held(t, w.a.aliceToken)
		require.Len(t, waiting, 3, "the two renewals and the schedule's recovery wait")
		hold := incidentsOf(t, w.a.alpha, incidents.HoldControls, incidents.ControlLimited, "")
		require.Len(t, hold, 1)
		counts := consoleBrowser(t, w.a, map[string]any{"tokens": map[string]string{"staff": w.a.aliceToken}, "hold": hold[0].ID.String(), "operations": len(waiting)},
			nil, "console-hold-releases-the-count-it-holds")
		require.Equal(t, 1, counts["POST /v1/incidents/"+hold[0].ID.String()+"/actions/release_held"])
		for id, item := range w.held(t, w.a.aliceToken) {
			require.Empty(t, item.Blockers, "%s is released", id)
			opID, err := billing.ParseProviderOperationID(item.ID)
			require.NoError(t, err)
			by, why, _ := pendingDecision(t, w.a, opID)
			require.True(t, strings.HasPrefix(by, "staff:"), by)
			require.Equal(t, "reviewed: they renew", why, "each records who released it and why")
		}
	})

	t.Run("OR-J38-S161/console-hold-discards-the-count-it-holds", func(t *testing.T) {
		w := newPendingWorld(t)
		waiting := w.held(t, w.a.aliceToken)
		require.Len(t, waiting, 3, "the two renewals and the schedule's recovery wait")
		hold := incidentsOf(t, w.a.alpha, incidents.HoldControls, incidents.ControlLimited, "")
		require.Len(t, hold, 1)
		counts := consoleBrowser(t, w.a, map[string]any{"tokens": map[string]string{"staff": w.a.aliceToken}, "hold": hold[0].ID.String(), "operations": len(waiting)},
			nil, "console-hold-discards-the-count-it-holds")
		require.Equal(t, 1, counts["POST /v1/incidents/"+hold[0].ID.String()+"/actions/discard_held"])
		recovery := waiting[w.schedule.ID]
		recID, err := billing.ParseProviderOperationID(recovery.ID)
		require.NoError(t, err)
		require.Equal(t, "superseded", merchantIntents(t, w.a)[recID.UUID()].Status, "discarded, the recovery never runs")
		_, _, reason := pendingDecision(t, w.a, recID)
		require.True(t, strings.HasSuffix(reason, ": legacy schedule"), "the discard names why: %s", reason)
		left := w.held(t, w.a.aliceToken)
		require.Len(t, left, 2, "the renewals are owed and still wait")
		require.Contains(t, left, w.alice.ID)
		require.Contains(t, left, w.bob.ID)
	})

	t.Run("OR-J38-S158/console-incident-dismissed-with-a-reason", func(t *testing.T) {
		a := newAuthorityWorld(t)
		// Two open records: the incident itself is dismissed. One open
		// record is dismissed as that record, with no incident-level Dismiss.
		id := raised(t, a, incidents.Incident{Type: incidents.NoticesRefused},
			incidents.Item{Key: "message:" + uuid.NewString(), Body: []byte(`{}`)}, incidents.Item{Key: "message:" + uuid.NewString(), Body: []byte(`{}`)})
		single := raised(t, a, incidents.Incident{Type: incidents.RenewalStalled, Subject: incidents.RenewalRefused},
			incidents.Item{Key: "subscription:" + uuid.NewString(), Body: []byte(`{}`)})
		staff := consoleStaff(t, a, "console-dismiss", billing.MerchantConfigRead, billing.MerchantConfigManage)
		counts := consoleBrowser(t, a, map[string]any{"tokens": map[string]string{"staff": staff}, "incident": id.String(), "single": single.String()},
			nil, "console-incident-dismissed-with-a-reason")
		require.Equal(t, 1, counts["POST /v1/incidents/"+id.String()+"/dismiss"], "a blank reason sends nothing")
		require.Zero(t, counts["POST /v1/incidents/"+single.String()+"/dismiss"])
		require.Equal(t, billing.IncidentOpen, incidentByID(t, a.alpha, single).Status)
		f := incidentByID(t, a.alpha, id)
		require.Equal(t, billing.IncidentDismissed, f.Status)
		require.NotNil(t, f.Reason)
		require.Equal(t, "Expected during the migration", *f.Reason)
		require.NotNil(t, f.ResolvedBy, "it names who dismissed it")
	})

	t.Run("OR-J38-S159/console-deployment-incidents-are-roots-alone", func(t *testing.T) {
		var rootReader iam.Role
		a := newAuthorityWorldWithAuth(t, func(c *authkit.Config) {
			rootReader = c.Roles.Root.Role("incident-reader", mustPermission(t, string(billing.RootConfigRead)))
		})
		database := incidentDB(t, a.world)
		row, err := incidents.Raise(t.Context(), database.GenDirectory(), incidents.Incident{Type: incidents.ReplicasDisagree, Merchant: uuid.Nil,
			Action: "run one version on every process", Evidence: []byte(`{"disagree_on":"OpenRails version"}`)})
		require.NoError(t, err)
		deployment := billing.IncidentID(row.ID)
		mine := raised(t, a, incidents.Incident{Type: incidents.NoticesRefused})
		authtest.GrantRole(t, a.auth, iam.RootGroup(), iam.UserSubject(a.alice.ID), iam.RootPersona().OwnerRole())
		staff := consoleStaff(t, a, "console-merchant", billing.MerchantConfigRead, billing.MerchantConfigManage)
		// A root reader who manages the merchant's configuration.
		user := authtest.NewUser(t, a.auth)
		role, err := a.auth.Groups().CreateRole(t.Context(), iam.SystemIdentity(), a.alphaGroup, iam.NewGroupRole{Name: "console-root-reader",
			Permissions: []iam.Perm{mustPermission(t, string(billing.MerchantConfigRead)), mustPermission(t, string(billing.MerchantConfigManage))}})
		require.NoError(t, err)
		_, err = a.auth.Groups().SetRole(t.Context(), iam.SystemIdentity(), a.alphaGroup, iam.UserSubject(user.ID), role.Name)
		require.NoError(t, err)
		authtest.GrantRole(t, a.auth, iam.RootGroup(), iam.UserSubject(user.ID), rootReader)
		reader := signIn(t, a.auth, user).AccessToken
		access := func(token string) billing.AdminAccess {
			t.Helper()
			status, raw := a.request(t, http.MethodGet, "/v1/access", token, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
			var out billing.AdminAccess
			require.NoError(t, json.Unmarshal(raw, &out))
			return out
		}
		require.Equal(t, billing.AccessUpdate, access(a.aliceToken).DeploymentIncidents, "root manages the deployment's incidents")
		require.Equal(t, billing.AccessRead, access(reader).DeploymentIncidents, "a root reader reads them")
		require.Equal(t, billing.AccessUpdate, access(reader).MerchantConfig)
		require.Equal(t, billing.AccessNone, access(staff).DeploymentIncidents, "a merchant's staff do neither")
		require.Equal(t, billing.AccessUpdate, access(staff).MerchantConfig)

		counts := consoleBrowser(t, a, map[string]any{"tokens": map[string]string{"root": a.aliceToken, "reader": reader, "staff": staff},
			"deployment": deployment.String(), "merchant": mine.String()}, nil, "console-deployment-incidents-are-roots-alone")
		require.NotZero(t, counts["GET /v1/incidents/"+deployment.String()+"/items"], "root opened it")
		require.Empty(t, writes(counts), "looking writes nothing")

		const base = "/v1/deployment/incidents"
		detail := base + "/" + deployment.String()
		for _, path := range []string{base, detail, detail + "/items"} {
			for _, token := range []string{reader, a.aliceToken} {
				status, raw := a.request(t, http.MethodGet, path, token, nil)
				require.Equal(t, http.StatusOK, status, string(raw))
				if path != detail+"/items" {
					require.Contains(t, string(raw), deployment.String())
					require.NotContains(t, string(raw), mine.String())
				}
			}
			for _, token := range []string{staff, a.alphaKey.Secret} {
				status, raw := a.request(t, http.MethodGet, path, token, nil)
				require.Equal(t, http.StatusForbidden, status, string(raw))
			}
		}
		status, raw := a.request(t, http.MethodGet, base+"/"+mine.String(), a.aliceToken, nil)
		require.Equal(t, http.StatusNotFound, status, string(raw))
		for _, token := range []string{reader, staff, a.alphaKey.Secret} {
			status, raw = a.request(t, http.MethodPost, detail+"/acknowledge", token, nil)
			require.Equal(t, http.StatusForbidden, status, string(raw))
			require.Contains(t, string(raw), `"code":"permission_required"`)
		}
		status, raw = a.request(t, http.MethodPost, detail+"/acknowledge", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var acknowledged billing.Incident
		require.NoError(t, json.Unmarshal(raw, &acknowledged))
		require.NotNil(t, acknowledged.AcknowledgedBy)
		require.Equal(t, a.alice.ID, *acknowledged.AcknowledgedBy)
	})

	t.Run("OR-J38-S172/console-offers-resolve-only-where-a-hold-reset-works", func(t *testing.T) {
		var unlockRole, rootManagerRole iam.Role
		a := newAuthorityWorldWithAuth(t, func(c *authkit.Config) {
			read := mustPermission(t, string(billing.RootConfigRead))
			manage := mustPermission(t, string(billing.RootConfigManage))
			unlockRole = c.Roles.Root.Role("console-unlocker", read, manage, mustPermission(t, string(billing.RootAdminRateLimitsUnlock)))
			rootManagerRole = c.Roles.Root.Role("console-root-manager", read, manage)
		})
		database := incidentDB(t, a.world)
		row, err := incidents.Raise(t.Context(), database.GenDirectory(), incidents.Incident{Type: incidents.HoldBreaker, Merchant: uuid.Nil},
			incidents.Item{Key: "deployment-breaker"})
		require.NoError(t, err)
		deployment := billing.IncidentID(row.ID)
		erasures := raised(t, a, incidents.Incident{Type: incidents.HoldErasures}, incidents.Item{Key: "merchant-erasures"})

		role, err := a.auth.Groups().CreateRole(t.Context(), iam.SystemIdentity(), a.alphaGroup, iam.NewGroupRole{Name: "console-hold-manager",
			Permissions: []iam.Perm{mustPermission(t, string(billing.MerchantConfigRead)), mustPermission(t, string(billing.MerchantConfigManage))}})
		require.NoError(t, err)
		rootStaff := func(rootRole iam.Role) string {
			t.Helper()
			user := authtest.NewUser(t, a.auth)
			_, err := a.auth.Groups().SetRole(t.Context(), iam.SystemIdentity(), a.alphaGroup, iam.UserSubject(user.ID), role.Name)
			require.NoError(t, err)
			authtest.GrantRole(t, a.auth, iam.RootGroup(), iam.UserSubject(user.ID), rootRole)
			return signIn(t, a.auth, user).AccessToken
		}
		unlocker := rootStaff(unlockRole)
		rootManager := rootStaff(rootManagerRole)
		configOnly := consoleStaff(t, a, "console-config-only", billing.MerchantConfigRead, billing.MerchantConfigManage)
		require.Equal(t, billing.HoldResets{MerchantBreaker: true, MerchantErasures: true, DeploymentBreaker: true}, holdResets(t, a, unlocker))
		require.Equal(t, billing.HoldResets{MerchantBreaker: true}, holdResets(t, a, rootManager))
		require.Equal(t, billing.HoldResets{MerchantBreaker: true}, holdResets(t, a, configOnly))

		counts := consoleBrowser(t, a, map[string]any{"tokens": map[string]string{"unlocker": unlocker, "rootManager": rootManager, "configOnly": configOnly},
			"deployment": deployment.String(), "erasures": erasures.String()}, nil, "console-offers-resolve-only-where-a-hold-reset-works")
		require.Empty(t, writes(counts), "looking writes nothing")
		path := "/v1/deployment/incidents/" + deployment.String() + "/resolve"
		reset := billing.ResolveIncidentParams{Reason: "reviewed the deployment breaker"}
		status, raw := a.request(t, http.MethodPost, path, rootManager, reset)
		require.Equal(t, http.StatusForbidden, status, string(raw))
		status, raw = a.request(t, http.MethodPost, path, unlocker, reset)
		require.Equal(t, http.StatusOK, status, string(raw))
		var resolved billing.Incident
		require.NoError(t, json.Unmarshal(raw, &resolved))
		require.Equal(t, billing.IncidentResolved, resolved.Status)
	})
}
