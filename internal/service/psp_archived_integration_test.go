//go:build integration

package service

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/rails"
)

type spyServiceCatalogRail struct {
	id    models.Rail
	calls atomic.Int32
}

func (r *spyServiceCatalogRail) ID() models.Rail { return r.id }
func (r *spyServiceCatalogRail) Descriptor() rails.Descriptor {
	d, _ := rails.Lookup(r.id)
	return d
}
func (r *spyServiceCatalogRail) CatalogReader(context.Context, rails.PSPTarget) (rails.CatalogReader, error) {
	r.calls.Add(1)
	return nil, fmt.Errorf("unexpected CatalogReader call for archived PSP")
}

func TestArchivedPSPStatusAndProviderPrices(t *testing.T) {
	t.Run("pspStatus reports archived even when open_obligations > 0", func(t *testing.T) {
		svc := &Service{rt: &app.Runtime{}}
		status, reason := svc.pspStatus(billing.PSP{
			Archived:        true,
			OpenObligations: 7,
		})
		require.Equal(t, billing.PSPStatusArchived, status)
		require.Nil(t, reason)
	})

	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "svc_arch_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	mid := billing.MerchantID(uuid.New())
	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "svc-arch-"+uuid.NewString()[:8])
	require.NoError(t, err)

	fs := merchantdocs.NewFileSource()
	fs.Put(mid, merchantdocs.Set{
		HasMerchant: true,
		Merchant:    merchantdocs.Doc[merchantdocs.Merchant]{Value: merchantdocs.Merchant{DisplayName: "Svc Arch"}},
		PSPs: map[string]merchantdocs.Doc[merchantdocs.PSP]{
			"stripe": {
				Value: merchantdocs.PSP{
					Rail:        "stripe",
					Environment: "test",
					AccountID:   "acct_svc_arch",
					Archived:    true,
					Secrets:     map[string]string{"secret_key": "sk_test_svc_arch"},
				},
			},
		},
	})
	cache := merchantdocs.NewCache(logger, fs)
	t.Cleanup(cache.Close)

	merchSvc, err := merchants.NewService(logger, database.DataPool(), cache, &billing.Config{})
	require.NoError(t, err)
	merchSvc.WithRails(rails.DefaultStatic())
	database.SetMerchantConfig(merchSvc)
	cache.SetSync(merchSvc.SyncConfig)
	_, err = cache.Reload(ctx, mid)
	require.NoError(t, err)

	spy := &spyServiceCatalogRail{id: models.RailStripe}
	svc := &Service{
		rt: &app.Runtime{
			DB:        database,
			Merchants: merchSvc,
			Rails:     rails.NewRegistry(spy),
			Log:       logger,
		},
		Log: logger,
	}

	mctx := merchant.WithID(ctx, mid)
	pspID := merchants.PspID("stripe", "test", "acct_svc_arch")
	scope, found, err := merchSvc.PSPScopeByID(mctx, mid, pspID)
	require.NoError(t, err)
	require.True(t, found)
	require.True(t, scope.Archived)

	// readProviderPriceTerms must fail before touching provider catalogs.
	_, _, _, err = svc.readProviderPriceTerms(mctx, scope, catalogwire.ApplyProviderPrice{
		PSP:     "stripe",
		PriceID: "price_arch_1",
	})
	require.ErrorIs(t, err, ErrProviderPriceUnreadable)
	require.Zero(t, spy.calls.Load())

	// verifyProviderPrice must report sync_disabled without touching provider catalogs.
	price := &models.Price{
		Currency:      "USD",
		Amount:        1000,
		ProviderOwned: true,
		PSPLinks: map[string]map[string]string{
			"stripe": {
				models.RailKeyPSPID:         pspID.String(),
				models.RailKeyStripePriceID: "price_arch_1",
			},
		},
	}
	out := &billing.PriceProvider{}
	svc.verifyProviderPrice(mctx, price, out)
	require.Equal(t, billing.SyncStatusSyncDisabled, out.SyncStatus)
	require.Zero(t, spy.calls.Load())
}
