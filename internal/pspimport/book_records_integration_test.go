//go:build integration

package pspimport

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
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
)

func TestBookImportSurfacesNonSubscriptionRecordsWhileRosterStaysScoped(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}

	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "pspimp_book_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	mid := billing.MerchantID(uuid.New())
	mctx := merchant.WithID(ctx, mid)
	pspID := uuid.New()
	custID := uuid.New()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`,
		mid.UUID(), "book-"+uuid.NewString()[:8])
	require.NoError(t, err)

	var bookImpID, rosterImpID uuid.UUID
	var pmRecID, grantRecID, purchaseRecID, rosterPMRecID uuid.UUID

	err = database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{
			ID: pspID, MerchantID: mid.UUID(), Key: "nmi-1", Rail: "nmi", Environment: "test", AccountID: "acct_book",
		}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID); err != nil {
			return err
		}

		bookImp, err := q.EnsureBookImport(ctx, gen.EnsureBookImportParams{MerchantID: mid.UUID(), AsOf: now})
		if err != nil {
			return err
		}
		bookImpID = bookImp.ID

		rosterImp, err := q.CreatePSPImport(ctx, gen.CreatePSPImportParams{
			MerchantID: mid.UUID(), PspID: pspID, Rail: "nmi", Rules: []byte("[]"),
		})
		if err != nil {
			return err
		}
		rosterImpID = rosterImp.ID

		insertRec := func(impID uuid.UUID, kind, sourceID string, providerRef *string, state string) uuid.UUID {
			id := uuid.New()
			var cid, oid *uuid.UUID
			if state != "unmatched" {
				c := custID
				o := uuid.New()
				cid = &c
				oid = &o
			}
			_, err := tx.Exec(ctx, `INSERT INTO billing.import_records (
				id, merchant_id, import_id, kind, source_id, psp_id, provider_ref, customer_id, object_id, state
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
				id, mid.UUID(), impID, kind, sourceID, pspID, providerRef, cid, oid, state)
			require.NoError(t, err)
			return id
		}
		sPtr := func(s string) *string { return &s }

		// Book import records across subscription + payment_method + grant + purchase.
		insertRec(bookImpID, "subscription", "book-sub-1", sPtr("nmi-sub-1"), "read")
		pmRecID = insertRec(bookImpID, "payment_method", "book-pm-1", sPtr("vault-1"), "landed")
		insertRec(bookImpID, "payment_method", "book-pm-2", sPtr("vault-2"), "landed")
		grantRecID = insertRec(bookImpID, "grant", "book-grant-1", nil, "landed")
		purchaseRecID = insertRec(bookImpID, "purchase", "book-purch-1", nil, "landed")

		// Roster import records: customer + subscription + side-effected payment_method.
		insertRec(rosterImpID, "customer", "roster-cust-1", sPtr("vault-r1"), "landed")
		insertRec(rosterImpID, "subscription", "roster-sub-1", sPtr("nmi-rsub-1"), "read")
		rosterPMRecID = insertRec(rosterImpID, "payment_method", "roster-pm-1", sPtr("vault-r1"), "landed")
		return nil
	})
	require.NoError(t, err)

	imp := &Importer{
		DB:    database,
		Clock: clockwork.NewFakeClockAt(now),
	}

	// 1. Book import counts include payment_method, grant, and purchase alongside subscription.
	bookView, err := imp.Get(mctx, billing.PSPImportID(bookImpID))
	require.NoError(t, err)
	require.ElementsMatch(t, []billing.PSPImportCount{
		{Kind: billing.PSPImportSubscription, Status: billing.PSPImportRead, Records: 1},
		{Kind: billing.PSPImportPaymentMethod, Status: billing.PSPImportLanded, Records: 2},
		{Kind: billing.PSPImportGrant, Status: billing.PSPImportLanded, Records: 1},
		{Kind: billing.PSPImportPurchase, Status: billing.PSPImportLanded, Records: 1},
	}, bookView.Counts)

	// 2. Book import ListRecords returns all 5 records unfiltered, and filters cleanly by non-sub kinds.
	allBook, err := imp.ListRecords(mctx, billing.PSPImportID(bookImpID), billing.PSPImportRecordListParams{
		PageRequest: billing.PageRequest{Limit: 50},
	})
	require.NoError(t, err)
	require.Len(t, allBook.Items, 5)

	pmPage, err := imp.ListRecords(mctx, billing.PSPImportID(bookImpID), billing.PSPImportRecordListParams{
		PageRequest: billing.PageRequest{Limit: 50},
		Kind:        billing.PSPImportPaymentMethod,
	})
	require.NoError(t, err)
	require.Len(t, pmPage.Items, 2)
	for _, rec := range pmPage.Items {
		require.Equal(t, billing.PSPImportPaymentMethod, rec.Kind)
	}

	grantPage, err := imp.ListRecords(mctx, billing.PSPImportID(bookImpID), billing.PSPImportRecordListParams{
		PageRequest: billing.PageRequest{Limit: 50},
		Kind:        billing.PSPImportGrant,
	})
	require.NoError(t, err)
	require.Len(t, grantPage.Items, 1)
	require.Equal(t, billing.PSPImportGrant, grantPage.Items[0].Kind)
	require.Equal(t, "book-grant-1", grantPage.Items[0].Ref, "book records without provider_ref should display source_id as Ref")

	purchPage, err := imp.ListRecords(mctx, billing.PSPImportID(bookImpID), billing.PSPImportRecordListParams{
		PageRequest: billing.PageRequest{Limit: 50},
		Kind:        billing.PSPImportPurchase,
	})
	require.NoError(t, err)
	require.Len(t, purchPage.Items, 1)
	require.Equal(t, billing.PSPImportPurchase, purchPage.Items[0].Kind)
	require.Equal(t, "book-purch-1", purchPage.Items[0].Ref)

	// 3. Book import ListRecords by IDs returns payment_method, grant, purchase rows.
	byIDs, err := imp.ListRecords(mctx, billing.PSPImportID(bookImpID), billing.PSPImportRecordListParams{
		IDs: []billing.PSPImportRecordID{
			billing.PSPImportRecordID(pmRecID),
			billing.PSPImportRecordID(grantRecID),
			billing.PSPImportRecordID(purchaseRecID),
		},
	})
	require.NoError(t, err)
	require.Len(t, byIDs.Items, 3)

	// 4. Roster import counts and list remain scoped to customer, subscription, transaction.
	rosterView, err := imp.Get(mctx, billing.PSPImportID(rosterImpID))
	require.NoError(t, err)
	require.ElementsMatch(t, []billing.PSPImportCount{
		{Kind: billing.PSPImportCustomer, Status: billing.PSPImportLanded, Records: 1},
		{Kind: billing.PSPImportSubscription, Status: billing.PSPImportRead, Records: 1},
	}, rosterView.Counts)

	rosterList, err := imp.ListRecords(mctx, billing.PSPImportID(rosterImpID), billing.PSPImportRecordListParams{
		PageRequest: billing.PageRequest{Limit: 50},
	})
	require.NoError(t, err)
	require.Len(t, rosterList.Items, 2)

	rosterPMByID, err := imp.ListRecords(mctx, billing.PSPImportID(rosterImpID), billing.PSPImportRecordListParams{
		IDs: []billing.PSPImportRecordID{billing.PSPImportRecordID(rosterPMRecID)},
	})
	require.NoError(t, err)
	require.Empty(t, rosterPMByID.Items, "roster pulls must keep side-effected payment_method records hidden")
}
