//go:build integration

package reconcile

import (
	"context"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/rails"
)

type secretRequiringPullRail struct {
	id         models.Rail
	secretKey  string
	armCalls   atomic.Int32
	armedCount atomic.Int32
}

func (r *secretRequiringPullRail) ID() models.Rail { return r.id }
func (r *secretRequiringPullRail) Descriptor() rails.Descriptor {
	d, _ := rails.Lookup(r.id)
	return d
}
func (r *secretRequiringPullRail) ArmPull(ctx context.Context, _ billing.MerchantID, _ merchants.PSPScope, opts ArmOptions) ArmedRail {
	r.armCalls.Add(1)
	if _, ok := opts.RequireSecret(ctx, r.secretKey); !ok {
		return ArmedRail{}
	}
	r.armedCount.Add(1)
	return ArmedRail{}
}

// Owner decision (2026-12-07): Clearing a PSP's stored Vault credentials parks
// provider reads cleanly without archiving the PSP.
func TestClearedCredentialsPSPParksReadsCleanlyWithoutArchiving(t *testing.T) {
	database, _ := testReconcilePostgres(t, "reconcile_clear_creds")
	ctx := t.Context()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	mid := billing.MerchantID(uuid.New())
	_, err := database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status, environment) VALUES ($1, $2, 'active', 'test')`, mid.UUID(), "clr-"+mid.UUID().String()[:8])
	require.NoError(t, err)

	fs := merchantdocs.NewFileSource()
	fs.Put(mid, merchantdocs.Set{
		HasMerchant: true,
		Merchant:    merchantdocs.Doc[merchantdocs.Merchant]{Value: merchantdocs.Merchant{DisplayName: "Clear Creds"}},
		PSPs: map[string]merchantdocs.Doc[merchantdocs.PSP]{
			"nmi": {
				Value: merchantdocs.PSP{
					Rail:        "nmi",
					Environment: "test",
					AccountID:   "gw_clear_park",
					Archived:    false,
					// security_key cleared; webhook_signing_secret preserved.
					Secrets: map[string]string{"webhook_signing_secret": "whsec_clear_park"},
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

	pspID := merchants.PspID("nmi", "test", "gw_clear_park")

	scope, ok, err := svc.PSPScopeByID(ctx, mid, pspID)
	require.NoError(t, err)
	require.True(t, ok)
	require.False(t, scope.Archived, "cleared PSP must remain unarchived")

	spyRail := &secretRequiringPullRail{id: models.RailNMI, secretKey: "security_key"}
	reg := rails.NewRegistry(spyRail)
	builder := MerchantFetcherBuilder{
		DB:        database,
		Merchants: svc,
		Rails:     reg,
		Log:       logger,
	}
	verifier := &Verifier{
		DB:      database,
		Builder: builder,
		Clock:   clockwork.NewFakeClockAt(now),
		Log:     logger,
	}

	// ArmPSP must return PSPUnarmed (neither PSPArmed nor PSPArmingUnavailable).
	_, provider, arming := builder.ArmPSP(ctx, mid, pspID)
	require.Equal(t, Provider(models.RailNMI), provider)
	require.Equal(t, PSPUnarmed, arming)
	require.Equal(t, int32(1), spyRail.armCalls.Load())
	require.Zero(t, spyRail.armedCount.Load())

	// Background read entrypoints must park cleanly with nil error.
	wait, err := verifier.ReadQueued(ctx, mid, pspID)
	require.NoError(t, err)
	require.Nil(t, wait)

	require.NoError(t, verifier.CatchUp(ctx, mid, pspID))

	histWait, err := verifier.ReadHistory(ctx, mid, pspID)
	require.NoError(t, err)
	require.Equal(t, time.Hour, histWait, "unarmed PSP history backfill parks for 1h without error")

	require.NoError(t, verifier.ReadNewTransactions(ctx, mid, pspID))
	require.NoError(t, verifier.ReadTransactionsWindow(ctx, mid, pspID, now.Add(-24*time.Hour), now))
	require.Zero(t, spyRail.armedCount.Load(), "missing security_key must never arm a provider client")
}
