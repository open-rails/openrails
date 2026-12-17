//go:build integration

package checkout

import (
	"context"
	"encoding/json"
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
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/rails"
)

type stubArchivedStripeHostedRail struct{}

func (stubArchivedStripeHostedRail) ID() models.Rail { return models.RailStripe }
func (stubArchivedStripeHostedRail) Descriptor() rails.Descriptor {
	d, _ := rails.Lookup(models.RailStripe)
	return d
}
func (stubArchivedStripeHostedRail) CreateHostedCheckout(context.Context, rails.PSPTarget, rails.HostedCheckoutRequest) (rails.HostedCheckoutResult, error) {
	return rails.HostedCheckoutResult{}, railresolve.ErrPSPArchived
}
func (stubArchivedStripeHostedRail) ReadHostedCheckout(context.Context, rails.PSPTarget, string) (rails.HostedCheckoutSession, error) {
	return rails.HostedCheckoutSession{}, railresolve.ErrPSPArchived
}
func (stubArchivedStripeHostedRail) ExpireHostedCheckout(context.Context, rails.PSPTarget, string) (rails.HostedCheckoutSession, error) {
	return rails.HostedCheckoutSession{}, fmt.Errorf("stripe PSP archived: %w: %w", railresolve.ErrPSPArchived, railresolve.ErrRailNotArmed)
}
func (stubArchivedStripeHostedRail) CreateHostedUpgrade(context.Context, rails.PSPTarget, rails.HostedUpgradeRequest) (string, error) {
	return "", railresolve.ErrPSPArchived
}
func (stubArchivedStripeHostedRail) SaleSubscriptionMetadataKey() string {
	return "openrails_subscription_id"
}

func TestCollectorRefusesArchivedPSP(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "chk_arch_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	mid := billing.MerchantID(uuid.New())
	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, environment, status) VALUES ($1, $2, 'test', 'active')`, mid.UUID(), "chk-arch-"+uuid.NewString()[:8])
	require.NoError(t, err)

	fs := merchantdocs.NewFileSource()
	fs.Put(mid, merchantdocs.Set{
		HasMerchant: true,
		Merchant:    merchantdocs.Doc[merchantdocs.Merchant]{Value: merchantdocs.Merchant{DisplayName: "Chk Arch"}},
		Custodians: map[string]merchantdocs.Doc[merchantdocs.Custodian]{
			"hs-test": {
				Value: merchantdocs.Custodian{
					Kind:        "hyperswitch",
					Environment: "test",
					AccountID:   "hs_merchant_1",
					Settings:    map[string]any{"profile_id": "prof_1", "public_api_key": "pk_hs_1"},
					Secrets:     map[string]string{"api_key": "sk_hs_1"},
				},
			},
		},
		PSPs: map[string]merchantdocs.Doc[merchantdocs.PSP]{
			"nmi": {
				Value: merchantdocs.PSP{
					Rail:        "nmi",
					Environment: "test",
					AccountID:   "gw_chk_arch",
					Custodian:   "hs-test",
					Archived:    true,
					Secrets:     map[string]string{"security_key": "nmi_sec_chk_arch"},
				},
			},
			"stripe": {
				Value: merchantdocs.PSP{
					Rail:        "stripe",
					Environment: "test",
					AccountID:   "acct_chk_arch",
					Archived:    true,
					Secrets:     map[string]string{"secret_key": "sk_test_chk_arch"},
				},
			},
		},
	})
	cache := merchantdocs.NewCache(logger, fs)
	t.Cleanup(cache.Close)

	svc, err := merchants.NewService(logger, database.DataPool(), cache, &billing.Config{})
	require.NoError(t, err)
	svc.WithRails(rails.DefaultStatic())
	database.SetMerchantConfig(svc)
	cache.SetSync(svc.SyncConfig)
	_, err = cache.Reload(ctx, mid)
	require.NoError(t, err)

	nmiPSPID := merchants.PspID("nmi", "test", "gw_chk_arch")
	stripePSPID := merchants.PspID("stripe", "test", "acct_chk_arch")

	reg := rails.NewRegistry(stubArchivedStripeHostedRail{})

	collector := NewCollector(Deps{
		DB:            database,
		Config:        &billing.Config{},
		Merchants:     func() *merchants.Service { return svc },
		RailsRegistry: reg,
		Log:           logger,
	})

	mctx := merchant.WithID(ctx, mid)

	// 1. capturedPSPScope refuses archived PSP with ErrPSPArchived + ErrRailNotArmed.
	_, err = collector.capturedPSPScope(mctx, nmiPSPID)
	require.ErrorIs(t, err, railresolve.ErrPSPArchived)
	require.ErrorIs(t, err, railresolve.ErrRailNotArmed)

	// 2. captureAccounts refuses archived custodial PSP with ErrCardCaptureUnavailable.
	_, _, err = collector.captureAccounts(mctx, mid, nmiPSPID)
	require.ErrorIs(t, err, ErrCardCaptureUnavailable)

	// 3. expireLapsedPage returns nil cleanly when the Stripe PSP is archived.
	railState, err := json.Marshal(map[string]any{"checkout_session_id": "cs_test_arch_1"})
	require.NoError(t, err)
	attempt := gen.BillingPaymentCollection{
		ID:         uuid.New(),
		MerchantID: mid.UUID(),
		PspID:      stripePSPID,
		Rail:       string(models.RailStripe),
		RailState:  railState,
	}
	require.NoError(t, collector.expireLapsedPage(mctx, attempt, time.Now().UTC()))
}
