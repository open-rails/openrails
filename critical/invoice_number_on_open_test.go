//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	postgresmigrations "github.com/open-rails/openrails/internal/migrate/postgres"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/sqlschema"
	"github.com/open-rails/openrails/internal/stripemock"
)

func invoiceHostEvents(t *testing.T, client *openrails.Client, invoiceID billing.InvoiceID) map[billing.HostEventType]billing.InvoiceHostEvent {
	t.Helper()
	page, err := invoke[*billing.EventPage](t.Context(), client, "ListEvents", billing.EventListParams{
		Types: []string{
			string(billing.HostEventInvoiceCreated),
			string(billing.HostEventInvoiceFinalized),
			string(billing.HostEventInvoicePaid),
			string(billing.HostEventInvoiceVoided),
			string(billing.HostEventInvoiceMarkedUncollectible),
		},
		Limit: 200,
	})
	require.NoError(t, err)
	out := map[billing.HostEventType]billing.InvoiceHostEvent{}
	for _, ev := range page.Data {
		var data billing.InvoiceHostEvent
		require.NoError(t, json.Unmarshal(ev.Data, &data))
		if data.InvoiceID == invoiceID {
			out[billing.HostEventType(ev.Type)] = data
		}
	}
	return out
}

func TestInvoiceNumberOnOpen(t *testing.T) {
	t.Run("merchant-open-paid-void-and-sequential", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		_, price := publicSale(t, a, "numbered-merchant", amount("9.99 USD"), nil)
		aliceID := billing.CustomerID(uuid.MustParse(a.alice.ID))

		// Separate open invoices immediately receive distinct numbers >= 1001
		// (invoice_number_seq uses CACHE 64 per connection, so separate pooled
		// requests may draw from distinct cached blocks).
		first := billFor(t, a, "num-seq-1", price.ID)
		require.Equal(t, billing.InvoiceOpen, first.Status)
		require.NotNil(t, first.Number)
		require.GreaterOrEqual(t, *first.Number, int64(1001))

		second := billFor(t, a, "num-seq-2", price.ID)
		require.Equal(t, billing.InvoiceOpen, second.Status)
		require.NotNil(t, second.Number)
		require.GreaterOrEqual(t, *second.Number, int64(1001))
		require.NotEqual(t, *first.Number, *second.Number)

		// Paying the first open invoice preserves its exact number (no renumbering).
		status, raw := a.request(t, http.MethodPost, "/v1/me/invoices/"+first.ID.String()+"/pay", a.aliceToken,
			billing.PayParams{ExpectedTotal: decUSD(9_990_000), Payment: billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}},
			map[string]string{"Idempotency-Key": "pay-num-seq-1"})
		require.Equal(t, http.StatusOK, status, string(raw))
		paid, err := a.alphaRemote.Invoices().Get(t.Context(), first.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, paid.Status)
		require.Equal(t, first.Number, paid.Number)

		firstEvents := invoiceHostEvents(t, a.alpha, first.ID)
		require.Equal(t, first.Number, firstEvents[billing.HostEventInvoiceCreated].Number)
		require.Equal(t, first.Number, firstEvents[billing.HostEventInvoiceFinalized].Number)
		require.Equal(t, first.Number, firstEvents[billing.HostEventInvoicePaid].Number)

		// Voiding an open invoice preserves its number.
		voided, err := invoke[*billing.Invoice](t.Context(), a.alphaRemote, "VoidInvoice", second.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceVoid, voided.Status)
		require.Equal(t, second.Number, voided.Number)

		secondEvents := invoiceHostEvents(t, a.alpha, second.ID)
		require.Equal(t, second.Number, secondEvents[billing.HostEventInvoiceCreated].Number)
		require.Equal(t, second.Number, secondEvents[billing.HostEventInvoiceFinalized].Number)
		require.Equal(t, second.Number, secondEvents[billing.HostEventInvoiceVoided].Number)

		// Opening a third invoice after paying first and voiding second receives
		// its own distinct number >= 1001.
		third := billFor(t, a, "num-seq-3", price.ID)
		require.NotNil(t, third.Number)
		require.GreaterOrEqual(t, *third.Number, int64(1001))
		seen := map[int64]bool{*first.Number: true, *second.Number: true}
		require.False(t, seen[*third.Number], "duplicate invoice number %d", *third.Number)
		seen[*third.Number] = true

		// Concurrent open invoices for the same merchant all get distinct non-nil
		// numbers >= 1001.
		const workers = 4
		var wg sync.WaitGroup
		concurrent := make([]*billing.Invoice, workers)
		errs := make([]error, workers)
		for i := range workers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				inv, err := a.alphaRemote.Invoices().Create(t.Context(), billing.CreateInvoiceParams{
					CustomerID: aliceID,
					Lines:      []billing.LineParams{{PriceID: price.ID}},
				}, openrails.WithIdempotencyKey(fmt.Sprintf("num-conc-%d", idx)))
				concurrent[idx] = inv
				errs[idx] = err
			}(i)
		}
		wg.Wait()
		for i := range workers {
			require.NoError(t, errs[i])
			require.Equal(t, billing.InvoiceOpen, concurrent[i].Status)
			require.NotNil(t, concurrent[i].Number)
			require.GreaterOrEqual(t, *concurrent[i].Number, int64(1001))
			require.False(t, seen[*concurrent[i].Number], "duplicate invoice number %d", *concurrent[i].Number)
			seen[*concurrent[i].Number] = true
		}
	})

	t.Run("checkout-invoice-keeps-number-on-settle", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		_, price := publicSale(t, a, "numbered-checkout", amount("9.99 USD"), nil)
		before := billFor(t, a, "before-checkout", price.ID)
		require.NotNil(t, before.Number)
		require.GreaterOrEqual(t, *before.Number, int64(1001))

		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: price.ID}},
			ExpectedTotal: ptr(decUSD(9_990_000)),
			Payment:       &billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})},
		}, map[string]string{"Idempotency-Key": "checkout-numbered-once"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		var session billing.CheckoutSession
		require.NoError(t, json.Unmarshal(raw, &session))
		require.Equal(t, billing.CheckoutSessionComplete, session.Status)
		require.NotNil(t, session.InvoiceID)

		inv, err := a.alpha.Invoices().Get(t.Context(), *session.InvoiceID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, inv.Status)
		require.NotNil(t, inv.Number)
		require.GreaterOrEqual(t, *inv.Number, int64(1001))
		require.NotEqual(t, *before.Number, *inv.Number)

		events := invoiceHostEvents(t, a.alpha, inv.ID)
		require.Equal(t, inv.Number, events[billing.HostEventInvoiceCreated].Number)
		require.Equal(t, inv.Number, events[billing.HostEventInvoiceFinalized].Number)
		require.Equal(t, inv.Number, events[billing.HostEventInvoicePaid].Number)

		after := billFor(t, a, "after-checkout", price.ID)
		require.NotNil(t, after.Number)
		require.GreaterOrEqual(t, *after.Number, int64(1001))
		require.NotEqual(t, *before.Number, *after.Number)
		require.NotEqual(t, *inv.Number, *after.Number)
	})

	t.Run("usage-invoice-open-uncollectible-void-and-paid", func(t *testing.T) {
		// Uncollectible then paid preserves the number assigned on open.
		a, customer, invoiceID := openUsageInvoice(t)
		opened := oneUsageInvoice(t, a, customer)
		require.Equal(t, invoiceID, opened.ID)
		require.Equal(t, billing.InvoiceOpen, opened.Status)
		require.NotNil(t, opened.Number)
		openNumber := *opened.Number

		uncollectible, err := invoke[*billing.Invoice](t.Context(), a.alpha, "MarkInvoiceUncollectible", invoiceID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceUncollectible, uncollectible.Status)
		require.NotNil(t, uncollectible.Number)
		require.Equal(t, openNumber, *uncollectible.Number)

		remit(t, a, invoiceID, 30_000_000, "bank-numbered-usage")
		paid := oneUsageInvoice(t, a, customer)
		require.Equal(t, billing.InvoicePaid, paid.Status)
		require.NotNil(t, paid.Number)
		require.Equal(t, openNumber, *paid.Number)

		events := invoiceHostEvents(t, a.alpha, invoiceID)
		require.Nil(t, events[billing.HostEventInvoiceCreated].Number, "draft usage invoice has no number at creation")
		require.Equal(t, &openNumber, events[billing.HostEventInvoiceFinalized].Number)
		require.Equal(t, &openNumber, events[billing.HostEventInvoiceMarkedUncollectible].Number)
		require.Equal(t, &openNumber, events[billing.HostEventInvoicePaid].Number)

		// Voided open usage invoice preserves its number.
		a2, customer2, invoiceID2 := openUsageInvoice(t)
		opened2 := oneUsageInvoice(t, a2, customer2)
		require.Equal(t, billing.InvoiceOpen, opened2.Status)
		require.NotNil(t, opened2.Number)
		openNumber2 := *opened2.Number

		voided, err := invoke[*billing.Invoice](t.Context(), a2.alpha, "WaiveInvoiceBalance", invoiceID2)
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceVoid, voided.Status)
		require.NotNil(t, voided.Number)
		require.Equal(t, openNumber2, *voided.Number)

		events2 := invoiceHostEvents(t, a2.alpha, invoiceID2)
		require.Equal(t, &openNumber2, events2[billing.HostEventInvoiceFinalized].Number)
		require.Equal(t, &openNumber2, events2[billing.HostEventInvoiceVoided].Number)
	})

	t.Run("renewal-and-observed-invoices-numbered-on-open", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
			Key: "numbered-renewal", DisplayName: "Numbered renewal",
		})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: product.ID, Key: "daily", Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{
				UnitAmount: decUSD(10_000_000), BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24),
			},
		})
		require.NoError(t, err)
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: price.ID}},
			ExpectedTotal: ptr(decUSD(10_000_000)),
			Reusable:      ptr(true),
			Payment:       &billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})},
		}, map[string]string{"Idempotency-Key": "renewal-num-initial"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		var session billing.CheckoutSession
		require.NoError(t, json.Unmarshal(raw, &session))
		initial, err := a.alpha.Invoices().Get(t.Context(), *session.InvoiceID)
		require.NoError(t, err)
		subID := *initial.Lines[0].SubscriptionID

		// OpenRenewal assigns a sequential number on open, and calling OpenRenewal
		// again for the same period returns the existing invoice without consuming
		// another number.
		mid := a.alpha.MerchantID().UUID()
		aliceUUID := uuid.MustParse(a.alice.ID)
		periodStart := a.clock.Now().UTC().Add(24 * time.Hour).Truncate(time.Second)
		periodEnd := periodStart.Add(24 * time.Hour)
		var renewal1, renewal2 gen.BillingInvoice
		var nextAfterReplay int64
		require.NoError(t, booksRawTx(t, a.world, func(ctx context.Context, _ pgx.Tx, q *gen.Queries) error {
			lines, err := q.ListInvoiceLines(ctx, gen.ListInvoiceLinesParams{MerchantID: mid, InvoiceIds: []uuid.UUID{initial.ID.UUID()}})
			if err != nil {
				return err
			}
			require.Len(t, lines, 1)
			r := invoices.Renewal{
				SubscriptionID:       subID.UUID(),
				CustomerID:           aliceUUID,
				PriceID:              *lines[0].PriceID,
				ProductID:            *lines[0].ProductID,
				Description:          product.DisplayName,
				Amount:               10_000_000,
				Currency:             "USD",
				PeriodStart:          periodStart,
				PeriodEnd:            periodEnd,
				BillingIntervalHours: ptr(24),
				AccessDurationHours:  ptr(24),
			}
			renewal1, err = invoices.OpenRenewal(ctx, q, mid, r, a.clock.Now().UTC())
			if err != nil {
				return err
			}
			renewal2, err = invoices.OpenRenewal(ctx, q, mid, r, a.clock.Now().UTC())
			if err != nil {
				return err
			}
			// On the same Postgres connection/transaction, the next sequence
			// value proves replaying OpenRenewal did not call nextval.
			nextAfterReplay, err = q.NextInvoiceNumber(ctx)
			return err
		}))
		require.Equal(t, string(billing.InvoiceOpen), renewal1.Status)
		require.NotNil(t, renewal1.Number)
		require.GreaterOrEqual(t, *renewal1.Number, int64(1001))
		require.Equal(t, renewal1.ID, renewal2.ID)
		require.Equal(t, renewal1.Number, renewal2.Number)
		require.Equal(t, *renewal1.Number+1, nextAfterReplay, "replaying OpenRenewal did not consume a sequence value")

		// Observed invoice: open first (numbered immediately), then settled (preserves exact number).
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.NotEmpty(t, psps.Items)
		pspID := psps.Items[0].ID.UUID()
		bill := observed.Bill{
			PSPID:             pspID,
			CustomerID:        aliceUUID,
			Owner:             observed.OwnerProvider,
			Kind:              "purchase",
			SourceKind:        "stripe_invoice",
			SourceKey:         "in_obs_num_1",
			Currency:          "USD",
			Total:             5_000_000,
			ProviderReference: "in_obs_num_1",
			Lines: []observed.Line{{
				Description: "Observed adjustment",
				UnitAmount:  5_000_000,
				Amount:      5_000_000,
				Source:      "provider_adjustment",
			}},
		}
		openedObs := recordBill(t, a.world, bill, a.clock.Now().UTC())
		require.Equal(t, string(billing.InvoiceOpen), openedObs.Invoice.Status)
		require.NotNil(t, openedObs.Invoice.Number)
		require.GreaterOrEqual(t, *openedObs.Invoice.Number, int64(1001))
		require.NotEqual(t, *renewal1.Number, *openedObs.Invoice.Number)

		bill.Settled = true
		bill.SettlementSource = "out_of_band"
		settledObs := recordBill(t, a.world, bill, a.clock.Now().UTC())
		require.True(t, settledObs.Completed)
		require.Equal(t, string(billing.InvoicePaid), settledObs.Invoice.Status)
		require.Equal(t, openedObs.Invoice.Number, settledObs.Invoice.Number, "settling observed invoice preserves its open number")

		obsEvents := invoiceHostEvents(t, a.alpha, billing.InvoiceID(openedObs.Invoice.ID))
		require.Equal(t, openedObs.Invoice.Number, obsEvents[billing.HostEventInvoiceCreated].Number)
		require.Equal(t, openedObs.Invoice.Number, obsEvents[billing.HostEventInvoiceFinalized].Number)
		require.Equal(t, openedObs.Invoice.Number, obsEvents[billing.HostEventInvoicePaid].Number)
	})

	t.Run("migration-0010-backfill-and-constraints", func(t *testing.T) {
		a, _ := newPaymentWorld(t)
		schema := "mig0010_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
		schemaIdent := pgx.Identifier{schema}.Sanitize()
		t.Cleanup(func() {
			_, _ = a.pool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+schemaIdent+" CASCADE")
		})
		_, err := a.pool.Exec(t.Context(), "CREATE SCHEMA "+schemaIdent)
		require.NoError(t, err)

		entries, err := fs.ReadDir(postgresmigrations.FS, ".")
		require.NoError(t, err)
		var pre0010 []string
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".up.sql") && e.Name() < "0010_" {
				pre0010 = append(pre0010, e.Name())
			}
		}
		slices.Sort(pre0010)
		require.NotEmpty(t, pre0010)
		for _, name := range pre0010 {
			raw, err := fs.ReadFile(postgresmigrations.FS, name)
			require.NoError(t, err)
			rewritten, err := sqlschema.Rewrite(string(raw), schema)
			require.NoError(t, err)
			_, err = a.pool.Exec(t.Context(), rewritten)
			require.NoError(t, err, "apply %s", name)
		}

		// Seed merchant, customer, and pre-0010 invoices across all 5 statuses.
		// Leave invoice_number_seq at 1000 while a paid invoice already has 1050
		// to verify the backfill advances past max(number) without collision.
		merchantsTbl := pgx.Identifier{schema, "merchants"}.Sanitize()
		customersTbl := pgx.Identifier{schema, "customers"}.Sanitize()
		invoicesTbl := pgx.Identifier{schema, "invoices"}.Sanitize()
		seqIdent := pgx.Identifier{schema, "invoice_number_seq"}.Sanitize()

		merchantID := uuid.New()
		customerID := uuid.New()
		_, err = a.pool.Exec(t.Context(), "INSERT INTO "+merchantsTbl+" (id, slug, status) VALUES ($1, 'm1', 'active')", merchantID)
		require.NoError(t, err)
		_, err = a.pool.Exec(t.Context(), "INSERT INTO "+customersTbl+" (merchant_id, id) VALUES ($1, $2)", merchantID, customerID)
		require.NoError(t, err)

		base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		paidID := uuid.New()
		open1ID := uuid.New()
		open2ID := uuid.New()
		uncollID := uuid.New()
		voidID := uuid.New()
		draftID := uuid.New()

		// Paid invoice with number 1050.
		_, err = a.pool.Exec(t.Context(), "INSERT INTO "+invoicesTbl+
			" (merchant_id, id, customer_id, origin, status, payment_status, currency, total, number, completed_at, collection_method, created_at, updated_at)"+
			" VALUES ($1, $2, $3, 'merchant', 'paid', 'succeeded', 'USD', 0, 1050, $4, 'send_invoice', $4, $4)",
			merchantID, paidID, customerID, base)
		require.NoError(t, err)
		// Open invoices (created_at t+1h and t+2h), unnumbered.
		_, err = a.pool.Exec(t.Context(), "INSERT INTO "+invoicesTbl+
			" (merchant_id, id, customer_id, origin, status, payment_status, currency, total, collection_method, created_at, updated_at)"+
			" VALUES ($1, $2, $3, 'merchant', 'open', 'requires_payment_method', 'USD', 1000, 'send_invoice', $4, $4),"+
			"        ($1, $5, $3, 'merchant', 'open', 'requires_payment_method', 'USD', 2000, 'send_invoice', $6, $6)",
			merchantID, open1ID, customerID, base.Add(time.Hour), open2ID, base.Add(2*time.Hour))
		require.NoError(t, err)
		// Uncollectible usage invoice (created_at t+3h), unnumbered.
		_, err = a.pool.Exec(t.Context(), "INSERT INTO "+invoicesTbl+
			" (merchant_id, id, customer_id, origin, status, payment_status, currency, total, amount_paid, period_starts_at, period_ends_at, due_at, uncollectible_at, collection_method, tax, billing_contacts, dunning_declines, dunning_transient_declines, created_at, updated_at)"+
			" VALUES ($1, $2, $3, 'usage', 'uncollectible', 'requires_payment_method', 'USD', 3000, 0, $4, $5, $5, $6, 'send_invoice', '{}'::jsonb, '[]'::jsonb, 0, 0, $6, $6)",
			merchantID, uncollID, customerID, base, base.Add(24*time.Hour), base.Add(3*time.Hour))
		require.NoError(t, err)
		// Historical void invoice, unnumbered.
		_, err = a.pool.Exec(t.Context(), "INSERT INTO "+invoicesTbl+
			" (merchant_id, id, customer_id, origin, status, payment_status, currency, total, voided_at, collection_method, created_at, updated_at)"+
			" VALUES ($1, $2, $3, 'merchant', 'void', 'requires_payment_method', 'USD', 4000, $4, 'send_invoice', $4, $4)",
			merchantID, voidID, customerID, base.Add(4*time.Hour))
		require.NoError(t, err)
		// Draft usage invoice, unnumbered.
		_, err = a.pool.Exec(t.Context(), "INSERT INTO "+invoicesTbl+
			" (merchant_id, id, customer_id, origin, status, payment_status, currency, total, amount_paid, period_starts_at, period_ends_at, due_at, collection_method, tax, billing_contacts, dunning_declines, dunning_transient_declines, created_at, updated_at)"+
			" VALUES ($1, $2, $3, 'usage', 'draft', 'requires_payment_method', 'USD', 5000, 0, $4, $5, $5, 'send_invoice', '{}'::jsonb, '[]'::jsonb, 0, 0, $6, $6)",
			merchantID, draftID, customerID, base.Add(24*time.Hour), base.Add(48*time.Hour), base.Add(5*time.Hour))
		require.NoError(t, err)

		// Apply migration 0010 and check the next sequence value on the same
		// connection so CACHE 64 never switches to another session's block.
		mig0010, err := fs.ReadFile(postgresmigrations.FS, "0010_invoice_number_on_open.up.sql")
		require.NoError(t, err)
		rewritten0010, err := sqlschema.Rewrite(string(mig0010), schema)
		require.NoError(t, err)
		conn, err := a.pool.Acquire(t.Context())
		require.NoError(t, err)
		defer conn.Release()
		_, err = conn.Exec(t.Context(), rewritten0010)
		require.NoError(t, err)

		numOf := func(id uuid.UUID) *int64 {
			t.Helper()
			var n *int64
			require.NoError(t, conn.QueryRow(t.Context(), "SELECT number FROM "+invoicesTbl+" WHERE merchant_id=$1 AND id=$2", merchantID, id).Scan(&n))
			return n
		}
		require.Equal(t, ptr(int64(1050)), numOf(paidID))
		require.Equal(t, ptr(int64(1051)), numOf(open1ID))
		require.Equal(t, ptr(int64(1052)), numOf(open2ID))
		require.Equal(t, ptr(int64(1053)), numOf(uncollID))
		require.Nil(t, numOf(voidID), "historical void invoice remains unnumbered")
		require.Nil(t, numOf(draftID), "draft usage invoice remains unnumbered")

		var nextNum int64
		require.NoError(t, conn.QueryRow(t.Context(), "SELECT nextval($1::regclass)", seqIdent).Scan(&nextNum))
		require.Equal(t, int64(1054), nextNum, "sequence advances past all backfilled numbers")

		// Verify DB CHECK constraints enforce numbering invariants.
		for _, tc := range []struct {
			name string
			sql  string
			args []any
		}{
			{"open-null-number", "UPDATE " + invoicesTbl + " SET number = NULL WHERE merchant_id = $1 AND id = $2", []any{merchantID, open1ID}},
			{"uncollectible-null-number", "UPDATE " + invoicesTbl + " SET number = NULL WHERE merchant_id = $1 AND id = $2", []any{merchantID, uncollID}},
			{"paid-null-number", "UPDATE " + invoicesTbl + " SET number = NULL WHERE merchant_id = $1 AND id = $2", []any{merchantID, paidID}},
			{"draft-numbered", "UPDATE " + invoicesTbl + " SET number = 9999 WHERE merchant_id = $1 AND id = $2", []any{merchantID, draftID}},
		} {
			_, err := a.pool.Exec(t.Context(), tc.sql, tc.args...)
			var pgErr *pgconn.PgError
			require.ErrorAs(t, err, &pgErr, tc.name)
			require.Equal(t, "23514", pgErr.Code, tc.name)
		}
		// Void accepts a preserved number.
		_, err = a.pool.Exec(t.Context(), "UPDATE "+invoicesTbl+" SET number = 2000 WHERE merchant_id = $1 AND id = $2", merchantID, voidID)
		require.NoError(t, err)
	})
}
