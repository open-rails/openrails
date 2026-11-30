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

// liveBook is a member's live NMI schedule as a legacy book has it: its card,
// its signup sale and the paid-through the book records.
func (c *claimWorld) liveBook(m claimed, paid time.Time) billing.DeclaredBilling {
	initial := c.p.core.AddScheduleSale(m.schedule, m.start)
	vault := c.p.core.Vault(m.vault)
	return billing.DeclaredBilling{AsOf: c.now, DefaultPSP: billing.PSPRef{Key: "nmi"},
		Customers: []billing.DeclaredCustomer{{Customer: m.customer}},
		PaymentMethods: []billing.DeclaredPaymentMethod{{Customer: m.customer, Rail: "nmi", RailCustomerRef: m.vault, RailMethodRef: vault.BillingID, CreatedAt: m.start,
			Card: &billing.CardDetails{Brand: ptr("visa"), Last4: ptr("4242")}}},
		Subscriptions: []billing.DeclaredSubscription{{SourceID: "legacy-" + m.schedule, Customer: m.customer, Price: c.price, Rail: "nmi", RailSubscriptionID: m.schedule,
			StartedAt: m.start, PaidThrough: &paid, PaymentMethod: &billing.PaymentMethodRef{Rail: "nmi", RailCustomerRef: m.vault, RailMethodRef: vault.BillingID},
			AcceptedSchedule: c.weekly(m)}},
		Transactions: []billing.DeclaredTransaction{{RailSubscriptionID: m.schedule, TransactionID: initial.TransactionID, Type: "sale", Success: true,
			Amount: 10_000_000, Currency: "USD", OccurredAt: m.start}},
	}
}

// weekly is the schedule's accepted terms: 10 USD a week from a week in.
func (c *claimWorld) weekly(m claimed) *billing.DeclaredProviderSchedule {
	return &billing.DeclaredProviderSchedule{SourceReference: "legacy-" + m.schedule, Amount: 10_000_000, Currency: "USD", IntervalHours: 168, FirstDueAt: m.start.Add(7 * claimDay)}
}

func (c *claimWorld) importBook(t *testing.T, book billing.DeclaredBilling) *billing.BillingImportResult {
	t.Helper()
	require.NoError(t, c.p.persist(t.Context()))
	res, err := c.a.alpha.ImportBilling(t.Context(), book)
	require.NoError(t, err)
	return res
}

// churnCause is the cause of the customer's latest churn.
func (c *claimWorld) churnCause(t *testing.T, customer billing.CustomerID) string {
	t.Helper()
	var cause string
	require.NoError(t, c.a.pool.QueryRow(t.Context(), "SELECT cause FROM "+pgx.Identifier{c.a.schema, "mrr_movements"}.Sanitize()+
		" WHERE merchant_id = $1 AND customer_id = $2 AND kind = 'churn' ORDER BY occurred_at DESC LIMIT 1", c.a.alpha.MerchantID().UUID(), customer.UUID()).Scan(&cause))
	return cause
}

// agreement is the storing charge the schedule's live recurring mandate
// cites, nil for none.
func (c *claimWorld) agreement(t *testing.T, m claimed) *string {
	t.Helper()
	var id *string
	require.NoError(t, c.a.pool.QueryRow(t.Context(), "SELECT md.initial_transaction_id FROM "+pgx.Identifier{c.a.schema, "mandates"}.Sanitize()+" md JOIN "+
		pgx.Identifier{c.a.schema, "subscriptions"}.Sanitize()+" s ON s.merchant_id = md.merchant_id AND s.id = md.subscription_id"+
		" WHERE md.merchant_id = $1 AND s.rail_subscription_id = $2 AND md.status = 'active'", c.a.alpha.MerchantID().UUID(), m.schedule).Scan(&id))
	return id
}

func (c *claimWorld) findings(t *testing.T, kind string) []billing.Finding {
	t.Helper()
	page, err := c.a.alpha.ListFindings(t.Context(), billing.FindingListParams{Type: kind})
	require.NoError(t, err)
	return page.Items
}

func TestImportUnknowns(t *testing.T) {
	t.Run("OR-J15-S92/an-end-the-source-gave-no-reason-for-lands-unknown-undated-and-churns-unknown", func(t *testing.T) {
		c := newClaimWorld(t)
		m := c.schedule(t, c.now.Add(-35*claimDay), c.now.Add(-28*claimDay))
		c.p.core.DeleteSchedule(m.schedule)
		c.land(t, "unknown", m)
		sub := onlySubscription(t, c.a.alpha, m.customer)
		require.Equal(t, billing.SubscriptionCanceled, sub.Status)
		require.Equal(t, "unknown", *sub.CancelType, "the source recorded the end, not why")
		require.Nil(t, sub.CanceledAt, "nor when anyone decided it")
		require.NotNil(t, sub.EndedAt)
		require.True(t, sub.EndedAt.Equal(m.end), "it ended when the source says: %s", sub.EndedAt)
		require.Equal(t, "unknown", c.churnCause(t, m.customer), "no failure evidence: its churn is unknown, not involuntary")

		// A cancel the book has not seen yet, or one after the end it would
		// have caused, is refused.
		early := c.schedule(t, c.now.Add(-14*claimDay), c.now.Add(-7*claimDay))
		late := c.schedule(t, c.now.Add(-14*claimDay), c.now.Add(-7*claimDay))
		future, afterEnd := c.now.Add(time.Hour), late.end.Add(time.Hour)
		res := c.importBook(t, billing.DeclaredBilling{AsOf: c.now, DefaultPSP: billing.PSPRef{Key: "nmi"}, Subscriptions: []billing.DeclaredSubscription{
			{SourceID: "future-cancel", Customer: early.customer, Price: c.price, Rail: "nmi", RailSubscriptionID: early.schedule, StartedAt: early.start, PaidThrough: &early.end,
				End: &billing.DeclaredEnd{At: early.end, Reason: billing.EndUserCanceled, CanceledAt: &future}},
			{SourceID: "cancel-after-end", Customer: late.customer, Price: c.price, Rail: "nmi", RailSubscriptionID: late.schedule, StartedAt: late.start, PaidThrough: &late.end,
				End: &billing.DeclaredEnd{At: late.end, Reason: billing.EndUserCanceled, CanceledAt: &afterEnd}},
		}})
		require.ElementsMatch(t, []string{"future-cancel", "cancel-after-end"}, res.Blocked)
		require.Contains(t, res.Reasons["future-cancel"], "after as_of")
		require.Contains(t, res.Reasons["cancel-after-end"], "after end.at")
	})

	t.Run("OR-J15-S93/nmi-declines-before-an-end-of-unknown-reason-make-it-a-failed-payment", func(t *testing.T) {
		c := newClaimWorld(t)
		m := c.schedule(t, c.now.Add(-35*claimDay), c.now.Add(-28*claimDay))
		// NMI's rebills of the member's card declined; legacy then deleted
		// the schedule and recorded no reason.
		c.p.core.EditVault(m.vault, func(v *nmimock.Vault) { v.Card.Decline = "202" })
		for range 2 {
			c.p.core.RenewSchedule(m.schedule, false)
		}
		c.p.core.DeleteSchedule(m.schedule)
		c.landEnded(t, "unknown", false, m)
		sub := onlySubscription(t, c.a.alpha, m.customer)
		require.Equal(t, "unknown", *sub.CancelType)
		require.Equal(t, 1, c.count(t, "subscription_end_claims", "subscription_id = $2 AND kind = 'unknown'", sub.ID.UUID()), "an end of unknown reason is read for its reason")
		require.Zero(t, c.count(t, "subscriptions", "id = $2 AND deletion_scheduled_at IS NOT NULL", sub.ID.UUID()), "a schedule the source says is dead holds no product")

		fleet := quietFleet(t, c.a.world)
		catchUpsSettled(t, fleet)
		read := onlySubscription(t, c.a.alpha, m.customer)
		require.Equal(t, billing.SubscriptionCanceled, read.Status)
		require.Equal(t, "expired", *read.CancelType, "NMI's declines before the end show the failed payment that ended it")
		require.Equal(t, "expired", c.churnCause(t, m.customer), "its churn is involuntary now")
		require.Zero(t, c.count(t, "subscription_end_claims", "subscription_id = $2", sub.ID.UUID()), "the read settled the claim")
	})

	t.Run("OR-J15-S89/a-paid-through-no-payment-covers-is-unverified-until-nmi-corrects-it", func(t *testing.T) {
		c := newClaimWorld(t)
		// A correction ends access: only an armed merchant's pass applies it.
		armDestructive(t, c.a, true)
		start := c.now.Add(-20 * claimDay)
		m := c.schedule(t, start, c.now.Add(claimDay))
		c.p.core.AddScheduleSale(m.schedule, start.Add(7*claimDay))
		c.p.core.AddScheduleSale(m.schedule, start.Add(14*claimDay))
		// Legacy's expiration runs months past anything paid.
		claim := c.now.Add(200 * claimDay)
		res := c.importBook(t, c.liveBook(m, claim))
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		sub := onlySubscription(t, c.a.alpha, m.customer)
		require.Equal(t, billing.SubscriptionUnverified, sub.Status, "a paid-through no payment covers is a claim, not a fact")
		require.True(t, sub.CurrentPeriodEndsAt.Equal(claim), "its access is kept meanwhile: %s", sub.CurrentPeriodEndsAt)
		require.Equal(t, 1, c.count(t, "subscription_paid_through_claims", "subscription_id = $2", sub.ID.UUID()))

		quietFleet(t, c.a.world)
		// The read settles the claim, then decides the corrected row.
		require.Eventually(t, func() bool {
			return c.count(t, "subscription_paid_through_claims", "true") == 0 && onlySubscription(t, c.a.alpha, m.customer).Status == billing.SubscriptionActive
		}, 20*time.Second, 20*time.Millisecond, "the verifier's read of NMI settles the claim, and NMI's payment of the current cycle confirms that much")
		read := onlySubscription(t, c.a.alpha, m.customer)
		require.NotNil(t, read.CurrentPeriodEndsAt)
		require.WithinDuration(t, c.now.Add(claimDay), *read.CurrentPeriodEndsAt, claimDay, "paid through what NMI's payments cover, not the claim")
		require.Len(t, c.findings(t, "life.import.paid_through_refuted"), 1, "the merchant is told the source claimed more")
	})

	t.Run("OR-J15-S90/a-charge-known-by-id-is-read-from-nmi-and-lands-on-the-schedule-nmi-ties-it-to", func(t *testing.T) {
		c := newClaimWorld(t)
		start := c.now.Add(-20 * claimDay)
		m := c.schedule(t, start, c.now.Add(claimDay))
		renewal := c.p.core.AddScheduleSale(m.schedule, start.Add(7*claimDay))
		// A sale on the member's card that NMI ties to no schedule.
		elsewhere := c.p.core.AddSale(nmimock.Sale{Vault: m.vault, Amount: "5.00", At: start.Add(3 * claimDay)})
		book := c.liveBook(m, start.Add(7*claimDay))
		// The book knows the member's charges by id alone.
		book.TransactionRefs = []billing.DeclaredTransactionRef{
			{SourceID: "renewal", Customer: m.customer, TransactionID: renewal.TransactionID},
			{SourceID: "elsewhere", Customer: m.customer, TransactionID: elsewhere.TransactionID},
		}
		res := c.importBook(t, book)
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		sub := onlySubscription(t, c.a.alpha, m.customer)

		fleet := quietFleet(t, c.a.world)
		wakeJobs(t, fleet, "openrails.charge_attributions")
		require.Eventually(t, func() bool { return c.count(t, "provider_charge_attributions", "status = 'pending'") == 0 }, 20*time.Second, 20*time.Millisecond)
		require.Equal(t, 1, c.count(t, "provider_charge_attributions", "transaction_id = $2 AND status = 'resolved' AND subscription_id = $3", renewal.TransactionID, sub.ID.UUID()),
			"NMI's record ties it to the schedule")
		require.Equal(t, 1, c.count(t, "payments", "transaction_id = $2 AND amount = 10000000", renewal.TransactionID), "its amount is NMI's")
		require.Equal(t, 1, c.count(t, "provider_charge_attributions", "transaction_id = $2 AND status = 'resolved' AND subscription_id IS NULL", elsewhere.TransactionID),
			"no schedule holds it, though it charged the schedule's card")
		require.Equal(t, 1, c.count(t, "payments", "transaction_id = $2 AND amount = 5000000 AND customer_id = $3", elsewhere.TransactionID, m.customer.UUID()),
			"it is the customer's payment, at NMI's amount")

		// A later book names another customer's charge: that ref alone is
		// refused. Its card, undated by the source, is dated when OpenRails
		// recorded it, not by the book's as_of.
		stranger, card := billing.CustomerID(uuid.New()), c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "2222"})
		asOf := c.now.Add(-48 * time.Hour)
		res = c.importBook(t, billing.DeclaredBilling{AsOf: asOf, DefaultPSP: billing.PSPRef{Key: "nmi"}, Customers: []billing.DeclaredCustomer{{Customer: stranger}},
			PaymentMethods:  []billing.DeclaredPaymentMethod{{Customer: stranger, Rail: "nmi", RailCustomerRef: card, RailMethodRef: c.p.core.Vault(card).BillingID}},
			TransactionRefs: []billing.DeclaredTransactionRef{{SourceID: "stolen", Customer: stranger, TransactionID: renewal.TransactionID}}})
		require.Equal(t, []string{"stolen"}, res.Blocked)
		require.Equal(t, "the transaction is already another customer's", res.Reasons["stolen"])
		require.Len(t, c.findings(t, "life.import.transaction_ref_refused"), 1)
		require.Equal(t, 1, c.count(t, "payment_methods", "rail_customer_ref = $2 AND customer_id = $3 AND created_at > $4", card, stranger.UUID(), asOf),
			"the rest of the book lands")
	})

	t.Run("OR-J15-S91/a-mandate-cites-the-agreement-a-book-names-only-once-nmi-confirms-it-stored-the-card", func(t *testing.T) {
		c := newClaimWorld(t)
		start := c.now.Add(-20 * claimDay)
		renewed := c.schedule(t, start, c.now.Add(claimDay))
		rebill := c.p.core.AddScheduleSale(renewed.schedule, start.Add(7*claimDay))
		signed := c.schedule(t, start, c.now.Add(claimDay))
		signup := c.p.core.AddSale(nmimock.Sale{Vault: signed.vault, Amount: "10.00", At: start})
		book := billing.DeclaredBilling{AsOf: c.now, DefaultPSP: billing.PSPRef{Key: "nmi"}}
		for _, x := range []struct {
			m         claimed
			agreement string
		}{{renewed, rebill.TransactionID}, {signed, signup.TransactionID}} {
			vault := c.p.core.Vault(x.m.vault)
			paid := c.now.Add(claimDay)
			method := billing.PaymentMethodRef{Rail: "nmi", RailCustomerRef: x.m.vault, RailMethodRef: vault.BillingID}
			book.PaymentMethods = append(book.PaymentMethods, billing.DeclaredPaymentMethod{Customer: x.m.customer, Rail: "nmi", RailCustomerRef: x.m.vault, RailMethodRef: vault.BillingID,
				RecurringTransactionID: x.agreement, CreatedAt: x.m.start})
			book.Subscriptions = append(book.Subscriptions, billing.DeclaredSubscription{SourceID: "legacy-" + x.m.schedule, Customer: x.m.customer, Price: c.price, Rail: "nmi",
				RailSubscriptionID: x.m.schedule, StartedAt: x.m.start, PaidThrough: &paid, PaymentMethod: &method, AcceptedSchedule: c.weekly(x.m)})
		}
		res := c.importBook(t, book)
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		require.Nil(t, c.agreement(t, renewed), "nothing is cited before NMI confirms it")
		require.Nil(t, c.agreement(t, signed), "nothing is cited before NMI confirms it")

		fleet := quietFleet(t, c.a.world)
		wakeJobs(t, fleet, "openrails.charge_attributions")
		require.Eventually(t, func() bool {
			id := c.agreement(t, signed)
			return id != nil && *id == signup.TransactionID
		}, 20*time.Second, 20*time.Millisecond, "NMI's record shows the signup stored the card")
		require.Eventually(t, func() bool { return len(c.findings(t, "life.import.anchor_unconfirmed")) == 1 }, 20*time.Second, 20*time.Millisecond)
		require.Nil(t, c.agreement(t, renewed), "a charge NMI's recurring engine made is a renewal, not the signup")
	})
}
