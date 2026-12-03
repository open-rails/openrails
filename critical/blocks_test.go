//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/nmimock"
)

// waitingOp is one provider operation as its ledger row stands.
type waitingOp struct {
	ID        uuid.UUID
	Status    string
	Attempts  int
	BlockedBy *string
	UpdatedAt time.Time
}

// opsOf are alpha's operations of intentType, oldest first.
func opsOf(t *testing.T, w *world, intentType string) []waitingOp {
	t.Helper()
	rows, err := w.pool.Query(t.Context(), "SELECT id, status, attempts, blocked_by, updated_at FROM "+pgx.Identifier{w.schema, "provider_intents"}.Sanitize()+
		" WHERE merchant_id = $1 AND intent_type = $2 ORDER BY id", w.alpha.MerchantID().UUID(), intentType)
	require.NoError(t, err)
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[waitingOp])
	require.NoError(t, err)
	return out
}

// allBlocked reports n operations of intentType, each pending on cause.
func allBlocked(t *testing.T, w *world, intentType string, n int, cause string) bool {
	t.Helper()
	ops := opsOf(t, w, intentType)
	if len(ops) != n {
		return false
	}
	for _, op := range ops {
		if op.Status != "pending" || op.BlockedBy == nil || *op.BlockedBy != cause {
			return false
		}
	}
	return true
}

// causeFinding is the one finding of findingType at client.
func causeFinding(t *testing.T, client *openrails.Client, findingType string) billing.Finding {
	t.Helper()
	page, err := invoke[*billing.ListPage[billing.Finding]](t.Context(), client, "ListFindings", billing.FindingListParams{Type: findingType})
	require.NoError(t, err)
	require.Len(t, page.Items, 1, "one finding for the cause")
	return page.Items[0]
}

// findingClosed reports the finding resolved.
func findingClosed(t *testing.T, client *openrails.Client, id billing.FindingID) bool {
	t.Helper()
	f, err := invoke[*billing.Finding](t.Context(), client, "GetFinding", id)
	require.NoError(t, err)
	return f.ResolvedAt != nil
}

// serialFleet is a started fleet of one worker and no periodic pass: it runs
// what is available one job at a time, in River's order.
func serialFleet(t *testing.T, w *world) *river.Client[pgx.Tx] {
	t.Helper()
	fleet := hostFleet(t, w, 1)
	fleet.PeriodicJobs().Clear()
	require.NoError(t, w.engine.Start(t.Context()))
	require.NoError(t, fleet.Start(t.Context()))
	return fleet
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
	require.Equal(t, n, c.count(t, "subscriptions", "status = 'active'"), "NMI's reads settle each active")
	return customers
}

// credentialsGone is two NMI members a person cancels after the PSP's key
// left Vault: the cancels land, and each NMI delete waits on the PSP's
// credentials. It returns the world, its fleet, the schedules in the order
// they were canceled, the cause and the NMI requests made before the cancels.
func credentialsGone(t *testing.T) (*heldWorld, *river.Client[pgx.Tx], []string, string, int) {
	t.Helper()
	h := newHeldWorld(t)
	c := h.claimWorld
	var schedules []string
	var subs []billing.SubscriptionID
	for _, customer := range nmiMembers(t, c, 2) {
		sub := onlySubscription(t, c.a.alpha, customer)
		subs, schedules = append(subs, sub.ID), append(schedules, *sub.RailSubscriptionID)
	}
	operator(t, c.a.world, "destructive", "arm", "alpha", "staff cancels are reviewed")
	psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), c.a.alpha, "ListPSPs", billing.PSPListParams{})
	require.NoError(t, err)
	require.Len(t, psps.Items, 1)
	cause := "psp.credentials:" + psps.Items[0].ID.UUID().String()

	// The operator's key leaves Vault.
	h.putPSP(t, false)
	h.announce(t)
	require.Eventually(t, func() bool { return h.keyConfigured(t) == 0 }, 20*time.Second, 50*time.Millisecond, "the PSP is served without its key")
	calls := len(c.p.core.Calls())
	for _, sub := range subs {
		canceled, err := c.a.alphaRemote.Subscriptions().Cancel(t.Context(), sub, billing.CancelSubscriptionParams{Reason: "support request"})
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionCanceled, canceled.Status)
	}
	fleet := serialFleet(t, c.a.world)
	require.Eventually(t, func() bool {
		wakeOperations(t, fleet)
		return allBlocked(t, c.a.world, "nmi_delete_subscription", 2, cause)
	}, 20*time.Second, 50*time.Millisecond, "each delete waits on the PSP's credentials")
	settleOperations(t, fleet)
	return h, fleet, schedules, cause, calls
}

func TestBlocks(t *testing.T) {
	t.Run("OR-J62-S01/a-psp-without-credentials-holds-its-operations-on-them-with-no-provider-call-and-one-finding", func(t *testing.T) {
		h, fleet, schedules, cause, calls := credentialsGone(t)
		c := h.claimWorld
		require.Equal(t, calls, len(c.p.core.Calls()), "nothing reaches NMI")
		schedulesLive(t, c.p, schedules)

		// Nothing polls them: hours on, the overdue scan and their wakes leave
		// them as they are.
		before := opsOf(t, c.a.world, "nmi_delete_subscription")
		advanceTo(c.a.world, c.a.clock.Now().Add(2*time.Hour))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		wakeOperations(t, fleet)
		settleOperations(t, fleet)
		require.Equal(t, before, opsOf(t, c.a.world, "nmi_delete_subscription"), "no attempt and no wake")
		require.Equal(t, calls, len(c.p.core.Calls()), "still nothing reaches NMI")

		// One finding names the cause and what waits on it.
		f := causeFinding(t, c.a.alpha, "life.block.psp_credentials")
		require.Equal(t, cause, f.CauseKey)
		require.Equal(t, billing.FindingStatus("requires_review"), f.Status)
		require.EqualValues(t, 2, f.Evidence["operations"])
		require.Equal(t, map[string]any{"nmi_delete_subscription": float64(2)}, f.Evidence["by_type"])
		pending, err := invoke[*billing.ListPage[billing.PendingAction]](t.Context(), c.a.alpha, "ListPendingActions", billing.PendingActionListParams{PendingActionFilter: billing.PendingActionFilter{Type: "nmi_delete_subscription"}})
		require.NoError(t, err)
		require.Len(t, pending.Items, 2)
		for _, op := range pending.Items {
			require.NotNil(t, op.BlockedBy)
			require.Equal(t, cause, *op.BlockedBy, "each pending action names its cause")
		}
	})

	t.Run("OR-J62-S02/adding-the-credentials-runs-what-waited-on-them-at-once-in-order", func(t *testing.T) {
		h, _, schedules, _, _ := credentialsGone(t)
		c := h.claimWorld
		f := causeFinding(t, c.a.alpha, "life.block.psp_credentials")

		// The operator adds the key in Vault, announcing nothing: the watch
		// reads it a minute on, and its release runs both, oldest first.
		h.putPSP(t, true)
		advanceTo(c.a.world, c.a.clock.Now().Add(time.Minute))
		require.Eventually(t, func() bool { return schedulesDeleted(c.p, schedules) }, 30*time.Second, 50*time.Millisecond, "the release runs each delete")
		var deleted []string
		for _, call := range c.p.core.CallsTo(http.MethodDelete, "/subscriptions/", nil) {
			deleted = append(deleted, strings.TrimPrefix(call.Path, "/subscriptions/"))
		}
		require.Equal(t, schedules, deleted, "once each, in the order they were queued")
		require.Eventually(t, func() bool {
			for _, op := range opsOf(t, c.a.world, "nmi_delete_subscription") {
				if op.Status != "succeeded" || op.BlockedBy != nil {
					return false
				}
			}
			return true
		}, 20*time.Second, 50*time.Millisecond, "each delete is recorded done")
		require.True(t, findingClosed(t, c.a.alpha, f.ID), "the release closes the cause's finding")
	})

	t.Run("OR-J62-S03/a-trips-lapse-releases-what-it-held-and-closes-its-finding-with-no-destructive-action", func(t *testing.T) {
		a, p := newNMIWorld(t)
		sub, _ := importNMISchedule(t, a, p, catalog.Field[int]{}, nil)
		schedule := *sub.RailSubscriptionID
		status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/cancel", a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))
		deleteAt := sub.CurrentPeriodEndsAt.Add(-subscriptions.NMIDeleteSafetyMargin)

		// Staff trip the merchant's breaker minutes before the delete is due.
		advanceTo(a.world, deleteAt.Add(-10*time.Minute))
		a.setLimits(func(l *destructive.Limits) { l.Merchant.Hour = flat(2) })
		grants := destructiveAccesses(t, a, 3, "lapse-access")
		for _, g := range grants[:2] {
			require.NoError(t, revokeAccess(t.Context(), a.alphaRemote, g))
		}
		requireCode(t, revokeAccess(t.Context(), a.alphaRemote, grants[2]), billing.CodeRateLimitExceeded)
		hold := onlyTrip(t, a.alpha)
		finding := tripFinding(t, a.alpha, hold)
		cause := "breaker:merchant:" + a.alpha.MerchantID().UUID().String()
		require.Equal(t, cause, finding.CauseKey)

		// The delete comes due while tripped: it waits on the trip.
		fleet := quietFleet(t, a.world)
		advanceTo(a.world, deleteAt.Add(time.Minute))
		require.Eventually(t, func() bool {
			wakeOperations(t, fleet)
			return allBlocked(t, a.world, "nmi_delete_subscription", 1, cause)
		}, 20*time.Second, 50*time.Millisecond, "the trip holds the delete")
		settleOperations(t, fleet)
		require.True(t, p.core.ScheduleLive(schedule))
		spent := destructiveActionCount(t, a.world)

		// A day after the trip, with no destructive action asked for, the
		// recheck ends it: its finding closes and the delete runs once.
		advanceTo(a.world, hold.OpenedAt.Add(24*time.Hour+time.Minute))
		runRegistered(t, fleet, "openrails.block_recheck", 1)
		require.Eventually(t, func() bool { return !p.core.ScheduleLive(schedule) }, 20*time.Second, 50*time.Millisecond, "the lapse runs the held delete")
		require.Equal(t, 1, p.core.ScheduleDeletes(schedule))
		ended := listHold(t, a.alpha, hold.ID)
		require.NotNil(t, ended.ClearedAt)
		require.True(t, hold.OpenedAt.Add(24*time.Hour).Equal(*ended.ClearedAt), "it ended at its release: %s", ended.ClearedAt)
		require.True(t, findingClosed(t, a.alpha, finding.ID), "its finding closes with it")
		require.Equal(t, spent, destructiveActionCount(t, a.world), "no destructive action ended it")
	})

	t.Run("OR-J62-S04/a-staff-cancel-while-disarmed-cancels-at-once-and-its-provider-stop-runs-on-arming", func(t *testing.T) {
		a, p, sub := nmiMembership(t)
		schedule := *sub.RailSubscriptionID
		canceled, err := a.alphaRemote.Subscriptions().Cancel(t.Context(), sub.ID, billing.CancelSubscriptionParams{Reason: "support request"})
		require.NoError(t, err, "a staff cancel is never refused for the arming")
		require.Equal(t, billing.SubscriptionCanceled, canceled.Status)

		// Its NMI delete waits on the arming, sending nothing.
		fleet := quietFleet(t, a.world)
		require.Eventually(t, func() bool {
			wakeOperations(t, fleet)
			return allBlocked(t, a.world, "nmi_delete_subscription", 1, "merchant.destructive")
		}, 20*time.Second, 50*time.Millisecond, "the disarmed merchant holds the delete")
		settleOperations(t, fleet)
		require.True(t, p.core.ScheduleLive(schedule))
		require.Zero(t, p.core.ScheduleDeletes(schedule))
		f := causeFinding(t, a.alpha, "life.block.destructive")
		require.Equal(t, "merchant.destructive", f.CauseKey)
		require.EqualValues(t, 1, f.Evidence["operations"])

		// Arming runs it at once, and closes the finding.
		operator(t, a.world, "destructive", "arm", "alpha", "the cancel is reviewed")
		require.Eventually(t, func() bool { return !p.core.ScheduleLive(schedule) }, 20*time.Second, 50*time.Millisecond, "arming sends the held delete")
		require.Equal(t, 1, p.core.ScheduleDeletes(schedule))
		require.True(t, findingClosed(t, a.alpha, f.ID))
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
		operator(t, a.world, "writes", "readonly", "alpha", "processor review")
		status, raw = a.request(t, http.MethodDelete, "/v1/me/payment-methods/"+method.ID.String(), a.aliceToken, nil)
		require.Equal(t, http.StatusServiceUnavailable, status, string(raw))
		require.Equal(t, billing.PaymentMethodRemovalPending, readCardRemoval(t, raw).Status)
		require.True(t, allBlocked(t, a.world, "nmi_vault_delete", 1, "merchant.readonly"), "the removal waits on the readonly writes")
		require.Len(t, journal.core.Vaults(), 1, "nothing reaches NMI")
		f := causeFinding(t, a.alpha, "life.block.writes")
		require.Equal(t, map[string]any{"nmi_vault_delete": float64(1)}, f.Evidence["by_type"])

		// Raising the writes runs it, with no new request.
		operator(t, a.world, "writes", "full", "alpha", "review done")
		require.Eventually(t, func() bool { return len(journal.core.Vaults()) == 0 }, 20*time.Second, 50*time.Millisecond, "the release removes the card at NMI")
		require.Eventually(t, func() bool {
			ops := opsOf(t, a.world, "nmi_vault_delete")
			return len(ops) == 1 && ops[0].Status == "succeeded"
		}, 20*time.Second, 50*time.Millisecond, "the removal is recorded done")
		require.True(t, findingClosed(t, a.alpha, f.ID))
	})

	t.Run("OR-J62-S06/a-customer-cancel-held-by-readonly-writes-runs-once-they-are-limited", func(t *testing.T) {
		a, p := newNMIWorld(t)
		deleteAt, schedules := canceledNMIMemberships(t, a, p)
		operator(t, a.world, "writes", "readonly", "alpha", "processor review")
		fleet := quietFleet(t, a.world)
		advanceTo(a.world, deleteAt.Add(time.Minute))
		require.Eventually(t, func() bool {
			wakeOperations(t, fleet)
			return allBlocked(t, a.world, "nmi_delete_subscription", 2, "merchant.readonly")
		}, 20*time.Second, 50*time.Millisecond, "readonly writes hold the customers' deletes")
		settleOperations(t, fleet)
		schedulesLive(t, p, schedules)

		// The writes go limited outside OpenRails, so no change releases the
		// deletes: limited holds no customer's own write, and the recheck of
		// the open causes runs them.
		_, err := a.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{a.schema, "merchants"}.Sanitize()+" SET writes = 'limited' WHERE id = $1", a.alpha.MerchantID().UUID())
		require.NoError(t, err)
		runRegistered(t, fleet, "openrails.block_recheck", 1)
		require.Eventually(t, func() bool { return schedulesDeleted(p, schedules) }, 20*time.Second, 50*time.Millisecond, "limited writes run the customers' deletes")
		for _, schedule := range schedules {
			require.Equal(t, 1, p.core.ScheduleDeletes(schedule))
		}
	})

	t.Run("OR-J62-S07/a-trip-nothing-waits-on-ends-at-its-lapse-and-closes-its-finding", func(t *testing.T) {
		a := newAuthorityWorld(t, merchantHourly(2))
		grants := destructiveAccesses(t, a, 3, "idle-trip-access")
		for _, g := range grants[:2] {
			require.NoError(t, revokeAccess(t.Context(), a.alphaRemote, g))
		}
		requireCode(t, revokeAccess(t.Context(), a.alphaRemote, grants[2]), billing.CodeRateLimitExceeded)
		hold := onlyTrip(t, a.alpha)
		finding := tripFinding(t, a.alpha, hold)
		fleet := quietFleet(t, a.world)

		// A day on, with no destructive action and nothing queued, the
		// recheck ends the trip at its release and closes its finding.
		advanceTo(a.world, hold.OpenedAt.Add(24*time.Hour+time.Minute))
		runRegistered(t, fleet, "openrails.block_recheck", 1)
		ended := listHold(t, a.alpha, hold.ID)
		require.NotNil(t, ended.ClearedAt, "the trip ends at its lapse")
		require.True(t, hold.OpenedAt.Add(24*time.Hour).Equal(*ended.ClearedAt), "at its release: %s", ended.ClearedAt)
		require.True(t, findingClosed(t, a.alpha, finding.ID), "its finding closes with it")
	})

	t.Run("OR-J62-S08/a-causes-finding-closes-once-nothing-waits-on-it", func(t *testing.T) {
		a, _, sub := nmiMembership(t)
		_, err := a.alphaRemote.Subscriptions().Cancel(t.Context(), sub.ID, billing.CancelSubscriptionParams{Reason: "support request"})
		require.NoError(t, err)
		fleet := quietFleet(t, a.world)
		require.Eventually(t, func() bool {
			wakeOperations(t, fleet)
			return allBlocked(t, a.world, "nmi_delete_subscription", 1, "merchant.destructive")
		}, 20*time.Second, 50*time.Millisecond, "the disarmed merchant holds the delete")
		settleOperations(t, fleet)
		f := causeFinding(t, a.alpha, "life.block.destructive")

		// The host cancels the waiting delete in process (a person-only
		// action), the merchant still disarmed: nothing waits on the cause,
		// and the recheck closes its finding.
		op := opsOf(t, a.world, "nmi_delete_subscription")[0]
		canceled, err := invoke[*billing.ProviderIntentCancelResult](t.Context(), a.alpha, "CancelProviderIntents", billing.CancelProviderIntentsParams{IDs: []billing.ProviderIntentID{billing.ProviderIntentID(op.ID)}, Reason: "the schedule is stopped by hand"})
		require.NoError(t, err)
		require.Len(t, canceled.Canceled, 1)
		runRegistered(t, fleet, "openrails.block_recheck", 1)
		require.True(t, findingClosed(t, a.alpha, f.ID), "with nothing waiting on its cause, the finding closes")
		require.False(t, destructiveArmed(t, a.world, a.alpha.MerchantID()), "the cause itself still holds")
	})
}
