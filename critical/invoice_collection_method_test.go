//go:build integration

package critical_test

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
)

// Every invoice carries how it is collected: charged to the customer's card
// when due and retried on the dunning policy, or sent for them to pay.
func TestInvoiceCollectionMethod(t *testing.T) {
	t.Run("OR-J16-S212/a-send-invoice-renewal-is-never-charged-and-ends-unpaid-at-its-due-by", func(t *testing.T) {
		a, p, sub := purchasedMembership(t, 7*24)
		due := *sub.CurrentPeriodEndsAt
		enableLifecycleMaintenance(t, a)
		// The card the membership renews on is closed: it cannot be charged.
		tag, err := a.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{a.schema, "payment_methods"}.Sanitize()+" SET status = 'closed' WHERE merchant_id = $1 AND customer_id = $2",
			a.alpha.MerchantID().UUID(), sub.CustomerID.UUID())
		require.NoError(t, err)
		require.NotZero(t, tag.RowsAffected())
		a.clock.advanceTo(due)
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		waiting := subscriptionSubState(t, a, sub.ID, "past_due", "awaiting_method")
		require.NotNil(t, waiting.Dunning)
		require.NotNil(t, waiting.Dunning.InvoiceID)
		require.True(t, waiting.Dunning.WaitingForNewCard)
		require.Nil(t, waiting.Dunning.NextRetryAt)
		require.NotNil(t, waiting.Dunning.FinalRetryAt)
		invoice, err := a.alpha.Invoices().Get(t.Context(), *waiting.Dunning.InvoiceID)
		require.NoError(t, err)
		require.Equal(t, billing.CollectSendInvoice, invoice.CollectionMethod, "a renewal its card cannot pay is sent for the customer to pay")
		require.Equal(t, billing.InvoiceOpen, invoice.Status)
		// Passes before its due-by charge nothing.
		end := *waiting.Dunning.FinalRetryAt
		a.clock.advanceTo(end.Add(-time.Hour))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		subscriptionSubState(t, a, sub.ID, "past_due", "awaiting_method")
		require.Len(t, p.effects(t), 1, "only the purchase was charged")
		// At its due-by it ends unpaid, as a spent case does.
		a.clock.Advance(2 * time.Hour)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		subscriptionState(t, a, sub.ID, "ended")
		eventually(t, func() bool {
			invoice, err = a.alpha.Invoices().Get(t.Context(), *waiting.Dunning.InvoiceID)
			return err == nil && invoice.Status == billing.InvoiceVoid
		}, 20*time.Second, 20*time.Millisecond, "the ended renewal is owed no more")
		require.Len(t, p.effects(t), 1, "nothing was charged automatically")
		var tries int
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "payment_attempts"}.Sanitize()+" WHERE invoice_id = $1",
			invoice.ID.UUID()).Scan(&tries))
		require.Zero(t, tries, "no attempt was made on it")
	})
	t.Run("OR-J16-S213/a-merchant-invoice-charged-automatically-is-charged-on-the-default-card-and-retried-on-the-policy", func(t *testing.T) {
		a, p, customer := usageBillingAccount(t, false)
		invoices := pgx.Identifier{a.schema, "invoices"}.Sanitize()
		// A subscription starts with the customer present: an invoice charged
		// automatically sells no recurring price.
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "auto-plan", DisplayName: "Plan", Entitlements: []string{"auto-plan:member"}})
		require.NoError(t, err)
		monthly, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "auto-plan-monthly", Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), BillingIntervalMonths: ptr(1)}})
		require.NoError(t, err)
		_, err = a.alpha.Invoices().Create(t.Context(), billing.CreateInvoiceParams{CustomerID: customer, Lines: []billing.LineParams{{PriceID: monthly.ID}},
			CollectionMethod: billing.CollectChargeAutomatically}, openrails.WithIdempotencyKey("auto-recurring"))
		require.ErrorContains(t, err, "recurring")
		report := oneOffPrice(t, a, "report", amount("25 USD"), nil)
		sent := len(p.core.Attempts())
		p.core.SetDecline("4242", "202")
		invoice, err := a.alpha.Invoices().Create(t.Context(), billing.CreateInvoiceParams{CustomerID: customer, Lines: []billing.LineParams{{PriceID: report}},
			CollectionMethod: billing.CollectChargeAutomatically}, openrails.WithIdempotencyKey("auto-report"))
		require.NoError(t, err)
		require.Equal(t, billing.CollectChargeAutomatically, invoice.CollectionMethod)
		require.Equal(t, billing.InvoiceOpen, invoice.Status)
		// The next pass charges the default card; the decline is charged
		// against the retry budget and the next retry spaced from it.
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		var next *time.Time
		var declines int
		eventually(t, func() bool {
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT next_collection_attempt_at, dunning_declines FROM "+invoices+" WHERE id = $1", invoice.ID.UUID()).Scan(&next, &declines))
			return declines == 1 && next != nil
		}, 20*time.Second, 20*time.Millisecond, "the decline schedules a retry")
		require.True(t, next.After(a.clock.Now()), "the retry waits its spacing")
		require.Len(t, p.core.Attempts(), sent+1)
		current, err := a.alpha.Invoices().Get(t.Context(), invoice.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceOpen, current.Status)
		require.NotNil(t, current.Payment.LastPaymentError)
		require.False(t, entitled(t, a.alpha, customer, "report:owned"))
		// Nothing is charged before the retry is due.
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		require.Len(t, p.core.Attempts(), sent+1)
		// The retry is charged when due, pays the invoice and fulfils it.
		p.core.SetDecline("4242", "")
		a.clock.advanceTo(*next)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		eventually(t, func() bool {
			current, err = a.alpha.Invoices().Get(t.Context(), invoice.ID)
			return err == nil && current.Status == billing.InvoicePaid
		}, 20*time.Second, 20*time.Millisecond, "the retry pays it")
		require.Len(t, p.core.Attempts(), sent+2)
		require.NotNil(t, current.Payment.PaymentID)
		payment, err := a.alpha.Payments().Get(t.Context(), *current.Payment.PaymentID)
		require.NoError(t, err)
		require.Equal(t, decUSD(25_000_000), payment.Amount)
		require.True(t, entitled(t, a.alpha, customer, "report:owned"), "the paid invoice is fulfilled")
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT next_collection_attempt_at FROM "+invoices+" WHERE id = $1", invoice.ID.UUID()).Scan(&next))
		require.Nil(t, next, "paid, nothing is scheduled")
		var tries int
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "payment_attempts"}.Sanitize()+" WHERE invoice_id = $1",
			invoice.ID.UUID()).Scan(&tries))
		require.Equal(t, 2, tries, "the decline and the paid retry")
	})
	t.Run("OR-J26-S81/an-open-usage-invoice-is-collected-as-its-customers-profile-now-says", func(t *testing.T) {
		a, p, customer := usageBillingWorld(t, true)
		oneUsage(t, a.alpha, usageInput(customer, "profile-follow", 3))
		fleet := quietFleet(t, a.world)
		a.clock.Advance(12 * time.Hour)
		runUsageDue(t, fleet)
		issued, err := a.alpha.Invoices().Get(t.Context(), oneUsageInvoice(t, a, customer).ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceOpen, issued.Status)
		require.Equal(t, billing.CollectSendInvoice, issued.CollectionMethod)
		require.Nil(t, issued.Usage.NextCollectionAttemptAt, "sent, it is never charged")
		sent := len(p.core.Attempts())
		runUsageDue(t, fleet)
		require.Len(t, p.core.Attempts(), sent)
		// The profile now has it charged: the open invoice follows from its
		// next step, its content as issued.
		_, err = a.alpha.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{InvoiceProfile: catalog.Value(billing.InvoiceProfile{
			CollectionMethod: billing.CollectChargeAutomatically, PONumber: "PO-LATER"})})
		require.NoError(t, err)
		followed, err := a.alpha.Invoices().Get(t.Context(), issued.ID)
		require.NoError(t, err)
		require.Equal(t, billing.CollectChargeAutomatically, followed.CollectionMethod)
		require.NotNil(t, followed.Usage.NextCollectionAttemptAt)
		require.Equal(t, issued.Total, followed.Total)
		sameInstant(t, issued.Usage.DueAt, followed.Usage.DueAt)
		require.Equal(t, issued.Usage.PONumber, followed.Usage.PONumber, "the profile's document fields stay as issued")
		runUsageDue(t, fleet)
		eventually(t, func() bool {
			paid, err := a.alpha.Invoices().Get(t.Context(), issued.ID)
			return err == nil && paid.Status == billing.InvoicePaid
		}, 20*time.Second, 20*time.Millisecond, "the next pass charges it")
		require.Len(t, p.core.Attempts(), sent+1)
	})
}
