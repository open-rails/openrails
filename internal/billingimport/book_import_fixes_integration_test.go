//go:build integration

package billingimport_test

import (
	"context"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/billingimport"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/rails"
)

func TestBookImportBackfillsStartedAtAfterProviderReadAndPreservesMultiBatchCounts(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "book_fix_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, RiverSchema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	require.NoError(t, database.BindInsertOnlyRiver(ctx, schema))

	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	clock := clockwork.NewFakeClockAt(now)
	mid := billing.MerchantID(uuid.New())
	pspID := uuid.New()
	prodID := uuid.New()
	cust1, cust2, cust3 := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())

	_, err = database.DataPool().Exec(ctx, `INSERT INTO `+schema+`.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "book-fix-"+uuid.NewString()[:8])
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `INSERT INTO `+schema+`.psps (merchant_id, id, key, rail, environment, account_id) VALUES ($1, $2, 'ccbill-main', 'ccbill', 'live', '945280')`, mid.UUID(), pspID)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived, entitlements) VALUES ($1, $2, 'pro', 'Pro', 1, false, ARRAY['pro:member'])`, mid.UUID(), prodID)
	require.NoError(t, err)

	reg := rails.DefaultStatic()
	endedAt := now.Add(-10 * 24 * time.Hour)

	// Batch 1: land 2 CCBill subscriptions without StartedAt.
	res1, err := billingimport.Import(ctx, logger, billingimport.Options{
		DB:         database,
		Rails:      reg,
		MerchantID: mid,
		Clock:      clock,
		Book: billingimport.DeclaredBilling{
			AsOf:       now,
			DefaultPSP: billing.PSPRef{Key: "ccbill-main"},
			Customers:  []billing.DeclaredCustomer{{Customer: cust1}, {Customer: cust2}},
			Subscriptions: []billing.DeclaredSubscription{
				{SourceID: "cc-live", Customer: cust1, Product: billing.ProductID(prodID), Rail: billing.RailCCBill, RailSubscriptionID: "01001"},
				{SourceID: "cc-ended", Customer: cust2, Product: billing.ProductID(prodID), Rail: billing.RailCCBill, RailSubscriptionID: "01002", End: &billing.DeclaredEnd{At: endedAt, EndReason: billing.EndReasonUser}},
			},
		},
	})
	require.NoError(t, err)
	require.Empty(t, res1.Blocked, "%+v", res1.Reasons)
	require.Len(t, res1.Imported, 2)

	// Simulate a CCBill provider read running first without stating started_at
	// (StampProviderRead falls back started_at to created_at to satisfy subscriptions_started_check).
	_, err = database.DataPool().Exec(ctx,
		`UPDATE `+schema+`.subscriptions SET provider_read_at = $2, started_at = created_at WHERE merchant_id = $1`,
		mid.UUID(), now.Add(-time.Minute))
	require.NoError(t, err)

	// Batch 2: backfill StartedAt on the 2 already-read CCBill rows AND import a 3rd row.
	start1 := now.Add(-90 * 24 * time.Hour)
	start2 := now.Add(-120 * 24 * time.Hour)
	res2, err := billingimport.Import(ctx, logger, billingimport.Options{
		DB:         database,
		Rails:      reg,
		MerchantID: mid,
		Clock:      clock,
		Book: billingimport.DeclaredBilling{
			AsOf:       now.Add(time.Minute),
			DefaultPSP: billing.PSPRef{Key: "ccbill-main"},
			Customers:  []billing.DeclaredCustomer{{Customer: cust3}},
			Subscriptions: []billing.DeclaredSubscription{
				{SourceID: "cc-live", Customer: cust1, Product: billing.ProductID(prodID), Rail: billing.RailCCBill, RailSubscriptionID: "01001", StartedAt: &start1},
				{SourceID: "cc-ended", Customer: cust2, Product: billing.ProductID(prodID), Rail: billing.RailCCBill, RailSubscriptionID: "01002", StartedAt: &start2, End: &billing.DeclaredEnd{At: endedAt, EndReason: billing.EndReasonUser}},
				{SourceID: "cc-batch2", Customer: cust3, Product: billing.ProductID(prodID), Rail: billing.RailCCBill, RailSubscriptionID: "01003", StartedAt: &start1},
			},
		},
	})
	require.NoError(t, err)
	require.Empty(t, res2.Blocked, "%+v", res2.Reasons)
	require.Equal(t, []string{"cc-batch2"}, res2.Imported)
	require.ElementsMatch(t, []string{"cc-live", "cc-ended"}, res2.Updated)

	// Verify both read rows got StartedAt backfilled from the book.
	var gotStart1, gotStart2 *time.Time
	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT started_at FROM `+schema+`.subscriptions WHERE merchant_id = $1 AND rail_subscription_id = '01001'`, mid.UUID()).Scan(&gotStart1))
	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT started_at FROM `+schema+`.subscriptions WHERE merchant_id = $1 AND rail_subscription_id = '01002'`, mid.UUID()).Scan(&gotStart2))
	require.NotNil(t, gotStart1)
	require.True(t, gotStart1.UTC().Equal(start1))
	require.NotNil(t, gotStart2)
	require.True(t, gotStart2.UTC().Equal(start2))

	// Verify EnsureBookImport preserved accumulated multi-batch counts (never reset to 0).
	var importedCount, updatedCount int
	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT imported, updated FROM `+schema+`.imports WHERE merchant_id = $1 AND kind = 'book'`, mid.UUID()).Scan(&importedCount, &updatedCount))
	require.Equal(t, 3, importedCount, "multi-batch book import must accumulate imported count (2 + 1 = 3), not reset to 0")
	require.Equal(t, 2, updatedCount, "multi-batch book import must accumulate updated count")

	// A padded source id refuses the whole book and names its row.
	_, err = billingimport.Import(ctx, logger, billingimport.Options{
		DB:         database,
		Rails:      reg,
		MerchantID: mid,
		Clock:      clock,
		Book: billingimport.DeclaredBilling{
			AsOf:       now.Add(2 * time.Minute),
			DefaultPSP: billing.PSPRef{Key: "ccbill-main"},
			Subscriptions: []billing.DeclaredSubscription{
				{SourceID: "cc-live", Customer: cust1, Product: billing.ProductID(prodID), Rail: billing.RailCCBill, RailSubscriptionID: "01001", StartedAt: &start1},
				{SourceID: "cc-padded ", Customer: cust3, Product: billing.ProductID(prodID), Rail: billing.RailCCBill, RailSubscriptionID: "01004", StartedAt: &start1},
			},
		},
	})
	require.ErrorIs(t, err, billingimport.ErrInvalidDeclaredInput)
	require.Contains(t, err.Error(), "subscriptions[1]: source_id")
}

func TestBookImportAdminGrantNotePersistsAndUpdatesInPlace(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "book_note_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, RiverSchema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	require.NoError(t, database.BindInsertOnlyRiver(ctx, schema))

	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	clock := clockwork.NewFakeClockAt(now)
	mid := billing.MerchantID(uuid.New())
	prodID := uuid.New()
	custID := billing.CustomerID(uuid.New())
	endsAt := now.Add(30 * 24 * time.Hour)

	_, err = database.DataPool().Exec(ctx, `INSERT INTO `+schema+`.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "book-note-"+uuid.NewString()[:8])
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived, entitlements) VALUES ($1, $2, 'pro', 'Pro', 1, false, ARRAY['pro:member'])`, mid.UUID(), prodID)
	require.NoError(t, err)

	reg := rails.DefaultStatic()

	// 1. Initial import persists trimmed note on billing.product_access.
	res1, err := billingimport.Import(ctx, logger, billingimport.Options{
		DB:         database,
		Rails:      reg,
		MerchantID: mid,
		Clock:      clock,
		Book: billingimport.DeclaredBilling{
			AsOf:      now,
			Customers: []billing.DeclaredCustomer{{Customer: custID}},
			AdminGrants: []billing.DeclaredAdminGrant{
				{SourceID: "comp-1", Customer: custID, Product: billing.ProductID(prodID), StartsAt: now, EndsAt: &endsAt, Note: "  partner comp  "},
			},
		},
	})
	require.NoError(t, err)
	require.Empty(t, res1.Blocked, "%+v", res1.Reasons)
	require.Equal(t, []string{"comp-1"}, res1.Imported)

	var grantID uuid.UUID
	var storedNote *string
	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT id, note FROM `+schema+`.product_access WHERE merchant_id = $1 AND customer_id = $2`, mid.UUID(), custID.UUID()).Scan(&grantID, &storedNote))
	require.NotNil(t, storedNote)
	require.Equal(t, "partner comp", *storedNote)

	// 2. Re-import with same window and same note skips untouched.
	res2, err := billingimport.Import(ctx, logger, billingimport.Options{
		DB:         database,
		Rails:      reg,
		MerchantID: mid,
		Clock:      clock,
		Book: billingimport.DeclaredBilling{
			AsOf: now.Add(time.Minute),
			AdminGrants: []billing.DeclaredAdminGrant{
				{SourceID: "comp-1", Customer: custID, Product: billing.ProductID(prodID), StartsAt: now, EndsAt: &endsAt, Note: "partner comp"},
			},
		},
	})
	require.NoError(t, err)
	require.Equal(t, []string{"comp-1"}, res2.Skipped)

	// 3. Re-import with same window and changed note updates product_access.note
	//    in place without creating a second grant window.
	res3, err := billingimport.Import(ctx, logger, billingimport.Options{
		DB:         database,
		Rails:      reg,
		MerchantID: mid,
		Clock:      clock,
		Book: billingimport.DeclaredBilling{
			AsOf: now.Add(2 * time.Minute),
			AdminGrants: []billing.DeclaredAdminGrant{
				{SourceID: "comp-1", Customer: custID, Product: billing.ProductID(prodID), StartsAt: now, EndsAt: &endsAt, Note: "backfilled audit note"},
			},
		},
	})
	require.NoError(t, err)
	require.Equal(t, []string{"comp-1"}, res3.Updated)

	var grantCount int
	var updatedID uuid.UUID
	var updatedNote *string
	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT count(*) FROM `+schema+`.product_access WHERE merchant_id = $1 AND customer_id = $2`, mid.UUID(), custID.UUID()).Scan(&grantCount))
	require.Equal(t, 1, grantCount)
	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT id, note FROM `+schema+`.product_access WHERE merchant_id = $1 AND customer_id = $2`, mid.UUID(), custID.UUID()).Scan(&updatedID, &updatedNote))
	require.Equal(t, grantID, updatedID)
	require.NotNil(t, updatedNote)
	require.Equal(t, "backfilled audit note", *updatedNote)

	// 4. Whitespace-only note clears note to NULL (satisfying CHECK (note <> '')).
	res4, err := billingimport.Import(ctx, logger, billingimport.Options{
		DB:         database,
		Rails:      reg,
		MerchantID: mid,
		Clock:      clock,
		Book: billingimport.DeclaredBilling{
			AsOf: now.Add(3 * time.Minute),
			AdminGrants: []billing.DeclaredAdminGrant{
				{SourceID: "comp-1", Customer: custID, Product: billing.ProductID(prodID), StartsAt: now, EndsAt: &endsAt, Note: "   "},
			},
		},
	})
	require.NoError(t, err)
	require.Equal(t, []string{"comp-1"}, res4.Updated)
	var clearedNote *string
	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT note FROM `+schema+`.product_access WHERE merchant_id = $1 AND id = $2`, mid.UUID(), grantID).Scan(&clearedNote))
	require.Nil(t, clearedNote)
}
