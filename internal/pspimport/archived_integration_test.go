//go:build integration

package pspimport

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
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

type spyImportRail struct {
	id    models.Rail
	calls atomic.Int32
}

func (r *spyImportRail) ID() models.Rail { return r.id }
func (r *spyImportRail) Descriptor() rails.Descriptor {
	d, _ := rails.Lookup(r.id)
	return d
}
func (r *spyImportRail) ImportSource(context.Context, rails.PSPTarget) (rails.ImportSource, error) {
	r.calls.Add(1)
	return nil, fmt.Errorf("unexpected ImportSource call for archived PSP")
}

func TestImporterRefusesArchivedPSPOnCreateAndPull(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "pspimp_arch_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	mid := billing.MerchantID(uuid.New())
	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, environment, status) VALUES ($1, $2, 'test', 'active')`, mid.UUID(), "imp-arch-"+uuid.NewString()[:8])
	require.NoError(t, err)

	fs := merchantdocs.NewFileSource()
	fs.Put(mid, merchantdocs.Set{
		HasMerchant: true,
		Merchant:    merchantdocs.Doc[merchantdocs.Merchant]{Value: merchantdocs.Merchant{DisplayName: "Imp Arch"}},
		PSPs: map[string]merchantdocs.Doc[merchantdocs.PSP]{
			"stripe": {
				Value: merchantdocs.PSP{
					Rail:        "stripe",
					Environment: "test",
					AccountID:   "acct_imp_arch",
					Archived:    true,
					Secrets:     map[string]string{"secret_key": "sk_test_imp_arch"},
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

	spy := &spyImportRail{id: models.RailStripe}
	im := &Importer{
		DB:        database,
		Merchants: svc,
		Rails:     rails.NewRegistry(spy),
		Log:       logger,
	}

	mctx := merchant.WithID(ctx, mid)
	pspID := merchants.PspID("stripe", "test", "acct_imp_arch")

	// 1. Create must reject archived PSP with 400 invalid_param.
	_, err = im.Create(mctx, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "stripe"}})
	var appErr *apperr.Error
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, http.StatusBadRequest, appErr.Status)
	require.Equal(t, billing.CodeInvalidParam, appErr.Code)
	require.Zero(t, spy.calls.Load())

	// 2. Pull on an already-staged import whose PSP was archived must fail as
	// PermanentError (NotReadable) with zero outbound provider calls.
	var impID billing.PSPImportID
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		row, err := gen.New(tx).CreatePSPImport(ctx, gen.CreatePSPImportParams{
			MerchantID: mid.UUID(), PspID: pspID, Rail: "stripe", Rules: []byte("[]"),
		})
		if err != nil {
			return err
		}
		impID = billing.PSPImportID(row.ID)
		return nil
	}))
	err = database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		return im.Pull(ctx, impID, false)
	})
	var permErr PermanentError
	require.ErrorAs(t, err, &permErr)
	require.Equal(t, billing.PSPImportNotReadable, permErr.Code)
	require.Zero(t, spy.calls.Load())
}
