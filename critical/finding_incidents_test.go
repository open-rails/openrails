//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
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
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/stripemock"
)

// An incident is one problem about one subject: the records it is about are
// its items, and each episode is told once.
func TestFindingIncidents(t *testing.T) {
	t.Run("OR-J06-S11/one-unmapped-price-with-many-subscriptions-is-one-incident-told-once", func(t *testing.T) {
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

		unmapped := incidentsOf(t, tw.alpha, incidents.OrphanUnplaced, "price.unmapped:", "")
		require.Len(t, unmapped, 1, "one incident for the one unmapped price")
		incident := unmapped[0]
		require.Equal(t, "price.unmapped:"+tw.psp(t, "stripe").UUID().String()+":price_gold", incident.Subject)
		require.True(t, incident.NeedsPerson)
		items := incidentItems(t, tw.alpha, incident.ID)
		for _, sub := range subs {
			require.Contains(t, items, "subscription:"+sub, "each waiting subscription is an item of the price's incident")
		}
		require.Empty(t, incidentsOf(t, tw.alpha, incidents.OrphanUnplaced, "customer.unlinked:", ""), "the unmapped price is the one cause")
		require.Equal(t, 1, incidentNoticeJobs(t, tw.fleet, incident.ID), "told once, however many subscriptions wait on it")
	})

	t.Run("OR-J06-S12/an-ended-subscription-raises-nothing-and-leaves-its-incident", func(t *testing.T) {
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
		incident := tw.incidentsOf(t, incidents.OrphanUnplaced, "price.unmapped:")["price_gold"]
		require.Contains(t, incidentItems(t, tw.alpha, incident.ID), "subscription:"+ended)

		tw.send(t, "customer.subscription.deleted", tw.stripe.EndSubscription(ended, "cancellation_requested"))
		completedOnce(t, tw.fleet, kindConverge)
		items := incidentItems(t, tw.alpha, incident.ID)
		require.NotContains(t, items, "subscription:"+ended, "an ended subscription leaves its cause's incident")
		require.Contains(t, items, "subscription:"+live)
		for _, typ := range []string{incidents.OrphanUnplaced, incidents.OrphanUnattributed} {
			for _, f := range incidentsOf(t, tw.alpha, typ, "", "") {
				require.NotContains(t, incidentItems(t, tw.alpha, f.ID), "subscription:"+ended, "an ended subscription raises nothing")
			}
		}
	})

	t.Run("OR-J06-S161/an-incident-resolves-with-its-last-item-opens-again-and-records-who-dismissed-or-resolved-it", func(t *testing.T) {
		a := newAuthorityWorld(t)
		hostFleet(t, a.world)
		database := incidentDB(t, a.world)
		stuck := incidents.Incident{Type: incidents.OperationUnsettled, Subject: incidents.OperationStuck}
		get := func(id billing.IncidentID) billing.Incident {
			t.Helper()
			f, err := invoke[*billing.Incident](t.Context(), a.alpha, "GetIncident", id)
			require.NoError(t, err)
			return *f
		}

		// Raised with two items, it is open and needs a person.
		raise(t, a.world, database, stuck, incidents.Item{Key: "operation-1"}, incidents.Item{Key: "operation-2"})
		f := onlyIncident(t, a.world, stuck.Type)
		require.Equal(t, billing.IncidentOpen, f.Status)
		require.True(t, f.NeedsPerson)
		require.EqualValues(t, 1, f.Episode)
		require.EqualValues(t, 2, f.OpenItems)
		require.ElementsMatch(t, []string{"operation-1", "operation-2"}, incidentItems(t, a.alpha, f.ID))

		// One item clears: it stays open on the other.
		clearItem(t, a.world, database, stuck.Type, "operation-1")
		f = get(f.ID)
		require.Equal(t, billing.IncidentOpen, f.Status)
		require.EqualValues(t, 1, f.OpenItems)
		require.Equal(t, []string{"operation-2"}, incidentItems(t, a.alpha, f.ID))

		// The last clears: it resolves, as OpenRails'.
		clearItem(t, a.world, database, stuck.Type, "operation-2")
		f = get(f.ID)
		require.Equal(t, billing.IncidentResolved, f.Status)
		require.NotNil(t, f.ResolvedAt)
		require.Nil(t, f.ResolvedBy)
		require.Zero(t, f.OpenItems)

		// Raised again, it opens episode 2.
		raise(t, a.world, database, stuck, incidents.Item{Key: "operation-1"})
		f = get(f.ID)
		require.Equal(t, billing.IncidentOpen, f.Status)
		require.EqualValues(t, 2, f.Episode)
		require.Nil(t, f.ResolvedAt)

		// A dismissal says why, and records who dismissed it; its item stays.
		_, err := invoke[*billing.Incident](t.Context(), a.alpha, "DismissIncident", f.ID, billing.DismissIncidentParams{})
		requireCode(t, err, billing.CodeInvalidParam)
		require.Equal(t, billing.IncidentOpen, get(f.ID).Status, "a dismissal without a reason changes nothing")
		dismissed, err := invoke[*billing.Incident](t.Context(), a.alpha, "DismissIncident", f.ID, billing.DismissIncidentParams{Reason: "the provider settles it tonight"})
		require.NoError(t, err)
		require.Equal(t, billing.IncidentDismissed, dismissed.Status)
		require.False(t, dismissed.NeedsPerson)
		require.Equal(t, "the provider settles it tonight", *dismissed.Reason)
		require.NotNil(t, dismissed.ResolvedBy)
		require.NotEmpty(t, *dismissed.ResolvedBy, "it names who dismissed it")
		require.EqualValues(t, 1, dismissed.OpenItems)

		// A person resolves it: it records who and why, and its items clear.
		resolved, err := invoke[*billing.Incident](t.Context(), a.alpha, "ResolveIncident", f.ID, billing.ResolveIncidentParams{Reason: "settled at the provider"})
		require.NoError(t, err)
		require.Equal(t, billing.IncidentResolved, resolved.Status)
		require.NotNil(t, resolved.ResolvedBy, "a person's resolve records resolved_by")
		require.Equal(t, *dismissed.ResolvedBy, *resolved.ResolvedBy)
		require.Equal(t, "settled at the provider", *resolved.Reason)
		require.Zero(t, resolved.OpenItems)
		require.Empty(t, incidentItems(t, a.alpha, f.ID))
	})

	t.Run("OR-J06-S13/a-reopened-incident-is-told-again", func(t *testing.T) {
		a := newAuthorityWorld(t)
		fleet := hostFleet(t, a.world)
		database := incidentDB(t, a.world)
		subscription := uuid.NewString()
		refused := incidents.Incident{Type: incidents.RenewalStalled, Subject: incidents.RenewalRefused}
		raise(t, a.world, database, refused, incidents.Item{Key: subscription})
		id := onlyIncident(t, a.world, incidents.RenewalStalled).ID
		require.Equal(t, 1, incidentNoticeJobs(t, fleet, id))

		clearItem(t, a.world, database, incidents.RenewalStalled, subscription)
		closed, err := invoke[*billing.Incident](t.Context(), a.alpha, "GetIncident", id)
		require.NoError(t, err)
		require.Equal(t, billing.IncidentResolved, closed.Status, "its last item cleared: the incident resolved")
		require.Nil(t, closed.ResolvedBy, "OpenRails resolved it")

		raise(t, a.world, database, refused, incidents.Item{Key: subscription})
		reopened, err := invoke[*billing.Incident](t.Context(), a.alpha, "GetIncident", id)
		require.NoError(t, err)
		require.Equal(t, billing.IncidentOpen, reopened.Status)
		require.EqualValues(t, 2, reopened.Episode, "seen again, it opens a new episode")
		require.Equal(t, 2, incidentNoticeJobs(t, fleet, id), "a reopened incident is told again")
	})

	t.Run("OR-J06-S16/acknowledge-and-snooze-hold-an-episode-and-a-new-one-needs-its-own", func(t *testing.T) {
		a := newAuthorityWorld(t)
		hostFleet(t, a.world)
		database := incidentDB(t, a.world)
		subscription := uuid.NewString()
		refused := incidents.Incident{Type: incidents.RenewalStalled, Subject: incidents.RenewalRefused}
		raise(t, a.world, database, refused, incidents.Item{Key: subscription})
		id := onlyIncident(t, a.world, incidents.RenewalStalled).ID
		acknowledged, err := invoke[*billing.Incident](t.Context(), a.alpha, "AcknowledgeIncident", id)
		require.NoError(t, err)
		require.NotNil(t, acknowledged.AcknowledgedAt)
		require.NotNil(t, acknowledged.AcknowledgedBy)
		require.Equal(t, billing.IncidentOpen, acknowledged.Status, "acknowledging resolves nothing")

		clearItem(t, a.world, database, incidents.RenewalStalled, subscription)
		raise(t, a.world, database, refused, incidents.Item{Key: subscription})
		again, err := invoke[*billing.Incident](t.Context(), a.alpha, "GetIncident", id)
		require.NoError(t, err)
		require.EqualValues(t, 2, again.Episode)
		require.Nil(t, again.AcknowledgedAt, "a new episode needs its own acknowledgement")

		until := a.clock.Now().Add(time.Hour)
		snoozed, err := invoke[*billing.Incident](t.Context(), a.alpha, "SnoozeIncident", id, billing.SnoozeIncidentParams{Until: &until})
		require.NoError(t, err)
		require.NotNil(t, snoozed.SnoozedUntil)
		hidden, err := invoke[*billing.ListPage[billing.Incident]](t.Context(), a.alpha, "ListIncidents", billing.IncidentListParams{})
		require.NoError(t, err)
		require.Empty(t, hidden.Items, "a snoozed episode leaves the list")
		shown, err := invoke[*billing.ListPage[billing.Incident]](t.Context(), a.alpha, "ListIncidents", billing.IncidentListParams{IncludeSnoozed: true})
		require.NoError(t, err)
		require.Len(t, shown.Items, 1)

		clearItem(t, a.world, database, incidents.RenewalStalled, subscription)
		raise(t, a.world, database, refused, incidents.Item{Key: subscription})
		woken, err := invoke[*billing.ListPage[billing.Incident]](t.Context(), a.alpha, "ListIncidents", billing.IncidentListParams{})
		require.NoError(t, err)
		require.Len(t, woken.Items, 1, "a new episode is not snoozed")
		require.EqualValues(t, 3, woken.Items[0].Episode)
		require.Nil(t, woken.Items[0].SnoozedUntil)
	})

	t.Run("OR-J06-S150/an-incidents-open-items-latest-item-and-state-follow-its-items", func(t *testing.T) {
		a := newAuthorityWorld(t)
		hostFleet(t, a.world)
		database := incidentDB(t, a.world)
		const kind = incidents.RenewalStalled
		refused := incidents.Incident{Type: kind, Subject: incidents.RenewalRefused}
		get := func() billing.Incident {
			t.Helper()
			f, err := invoke[*billing.Incident](t.Context(), a.alpha, "GetIncident", onlyIncidentOf(t, a.world, kind).ID)
			require.NoError(t, err)
			return *f
		}
		listed := func(state billing.IncidentStatus) int {
			t.Helper()
			return len(incidentsOf(t, a.alpha, kind, "", state))
		}

		repairing := refused
		repairing.Repairing = true
		raise(t, a.world, database, repairing, incidents.Item{Key: "sub-A"})
		f := get()
		require.Equal(t, billing.IncidentOpen, f.Status)
		require.False(t, f.NeedsPerson, "OpenRails is repairing it")
		require.EqualValues(t, 1, f.OpenItems)
		require.Equal(t, "sub-A", f.ItemKey)
		require.Equal(t, 1, listed(billing.IncidentOpen))

		raise(t, a.world, database, refused, incidents.Item{Key: "sub-B"})
		f = get()
		require.True(t, f.NeedsPerson, "an item that needs a person makes the episode need one")
		require.EqualValues(t, 2, f.OpenItems)
		require.Equal(t, "sub-B", f.ItemKey)
		require.Equal(t, 1, listed(""), "the open list holds it")

		// An item repaired as it was first seen is not stored: it neither
		// counts nor names the incident.
		raise(t, a.world, database, refused, incidents.Item{Key: "sub-C", Cleared: true})
		f = get()
		require.True(t, f.NeedsPerson)
		require.EqualValues(t, 2, f.OpenItems)
		require.Equal(t, "sub-B", f.ItemKey, "an incident names an open item of its own")
		all, err := invoke[*billing.ListPage[billing.IncidentItem]](t.Context(), a.alpha, "ListIncidentItems", f.ID, billing.IncidentItemListParams{IncludeCleared: true})
		require.NoError(t, err)
		require.Len(t, all.Items, 2)

		clearItem(t, a.world, database, kind, "sub-B")
		f = get()
		require.EqualValues(t, 1, f.OpenItems)
		require.Equal(t, "sub-A", f.ItemKey)
		require.Equal(t, billing.IncidentOpen, f.Status)

		clearItem(t, a.world, database, kind, "sub-A")
		f = get()
		require.Equal(t, billing.IncidentResolved, f.Status, "its last item cleared: it resolved")
		require.NotNil(t, f.ResolvedAt)
		require.Nil(t, f.ResolvedBy)
		require.False(t, f.NeedsPerson)
		require.Zero(t, f.OpenItems)
		require.NotEmpty(t, f.ItemKey, "resolved, it names the item it saw last")
		require.Zero(t, listed(""))
		require.Equal(t, 1, listed(billing.IncidentResolved))

		raise(t, a.world, database, refused, incidents.Item{Key: "sub-A"})
		f = get()
		require.Equal(t, billing.IncidentOpen, f.Status)
		require.Nil(t, f.ResolvedAt)
		require.EqualValues(t, 2, f.Episode, "seen again, a new episode")
		require.True(t, f.NeedsPerson)
		require.EqualValues(t, 1, f.OpenItems)
		require.Equal(t, "sub-A", f.ItemKey)
		require.Zero(t, listed(billing.IncidentResolved))
	})

	t.Run("OR-J06-S124/a-dismissed-item-or-incident-stays-dismissed-while-it-is-seen", func(t *testing.T) {
		a := newAuthorityWorld(t)
		fleet := hostFleet(t, a.world)
		database := incidentDB(t, a.world)
		issue := incidents.Incident{Type: incidents.RenewalStalled, Subject: incidents.RenewalRefused}
		raise(t, a.world, database, issue, incidents.Item{Key: "sub-A"})
		id := onlyIncident(t, a.world, issue.Type).ID
		require.Equal(t, 1, incidentNoticeJobs(t, fleet, id))

		dismissed, err := invoke[*billing.Incident](t.Context(), a.alpha, "DismissIncident", id, billing.DismissIncidentParams{Reason: "needs no addressing", Item: "sub-A"})
		require.NoError(t, err)
		require.Equal(t, billing.IncidentResolved, dismissed.Status, "its last item dismissed: it resolved")
		require.NotNil(t, dismissed.ResolvedBy, "as the person's")
		require.Equal(t, "needs no addressing", *dismissed.Reason)

		raise(t, a.world, database, issue, incidents.Item{Key: "sub-A"})
		closed, err := invoke[*billing.Incident](t.Context(), a.alpha, "GetIncident", id)
		require.NoError(t, err)
		require.Equal(t, billing.IncidentResolved, closed.Status, "a dismissed item seen again raises nothing")
		require.EqualValues(t, 1, closed.Episode)
		require.NotNil(t, closed.ResolvedBy, "it stays the person's")
		items, err := invoke[*billing.ListPage[billing.IncidentItem]](t.Context(), a.alpha, "ListIncidentItems", id, billing.IncidentItemListParams{IncludeCleared: true})
		require.NoError(t, err)
		require.Len(t, items.Items, 1)
		require.NotNil(t, items.Items[0].ClearedAt)
		require.NotNil(t, items.Items[0].DismissedAt, "it stays the person's")
		require.NotNil(t, items.Items[0].DismissedBy)
		require.Equal(t, 1, incidentNoticeJobs(t, fleet, id), "nothing new is told")

		// Another item is a new sighting.
		raise(t, a.world, database, issue, incidents.Item{Key: "sub-B"})
		reopened, err := invoke[*billing.Incident](t.Context(), a.alpha, "GetIncident", id)
		require.NoError(t, err)
		require.Equal(t, billing.IncidentOpen, reopened.Status)
		require.True(t, reopened.NeedsPerson)
		require.EqualValues(t, 2, reopened.Episode)
		require.Equal(t, []string{"sub-B"}, incidentItems(t, a.alpha, id), "the dismissed item stays closed beside it")
		require.Equal(t, 2, incidentNoticeJobs(t, fleet, id), "the new sighting is told")

		// A dismissed pull incident stays dismissed while reads see it.
		pull := incidents.Incident{Type: incidents.PullSubscriptionDrift, Subject: "sub-A"}
		raise(t, a.world, database, pull)
		pullID := onlyIncident(t, a.world, pull.Type).ID
		_, err = invoke[*billing.Incident](t.Context(), a.alpha, "DismissIncident", pullID, billing.DismissIncidentParams{Reason: "keep these terms"})
		require.NoError(t, err)
		raise(t, a.world, database, pull)
		ignored, err := invoke[*billing.Incident](t.Context(), a.alpha, "GetIncident", pullID)
		require.NoError(t, err)
		require.Equal(t, billing.IncidentDismissed, ignored.Status, "seen again it stays dismissed")
		require.EqualValues(t, 1, ignored.Episode)
	})

	t.Run("OR-J06-S121/clearing-and-raising-items-concurrently-never-deadlocks", func(t *testing.T) {
		a := newAuthorityWorld(t)
		database := incidentDB(t, a.world)
		ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
		mid := a.alpha.MerchantID().UUID()
		refused := incidents.Incident{Type: incidents.RenewalStalled, Subject: incidents.RenewalRefused}

		raise(t, a.world, database, refused, incidents.Item{Key: "seen-again"})
		require.NoError(t, database.RunInMerchantConn(ctx, func(ctx context.Context) error {
			q := database.Gen(ctx)
			rows, err := q.ListOpenItemsToClear(ctx, gen.ListOpenItemsToClearParams{Type: incidents.RenewalStalled, Keys: []string{"seen-again"}, MerchantID: &mid})
			if err != nil {
				return err
			}
			require.Len(t, rows, 1)
			// Another pass sees the item after this pass selected it.
			raise(t, a.world, database, refused, incidents.Item{Key: "seen-again"})
			n, err := incidents.ClearItems(ctx, q, mid, rows)
			require.Zero(t, n, "an item seen again after selection must stay open")
			return err
		}))
		require.Contains(t, incidentItems(t, a.alpha, onlyIncident(t, a.world, incidents.RenewalStalled).ID), "seen-again")
		clearItem(t, a.world, database, incidents.RenewalStalled, "seen-again")

		t.Run("clear-and-raise", func(t *testing.T) {
			for i := range 5 {
				raise(t, a.world, database, refused, incidents.Item{Key: fmt.Sprintf("record_%d", i)})
			}
			id := onlyIncident(t, a.world, incidents.RenewalStalled).ID
			for batch := range 6 {
				var wg sync.WaitGroup
				errs := make(chan error, 10)
				start := make(chan struct{})
				for j := range 10 {
					i := batch*10 + j
					wg.Go(func() {
						errs <- database.RunInMerchantConn(ctx, func(ctx context.Context) error {
							<-start
							key := fmt.Sprintf("record_%d", i%5)
							if i%2 == 0 {
								_, err := incidents.Clear(ctx, database.Gen(ctx), mid, incidents.RenewalStalled, key)
								return err
							}
							in := refused
							in.Merchant = mid
							_, err := incidents.Raise(ctx, database.Gen(ctx), in, incidents.Item{Key: key})
							return err
						})
					})
				}
				close(start)
				wg.Wait()
				close(errs)
				for err := range errs {
					require.NoError(t, err, "clearing and raising an item must not deadlock")
				}
			}
			incident, err := invoke[*billing.Incident](t.Context(), a.alpha, "GetIncident", id)
			require.NoError(t, err)
			require.EqualValues(t, len(incidentItems(t, a.alpha, incident.ID)), incident.OpenItems)
		})

		t.Run("opposite-moves", func(t *testing.T) {
			// An exclusive type's item is open on one of its incidents: raised
			// on another, it moves.
			const kind = incidents.OrphanUnattributed
			for round := range 30 {
				x, y := fmt.Sprintf("x_%d", round), fmt.Sprintf("y_%d", round)
				raise(t, a.world, database, incidents.Incident{Type: kind, Subject: "c2"}, incidents.Item{Key: x})
				raise(t, a.world, database, incidents.Incident{Type: kind, Subject: "c1"}, incidents.Item{Key: y})
				var wg sync.WaitGroup
				errs := make(chan error, 2)
				start := make(chan struct{})
				for _, move := range []struct{ subject, key string }{{"c1", x}, {"c2", y}} {
					wg.Go(func() {
						errs <- database.RunInMerchantConn(ctx, func(ctx context.Context) error {
							<-start
							_, err := incidents.Raise(ctx, database.Gen(ctx), incidents.Incident{Merchant: mid, Type: kind, Subject: move.subject}, incidents.Item{Key: move.key})
							return err
						})
					})
				}
				close(start)
				wg.Wait()
				close(errs)
				for err := range errs {
					require.NoError(t, err, "opposite item moves must not deadlock, round %d", round)
				}
				open := incidentsOf(t, a.alpha, kind, "", "")
				require.Len(t, open, 2)
				for _, incident := range open {
					items := incidentItems(t, a.alpha, incident.ID)
					if incident.Subject == "c1" {
						require.Contains(t, items, x)
						require.NotContains(t, items, y)
					} else {
						require.Equal(t, "c2", incident.Subject)
						require.Contains(t, items, y)
						require.NotContains(t, items, x)
					}
				}
			}
		})
	})
}

// incidentDB is a handle on w's database that queues jobs, as a worker does.
func incidentDB(t *testing.T, w *world) *db.DB {
	t.Helper()
	database, err := producerDB(w.pool, w.schema)
	require.NoError(t, err)
	return database
}

// raise raises in, and its items, as alpha's.
func raise(t *testing.T, w *world, database *db.DB, in incidents.Incident, items ...incidents.Item) {
	t.Helper()
	in.Merchant = w.alpha.MerchantID().UUID()
	require.NoError(t, database.RunInMerchantConn(merchant.WithID(t.Context(), w.alpha.MerchantID()), func(ctx context.Context) error {
		_, err := incidents.Raise(ctx, database.Gen(ctx), in, items...)
		return err
	}))
}

// clearItem clears alpha's open item key of typ, whatever incident holds it.
func clearItem(t *testing.T, w *world, database *db.DB, typ, key string) {
	t.Helper()
	require.NoError(t, database.RunInMerchantConn(merchant.WithID(t.Context(), w.alpha.MerchantID()), func(ctx context.Context) error {
		_, err := incidents.Clear(ctx, database.Gen(ctx), w.alpha.MerchantID().UUID(), typ, key)
		return err
	}))
}

// incidentsOf pages client's incidents of typ in state ("" open), snoozed
// ones too, keeping those whose subject begins with prefix.
func incidentsOf(t *testing.T, client *openrails.Client, typ, prefix string, state billing.IncidentStatus) []billing.Incident {
	t.Helper()
	var out []billing.Incident
	params := billing.IncidentListParams{Type: typ, Status: state, IncludeSnoozed: true, PageRequest: billing.PageRequest{Limit: 100}}
	for {
		page, err := invoke[*billing.ListPage[billing.Incident]](t.Context(), client, "ListIncidents", params)
		require.NoError(t, err)
		for _, f := range page.Items {
			if strings.HasPrefix(f.Subject, prefix) {
				out = append(out, f)
			}
		}
		if page.Next == "" {
			return out
		}
		params.Cursor = page.Next
	}
}

// onlyIncidentOf is alpha's one incident of typ, in any state.
func onlyIncidentOf(t *testing.T, w *world, typ string) billing.Incident {
	t.Helper()
	var out []billing.Incident
	for _, state := range []billing.IncidentStatus{billing.IncidentOpen, billing.IncidentResolved, billing.IncidentDismissed} {
		out = append(out, incidentsOf(t, w.alpha, typ, "", state)...)
	}
	require.Len(t, out, 1)
	return out[0]
}

// onlyIncident is alpha's one open incident of typ.
func onlyIncident(t *testing.T, w *world, typ string) billing.Incident {
	t.Helper()
	open := incidentsOf(t, w.alpha, typ, "", "")
	require.Len(t, open, 1)
	return open[0]
}

// incidentItems are the keys of an incident's open items.
func incidentItems(t *testing.T, client *openrails.Client, id billing.IncidentID) []string {
	t.Helper()
	page, err := invoke[*billing.ListPage[billing.IncidentItem]](t.Context(), client, "ListIncidentItems", id, billing.IncidentItemListParams{PageRequest: billing.PageRequest{Limit: 100}})
	require.NoError(t, err)
	out := make([]string, 0, len(page.Items))
	for _, item := range page.Items {
		out = append(out, item.Key)
	}
	return out
}

// incidentNoticeJobs counts the notice jobs queued on fleet that tell of the
// incident while open: one per episode, and one more each time it grows
// graver.
func incidentNoticeJobs(t *testing.T, fleet *river.Client[pgx.Tx], id billing.IncidentID) int {
	t.Helper()
	jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds(incidents.NoticeKind).First(200))
	require.NoError(t, err)
	n := 0
	for _, job := range jobs.Jobs {
		var args incidents.NoticeArgs
		require.NoError(t, json.Unmarshal(job.EncodedArgs, &args))
		if args.IncidentID == id.UUID() && args.State == incidents.StateOpen {
			n++
		}
	}
	return n
}
