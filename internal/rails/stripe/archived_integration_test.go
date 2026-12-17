//go:build integration

package stripe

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
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/stripemock"
)

func TestStripeRailRefusesArchivedPSP(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "stripe_arch_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	mid := billing.MerchantID(uuid.New())
	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status, environment) VALUES ($1, $2, 'active', 'test')`, mid.UUID(), "stripe-arch-"+uuid.NewString()[:8])
	require.NoError(t, err)

	acct := "acct_arch_stripe_1"
	key := "sk_test_arch_stripe_1"
	fs := merchantdocs.NewFileSource()
	fs.Put(mid, merchantdocs.Set{
		HasMerchant: true,
		Merchant:    merchantdocs.Doc[merchantdocs.Merchant]{Value: merchantdocs.Merchant{DisplayName: "Stripe Arch"}},
		PSPs: map[string]merchantdocs.Doc[merchantdocs.PSP]{
			"stripe": {
				Value: merchantdocs.PSP{
					Rail:        "stripe",
					Environment: "test",
					AccountID:   acct,
					Archived:    true,
					Secrets:     map[string]string{"secret_key": key},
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

	pspID := merchants.PspID("stripe", "test", acct)
	mock := stripemock.NewUnstarted(stripemock.Options{})
	clients := stripeapi.NewWiredFactory(mock, controls.Fixed(controls.Full))
	clients.RegisterPosture("stripe-arch", mid.UUID(), pspID, acct, key)

	r := New(Deps{
		MerchantsFn: func() *merchants.Service { return svc },
		RailConfigsFn: func() railresolve.Source {
			return railresolve.NewMerchantsSource(func() *merchants.Service { return svc })
		},
		StripeClients: clients,
		Log:           logger,
	})

	mctx := merchant.WithID(ctx, mid)
	target := rails.PSPTarget{MerchantID: mid, ID: pspID, Rail: models.RailStripe}

	_, err = r.resolveScope(mctx, target)
	require.ErrorIs(t, err, railresolve.ErrPSPArchived)
	require.ErrorIs(t, err, railresolve.ErrRailNotArmed)

	_, err = r.pspSecret(mctx, target, "secret_key")
	require.ErrorIs(t, err, railresolve.ErrPSPArchived)

	_, err = r.accountService(mctx, target)
	require.ErrorIs(t, err, railresolve.ErrPSPArchived)
	require.ErrorIs(t, err, railresolve.ErrRailNotArmed)

	armed, err := r.CheckArmed(mctx, target)
	require.ErrorIs(t, err, railresolve.ErrPSPArchived)
	require.False(t, armed)

	_, err = r.CreateHostedCheckout(mctx, target, rails.HostedCheckoutRequest{
		OperationID: uuid.New(),
		MerchantID:  mid.UUID(),
		OrderID:     "ord_arch",
		Currency:    "USD",
		SuccessURL:  "https://shop.example/ok",
		Lines:       []rails.HostedCheckoutLine{{Name: "Plan", UnitAmount: 500, Quantity: 1}},
	})
	require.ErrorIs(t, err, railresolve.ErrPSPArchived)
	require.Empty(t, mock.Submitted("/v1/checkout/sessions"))
}
