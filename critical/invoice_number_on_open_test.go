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
	"github.com/open-rails/openrails/catalog"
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
	t.Run("OR-J08-S115/a-merchant-invoice-is-numbered-when-it-opens-and-keeps-its-number-paid-or-void", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		_, price := publicSale(t, a, "numbered-merchant", amount("9.99 USD"), nil)
		aliceID := billing.CustomerID(uuid.MustParse(a.alice.ID))

		// Open invoices are numbered as they open, one after another.
		first := billFor(t, a, "num-seq-1", price.ID)
		require.Equal(t, billing.InvoiceOpen, first.Status)
		require.NotNil(t, first.Number)

		second := billFor(t, a, "num-seq-2", price.ID)
		require.Equal(t, billing.InvoiceOpen, second.Status)
		require.NotNil(t, second.Number)
		same(t, *first.Number+1, *second.Number)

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

		// Paying and voiding took no number: the third invoice is the next.
		third := billFor(t, a, "num-seq-3", price.ID)
		require.NotNil(t, third.Number)
		same(t, *second.Number+1, *third.Number)

		// Concurrent open invoices take the next numbers, each once.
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
		var numbers, want []int64
		for i := range workers {
			require.NoError(t, errs[i])
			require.Equal(t, billing.InvoiceOpen, concurrent[i].Status)
			require.NotNil(t, concurrent[i].Number)
			numbers = append(numbers, *concurrent[i].Number)
			want = append(want, *third.Number+1+int64(i))
		}
		slices.Sort(numbers)
		same(t, want, numbers)
	})

	t.Run("OR-J08-S116/a-checkout-invoice-is-numbered-once-and-keeps-its-number-when-paid", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		_, price := publicSale(t, a, "numbered-checkout", amount("9.99 USD"), nil)
		before := billFor(t, a, "before-checkout", price.ID)
		require.NotNil(t, before.Number)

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
		same(t, *before.Number+1, *inv.Number)

		events := invoiceHostEvents(t, a.alpha, inv.ID)
		require.Equal(t, inv.Number, events[billing.HostEventInvoiceCreated].Number)
		require.Equal(t, inv.Number, events[billing.HostEventInvoiceFinalized].Number)
		require.Equal(t, inv.Number, events[billing.HostEventInvoicePaid].Number)

		after := billFor(t, a, "after-checkout", price.ID)
		require.NotNil(t, after.Number)
		same(t, *inv.Number+1, *after.Number, "settling took no second number")
	})

	t.Run("OR-J08-S117/a-usage-invoice-is-numbered-when-issued-and-keeps-its-number-uncollectible-void-or-paid", func(t *testing.T) {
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

	t.Run("OR-J08-S118/renewal-and-provider-bill-invoices-are-numbered-when-they-open", func(t *testing.T) {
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

		// OpenRenewal numbers the invoice it opens; opening the same period
		// again returns that invoice and takes no number.
		mid := a.alpha.MerchantID().UUID()
		aliceUUID := uuid.MustParse(a.alice.ID)
		periodStart := a.clock.Now().UTC().Add(24 * time.Hour).Truncate(time.Second)
		periodEnd := periodStart.Add(24 * time.Hour)
		var renewal1, renewal2 gen.BillingInvoice
		var last int64
		require.NoError(t, booksRawTx(t, a.world, func(ctx context.Context, tx pgx.Tx, q *gen.Queries) error {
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
			return tx.QueryRow(ctx, "SELECT last_number FROM "+booksTable(a.world, "invoice_counters")+" WHERE merchant_id = $1", mid).Scan(&last)
		}))
		require.Equal(t, string(billing.InvoiceOpen), renewal1.Status)
		require.NotNil(t, renewal1.Number)
		require.Greater(t, *renewal1.Number, *initial.Number)
		require.Equal(t, renewal1.ID, renewal2.ID)
		require.Equal(t, renewal1.Number, renewal2.Number)
		same(t, *renewal1.Number, last, "opening the period again took no number")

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
		same(t, *renewal1.Number+1, *openedObs.Invoice.Number)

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

	t.Run("OR-J04-S139/the-invoice-number-migration-numbers-each-merchants-finalized-invoices-past-its-highest", func(t *testing.T) {
		w := newWorld(t)
		ctx := t.Context()
		schema := "mig0010_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
		t.Cleanup(func() {
			_, _ = w.pool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
		})
		_, err := w.pool.Exec(ctx, "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize())
		require.NoError(t, err)

		entries, err := fs.ReadDir(postgresmigrations.FS, ".")
		require.NoError(t, err)
		var earlier []string
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".up.sql") && e.Name() < "0010_" {
				earlier = append(earlier, e.Name())
			}
		}
		slices.Sort(earlier)
		require.NotEmpty(t, earlier)
		for _, name := range earlier {
			raw, err := fs.ReadFile(postgresmigrations.FS, name)
			require.NoError(t, err)
			rewritten, err := sqlschema.Rewrite(string(raw), schema)
			require.NoError(t, err)
			_, err = w.pool.Exec(ctx, rewritten)
			require.NoError(t, err, "apply %s", name)
		}

		table := func(name string) string { return pgx.Identifier{schema, name}.Sanitize() }
		exec := func(sql string, args ...any) {
			t.Helper()
			_, err := w.pool.Exec(ctx, sql, args...)
			require.NoError(t, err)
		}
		merchant := func(slug string) (uuid.UUID, uuid.UUID) {
			t.Helper()
			id, customer := uuid.New(), uuid.New()
			exec("INSERT INTO "+table("merchants")+" (id, slug, status) VALUES ($1, $2, 'active')", id, slug)
			exec("INSERT INTO "+table("customers")+" (merchant_id, id) VALUES ($1, $2)", id, customer)
			return id, customer
		}
		const columns = " (merchant_id, id, customer_id, origin, status, payment_status, currency, total, number, completed_at, voided_at, collection_method, created_at, updated_at)" +
			" VALUES ($1, $2, $3, 'merchant', $4, $5, 'USD', $6, $7, $8, $9, 'send_invoice', $10, $10)"
		invoice := func(m, customer uuid.UUID, status string, number *int64, at time.Time) uuid.UUID {
			t.Helper()
			id := uuid.New()
			total, payment, completed, voided := int64(1000), "requires_payment_method", (*time.Time)(nil), (*time.Time)(nil)
			switch status {
			case "paid":
				total, payment, completed = 0, "succeeded", &at
			case "void":
				voided = &at
			}
			exec("INSERT INTO "+table("invoices")+columns, m, id, customer, status, payment, total, number, completed, voided, at)
			return id
		}
		usage := func(m, customer uuid.UUID, status string, period, at time.Time) uuid.UUID {
			t.Helper()
			id := uuid.New()
			var uncollectible *time.Time
			if status == "uncollectible" {
				uncollectible = &at
			}
			exec("INSERT INTO "+table("invoices")+
				" (merchant_id, id, customer_id, origin, status, payment_status, currency, total, amount_paid, period_starts_at, period_ends_at, due_at, uncollectible_at, collection_method, tax, billing_contacts, dunning_declines, dunning_transient_declines, created_at, updated_at)"+
				" VALUES ($1, $2, $3, 'usage', $4, 'requires_payment_method', 'USD', 3000, 0, $5, $6, $6, $7, 'send_invoice', '{}'::jsonb, '[]'::jsonb, 0, 0, $8, $8)",
				m, id, customer, status, period, period.Add(24*time.Hour), uncollectible, at)
			return id
		}

		// One merchant numbered from the schema-wide sequence (a paid 1050 and
		// a void 1060) and holding unnumbered open and uncollectible bills; one
		// with only unnumbered bills, two opened at the same instant; one with
		// only a draft.
		base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		m1, c1 := merchant("m1")
		open1 := invoice(m1, c1, "open", nil, base.Add(time.Hour))
		paid := invoice(m1, c1, "paid", ptr(int64(1050)), base.Add(2*time.Hour))
		open2 := invoice(m1, c1, "open", nil, base.Add(3*time.Hour))
		voidNumbered := invoice(m1, c1, "void", ptr(int64(1060)), base.Add(4*time.Hour))
		uncollectible := usage(m1, c1, "uncollectible", base, base.Add(5*time.Hour))
		voidBare := invoice(m1, c1, "void", nil, base.Add(6*time.Hour))
		draft := usage(m1, c1, "draft", base.Add(24*time.Hour), base.Add(7*time.Hour))
		m2, c2 := merchant("m2")
		late := invoice(m2, c2, "open", nil, base.Add(2*time.Hour))
		tied := []uuid.UUID{invoice(m2, c2, "open", nil, base.Add(time.Hour)), invoice(m2, c2, "open", nil, base.Add(time.Hour))}
		slices.SortFunc(tied, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
		m3, c3 := merchant("m3")
		usage(m3, c3, "draft", base, base)

		raw, err := fs.ReadFile(postgresmigrations.FS, "0010_invoice_number_on_open_contract.up.sql")
		require.NoError(t, err)
		rewritten, err := sqlschema.Rewrite(string(raw), schema)
		require.NoError(t, err)
		tx, err := w.pool.Begin(ctx)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(context.Background()) }()
		_, err = tx.Exec(ctx, rewritten)
		require.NoError(t, err)
		require.NoError(t, tx.Commit(ctx))

		number := func(m, id uuid.UUID) *int64 {
			t.Helper()
			var n *int64
			require.NoError(t, w.pool.QueryRow(ctx, "SELECT number FROM "+table("invoices")+" WHERE merchant_id = $1 AND id = $2", m, id).Scan(&n))
			return n
		}
		counters := map[uuid.UUID]int64{}
		rows, err := w.pool.Query(ctx, "SELECT merchant_id, last_number FROM "+table("invoice_counters"))
		require.NoError(t, err)
		for rows.Next() {
			var m uuid.UUID
			var last int64
			require.NoError(t, rows.Scan(&m, &last))
			counters[m] = last
		}
		require.NoError(t, rows.Err())

		same(t, ptr(int64(1050)), number(m1, paid), "a number is kept")
		same(t, ptr(int64(1060)), number(m1, voidNumbered), "a void invoice's number is kept")
		same(t, ptr(int64(1061)), number(m1, open1), "numbered past the merchant's highest, in creation order")
		same(t, ptr(int64(1062)), number(m1, open2))
		same(t, ptr(int64(1063)), number(m1, uncollectible))
		require.Nil(t, number(m1, voidBare), "an unnumbered void invoice stays unnumbered")
		require.Nil(t, number(m1, draft))
		same(t, ptr(int64(1)), number(m2, tied[0]), "an instant's tie is broken by id")
		same(t, ptr(int64(2)), number(m2, tied[1]))
		same(t, ptr(int64(3)), number(m2, late))
		same(t, map[uuid.UUID]int64{m1: 1063, m2: 3}, counters, "each counter starts at its merchant's highest; a merchant with none has no counter")

		var sequence *string
		require.NoError(t, w.pool.QueryRow(ctx, "SELECT to_regclass($1)::text", schema+".invoice_number_seq").Scan(&sequence))
		require.Nil(t, sequence, "the schema-wide sequence is dropped")

		for name, change := range map[string]struct {
			id  uuid.UUID
			set string
		}{
			"an open invoice without a number":          {open1, "number = NULL"},
			"an uncollectible invoice without a number": {uncollectible, "number = NULL"},
			"a paid invoice without a number":           {paid, "number = NULL"},
			"a numbered draft":                          {draft, "number = 9999"},
		} {
			_, err := w.pool.Exec(ctx, "UPDATE "+table("invoices")+" SET "+change.set+" WHERE merchant_id = $1 AND id = $2", m1, change.id)
			var pgErr *pgconn.PgError
			require.ErrorAs(t, err, &pgErr, name)
			require.Equal(t, "23514", pgErr.Code, name)
		}
		exec("UPDATE "+table("invoices")+" SET number = 2000 WHERE merchant_id = $1 AND id = $2", m1, voidBare)
	})

	t.Run("OR-J08-S119/each-merchant-numbers-its-invoices-from-one-in-commit-order-with-no-gaps", invoiceNumbersPerMerchant)
}

// Each merchant numbers its own invoices from 1: interleaved merchants each
// count 1, 2, 3; a finalization that rolls back takes no number; concurrent
// finalizations take the next numbers, each once.
func invoiceNumbersPerMerchant(t *testing.T) {
	w := newWorld(t, func(w *world) { w.posture = "full" })
	ctx := t.Context()
	customer := billing.CustomerID(uuid.New())
	prices := map[*openrails.Client]billing.PriceID{w.alpha: hostProduct(t, w.alpha, "numbered").ID, w.beta: hostProduct(t, w.beta, "numbered").ID}
	bill := func(c *openrails.Client, customer billing.CustomerID, key string) int64 {
		t.Helper()
		invoice, err := c.Invoices().Create(ctx, billing.CreateInvoiceParams{CustomerID: customer, Lines: []billing.LineParams{{PriceID: prices[c]}}}, openrails.WithIdempotencyKey(key))
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceOpen, invoice.Status)
		require.NotNil(t, invoice.Number)
		return *invoice.Number
	}

	var alpha, beta []int64
	for i := range 3 {
		alpha = append(alpha, bill(w.alpha, customer, fmt.Sprintf("alpha-%d", i)))
		beta = append(beta, bill(w.beta, customer, fmt.Sprintf("beta-%d", i)))
	}
	same(t, []int64{1, 2, 3}, alpha)
	same(t, []int64{1, 2, 3}, beta)

	// An invoice in alpha's unit is numbered, then refused: the customer's
	// balance cannot pay it, and its transaction rolls back with its number.
	product, err := invoke[*billing.Product](ctx, w.alpha, "CreateProduct", billing.CreateProductParams{Key: "unit-item", DisplayName: "Unit item", Ownership: catalog.OwnershipConsumable})
	require.NoError(t, err)
	unit, err := invoke[*billing.Price](ctx, w.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "unit", Currency: walletUnit, Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decCredits(500)}})
	require.NoError(t, err)
	_, err = w.alpha.Invoices().Create(ctx, billing.CreateInvoiceParams{CustomerID: customer, Lines: []billing.LineParams{{PriceID: unit.ID}}}, openrails.WithIdempotencyKey("unpaid-units"))
	requireCode(t, err, billing.CodeInsufficientCredits)
	same(t, int64(4), bill(w.alpha, customer, "alpha-after-rollback"))

	// Customers of their own, so only the counter orders them.
	const workers = 8
	numbers := make([]int64, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			invoice, err := w.alpha.Invoices().Create(ctx, billing.CreateInvoiceParams{
				CustomerID: billing.CustomerID(uuid.New()), Lines: []billing.LineParams{{PriceID: prices[w.alpha]}}}, openrails.WithIdempotencyKey(fmt.Sprintf("alpha-concurrent-%d", i)))
			if err == nil && invoice.Number == nil {
				err = fmt.Errorf("invoice %s opened unnumbered", invoice.ID)
			}
			if err == nil {
				numbers[i] = *invoice.Number
			}
			errs[i] = err
		})
	}
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}
	slices.Sort(numbers)
	same(t, []int64{5, 6, 7, 8, 9, 10, 11, 12}, numbers)
	same(t, int64(4), bill(w.beta, customer, "beta-after-alpha"), "alpha's invoices take none of beta's numbers")
}
