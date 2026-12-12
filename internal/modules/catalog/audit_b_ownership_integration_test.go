//go:build integration

package catalog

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
	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
)

func TestAuditB6RejectsNonUniqueOwnershipOnRecurringPricesPG(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "auditb_b6_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, RiverSchema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	mid := uuid.New()
	_, err = rawPool.Exec(ctx, `INSERT INTO `+schema+`.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid, "b6-"+mid.String()[:8])
	require.NoError(t, err)

	mctx := merchant.WithID(ctx, billing.MerchantID(mid))
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	prodSvc := NewProductService(database)
	priceSvc := NewPriceService(database)

	// 1. Creating a recurring price on a product with ownership=consumable or extend is rejected.
	for _, own := range []catalogwire.Ownership{catalogwire.OwnershipConsumable, catalogwire.OwnershipExtend} {
		prodID := uuid.New()
		require.NoError(t, prodSvc.Create(mctx, &models.Product{
			ID: prodID, Key: "prod-" + string(own), DisplayName: "Prod", Ownership: own, CreatedAt: now, UpdatedAt: now,
		}))
		hours := 720
		err := priceSvc.Create(mctx, &models.Price{
			ID: uuid.New(), ProductID: prodID, Key: "monthly", Amount: 9_990_000, Currency: "USD",
			BillingIntervalHours: &hours, CreatedAt: now, UpdatedAt: now,
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "recurring price requires unique product ownership")
	}

	// 2. Updating ownership to consumable or extend on a product with an active recurring price is rejected.
	subProdID := uuid.New()
	require.NoError(t, prodSvc.Create(mctx, &models.Product{
		ID: subProdID, Key: "pro-sub", DisplayName: "Pro", Ownership: catalogwire.OwnershipUnique, CreatedAt: now, UpdatedAt: now,
	}))
	months := 1
	require.NoError(t, priceSvc.Create(mctx, &models.Price{
		ID: uuid.New(), ProductID: subProdID, Key: "monthly", Amount: 9_990_000, Currency: "USD",
		BillingIntervalMonths: &months, CreatedAt: now, UpdatedAt: now,
	}))
	for _, own := range []catalogwire.Ownership{catalogwire.OwnershipConsumable, catalogwire.OwnershipExtend} {
		_, _, err := prodSvc.UpdateDefinition(mctx, subProdID, ProductDefinitionUpdateParams{
			SetOwnership: true, Ownership: own,
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "product with recurring prices requires unique ownership")
	}
}
