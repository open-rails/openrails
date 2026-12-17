//go:build integration

package nmi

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
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/rails"
)

func TestNMIRailResolveScopeRefusesArchivedPSP(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "nmi_arch_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	mid := billing.MerchantID(uuid.New())
	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status, environment) VALUES ($1, $2, 'active', 'test')`, mid.UUID(), "nmi-arch-"+uuid.NewString()[:8])
	require.NoError(t, err)

	fs := merchantdocs.NewFileSource()
	fs.Put(mid, merchantdocs.Set{
		HasMerchant: true,
		Merchant:    merchantdocs.Doc[merchantdocs.Merchant]{Value: merchantdocs.Merchant{DisplayName: "NMI Arch"}},
		PSPs: map[string]merchantdocs.Doc[merchantdocs.PSP]{
			"nmi": {
				Value: merchantdocs.PSP{
					Rail:        "nmi",
					Environment: "test",
					AccountID:   "gw_arch_rail",
					Archived:    true,
					Secrets:     map[string]string{"security_key": "nmi_sec_key"},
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

	pspID := merchants.PspID("nmi", "test", "gw_arch_rail")
	transport := &panicTransport{}
	r := New(Deps{
		DB:          database,
		MerchantsFn: func() *merchants.Service { return svc },
		NMIClients:  &NMIFactory{Transport: transport, Log: logger},
		Log:         logger,
	})

	target := rails.PSPTarget{MerchantID: mid, ID: pspID, Rail: models.RailNMI}
	_, err = r.resolveScope(ctx, target)
	require.ErrorIs(t, err, railresolve.ErrPSPArchived)
	require.ErrorIs(t, err, railresolve.ErrRailNotArmed)

	armed, err := r.CheckArmed(ctx, target)
	require.ErrorIs(t, err, railresolve.ErrPSPArchived)
	require.False(t, armed)
	require.Zero(t, transport.calls.Load())
}
