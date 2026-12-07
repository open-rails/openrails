package reconcile

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/rails"
)

// KindPSPVaultHydration streams a PSP's customer vault roster page-by-page in
// the background to fill missing card metadata under FillMissingOnly and link
// unambiguous vault cards onto live subscriptions without buffering the full
// vault roster in RAM.
const KindPSPVaultHydration = jobargs.KindPSPVaultHydration

// PSPVaultHydrationArgs names one PSP and optional pagination cursor for a
// bounded streaming vault-card hydration step.
type PSPVaultHydrationArgs = jobargs.PSPVaultHydrationArgs

// queuePSPVaultHydration queues the PSP's background streaming card hydration
// job, in d's transaction.
func queuePSPVaultHydration(ctx context.Context, d *db.DB, merchantID, psp uuid.UUID) error {
	return d.QueueRiverJobNowTx(ctx, d.Tx(), PSPVaultHydrationArgs{MerchantID: merchantID, PSPID: psp}, nil)
}

// StepVaultHydration executes one bounded streaming customer-vault card
// hydration step for psp starting at cursor. Archived or duplicate-account
// PSPs are skipped with zero provider requests and zero local mutations. When
// advisory is true, no local payment_methods, subscriptions, or psp_sync_state
// rows are mutated.
func (v *Verifier) StepVaultHydration(ctx context.Context, mid billing.MerchantID, psp uuid.UUID, cursor string, advisory bool) (VaultHydrationResult, time.Duration, error) {
	v.init()
	var (
		res  VaultHydrationResult
		wait time.Duration
	)
	err := v.DB.RunInMerchantConn(merchant.WithID(ctx, mid), func(ctx context.Context) error {
		now := v.Clock.Now().Truncate(time.Second)
		if v.Builder.Merchants != nil {
			scope, ok, err := v.Builder.Merchants.PSPScopeByID(ctx, mid, psp)
			if err != nil {
				return fmt.Errorf("psp vault hydration %s: %w", psp, ErrPSPConfigUnavailable)
			}
			if !ok || scope.DuplicateAccount {
				return nil
			}
		}
		armed, provider, arming := v.Builder.ArmPSP(ctx, mid, psp)
		switch {
		case arming == PSPArmingUnavailable:
			return fmt.Errorf("psp vault hydration %s: %w", psp, ErrPSPConfigUnavailable)
		case arming == PSPDisabled:
			return nil
		case arming != PSPArmed:
			wait = time.Hour
			return nil
		}
		vp, ok := rails.As[VaultHydrationProvider](v.Builder.Rails, models.Rail(provider))
		if !ok {
			return nil
		}
		var err error
		res, err = vp.StepVaultHydration(ctx, VaultHydrationRequest{
			Armed:      armed,
			DB:         v.DB,
			MerchantID: mid.UUID(),
			PSPID:      psp,
			Cursor:     cursor,
			Advisory:   advisory,
			Now:        now,
		})
		if err != nil {
			if !advisory && isCredentialsRefused(err) {
				recordPSPReads(ctx, v.DB, mid.UUID(), psp, now, err)
			}
			return err
		}
		if !advisory && !res.HasMore {
			if err := v.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				_, err := v.DB.NewWithPgxTx(tx).Gen(ctx).SetPSPVaultHydrationState(ctx, gen.SetPSPVaultHydrationStateParams{
					MerchantID: mid.UUID(),
					PspID:      psp,
					State:      jobargs.VaultHydrationDone,
				})
				return err
			}); err != nil {
				return err
			}
		}
		return nil
	})
	return vaultHydrationOutcome(res, wait, err, v.Clock.Now())
}

func vaultHydrationOutcome(res VaultHydrationResult, wait time.Duration, err error, now time.Time) (VaultHydrationResult, time.Duration, error) {
	if isCredentialsRefused(err) {
		return VaultHydrationResult{}, 0, err
	}
	if until, ok := BackoffUntil(err); ok {
		// Preserve partial progress (res.Pages / res.NextCursor) so the worker
		// can schedule a continuation from the first uncommitted page instead
		// of re-streaming committed pages and risking a backoff livelock.
		return res, max(until.Sub(now), time.Second), nil
	}
	return res, wait, err
}
