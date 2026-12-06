//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/stretchr/testify/require"
)

type capturedLogs struct {
	mu sync.Mutex
	bytes.Buffer
}

func (b *capturedLogs) Write(data []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.Write(data)
}
func (b *capturedLogs) text() string { b.mu.Lock(); defer b.mu.Unlock(); return b.Buffer.String() }

func TestFinancialFailures(t *testing.T) {
	t.Run("OR-J09-S04/database-abort-rolls-back-money-access-and-event-together", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		fleet := hostFleet(t, a.world)
		input := saleInput(t, a, p)
		// Real PostgreSQL aborts the settlement transaction at its retained-event
		// write. This is schema-local storage fault injection, not seeded money
		// or a replacement internal transaction/store implementation.
		fn, table := pgx.Identifier{a.schema, "critical_refuse_settlement"}.Sanitize(), pgx.Identifier{a.schema, "eventlog_events"}.Sanitize()
		_, err := a.pool.Exec(t.Context(), "CREATE FUNCTION "+fn+"() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'critical storage refusal'; END $$; CREATE TRIGGER critical_refuse_settlement BEFORE INSERT ON "+table+" FOR EACH ROW WHEN (NEW.event_type='payment.settled') EXECUTE FUNCTION "+fn+"()")
		require.NoError(t, err)
		remove := func(ctx context.Context) error {
			_, err := a.pool.Exec(ctx, "DROP TRIGGER IF EXISTS critical_refuse_settlement ON "+table+"; DROP FUNCTION IF EXISTS "+fn+"()")
			return err
		}
		t.Cleanup(func() { require.NoError(t, remove(context.Background())) })
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "storage-abort-sale"})
		if status < 400 {
			response := readCheckout(t, raw)
			require.Equal(t, billing.CheckoutSessionOpen, response.Status, "a processing receipt cannot report rolled-back settlement as complete")
			require.NotEqual(t, billing.PaymentIntentSucceeded, response.Payment.Status)
			require.Nil(t, response.InvoiceID)
		}
		customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
		sessions, err := invoke[*billing.ListPage[billing.CheckoutSession]](t.Context(), a.alpha, "ListCheckoutSessions", billing.CheckoutSessionListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Len(t, sessions.Items, 1)
		session := sessions.Items[0]
		require.Equal(t, billing.CheckoutSessionOpen, session.Status)
		require.Nil(t, session.InvoiceID)
		invoices, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Empty(t, invoices.Items, "the failed settlement cannot leave a partially issued invoice")
		payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: customer})
		require.NoError(t, err)
		for _, payment := range payments.Items {
			require.NotEqual(t, billing.PaymentSucceeded, payment.Status)
		}
		facts, err := invoke[*billing.EventPage](t.Context(), a.alpha, "ListEvents", billing.EventListParams{Types: []string{"payment.settled", "invoice.paid", "checkout.session.completed"}, Limit: 100})
		require.NoError(t, err)
		require.Empty(t, facts.Data)
		access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{"sale:owned"}})
		require.NoError(t, err)
		require.False(t, access.Entitlements["sale:owned"])
		require.Len(t, p.effects(t), 1, "the storage abort occurs after the actual external debit")
		require.NoError(t, remove(t.Context()))
		paid := recoverSale(t, a, p, fleet, session.ID)
		require.Equal(t, &session.ID, paid.CheckoutSessionID)
	})
	t.Run("OR-J12-S05/capture-values-and-private-provider-secrets-never-escape", func(t *testing.T) {
		// Every record at debug, and every statement through the SQL tracer
		// sql_trace installs, on the host's pool.
		logs := &capturedLogs{}
		a, p := newPaymentWorld(t, func(w *world) {
			logger := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			w.deps.Logger = logger
			pc := w.pool.Config().Copy()
			pc.ConnConfig.Tracer = db.NewSQLTracer(logger)
			traced, err := pgxpool.NewWithConfig(t.Context(), pc)
			require.NoError(t, err)
			t.Cleanup(traced.Close)
			w.deps.Postgres = traced
		})
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		const pan, cvc = "4111111111111111", "867"
		status, refused := a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, map[string]any{"psp_id": psps.Items[0].ID, "pan": pan, "cvc": cvc})
		require.Equal(t, http.StatusBadRequest, status, string(refused))
		input := saleInput(t, a, p)
		status, purchase := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "redacted-purchase"})
		require.Equal(t, http.StatusCreated, status, string(purchase))
		var outputs bytes.Buffer
		outputs.Write(refused)
		outputs.Write(purchase)
		for _, path := range []string{"/v1/config", "/v1/me/config", "/v1/me/payment-methods", "/v1/me/checkout-sessions", "/v1/me/invoices", "/v1/me/mandates"} {
			status, raw := a.request(t, http.MethodGet, path, a.aliceToken, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
			outputs.Write(raw)
		}
		for _, value := range []any{psps, func() any {
			p, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{})
			require.NoError(t, err)
			return p
		}(), func() any {
			e, err := invoke[*billing.EventPage](t.Context(), a.alpha, "ListEvents", billing.EventListParams{Limit: 100})
			require.NoError(t, err)
			return e
		}()} {
			data, err := json.Marshal(value)
			require.NoError(t, err)
			outputs.Write(data)
		}
		logged := logs.text()
		require.Contains(t, logged, `"sql":`, "the SQL tracer logged the statements")
		require.NotContains(t, logged, `"args":`, "the SQL tracer logs no statement arguments")
		for _, secret := range []string{pan, "sk_test_critical", "whsec_critical_fixture"} {
			require.NotContains(t, outputs.String(), secret)
			require.NotContains(t, logged, secret)
		}
		require.NotContains(t, outputs.String(), `"cvc":"`+cvc+`"`)
		for _, spelled := range []string{`"cvc":"` + cvc + `"`, `"cvc":` + cvc, "cvc=" + cvc} {
			require.NotContains(t, logged, spelled)
		}
		require.Len(t, p.effects(t), 1)
		require.EqualValues(t, 3000, p.effects(t)[0].Amount)
	})
}
