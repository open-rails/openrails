//go:build integration

package blocks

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
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
)

func TestPlaceOrphansLinksCustomerFromProviderSchedules(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		dsn = strings.TrimSpace(os.Getenv("OPENRAILS_E2E_DSN"))
	}
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN and OPENRAILS_E2E_DSN are not set")
	}

	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "blocks_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	tbl := func(name string) string { return pgx.Identifier{schema, name}.Sanitize() }
	mid := billing.MerchantID(uuid.New())
	pspID := uuid.New()
	prodID := uuid.New()
	custMatched := uuid.New()
	custSharedA := uuid.New()
	custSharedB := uuid.New()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("merchants")+` (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "blk-"+mid.UUID().String()[:8])
	require.NoError(t, err)
	mctx := merchant.WithID(ctx, mid)
	_, err = database.Gen(mctx).RegisterPSP(mctx, gen.RegisterPSPParams{
		ID: pspID, MerchantID: mid.UUID(), Key: "nmi-main", Rail: "nmi", Environment: "test", AccountID: "gw-blocks",
	})
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("products")+` (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 1, false)`, mid.UUID(), prodID)
	require.NoError(t, err)
	for _, cid := range []uuid.UUID{custMatched, custSharedA, custSharedB} {
		_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("customers")+` (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), cid)
		require.NoError(t, err)
	}

	// Vault 1: uniquely matches custMatched via provider_schedules.remote_customer_ref -> subscriptions.
	_, err = rawPool.Exec(ctx,
		`INSERT INTO `+tbl("subscriptions")+` (merchant_id, id, customer_id, product_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, cancel_type, ended_at)
		 VALUES ($1, $2, $3, $4, $5, 'nmi', 'nmi_schedule', false, 'sched-match-1', 'ended', 'unknown', $6)`,
		mid.UUID(), uuid.New(), custMatched, prodID, pspID, now)
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx,
		`INSERT INTO `+tbl("provider_schedules")+` (merchant_id, psp_id, rail, rail_subscription_id, status, remote_customer_ref, observed_at, observation_source)
		 VALUES ($1, $2, 'nmi', 'sched-match-1', 'canceled', 'vault-match-1', $3, 'probe')`,
		mid.UUID(), pspID, now)
	require.NoError(t, err)

	// Vault 2: shared across two distinct customers (ambiguous -> must NOT auto-claim).
	for i, cid := range []uuid.UUID{custSharedA, custSharedB} {
		schedID := fmt.Sprintf("sched-shared-%d", i)
		_, err = rawPool.Exec(ctx,
			`INSERT INTO `+tbl("subscriptions")+` (merchant_id, id, customer_id, product_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, cancel_type, ended_at)
			 VALUES ($1, $2, $3, $4, $5, 'nmi', 'nmi_schedule', false, $6, 'ended', 'unknown', $7)`,
			mid.UUID(), uuid.New(), cid, prodID, pspID, schedID, now)
		require.NoError(t, err)
		_, err = rawPool.Exec(ctx,
			`INSERT INTO `+tbl("provider_schedules")+` (merchant_id, psp_id, rail, rail_subscription_id, status, remote_customer_ref, observed_at, observation_source)
			 VALUES ($1, $2, 'nmi', $3, 'canceled', 'vault-shared-2', $4, 'probe')`,
			mid.UUID(), pspID, schedID, now)
		require.NoError(t, err)
	}

	// Keep orphan transactions on Vault 1 (matched), Vault 2 (ambiguous), and Vault 3 (genuinely unlinked).
	keepOrphan := func(vault, txnID string) {
		t.Helper()
		err := database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			return Keep(ctx, database.NewWithPgxTx(tx).Gen(ctx), mid.UUID(), Orphan{
				Cause:    CustomerUnlinked(pspID, vault),
				Kind:     OrphanTransaction,
				Ref:      txnID,
				Rail:     "nmi",
				Passive:  true,
				Severity: string(incidents.Low),
				Facts: map[string]any{
					"vault": vault,
					"transaction": map[string]any{
						"TransactionID": txnID,
						"Actions":       []map[string]any{{"ActionType": "sale", "Success": "1", "Amount": "19.00"}},
					},
				},
			})
		})
		require.NoError(t, err)
	}
	keepOrphan("vault-match-1", "txn-1")
	keepOrphan("vault-shared-2", "txn-2")
	keepOrphan("vault-unknown-3", "txn-3")

	// Before PlaceOrphans, all three vaults are unlinked (InForce == true).
	for _, vault := range []string{"vault-match-1", "vault-shared-2", "vault-unknown-3"} {
		in, err := InForce(mctx, database.Gen(mctx), mid.UUID(), CustomerUnlinked(pspID, vault))
		require.NoError(t, err)
		require.True(t, in, "vault %s should start unlinked", vault)
	}

	// PlaceOrphans resolves vault-match-1 via provider_schedules.remote_customer_ref -> subscriptions,
	// linking billing.psp_customers and clearing InForce, while leaving ambiguous/unlinked vaults alone.
	require.NoError(t, PlaceOrphans(ctx, database))

	gotCust, err := database.Gen(mctx).GetPSPCustomerByRef(mctx, gen.GetPSPCustomerByRefParams{
		MerchantID:        mid.UUID(),
		PspID:             pspID,
		RemoteCustomerRef: "vault-match-1",
	})
	require.NoError(t, err)
	require.Equal(t, custMatched.String(), gotCust)

	inMatched, err := InForce(mctx, database.Gen(mctx), mid.UUID(), CustomerUnlinked(pspID, "vault-match-1"))
	require.NoError(t, err)
	require.False(t, inMatched, "matched vault must no longer be in force after provider_schedules resolution")

	for _, vault := range []string{"vault-shared-2", "vault-unknown-3"} {
		in, err := InForce(mctx, database.Gen(mctx), mid.UUID(), CustomerUnlinked(pspID, vault))
		require.NoError(t, err)
		require.True(t, in, "ambiguous or unknown vault %s must remain unlinked", vault)
	}
}
