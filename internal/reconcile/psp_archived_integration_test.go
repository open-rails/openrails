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
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/rails"
)

type countingPullRail struct {
	id       models.Rail
	armCalls atomic.Int32
}

func (r *countingPullRail) ID() models.Rail { return r.id }
func (r *countingPullRail) Descriptor() rails.Descriptor {
	d, _ := rails.Lookup(r.id)
	return d
}
func (r *countingPullRail) ArmPull(_ context.Context, _ billing.MerchantID, _ merchants.PSPScope, _ ArmOptions) ArmedRail {
	r.armCalls.Add(1)
	return ArmedRail{}
}

// Owner decision (2026-12-06): Disabled (archived) PSPs stop all reads and
// writes immediately and can be re-enabled (unarchived) with automatic catch-up.
func TestArchivedPSPStopsAllReadsAndWritesImmediately(t *testing.T) {
	database, schema := testReconcilePostgres(t, "reconcile_arch")
	ctx := t.Context()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	mid := billing.MerchantID(uuid.New())
	_, err := database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status, environment) VALUES ($1, $2, 'active', 'test')`, mid.UUID(), "arch-"+mid.UUID().String()[:8])
	require.NoError(t, err)

	fs := merchantdocs.NewFileSource()
	fs.Put(mid, merchantdocs.Set{
		HasMerchant: true,
		Merchant:    merchantdocs.Doc[merchantdocs.Merchant]{Value: merchantdocs.Merchant{DisplayName: "Arch"}},
		PSPs: map[string]merchantdocs.Doc[merchantdocs.PSP]{
			"nmi": {
				Value: merchantdocs.PSP{
					Rail:        "nmi",
					Environment: "test",
					AccountID:   "gw_arch_stop",
					Archived:    true,
					Secrets:     map[string]string{"security_key": "nmi_sec_arch"},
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

	pspID := merchants.PspID("nmi", "test", "gw_arch_stop")

	// Seed a due psp_reads row and confirm SyncConfig stamped stale_since.
	var staleSince *time.Time
	require.NoError(t, database.RunInMerchantConn(merchant.WithID(ctx, mid), func(ctx context.Context) error {
		custID := uuid.New()
		prodID := uuid.New()
		subID := uuid.New()
		if _, err := database.Pool().Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID); err != nil {
			return err
		}
		if _, err := database.Pool().Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'p1', 'P1', 0, false)`, mid.UUID(), prodID); err != nil {
			return err
		}
		if _, err := database.Pool().Exec(ctx,
			`INSERT INTO `+schema+`.subscriptions (merchant_id, id, product_id, status, rail, collection_policy, card_subscription, rail_subscription_id, customer_id, psp_id)
			 VALUES ($1, $2, $3, 'active', 'nmi', 'nmi_schedule', true, 'sub_arch_nmi', $4, $5)`,
			mid.UUID(), subID, prodID, custID, pspID); err != nil {
			return err
		}
		if _, err := database.Pool().Exec(ctx, `INSERT INTO `+schema+`.psp_reads (merchant_id, subscription_id, psp_id, reasons, due_at) VALUES ($1, $2, $3, ARRAY['unverified'], $4)`, mid.UUID(), subID, pspID, now.Add(-time.Minute)); err != nil {
			return err
		}
		return database.Pool().QueryRow(ctx, `SELECT stale_since FROM `+schema+`.psp_sync_state WHERE merchant_id = $1 AND psp_id = $2`, mid.UUID(), pspID).Scan(&staleSince)
	}))
	require.NotNil(t, staleSince, "archiving must record stale_since")

	spyRail := &countingPullRail{id: models.RailNMI}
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

	// 1. ArmPSP must return PSPDisabled without calling ArmPull.
	_, _, arming := builder.ArmPSP(ctx, mid, pspID)
	require.Equal(t, PSPDisabled, arming)
	require.Zero(t, spyRail.armCalls.Load())

	// 2. All reconcile read entrypoints must return cleanly with zero provider calls and zero failures.
	wait, err := verifier.ReadQueued(ctx, mid, pspID)
	require.NoError(t, err)
	require.Nil(t, wait)

	require.NoError(t, verifier.CatchUp(ctx, mid, pspID))

	histWait, err := verifier.ReadHistory(ctx, mid, pspID)
	require.NoError(t, err)
	require.Zero(t, histWait)

	require.NoError(t, verifier.ReadNewTransactions(ctx, mid, pspID))
	require.NoError(t, verifier.ReadTransactionsWindow(ctx, mid, pspID, now.Add(-24*time.Hour), now))

	require.Zero(t, spyRail.armCalls.Load(), "archived PSP must never arm or call provider")

	// Confirm CatchUp did NOT record a failure on psp_sync_state.
	var failure *string
	require.NoError(t, database.RunInMerchantConn(merchant.WithID(ctx, mid), func(ctx context.Context) error {
		return database.Pool().QueryRow(ctx, `SELECT failure FROM `+schema+`.psp_sync_state WHERE merchant_id = $1 AND psp_id = $2`, mid.UUID(), pspID).Scan(&failure)
	}))
	require.Nil(t, failure, "archived PSP must not record read failures in psp_sync_state")

	// 3. Outbound write/read resolution seams (RailConfig & ResolveScope) must refuse with ErrPSPArchived.
	mctx := merchant.WithID(ctx, mid)
	msrc := railresolve.NewMerchantsSource(func() *merchants.Service { return svc })
	_, err = msrc.RailConfig(mctx, "nmi", "gw_arch_stop")
	require.ErrorIs(t, err, railresolve.ErrPSPArchived)
	require.ErrorIs(t, err, railresolve.ErrRailNotArmed)

	scopeResolver := &railresolve.ScopeResolver{DB: database, MerchantsFn: func() *merchants.Service { return svc }}
	_, ok, err := scopeResolver.ResolveScope(mctx, mid, "nmi", &pspID)
	require.False(t, ok)
	require.ErrorIs(t, err, railresolve.ErrPSPArchived)
	require.ErrorIs(t, err, railresolve.ErrRailNotArmed)

	// 4. Once unarchived, RailConfig and ResolveScope arm cleanly again.
	fs.Put(mid, merchantdocs.Set{
		HasMerchant: true,
		Merchant:    merchantdocs.Doc[merchantdocs.Merchant]{Value: merchantdocs.Merchant{DisplayName: "Arch"}},
		PSPs: map[string]merchantdocs.Doc[merchantdocs.PSP]{
			"nmi": {
				Value: merchantdocs.PSP{
					Rail:        "nmi",
					Environment: "test",
					AccountID:   "gw_arch_stop",
					Archived:    false,
					Secrets:     map[string]string{"security_key": "nmi_sec_arch"},
				},
			},
		},
	})
	_, err = cache.Reload(ctx, mid)
	require.NoError(t, err)

	cfg, err := msrc.RailConfig(mctx, "nmi", "gw_arch_stop")
	require.NoError(t, err)
	require.Equal(t, pspID, cfg.ID)

	resolved, ok, err := scopeResolver.ResolveScope(mctx, mid, "nmi", &pspID)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, pspID, resolved.ID)
}

type stubSolanaFetcher struct {
	calls atomic.Int32
}

func (f *stubSolanaFetcher) Name() string { return string(models.RailSolana) }

func (f *stubSolanaFetcher) Capabilities() Capabilities { return Capabilities{} }

func (f *stubSolanaFetcher) Fetch(_ context.Context, _ FetchParams) (*RemoteSnapshot, error) {
	f.calls.Add(1)
	return &RemoteSnapshot{Provider: Provider(models.RailSolana)}, nil
}

type stubSolanaPullRail struct {
	fetcher RailFetcher
}

func (r *stubSolanaPullRail) ID() models.Rail { return models.RailSolana }
func (r *stubSolanaPullRail) Descriptor() rails.Descriptor {
	d, _ := rails.Lookup(models.RailSolana)
	return d
}
func (r *stubSolanaPullRail) ArmPull(_ context.Context, _ billing.MerchantID, _ merchants.PSPScope, _ ArmOptions) ArmedRail {
	return ArmedRail{Fetcher: r.fetcher}
}

func TestSolanaArchiveUnarchiveCatchUpClearsStaleSince(t *testing.T) {
	database, schema := testReconcilePostgres(t, "reconcile_sol_arch")
	ctx := t.Context()
	now := time.Date(2026, 12, 6, 14, 0, 0, 0, time.UTC)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	mid := billing.MerchantID(uuid.New())
	_, err := database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status, environment) VALUES ($1, $2, 'active', 'test')`, mid.UUID(), "sol-arch-"+mid.UUID().String()[:8])
	require.NoError(t, err)

	const treasury = "So11111111111111111111111111111111111111112"
	fs := merchantdocs.NewFileSource()
	fs.Put(mid, merchantdocs.Set{
		HasMerchant: true,
		Merchant:    merchantdocs.Doc[merchantdocs.Merchant]{Value: merchantdocs.Merchant{DisplayName: "Sol Arch"}},
		PSPs: map[string]merchantdocs.Doc[merchantdocs.PSP]{
			"solana": {
				Value: merchantdocs.PSP{
					Rail:        "solana",
					Environment: "devnet",
					AccountID:   treasury,
					Archived:    true,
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

	pspID := merchants.PspID("solana", "devnet", treasury)

	readSyncState := func() (staleSince, caughtUpAt *time.Time) {
		require.NoError(t, database.RunInMerchantConn(merchant.WithID(ctx, mid), func(ctx context.Context) error {
			return database.Pool().QueryRow(ctx,
				`SELECT stale_since, caught_up_at FROM `+schema+`.psp_sync_state WHERE merchant_id = $1 AND psp_id = $2`,
				mid.UUID(), pspID).Scan(&staleSince, &caughtUpAt)
		}))
		return staleSince, caughtUpAt
	}

	stale, _ := readSyncState()
	require.NotNil(t, stale, "archiving Solana PSP must stamp stale_since")

	fetcher := &stubSolanaFetcher{}
	reg := rails.NewRegistry(&stubSolanaPullRail{fetcher: fetcher})
	verifier := &Verifier{
		DB: database,
		Builder: MerchantFetcherBuilder{
			DB:        database,
			Config:    &billing.Config{},
			Merchants: svc,
			Rails:     reg,
			Log:       logger,
		},
		Clock: clockwork.NewFakeClockAt(now),
		Log:   logger,
	}

	// While archived, CatchUp makes zero Solana fetches and leaves stale_since set.
	require.NoError(t, verifier.CatchUp(ctx, mid, pspID))
	require.Zero(t, fetcher.calls.Load())
	stale, _ = readSyncState()
	require.NotNil(t, stale)

	// Unarchive Solana PSP and run CatchUp: Solana fetcher runs and stale_since clears.
	fs.Put(mid, merchantdocs.Set{
		HasMerchant: true,
		Merchant:    merchantdocs.Doc[merchantdocs.Merchant]{Value: merchantdocs.Merchant{DisplayName: "Sol Arch"}},
		PSPs: map[string]merchantdocs.Doc[merchantdocs.PSP]{
			"solana": {
				Value: merchantdocs.PSP{
					Rail:        "solana",
					Environment: "devnet",
					AccountID:   treasury,
					Archived:    false,
				},
			},
		},
	})
	_, err = cache.Reload(ctx, mid)
	require.NoError(t, err)

	require.NoError(t, verifier.CatchUp(ctx, mid, pspID))
	require.Equal(t, int32(1), fetcher.calls.Load(), "unarchived Solana CatchUp must invoke Solana RailFetcher")
	stale, caughtUp := readSyncState()
	require.Nil(t, stale, "Solana CatchUp must clear stale_since once read succeeds")
	require.NotNil(t, caughtUp, "Solana CatchUp must stamp caught_up_at")
}
