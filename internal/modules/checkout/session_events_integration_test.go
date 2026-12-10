//go:build integration

package checkout

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventlog"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
)

func TestSessionEventsEmitEnrichedPayload(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "checkout_sevt_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	mid := uuid.New()
	cid := uuid.New()
	sid := uuid.New()
	invID := uuid.New()
	prod1 := uuid.New()
	prod2 := uuid.New()
	price1 := uuid.New()
	price2 := uuid.New()
	livePSPID := uuid.New()
	testPSPID := uuid.New()

	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	openedAt := now.Add(30 * time.Second)
	submittedAt := now.Add(60 * time.Second)
	total := int64(19_990_000)
	usd := "USD"
	ipCountry := "FR"
	billingCountry := "DE"
	source := "newsletter"
	campaign := "winter-2026"

	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`,
		mid, "sevt-"+mid.String()[:8])
	require.NoError(t, err)

	mctx := merchant.WithID(ctx, billing.MerchantID(mid))
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.customers (id, merchant_id, issuer, key) VALUES ($1, $2, 'https://auth.example', 'cus-sevt')`,
			cid, mid); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.psps (id, merchant_id, key, rail, environment, account_id)
			 VALUES ($1, $2, 'stripe-live', 'stripe', 'live', 'acct_live'),
			        ($3, $2, 'nmi-test', 'nmi', 'test', '579145')`,
			livePSPID, mid, testPSPID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.products (id, merchant_id, key, display_name, tier_rank, archived)
			 VALUES ($1, $2, 'prod-1', 'Prod 1', 1, false),
			        ($3, $2, 'prod-2', 'Prod 2', 2, false)`,
			prod1, mid, prod2); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.prices (id, merchant_id, product_id, key, public_id, kind, amount, currency, archived, revision, edits)
			 VALUES ($1, $2, $3, 'p1', 'price_1', 'fixed', 5000000, 'USD', false, 1, 0),
			        ($4, $2, $5, 'p2', 'price_2', 'fixed', 9990000, 'USD', false, 1, 0)`,
			price1, mid, prod1, price2, prod2); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.checkout_sessions (
				id, merchant_id, customer_id, origin, status, currency,
				subtotal, discount_amount, tax_amount, tax_inclusive_amount, tax_provider, tax_exempt, total,
				payment_status, expires_at
			) VALUES ($1, $2, $3, 'customer', 'open', 'USD', $4, 0, 0, 0, 'none', 'none', $4, 'requires_payment_method', now() + interval '1 hour')`,
			sid, mid, cid, total); err != nil {
			return err
		}
		// Three lines where prod1 repeats at position 2 to verify deduplication preserves first-seen order.
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.checkout_session_lines (merchant_id, checkout_session_id, position, price_id, product_id, description, unit_amount, amount, ownership)
			 VALUES ($1, $2, 0, $3, $4, 'Line 1', 5000000, 5000000, 'consumable'),
			        ($1, $2, 1, $5, $6, 'Line 2', 9990000, 9990000, 'consumable'),
			        ($1, $2, 2, $3, $4, 'Line 3', 5000000, 5000000, 'consumable')`,
			mid, sid, price1, prod1, price2, prod2); err != nil {
			return err
		}

		q := gen.New(tx)

		// 1. checkout.session.created: IP country, attribution, product_ids, livemode from merchant PSPs; no opened/submitted/invoice_id.
		createdRow := gen.BillingCheckoutSession{
			MerchantID:          mid,
			ID:                  sid,
			CustomerID:          &cid,
			Currency:            &usd,
			Total:               &total,
			IpCountry:           &ipCountry,
			AttributionSource:   &source,
			AttributionCampaign: &campaign,
		}
		if err := sessionEvent(ctx, q, createdRow, billing.HostEventCheckoutSessionCreated, nil, nil, now); err != nil {
			return err
		}

		// 2. checkout.session.completed: opened_at, submitted_at, billing_country overrides ip_country, invoice_id set, livemode from charge PSP (test -> false).
		completedRow := createdRow
		completedRow.OpenedAt = &openedAt
		completedRow.SubmittedAt = &submittedAt
		completedRow.BillingCountry = &billingCountry
		if err := sessionEvent(ctx, q, completedRow, billing.HostEventCheckoutSessionCompleted, &invID, &testPSPID, now.Add(2*time.Minute)); err != nil {
			return err
		}

		// 3. checkout.session.expired: opened_at set, no attribution, no country, live PSP on session -> livemode true.
		expiredRow := gen.BillingCheckoutSession{
			MerchantID: mid,
			ID:         sid,
			CustomerID: &cid,
			Currency:   &usd,
			Total:      &total,
			OpenedAt:   &openedAt,
			PspID:      &livePSPID,
		}
		return sessionEvent(ctx, q, expiredRow, billing.HostEventCheckoutSessionExpired, nil, nil, now.Add(24*time.Hour))
	}))

	events, err := database.Gen(mctx).ListEventLog(mctx, gen.ListEventLogParams{
		MerchantID:    mid,
		AfterPosition: 0,
		RowLimit:      10,
	})
	require.NoError(t, err)
	require.Len(t, events, 3)

	decode := func(ev gen.ListEventLogRow) billing.CheckoutSessionHostEvent {
		t.Helper()
		wireRaw, err := eventlog.WireData(currency.Registry{}, ev.Data)
		require.NoError(t, err)
		var out billing.CheckoutSessionHostEvent
		require.NoError(t, json.Unmarshal(wireRaw, &out))
		return out
	}

	// Verify checkout.session.created
	require.Equal(t, string(billing.HostEventCheckoutSessionCreated), events[0].EventType)
	created := decode(events[0])
	require.Equal(t, billing.CheckoutSessionID(sid), created.CheckoutSessionID)
	require.Equal(t, billing.CustomerID(cid), created.CustomerID)
	require.Nil(t, created.InvoiceID)
	require.Equal(t, catalog.Decimal("19.99"), created.Amount)
	require.Equal(t, catalog.Currency("USD"), created.Currency)
	require.Nil(t, created.OpenedAt)
	require.Nil(t, created.SubmittedAt)
	require.Equal(t, []billing.ProductID{billing.ProductID(prod1), billing.ProductID(prod2)}, created.ProductIDs)
	require.NotNil(t, created.Country)
	require.Equal(t, "FR", *created.Country)
	require.NotNil(t, created.Attribution)
	require.Equal(t, "newsletter", *created.Attribution.Source)
	require.Equal(t, "winter-2026", *created.Attribution.Campaign)
	require.True(t, created.Livemode)

	// Verify checkout.session.completed
	require.Equal(t, string(billing.HostEventCheckoutSessionCompleted), events[1].EventType)
	completed := decode(events[1])
	require.NotNil(t, completed.InvoiceID)
	require.Equal(t, billing.InvoiceID(invID), *completed.InvoiceID)
	require.NotNil(t, completed.OpenedAt)
	require.True(t, completed.OpenedAt.Equal(openedAt))
	require.NotNil(t, completed.SubmittedAt)
	require.True(t, completed.SubmittedAt.Equal(submittedAt))
	require.NotNil(t, completed.Country)
	require.Equal(t, "DE", *completed.Country, "billing country overrides IP country")
	require.False(t, completed.Livemode, "test charge PSP sets livemode=false")

	// Verify checkout.session.expired
	require.Equal(t, string(billing.HostEventCheckoutSessionExpired), events[2].EventType)
	expired := decode(events[2])
	require.Nil(t, expired.InvoiceID)
	require.NotNil(t, expired.OpenedAt)
	require.Nil(t, expired.SubmittedAt)
	require.Nil(t, expired.Country)
	require.Nil(t, expired.Attribution)
	require.True(t, expired.Livemode)
}
