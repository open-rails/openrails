//go:build integration

package critical_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-rails/openrails/internal/jobargs"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/failpoint"
	gateholds "github.com/open-rails/openrails/internal/holds"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/nmimock"
)

// duplicateCharges is the billing.duplicate subject of a period charged
// more than once.
const duplicateCharges = "charge"

// chargedTwice is a member whose weekly NMI schedule charged its second week
// twice, a day apart, read into the book.
type chargedTwice struct {
	*claimWorld
	fleet                *river.Client[pgx.Tx]
	m                    claimed
	first, second, extra nmimock.Sale
}

func newChargedTwice(t *testing.T) *chargedTwice {
	t.Helper()
	c := newClaimWorld(t)
	start := c.now.Add(-10 * claimDay)
	w := &chargedTwice{claimWorld: c, m: c.schedule(t, start, c.now.Add(4*claimDay))}
	w.first = c.p.core.AddScheduleSale(w.m.schedule, start)
	w.second = c.p.core.AddScheduleSale(w.m.schedule, start.Add(7*claimDay))
	w.extra = c.p.core.AddScheduleSale(w.m.schedule, start.Add(8*claimDay))
	res := c.post(t, billing.DeclaredBilling{Customers: []billing.DeclaredCustomer{{Customer: w.m.customer}},
		Subscriptions: []billing.DeclaredSubscription{c.subscription(w.m, "legacy-"+w.m.schedule, nil)}})
	require.Empty(t, res.Blocked, "%v", res.Reasons)
	w.fleet = quietFleet(t, c.a.world)
	wakeJobs(t, w.fleet, "openrails.psp_reads")
	eventually(t, func() bool {
		return c.count(t, "subscriptions", "rail_subscription_id = $2 AND provider_read_at IS NOT NULL", w.m.schedule) == 1 &&
			c.count(t, "payments", "transaction_id = $2", w.extra.TransactionID) == 1
	}, 3*time.Minute, 100*time.Millisecond, "the read records the three charges")
	settle(t, w.fleet, "openrails.psp_reads", "openrails.psp_history", "openrails.customer_converge")
	w.converge(t)
	return w
}

func (w *chargedTwice) converge(t *testing.T) {
	t.Helper()
	_, err := w.fleet.Insert(t.Context(), jobargs.CustomerConvergeArgs{MerchantID: w.a.alpha.MerchantID().UUID(), CustomerID: w.m.customer.UUID()}, nil)
	require.NoError(t, err)
	settle(t, w.fleet, "openrails.customer_converge")
}

func (w *chargedTwice) payment(t *testing.T, sale nmimock.Sale) billing.PaymentID {
	t.Helper()
	var id billing.PaymentID
	require.NoError(t, w.a.pool.QueryRow(t.Context(), "SELECT id FROM "+pgx.Identifier{w.a.schema, "payments"}.Sanitize()+
		" WHERE merchant_id = $1 AND transaction_id = $2", w.a.alpha.MerchantID().UUID(), sale.TransactionID).Scan(&id))
	return id
}

// record is the open incident and its one item, the extra charge's.
func (w *chargedTwice) record(t *testing.T) (billing.Incident, billing.IncidentItem) {
	t.Helper()
	found := incidentsOf(t, w.a.alpha, incidents.DriftDuplicateBilling, duplicateCharges, "")
	require.Len(t, found, 1, "one incident for the PSP")
	items, err := invoke[*billing.ListPage[billing.IncidentItem]](t.Context(), w.a.alpha, "ListIncidentItems", found[0].ID, billing.IncidentItemListParams{})
	require.NoError(t, err)
	require.Len(t, items.Items, 1, "one item: the extra charge, not the one its period kept")
	extra := w.payment(t, w.extra)
	require.Equal(t, "duplicate_charge:"+extra.String(), items.Items[0].Key)
	local := items.Items[0].Body["local"].(map[string]any)
	require.Equal(t, w.payment(t, w.second).String(), local["kept"].(map[string]any)["payment_id"])
	require.Equal(t, "10000000", local["refund_amount"])
	require.Equal(t, "refund_charge", local["recommended_action"], "a refund: the subscription stays")
	actions := local["actions"].(map[string]any)
	require.Equal(t, map[string]any{"refund_payment_id": extra.String(), "refund_reason": "duplicate"}, actions["refund_charge"])
	return found[0], items.Items[0]
}

// newChargedHistory is a member whose monthly NMI schedule, billing every
// days days (monthly when zero), charged at each of at(start) and was
// deleted, declared ended in the book: each charge is its own pre-schedule
// bill of one month. start is the 2nd of the month four months back.
func newChargedHistory(t *testing.T, days int, at func(start time.Time) []time.Time) (*chargedTwice, []nmimock.Sale) {
	t.Helper()
	c := newClaimWorld(t)
	price19, _ := newMonthlyNMIPrices(t, c)
	start := time.Date(c.now.Year(), c.now.Month()-4, 2, 0, 0, 0, 0, time.UTC)
	months := 1
	if days > 0 {
		months = 0
	}
	vault := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
	schedule := c.p.core.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "monthly-19", Amount: "19.00", Days: days, Months: months, Created: start, NextBilling: c.now.Add(-10 * claimDay), Order: "history-" + vault})
	var sales []nmimock.Sale
	for _, when := range at(start) {
		sales = append(sales, c.p.core.AddScheduleSale(schedule, when))
	}
	c.p.core.DeleteSchedule(schedule)
	w := &chargedTwice{claimWorld: c, m: claimed{customer: billing.CustomerID(uuid.New()), schedule: schedule, vault: vault, start: start}}
	res := c.post(t, billing.DeclaredBilling{
		PaymentMethods: []billing.DeclaredPaymentMethod{{SourceID: "customers_vaults:1", Customer: w.m.customer, Rail: "nmi", RailCustomerRef: vault}},
		Subscriptions:  []billing.DeclaredSubscription{{SourceID: "subscriptions:1:" + schedule, Customer: w.m.customer, Price: price19, Rail: "nmi", RailSubscriptionID: schedule, End: &billing.DeclaredEnd{CancelType: billing.CancelTypeUser}}},
	})
	require.Empty(t, res.Blocked, "%v", res.Reasons)
	w.fleet = quietFleet(t, c.a.world)
	eventually(t, func() bool {
		wakeJobs(t, w.fleet, "openrails.psp_reads")
		wakeJobs(t, w.fleet, "openrails.psp_history")
		return c.count(t, "subscriptions", "rail_subscription_id = $2 AND provider_read_at IS NOT NULL", schedule) == 1 &&
			c.count(t, "payments", "transaction_id = $2", sales[len(sales)-1].TransactionID) == 1
	}, 3*time.Minute, 200*time.Millisecond, "the read records the charges")
	settle(t, w.fleet, "openrails.psp_reads", "openrails.psp_history", "openrails.customer_converge")
	w.converge(t)
	return w, sales
}

func TestDuplicateCharges(t *testing.T) {
	t.Run("OR-J15-S29/a-period-charged-twice-raises-an-item-per-extra-charge-and-its-approval-refunds-only-that-charge", func(t *testing.T) {
		w := newChargedTwice(t)
		armDestructive(t, w.a, true)
		found, record := w.record(t)

		res, err := invoke[*billing.IncidentActionResult](t.Context(), ownerRemote(t, w.a), "ActOnIncident", found.ID, incidents.ActionRefundCharge, billing.IncidentActionParams{Items: []string{record.Key}, Reason: "charged twice"})
		require.NoError(t, err)
		require.Contains(t, []any{"completed", "queued"}, res.Done[0].Execution["refund"], "%v", res.Done[0].Execution)
		require.Nil(t, res.Done[0].Execution["cancel"], "nothing is canceled")
		eventually(t, func() bool {
			wakeJobs(t, w.fleet, "openrails.provider_operation")
			return slicesEqual(refundedCents(w.p.core, []nmimock.Sale{w.first, w.second, w.extra}), []int64{0, 0, 1000})
		}, time.Minute, 200*time.Millisecond, "NMI refunds the extra charge alone")
		require.True(t, w.p.core.ScheduleLive(w.m.schedule))
		require.Equal(t, string(billing.SubscriptionActive), w.stored(t, w.m).Status)

		w.converge(t)
		require.Empty(t, incidentsOf(t, w.a.alpha, incidents.DriftDuplicateBilling, duplicateCharges, ""), "refunded, the period is charged once")
	})

	t.Run("OR-J15-S304/an-approved-refund-its-psps-hold-parks-waits-through-a-converge-and-resolves-as-its-approvers", func(t *testing.T) {
		w := newChargedTwice(t)
		armDestructive(t, w.a, true)
		found, record := w.record(t)
		// NMI stops answering: writes to it wait on its PSP's hold, while the
		// merchant's own writes, a converge's, go on.
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), w.a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		psp, mid := psps.Items[0].ID.UUID(), w.a.alpha.MerchantID()
		database, err := producerDB(w.a.pool, w.a.schema)
		require.NoError(t, err)
		ctx := merchant.WithID(t.Context(), mid)
		require.NoError(t, database.RunInMerchantConn(ctx, func(ctx context.Context) error {
			return db.Atomic(ctx, database.Gen(ctx), func(q *gen.Queries) error {
				_, err := gateholds.Park(ctx, q, gateholds.PSPUnavailable(mid.UUID(), psp, w.a.clock.Now().Add(-2*time.Hour)))
				return err
			})
		}))

		res, err := invoke[*billing.IncidentActionResult](t.Context(), ownerRemote(t, w.a), "ActOnIncident", found.ID, incidents.ActionRefundCharge, billing.IncidentActionParams{Items: []string{record.Key}, Reason: "charged twice"})
		require.NoError(t, err)
		require.Equal(t, "queued", res.Done[0].Execution["refund"], "its PSP's hold parks the refund")
		require.Len(t, res.Done[0].Operations, 1)
		wakeJobs(t, w.fleet, "openrails.provider_operation")
		settleOperations(t, w.fleet)
		require.Equal(t, []int64{0, 0, 0}, refundedCents(w.p.core, []nmimock.Sale{w.first, w.second, w.extra}), "no refund reaches NMI")

		// A converge counts the waiting refund and no longer sees the extra
		// charge, but the approved record waits on its refund.
		w.converge(t)
		waiting, item := w.record(t)
		require.Equal(t, found.ID, waiting.ID)
		require.Equal(t, found.Episode, waiting.Episode)
		require.NotNil(t, item.ActedBy)
		require.Equal(t, res.Done[0].Operations, item.Operations)
		require.Nil(t, item.ClearedAt, "it clears once its refund ran")

		// NMI answers again: the refund runs, and the record clears as its
		// approver's.
		require.NoError(t, database.RunInMerchantConn(ctx, func(ctx context.Context) error {
			_, err := incidents.Resolve(ctx, database.Gen(ctx), mid.UUID(), incidents.PSPUnavailable, &psp, "")
			return err
		}))
		eventually(t, func() bool {
			wakeJobs(t, w.fleet, "openrails.provider_operation")
			return slicesEqual(refundedCents(w.p.core, []nmimock.Sale{w.first, w.second, w.extra}), []int64{0, 0, 1000})
		}, time.Minute, 200*time.Millisecond, "NMI refunds the extra charge alone")
		eventually(t, func() bool {
			return len(incidentsOf(t, w.a.alpha, incidents.DriftDuplicateBilling, duplicateCharges, "")) == 0
		}, time.Minute, 200*time.Millisecond, "its refund ran: the record clears and its incident resolves")
		resolved := incidentsOf(t, w.a.alpha, incidents.DriftDuplicateBilling, duplicateCharges, billing.IncidentResolved)
		require.Len(t, resolved, 1)
		require.Equal(t, found.Episode, resolved[0].Episode)
		require.NotNil(t, resolved[0].ResolvedBy, "as its approver's")
		require.Equal(t, *item.ActedBy, *resolved[0].ResolvedBy)
	})

	t.Run("OR-J15-S309/an-approved-refund-records-its-approval-as-it-is-queued-so-a-converge-its-reservation-set-off-leaves-the-record-waiting", func(t *testing.T) {
		w := newChargedTwice(t)
		armDestructive(t, w.a, true)
		found, record := w.record(t)
		owner, mid := ownerRemote(t, w.a), w.a.alpha.MerchantID()
		// The approval stops once its refund's reservation and operation
		// committed: the refund has not run and the approval has not answered.
		accepted, release := make(chan uuid.UUID, 1), make(chan struct{})
		releaseOnce := sync.OnceFunc(func() { close(release) })
		t.Cleanup(releaseOnce)
		var stopped atomic.Bool
		t.Cleanup(failpoint.Set(func(ctx context.Context, site failpoint.Site) error {
			if site.Point != failpoint.Committed || site.Kind != intents.TypeRefund {
				return nil
			}
			if id, err := merchant.Require(ctx); err != nil || id != mid || !stopped.CompareAndSwap(false, true) {
				return nil
			}
			accepted <- site.Operation
			select {
			case <-release:
			case <-time.After(time.Minute):
			}
			return nil
		}))
		type answer struct {
			res *billing.IncidentActionResult
			err error
		}
		answered := make(chan answer, 1)
		go func() {
			res, err := invoke[*billing.IncidentActionResult](t.Context(), owner, "ActOnIncident", found.ID, incidents.ActionRefundCharge, billing.IncidentActionParams{Items: []string{record.Key}, Reason: "charged twice"})
			answered <- answer{res, err}
		}()
		var refund uuid.UUID
		select {
		case refund = <-accepted:
		case <-time.After(30 * time.Second):
			t.Fatal("the approval's refund was never accepted")
		}

		// The converge its reservation queued runs now: it counts the waiting
		// refund and no longer sees the extra charge, but the record already
		// names its approver and waits on the refund.
		w.converge(t)
		waiting, item := w.record(t)
		require.Equal(t, found.ID, waiting.ID)
		require.Equal(t, found.Episode, waiting.Episode)
		require.NotNil(t, item.ActedBy)
		require.Equal(t, []billing.ProviderOperationID{billing.ProviderOperationID(refund)}, item.Operations)
		require.Nil(t, item.ClearedAt, "it clears once its refund ran")

		// The approval goes on: the refund runs, and the record clears as its
		// approver's.
		releaseOnce()
		var got answer
		select {
		case got = <-answered:
		case <-time.After(time.Minute):
			t.Fatal("the approval never answered")
		}
		require.NoError(t, got.err)
		require.Contains(t, []any{"completed", "queued"}, got.res.Done[0].Execution["refund"], "%v", got.res.Done[0].Execution)
		eventually(t, func() bool {
			wakeJobs(t, w.fleet, "openrails.provider_operation")
			return slicesEqual(refundedCents(w.p.core, []nmimock.Sale{w.first, w.second, w.extra}), []int64{0, 0, 1000})
		}, time.Minute, 200*time.Millisecond, "NMI refunds the extra charge alone")
		eventually(t, func() bool {
			return len(incidentsOf(t, w.a.alpha, incidents.DriftDuplicateBilling, duplicateCharges, "")) == 0
		}, time.Minute, 200*time.Millisecond, "its refund ran: the record clears and its incident resolves")
		resolved := incidentsOf(t, w.a.alpha, incidents.DriftDuplicateBilling, duplicateCharges, billing.IncidentResolved)
		require.Len(t, resolved, 1)
		require.Equal(t, found.Episode, resolved[0].Episode)
		require.NotNil(t, resolved[0].ResolvedBy, "as its approver's")
		require.Equal(t, *item.ActedBy, *resolved[0].ResolvedBy)
	})

	t.Run("OR-J15-S31/a-read-only-merchants-approval-holds-the-extra-charges-refund", func(t *testing.T) {
		w := newChargedTwice(t)
		armDestructive(t, w.a, true)
		setWritePosture(t, w.a.world, "readonly", w.a.alpha.MerchantID())
		found, record := w.record(t)

		res, err := invoke[*billing.IncidentActionResult](t.Context(), ownerRemote(t, w.a), "ActOnIncident", found.ID, incidents.ActionRefundCharge, billing.IncidentActionParams{Items: []string{record.Key}, Reason: "charged twice"})
		require.NoError(t, err, "the approval stands while writes are held")
		require.Equal(t, "queued", res.Done[0].Execution["refund"])
		// The held refund sleeps until the writes change.
		wakeJobs(t, w.fleet, "openrails.provider_operation")
		settleOperations(t, w.fleet)
		require.Equal(t, []int64{0, 0, 0}, refundedCents(w.p.core, []nmimock.Sale{w.first, w.second, w.extra}), "no refund reaches NMI")
		require.Equal(t, 1, w.count(t, "actions", "intent_type = 'refund' AND status <> 'succeeded'"), "the refund waits on the ledger")

		// The item names who approved it and waits on its refund: the same
		// item of the same episode, open until the refund runs.
		w.converge(t)
		waiting, item := w.record(t)
		require.Equal(t, found.ID, waiting.ID)
		require.Equal(t, found.Episode, waiting.Episode)
		require.NotNil(t, item.Action)
		require.Equal(t, string(incidents.ActionRefundCharge), *item.Action)
		require.NotNil(t, item.ActedBy)
		require.Len(t, res.Done[0].Operations, 1)
		require.Equal(t, res.Done[0].Operations, item.Operations, "it waits on the refund it queued")
		require.Nil(t, item.ClearedAt)

		// Writes return: the held refund runs, the item clears, and a converge
		// raises nothing again.
		setWritePosture(t, w.a.world, "full", w.a.alpha.MerchantID())
		eventually(t, func() bool {
			wakeJobs(t, w.fleet, "openrails.provider_operation")
			return slicesEqual(refundedCents(w.p.core, []nmimock.Sale{w.first, w.second, w.extra}), []int64{0, 0, 1000})
		}, time.Minute, 200*time.Millisecond, "NMI refunds the extra charge alone")
		eventually(t, func() bool {
			return len(incidentsOf(t, w.a.alpha, incidents.DriftDuplicateBilling, duplicateCharges, "")) == 0
		}, time.Minute, 200*time.Millisecond, "its refund ran: the item clears and its incident resolves")
		w.converge(t)
		require.Empty(t, incidentsOf(t, w.a.alpha, incidents.DriftDuplicateBilling, duplicateCharges, ""), "refunded, the period is charged once")
		resolved := incidentsOf(t, w.a.alpha, incidents.DriftDuplicateBilling, duplicateCharges, billing.IncidentResolved)
		require.Len(t, resolved, 1)
		require.Equal(t, found.Episode, resolved[0].Episode, "no episode opens again")
	})

	t.Run("OR-J15-S328/an-imported-history-charge-days-early-after-a-late-renewal-is-no-duplicate", func(t *testing.T) {
		w, _ := newChargedHistory(t, 0, func(start time.Time) []time.Time {
			return []time.Time{start, start.AddDate(0, 1, 3), start.AddDate(0, 2, 0)}
		})
		require.Empty(t, incidentsOf(t, w.a.alpha, incidents.DriftDuplicateBilling, "", ""), "a renewal paid three days late and the next on time each pay their own month")
	})

	t.Run("OR-J15-S329/an-imported-30-day-schedule-on-a-monthly-price-is-no-duplicate", func(t *testing.T) {
		w, _ := newChargedHistory(t, 30, func(start time.Time) []time.Time {
			return []time.Time{start, start.Add(30 * claimDay), start.Add(60 * claimDay), start.Add(90 * claimDay)}
		})
		require.Empty(t, incidentsOf(t, w.a.alpha, incidents.DriftDuplicateBilling, "", ""), "a 30-day cadence drifting a day a month charges each month once")
	})

	t.Run("OR-J15-S330/an-imported-history-charge-a-day-after-the-last-is-a-critical-duplicate-with-its-refund", func(t *testing.T) {
		w, sales := newChargedHistory(t, 0, func(start time.Time) []time.Time {
			return []time.Time{start, start.Add(claimDay)}
		})
		found := incidentsOf(t, w.a.alpha, incidents.DriftDuplicateBilling, duplicateCharges, "")
		require.Len(t, found, 1)
		require.Equal(t, "critical", found[0].Severity)
		items, err := invoke[*billing.ListPage[billing.IncidentItem]](t.Context(), w.a.alpha, "ListIncidentItems", found[0].ID, billing.IncidentItemListParams{})
		require.NoError(t, err)
		require.Len(t, items.Items, 1, "one item: the second charge")
		extra := w.payment(t, sales[1])
		require.Equal(t, "duplicate_charge:"+extra.String(), items.Items[0].Key)
		local := items.Items[0].Body["local"].(map[string]any)
		require.Equal(t, w.payment(t, sales[0]).String(), local["kept"].(map[string]any)["payment_id"])
		require.Equal(t, "refund_charge", local["recommended_action"])
	})
}
