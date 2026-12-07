package migrate

import (
	"context"
	"errors"
	"fmt"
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

func TestDropWebhookEndpointsMigrationRewrite(t *testing.T) {
	raw, err := fs.ReadFile(postgresmigrations.FS, "0025_drop_webhook_endpoints_contract.up.sql")
	require.NoError(t, err)

	relocated, err := sqlschema.Rewrite(string(raw), "tenant_billing")
	require.NoError(t, err)

	require.Contains(t, relocated, "SET LOCAL lock_timeout = '5s';")
	require.Contains(t, relocated, "DROP TABLE IF EXISTS tenant_billing.webhook_deliveries;")
	require.Contains(t, relocated, "DROP TABLE IF EXISTS tenant_billing.webhook_endpoints;")
	require.Contains(t, relocated, "LOCK TABLE tenant_billing.merchant_config_changes IN ACCESS EXCLUSIVE MODE;")
	require.Contains(t, relocated, "ALTER TABLE tenant_billing.merchant_config_changes DROP CONSTRAINT merchant_config_changes_object_type_check;")
	require.Contains(t, relocated, "ALTER TABLE tenant_billing.merchant_config_changes ADD CONSTRAINT merchant_config_changes_object_type_check")
	require.Contains(t, relocated, "NOT VALID;")

	// Ignore SQL comments when checking that no unqualified billing.* table
	// references survived schema relocation.
	require.NotRegexp(t, regexp.MustCompile(`(?m)^[^-\n]*\bbilling\.`), relocated)
}

func TestDropWebhookEndpointsMigrationUpgradePreservesAuditHistory(t *testing.T) {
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

	dbName := "openrails_mig0025_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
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

	// Build a pre-0025 migration chain (0001..0024) from the embedded FS.
	entries, err := fs.ReadDir(postgresmigrations.FS, ".")
	require.NoError(t, err)
	pre0025 := fstest.MapFS{}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".up.sql") {
			continue
		}
		if entry.Name() >= "0025_" {
			continue
		}
		data, rerr := fs.ReadFile(postgresmigrations.FS, entry.Name())
		require.NoError(t, rerr)
		pre0025[entry.Name()] = &fstest.MapFile{Data: data}
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, Apply(ctx, pool, Options{Chain: pre0025, Logger: logger}))

	// Seed a live merchant with rows in webhook_endpoints, webhook_deliveries,
	// and an append-only merchant_config_changes audit row with object_type = 'webhook_endpoint'.
	merchantID := uuid.New()
	_, err = pool.Exec(ctx,
		"INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')",
		merchantID, "mig0025-"+merchantID.String()[:8],
	)
	require.NoError(t, err)

	var endpointID uuid.UUID
	err = pool.QueryRow(ctx,
		"INSERT INTO billing.webhook_endpoints (merchant_id, url, event_types, secret_hint) VALUES ($1, $2, ARRAY['*'], 'abcd') RETURNING id",
		merchantID, "https://merchant.example.test/webhooks",
	).Scan(&endpointID)
	require.NoError(t, err)

	_, err = pool.Exec(ctx,
		"INSERT INTO billing.webhook_deliveries (merchant_id, endpoint_id, event_id, event_type, status) VALUES ($1, $2, $3, 'invoice.paid', 'pending')",
		merchantID, endpointID, "evt_"+uuid.NewString(),
	)
	require.NoError(t, err)

	auditID := uuid.New()
	_, err = pool.Exec(ctx,
		`INSERT INTO billing.merchant_config_changes
			(merchant_id, id, actor, source, object_type, object_id, action, changes)
		VALUES ($1, $2, 'staff:operator', 'api', 'webhook_endpoint', $3, 'create', '{"version":1,"fields":{"url":{"after":"https://merchant.example.test/webhooks"}}}'::jsonb)`,
		merchantID, auditID, "we_"+endpointID.String(),
	)
	require.NoError(t, err)

	// Upgrade to the full chain including 0025_drop_webhook_endpoints_contract.up.sql.
	// Must succeed cleanly despite the immutable_merchant_config_changes trigger.
	require.NoError(t, Apply(ctx, pool, Options{Logger: logger}))

	// Dropped tables no longer exist.
	for _, tbl := range []string{"billing.webhook_deliveries", "billing.webhook_endpoints"} {
		var reg *string
		err = pool.QueryRow(ctx, "SELECT to_regclass($1)::text", tbl).Scan(&reg)
		require.NoError(t, err)
		require.Nil(t, reg, fmt.Sprintf("%s must be dropped by 0025", tbl))
	}

	// Historical webhook_endpoint audit row is preserved intact.
	var preserved int
	err = pool.QueryRow(ctx,
		"SELECT count(*) FROM billing.merchant_config_changes WHERE merchant_id = $1 AND id = $2 AND object_type = 'webhook_endpoint'",
		merchantID, auditID,
	).Scan(&preserved)
	require.NoError(t, err)
	require.Equal(t, 1, preserved, "historical webhook_endpoint audit row must stay intact")

	// New inserts with object_type = 'webhook_endpoint' are blocked by the NOT VALID check constraint (23514).
	_, err = pool.Exec(ctx,
		`INSERT INTO billing.merchant_config_changes
			(merchant_id, actor, source, object_type, object_id, action, changes)
		VALUES ($1, 'staff:operator', 'api', 'webhook_endpoint', 'we_new', 'create', '{"version":1,"fields":{}}'::jsonb)`,
		merchantID,
	)
	require.Error(t, err)
	var pgErr *pgconn.PgError
	require.True(t, errors.As(err, &pgErr), "expected pgconn.PgError, got %T: %v", err, err)
	require.Equal(t, "23514", pgErr.Code, "new webhook_endpoint audit inserts must fail check_violation (23514)")

	// Valid object types continue to insert cleanly.
	_, err = pool.Exec(ctx,
		`INSERT INTO billing.merchant_config_changes
			(merchant_id, actor, source, object_type, object_id, action, changes)
		VALUES ($1, 'staff:operator', 'api', 'merchant', $2, 'update', '{"version":1,"fields":{}}'::jsonb)`,
		merchantID, merchantID.String(),
	)
	require.NoError(t, err)
}
