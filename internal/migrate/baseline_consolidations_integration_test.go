//go:build integration

package migrate

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/allowances"
)

func TestBaselineSchemaConsolidations(t *testing.T) {
	adminDSN := strings.TrimSpace(os.Getenv("OPENRAILS_E2E_DSN"))
	if adminDSN == "" {
		adminDSN = strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	}
	if adminDSN == "" {
		t.Skip("OPENRAILS_E2E_DSN and OPENRAILS_CRITICAL_DSN are not set")
	}

	ctx := t.Context()
	adminConn, err := pgx.Connect(ctx, adminDSN)
	require.NoError(t, err)
	t.Cleanup(func() { _ = adminConn.Close(context.Background()) })

	dbName := "openrails_base_cons_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	quotedDB := pgx.Identifier{dbName}.Sanitize()
	_, err = adminConn.Exec(ctx, "CREATE DATABASE "+quotedDB)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := adminConn.Exec(context.Background(), "DROP DATABASE IF EXISTS "+quotedDB+" WITH (FORCE)")
		require.NoError(t, err)
	})

	targetURL, err := url.Parse(adminDSN)
	require.NoError(t, err)
	targetURL.Path = "/" + dbName

	pool, err := pgxpool.New(ctx, targetURL.String())
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, Apply(ctx, pool, Options{Logger: logger}))

	// Consolidated tables must no longer exist.
	for _, rel := range []string{
		"billing.catalog_grant_versions",
		"billing.invoice_counters",
		"billing.customer_limits",
	} {
		var reg *string
		require.NoError(t, pool.QueryRow(ctx, "SELECT to_regclass($1)::text", rel).Scan(&reg))
		require.Nil(t, reg, "%s must not exist in baseline", rel)
	}

	q := gen.New(pool)
	merchantID := uuid.New()
	_, err = pool.Exec(ctx,
		"INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')",
		merchantID, "mbase-"+merchantID.String()[:8],
	)
	require.NoError(t, err)

	customerID := uuid.New()
	_, err = pool.Exec(ctx,
		"INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)",
		merchantID, customerID,
	)
	require.NoError(t, err)

	t.Run("catalog_grants_versioned_upsert_and_reads", func(t *testing.T) {
		t1 := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
		t2 := t1.Add(time.Hour)
		t3 := t2.Add(time.Hour)

		n, err := q.UpsertCatalogGrant(ctx, gen.UpsertCatalogGrantParams{
			MerchantID: merchantID, Entitlements: []string{"alpha", "beta"}, EffectiveFrom: t1,
		})
		require.NoError(t, err)
		require.Equal(t, int64(1), n)

		var xminBefore string
		require.NoError(t, pool.QueryRow(ctx,
			"SELECT xmin::text FROM billing.catalog_grants WHERE merchant_id = $1 AND superseded_at IS NULL",
			merchantID,
		).Scan(&xminBefore))

		// Unchanged upsert must return 0 and not touch xmin.
		n, err = q.UpsertCatalogGrant(ctx, gen.UpsertCatalogGrantParams{
			MerchantID: merchantID, Entitlements: []string{"alpha", "beta"}, EffectiveFrom: t2,
		})
		require.NoError(t, err)
		require.Equal(t, int64(0), n)

		var xminAfter string
		require.NoError(t, pool.QueryRow(ctx,
			"SELECT xmin::text FROM billing.catalog_grants WHERE merchant_id = $1 AND superseded_at IS NULL",
			merchantID,
		).Scan(&xminAfter))
		require.Equal(t, xminBefore, xminAfter)

		// Changed upsert must supersede rev 1 and insert rev 2.
		n, err = q.UpsertCatalogGrant(ctx, gen.UpsertCatalogGrantParams{
			MerchantID: merchantID, Entitlements: []string{"beta", "gamma"}, EffectiveFrom: t2,
		})
		require.NoError(t, err)
		require.Equal(t, int64(1), n)

		n, err = q.UpsertCatalogGrant(ctx, gen.UpsertCatalogGrantParams{
			MerchantID: merchantID, Entitlements: []string{"gamma"}, EffectiveFrom: t3,
		})
		require.NoError(t, err)
		require.Equal(t, int64(1), n)

		current, err := q.ListCatalogGrants(ctx, merchantID)
		require.NoError(t, err)
		require.Len(t, current, 1)
		require.Equal(t, int64(3), current[0].Revision)
		require.Equal(t, []string{"gamma"}, current[0].Entitlements)

		keys, err := q.ListGrantKeys(ctx, gen.ListGrantKeysParams{MerchantID: merchantID, Keys: []string{}})
		require.NoError(t, err)
		require.Equal(t, []string{"gamma"}, keys)

		// Superseded key 'alpha' must no longer register as granted.
		alphaGranted, err := q.EntitlementKeyGranted(ctx, gen.EntitlementKeyGrantedParams{MerchantID: merchantID, Key: "alpha"})
		require.NoError(t, err)
		require.False(t, alphaGranted)
		gammaGranted, err := q.EntitlementKeyGranted(ctx, gen.EntitlementKeyGrantedParams{MerchantID: merchantID, Key: "gamma"})
		require.NoError(t, err)
		require.True(t, gammaGranted)

		// All 3 versions preserved in revision order.
		versions, err := q.ListCatalogGrantVersions(ctx, merchantID)
		require.NoError(t, err)
		require.Len(t, versions, 3)
		require.Equal(t, []string{"alpha", "beta"}, versions[0].Entitlements)
		require.True(t, versions[0].EffectiveFrom.Equal(t1))
		require.Equal(t, []string{"beta", "gamma"}, versions[1].Entitlements)
		require.True(t, versions[1].EffectiveFrom.Equal(t2))
		require.Equal(t, []string{"gamma"}, versions[2].Entitlements)
		require.True(t, versions[2].EffectiveFrom.Equal(t3))
	})

	t.Run("invoice_numbers_in_merchant_document_sequences", func(t *testing.T) {
		num1, err := q.NextInvoiceNumber(ctx, merchantID)
		require.NoError(t, err)
		require.Equal(t, int64(1), num1)

		// Return number 1 -> resets next_number to 1.
		returned, err := q.ReturnInvoiceNumber(ctx, gen.ReturnInvoiceNumberParams{MerchantID: merchantID, Number: 1})
		require.NoError(t, err)
		require.Equal(t, int64(1), returned)

		// Returning 0 when next_number = 1 must be a safe no-op (not a CHECK violation).
		returned, err = q.ReturnInvoiceNumber(ctx, gen.ReturnInvoiceNumberParams{MerchantID: merchantID, Number: 0})
		require.NoError(t, err)
		require.Equal(t, int64(0), returned)

		// Re-allocating takes 1 again, then 2.
		num1Again, err := q.NextInvoiceNumber(ctx, merchantID)
		require.NoError(t, err)
		require.Equal(t, int64(1), num1Again)

		num2, err := q.NextInvoiceNumber(ctx, merchantID)
		require.NoError(t, err)
		require.Equal(t, int64(2), num2)

		// Returning non-latest number 1 does nothing.
		returned, err = q.ReturnInvoiceNumber(ctx, gen.ReturnInvoiceNumberParams{MerchantID: merchantID, Number: 1})
		require.NoError(t, err)
		require.Equal(t, int64(0), returned)

		// Credit note sequence is independent.
		cn1, err := q.NextDocumentSequenceNumber(ctx, gen.NextDocumentSequenceNumberParams{MerchantID: merchantID, DocKind: "credit_note"})
		require.NoError(t, err)
		require.Equal(t, int64(1), cn1)
	})

	t.Run("customer_limits_jsonb_and_constraints", func(t *testing.T) {
		require.NoError(t, q.PutCustomerLimit(ctx, gen.PutCustomerLimitParams{
			MerchantID: merchantID, CustomerID: customerID, LimitKey: "calls-per-minute", Amount: 5,
		}))
		require.NoError(t, q.PutCustomerLimit(ctx, gen.PutCustomerLimitParams{
			MerchantID: merchantID, CustomerID: customerID, LimitKey: "daily-spend", Amount: 8000000,
		}))

		own, err := allowances.LoadOwnLimits(ctx, q, merchantID, []uuid.UUID{customerID})
		require.NoError(t, err)
		require.Equal(t, map[string]int64{"calls-per-minute": 5, "daily-spend": 8000000}, own[customerID])

		cnt, err := q.CountMerchantRowsCustomerLimits(ctx, merchantID)
		require.NoError(t, err)
		require.Equal(t, int64(1), cnt)

		require.NoError(t, q.DeleteCustomerLimit(ctx, gen.DeleteCustomerLimitParams{
			MerchantID: merchantID, CustomerID: customerID, LimitKey: "calls-per-minute",
		}))
		own, err = allowances.LoadOwnLimits(ctx, q, merchantID, []uuid.UUID{customerID})
		require.NoError(t, err)
		require.Equal(t, map[string]int64{"daily-spend": 8000000}, own[customerID])

		require.NoError(t, q.PurgeMerchantRowsCustomerLimits(ctx, merchantID))
		cnt, err = q.CountMerchantRowsCustomerLimits(ctx, merchantID)
		require.NoError(t, err)
		require.Equal(t, int64(0), cnt)

		// Invalid shapes must fail customers_limits_check (23514).
		var pgErr *pgconn.PgError
		for _, bad := range []string{
			`{"BadKey": 10}`,
			`{"ok-key": -1}`,
			`{"ok-key": 1.5}`,
			`{"ok-key": "10"}`,
			`{"ok-key": 9223372036854775808}`,
			`[1, 2]`,
		} {
			_, err := pool.Exec(ctx,
				"UPDATE billing.customers SET limits = $1::jsonb WHERE merchant_id = $2 AND id = $3",
				bad, merchantID, customerID,
			)
			require.Error(t, err, "bad limits %s must be rejected", bad)
			require.True(t, errors.As(err, &pgErr))
			require.Equal(t, "23514", pgErr.Code)
		}
	})

	t.Run("upsert_catalog_allowance_narrows_version_writes", func(t *testing.T) {
		_, err := pool.Exec(ctx,
			"INSERT INTO billing.catalog_meters (merchant_id, key, event_type, aggregation, dimensions) VALUES ($1, 'api_calls', 'api_call', 'count', '{}'::jsonb)",
			merchantID,
		)
		require.NoError(t, err)

		meterKey := "api_calls"
		periodDay := "1 day"
		periodWeek := "1 week"
		periodFixed := "fixed"
		unitUSD := "CRED"
		t1 := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

		countVersions := func(key string) int {
			var n int
			require.NoError(t, pool.QueryRow(ctx,
				"SELECT count(*) FROM billing.catalog_allowance_versions WHERE merchant_id = $1 AND allowance_key = $2",
				merchantID, key,
			).Scan(&n))
			return n
		}

		// 1. Refuse meter allowance writes 0 versions.
		n, err := q.UpsertCatalogAllowance(ctx, gen.UpsertCatalogAllowanceParams{
			MerchantID: merchantID, AllowanceKey: "refuse_cap", MeterKey: &meterKey, Amount: 100, Levels: []byte("[]"),
			UsagePeriodInterval: &periodDay, UsagePeriodKind: &periodFixed, Overage: "refuse", Overrun: "require_estimate",
			EffectiveFrom: t1,
		})
		require.NoError(t, err)
		require.Equal(t, int64(1), n)
		require.Equal(t, 0, countVersions("refuse_cap"))

		// Switching unused refuse allowance to charge writes its initial version.
		n, err = q.UpsertCatalogAllowance(ctx, gen.UpsertCatalogAllowanceParams{
			MerchantID: merchantID, AllowanceKey: "refuse_cap", MeterKey: &meterKey, Amount: 100, Levels: []byte("[]"),
			UsagePeriodInterval: &periodDay, UsagePeriodKind: &periodFixed, Overage: "charge", Overrun: "require_estimate",
			EffectiveFrom: t1.Add(time.Minute),
		})
		require.NoError(t, err)
		require.Equal(t, int64(1), n)
		require.Equal(t, 1, countVersions("refuse_cap"))

		// 2. Charge allowance writes 1 version on create.
		n, err = q.UpsertCatalogAllowance(ctx, gen.UpsertCatalogAllowanceParams{
			MerchantID: merchantID, AllowanceKey: "included_calls", MeterKey: &meterKey, Amount: 500, Levels: []byte("[]"),
			UsagePeriodInterval: &periodDay, UsagePeriodKind: &periodFixed, Overage: "charge", Overrun: "require_estimate",
			EffectiveFrom: t1,
		})
		require.NoError(t, err)
		require.Equal(t, int64(1), n)
		require.Equal(t, 1, countVersions("included_calls"))

		// No-op upsert returns 0 and writes no version.
		n, err = q.UpsertCatalogAllowance(ctx, gen.UpsertCatalogAllowanceParams{
			MerchantID: merchantID, AllowanceKey: "included_calls", MeterKey: &meterKey, Amount: 500, Levels: []byte("[]"),
			UsagePeriodInterval: &periodDay, UsagePeriodKind: &periodFixed, Overage: "charge", Overrun: "require_estimate",
			EffectiveFrom: t1.Add(time.Hour),
		})
		require.NoError(t, err)
		require.Equal(t, int64(0), n)
		require.Equal(t, 1, countVersions("included_calls"))

		// Non-(amount, levels) update returns 1 (so catalog revision advances) and writes no new version.
		n, err = q.UpsertCatalogAllowance(ctx, gen.UpsertCatalogAllowanceParams{
			MerchantID: merchantID, AllowanceKey: "included_calls", MeterKey: &meterKey, Amount: 500, Levels: []byte("[]"),
			UsagePeriodInterval: &periodWeek, UsagePeriodKind: &periodFixed, Overage: "charge", Overrun: "require_estimate",
			EffectiveFrom: t1.Add(2 * time.Hour),
		})
		require.NoError(t, err)
		require.Equal(t, int64(1), n)
		require.Equal(t, 1, countVersions("included_calls"))

		// Changing amount writes a second version.
		n, err = q.UpsertCatalogAllowance(ctx, gen.UpsertCatalogAllowanceParams{
			MerchantID: merchantID, AllowanceKey: "included_calls", MeterKey: &meterKey, Amount: 1000, Levels: []byte("[]"),
			UsagePeriodInterval: &periodWeek, UsagePeriodKind: &periodFixed, Overage: "charge", Overrun: "require_estimate",
			EffectiveFrom: t1.Add(3 * time.Hour),
		})
		require.NoError(t, err)
		require.Equal(t, int64(1), n)
		require.Equal(t, 2, countVersions("included_calls"))

		// 3. Credit allowance writes 1 version on create.
		n, err = q.UpsertCatalogAllowance(ctx, gen.UpsertCatalogAllowanceParams{
			MerchantID: merchantID, AllowanceKey: "monthly_credits", Currency: &unitUSD, Amount: 250, Levels: []byte("[]"),
			UsagePeriodInterval: &periodDay, UsagePeriodKind: &periodFixed, Overage: "refuse", Overrun: "require_estimate",
			EffectiveFrom: t1,
		})
		require.NoError(t, err)
		require.Equal(t, int64(1), n)
		require.Equal(t, 1, countVersions("monthly_credits"))
	})
}
