//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/destructive"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/nmimock"
	riverjobs "github.com/open-rails/openrails/internal/river"
	"github.com/open-rails/openrails/internal/stripemock"
)

// waitingOp is one provider operation as its ledger row stands.
type waitingOp struct {
	ID        uuid.UUID
	Status    string
	Attempts  int
	BlockedBy *uuid.UUID
	UpdatedAt time.Time
}

// opsOf are alpha's operations of intentType, oldest first.
func opsOf(t *testing.T, w *world, intentType string) []waitingOp {
	t.Helper()
	rows, err := w.pool.Query(t.Context(), "SELECT id, status, attempts, blocked_by, updated_at FROM "+pgx.Identifier{w.schema, "actions"}.Sanitize()+
		" WHERE merchant_id = $1 AND intent_type = $2 ORDER BY id", w.alpha.MerchantID().UUID(), intentType)
	require.NoError(t, err)
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[waitingOp])
	require.NoError(t, err)
	return out
}

// heldOn is the one holding incident n operations of intentType all wait
// on, each pending; zero until they do.
func heldOn(t *testing.T, w *world, intentType string, n int) billing.IncidentID {
	t.Helper()
	ops := opsOf(t, w, intentType)
	if len(ops) != n {
		return billing.IncidentID{}
	}
	var on uuid.UUID
	for _, op := range ops {
		if op.Status != "pending" || op.BlockedBy == nil || on != uuid.Nil && *op.BlockedBy != on {
			return billing.IncidentID{}
		}
		on = *op.BlockedBy
	}
	return billing.IncidentID(on)
}

// allHeld reports n operations of intentType each pending on the open
// incident of typ and subject at client.
func allHeld(t *testing.T, w *world, client *openrails.Client, intentType string, n int, typ, subject string) bool {
	t.Helper()
	id := heldOn(t, w, intentType, n)
	if id.IsZero() {
		return false
	}
	f := incidentByID(t, client, id)
	return f.Status == billing.IncidentOpen && f.Type == typ && f.Subject == subject
}

// incidentByID is client's incident id as it stands.
func incidentByID(t *testing.T, client *openrails.Client, id billing.IncidentID) billing.Incident {
	t.Helper()
	f, err := invoke[*billing.Incident](t.Context(), client, "GetIncident", id)
	require.NoError(t, err)
	return *f
}

// openIncidentAbout is the one open incident of typ about subject at client.
func openIncidentAbout(t *testing.T, client *openrails.Client, typ, subject string) billing.Incident {
	t.Helper()
	var out []billing.Incident
	for _, f := range incidentsOf(t, client, typ, subject, "") {
		if f.Subject == subject {
			out = append(out, f)
		}
	}
	require.Len(t, out, 1, "one incident for the hold")
	return out[0]
}

// incidentClosed reports the incident no longer open.
func incidentClosed(t *testing.T, client *openrails.Client, id billing.IncidentID) bool {
	t.Helper()
	f, err := invoke[*billing.Incident](t.Context(), client, "GetIncident", id)
	require.NoError(t, err)
	return f.Status != billing.IncidentOpen
}

// destructiveActionCount is alpha's admitted destructive actions.
func destructiveActionCount(t *testing.T, w *world) int {
	t.Helper()
	var n int
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{w.schema, "destructive_actions"}.Sanitize()+" WHERE merchant_id = $1",
		w.alpha.MerchantID().UUID()).Scan(&n))
	return n
}

// nmiMembers lands n members of c's weekly NMI plan through a host's book,
// each schedule paid at its start two days ago, and reads them from NMI with
// no fleet: active, billed by NMI.
func nmiMembers(t *testing.T, c *claimWorld, n int) []billing.CustomerID {
	t.Helper()
	book := billing.DeclaredBilling{}
	var customers []billing.CustomerID
	for range n {
		m := c.schedule(t, c.now.Add(-2*claimDay), c.now.Add(5*claimDay))
		c.p.core.AddScheduleSale(m.schedule, m.start)
		book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: m.customer})
		book.Subscriptions = append(book.Subscriptions, c.subscription(m, "member-"+m.schedule, nil))
		customers = append(customers, m.customer)
	}
	res := c.post(t, book)
	require.Len(t, res.Imported, n, "%v", res.Reasons)
	readNMI(t, c)
	require.Equal(t, n, c.count(t, "subscriptions", "status = 'active' AND provider_read_at IS NOT NULL"), "NMI's reads settle each active")
	return customers
}

// credentialsGone sets up NMI members a person cancels after the PSP's key
// left Vault: the cancels land, and each NMI delete waits on the PSP's
// hold.psp_credentials incident. It returns the world, its fleet, the
// schedules in the order they were canceled, the incident and the NMI
// requests made before the cancels.
func credentialsGone(t *testing.T, members int) (*heldWorld, *river.Client[pgx.Tx], []string, billing.IncidentID, int) {
	t.Helper()
	h := newHeldWorld(t)
	c := h.claimWorld
	var schedules []string
	var subs []billing.SubscriptionID
	for _, customer := range nmiMembers(t, c, members) {
		sub := onlySubscription(t, c.a.alpha, customer)
		subs, schedules = append(subs, sub.ID), append(schedules, *sub.RailSubscriptionID)
	}
	operator(t, c.a.world, "destructive", "arm", merchantRef(c.a.alpha.MerchantID()), "staff cancels are reviewed")
	psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), c.a.alpha, "ListPSPs", billing.PSPListParams{})
	require.NoError(t, err)
	require.Len(t, psps.Items, 1)
	psp := psps.Items[0].ID

	// The operator's key leaves Vault.
	h.putPSP(t, false)
	h.announce(t)
	eventually(t, func() bool { return h.keyConfigured(t) == 0 }, 20*time.Second, 50*time.Millisecond, "the PSP is served without its key")
	calls := len(c.p.core.Calls())
	for _, sub := range subs {
		canceled, err := c.a.alphaRemote.Subscriptions().Cancel(t.Context(), sub, billing.CancelSubscriptionParams{Reason: "support request"})
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, canceled.Status)
		require.True(t, canceled.CancelAtPeriodEnd)
	}
	fleet := quietFleet(t, c.a.world, 1)
	var held billing.IncidentID
	eventually(t, func() bool {
		wakeOperations(t, fleet)
		held = heldOn(t, c.a.world, "provider_cancel", members)
		return !held.IsZero()
	}, 20*time.Second, 50*time.Millisecond, "each delete waits on the PSP's credentials")
	settleOperations(t, fleet)
	f := incidentByID(t, c.a.alpha, held)
	require.Equal(t, incidents.HoldPSPCredentials, f.Type)
	require.Equal(t, psp, *f.PSPID, "the PSP's own hold")
	return h, fleet, schedules, held, calls
}

// putSparePSP writes a second NMI PSP of the merchant, keyed, beside the
// one credentialsGone holds.
func (h *heldWorld) putSparePSP(t *testing.T) {
	t.Helper()
	h.vault.Put(t, "openrails/merchants/"+h.a.alpha.MerchantID().UUID().String()+"/psps/spare", merchantdocs.PSP{
		Rail: "nmi", Environment: string(billing.EnvironmentTest), AccountID: "critical-gateway-spare",
		Settings: map[string]any{"tokenization_key": "critical-collect-key-spare"},
		Secrets:  map[string]string{"webhook_signing_secret": "critical-nmi-webhook-spare", "security_key": "critical-nmi-key-spare"},
	})
}

// spareServed reports the spare PSP served with its key.
func spareServed(t *testing.T, client *openrails.Client) bool {
	t.Helper()
	psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), client, "ListPSPs", billing.PSPListParams{})
	require.NoError(t, err)
	for _, psp := range psps.Items {
		if psp.Key == "spare" {
			return psp.Credentials["security_key"].Configured
		}
	}
	return false
}

func TestBlocks(t *testing.T) {
	t.Run("OR-J62-S01/a-psp-without-credentials-holds-its-operations-on-its-incident-with-no-provider-call", func(t *testing.T) {
		h, fleet, schedules, held, calls := credentialsGone(t, 2)
		c := h.claimWorld
		require.Equal(t, calls, len(c.p.core.Calls()), "nothing reaches NMI")
		schedulesLive(t, c.p, schedules)

		// Nothing polls them: hours on, the overdue scan and their wakes leave
		// them as they are.
		before := opsOf(t, c.a.world, "provider_cancel")
		c.a.clock.Advance(2 * time.Hour)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		wakeOperations(t, fleet)
		settleOperations(t, fleet)
		same(t, before, opsOf(t, c.a.world, "provider_cancel"), "no attempt and no wake")
		require.Equal(t, calls, len(c.p.core.Calls()), "still nothing reaches NMI")

		// One incident holds them, and counts what waits on it.
		f := incidentByID(t, c.a.alpha, held)
		require.Len(t, incidentsOf(t, c.a.alpha, incidents.HoldPSPCredentials, "", ""), 1, "one incident")
		require.Equal(t, billing.IncidentOpen, f.Status)
		require.True(t, f.NeedsPerson)
		require.NotNil(t, f.Hold)
		require.Equal(t, "psp", *f.Hold)
		require.Equal(t, json.Number("2"), f.Evidence["operations"])
		require.Equal(t, map[string]any{"provider_cancel": json.Number("2")}, f.Evidence["by_type"])
		require.Equal(t, held, heldOn(t, c.a.world, "provider_cancel", 2), "each waiting operation names its holding incident")
	})

	t.Run("OR-J62-S02/adding-the-credentials-resolves-its-incident-and-runs-what-waited-in-paced-order", func(t *testing.T) {
		h, fleet, schedules, held, _ := credentialsGone(t, 3)
		c := h.claimWorld
		defer incidents.SetDrainInterval(time.Minute)()
		require.NoError(t, fleet.QueuePause(t.Context(), queueBilling, nil))
		c.a.clock.Advance(2 * time.Hour)

		// The Vault watch corrects the hold while provider dispatch is paused.
		h.putPSP(t, true)
		c.a.clock.Advance(time.Minute)
		eventually(t, func() bool { return incidentClosed(t, c.a.alpha, held) }, 20*time.Second, 50*time.Millisecond, "the credentials resolve the hold")
		ops := opsOf(t, c.a.world, "provider_cancel")
		jobs := map[uuid.UUID]*rivertype.JobRow{}
		for _, job := range operationJobs(t, fleet) {
			var args jobargs.ProviderOperationArgs
			require.NoError(t, json.Unmarshal(job.EncodedArgs, &args))
			if args.Released {
				jobs[args.IntentID] = job
			}
		}
		require.Len(t, jobs, 3)
		first, second, third := jobs[ops[0].ID], jobs[ops[1].ID], jobs[ops[2].ID]
		var databaseNow time.Time
		require.NoError(t, c.a.pool.QueryRow(t.Context(), "SELECT clock_timestamp()").Scan(&databaseNow))
		require.True(t, second.ScheduledAt.After(first.ScheduledAt))
		require.True(t, second.ScheduledAt.After(databaseNow))
		require.True(t, third.ScheduledAt.After(second.ScheduledAt))
		database := incidentDB(t, c.a.world)
		rescue := riverjobs.OperationWakes{DB: database, Clock: c.a.clock, Log: logx.New(nil)}
		before := operationJobs(t, fleet)
		require.NoError(t, rescue.Pass(t.Context()))
		after := operationJobs(t, fleet)
		assert.Len(t, after, len(before), "recovery cannot add pre-slot wakes")
		for _, job := range after {
			if !slices.ContainsFunc(before, func(b *rivertype.JobRow) bool { return b.ID == job.ID }) {
				_, err := fleet.JobDelete(t.Context(), job.ID)
				require.NoError(t, err)
			}
		}

		// Even an explicitly woken job must wait on the action's slot.
		require.NoError(t, fleet.QueueResume(t.Context(), queueBilling, nil))
		_, err := fleet.JobRetry(t.Context(), second.ID)
		require.NoError(t, err)
		var attempted *rivertype.JobRow
		eventually(t, func() bool {
			var err error
			attempted, err = fleet.JobGet(t.Context(), second.ID)
			require.NoError(t, err)
			return snoozed(attempted) || attempted.State == rivertype.JobStateCompleted
		}, 20*time.Second, 50*time.Millisecond, "the worker handles the early wake")
		assert.True(t, snoozed(attempted), "a pre-slot wake waits")
		eventually(t, func() bool { return !c.p.core.ScheduleLive(schedules[0]) }, 20*time.Second, 50*time.Millisecond, "the first slot runs")
		for _, schedule := range schedules[1:] {
			assert.True(t, c.p.core.ScheduleLive(schedule), "later slots have sent no stop")
		}
		if t.Failed() {
			return
		}

		// Model elapsed database time at the remaining slots without waiting
		// out the recovery grace period. Lose the last slot's River wake once
		// any early attempt has snoozed.
		eventually(t, func() bool {
			_, err := fleet.JobDelete(t.Context(), third.ID)
			if errors.Is(err, rivertype.ErrJobRunning) {
				return false
			}
			require.NoError(t, err)
			return true
		}, 20*time.Second, 50*time.Millisecond, "the last slot's wake is deleted")
		actions := pgx.Identifier{c.a.schema, "actions"}.Sanitize()
		ageSlot := func(id uuid.UUID) {
			t.Helper()
			_, err := c.a.pool.Exec(t.Context(), "UPDATE "+actions+" SET dispatch_at = clock_timestamp() - interval '2 hours' WHERE merchant_id = $1 AND id = $2", c.a.alpha.MerchantID().UUID(), id)
			require.NoError(t, err)
		}
		ageSlot(ops[1].ID)
		_, err = fleet.JobRetry(t.Context(), second.ID)
		require.NoError(t, err)
		eventually(t, func() bool { return !c.p.core.ScheduleLive(schedules[1]) }, 20*time.Second, 50*time.Millisecond, "the next slot runs when due")
		ageSlot(ops[2].ID)
		require.NoError(t, rescue.Pass(t.Context()))
		eventually(t, func() bool { return schedulesDeleted(c.p, schedules) }, 20*time.Second, 50*time.Millisecond, "recovery runs the due action whose wake was lost")
		var deleted []string
		for _, call := range c.p.core.CallsTo(http.MethodDelete, "/subscriptions/", nil) {
			deleted = append(deleted, strings.TrimPrefix(call.Path, "/subscriptions/"))
		}
		require.Equal(t, schedules, deleted, "once each, in the order they were queued")
		eventually(t, func() bool {
			for _, op := range opsOf(t, c.a.world, "provider_cancel") {
				if op.Status != "succeeded" || op.BlockedBy != nil {
					return false
				}
			}
			return true
		}, 20*time.Second, 50*time.Millisecond, "each delete is recorded done")
		f := incidentByID(t, c.a.alpha, held)
		require.Equal(t, billing.IncidentResolved, f.Status, "the credentials resolve the hold, which runs what it held")
		require.Nil(t, f.ResolvedBy, "OpenRails resolved it")
	})

	t.Run("OR-J62-S03/a-trip-ends-a-day-on-releasing-what-it-held-with-no-destructive-action", func(t *testing.T) {
		a, p := newNMIWorld(t)
		sub, _ := importNMISchedule(t, a, p, catalog.Field[int]{}, nil)
		schedule := *sub.RailSubscriptionID
		status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/cancel", a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))
		deleteAt := sub.CurrentPeriodEndsAt.Add(-subscriptions.NMIDeleteSafetyMargin)

		// Staff trip the merchant's breaker minutes before the delete is due.
		a.clock.advanceTo(deleteAt.Add(-10 * time.Minute))
		a.setLimits(func(l *destructive.Limits) { l.Merchant.Hour = flat(2) })
		grants := destructiveAccesses(t, a, 3, "lapse-access")
		for _, g := range grants[:2] {
			require.NoError(t, revokeAccess(t.Context(), a.alphaRemote, g))
		}
		requireCode(t, revokeAccess(t.Context(), a.alphaRemote, grants[2]), billing.CodeRateLimitExceeded)
		trip := onlyTrip(t, a.alpha)
		require.Equal(t, "actions", trip.Subject)
		require.NotNil(t, trip.ExpiresAt)

		// The delete comes due while tripped: it waits on the trip.
		fleet := quietFleet(t, a.world)
		a.clock.advanceTo(deleteAt.Add(time.Minute))
		eventually(t, func() bool {
			wakeOperations(t, fleet)
			return heldOn(t, a.world, "provider_cancel", 1) == trip.ID
		}, 20*time.Second, 50*time.Millisecond, "the trip holds the delete")
		settleOperations(t, fleet)
		require.True(t, p.core.ScheduleLive(schedule))
		spent := destructiveActionCount(t, a.world)

		// A day after the trip, with no destructive action asked for, the
		// recheck ends it: its incident resolves and the delete runs once.
		a.clock.advanceTo(trip.ExpiresAt.Add(time.Minute))
		runRegistered(t, fleet, "openrails.hold_recheck", 1)
		eventually(t, func() bool { return !p.core.ScheduleLive(schedule) }, 20*time.Second, 50*time.Millisecond, "the trip's end runs the held delete")
		require.Equal(t, 1, p.core.ScheduleDeletes(schedule))
		ended := incidentByID(t, a.alpha, trip.ID)
		require.Equal(t, billing.IncidentResolved, ended.Status)
		require.True(t, trip.ExpiresAt.Equal(*ended.ResolvedAt), "it ended at its expiry: %s", ended.ResolvedAt)
		require.Nil(t, ended.ResolvedBy, "no person ended it")
		require.Equal(t, spent, destructiveActionCount(t, a.world), "no destructive action ended it")
	})

	t.Run("OR-J62-S04/a-staff-cancel-while-disarmed-cancels-at-once-and-its-provider-stop-runs-on-arming", func(t *testing.T) {
		a, p, sub := nmiMembership(t)
		schedule := *sub.RailSubscriptionID
		canceled, err := a.alphaRemote.Subscriptions().Cancel(t.Context(), sub.ID, billing.CancelSubscriptionParams{Reason: "support request"})
		require.NoError(t, err, "a staff cancel is never refused for the arming")
		require.Equal(t, billing.SubscriptionActive, canceled.Status)
		require.True(t, canceled.CancelAtPeriodEnd)

		// Its NMI delete waits on the arming, sending nothing.
		fleet := quietFleet(t, a.world)
		eventually(t, func() bool {
			wakeOperations(t, fleet)
			return allHeld(t, a.world, a.alpha, "provider_cancel", 1, incidents.HoldControls, incidents.ControlDisarmed)
		}, 20*time.Second, 50*time.Millisecond, "the disarmed merchant holds the delete")
		settleOperations(t, fleet)
		require.True(t, p.core.ScheduleLive(schedule))
		require.Zero(t, p.core.ScheduleDeletes(schedule))
		f := openIncidentAbout(t, a.alpha, incidents.HoldControls, incidents.ControlDisarmed)
		require.EqualValues(t, 1, f.Evidence["operations"])

		// Arming runs it at once, and closes the incident.
		operator(t, a.world, "destructive", "arm", merchantRef(a.alpha.MerchantID()), "the cancel is reviewed")
		eventually(t, func() bool { return !p.core.ScheduleLive(schedule) }, 20*time.Second, 50*time.Millisecond, "arming sends the held delete")
		require.Equal(t, 1, p.core.ScheduleDeletes(schedule))
		require.True(t, incidentClosed(t, a.alpha, f.ID))
	})

	t.Run("OR-J62-S05/a-card-removal-the-writes-hold-runs-when-they-are-raised", func(t *testing.T) {
		a, journal := newNMIWorld(t)
		quietFleet(t, a.world)
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		status, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, billing.CreatePaymentMethodParams{
			PSPID: psps.Items[0].ID, Token: journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"}), BillingDetails: billedTo("US", "10001"),
		})
		require.Equal(t, http.StatusCreated, status, string(raw))
		var method billing.PaymentMethod
		require.NoError(t, json.Unmarshal(raw, &method))
		require.Len(t, journal.core.Vaults(), 1)

		// The merchant's writes go readonly; the customer removes the card.
		operator(t, a.world, "writes", "readonly", merchantRef(a.alpha.MerchantID()), "processor review")
		status, raw = a.request(t, http.MethodDelete, "/v1/me/payment-methods/"+method.ID.String(), a.aliceToken, nil)
		require.Equal(t, http.StatusServiceUnavailable, status, string(raw))
		require.Equal(t, billing.PaymentMethodRemovalPending, readCardRemoval(t, raw).Status)
		require.True(t, allHeld(t, a.world, a.alpha, "method_delete", 1, incidents.HoldControls, incidents.ControlReadonly), "the removal waits on the readonly writes")
		require.Len(t, journal.core.Vaults(), 1, "nothing reaches NMI")
		f := openIncidentAbout(t, a.alpha, incidents.HoldControls, incidents.ControlReadonly)
		require.Equal(t, map[string]any{"method_delete": float64(1)}, f.Evidence["by_type"])

		// Raising the writes runs it, with no new request.
		operator(t, a.world, "writes", "full", merchantRef(a.alpha.MerchantID()), "review done")
		eventually(t, func() bool { return len(journal.core.Vaults()) == 0 }, 20*time.Second, 50*time.Millisecond, "the release removes the card at NMI")
		eventually(t, func() bool {
			ops := opsOf(t, a.world, "method_delete")
			return len(ops) == 1 && ops[0].Status == "succeeded"
		}, 20*time.Second, 50*time.Millisecond, "the removal is recorded done")
		require.True(t, incidentClosed(t, a.alpha, f.ID))
	})

	t.Run("OR-J62-S06/a-customer-cancel-held-by-readonly-writes-runs-once-they-are-limited", func(t *testing.T) {
		a, p := newNMIWorld(t)
		deleteAt, schedules := canceledNMIMemberships(t, a, p)
		operator(t, a.world, "writes", "readonly", merchantRef(a.alpha.MerchantID()), "processor review")
		fleet := quietFleet(t, a.world)
		a.clock.advanceTo(deleteAt.Add(time.Minute))
		eventually(t, func() bool {
			wakeOperations(t, fleet)
			return allHeld(t, a.world, a.alpha, "provider_cancel", 2, incidents.HoldControls, incidents.ControlReadonly)
		}, 20*time.Second, 50*time.Millisecond, "readonly writes hold the customers' deletes")
		settleOperations(t, fleet)
		schedulesLive(t, p, schedules)

		// The writes go limited outside OpenRails, so no change releases the
		// deletes: limited holds no customer's own write, and the recheck of
		// the open holds runs them.
		_, err := a.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{a.schema, "merchants"}.Sanitize()+" SET writes = 'limited' WHERE id = $1", a.alpha.MerchantID().UUID())
		require.NoError(t, err)
		runRegistered(t, fleet, "openrails.hold_recheck", 1)
		eventually(t, func() bool { return schedulesDeleted(p, schedules) }, 20*time.Second, 50*time.Millisecond, "limited writes run the customers' deletes")
		for _, schedule := range schedules {
			require.Equal(t, 1, p.core.ScheduleDeletes(schedule))
		}
	})

	t.Run("OR-J62-S07/a-trip-nothing-waits-on-ends-at-its-lapse-and-closes-its-incident", func(t *testing.T) {
		a := newAuthorityWorld(t, merchantHourly(2))
		grants := destructiveAccesses(t, a, 3, "idle-trip-access")
		for _, g := range grants[:2] {
			require.NoError(t, revokeAccess(t.Context(), a.alphaRemote, g))
		}
		requireCode(t, revokeAccess(t.Context(), a.alphaRemote, grants[2]), billing.CodeRateLimitExceeded)
		trip := onlyTrip(t, a.alpha)
		fleet := quietFleet(t, a.world)

		// A day on, with no destructive action and nothing queued, the
		// recheck ends the trip at its expiry.
		a.clock.advanceTo(trip.ExpiresAt.Add(time.Minute))
		runRegistered(t, fleet, "openrails.hold_recheck", 1)
		ended := incidentByID(t, a.alpha, trip.ID)
		require.Equal(t, billing.IncidentResolved, ended.Status, "the trip ends at its lapse")
		require.True(t, trip.ExpiresAt.Equal(*ended.ResolvedAt), "at its expiry: %s", ended.ResolvedAt)
	})

	t.Run("OR-J62-S08/a-holds-incident-closes-once-nothing-waits-on-it", func(t *testing.T) {
		a, _, sub := nmiMembership(t)
		_, err := a.alphaRemote.Subscriptions().Cancel(t.Context(), sub.ID, billing.CancelSubscriptionParams{Reason: "support request"})
		require.NoError(t, err)
		fleet := quietFleet(t, a.world)
		eventually(t, func() bool {
			wakeOperations(t, fleet)
			return allHeld(t, a.world, a.alpha, "provider_cancel", 1, incidents.HoldControls, incidents.ControlDisarmed)
		}, 20*time.Second, 50*time.Millisecond, "the disarmed merchant holds the delete")
		settleOperations(t, fleet)
		f := openIncidentAbout(t, a.alpha, incidents.HoldControls, incidents.ControlDisarmed)

		// The host cancels the waiting delete in process (a person-only
		// action), the merchant still disarmed: nothing waits on the hold,
		// and the recheck closes its incident.
		op := opsOf(t, a.world, "provider_cancel")[0]
		canceled, err := invoke[*billing.ProviderOperationCancelResult](t.Context(), a.alpha, "CancelProviderOperations", billing.CancelProviderOperationsParams{IDs: []billing.ProviderOperationID{billing.ProviderOperationID(op.ID)}, Reason: "the schedule is stopped by hand"})
		require.NoError(t, err)
		require.Len(t, canceled.Canceled, 1)
		runRegistered(t, fleet, "openrails.hold_recheck", 1)
		require.True(t, incidentClosed(t, a.alpha, f.ID), "with nothing waiting on it, the incident closes")
		require.False(t, destructiveArmed(t, a.world, a.alpha.MerchantID()), "the control itself still holds")
	})

	t.Run("OR-J62-S20/a-stale-psp-holds-the-rebill-it-would-run-and-never-a-customers-purchase", func(t *testing.T) {
		a, p, sub := purchasedMembership(t, 7*24)
		due := *sub.CurrentPeriodEndsAt
		database := incidentDB(t, a.world)
		psp := pspIDOf(t, a.alpha, "stripe").UUID()
		// OpenRails' record of the PSP is out of date, as a failed read past its
		// renewal deadline leaves it.
		raise(t, a.world, database, incidents.Incident{Type: incidents.PSPStale, PSP: &psp, Severity: incidents.Critical,
			Action: "OpenRails' record of stripe is out of date."})
		stale := openIncidentAbout(t, a.alpha, incidents.PSPStale, "")

		// The renewal comes due: OpenRails' rebill waits on the stale PSP,
		// charging nothing.
		a.clock.advanceTo(due)
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		eventually(t, func() bool {
			wakeOperations(t, fleet)
			return heldOn(t, a.world, "subscription_collection", 1) == stale.ID
		}, 20*time.Second, 50*time.Millisecond, "the stale PSP holds the rebill")
		settleOperations(t, fleet)
		require.Len(t, p.effects(t), 1, "the rebill charges nothing")

		// Alice buys something else meanwhile: her own purchase charges at once.
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "stale-pack", DisplayName: "Pack"})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "stale-pack", Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(5_000_000)}})
		require.NoError(t, err)
		input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(decUSD(5_000_000)),
			Payment: &billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "stale-psp-purchase"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		require.Equal(t, billing.InvoicePaid, paidCheckoutInvoiceOf(t, a.alpha, raw).Status)
		require.Len(t, p.effects(t), 2, "the purchase charged")
		require.Equal(t, stale.ID, heldOn(t, a.world, "subscription_collection", 1), "the rebill still waits")

		// The PSP is caught up: its incident resolves and the rebill runs.
		require.NoError(t, database.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
			_, err := incidents.Resolve(ctx, database.Gen(ctx), a.alpha.MerchantID().UUID(), incidents.PSPStale, &psp, "")
			return err
		}))
		eventually(t, func() bool { return len(p.effects(t)) == 3 }, 20*time.Second, 50*time.Millisecond, "the released rebill charges")
		require.Equal(t, billing.IncidentResolved, incidentByID(t, a.alpha, stale.ID).Status)
	})

	t.Run("OR-J62-S19/a-psps-hold-leaves-another-psps-writes-alone", func(t *testing.T) {
		h, fleet, schedules, held, _ := credentialsGone(t, 2)
		c := h.claimWorld
		h.putSparePSP(t)
		h.announce(t)
		eventually(t, func() bool { return spareServed(t, c.a.alpha) }, 20*time.Second, 50*time.Millisecond, "the spare PSP is served with its key")

		// Alice saves a card on the spare PSP and removes it: its NMI delete
		// runs at once, the held PSP's hold no business of it.
		status, raw := c.a.request(t, http.MethodPost, "/v1/me/payment-methods", c.a.aliceToken, billing.CreatePaymentMethodParams{
			PSPID: pspIDOf(t, c.a.alpha, "spare"), Token: c.p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"}), BillingDetails: billedTo("US", "10001"),
		})
		require.Equal(t, http.StatusCreated, status, string(raw))
		var method billing.PaymentMethod
		require.NoError(t, json.Unmarshal(raw, &method))
		vaults := len(c.p.core.Vaults())
		status, raw = c.a.request(t, http.MethodDelete, "/v1/me/payment-methods/"+method.ID.String(), c.a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Len(t, c.p.core.Vaults(), vaults-1, "the spare PSP's removal reaches NMI")
		removed := opsOf(t, c.a.world, "method_delete")
		require.Len(t, removed, 1)
		require.Equal(t, "succeeded", removed[0].Status)
		require.Nil(t, removed[0].BlockedBy)

		// The held PSP's deletes still wait on its incident, untried.
		wakeOperations(t, fleet)
		settleOperations(t, fleet)
		require.Equal(t, held, heldOn(t, c.a.world, "provider_cancel", 2))
		schedulesLive(t, c.p, schedules)
		require.Empty(t, c.p.core.CallsTo(http.MethodDelete, "/subscriptions/", nil), "nothing of the held PSP reaches NMI")

		defer incidents.SetDrainInterval(4 * time.Second)()
		h.putPSP(t, true)
		h.announce(t)
		eventually(t, func() bool { return incidentClosed(t, c.a.alpha, held) }, 20*time.Second, 50*time.Millisecond, "the original PSP's credentials release its deletes")
		settleOperations(t, fleet)
		for _, schedule := range schedules {
			require.False(t, c.p.core.ScheduleLive(schedule))
			require.Equal(t, 1, c.p.core.ScheduleDeletes(schedule))
		}
		var slot *time.Time
		require.NoError(t, c.a.pool.QueryRow(t.Context(), "SELECT dispatch_at FROM "+pgx.Identifier{c.a.schema, "actions"}.Sanitize()+
			" WHERE merchant_id = $1 AND id = $2", c.a.alpha.MerchantID().UUID(), removed[0].ID).Scan(&slot))
		require.Nil(t, slot, "a removal that never waited on a hold has no dispatch slot")
	})

	t.Run("OR-J62-S22/a-refused-key-holds-an-nmi-cancel-until-a-new-key-runs-it", func(t *testing.T) {
		h := newHeldWorld(t)
		c := h.claimWorld
		sub := onlySubscription(t, c.a.alpha, nmiMembers(t, c, 1)[0])
		schedules := []string{*sub.RailSubscriptionID}
		operator(t, c.a.world, "destructive", "arm", merchantRef(c.a.alpha.MerchantID()), "staff cancel is reviewed")
		// The key reads but NMI refuses its write.
		c.p.core.Intercept(func(r *http.Request) bool {
			return r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/subscriptions/") && r.Header.Get("Authorization") == "critical-nmi-key"
		}, func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
			return answer(r, http.StatusUnauthorized, `{"type":"error","error_code":"unauthorized","message":"Authentication failed"}`), nil
		})
		canceled, err := c.a.alphaRemote.Subscriptions().Cancel(t.Context(), sub.ID, billing.CancelSubscriptionParams{Reason: "support request"})
		require.NoError(t, err)
		require.True(t, canceled.CancelAtPeriodEnd)

		fleet := quietFleet(t, c.a.world, 1)
		for range 4 {
			wakeOperations(t, fleet)
			settleOperations(t, fleet)
		}
		held := heldOn(t, c.a.world, "provider_cancel", 1)
		require.False(t, held.IsZero(), "the cancel still waits on its PSP: %+v", opsOf(t, c.a.world, "provider_cancel"))
		require.Contains(t, operationRow(t, c.a.world, opsOf(t, c.a.world, "provider_cancel")[0].ID).LastFailureReason, "delete_subscription refused credentials")
		f := incidentByID(t, c.a.alpha, held)
		same(t, incidents.HoldPSPCredentials, f.Type)
		same(t, billing.IncidentOpen, f.Status)
		same(t, ptr(sub.PSPID), f.PSPID)
		schedulesLive(t, c.p, schedules)
		deletes := len(c.p.core.CallsTo(http.MethodDelete, "/subscriptions/", nil))

		runRegistered(t, fleet, "openrails.hold_recheck", 1)
		same(t, held, heldOn(t, c.a.world, "provider_cancel", 1))
		same(t, deletes, len(c.p.core.CallsTo(http.MethodDelete, "/subscriptions/", nil)))

		h.putPSPKey(t, "critical-nmi-key-rotated")
		h.announce(t)
		eventually(t, func() bool {
			ops := opsOf(t, c.a.world, "provider_cancel")
			return schedulesDeleted(c.p, schedules) && len(ops) == 1 && ops[0].Status == "succeeded"
		}, 20*time.Second, 50*time.Millisecond, "the new key runs the cancel")
		same(t, deletes+1, len(c.p.core.CallsTo(http.MethodDelete, "/subscriptions/", nil)))
		same(t, billing.IncidentResolved, incidentByID(t, c.a.alpha, held).Status)
	})

	t.Run("OR-J62-S23/credential-refusal-during-recurring-preflight-holds-the-renewal-without-counting-a-decline", func(t *testing.T) {
		h := newHeldWorld(t)
		c := h.claimWorld
		h.takeNewPayments(t)
		sub := nmiEngineMembershipOn(t, c.a, c.p, 7*24)
		due := *sub.CurrentPeriodEndsAt
		c.a.clock.advanceTo(due)
		arrivals := len(c.p.core.Arrivals())
		var preflight atomic.Bool
		t.Cleanup(failpoint.Set(func(_ context.Context, site failpoint.Site) error {
			if site.Point == failpoint.BeforeProvider && site.Kind == "subscription_collection" && site.Subscription == sub.ID.UUID() {
				preflight.Store(true)
			}
			return nil
		}))
		c.p.core.Intercept(func(r *http.Request) bool {
			return preflight.Load() && r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/customers/") &&
				r.Header.Get("Authorization") == "critical-nmi-key"
		}, func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
			return answer(r, http.StatusUnauthorized, `{"error_code":"unauthorized","message":"Authentication failed"}`), nil
		})

		fleet := quietFleet(t, c.a.world, 1)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		for range 3 {
			wakeOperations(t, fleet)
			settleOperations(t, fleet)
		}
		held := heldOn(t, c.a.world, "subscription_collection", 1)
		require.False(t, held.IsZero(), "the renewal waits on its PSP: %+v", opsOf(t, c.a.world, "subscription_collection"))
		op := opsOf(t, c.a.world, "subscription_collection")[0]
		require.Contains(t, operationRow(t, c.a.world, op.ID).LastFailureReason, "NMI renewal refused credentials")
		require.Zero(t, op.Attempts)
		f := incidentByID(t, c.a.alpha, held)
		same(t, incidents.HoldPSPCredentials, f.Type)
		same(t, billing.IncidentOpen, f.Status)
		same(t, ptr(sub.PSPID), f.PSPID)
		for _, call := range c.p.core.Arrivals()[arrivals:] {
			require.False(t, call.API == "direct", "no sale is sent while the key is refused")
		}
		current, err := c.a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		same(t, billing.SubscriptionActive, current.Status)
		require.Nil(t, current.Dunning)
		sameInstant(t, due, *current.CurrentPeriodEndsAt)

		h.putPSPKey(t, "critical-nmi-key-rotated")
		h.announce(t)
		eventually(t, func() bool {
			current, err = c.a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			require.NoError(t, err)
			return current.CurrentPeriodEndsAt != nil && current.CurrentPeriodEndsAt.After(due)
		}, 20*time.Second, 50*time.Millisecond, "the new key runs the renewal")
		settleOperations(t, fleet)
		same(t, billing.SubscriptionActive, current.Status)
		sameInstant(t, due.Add(7*24*time.Hour), *current.CurrentPeriodEndsAt)
		same(t, 1, len(sentWith(c.p, "sale", "critical-nmi-key-rotated")))
		same(t, billing.InvoicePaid, renewalInvoice(t, c.a, sub.ID, due).Status)
		same(t, billing.IncidentResolved, incidentByID(t, c.a.alpha, held).Status)
	})

	t.Run("OR-J62-S26/a-refused-key-holds-an-accepted-saved-card-sale-until-rotation", func(t *testing.T) {
		h := newHeldWorld(t)
		c := h.claimWorld
		h.takeNewPayments(t)
		a, p := c.a, c.p
		method := saveStoredCard(t, a, a.aliceToken, onlyPSP(t, a.alpha),
			p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242"}))
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
			Key: "held-sale", DisplayName: "Held sale", Ownership: catalog.OwnershipConsumable,
		})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: product.ID, Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(5_000_000)},
		})
		require.NoError(t, err)

		sales := len(p.core.Sales())
		p.core.Intercept(nmiSaleRequest, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			form, err := url.ParseQuery(string(body))
			if err != nil {
				return nil, err
			}
			if form.Get("security_key") == "critical-nmi-key" && form.Get("type") == "sale" {
				return answer(r, http.StatusOK, "response=3&response_code=300&responsetext=Invalid+security+key"), nil
			}
			return serve(), nil
		})
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: price.ID}},
			ExpectedTotal: ptr(decUSD(5_000_000)),
			Payment:       &billing.PaymentParams{PaymentMethodID: &method.ID},
		}, map[string]string{"Idempotency-Key": "held-sale"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		session := readCheckout(t, raw)
		held := heldOn(t, a.world, "card_sale", 1)
		require.False(t, held.IsZero())
		op := opsOf(t, a.world, "card_sale")[0]
		require.Zero(t, op.Attempts)
		var submitted bool
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT result_evidence ? 'sale_submitted' OR result_evidence ? 'submitted_at' FROM "+
			pgx.Identifier{a.schema, "actions"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
			a.alpha.MerchantID().UUID(), op.ID).Scan(&submitted))
		require.False(t, submitted, "proven refusal removes the submission fence")
		require.Len(t, p.core.Sales(), sales)

		fleet := quietFleet(t, a.world, 1)
		h.putPSPKey(t, "critical-nmi-key-rotated")
		h.announce(t)
		eventually(t, func() bool {
			current, err := a.alpha.Checkouts().Get(t.Context(), session.ID)
			require.NoError(t, err)
			return current.Status == billing.CheckoutSessionComplete
		}, 20*time.Second, 50*time.Millisecond, "the existing operation runs after rotation")
		settleOperations(t, fleet)
		require.Len(t, p.core.Sales(), sales+1)
		same(t, billing.IncidentResolved, incidentByID(t, a.alpha, held).Status)
	})

	t.Run("OR-J62-S24/a-refused-key-holds-a-staff-refund-and-a-new-key-refunds-it-once", func(t *testing.T) {
		h := newHeldWorld(t)
		c := h.claimWorld
		h.takeNewPayments(t)
		sub := nmiEngineMembershipOn(t, c.a, c.p, 7*24)
		armDestructive(t, c.a, true)
		paid, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), c.a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: sub.ID})
		require.NoError(t, err)
		require.Len(t, paid.Items, 1)
		charge := paid.Items[0]
		refundPath := "/payments/" + charge.TransactionID + "/refund"
		c.p.core.Intercept(func(r *http.Request) bool {
			return r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, refundPath) &&
				r.Header.Get("Authorization") == "critical-nmi-key"
		}, func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
			return answer(r, http.StatusUnauthorized, `{"error_code":"unauthorized","message":"Authentication failed"}`), nil
		})
		refund, err := c.a.alpha.Payments().Refund(t.Context(), charge.ID, billing.RefundPaymentParams{Full: true, Reason: "Customer requested a refund"}, openrails.WithIdempotencyKey("s24-refund"))
		require.NoError(t, err)

		fleet := quietFleet(t, c.a.world, 1)
		wakeOperations(t, fleet)
		settleOperations(t, fleet)
		held := heldOn(t, c.a.world, "refund", 1)
		require.False(t, held.IsZero(), "the refund waits on its PSP: %+v", opsOf(t, c.a.world, "refund"))
		require.Contains(t, operationRow(t, c.a.world, opsOf(t, c.a.world, "refund")[0].ID).LastFailureReason, "nmi refund refused credentials")
		f := incidentByID(t, c.a.alpha, held)
		same(t, incidents.HoldPSPCredentials, f.Type)
		same(t, billing.IncidentOpen, f.Status)
		same(t, charge.PSPID, f.PSPID)
		pending, err := c.a.alpha.Payments().Get(t.Context(), refund.ID)
		require.NoError(t, err)
		same(t, billing.PaymentPending, pending.Status)
		same(t, 0, len(c.p.core.CallsTo(http.MethodPost, refundPath, nil)))

		h.putPSPKey(t, "critical-nmi-key-rotated")
		h.announce(t)
		eventually(t, func() bool {
			ops := opsOf(t, c.a.world, "refund")
			return len(ops) == 1 && ops[0].Status == "succeeded"
		}, 20*time.Second, 50*time.Millisecond, "the new key runs the refund")
		same(t, 1, len(c.p.core.CallsTo(http.MethodPost, refundPath, nil)))
		completed, err := c.a.alpha.Payments().Get(t.Context(), refund.ID)
		require.NoError(t, err)
		same(t, billing.PaymentSucceeded, completed.Status)
		same(t, billing.IncidentResolved, incidentByID(t, c.a.alpha, held).Status)
	})

	t.Run("OR-J62-S25/a-lost-renewal-answer-stays-in-verification-when-credentials-are-refused", func(t *testing.T) {
		a, p, sub := nmiEngineMembership(t)
		sales := len(p.charges())
		p.core.Intercept(nmiSaleRequest, func(_ *http.Request, serve func() *http.Response) (*http.Response, error) {
			require.NoError(t, serve().Body.Close())
			return nil, errors.New("lost renewal response")
		})
		row := executeEngineRenewal(t, a, sub)
		require.Equal(t, intents.StatusUnknownNeedsVerify, row.Status)
		require.Len(t, p.charges(), sales+1)

		verify := func() {
			rt := internalengine.Graph(a.engine).Runtime
			require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
				var err error
				row, err = rt.IntentRunner().VerifyByID(ctx, row.ID)
				return err
			}))
		}
		refuseNMI(p.core, "critical-nmi-key")
		a.clock.Advance(intents.LostSubmissionSettle)
		verify()
		require.Equal(t, intents.StatusUnknownNeedsVerify, row.Status)
		require.NotEmpty(t, intents.EvidenceString(row, "submitted_at"))
		require.Nil(t, row.BlockedBy)
		require.Len(t, p.charges(), sales+1)

		p.core.ClearIntercepts()
		verify()
		require.Equal(t, intents.StatusSucceeded, row.Status)
		require.Len(t, p.charges(), sales+1)
		same(t, billing.InvoicePaid, renewalInvoice(t, a, sub.ID, *sub.CurrentPeriodEndsAt).Status)
	})
}

// holdKind is the type and subject of the incident id, as its row stands.
func holdKind(t *testing.T, w *world, id uuid.UUID) (typ, subject string) {
	t.Helper()
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT type, subject FROM "+pgx.Identifier{w.schema, "incidents"}.Sanitize()+" WHERE id = $1", id).Scan(&typ, &subject))
	return typ, subject
}
