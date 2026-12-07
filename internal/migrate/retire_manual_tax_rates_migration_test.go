package migrate

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	postgresmigrations "github.com/open-rails/openrails/internal/migrate/postgres"
	"github.com/open-rails/openrails/internal/sqlschema"
)

func TestRetireManualTaxRatesMigrationRewrite(t *testing.T) {
	raw, err := fs.ReadFile(postgresmigrations.FS, "0030_retire_manual_tax_rates.up.sql")
	require.NoError(t, err)

	relocated, err := sqlschema.Rewrite(string(raw), "tenant_billing")
	require.NoError(t, err)

	require.Contains(t, relocated, "SET LOCAL lock_timeout = '5s';")
	require.Contains(t, relocated, "DROP TABLE IF EXISTS tenant_billing.tax_rates;")
	require.Contains(t, relocated, "ALTER TABLE tenant_billing.checkout_session_tax_lines")
	require.Contains(t, relocated, "ALTER TABLE tenant_billing.invoice_tax_lines")
	require.Contains(t, relocated, "ALTER TABLE tenant_billing.checkout_sessions")
	require.Contains(t, relocated, "ALTER TABLE tenant_billing.invoices")
	require.Contains(t, relocated, "CREATE OR REPLACE FUNCTION tenant_billing.guard_finalized_invoice_facts()")
	require.Contains(t, relocated, "ALTER TABLE tenant_billing.merchant_config_changes ADD CONSTRAINT merchant_config_changes_object_type_check")
	require.Contains(t, relocated, "NOT VALID;")

	// Ignore SQL comments when checking that no unqualified billing.* references
	// survived schema relocation.
	require.NotRegexp(t, regexp.MustCompile(`(?m)^[^-\n]*\bbilling\.`), relocated)
}

func TestRetireManualTaxRatesMigrationUpgrade(t *testing.T) {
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

	dbName := "openrails_mig0030_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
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

	// Build a pre-0030 migration chain (0001..0029) from the embedded FS.
	entries, err := fs.ReadDir(postgresmigrations.FS, ".")
	require.NoError(t, err)
	pre0030 := fstest.MapFS{}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".up.sql") {
			continue
		}
		if entry.Name() >= "0030_" {
			continue
		}
		data, rerr := fs.ReadFile(postgresmigrations.FS, entry.Name())
		require.NoError(t, rerr)
		pre0030[entry.Name()] = &fstest.MapFile{Data: data}
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, Apply(ctx, pool, Options{Chain: pre0030, Logger: logger}))

	// Seed a merchant with a manual tax rate, a manual-tax checkout session + tax line,
	// a finalized manual-tax invoice + tax line, and a 'tax_rate' config history row.
	merchantID := uuid.New()
	_, err = pool.Exec(ctx,
		"INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')",
		merchantID, "mig0030-"+merchantID.String()[:8],
	)
	require.NoError(t, err)

	customerID := uuid.New()
	_, err = pool.Exec(ctx,
		"INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)",
		merchantID, customerID,
	)
	require.NoError(t, err)

	rateID := uuid.New()
	_, err = pool.Exec(ctx,
		`INSERT INTO billing.tax_rates
			(merchant_id, id, display_name, jurisdiction, country, state, tax_type, rate_ppm, inclusive, active)
		VALUES ($1, $2, 'NY Sales Tax', 'US-NY', 'US', 'NY', 'sales_tax', 80000, false, true)`,
		merchantID, rateID,
	)
	require.NoError(t, err)

	sessID := uuid.New()
	_, err = pool.Exec(ctx,
		`INSERT INTO billing.checkout_sessions
			(merchant_id, id, customer_id, origin, status, payment_status, currency,
			 subtotal, discount_amount, shipping_amount, shipping_provider,
			 tax_amount, tax_inclusive_amount, tax_provider, tax_exempt, total, expires_at)
		VALUES ($1, $2, $3, 'customer', 'open', 'requires_payment_method', 'USD',
		        10000000, 0, 0, 'none', 800000, 0, 'manual', 'none', 10800000, now() + interval '1 hour')`,
		merchantID, sessID, customerID,
	)
	require.NoError(t, err)

	_, err = pool.Exec(ctx,
		`INSERT INTO billing.checkout_session_tax_lines
			(merchant_id, checkout_session_id, "position", tax_rate_id, display_name, jurisdiction,
			 tax_type, rate_ppm, inclusive, taxable_amount, tax_amount, taxability_reason)
		VALUES ($1, $2, 0, $3, 'NY Sales Tax', 'US-NY', 'sales_tax', 80000, false, 10000000, 800000, 'standard')`,
		merchantID, sessID, rateID,
	)
	require.NoError(t, err)

	invID := uuid.New()
	_, err = pool.Exec(ctx,
		`INSERT INTO billing.invoices
			(merchant_id, id, customer_id, origin, status, payment_status, currency,
			 subtotal, discount_amount, shipping_amount, shipping_provider,
			 tax_amount, tax_inclusive_amount, tax_provider, tax_exempt, total, number, finalized_at, collection_method)
		VALUES ($1, $2, $3, 'merchant', 'open', 'requires_payment_method', 'USD',
		        10000000, 0, 0, 'none', 800000, 0, 'manual', 'none', 10800000, 1, now(), 'send_invoice')`,
		merchantID, invID, customerID,
	)
	require.NoError(t, err)

	_, err = pool.Exec(ctx,
		`INSERT INTO billing.invoice_tax_lines
			(merchant_id, invoice_id, "position", tax_rate_id, display_name, jurisdiction,
			 tax_type, rate_ppm, inclusive, taxable_amount, tax_amount, taxability_reason)
		VALUES ($1, $2, 0, $3, 'NY Sales Tax', 'US-NY', 'sales_tax', 80000, false, 10000000, 800000, 'standard')`,
		merchantID, invID, rateID,
	)
	require.NoError(t, err)

	auditID := uuid.New()
	_, err = pool.Exec(ctx,
		`INSERT INTO billing.merchant_config_changes
			(merchant_id, id, actor, source, object_type, object_id, action, changes)
		VALUES ($1, $2, 'staff:operator', 'api', 'tax_rate', $3, 'create', '{"version":1,"fields":{"rate_ppm":{"after":80000}}}'::jsonb)`,
		merchantID, auditID, "txr_"+rateID.String(),
	)
	require.NoError(t, err)

	// Upgrade to the full chain including 0030_retire_manual_tax_rates.up.sql.
	require.NoError(t, Apply(ctx, pool, Options{Logger: logger}))

	// billing.tax_rates must be dropped.
	var reg *string
	err = pool.QueryRow(ctx, "SELECT to_regclass('billing.tax_rates')::text").Scan(&reg)
	require.NoError(t, err)
	require.Nil(t, reg, "billing.tax_rates must be dropped by 0030")

	// tax_rate_id columns must be dropped from checkout_session_tax_lines and invoice_tax_lines.
	for _, tbl := range []string{"checkout_session_tax_lines", "invoice_tax_lines"} {
		var cnt int
		err = pool.QueryRow(ctx,
			`SELECT count(*) FROM information_schema.columns
			 WHERE table_schema = 'billing' AND table_name = $1 AND column_name = 'tax_rate_id'`, tbl,
		).Scan(&cnt)
		require.NoError(t, err)
		require.Equal(t, 0, cnt, "tax_rate_id must be dropped from billing.%s", tbl)
	}

	// Legacy manual rows must have been migrated to 'none'.
	var sessProvider, invProvider string
	require.NoError(t, pool.QueryRow(ctx, "SELECT tax_provider FROM billing.checkout_sessions WHERE merchant_id = $1 AND id = $2", merchantID, sessID).Scan(&sessProvider))
	require.Equal(t, "none", sessProvider)
	require.NoError(t, pool.QueryRow(ctx, "SELECT tax_provider FROM billing.invoices WHERE merchant_id = $1 AND id = $2", merchantID, invID).Scan(&invProvider))
	require.Equal(t, "none", invProvider)

	// New inserts with tax_provider = 'manual' must fail with check_violation (23514).
	_, err = pool.Exec(ctx,
		`INSERT INTO billing.invoices
			(merchant_id, id, customer_id, origin, status, payment_status, currency,
			 subtotal, discount_amount, shipping_amount, shipping_provider,
			 tax_amount, tax_inclusive_amount, tax_provider, tax_exempt, total, number, finalized_at, collection_method)
		VALUES ($1, $2, $3, 'merchant', 'open', 'requires_payment_method', 'USD',
		        10000000, 0, 0, 'none', 0, 0, 'manual', 'none', 10000000, 2, now(), 'send_invoice')`,
		merchantID, uuid.New(), customerID,
	)
	require.Error(t, err)
	var pgErr *pgconn.PgError
	require.True(t, errors.As(err, &pgErr))
	require.Equal(t, "23514", pgErr.Code)

	// New immutable columns tax_provider_key, tax_behavior, tax_valuation must work on finalized
	// invoices and reject mutation via guard_finalized_invoice_facts (23514).
	extInvID := uuid.New()
	_, err = pool.Exec(ctx,
		`INSERT INTO billing.invoices
			(merchant_id, id, customer_id, origin, status, payment_status, currency,
			 subtotal, discount_amount, shipping_amount, shipping_provider,
			 tax_amount, tax_inclusive_amount, tax_provider, tax_provider_key, tax_behavior, tax_valuation,
			 tax_exempt, total, number, finalized_at, collection_method)
		VALUES ($1, $2, $3, 'merchant', 'open', 'requires_payment_method', 'SOL',
		        100000000, 0, 0, 'none', 0, 8000000, 'external', 'primary-tax', 'inclusive',
		        '{"source_currency":"SOL","target_currency":"USD","rate":"180.50","source":"pyth"}'::jsonb,
		        'none', 100000000, 3, now(), 'send_invoice')`,
		merchantID, extInvID, customerID,
	)
	require.NoError(t, err)

	for _, colUpdate := range []string{
		"tax_provider_key = 'other-tax'",
		"tax_behavior = 'exclusive'",
		"tax_valuation = '{\"source_currency\":\"SOL\",\"target_currency\":\"USD\",\"rate\":\"200.00\",\"source\":\"pyth\"}'::jsonb",
	} {
		_, err = pool.Exec(ctx, "UPDATE billing.invoices SET "+colUpdate+" WHERE merchant_id = $1 AND id = $2", merchantID, extInvID)
		require.Error(t, err, "mutating %s on finalized invoice must fail", colUpdate)
		require.True(t, errors.As(err, &pgErr))
		require.Equal(t, "23514", pgErr.Code)
	}

	// Historical tax_rate audit row is preserved intact.
	var preserved int
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT count(*) FROM billing.merchant_config_changes WHERE merchant_id = $1 AND id = $2 AND object_type = 'tax_rate'",
		merchantID, auditID,
	).Scan(&preserved))
	require.Equal(t, 1, preserved)

	// New inserts with object_type = 'tax_rate' are rejected (23514).
	_, err = pool.Exec(ctx,
		`INSERT INTO billing.merchant_config_changes
			(merchant_id, actor, source, object_type, object_id, action, changes)
		VALUES ($1, 'staff:operator', 'api', 'tax_rate', 'txr_new', 'create', '{"version":1,"fields":{}}'::jsonb)`,
		merchantID,
	)
	require.Error(t, err)
	require.True(t, errors.As(err, &pgErr))
	require.Equal(t, "23514", pgErr.Code)

	// New inserts with object_type = 'tax_provider' succeed.
	_, err = pool.Exec(ctx,
		`INSERT INTO billing.merchant_config_changes
			(merchant_id, actor, source, object_type, object_id, action, changes)
		VALUES ($1, 'staff:operator', 'api', 'tax_provider', 'primary-tax', 'create', '{"version":1,"fields":{}}'::jsonb)`,
		merchantID,
	)
	require.NoError(t, err)
}
