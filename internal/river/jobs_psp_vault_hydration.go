package riverjobs

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/reconcile"
)

const vaultHydrationPartialRetryDelay = 30 * time.Second

// PSPVaultHydrationWorker streams one PSP's customer vaults page-by-page in
// bounded runs (reconcile.Verifier.StepVaultHydration), handing off its
// pagination cursor to a continuation job until the roster completes. A held
// PSP (holds.PSPHeld) parks until its configuration changes.
type PSPVaultHydrationWorker struct {
	WorkerDefaults[reconcile.PSPVaultHydrationArgs]
	Verifier *reconcile.Verifier
	// Rails tells a held PSP across any rail implementing WriteReadinessChecker.
	Rails *rails.Registry
}

func (PSPVaultHydrationWorker) Kind() string { return reconcile.KindPSPVaultHydration }

func (w *PSPVaultHydrationWorker) Work(ctx context.Context, job *river.Job[reconcile.PSPVaultHydrationArgs]) error {
	p := PagedContinuationWorker[reconcile.PSPVaultHydrationArgs, reconcile.VaultHydrationResult]{
		Label:             "psp vault hydration",
		Unit:              "pages",
		CountLogKey:       "pages_read",
		MaxCount:          jobargs.MaxVaultHydrationPages,
		PartialRetryDelay: vaultHydrationPartialRetryDelay,
		Verifier:          w.Verifier,
		Rails:             w.Rails,
		Lock:              acquirePSPVaultHydrationLock,
		Scope:             func(a reconcile.PSPVaultHydrationArgs) (uuid.UUID, uuid.UUID) { return a.MerchantID, a.PSPID },
		Count:             func(a reconcile.PSPVaultHydrationArgs) int { return a.PagesRead },
		IsRoot:            func(a reconcile.PSPVaultHydrationArgs) bool { return a.Cursor == "" },
		Step: func(ctx context.Context, mid billing.MerchantID, psp uuid.UUID, a reconcile.PSPVaultHydrationArgs) (reconcile.VaultHydrationResult, time.Duration, error) {
			return w.Verifier.StepVaultHydration(ctx, mid, psp, a.Cursor, false)
		},
		HasProgress: func(a reconcile.PSPVaultHydrationArgs, r reconcile.VaultHydrationResult) bool {
			return r.Pages > 0 && r.NextCursor != "" && r.NextCursor != a.Cursor
		},
		HasMore: func(_ reconcile.PSPVaultHydrationArgs, r reconcile.VaultHydrationResult) bool {
			return r.HasMore && r.NextCursor != ""
		},
		Next: func(a reconcile.PSPVaultHydrationArgs, r reconcile.VaultHydrationResult) (reconcile.PSPVaultHydrationArgs, int) {
			nextPages := a.PagesRead + r.Pages
			a.Cursor = r.NextCursor
			a.PagesRead = nextPages
			return a, nextPages
		},
	}
	return p.Work(ctx, job)
}
