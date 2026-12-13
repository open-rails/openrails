//go:build integration

package controlplane

import (
	"context"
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

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/migrate"
)

func TestFleetAnalyticsAndTimeseriesAnchoredSnapshot(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		dsn = strings.TrimSpace(os.Getenv("OPENRAILS_E2E_DSN"))
	}
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN / OPENRAILS_E2E_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	t.Cleanup(rawPool.Close)

	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:14]
	schema := "fleet_snap_" + suffix
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}); err != nil {
		t.Fatalf("migrate.Apply: %v", err)
	}
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	pool := db.WrapPool(rawPool, schema)
	cp := &ControlPlane{pool: pool, Log: logger}
	tbl := func(name string) string { return pgx.Identifier{schema, name}.Sanitize() }

	// Pin asOf right before a UTC Monday 00:00 ISO week boundary (Sunday 23:59:30 UTC).
	asOf := time.Date(2026, 12, 13, 23, 59, 30, 0, time.UTC)
	afterBoundary := asOf.Add(2 * time.Minute) // Monday 00:01:30 UTC (next week!)

	mid := uuid.New()
	pspID := uuid.New()
	custID := uuid.New()
	invID := uuid.New()

	mustExec := func(sql string, args ...any) {
		t.Helper()
		if _, err := rawPool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("exec %q: %v", sql, err)
		}
	}

	mustExec(`INSERT INTO `+tbl("merchants")+` (id, slug, status, environment, writes, destructive_armed, created_at)
		VALUES ($1, $2, 'active', 'live', 'full', true, $3)`,
		mid, "fleet-"+suffix, asOf.AddDate(0, 0, -20))
	mustExec(`INSERT INTO `+tbl("psps")+` (merchant_id, id, key, rail, environment, account_id)
		VALUES ($1, $2, 'stripe-live', 'stripe', 'live', 'acct_fleet1')`,
		mid, pspID)
	mustExec(`INSERT INTO `+tbl("customers")+` (merchant_id, id) VALUES ($1, $2)`, mid, custID)
	mustExec(`INSERT INTO `+tbl("invoices")+`
		(merchant_id, id, customer_id, origin, status, payment_status, currency, subtotal, discount_amount, shipping_amount, shipping_provider,
		 tax_amount, tax_inclusive_amount, tax_provider, tax_exempt, total, number, finalized_at, collection_method)
		VALUES ($1, $2, $3, 'merchant', 'open', 'requires_payment_method', 'USD', 50000000, 0, 0, 'none', 0, 0, 'none', 'none', 50000000, 1, $4, 'send_invoice')`,
		mid, invID, custID, asOf.AddDate(0, 0, -14))

	insertPayment := func(txID string, amount int64, at time.Time) {
		t.Helper()
		mustExec(`INSERT INTO `+tbl("payments")+`
			(id, merchant_id, customer_id, psp_id, invoice_id, channel, rail, transaction_id, amount, currency, occurred_at, created_at)
			VALUES ($1, $2, $3, $4, $5, 'rail', 'stripe', $6, $7, 'USD', $8, $8)`,
			uuid.New(), mid, custID, pspID, invID, txID, amount, at)
	}

	// Two in-window payments across two distinct weeks, plus one payment after asOf
	// (in the following UTC ISO week) that must be excluded by the asOf anchor.
	insertPayment("tx-w1", 10_000_000, asOf.AddDate(0, 0, -10))
	insertPayment("tx-w2", 25_000_000, asOf.Add(-1*time.Hour))
	insertPayment("tx-future-next-week", 99_000_000, afterBoundary)

	// 1. FleetTimeseries returns exact requested week point count and matched volume bounded by asOf.
	const wantWeeks = 8
	ts, err := cp.fleetTimeseriesAt(ctx, billing.MerchantID{}, wantWeeks, asOf)
	if err != nil {
		t.Fatalf("fleetTimeseriesAt: %v", err)
	}
	if ts.Weeks != wantWeeks {
		t.Fatalf("Weeks = %d, want %d", ts.Weeks, wantWeeks)
	}
	if len(ts.Points) != wantWeeks {
		t.Fatalf("len(Points) = %d, want %d (FleetWeeks anchored to asOf must return exact week count)", len(ts.Points), wantWeeks)
	}

	pointWeeks := make(map[int64]FleetWeeklyPoint, len(ts.Points))
	for _, pt := range ts.Points {
		pointWeeks[pt.WeekStart.UTC().Unix()] = pt
	}
	var totalPayments, totalSettled int64
	for _, v := range ts.Volume {
		pt, exists := pointWeeks[v.WeekStart.UTC().Unix()]
		if !exists {
			t.Fatalf("FleetWeeklyVolume week %s does not exist in Points", v.WeekStart)
		}
		if pt.ActiveMerchants < 1 {
			t.Fatalf("week %s with volume has ActiveMerchants = %d, want >= 1", v.WeekStart, pt.ActiveMerchants)
		}
		totalPayments += v.Payments
		totalSettled += v.SettledAmount
	}
	if totalPayments != 2 || totalSettled != 35_000_000 {
		t.Fatalf("volume totals = (%d payments, %d settled), want (2, 35000000)", totalPayments, totalSettled)
	}

	// 2. FleetAnalytics runs inside the same anchored snapshot, excluding post-asOf rows.
	snap, err := cp.fleetAnalyticsAt(ctx, billing.MerchantID{}, 30, asOf)
	if err != nil {
		t.Fatalf("fleetAnalyticsAt: %v", err)
	}
	if snap.Merchants.Total != 1 || snap.Merchants.ActiveRevenue != 1 {
		t.Fatalf("Merchants = %+v, want Total=1 ActiveRevenue=1", snap.Merchants)
	}
	if len(snap.Revenue) != 1 || snap.Revenue[0].Currency != "USD" || snap.Revenue[0].Payments != 2 || snap.Revenue[0].SettledAmount != 35_000_000 {
		t.Fatalf("Revenue = %+v, want [{USD 2 35000000}]", snap.Revenue)
	}
}
