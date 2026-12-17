//go:build integration

package ccbill

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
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
)

func TestCCBillRailRefusesArchivedPSP(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "ccbill_arch_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	mid := billing.MerchantID(uuid.New())
	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status, environment) VALUES ($1, $2, 'active', 'test')`, mid.UUID(), "ccbill-arch-"+uuid.NewString()[:8])
	require.NoError(t, err)

	fs := merchantdocs.NewFileSource()
	fs.Put(mid, merchantdocs.Set{
		HasMerchant: true,
		Merchant:    merchantdocs.Doc[merchantdocs.Merchant]{Value: merchantdocs.Merchant{DisplayName: "CCBill Arch"}},
		PSPs: map[string]merchantdocs.Doc[merchantdocs.PSP]{
			"ccbill": {
				Value: merchantdocs.PSP{
					Rail:        "ccbill",
					Environment: "sandbox",
					AccountID:   "945280",
					Archived:    true,
					Settings:    map[string]any{"subaccounts": []string{"0001"}, "default_subaccount": "0001"},
					Secrets: map[string]string{
						"salt.0001":         "test_salt",
						"datalink_username": "dl_user",
						"datalink_password": "dl_pass",
					},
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

	pspID := merchants.PspID("ccbill", "sandbox", "945280")
	r := New(Deps{
		DB:          database,
		MerchantsFn: func() *merchants.Service { return svc },
		RailConfigsFn: func() railresolve.Source {
			return railresolve.NewMerchantsSource(func() *merchants.Service { return svc })
		},
		Log: logger,
	})

	mctx := merchant.WithID(ctx, mid)
	target := rails.PSPTarget{MerchantID: mid, ID: pspID, Rail: models.RailCCBill}

	_, err = r.pspSecret(mctx, target, "salt.0001")
	require.ErrorIs(t, err, railresolve.ErrPSPArchived)
	require.ErrorIs(t, err, railresolve.ErrRailNotArmed)

	armed, err := r.CheckArmed(mctx, target)
	require.ErrorIs(t, err, railresolve.ErrPSPArchived)
	require.False(t, armed)

	_, err = r.flexFormClient(mctx, target, "0001")
	require.ErrorIs(t, err, railresolve.ErrPSPArchived)
	require.ErrorIs(t, err, railresolve.ErrRailNotArmed)
}
