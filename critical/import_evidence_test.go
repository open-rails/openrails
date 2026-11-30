//go:build integration

package critical_test

import (
	"net/http"
	"testing"
	"time"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/solanafake"
)

// An import's claims settle only on its provider's evidence, and what its
// source did not record stays unknown until the provider's record fills it.

func TestImportEvidence(t *testing.T) {
	t.Run("OR-J55-S01/a-historical-sale-of-no-recorded-price-names-its-product-and-takes-its-usdc-amount-and-sender-from-the-chain", func(t *testing.T) {
		s := newSolanaWorld(t, false, solanaFixtureOptions{manualFleet: true})
		pass := oneOffPrice(t, s.authorityWorld, "pass", 9_000_000, ptr(720))
		product, err := s.alpha.CreateProduct(t.Context(), billing.CreateProductParams{Key: "member", DisplayName: "Member", Entitlements: []string{"member:access"}})
		require.NoError(t, err)
		customer := billing.CustomerID(uuid.MustParse(s.alice.ID))
		paidAt := s.clock.Now().Add(-time.Hour)
		sender := solanago.NewWallet().PublicKey()
		pay := func(at time.Time) string {
			t.Helper()
			sig, err := s.node.Pay(solanafake.Transfer{Payer: s.payer.PublicKey(), Sender: sender, Recipient: s.treasury.PublicKey().String(), Mint: solanafake.DevnetUSDCMint,
				Amount: 24_000_000, Reference: solanago.NewWallet().PublicKey().String(), BlockTime: at})
			require.NoError(t, err)
			return sig
		}
		windowed, unwindowed, misdated := pay(paidAt), pay(paidAt), pay(paidAt.Add(-72*time.Hour))
		ends := s.clock.Now().Add(29 * 24 * time.Hour)
		sale := func(source, signature string, line map[string]any) map[string]any {
			return map[string]any{"source_id": source, "customer": customer, "rail": "solana", "transaction_id": signature, "currency": "USD",
				"paid_at": paidAt, "lines": []any{line}}
		}
		// Legacy recorded the product and the signature; no price, no amount.
		res, err := s.alpha.ImportBilling(t.Context(), declaredBook(t, map[string]any{"as_of": s.clock.Now(), "default_psp": map[string]any{"key": "solana"},
			"customers": []any{map[string]any{"customer": customer}}, "purchases": []any{
				sale("windowed", windowed, map[string]any{"product": product.ID, "access_ends_at": ends}),
				sale("unwindowed", unwindowed, map[string]any{"product": product.ID}),
				sale("misdated", misdated, map[string]any{"product": product.ID}),
				sale("both", windowed+"x", map[string]any{"product": product.ID, "price": pass}),
			}}))
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"windowed", "unwindowed", "misdated"}, res.Imported, "%v", res.Reasons)
		require.Equal(t, []string{"both"}, res.Blocked)
		require.Contains(t, res.Reasons["both"], "price or product, not both")
		require.True(t, entitled(t, s.alpha, customer, "member:access"), "the window its source recorded grants access")
		rows := func(table, where string, args ...any) int {
			t.Helper()
			var n int
			require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{s.schema, table}.Sanitize()+" WHERE merchant_id = $1 AND "+where,
				append([]any{s.alpha.MerchantID().UUID()}, args...)...).Scan(&n))
			return n
		}
		require.Equal(t, 3, rows("unpriced_purchases", "payment_id IS NULL"))

		fleet := quietFleet(t, s.world)
		wakeJobs(t, fleet, "openrails.import_recovery")
		require.Eventually(t, func() bool {
			return rows("payments", "transaction_id = $2 AND amount = 24000000", windowed) == 1 && rows("payments", "transaction_id = $2 AND amount = 24000000", unwindowed) == 1
		}, 20*time.Second, 20*time.Millisecond, "each price-less USDC sale is recorded at the quantity the chain shows")
		require.Equal(t, 1, rows("invoice_lines", "price_id IS NULL AND product_id = $2 AND amount = 24000000 AND access_duration_hours IS NOT NULL", product.ID.UUID()),
			"the windowed line sold its product at no recorded price, over the window its source recorded")
		require.Equal(t, 1, rows("invoice_lines", "price_id IS NULL AND product_id = $2 AND amount = 24000000 AND access_duration_hours IS NULL", product.ID.UUID()))
		require.Equal(t, 2, rows("payments", "metadata->'settlement'->>'from_wallet' = $2", sender.String()), "the sender is the wallet the token left, not the fee payer")
		require.Zero(t, rows("payments", "metadata->'settlement'->>'from_wallet' = $2", s.payer.PublicKey().String()))
		require.Equal(t, 1, rows("product_access", "source_type = 'purchase' AND customer_id = $2 AND product_id = $3 AND revoked_at IS NULL AND ends_at IS NOT NULL", customer.UUID(), product.ID.UUID()),
			"only the windowed sale grants access, until its recorded end; the others sold no window")
		require.Equal(t, 1, rows("product_access", "source_type = 'purchase' AND customer_id = $2", customer.UUID()))
		require.Eventually(t, func() bool {
			return rows("reconciliation_findings", "finding_type = 'life.import.purchase_amount_unknown' AND subject_key = 'purchase:misdated' AND resolved_at IS NULL AND evidence->>'chain' LIKE '%the chain dates the transaction%'") == 1
		}, 20*time.Second, 20*time.Millisecond, "a transaction the chain dates days from the sale is not taken as its payment")
		require.Zero(t, rows("payments", "transaction_id = $2", misdated))

		s.clock.Advance(30 * 24 * time.Hour)
		require.False(t, entitled(t, s.alpha, customer, "member:access"), "and not after its recorded end")
	})

	t.Run("OR-J55-S02/a-schedule-nmi-says-it-never-held-decides-nothing-its-claim-and-access-stand", func(t *testing.T) {
		c := newClaimWorld(t)
		armDestructive(t, c.a, true)
		m := c.schedule(t, c.now.Add(-20*claimDay), c.now.Add(claimDay))
		// The book names a schedule this key's gateway never held: another
		// account's, or a key that reaches another gateway.
		claim := c.now.Add(200 * claimDay)
		book := c.liveBook(m, claim)
		elsewhere := "9" + m.schedule
		book.Subscriptions[0].RailSubscriptionID, book.Transactions[0].RailSubscriptionID = elsewhere, elsewhere
		res := c.importBook(t, book)
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		sub := onlySubscription(t, c.a.alpha, m.customer)
		require.Equal(t, billing.SubscriptionUnverified, sub.Status)

		quietFleet(t, c.a.world)
		require.Eventually(t, func() bool {
			return c.count(t, "reconciliation_findings", "finding_type = 'pull.subscription.provider_absent' AND subject_key = $2", "subscription:"+sub.ID.UUID().String()) == 1
		}, 20*time.Second, 20*time.Millisecond, "the merchant is told NMI does not know the schedule under this key")
		read := onlySubscription(t, c.a.alpha, m.customer)
		require.Equal(t, billing.SubscriptionUnverified, read.Status, "NMI's not-found is no end")
		require.True(t, read.CurrentPeriodEndsAt.Equal(claim), "nor a refutation of the claim: %s", read.CurrentPeriodEndsAt)
		require.True(t, entitled(t, c.a.alpha, m.customer, "nmi:member"), "unverified keeps access")
		require.Equal(t, 1, c.count(t, "subscription_paid_through_claims", "subscription_id = $2", sub.ID.UUID()), "the claim stands for a read that shows something")
		require.Zero(t, c.count(t, "reconciliation_findings", "finding_type = 'life.import.paid_through_refuted'"))
	})

	t.Run("OR-J55-S03/a-refuted-claim-ends-access-only-through-the-cancel-gate", func(t *testing.T) {
		c := newClaimWorld(t)
		start := c.now.Add(-20 * claimDay)
		m := c.schedule(t, start, c.now.Add(claimDay))
		c.p.core.AddScheduleSale(m.schedule, start.Add(7*claimDay))
		c.p.core.AddScheduleSale(m.schedule, start.Add(14*claimDay))
		claim := c.now.Add(200 * claimDay)
		res := c.importBook(t, c.liveBook(m, claim))
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		sub := onlySubscription(t, c.a.alpha, m.customer)

		// NMI's payments cover a week, not the claim; destructive actions
		// are not armed, so nothing that ends access may apply.
		quietFleet(t, c.a.world)
		require.Eventually(t, func() bool {
			return c.count(t, "reconciliation_findings", "finding_type = 'life.import.paid_through_refuted' AND (evidence->>'held')::boolean") == 1
		}, 20*time.Second, 20*time.Millisecond, "the refutation is held by the cancel gate")
		read := onlySubscription(t, c.a.alpha, m.customer)
		require.Equal(t, billing.SubscriptionUnverified, read.Status)
		require.True(t, read.CurrentPeriodEndsAt.Equal(claim), "the claim stands: %s", read.CurrentPeriodEndsAt)
		require.Equal(t, 1, c.count(t, "subscription_paid_through_claims", "subscription_id = $2", sub.ID.UUID()))
		c.a.clock.Advance(20 * claimDay)
		require.True(t, entitled(t, c.a.alpha, m.customer, "nmi:member"), "access is kept past what NMI's payments cover")
	})

	t.Run("OR-J55-S04/a-canceled-members-runway-is-a-claim-the-provider-read-settles", func(t *testing.T) {
		c := newClaimWorld(t)
		armDestructive(t, c.a, true)
		// Legacy deleted both schedules when the members canceled. One paid
		// a week twenty days ago and claims 200 days; one paid six days ago
		// and claims the rest of its week.
		long := c.schedule(t, c.now.Add(-20*claimDay), c.now.Add(-13*claimDay))
		short := c.schedule(t, c.now.Add(-6*claimDay), c.now.Add(claimDay))
		book := billing.DeclaredBilling{AsOf: c.now, DefaultPSP: billing.PSPRef{Key: "nmi"}}
		for _, r := range []struct {
			m        claimed
			end, was time.Time
		}{{long, c.now.Add(200 * claimDay), c.now.Add(-10 * claimDay)}, {short, c.now.Add(claimDay), c.now.Add(-claimDay)}} {
			decided := r.was
			sale := c.p.core.AddScheduleSale(r.m.schedule, r.m.start)
			c.p.core.DeleteSchedule(r.m.schedule)
			end := r.end
			book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: r.m.customer})
			book.Subscriptions = append(book.Subscriptions, billing.DeclaredSubscription{SourceID: "runway-" + r.m.schedule, Customer: r.m.customer, Price: c.price, Rail: "nmi",
				RailSubscriptionID: r.m.schedule, StartedAt: r.m.start, PaidThrough: &end, End: &billing.DeclaredEnd{At: end, Reason: billing.EndUserCanceled, CanceledAt: &decided}})
			book.Transactions = append(book.Transactions, billing.DeclaredTransaction{RailSubscriptionID: r.m.schedule, TransactionID: sale.TransactionID, Type: "sale", Success: true,
				Amount: 10_000_000, Currency: "USD", OccurredAt: r.m.start})
		}
		res := c.importBook(t, book)
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		landed := onlySubscription(t, c.a.alpha, long.customer)
		require.Equal(t, billing.SubscriptionCanceled, landed.Status)
		require.True(t, entitled(t, c.a.alpha, long.customer, "nmi:member"), "access is kept while the runway is a claim")
		require.Equal(t, 1, c.count(t, "subscription_end_claims", "subscription_id = $2", landed.ID.UUID()), "the runway is the source's claim")
		require.Equal(t, 1, c.count(t, "subscriptions", "id = $2 AND current_period_starts_at IS NULL", landed.ID.UUID()), "the import derives no period start: it is unknown")

		fleet := quietFleet(t, c.a.world)
		var jobErrors []string
		refuted := assert.Eventually(t, func() bool {
			jobErrors = catchUpErrors(t, fleet)
			return c.count(t, "reconciliation_findings", "finding_type = 'life.import.runway_refuted' AND subject_key = $2", "subscription:"+landed.ID.UUID().String()) == 1
		}, 20*time.Second, 20*time.Millisecond)
		require.True(t, refuted, "NMI's payments do not cover the runway (catch-up errors: %v)", jobErrors)
		ended := onlySubscription(t, c.a.alpha, long.customer)
		require.NotNil(t, ended.EndedAt)
		require.WithinDuration(t, c.a.clock.Now(), *ended.EndedAt, time.Minute, "it ends where NMI's payments cover it, never before now")
		require.False(t, entitled(t, c.a.alpha, long.customer, "nmi:member"))
		kept := onlySubscription(t, c.a.alpha, short.customer)
		require.True(t, kept.EndedAt.Equal(c.now.Add(claimDay)), "a runway NMI's payment covers stands: %s", kept.EndedAt)
		require.True(t, entitled(t, c.a.alpha, short.customer, "nmi:member"))
		require.Zero(t, c.count(t, "reconciliation_findings", "finding_type = 'life.import.runway_refuted' AND subject_key = $2", "subscription:"+kept.ID.UUID().String()))
	})

	t.Run("OR-J55-S05/a-ccbill-renewal-of-a-subscription-of-unknown-price-is-recorded-and-extends-access", func(t *testing.T) {
		a := ccbillWebhookWorld(t)
		product, err := a.alpha.CreateProduct(t.Context(), billing.CreateProductParams{Key: "ccbill-member", DisplayName: "CCBill member", Entitlements: []string{"ccbill:member"}})
		require.NoError(t, err)
		alice := customerOf(a.alice)
		now := a.clock.Now().UTC().Truncate(time.Second)
		paid := now.Add(time.Hour)
		// Legacy stored the product and the rebill date, never the price.
		res, err := a.alpha.ImportBilling(t.Context(), billing.DeclaredBilling{AsOf: now, DefaultPSP: billing.PSPRef{Key: "ccbill"}, Customers: []billing.DeclaredCustomer{{Customer: alice}},
			Subscriptions: []billing.DeclaredSubscription{{SourceID: "legacy-ccbill", Customer: alice, Product: product.ID, Rail: "ccbill", RailSubscriptionID: "223344556677889900",
				StartedAt: now.Add(-20 * 24 * time.Hour), PaidThrough: &paid}}})
		require.NoError(t, err)
		require.Equal(t, []string{"legacy-ccbill"}, res.Imported, "%v", res.Reasons)
		require.True(t, entitledTo(t, a.alpha, alice, "ccbill:member"))

		next := now.Add(30 * 24 * time.Hour)
		status, body := ccbillNotice(t, a, "RenewalSuccess", map[string]any{"subscriptionId": "0223344556677889900", "transactionId": "0912233445566778811",
			"billedAmount": "12.34", "billedCurrencyCode": "840", "timestamp": now.Format(time.DateTime), "nextRenewalDate": next.Format(time.DateOnly), "cardType": "VISA", "last4": "1111"})
		require.Equal(t, http.StatusOK, status, body)
		require.EqualValues(t, 12_340_000, ccbillPayments(t, a.world, alice)["0912233445566778811"], "the renewal is the customer's payment at CCBill's amount")
		renewed := onlySubscription(t, a.alpha, alice)
		require.Nil(t, renewed.PriceID, "the price stays unknown")
		require.NotNil(t, renewed.CurrentPeriodEndsAt)
		require.True(t, renewed.CurrentPeriodEndsAt.After(paid), "CCBill's receipt extends the paid period: %s", renewed.CurrentPeriodEndsAt)
		var lines, mrr int
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "invoice_lines"}.Sanitize()+" WHERE merchant_id = $1 AND price_id IS NULL AND product_id = $2 AND amount = 12340000",
			a.alpha.MerchantID().UUID(), product.ID.UUID()).Scan(&lines))
		require.Equal(t, 1, lines, "its bill names the product at no price")
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "subscription_mrr"}.Sanitize()+" WHERE merchant_id = $1 AND subscription_id = $2",
			a.alpha.MerchantID().UUID(), renewed.ID.UUID()).Scan(&mrr))
		require.Zero(t, mrr, "an unknown price adds no MRR")
		a.clock.Advance(10 * 24 * time.Hour)
		require.True(t, entitledTo(t, a.alpha, alice, "ccbill:member"), "access runs past legacy's rebill date")
	})

	t.Run("OR-J55-S06/an-nmi-renewal-of-a-schedule-whose-plan-maps-to-no-price-is-recorded-and-extends-access", func(t *testing.T) {
		c := newClaimWorld(t)
		c.p.core.AddPlan(nmimock.Plan{ID: "legacy-monthly", Name: "Legacy monthly", Amount: "12.00", Days: 30})
		price, err := c.a.alpha.GetPrice(t.Context(), c.price)
		require.NoError(t, err)
		vault := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
		start := c.now.Add(-29 * claimDay)
		schedule := c.p.core.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "legacy-monthly", Amount: "12.00", Days: 30, Created: start, NextBilling: c.now.Add(-time.Hour), Order: "legacy-" + vault})
		c.p.core.AddScheduleSale(schedule, start)
		customer := billing.CustomerID(uuid.New())
		paid := c.now.Add(time.Hour)
		res := c.importBook(t, billing.DeclaredBilling{AsOf: c.now, DefaultPSP: billing.PSPRef{Key: "nmi"}, Customers: []billing.DeclaredCustomer{{Customer: customer}},
			PaymentMethods: []billing.DeclaredPaymentMethod{{Customer: customer, Rail: "nmi", RailCustomerRef: vault, RailMethodRef: c.p.core.Vault(vault).BillingID}},
			Subscriptions: []billing.DeclaredSubscription{{SourceID: "legacy-unmapped", Customer: customer, Product: price.ProductID, Rail: "nmi", RailSubscriptionID: schedule,
				StartedAt: start, PaidThrough: &paid, PaymentMethod: &billing.PaymentMethodRef{Rail: "nmi", RailCustomerRef: vault, RailMethodRef: c.p.core.Vault(vault).BillingID}}}})
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		// NMI renews it on its own plan, which maps to no price of the PSP.
		renewal := c.p.core.RenewSchedule(schedule, true)

		quietFleet(t, c.a.world)
		require.Eventually(t, func() bool {
			return c.count(t, "payments", "transaction_id = $2 AND amount = 12000000", renewal.TransactionID) == 1
		}, 20*time.Second, 20*time.Millisecond, "the verifier records NMI's renewal at NMI's amount")
		var renewed billing.Subscription
		extended := assert.Eventually(t, func() bool {
			renewed = onlySubscription(t, c.a.alpha, customer)
			return renewed.CurrentPeriodEndsAt != nil && renewed.CurrentPeriodEndsAt.After(paid)
		}, 20*time.Second, 20*time.Millisecond)
		var open []string
		rows, err := c.a.pool.Query(t.Context(), "SELECT finding_type || ': ' || COALESCE(recommended_action, '') FROM "+pgx.Identifier{c.a.schema, "reconciliation_findings"}.Sanitize()+" WHERE merchant_id = $1 AND resolved_at IS NULL", c.a.alpha.MerchantID().UUID())
		require.NoError(t, err)
		open, err = pgx.CollectRows(rows, pgx.RowTo[string])
		require.NoError(t, err)
		require.True(t, extended, "NMI's renewal extends the paid period: %s %v (open findings: %v)", renewed.Status, renewed.CurrentPeriodEndsAt, open)
		require.Nil(t, renewed.PriceID)
		c.a.clock.Advance(10 * claimDay)
		require.True(t, entitled(t, c.a.alpha, customer, "nmi:member"))
	})

	t.Run("OR-J55-S07/on-nmi-a-members-cancel-stands-against-a-later-charge-and-any-other-end-yields-to-it", func(t *testing.T) {
		c := newClaimWorld(t)
		canceled := c.schedule(t, c.now.Add(-21*claimDay), c.now.Add(-14*claimDay))
		lapsed := c.schedule(t, c.now.Add(-21*claimDay), c.now.Add(-14*claimDay))
		// NMI went on charging both schedules after the ends the book records.
		for _, m := range []claimed{canceled, lapsed} {
			c.p.core.AddScheduleSale(m.schedule, m.start.Add(14*claimDay))
			c.p.core.AddScheduleSale(m.schedule, c.now)
		}
		c.landEnded(t, "user_canceled", true, canceled)
		c.landEnded(t, "payment_failed", false, lapsed)

		fleet := quietFleet(t, c.a.world)
		catchUpsSettled(t, fleet)
		member := onlySubscription(t, c.a.alpha, canceled.customer)
		require.Equal(t, billing.SubscriptionCanceled, member.Status, "the member's cancel stands")
		require.Equal(t, "user", *member.CancelType)
		require.False(t, entitled(t, c.a.alpha, canceled.customer, "nmi:member"), "a charge after it grants nothing")
		require.Equal(t, 2, c.count(t, "payments", "subscription_id = $2 AND purchased_at > $3", member.ID.UUID(), canceled.end), "each later charge is recorded on it")
		open, err := c.a.alpha.ListProposals(t.Context(), billing.ProposalListParams{PageRequest: billing.PageRequest{Limit: 100}})
		require.NoError(t, err)
		refunds := 0
		for _, p := range open.Items {
			if p.Change != nil && p.Change.Kind == billing.ChangeRefundChargeAfterCancel {
				refunds++
			}
		}
		require.Equal(t, 2, refunds, "each one's refund is a proposal a person decides")
		require.Zero(t, c.count(t, "provider_intents", "intent_type = 'nmi_refund'"), "nothing is refunded automatically")
		require.Equal(t, 1, c.count(t, "provider_intents", "intent_type = 'nmi_delete_subscription' AND subscription_id = $2", member.ID.UUID()), "the member's schedule is stopped")

		restored := onlySubscription(t, c.a.alpha, lapsed.customer)
		require.Equal(t, billing.SubscriptionActive, restored.Status, "a failed payment's end is refuted by a later charge on that schedule")
		require.True(t, entitled(t, c.a.alpha, lapsed.customer, "nmi:member"))
	})

	t.Run("OR-J55-S08/on-ccbill-a-members-cancel-stands-against-a-rebill-and-a-lapse-yields-to-it", func(t *testing.T) {
		a := ccbillWebhookWorld(t)
		price := ccbillMemberPrice(t, a.alpha)
		alice, bob := customerOf(a.alice), customerOf(a.bob)
		now := a.clock.Now().UTC().Truncate(time.Second)
		due := now.Add(-time.Hour)
		land := importLegacyCCBill(t, a.alpha, now)
		member, sale := legacyCCBillMember(alice, price, "223344556677889900", "0812233445566778801", due)
		member.End = declaredEnd("user_canceled", member.PaidThrough, due, false)
		land(member, sale)
		land(legacyCCBillMember(bob, price, "334455667788990011", "0812233445566778803", due))
		// Bob's rebill failed and CCBill expired him.
		status, body := ccbillNotice(t, a, "Cancellation", map[string]any{"subscriptionId": "0334455667788990011", "reason": "failedRB", "source": "failedRB"})
		require.Equal(t, http.StatusOK, status, body)
		next := now.Add(720 * time.Hour)
		rebill := func(sub, transaction string) {
			t.Helper()
			status, body := ccbillNotice(t, a, "RenewalSuccess", map[string]any{"subscriptionId": sub, "transactionId": transaction, "billedAmount": "10.00", "billedCurrencyCode": "840",
				"timestamp": now.Format(time.DateTime), "nextRenewalDate": next.Format(time.DateOnly), "cardType": "VISA", "last4": "1111"})
			require.Equal(t, http.StatusOK, status, body)
		}
		rebill("0223344556677889900", "0912233445566778801")
		rebill("0334455667788990011", "0912233445566778803")

		kept := onlySubscription(t, a.alpha, alice)
		require.Equal(t, billing.SubscriptionStatus("canceled"), kept.Status, "the member's own cancel stands against CCBill's rebill")
		require.Equal(t, "user", *kept.CancelType)
		require.False(t, entitledTo(t, a.alpha, alice, "ccbill:member"))
		require.EqualValues(t, 10_000_000, ccbillPayments(t, a.world, alice)["0912233445566778801"], "the rebill is recorded")
		open, err := a.alpha.ListProposals(t.Context(), billing.ProposalListParams{PageRequest: billing.PageRequest{Limit: 100}})
		require.NoError(t, err)
		proposalOf(t, open.Items, billing.ChangeRefundChargeAfterCancel, "0912233445566778801")
		var stops int
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "provider_intents"}.Sanitize()+" WHERE merchant_id = $1 AND intent_type = 'ccbill_cancel_subscription' AND subscription_id = $2",
			a.alpha.MerchantID().UUID(), kept.ID.UUID()).Scan(&stops))
		require.Equal(t, 1, stops, "the member's CCBill schedule is stopped")

		require.Equal(t, billing.SubscriptionActive, onlySubscription(t, a.alpha, bob).Status, "CCBill's rebill restores a lapse")
		require.True(t, entitledTo(t, a.alpha, bob, "ccbill:member"))
	})

	t.Run("OR-J55-S09/an-ended-subscription-its-source-never-dated-adds-no-mrr-and-nmi-dates-only-its-start", func(t *testing.T) {
		c := newClaimWorld(t)
		start := c.now.Add(-120 * claimDay)
		// An earlier schedule of a member, replaced long ago: legacy's logs
		// name it and its first charge, not when it began or ended.
		m := c.schedule(t, start, start.Add(7*claimDay))
		first := c.p.core.AddScheduleSale(m.schedule, start)
		last := c.p.core.AddScheduleSale(m.schedule, start.Add(7*claimDay))
		c.p.core.DeleteSchedule(m.schedule)
		res := c.importBook(t, billing.DeclaredBilling{AsOf: c.now, DefaultPSP: billing.PSPRef{Key: "nmi"}, Customers: []billing.DeclaredCustomer{{Customer: m.customer}},
			Subscriptions: []billing.DeclaredSubscription{{SourceID: "earlier-" + m.schedule, Customer: m.customer, Price: c.price, Rail: "nmi", RailSubscriptionID: m.schedule,
				End: &billing.DeclaredEnd{Reason: billing.EndUnknown}}},
			Transactions: []billing.DeclaredTransaction{{RailSubscriptionID: m.schedule, TransactionID: first.TransactionID, Type: "sale", Success: true,
				Amount: 10_000_000, Currency: "USD", OccurredAt: start}}})
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		sub := onlySubscription(t, c.a.alpha, m.customer)
		require.Equal(t, billing.SubscriptionCanceled, sub.Status)
		require.Nil(t, sub.StartedAt, "its start is unknown")
		require.Nil(t, sub.EndedAt, "and so is its end")
		require.False(t, entitled(t, c.a.alpha, m.customer, "nmi:member"))
		require.Zero(t, c.count(t, "mrr_movements", "customer_id = $2", m.customer.UUID()), "an undated end adds no MRR and no churn")
		require.Equal(t, 1, c.count(t, "reconciliation_findings", "finding_type = 'life.import.end_unknown' AND resolved_at IS NULL"))
		require.Equal(t, 1, c.count(t, "subscriptions", "id = $2 AND last_seen_at"+near, sub.ID.UUID(), start), "its latest evidence is the charge legacy logged")

		fleet := quietFleet(t, c.a.world)
		wakeJobs(t, fleet, "openrails.import_recovery")
		require.Eventually(t, func() bool {
			return c.count(t, "subscriptions", "id = $2 AND started_at IS NOT NULL AND first_seen_at IS NULL", sub.ID.UUID()) == 1
		}, 20*time.Second, 20*time.Millisecond, "NMI dates its start")
		require.Equal(t, 1, c.count(t, "subscriptions", "id = $2 AND ended_at IS NULL AND last_seen_at"+near, sub.ID.UUID(), last.At),
			"NMI records no end of a deleted schedule: its last charge raises the bound, no end is invented from it")
		require.Nil(t, onlySubscription(t, c.a.alpha, m.customer).EndedAt)
		require.Zero(t, c.count(t, "mrr_movements", "customer_id = $2", m.customer.UUID()), "it adds no MRR while its end is unknown")
		require.Equal(t, 1, c.count(t, "reconciliation_findings", "finding_type = 'life.import.end_unknown' AND resolved_at IS NULL"))
	})

	t.Run("OR-J55-S10/a-later-book-ending-a-row-an-earlier-one-held-live-lands-its-own-dates", func(t *testing.T) {
		c := newClaimWorld(t)
		armDestructive(t, c.a, true)
		start := c.now.Add(-20 * claimDay)
		m := c.schedule(t, start, c.now.Add(claimDay))
		res := c.importBook(t, c.liveBook(m, c.now.Add(30*claimDay)))
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		require.True(t, entitled(t, c.a.alpha, m.customer, "nmi:member"))

		// The next run's book: legacy voided it five days ago, decided
		// eight days ago.
		c.a.clock.Advance(time.Hour)
		asOf := c.a.clock.Now()
		ended, decided := c.now.Add(-5*claimDay), c.now.Add(-8*claimDay)
		book := c.liveBook(m, c.now.Add(30*claimDay))
		book.AsOf = asOf
		book.Subscriptions[0].AcceptedSchedule = nil
		book.Subscriptions[0].End = &billing.DeclaredEnd{At: ended, Reason: billing.EndUserCanceled, CanceledAt: &decided}
		res = c.importBook(t, book)
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		sub := onlySubscription(t, c.a.alpha, m.customer)
		require.Equal(t, billing.SubscriptionCanceled, sub.Status)
		require.Equal(t, "user", *sub.CancelType, "of the reason the book records")
		require.True(t, sub.EndedAt.Equal(ended), "ended when the book says, not at its horizon: %s", sub.EndedAt)
		require.NotNil(t, sub.CanceledAt)
		require.True(t, sub.CanceledAt.Equal(decided), "decided when the book says: %s", sub.CanceledAt)
		require.False(t, entitled(t, c.a.alpha, m.customer, "nmi:member"), "access the old claim gave ends")
	})

	t.Run("OR-J55-S11/one-decline-before-an-end-of-unknown-reason-is-no-failed-payment-and-dates-no-cancel", func(t *testing.T) {
		c := newClaimWorld(t)
		m := c.schedule(t, c.now.Add(-35*claimDay), c.now.Add(-28*claimDay))
		c.p.core.EditVault(m.vault, func(v *nmimock.Vault) { v.Card.Decline = "202" })
		c.p.core.RenewSchedule(m.schedule, false)
		c.p.core.DeleteSchedule(m.schedule)
		c.landEnded(t, "unknown", false, m)

		fleet := quietFleet(t, c.a.world)
		catchUpsSettled(t, fleet)
		sub := onlySubscription(t, c.a.alpha, m.customer)
		require.Zero(t, c.count(t, "subscription_end_claims", "subscription_id = $2", sub.ID.UUID()), "the read settled the claim")
		require.Equal(t, "unknown", *sub.CancelType, "one decline is no cause: the member may have canceled after it")
		require.Nil(t, sub.CanceledAt, "no one recorded when it was decided")
	})

	t.Run("OR-J55-S12/a-book-transaction-of-a-subscription-it-does-not-declare-is-refused-not-dropped", func(t *testing.T) {
		c := newClaimWorld(t)
		m := c.schedule(t, c.now.Add(-20*claimDay), c.now.Add(claimDay))
		sale := c.p.core.AddScheduleSale(m.schedule, m.start)
		require.NoError(t, c.p.persist(t.Context()))
		_, err := c.a.alpha.ImportBilling(t.Context(), billing.DeclaredBilling{AsOf: c.now, DefaultPSP: billing.PSPRef{Key: "nmi"}, Customers: []billing.DeclaredCustomer{{Customer: m.customer}},
			Transactions: []billing.DeclaredTransaction{{RailSubscriptionID: m.schedule, TransactionID: sale.TransactionID, Type: "sale", Success: true,
				Amount: 10_000_000, Currency: "USD", OccurredAt: m.start}}})
		require.Error(t, err, "a charge of no subscription in the book is refused with it, not dropped")
		require.Contains(t, err.Error(), "does not declare")
	})

	t.Run("OR-J55-S13/on-stripe-a-members-cancel-stands-against-a-later-paid-invoice-whose-refund-is-a-proposal", func(t *testing.T) {
		a, accounts, sub := stripeMembership(t, func(w *world) { w.posture = "readonly" })
		stripe := accounts.accounts["sk_test_old"].core
		remote := *sub.RailSubscriptionID
		fleet := startFleet(t, a.world)
		status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/cancel", a.aliceToken, map[string]any{"reason": "Done with it"})
		require.Equal(t, http.StatusOK, status, string(raw))
		subscriptionState(t, a, sub.ID, "canceled")
		// Stripe, which has not heard of the cancel, bills the next period.
		a.clock.Advance(time.Minute)
		stripe.RenewSubscription(remote, true)
		events, unsubscribe := fleet.Subscribe(river.EventKindJobCompleted, river.EventKindJobFailed)
		defer unsubscribe()
		job, err := fleet.Insert(t.Context(), subscriptionConvergeJob{PSPID: uuid.UUID(sub.PSPID), MerchantID: a.alpha.MerchantID().UUID(), Rail: "stripe", SubscriptionReference: remote},
			&river.InsertOpts{Queue: openrails.QueueBilling})
		require.NoError(t, err)
		deadline := time.After(20 * time.Second)
	converged:
		for {
			select {
			case event := <-events:
				if event != nil && event.Job.ID == job.Job.ID {
					require.Equal(t, river.EventKindJobCompleted, event.Kind, "%+v", event.Job.Errors)
					break converged
				}
			case <-deadline:
				t.Fatal("the subscription's convergence did not finish")
			}
		}
		kept := subscriptionState(t, a, sub.ID, "canceled")
		require.Equal(t, "user", *kept.CancelType, "Stripe's later charge revives no member's cancel")
		open, err := a.alpha.ListProposals(t.Context(), billing.ProposalListParams{PageRequest: billing.PageRequest{Limit: 100}})
		require.NoError(t, err)
		refunds := 0
		for _, p := range open.Items {
			if p.Change != nil && p.Change.Kind == billing.ChangeRefundChargeAfterCancel {
				refunds++
			}
		}
		require.Equal(t, 1, refunds, "the charge's refund is a proposal a person decides")
		var auto, stops int
		intents := pgx.Identifier{a.schema, "provider_intents"}.Sanitize()
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FILTER (WHERE intent_type = 'stripe_refund'), count(*) FILTER (WHERE intent_type = 'stripe_cancel_subscription') FROM "+intents+
			" WHERE merchant_id = $1", a.alpha.MerchantID().UUID()).Scan(&auto, &stops))
		require.Zero(t, auto, "nothing is refunded automatically")
		require.NotZero(t, stops, "the member's Stripe subscription is stopped")
	})
	t.Run("OR-J55-S15/a-receipt-shared-by-two-psps-is-refused-before-the-book-writes", func(t *testing.T) {
		a, p := newNMIWorld(t, func(w *world) {
			m := cfgMerchant(w.cfg, "alpha")
			m.PSPs["nmi-secondary"] = openrails.NMIPSP{GatewayID: "critical-secondary-gateway", Environment: billing.EnvironmentTest}.PSPConfig()
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		p.core.AddPlan(nmimock.Plan{ID: "weekly", Name: "Weekly", Amount: "10.00", Days: 7})
		product, err := a.alpha.CreateProduct(t.Context(), billing.CreateProductParams{Key: "receipt-scope", DisplayName: "Receipt scope"})
		require.NoError(t, err)
		priceAt := func(psp string) billing.PriceID {
			price, err := a.alpha.CreateProviderPrice(t.Context(), billing.CreateProviderPriceParams{
				ProductID: product.ID, Key: psp + "-weekly", PSP: psp, PlanID: "weekly", Currency: "USD",
				UnitAmount: ptr(int64(10_000_000)), BillingIntervalHours: ptr(168),
			})
			require.NoError(t, err)
			return price.ID
		}
		c := &claimWorld{a: a, p: p, now: a.clock.Now()}
		start := c.now.Add(-60 * claimDay)
		end := start.Add(7 * claimDay)
		customers := []billing.CustomerID{billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())}
		const transaction, schedule = "90012301", "fixture-shared-schedule"
		book := billing.DeclaredBilling{AsOf: c.now, DefaultPSP: billing.PSPRef{Key: "nmi"},
			Subscriptions: []billing.DeclaredSubscription{
				{SourceID: "original", Customer: customers[0], Price: priceAt("nmi"), Rail: "nmi", RailSubscriptionID: schedule,
					StartedAt: start, PaidThrough: &end, End: &billing.DeclaredEnd{At: end, Reason: billing.EndUserCanceled}},
				{SourceID: "other", Customer: customers[1], Price: priceAt("nmi-secondary"), Rail: "nmi", RailSubscriptionID: schedule,
					PSP: billing.PSPRef{Key: "nmi-secondary"}, StartedAt: start, PaidThrough: &end, End: &billing.DeclaredEnd{At: end, Reason: billing.EndUserCanceled}},
			},
			Transactions: []billing.DeclaredTransaction{{RailSubscriptionID: schedule, TransactionID: transaction, Type: "sale",
				Success: true, Amount: 10_000_000, Currency: "USD", OccurredAt: start}},
		}
		_, err = a.alpha.ImportBilling(t.Context(), book)
		require.ErrorContains(t, err, "ambiguous")
		require.Zero(t, c.count(t, "subscriptions", "true"))
		require.Zero(t, c.count(t, "payments", "true"))
		require.Zero(t, c.count(t, "ledger_transfers", "true"))

		book.Subscriptions = book.Subscriptions[:1]
		res := c.importBook(t, book)
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		c.importBook(t, book)
		require.Equal(t, 1, c.count(t, "subscriptions", "true"))
		require.Equal(t, 1, c.count(t, "payments", "transaction_id = $2", transaction))
		require.Equal(t, 1, c.count(t, "payments", "transaction_id = $2 AND customer_id = $3", transaction, customers[0].UUID()))
	})
}

// catchUpErrors are the errors the PSP catch-up jobs recorded, for a failure
// message.
func catchUpErrors(t *testing.T, fleet *river.Client[pgx.Tx]) []string {
	t.Helper()
	jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.psp_catch_up").First(50))
	if err != nil {
		return []string{err.Error()}
	}
	var out []string
	for _, j := range jobs.Jobs {
		for _, e := range j.Errors {
			out = append(out, e.Error)
		}
	}
	return out
}
