//go:build integration

package providercatalog

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

type spyCatalogRail struct {
	id    models.Rail
	calls atomic.Int32
}

func (r *spyCatalogRail) ID() models.Rail { return r.id }
func (r *spyCatalogRail) Descriptor() rails.Descriptor {
	d, _ := rails.Lookup(r.id)
	return d
}
func (r *spyCatalogRail) CatalogReader(context.Context, rails.PSPTarget) (rails.CatalogReader, error) {
	r.calls.Add(1)
	return nil, fmt.Errorf("unexpected CatalogReader call for archived PSP")
}

func TestCatalogsRefusesArchivedPSP(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "pcat_arch_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	mid := billing.MerchantID(uuid.New())
	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, environment, status) VALUES ($1, $2, 'test', 'active')`, mid.UUID(), "pcat-arch-"+uuid.NewString()[:8])
	require.NoError(t, err)

	fs := merchantdocs.NewFileSource()
	fs.Put(mid, merchantdocs.Set{
		HasMerchant: true,
		Merchant:    merchantdocs.Doc[merchantdocs.Merchant]{Value: merchantdocs.Merchant{DisplayName: "PCat Arch"}},
		PSPs: map[string]merchantdocs.Doc[merchantdocs.PSP]{
			"stripe": {
				Value: merchantdocs.PSP{
					Rail:        "stripe",
					Environment: "test",
					AccountID:   "acct_pcat_arch",
					Archived:    true,
					Secrets:     map[string]string{"secret_key": "sk_test_pcat_arch"},
				},
			},
		},
	})
	cache := merchantdocs.NewCache(logger, fs)
	t.Cleanup(cache.Close)

	svc, err := merchants.NewService(logger, database.DataPool(), cache, &billing.Config{})
	require.NoError(t, err)
	svc.WithRails(rails.DefaultStatic())
	cache.SetSync(svc.SyncConfig)
	_, err = cache.Reload(ctx, mid)
	require.NoError(t, err)

	spy := &spyCatalogRail{id: models.RailStripe}
	cats := &Catalogs{
		DB:        database,
		Merchants: svc,
		Rails:     rails.NewRegistry(spy),
		Log:       logger,
	}

	mctx := merchant.WithID(ctx, mid)
	pspID := merchants.PspID("stripe", "test", "acct_pcat_arch")
	scope, found, err := svc.PSPScopeByID(mctx, mid, pspID)
	require.NoError(t, err)
	require.True(t, found)
	require.True(t, scope.Archived)

	_, err = cats.Reader(mctx, scope)
	require.ErrorIs(t, err, railresolve.ErrPSPArchived)
	require.Zero(t, spy.calls.Load())

	_, err = cats.List(mctx, billing.ProviderCatalogListParams{PSP: "stripe"})
	var appErr *apperr.Error
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, http.StatusBadRequest, appErr.Status)
	require.Equal(t, billing.CodeInvalidParam, appErr.Code)
	require.Zero(t, spy.calls.Load())
}
