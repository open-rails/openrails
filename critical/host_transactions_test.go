//go:build integration

package critical_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/stretchr/testify/require"
)

// meterForCapture prices compute dynamically in walletUnit: a request states
// its amount.
func meterForCapture(t *testing.T, w *world) { meterForCaptureIn(t, w, walletUnit) }

// meterForCaptureIn is meterForCapture in currency.
func meterForCaptureIn(t *testing.T, w *world, currency catalog.Currency) {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), w.alpha, "CreateProduct", billing.CreateProductParams{Key: "compute", DisplayName: "Compute"})
	require.NoError(t, err)
	_, err = setMeterAndPrice(t.Context(), w.alpha, "compute", billing.SetMeterParams{EventType: "compute", ValueProperty: "units", Aggregation: catalog.AggregationSum},
		billing.CreatePriceParams{Kind: catalog.PriceMetered, ProductID: product.ID, Metered: &catalog.MeteredPrice{MeteredTerms: catalog.MeteredTerms{Pricing: catalog.RatePrice{Model: catalog.ModelDynamic}}}, Currency: currency})
	require.NoError(t, err)
}

// computeSpend is one compute request costing amount (meterForCapture).
func computeSpend(customer billing.CustomerID, id string, amount int64) billing.AdmitParams {
	return billing.AdmitParams{RequestID: id, CustomerID: customer, Invoker: customer.String(), Currency: walletUnit,
		Usage: &billing.UsageEstimate{EventType: "compute", Properties: billing.UsageProperties{"units": 1}, Amount: ptr(decCredits(amount))}}
}

// dollarSpend is computeSpend in USD (meterForCaptureIn USD).
func dollarSpend(customer billing.CustomerID, id string, amount int64) billing.AdmitParams {
	p := computeSpend(customer, id, amount)
	p.Currency = "USD"
	p.Usage.Amount = ptr(decUSD(amount))
	return p
}

// spend settles one compute request of amount through a stream of its own,
// on OpenRails' clock.
func spend(t *testing.T, client *openrails.Client, customer billing.CustomerID, id string, amount int64) *billing.SyncUsageResult {
	t.Helper()
	return spendOn(t, client, newStream(), customer, id, amount)
}

// spendOn is spend through stream, which a host mints on its own clock.
func spendOn(t *testing.T, client *openrails.Client, stream billing.GateSessionID, customer billing.CustomerID, id string, amount int64) *billing.SyncUsageResult {
	t.Helper()
	return settleUsage(t, client, stream, billing.UsageEvent{CustomerID: customer, Invoker: customer.String(),
		Currency: walletUnit, EventType: "compute", Properties: billing.UsageProperties{"units": 1}, Amount: ptr(decCredits(amount)), Source: "critical", ID: id})
}

func TestHostTransactions(t *testing.T) {
	hostTransaction := func(t *testing.T, commit bool) {
		w := newWorld(t)
		customer := billing.CustomerID(uuid.New())
		_, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: decCredits(1000), Source: "critical", SourceID: "host-funding"}})
		require.NoError(t, err)
		hostSchema := "host_" + w.schema
		_, err = w.pool.Exec(t.Context(), "CREATE SCHEMA "+pgx.Identifier{hostSchema}.Sanitize()+"; CREATE TABLE "+pgx.Identifier{hostSchema, "work"}.Sanitize()+" (id text PRIMARY KEY)")
		require.NoError(t, err)
		t.Cleanup(func() {
			_, err := w.pool.Exec(context.Background(), "DROP SCHEMA "+pgx.Identifier{hostSchema}.Sanitize()+" CASCADE")
			require.NoError(t, err)
		})
		before, err := invoke[*billing.EventPage](t.Context(), w.alpha, "ListEvents", billing.EventListParams{Limit: 100})
		require.NoError(t, err)
		tx, err := w.pool.Begin(t.Context())
		require.NoError(t, err)
		defer tx.Rollback(context.Background()) //nolint:errcheck
		_, err = tx.Exec(t.Context(), "SET LOCAL search_path TO "+pgx.Identifier{hostSchema}.Sanitize())
		require.NoError(t, err)
		_, err = tx.Exec(t.Context(), "INSERT INTO work(id) VALUES('before-library-call')")
		require.NoError(t, err)
		started, err := withTx(t, w.alpha, tx).UsageSessions().Start(t.Context(), billing.StartUsageSessionParams{Reference: "host-work", CustomerID: customer, Currency: walletUnit, RatePerHour: decCredits(3600)})
		require.NoError(t, err)
		require.Equal(t, "host-work", started.Reference)
		// This is the host's own table. Library calls must restore the caller's
		// transaction search path and must never commit it implicitly.
		_, err = tx.Exec(t.Context(), "INSERT INTO work(id) VALUES('after-library-call')")
		require.NoError(t, err)
		if commit {
			require.NoError(t, tx.Commit(t.Context()))
		} else {
			require.NoError(t, tx.Rollback(t.Context()))
		}
		var hostRows int
		require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{hostSchema, "work"}.Sanitize()).Scan(&hostRows))
		if commit {
			require.Equal(t, 2, hostRows)
			// The charge committed with the host's work.
			charge, err := w.alpha.UsageSessions().Get(t.Context(), "host-work")
			require.NoError(t, err)
			require.Nil(t, charge.StoppedAt)
		} else {
			require.Zero(t, hostRows)
			_, err := w.alpha.UsageSessions().Get(t.Context(), "host-work")
			require.ErrorIs(t, err, billing.ErrNotFound)
			events, err := invoke[*billing.EventPage](t.Context(), w.alpha, "ListEvents", billing.EventListParams{Cursor: before.NextCursor, Limit: 100})
			require.NoError(t, err)
			require.Empty(t, events.Data)
		}
	}
	t.Run("OR-J23-S04/host-transaction-owns-financial-commit", func(t *testing.T) { hostTransaction(t, true) })
	t.Run("OR-J23-S05/host-transaction-owns-financial-commit", func(t *testing.T) { hostTransaction(t, false) })
}
