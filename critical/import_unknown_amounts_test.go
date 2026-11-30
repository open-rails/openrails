//go:build integration

package critical_test

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/solanafake"
)

// declaredBook is a book as its host posts it: the import format must take
// every field, unknown ones refused.
func declaredBook(t *testing.T, book map[string]any) billing.DeclaredBilling {
	t.Helper()
	raw, err := json.Marshal(book)
	require.NoError(t, err)
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var out billing.DeclaredBilling
	require.NoError(t, decoder.Decode(&out), "the import format takes the book")
	return out
}

// wire is one field of v as the API serves it.
func wire(t *testing.T, v any, field string) any {
	t.Helper()
	raw, err := json.Marshal(v)
	require.NoError(t, err)
	var fields map[string]any
	require.NoError(t, json.Unmarshal(raw, &fields))
	value, ok := fields[field]
	require.True(t, ok, "%s is present", field)
	return value
}

// firstNewMRR is when the customer's MRR history says they first had MRR.
func (c *claimWorld) firstNewMRR(t *testing.T, customer billing.CustomerID) time.Time {
	t.Helper()
	var at time.Time
	require.NoError(t, c.a.pool.QueryRow(t.Context(), "SELECT occurred_at FROM "+pgx.Identifier{c.a.schema, "mrr_movements"}.Sanitize()+
		" WHERE merchant_id = $1 AND customer_id = $2 AND kind = 'new' ORDER BY occurred_at LIMIT 1", c.a.alpha.MerchantID().UUID(), customer.UUID()).Scan(&at))
	return at
}

func TestImportUnknownAmounts(t *testing.T) {
	t.Run("OR-J15-S94/a-subscription-whose-price-the-source-did-not-record-lands-unverified-without-mrr-until-nmi-states-it", func(t *testing.T) {
		c := newClaimWorld(t)
		price, err := c.a.alpha.GetPrice(t.Context(), c.price)
		require.NoError(t, err)
		start := c.now.Add(-20 * claimDay)
		m := c.schedule(t, start, c.now.Add(claimDay))
		c.p.core.AddScheduleSale(m.schedule, start.Add(7*claimDay))
		c.p.core.AddScheduleSale(m.schedule, start.Add(14*claimDay))
		other := c.schedule(t, start, c.now.Add(claimDay))
		vault := c.p.core.Vault(m.vault)
		paid := c.now.Add(claimDay)
		require.NoError(t, c.p.persist(t.Context()))
		// Legacy holds 0.00 for the member's amount: the price is unknown,
		// the product it grants is not.
		res, err := c.a.alpha.ImportBilling(t.Context(), declaredBook(t, map[string]any{
			"as_of": c.now, "default_psp": map[string]any{"key": "nmi"},
			"customers": []any{map[string]any{"customer": m.customer}, map[string]any{"customer": other.customer}},
			"payment_methods": []any{map[string]any{"customer": m.customer, "rail": "nmi", "rail_customer_ref": m.vault, "rail_method_ref": vault.BillingID,
				"created_at": start}},
			"subscriptions": []any{
				map[string]any{"source_id": "unpriced", "customer": m.customer, "product": price.ProductID, "rail": "nmi", "rail_subscription_id": m.schedule,
					"started_at": start, "paid_through": paid,
					"payment_method": map[string]any{"rail": "nmi", "rail_customer_ref": m.vault, "rail_method_ref": vault.BillingID}},
				map[string]any{"source_id": "both", "customer": other.customer, "price": c.price, "product": price.ProductID, "rail": "nmi",
					"rail_subscription_id": other.schedule, "started_at": start, "paid_through": paid},
			},
		}))
		require.NoError(t, err)
		require.Equal(t, []string{"both"}, res.Blocked, "%v", res.Reasons)
		require.Contains(t, res.Reasons["both"], "not both")

		sub := onlySubscription(t, c.a.alpha, m.customer)
		require.Equal(t, billing.SubscriptionUnverified, sub.Status, "the provider must tell us")
		require.Nil(t, wire(t, sub, "price_id"), "no price is invented")
		require.NotNil(t, wire(t, sub, "started_at"))
		require.True(t, sub.CurrentPeriodEndsAt.Equal(paid), "its paid-through is kept: %s", sub.CurrentPeriodEndsAt)
		require.True(t, entitled(t, c.a.alpha, m.customer, "nmi:member"), "unverified keeps access")
		id := uuid.UUID(sub.ID)
		require.Zero(t, c.count(t, "subscription_mrr", "subscription_id = $2", id), "it adds no MRR")
		require.Zero(t, c.count(t, "mrr_movements", "customer_id = $2", m.customer.UUID()), "and none is booked")
		require.Equal(t, 1, c.count(t, "reconciliation_findings", "finding_type = 'life.import.price_unknown' AND subject_key = $2 AND resolved_at IS NULL", "subscription:"+id.String()))

		// The import's recovery read takes the price from the plan NMI bills.
		fleet := quietFleet(t, c.a.world)
		wakeJobs(t, fleet, "openrails.import_recovery")
		require.Eventually(t, func() bool {
			return c.count(t, "subscriptions", "id = $2 AND price_id IS NOT NULL", id) == 1
		}, 20*time.Second, 20*time.Millisecond, "NMI's plan maps to the PSP's provider price")
		read := onlySubscription(t, c.a.alpha, m.customer)
		require.Equal(t, string(c.price), wire(t, read, "price_id"))
		require.Equal(t, 1, c.count(t, "subscription_mrr", "subscription_id = $2 AND mrr > 0", id), "it adds MRR now")
		require.WithinDuration(t, start, c.firstNewMRR(t, m.customer), time.Second, "its MRR history begins at its start, not at the read")
		require.Equal(t, 1, c.count(t, "reconciliation_findings", "finding_type = 'life.import.price_unknown' AND subject_key = $2 AND resolved_at IS NOT NULL", "subscription:"+id.String()))
		require.True(t, entitled(t, c.a.alpha, m.customer, "nmi:member"))
	})

	t.Run("OR-J15-S95/a-start-the-source-did-not-record-stays-unknown-until-nmi-states-it", func(t *testing.T) {
		c := newClaimWorld(t)
		start := c.now.Add(-40 * claimDay)
		paid := c.now.Add(2 * claimDay)
		m := c.schedule(t, start, paid)
		renewed := paid.Add(-7 * claimDay)
		renewal := c.p.core.AddScheduleSale(m.schedule, renewed)
		vault := c.p.core.Vault(m.vault)
		require.NoError(t, c.p.persist(t.Context()))
		// Legacy kept the member's latest renewal and paid-through, not when
		// the subscription began.
		res, err := c.a.alpha.ImportBilling(t.Context(), declaredBook(t, map[string]any{
			"as_of": c.now, "default_psp": map[string]any{"key": "nmi"},
			"customers": []any{map[string]any{"customer": m.customer}},
			"payment_methods": []any{map[string]any{"customer": m.customer, "rail": "nmi", "rail_customer_ref": m.vault, "rail_method_ref": vault.BillingID,
				"created_at": start}},
			"subscriptions": []any{map[string]any{"source_id": "unstarted", "customer": m.customer, "price": c.price, "rail": "nmi",
				"rail_subscription_id": m.schedule, "paid_through": paid,
				"payment_method":    map[string]any{"rail": "nmi", "rail_customer_ref": m.vault, "rail_method_ref": vault.BillingID},
				"accepted_schedule": map[string]any{"source_reference": "legacy-" + m.schedule, "amount": "10000000", "currency": "USD", "interval_hours": 168, "first_due_at": paid}}},
			"transactions": []any{map[string]any{"rail_subscription_id": m.schedule, "transaction_id": renewal.TransactionID, "type": "sale", "success": true,
				"amount": "10000000", "currency": "USD", "occurred_at": renewed, "next_billing_at": paid}},
		}))
		require.NoError(t, err)
		require.Empty(t, res.Blocked, "%v", res.Reasons)

		sub := onlySubscription(t, c.a.alpha, m.customer)
		id := uuid.UUID(sub.ID)
		require.Nil(t, wire(t, sub, "started_at"), "no start is invented")
		require.Equal(t, 1, c.count(t, "subscriptions", "id = $2 AND started_at IS NULL AND first_seen_at BETWEEN $3 AND $4", id, renewed.Add(-time.Second), renewed.Add(time.Second)),
			"its start is unknown; the earliest evidence the book holds is its renewal")
		require.Zero(t, c.count(t, "mrr_movements", "customer_id = $2 AND kind = 'new'", m.customer.UUID()), "an unknown start is never new MRR")
		require.Equal(t, 1, c.count(t, "mrr_movements", "customer_id = $2 AND kind = 'opening' AND occurred_at BETWEEN $3 AND $4", m.customer.UUID(), renewed.Add(-time.Second), renewed.Add(time.Second)),
			"its MRR opens at the evidence, not at the import")
		require.Equal(t, 1, c.count(t, "reconciliation_findings", "finding_type = 'life.import.start_unknown' AND subject_key = $2 AND resolved_at IS NULL", "subscription:"+id.String()))

		// NMI's schedule states its start date: the history is written again
		// from it.
		fleet := quietFleet(t, c.a.world)
		wakeJobs(t, fleet, "openrails.import_recovery")
		began := start.UTC().Truncate(24 * time.Hour)
		require.Eventually(t, func() bool {
			return c.count(t, "subscriptions", "id = $2 AND started_at IS NOT NULL AND first_seen_at IS NULL", id) == 1
		}, 20*time.Second, 20*time.Millisecond, "NMI states the start")
		read := onlySubscription(t, c.a.alpha, m.customer)
		stated, ok := wire(t, read, "started_at").(string)
		require.True(t, ok, "the API shows the start")
		at, err := time.Parse(time.RFC3339, stated)
		require.NoError(t, err)
		require.True(t, at.Equal(began), "it began when NMI says: %s", at)
		require.True(t, c.firstNewMRR(t, m.customer).Equal(began), "its MRR history begins at its start")
		require.Equal(t, 1, c.count(t, "mrr_movements", "customer_id = $2 AND kind = 'new'", m.customer.UUID()), "once")
		require.Zero(t, c.count(t, "mrr_movements", "customer_id = $2 AND kind = 'opening'", m.customer.UUID()), "the opening is restated")
		require.Equal(t, 1, c.count(t, "reconciliation_findings", "finding_type = 'life.import.start_unknown' AND subject_key = $2 AND resolved_at IS NOT NULL", "subscription:"+id.String()))
	})

	t.Run("OR-J15-S97/a-member-the-source-canceled-with-a-paid-runway-ahead-is-entitled-to-its-end-and-not-after", func(t *testing.T) {
		c := newClaimWorld(t)
		start := c.now.Add(-20 * claimDay)
		m := c.schedule(t, start, start.Add(7*claimDay))
		sale := c.p.core.AddScheduleSale(m.schedule, start)
		vault := c.p.core.Vault(m.vault)
		require.NoError(t, c.p.persist(t.Context()))
		// The member canceled ten days ago and keeps access 200 days on: the
		// runway ends many weekly cycles past the book's horizon.
		end, decided := c.now.Add(200*claimDay), c.now.Add(-10*claimDay)
		res, err := c.a.alpha.ImportBilling(t.Context(), declaredBook(t, map[string]any{
			"as_of": c.now, "default_psp": map[string]any{"key": "nmi"},
			"customers": []any{map[string]any{"customer": m.customer}},
			"payment_methods": []any{map[string]any{"customer": m.customer, "rail": "nmi", "rail_customer_ref": m.vault, "rail_method_ref": vault.BillingID,
				"created_at": start}},
			"subscriptions": []any{map[string]any{"source_id": "runway", "customer": m.customer, "price": c.price, "rail": "nmi",
				"rail_subscription_id": m.schedule, "started_at": start, "paid_through": end,
				"end":            map[string]any{"at": end, "reason": "user_canceled", "canceled_at": decided},
				"payment_method": map[string]any{"rail": "nmi", "rail_customer_ref": m.vault, "rail_method_ref": vault.BillingID}}},
			"transactions": []any{map[string]any{"rail_subscription_id": m.schedule, "transaction_id": sale.TransactionID, "type": "sale", "success": true,
				"amount": "10000000", "currency": "USD", "occurred_at": start}},
		}))
		require.NoError(t, err)
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		sub := onlySubscription(t, c.a.alpha, m.customer)
		require.Equal(t, billing.SubscriptionCanceled, sub.Status)
		require.True(t, sub.EndedAt.Equal(end), "its access runs to the book's end: %s", sub.EndedAt)
		require.True(t, entitled(t, c.a.alpha, m.customer, "nmi:member"), "a paid runway keeps access when the call returns")

		c.a.clock.Advance(end.Add(-claimDay).Sub(c.now))
		require.True(t, entitled(t, c.a.alpha, m.customer, "nmi:member"), "until its end")
		c.a.clock.Advance(2 * claimDay)
		require.False(t, entitled(t, c.a.alpha, m.customer, "nmi:member"), "and not after it")
	})

	t.Run("OR-J15-S98/an-imported-solana-sale-of-unknown-amount-takes-its-usdc-quantity-from-the-chain-and-a-sol-sale-stays-unknown", func(t *testing.T) {
		s := newSolanaWorld(t, false, solanaFixtureOptions{manualFleet: true})
		pass := oneOffPrice(t, s.authorityWorld, "pass", 9_000_000, ptr(720))
		customer := billing.CustomerID(uuid.MustParse(s.alice.ID))
		pay := func(mint string, amount uint64) string {
			t.Helper()
			sig, err := s.node.Pay(solanafake.Transfer{Payer: s.payer.PublicKey(), Recipient: s.treasury.PublicKey().String(), Mint: mint, Amount: amount,
				Reference: solanago.NewWallet().PublicKey().String(), BlockTime: s.clock.Now().Add(-time.Hour)})
			require.NoError(t, err)
			return sig
		}
		usdc, sol := pay(solanafake.DevnetUSDCMint, 9_000_000), pay("", 250_000_000)
		sale := func(source, signature string) map[string]any {
			return map[string]any{"source_id": source, "customer": customer, "rail": "solana", "transaction_id": signature, "currency": "USD",
				"paid_at": s.clock.Now().Add(-time.Hour), "lines": []any{map[string]any{"price": pass, "quantity": 1}}}
		}
		// Legacy recorded the packages and signatures, not what they cost.
		res, err := s.alpha.ImportBilling(t.Context(), declaredBook(t, map[string]any{"as_of": s.clock.Now(), "default_psp": map[string]any{"key": "solana"},
			"customers": []any{map[string]any{"customer": customer}}, "purchases": []any{sale("usdc-sale", usdc), sale("sol-sale", sol)}}))
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"usdc-sale", "sol-sale"}, res.Imported, "%v", res.Reasons)
		rows := func(table, where string, args ...any) int {
			t.Helper()
			var n int
			require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{s.schema, table}.Sanitize()+" WHERE merchant_id = $1 AND "+where,
				append([]any{s.alpha.MerchantID().UUID()}, args...)...).Scan(&n))
			return n
		}
		require.Equal(t, 2, rows("unpriced_purchases", "payment_id IS NULL"))

		// The rail's read: a USDC transfer is its USD amount; SOL is no USD.
		fleet := quietFleet(t, s.world)
		wakeJobs(t, fleet, "openrails.import_recovery")
		require.Eventually(t, func() bool {
			return rows("payments", "transaction_id = $2 AND amount = 9000000 AND currency = 'USD'", usdc) == 1
		}, 20*time.Second, 20*time.Millisecond, "the USDC sale is recorded at the quantity the chain shows")
		require.Equal(t, 1, rows("unpriced_purchases", "source_id = 'usdc-sale' AND payment_id IS NOT NULL"))
		require.Equal(t, 1, rows("reconciliation_findings", "finding_type = 'life.import.purchase_amount_unknown' AND subject_key = 'purchase:usdc-sale' AND resolved_at IS NOT NULL"))
		require.Eventually(t, func() bool {
			return rows("reconciliation_findings", "finding_type = 'life.import.purchase_amount_unknown' AND subject_key = 'purchase:sol-sale' AND resolved_at IS NULL AND evidence->>'chain' LIKE '%lamports of SOL%'") == 1
		}, 20*time.Second, 20*time.Millisecond, "the SOL sale stays unknown, its finding saying why")
		require.Zero(t, rows("payments", "transaction_id = $2", sol), "no rate turns SOL into USD")
		require.True(t, entitled(t, s.alpha, customer, "pass:owned"))
	})

	t.Run("OR-J15-S96/a-sale-the-source-recorded-no-amount-for-grants-its-access-and-no-money-until-a-later-book-states-it", func(t *testing.T) {
		begin := time.Date(2026, time.July, 6, 9, 0, 0, 0, time.UTC)
		a, _ := newPaymentWorld(t, atClock(begin))
		pass := oneOffPrice(t, a, "pass", 9_000_000, ptr(720))
		customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
		paid := begin.Add(-240 * time.Hour)
		rows := func(table, where string, args ...any) int {
			t.Helper()
			var n int
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, table}.Sanitize()+" WHERE merchant_id = $1 AND "+where,
				append([]any{a.alpha.MerchantID().UUID()}, args...)...).Scan(&n))
			return n
		}
		sale := map[string]any{"source_id": "legacy-pass", "customer": customer, "rail": "stripe", "transaction_id": "ch_legacy_pass", "currency": "USD", "paid_at": paid,
			"lines": []any{map[string]any{"price": pass, "quantity": 1}}, "settlement": map[string]any{"asset": "SOL", "quantity": "250000000"}}
		book := func(purchases ...any) billing.DeclaredBilling {
			return declaredBook(t, map[string]any{"as_of": a.clock.Now(), "default_psp": map[string]any{"key": "stripe"},
				"customers": []any{map[string]any{"customer": customer}}, "purchases": purchases})
		}
		res, err := a.alpha.ImportBilling(t.Context(), book(sale))
		require.NoError(t, err)
		require.Equal(t, []string{"legacy-pass"}, res.Imported, "%v", res.Reasons)
		require.True(t, entitled(t, a.alpha, customer, "pass:owned"), "it grants what it bought")
		require.Zero(t, rows("payments", "transaction_id = 'ch_legacy_pass'"), "no amount is invented")
		require.Zero(t, rows("provider_bills", "source_key = 'legacy-pass'"), "nor any bill")
		require.Equal(t, 1, rows("unpriced_purchases", "source_id = 'legacy-pass' AND payment_id IS NULL"))
		require.Equal(t, 1, rows("reconciliation_findings", "finding_type = 'life.import.purchase_amount_unknown' AND resolved_at IS NULL"))

		// The same book again changes nothing; an amount on a line of a sale
		// of unknown amount is refused.
		halfStated := map[string]any{"source_id": "half-stated", "customer": customer, "rail": "stripe", "transaction_id": "ch_half_stated", "currency": "USD", "paid_at": paid,
			"lines": []any{map[string]any{"price": pass, "quantity": 1, "unit_amount": "9000000"}}}
		res, err = a.alpha.ImportBilling(t.Context(), book(sale, halfStated))
		require.NoError(t, err)
		require.Equal(t, []string{"legacy-pass"}, res.Skipped)
		require.Equal(t, []string{"half-stated"}, res.Blocked)
		require.Equal(t, 1, rows("unpriced_purchases", "true"))

		// A later book states the amount: the sale and its money land once.
		a.clock.Advance(time.Hour)
		sale["amount"] = "9000000"
		sale["lines"] = []any{map[string]any{"price": pass, "quantity": 1, "unit_amount": "9000000"}}
		res, err = a.alpha.ImportBilling(t.Context(), book(sale))
		require.NoError(t, err)
		require.Equal(t, []string{"legacy-pass"}, res.Imported, "%v", res.Reasons)
		require.Equal(t, 1, rows("payments", "transaction_id = 'ch_legacy_pass' AND amount = 9000000"))
		require.Equal(t, 1, rows("unpriced_purchases", "source_id = 'legacy-pass' AND payment_id IS NOT NULL"))
		require.Equal(t, 1, rows("reconciliation_findings", "finding_type = 'life.import.purchase_amount_unknown' AND resolved_at IS NOT NULL"))
		require.True(t, entitled(t, a.alpha, customer, "pass:owned"))
	})
}
