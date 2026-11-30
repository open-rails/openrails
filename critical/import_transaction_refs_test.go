//go:build integration

package critical_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/nmimock"
)

// legacyMember is a member as a legacy book has them: one card, and every
// schedule they ever had carrying the one order id legacy gave the member.
type legacyMember struct {
	customer billing.CustomerID
	vault    string
	billing  string
	order    string
}

func (c *claimWorld) legacyMember() legacyMember {
	vault := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
	return legacyMember{customer: billing.CustomerID(uuid.New()), vault: vault, billing: c.p.core.Vault(vault).BillingID, order: "member-" + vault}
}

// memberSchedule seeds one of the member's weekly schedules, with its signup
// sale at start.
func (c *claimWorld) memberSchedule(m legacyMember, start time.Time, amount string) (string, nmimock.Sale) {
	id := c.p.core.AddSchedule(nmimock.Schedule{Vault: m.vault, Plan: "weekly", Amount: amount, Days: 7, Created: start, NextBilling: start.Add(7 * claimDay), Order: m.order})
	return id, c.p.core.AddScheduleSale(id, start)
}

// memberBook is the book's member: their card and nothing else yet.
func (c *claimWorld) memberBook(m legacyMember) map[string]any {
	return map[string]any{"as_of": c.now, "default_psp": map[string]any{"key": "nmi"},
		"customers":       []any{map[string]any{"customer": m.customer}},
		"payment_methods": []any{map[string]any{"customer": m.customer, "rail": "nmi", "rail_customer_ref": m.vault, "rail_method_ref": m.billing, "created_at": c.now.Add(-60 * claimDay)}}}
}

// ended is a declared schedule the member ended at end, with its signup sale.
func (c *claimWorld) ended(m legacyMember, id string, signup nmimock.Sale, start, end time.Time) (map[string]any, map[string]any) {
	return map[string]any{"source_id": "legacy-" + id, "customer": m.customer, "price": c.price, "rail": "nmi", "rail_subscription_id": id,
			"started_at": start, "paid_through": end, "end": map[string]any{"at": end, "reason": "user_canceled", "canceled_at": end.Add(-claimDay)},
			"payment_method": map[string]any{"rail": "nmi", "rail_customer_ref": m.vault, "rail_method_ref": m.billing}},
		map[string]any{"rail_subscription_id": id, "transaction_id": signup.TransactionID, "type": "sale", "success": true, "amount": "10000000", "currency": "USD", "occurred_at": start}
}

// live is a declared live schedule paid through paid by its signup sale,
// with the accepted terms when scheduled.
func (c *claimWorld) live(m legacyMember, id string, signup nmimock.Sale, start time.Time, scheduled bool) (map[string]any, map[string]any) {
	sub := map[string]any{"source_id": "legacy-" + id, "customer": m.customer, "price": c.price, "rail": "nmi", "rail_subscription_id": id,
		"started_at": start, "paid_through": start.Add(7 * claimDay),
		"payment_method": map[string]any{"rail": "nmi", "rail_customer_ref": m.vault, "rail_method_ref": m.billing}}
	if scheduled {
		sub["accepted_schedule"] = map[string]any{"source_reference": "legacy-" + id, "amount": "10000000", "currency": "USD", "interval_hours": 168, "first_due_at": start.Add(7 * claimDay)}
	}
	return sub, map[string]any{"rail_subscription_id": id, "transaction_id": signup.TransactionID, "type": "sale", "success": true, "amount": "10000000", "currency": "USD", "occurred_at": start}
}

// ref is a charge the book knows by id, on the schedule it names ("" for none).
func ref(source string, m legacyMember, txn, schedule string) map[string]any {
	out := map[string]any{"source_id": source, "customer": m.customer, "transaction_id": txn}
	if schedule != "" {
		out["rail_subscription_id"] = schedule
	}
	return out
}

func (c *claimWorld) importJSON(t *testing.T, book map[string]any) *billing.BillingImportResult {
	t.Helper()
	require.NoError(t, c.p.persist(t.Context()))
	res, err := c.a.alpha.ImportBilling(t.Context(), declaredBook(t, book))
	require.NoError(t, err)
	return res
}

// subscriptionOf is the id of the subscription on the NMI schedule.
func (c *claimWorld) subscriptionOf(t *testing.T, schedule string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, c.a.pool.QueryRow(t.Context(), "SELECT id FROM "+pgx.Identifier{c.a.schema, "subscriptions"}.Sanitize()+
		" WHERE merchant_id = $1 AND rail_subscription_id = $2", c.a.alpha.MerchantID().UUID(), schedule).Scan(&id))
	return id
}

// attributed waits until no declared charge is pending a read.
func (c *claimWorld) attributed(t *testing.T) {
	t.Helper()
	fleet := quietFleet(t, c.a.world)
	wakeJobs(t, fleet, "openrails.charge_attributions")
	require.Eventually(t, func() bool { return c.count(t, "provider_charge_attributions", "status = 'pending'") == 0 }, 20*time.Second, 20*time.Millisecond)
}

func TestImportTransactionRefs(t *testing.T) {
	t.Run("OR-J55-S20/a-charge-known-by-id-lands-on-the-schedule-nmi-ties-it-to-not-the-newest-schedule-sharing-its-order-id", func(t *testing.T) {
		c := newClaimWorld(t)
		m := c.legacyMember()
		oldStart, newStart := c.now.Add(-60*claimDay), c.now.Add(-5*claimDay)
		old, oldSignup := c.memberSchedule(m, oldStart, "10.00")
		renewed := c.p.core.AddScheduleSale(old, oldStart.Add(7*claimDay))
		c.p.core.DeleteSchedule(old)
		current, newSignup := c.memberSchedule(m, newStart, "10.00")
		// A one-off sale on the member's card carries the member's order id too.
		oneOff := c.p.core.AddSale(nmimock.Sale{Vault: m.vault, OrderID: m.order, Amount: "5.00", At: c.now.Add(-30 * claimDay)})

		book := c.memberBook(m)
		endedSub, endedTxn := c.ended(m, old, oldSignup, oldStart, oldStart.Add(14*claimDay))
		liveSub, liveTxn := c.live(m, current, newSignup, newStart, true)
		book["subscriptions"], book["transactions"] = []any{endedSub, liveSub}, []any{endedTxn, liveTxn}
		book["transaction_refs"] = []any{ref("old-renewal", m, renewed.TransactionID, ""), ref("one-off", m, oneOff.TransactionID, "")}
		res := c.importJSON(t, book)
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		c.attributed(t)

		oldID, currentID := c.subscriptionOf(t, old), c.subscriptionOf(t, current)
		require.Equal(t, 1, c.count(t, "provider_charge_attributions", "transaction_id = $2 AND status = 'resolved' AND subscription_id = $3", renewed.TransactionID, oldID),
			"NMI's record ties the renewal to the member's earlier schedule, whatever order id it shares with the current one")
		require.Equal(t, 1, c.count(t, "payments", "transaction_id = $2 AND subscription_id = $3", renewed.TransactionID, oldID))
		require.Zero(t, c.count(t, "payments", "subscription_id = $2 AND transaction_id <> $3", currentID, newSignup.TransactionID), "the current schedule holds only its own charges")
		require.Equal(t, 1, c.count(t, "provider_charge_attributions", "transaction_id = $2 AND status = 'resolved' AND subscription_id IS NULL", oneOff.TransactionID),
			"NMI ties the one-off sale to no schedule")
		require.Equal(t, 1, c.count(t, "payments", "transaction_id = $2 AND subscription_id IS NULL AND customer_id = $3 AND amount = 5000000", oneOff.TransactionID, m.customer.UUID()),
			"it is the customer's payment, at NMI's amount")
	})

	t.Run("OR-J55-S21/a-ref-lands-on-the-schedule-its-book-names-unless-nmi-ties-it-to-another-and-another-customers-schedule-is-refused", func(t *testing.T) {
		c := newClaimWorld(t)
		m := c.legacyMember()
		oldStart, newStart := c.now.Add(-60*claimDay), c.now.Add(-5*claimDay)
		old, oldSignup := c.memberSchedule(m, oldStart, "10.00")
		onOld := c.p.core.AddScheduleSale(old, oldStart.Add(7*claimDay))
		c.p.core.DeleteSchedule(old)
		current, newSignup := c.memberSchedule(m, newStart, "10.00")
		// Legacy's log says this sale was the earlier schedule's; NMI ties it
		// to none.
		logged := c.p.core.AddSale(nmimock.Sale{Vault: m.vault, OrderID: m.order, Amount: "10.00", At: oldStart.Add(3 * claimDay)})
		other := c.legacyMember()
		theirs, theirSignup := c.memberSchedule(other, newStart, "10.00")
		mine := c.p.core.AddSale(nmimock.Sale{Vault: m.vault, OrderID: m.order, Amount: "5.00", At: c.now.Add(-claimDay)})

		book := c.memberBook(m)
		endedSub, endedTxn := c.ended(m, old, oldSignup, oldStart, oldStart.Add(14*claimDay))
		liveSub, liveTxn := c.live(m, current, newSignup, newStart, true)
		theirSub, theirTxn := c.live(other, theirs, theirSignup, newStart, true)
		book["customers"] = append(book["customers"].([]any), map[string]any{"customer": other.customer})
		book["payment_methods"] = append(book["payment_methods"].([]any), map[string]any{"customer": other.customer, "rail": "nmi", "rail_customer_ref": other.vault, "rail_method_ref": other.billing,
			"created_at": c.now.Add(-60 * claimDay)})
		book["subscriptions"], book["transactions"] = []any{endedSub, liveSub, theirSub}, []any{endedTxn, liveTxn, theirTxn}
		book["transaction_refs"] = []any{
			ref("logged", m, logged.TransactionID, old),
			ref("misfiled", m, onOld.TransactionID, current),
			ref("not-theirs", m, mine.TransactionID, theirs),
		}
		res := c.importJSON(t, book)
		require.Equal(t, []string{"not-theirs"}, res.Blocked, "%v", res.Reasons)
		require.Equal(t, "rail_subscription_id names another customer's subscription", res.Reasons["not-theirs"])
		c.attributed(t)

		oldID := c.subscriptionOf(t, old)
		require.Equal(t, 1, c.count(t, "provider_charge_attributions", "transaction_id = $2 AND status = 'resolved' AND subscription_id = $3", logged.TransactionID, oldID),
			"NMI ties the sale to no schedule: the book's schedule stands")
		require.Equal(t, 1, c.count(t, "provider_charge_attributions", "transaction_id = $2 AND status = 'resolved' AND subscription_id = $3", onOld.TransactionID, oldID),
			"NMI's record ties it to the earlier schedule, and wins over the book")
		require.Len(t, c.findings(t, "life.import.transaction_reattributed"), 1, "the merchant is told the book filed it under another schedule")
		require.Zero(t, c.count(t, "payments", "transaction_id = $2", mine.TransactionID), "a refused ref records nothing")
	})

	t.Run("OR-J55-S22/a-charge-on-a-card-the-customer-does-not-hold-records-no-payment", func(t *testing.T) {
		c := newClaimWorld(t)
		m := c.legacyMember()
		stranger := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "1111"})
		foreign := c.p.core.AddSale(nmimock.Sale{Vault: stranger, Amount: "5.00", At: c.now.Add(-3 * claimDay)})
		book := c.memberBook(m)
		book["transaction_refs"] = []any{ref("foreign", m, foreign.TransactionID, "")}
		res := c.importJSON(t, book)
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		c.attributed(t)

		require.Equal(t, 1, c.count(t, "provider_charge_attributions", "transaction_id = $2 AND status = 'unresolvable' AND reason LIKE '%not the customer''s'", foreign.TransactionID),
			"NMI's record charged a card the customer does not hold")
		require.Zero(t, c.count(t, "payments", "transaction_id = $2", foreign.TransactionID), "no one's payment is recorded from it")
		require.Len(t, c.findings(t, "life.import.transaction_unverified"), 1)
	})

	t.Run("OR-J55-S23/nmi-answering-nothing-proves-nothing-and-a-later-book-reopens-the-ref", func(t *testing.T) {
		c := newClaimWorld(t)
		m := c.legacyMember()
		late := c.p.core.AddSale(nmimock.Sale{Vault: m.vault, Amount: "5.00", At: c.now.Add(-3 * claimDay), Hidden: true})
		book := c.memberBook(m)
		book["transaction_refs"] = []any{ref("late", m, late.TransactionID, "")}
		res := c.importJSON(t, book)
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		fleet := quietFleet(t, c.a.world)
		c.a.clock.Advance(49 * time.Hour)
		wakeJobs(t, fleet, "openrails.charge_attributions")
		require.Eventually(t, func() bool {
			return c.count(t, "provider_charge_attributions", "transaction_id = $2 AND status = 'unresolvable'", late.TransactionID) == 1
		}, 20*time.Second, 20*time.Millisecond, "NMI has not answered for it in 48 hours")

		// NMI's record now holds it; the next book declares the ref again.
		c.p.core.Reveal()
		book["as_of"] = c.a.clock.Now()
		res = c.importJSON(t, book)
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		wakeJobs(t, fleet, "openrails.charge_attributions")
		require.Eventually(t, func() bool {
			return c.count(t, "provider_charge_attributions", "transaction_id = $2 AND status = 'resolved'", late.TransactionID) == 1
		}, 20*time.Second, 20*time.Millisecond, "the ref is read again and NMI's record resolves it")
		require.Equal(t, 1, c.count(t, "payments", "transaction_id = $2 AND customer_id = $3 AND amount = 5000000", late.TransactionID, m.customer.UUID()))
		require.Equal(t, 1, c.count(t, "reconciliation_findings", "finding_type = 'life.import.transaction_unverified' AND subject_key = $2 AND resolved_at IS NOT NULL", "transaction:"+late.TransactionID),
			"the finding that it had no payment is resolved")
	})

	t.Run("OR-J55-S24/a-charge-of-a-live-schedule-with-no-accepted-terms-is-the-customers-payment-of-no-period", func(t *testing.T) {
		c := newClaimWorld(t)
		m := c.legacyMember()
		start := c.now.Add(-10 * claimDay)
		// NMI bills 12 USD on a 10 USD price: no accepted terms are proven.
		id, signup := c.memberSchedule(m, start, "12.00")
		renewal := c.p.core.AddScheduleSale(id, start.Add(7*claimDay))
		book := c.memberBook(m)
		sub, _ := c.live(m, id, signup, start, false)
		book["subscriptions"] = []any{sub}
		book["transaction_refs"] = []any{ref("renewal", m, renewal.TransactionID, "")}
		res := c.importJSON(t, book)
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		subID := c.subscriptionOf(t, id)
		require.Zero(t, c.count(t, "provider_schedules", "subscription_id = $2", subID), "no accepted terms")
		c.attributed(t)

		require.Equal(t, 1, c.count(t, "provider_charge_attributions", "transaction_id = $2 AND status = 'resolved' AND subscription_id = $3", renewal.TransactionID, subID),
			"NMI ties it to the schedule")
		require.Equal(t, 1, c.count(t, "payments", "transaction_id = $2 AND customer_id = $3 AND amount = 12000000 AND subscription_id IS NULL AND metadata->>'subscription_id' = $4",
			renewal.TransactionID, m.customer.UUID(), billing.SubscriptionID(subID).String()),
			"recorded at NMI's amount as the customer's payment of no period, not dropped for want of a schedule")
	})
}
