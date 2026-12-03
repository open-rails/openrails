//go:build integration

package critical_test

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/nmimock"
)

const findingDuplicateCharge = "consistency.duplicate.provider_charge"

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
	require.Eventually(t, func() bool {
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

// record is the open finding and its one record, the extra charge's.
func (w *chargedTwice) record(t *testing.T) (billing.Finding, billing.FindingSubject) {
	t.Helper()
	page, err := invoke[*billing.ListPage[billing.Finding]](t.Context(), w.a.alpha, "ListFindings", billing.FindingListParams{Type: findingDuplicateCharge})
	require.NoError(t, err)
	require.Len(t, page.Items, 1, "one finding for the PSP")
	records, err := invoke[*billing.ListPage[billing.FindingSubject]](t.Context(), w.a.alpha, "ListFindingSubjects", page.Items[0].ID, billing.FindingSubjectListParams{})
	require.NoError(t, err)
	require.Len(t, records.Items, 1, "one record: the extra charge, not the one its period kept")
	extra := w.payment(t, w.extra)
	require.Equal(t, "duplicate_charge:"+extra.String(), records.Items[0].SubjectKey)
	local := records.Items[0].Evidence["local"].(map[string]any)
	require.Equal(t, w.payment(t, w.second).String(), local["kept"].(map[string]any)["payment_id"])
	require.Equal(t, "10000000", local["refund_amount"])
	rec := local["recommendation"].(map[string]any)
	require.Equal(t, "cancel_and_refund", rec["action"])
	require.Equal(t, map[string]any{"refund_payment_id": extra.String()}, rec["params"], "refund-only: the subscription stays")
	return page.Items[0], records.Items[0]
}

func TestDuplicateCharges(t *testing.T) {
	t.Run("OR-J15-S29/a-period-charged-twice-raises-a-record-per-extra-charge-and-its-approval-refunds-only-that-charge", func(t *testing.T) {
		w := newChargedTwice(t)
		armDestructive(t, w.a, true)
		found, record := w.record(t)

		res, err := invoke[*billing.FindingResolution](t.Context(), w.a.alphaRemote, "ResolveFinding", found.ID, billing.ResolveFindingParams{Outcome: billing.FindingApprove, SubjectKey: record.SubjectKey, Notes: "charged twice"})
		require.NoError(t, err)
		require.Contains(t, []any{"completed", "queued"}, res.Execution["refund"], "%v", res.Execution)
		require.Nil(t, res.Execution["cancel"], "nothing is canceled")
		require.Eventually(t, func() bool {
			wakeJobs(t, w.fleet, "openrails.provider_operation")
			return slicesEqual(refundedCents(w.p.core, []nmimock.Sale{w.first, w.second, w.extra}), []int64{0, 0, 1000})
		}, time.Minute, 200*time.Millisecond, "NMI refunds the extra charge alone")
		require.True(t, w.p.core.ScheduleLive(w.m.schedule))
		require.Equal(t, string(billing.SubscriptionActive), w.stored(t, w.m).Status)

		w.converge(t)
		page, err := invoke[*billing.ListPage[billing.Finding]](t.Context(), w.a.alpha, "ListFindings", billing.FindingListParams{Type: findingDuplicateCharge})
		require.NoError(t, err)
		require.Empty(t, page.Items, "refunded, the period is charged once")
	})

	t.Run("OR-J15-S31/a-read-only-merchants-approval-holds-the-extra-charges-refund", func(t *testing.T) {
		w := newChargedTwice(t)
		armDestructive(t, w.a, true)
		setWritePosture(t, w.a.world, "readonly", w.a.alpha.MerchantID())
		found, record := w.record(t)

		res, err := invoke[*billing.FindingResolution](t.Context(), w.a.alphaRemote, "ResolveFinding", found.ID, billing.ResolveFindingParams{Outcome: billing.FindingApprove, SubjectKey: record.SubjectKey, Notes: "charged twice"})
		require.NoError(t, err, "the approval stands while writes are held")
		require.Equal(t, "queued", res.Execution["refund"])
		// The held refund sleeps until the writes change.
		wakeJobs(t, w.fleet, "openrails.provider_operation")
		settleOperations(t, w.fleet)
		require.Equal(t, []int64{0, 0, 0}, refundedCents(w.p.core, []nmimock.Sale{w.first, w.second, w.extra}), "no refund reaches NMI")
		require.Equal(t, 1, w.count(t, "provider_intents", "intent_type = 'nmi_refund' AND status <> 'succeeded'"), "the refund waits on the ledger")

		w.converge(t)
		page, err := invoke[*billing.ListPage[billing.Finding]](t.Context(), w.a.alpha, "ListFindings", billing.FindingListParams{Type: findingDuplicateCharge})
		require.NoError(t, err)
		require.Empty(t, page.Items, "its pending refund is counted: the record is not raised again")
	})
}
