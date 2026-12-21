//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/reconcile"
)

// nmiEnds is alice's weekly NMI schedule, imported paid once, on a merchant
// whose destructive actions are armed and whose writes are full.
type nmiEnds struct {
	a        *authorityWorld
	p        *nmiJournal
	sub      *billing.Subscription
	schedule string
	vault    string
	due      time.Time
}

func newNMIEnds(t *testing.T) *nmiEnds {
	t.Helper()
	a, p, sub := nmiMembership(t)
	armDestructive(t, a, true)
	schedule := *sub.RailSubscriptionID
	return &nmiEnds{a: a, p: p, sub: sub, schedule: schedule, vault: p.core.Schedule(schedule).Vault, due: *sub.CurrentPeriodEndsAt}
}

// declineRenewal has NMI decline the schedule's renewal with code and the
// fleet read it past NMI's rebill deadline.
func (n *nmiEnds) declineRenewal(t *testing.T, fleet *river.Client[pgx.Tx], code string) {
	t.Helper()
	n.p.core.EditVault(n.vault, func(v *nmimock.Vault) { v.Card.Decline = code })
	n.a.clock.advanceTo(n.due.Add(25 * time.Hour))
	require.NotEmpty(t, n.p.core.RunDue())
	require.NoError(t, n.p.persist(t.Context()))
	runRegistered(t, fleet, "openrails.billing_pass", 1)
}

// dunToEnd has OpenRails dun NMI's failed rebill, every retry declining,
// until the dunning ends the subscription.
func (n *nmiEnds) dunToEnd(t *testing.T, fleet *river.Client[pgx.Tx]) {
	t.Helper()
	subscriptionState(t, n.a, n.sub.ID, "past_due")
	for range 12 {
		cur, err := n.a.alpha.Subscriptions().Get(t.Context(), n.sub.ID)
		require.NoError(t, err)
		if cur.Status == billing.SubscriptionEnded {
			return
		}
		require.NotNil(t, cur.Dunning, "status %s", cur.Status)
		require.NotNil(t, cur.Dunning.NextRetryAt)
		// NMI's decline is read past its rebill deadline, after the first
		// retry fell due: that one runs at once.
		if at := cur.Dunning.NextRetryAt.Add(time.Minute); at.After(n.a.clock.Now()) {
			n.a.clock.advanceTo(at)
		}
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		wakeOperations(t, fleet)
		eventually(t, func() bool {
			next, err := n.a.alpha.Subscriptions().Get(t.Context(), n.sub.ID)
			return err == nil && (next.Status == billing.SubscriptionEnded || next.Dunning != nil && next.Dunning.Attempts > cur.Dunning.Attempts)
		}, 20*time.Second, 20*time.Millisecond, "the retry is counted")
	}
	t.Fatal("failed dunning ends it")
}

// intents counts the subscription's provider operations of type in status
// ("" for any).
func (n *nmiEnds) intents(t *testing.T, intentType, status string) int {
	t.Helper()
	var count int
	require.NoError(t, n.a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{n.a.schema, "actions"}.Sanitize()+
		" WHERE merchant_id = $1 AND subscription_id = $2 AND intent_type = $3 AND ($4 = '' OR status = $4)",
		n.a.alpha.MerchantID().UUID(), n.sub.ID.UUID(), intentType, status).Scan(&count))
	return count
}

// restart starts alpha's engine again with its NMI PSP connected or not, as
// an operator changing its credentials does, and a fleet on it.
func (n *nmiEnds) restart(t *testing.T, fleet *river.Client[pgx.Tx], connected bool) *river.Client[pgx.Tx] {
	t.Helper()
	if connected {
		return connectNMI(t, n.a, fleet)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, fleet.StopAndCancel(ctx))
	require.NoError(t, n.a.engine.Close(t.Context()))
	m := cfgMerchant(n.a.cfg, "alpha")
	m.PSPs = billing.PSPs{"nmi": billing.NMIPSP{GatewayID: "critical-gateway", Environment: billing.EnvironmentTest}.PSPConfig()}
	setCfgMerchant(&n.a.cfg, "alpha", m)
	var err error
	n.a.engine, err = embedded.New(t.Context(), n.a.cfg, n.a.deps)
	require.NoError(t, err)
	n.a.applyAllowances()
	n.a.alpha, err = declaredMerchant(n.a.engine, "alpha")
	require.NoError(t, err)
	return quietFleet(t, n.a.world)
}

// newCard saves alice a new NMI card and puts the subscription on it.
func (n *nmiEnds) newCard(t *testing.T) {
	t.Helper()
	psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), n.a.alpha, "ListPSPs", billing.PSPListParams{})
	require.NoError(t, err)
	status, raw := n.a.request(t, http.MethodPost, "/v1/me/payment-methods", n.a.aliceToken, billing.CreatePaymentMethodParams{PSPID: psps.Items[0].ID,
		Token: n.p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "1881", Exp: "1235"}), BillingDetails: billedTo("US", "10001")})
	require.Equal(t, http.StatusCreated, status, string(raw))
	var method billing.PaymentMethod
	require.NoError(t, json.Unmarshal(raw, &method))
	status, raw = n.a.request(t, http.MethodPut, "/v1/me/subscriptions/"+n.sub.ID.String()+"/payment-method", n.a.aliceToken, billing.SetSubscriptionPaymentMethodParams{PaymentMethodID: &method.ID})
	require.Equal(t, http.StatusOK, status, string(raw))
}

func (n *nmiEnds) paused(t *testing.T, want bool, why string) {
	t.Helper()
	eventually(t, func() bool { return n.p.core.Schedule(n.schedule).Paused == want }, 20*time.Second, 20*time.Millisecond, why)
}

func (n *nmiEnds) finishDelete(t *testing.T, fleet *river.Client[pgx.Tx]) {
	t.Helper()
	// The pass can wake the delete before its cooling-off ends.
	// Let River record that snooze before moving the business clock.
	settleOperations(t, fleet)
	var due time.Time
	require.NoError(t, n.a.pool.QueryRow(t.Context(), "SELECT next_attempt_at FROM "+booksTable(n.a.world, "actions")+
		" WHERE merchant_id = $1 AND subscription_id = $2 AND intent_type = 'provider_cancel'",
		n.a.alpha.MerchantID().UUID(), n.sub.ID.UUID()).Scan(&due))
	if due.After(n.a.clock.Now()) {
		n.a.clock.advanceTo(due)
	}
	wakeOperations(t, fleet)
	eventually(t, func() bool { return n.intents(t, "provider_cancel", "succeeded") == 1 }, 20*time.Second, 20*time.Millisecond, "the delete is recorded done")
}

func TestNMIScheduleEnds(t *testing.T) {
	t.Run("OR-J16-S73/an-nmi-schedule-whose-dunning-fails-ends-and-its-delete-is-sent-under-full-writes", func(t *testing.T) {
		n := newNMIEnds(t)
		fleet := startFleet(t, n.a.world)
		n.declineRenewal(t, fleet, "202")
		n.dunToEnd(t, fleet)
		require.False(t, entitled(t, n.a.alpha, n.sub.CustomerID, "nmi:member"))
		require.Equal(t, 1, n.intents(t, "provider_cancel", ""), "ending it queues the NMI schedule's delete")
		require.True(t, n.p.core.ScheduleLive(n.schedule))

		// A limited posture holds a system delete; full sends it.
		setPosture(t, n.a, "limited")
		n.a.clock.Advance(8 * 24 * time.Hour)
		wakeOperations(t, fleet)
		settleOperations(t, fleet)
		require.True(t, n.p.core.ScheduleLive(n.schedule), "writes limited: nothing is sent")
		setPosture(t, n.a, "full")
		n.a.clock.Advance(24 * time.Hour) // past the hold's next look
		wakeOperations(t, fleet)
		eventually(t, func() bool { return !n.p.core.ScheduleLive(n.schedule) }, 20*time.Second, 20*time.Millisecond, "writes full, armed: NMI deletes the schedule")
		eventually(t, func() bool { return n.intents(t, "provider_cancel", "succeeded") == 1 }, 20*time.Second, 20*time.Millisecond, "the delete is recorded done")
	})

	t.Run("OR-J16-S74/a-card-to-replace-pauses-its-nmi-schedule", func(t *testing.T) {
		t.Run("a-new-card-resumes-it", func(t *testing.T) {
			n := newNMIEnds(t)
			fleet := startFleet(t, n.a.world)
			n.declineRenewal(t, fleet, "222")
			subscriptionSubState(t, n.a, n.sub.ID, "past_due", "awaiting_method")
			wakeOperations(t, fleet)
			n.paused(t, true, "NMI is told to stop charging the card")
			eventually(t, func() bool { return n.intents(t, "nmi_schedule_pause", "succeeded") == 1 }, 20*time.Second, 20*time.Millisecond)

			// Inside the wait, the customer puts a new card on it.
			n.newCard(t)
			require.NotEqual(t, n.vault, n.p.core.Schedule(n.schedule).Vault, "the schedule moves to the new card first")
			wakeOperations(t, fleet)
			n.paused(t, false, "with the new card on it, NMI bills the schedule again")
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			wakeOperations(t, fleet)
			subscriptionState(t, n.a, n.sub.ID, "active")
		})

		t.Run("a-schedule-nmi-paused-resumes-on-a-new-card", func(t *testing.T) {
			n := newNMIEnds(t)
			fleet := startFleet(t, n.a.world)
			require.Nil(t, n.sub.Dunning, "the schedule has no dunning case to wake")
			// NMI's card updater paused the schedule on a closed account.
			n.p.core.EditSchedule(n.schedule, func(s *nmimock.Schedule) { s.Paused = true })
			n.newCard(t)
			require.NotEqual(t, n.vault, n.p.core.Schedule(n.schedule).Vault, "the schedule moves to the new card first")
			wakeOperations(t, fleet)
			n.paused(t, false, "a schedule NMI paused resumes once a new card is on it")
			eventually(t, func() bool { return n.intents(t, "nmi_schedule_pause", "succeeded") == 1 }, 20*time.Second, 20*time.Millisecond)
			active := subscriptionState(t, n.a, n.sub.ID, "active")
			require.False(t, active.CancelAtPeriodEnd)
		})

		t.Run("an-expired-wait-ends-it-and-deletes-the-schedule", func(t *testing.T) {
			n := newNMIEnds(t)
			fleet := quietFleet(t, n.a.world)
			n.declineRenewal(t, fleet, "222")
			subscriptionSubState(t, n.a, n.sub.ID, "past_due", "awaiting_method")
			wakeOperations(t, fleet)
			n.paused(t, true, "NMI is told to stop charging the card")
			settleOperations(t, fleet)
			sales := len(n.p.core.Sales())
			n.a.clock.Advance(30 * 24 * time.Hour)
			require.Empty(t, n.p.core.RunDue(), "a paused schedule charges nothing")
			require.Len(t, n.p.core.Sales(), sales)
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			subscriptionState(t, n.a, n.sub.ID, "ended")
			require.Equal(t, 1, n.intents(t, "provider_cancel", ""))
			n.finishDelete(t, fleet)
			require.False(t, n.p.core.ScheduleLive(n.schedule), "the ended wait deletes the schedule")
		})
	})

	t.Run("OR-J15-S85/an-end-on-a-stale-record-waits-for-a-read-of-the-provider", func(t *testing.T) {
		n := newNMIEnds(t)
		fleet := startFleet(t, n.a.world)
		n.declineRenewal(t, fleet, "222")
		subscriptionSubState(t, n.a, n.sub.ID, "past_due", "awaiting_method")
		settleOperations(t, fleet)

		// The PSP's credentials go: its catch-up cannot read it, and it is
		// stale from then.
		fleet = n.restart(t, fleet, false)
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), n.a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		_, err = fleet.Insert(t.Context(), reconcile.CatchUpArgs{MerchantID: n.a.alpha.MerchantID().UUID(), PSPID: psps.Items[0].ID.UUID()}, nil)
		require.NoError(t, err)
		catchUpsSettled(t, fleet)
		require.False(t, pspFreshness(t, n.a.alpha, "nmi").Current)

		// The wait for a card outlives its window while nothing can be read:
		// armed, writes full, it neither ends nor queues a delete.
		n.a.clock.Advance(24 * 24 * time.Hour)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		settleOperations(t, fleet)
		held, err := n.a.alpha.Subscriptions().Get(t.Context(), n.sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionPastDue, held.Status, "nothing ends on a record that stops short of the decision")
		require.NotNil(t, held.DunningState)
		require.Equal(t, billing.DunningStateAwaitingMethod, *held.DunningState, "nothing ends on a record that stops short of the decision")
		require.True(t, entitled(t, n.a.alpha, n.sub.CustomerID, "nmi:member"), "access stays")
		require.Zero(t, n.intents(t, "provider_cancel", ""), "nothing is queued for NMI")

		// Connected again, the catch-up reads the gap; then the pass decides
		// on what it read: NMI took no payment, the wait is over.
		fleet = n.restart(t, fleet, true)
		n.a.clock.Advance(time.Hour)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		eventually(t, func() bool { return pspFreshness(t, n.a.alpha, "nmi").Current }, 20*time.Second, 20*time.Millisecond, "the catch-up reads the gap")
		catchUpsSettled(t, fleet)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		subscriptionState(t, n.a, n.sub.ID, "ended")
		require.Equal(t, 1, n.intents(t, "provider_cancel", ""), "read first, then the delete")
	})
}
