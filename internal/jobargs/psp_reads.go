package jobargs

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
)

// KindPSPReads reads one PSP's due rows in billing.psp_reads.
const KindPSPReads = "openrails.psp_reads"

// KindPSPCatchUp is the job that catches a stale PSP up.
const KindPSPCatchUp = "openrails.psp_catch_up"

// KindPSPTransactions reads one PSP's new transactions; with no PSP it is the
// daily pass that queues every armed TransactionsProvider PSP's read.
const KindPSPTransactions = "openrails.psp_transactions"

// KindPSPHistory reads one PSP's transaction history back.
const KindPSPHistory = "openrails.psp_history"

// KindPSPVaultHydration streams one PSP's customer vaults page-by-page in the
// background for additive FillMissingOnly card metadata hydration and
// unambiguous live subscription payment-method linking.
const KindPSPVaultHydration = "openrails.psp_vault_hydration"

// MaxVaultHydrationPages caps cumulative pages streamed across continuation
// jobs so a buggy or looping provider cursor cannot create an infinite job
// chain.
const MaxVaultHydrationPages = 100_000

// Vault hydration state constants stored on billing.psp_sync_state.vault_hydration_state.
const (
	VaultHydrationQueued = "queued"
	VaultHydrationDone   = "completed"
)

// KindPSPResidualSweep runs the Phase 3 post-history residual sweep for one
// PSP after Phase 2b transaction history reaches completion, probing unread
// legacy-imported canceled subscriptions with zero billing evidence and safely
// soft-deleting provably non-existent stubs under the 6-point certainty guard.
const KindPSPResidualSweep = "openrails.psp_residual_sweep"

// MaxResidualSweepBatches caps cumulative continuation batches so a stuck or
// looping sweep cannot create an infinite job chain.
const MaxResidualSweepBatches = 10_000

// Residual sweep state constants stored on billing.psp_sync_state.residual_sweep_state.
const (
	ResidualSweepQueued = "queued"
	ResidualSweepDone   = "completed"
)

// KindCCBillHistory reads a CCBill PSP's DataLink history back for what its
// subscriptions did not record.
const KindCCBillHistory = "openrails.ccbill_history"

// PSPTransactionsArgs names one PSP; none is the daily pass. From and To,
// when set, are a window a person asked to read again (ReadTransactionsWindow).
type PSPTransactionsArgs struct {
	MerchantID uuid.UUID `json:"merchant_id,omitzero"`
	PSPID      uuid.UUID `json:"psp_id,omitzero"`
	From       time.Time `json:"from,omitzero"`
	To         time.Time `json:"to,omitzero"`
}

func (PSPTransactionsArgs) Kind() string { return KindPSPTransactions }

// InsertOpts: one read of a PSP at a time.
func (PSPTransactionsArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: Queue, UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: UniqueStates}}
}

// PSPHistoryArgs names the PSP whose history a job reads.
type PSPHistoryArgs struct {
	MerchantID uuid.UUID `json:"merchant_id" river:"unique"`
	PSPID      uuid.UUID `json:"psp_id" river:"unique"`
}

func (PSPHistoryArgs) Kind() string { return KindPSPHistory }

// InsertOpts: one job per PSP at highest priority on the billing queue.
func (PSPHistoryArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: Queue, Priority: 1, UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: UniqueStates}}
}

// PSPVaultHydrationArgs names one PSP and optional pagination cursor for a
// bounded streaming vault-card hydration step. PagesRead is excluded from
// uniqueness so continuations coalesce cleanly by (merchant_id, psp_id, cursor)
// while still enforcing MaxVaultHydrationPages across the chain.
type PSPVaultHydrationArgs struct {
	MerchantID uuid.UUID `json:"merchant_id" river:"unique"`
	PSPID      uuid.UUID `json:"psp_id" river:"unique"`
	Cursor     string    `json:"cursor,omitempty" river:"unique"`
	PagesRead  int       `json:"pages_read,omitempty"`
}

func (PSPVaultHydrationArgs) Kind() string { return KindPSPVaultHydration }

// InsertOpts: one job per (merchant, psp, cursor) on the billing queue below
// Phase 1/2a reads and history.
func (PSPVaultHydrationArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: Queue, Priority: 3, UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: UniqueStates}}
}

// IncompleteVaultHydration reports whether a PSP had background vault hydration
// queued (state = VaultHydrationQueued) that has not yet completed
// (state = VaultHydrationDone), so unarchiving resumes the sweep.
func IncompleteVaultHydration(ctx context.Context, q *gen.Queries, merchantID, psp uuid.UUID) (bool, error) {
	state, err := q.GetPSPVaultHydrationState(ctx, gen.GetPSPVaultHydrationStateParams{
		MerchantID: merchantID,
		PspID:      psp,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return state != nil && *state == VaultHydrationQueued, nil
}

// PSPResidualSweepArgs names one PSP and optional subscription-ID cursor for a
// bounded Phase 3 post-history residual sweep step. BatchesRead and
// IncompletePass are excluded from uniqueness so continuations coalesce
// cleanly by (merchant_id, psp_id, after_id) while enforcing
// MaxResidualSweepBatches and preventing premature completion marks when an
// earlier batch had probe errors or Guard 6 refusals.
type PSPResidualSweepArgs struct {
	MerchantID     uuid.UUID `json:"merchant_id" river:"unique"`
	PSPID          uuid.UUID `json:"psp_id" river:"unique"`
	AfterID        uuid.UUID `json:"after_id,omitzero" river:"unique"`
	BatchesRead    int       `json:"batches_read,omitempty"`
	IncompletePass bool      `json:"incomplete_pass,omitempty"`
}

func (PSPResidualSweepArgs) Kind() string { return KindPSPResidualSweep }

// InsertOpts: one job per (merchant, psp, after_id) on the billing queue below
// Phase 1/2a reads and history.
func (PSPResidualSweepArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: Queue, Priority: 3, UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: UniqueStates}}
}

// IncompleteResidualSweep reports whether a PSP had a Phase 3 post-history
// residual sweep queued (state = ResidualSweepQueued) that has not yet
// completed (state = ResidualSweepDone), so unarchiving resumes the sweep.
func IncompleteResidualSweep(ctx context.Context, q *gen.Queries, merchantID, psp uuid.UUID) (bool, error) {
	state, err := q.GetPSPResidualSweepState(ctx, gen.GetPSPResidualSweepStateParams{
		MerchantID: merchantID,
		PspID:      psp,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return state != nil && *state == ResidualSweepQueued, nil
}

// CCBillHistoryArgs names the PSP; one is outstanding per PSP.
type CCBillHistoryArgs struct {
	MerchantID uuid.UUID `json:"merchant_id" river:"unique"`
	PSPID      uuid.UUID `json:"psp_id" river:"unique"`
}

func (CCBillHistoryArgs) Kind() string { return KindCCBillHistory }

// InsertOpts: one job per PSP.
func (CCBillHistoryArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: Queue, UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: UniqueStates}}
}

const (
	historyCursorDomain = "history"
	historyRowsDomain   = "history_rows"
	historyQuiet        = 400 * 24 * time.Hour
)

var historyFloor = time.Date(2006, time.September, 13, 0, 0, 0, 0, time.UTC)

// IncompleteHistoryMark reports whether a PSP has a started backward history
// backfill whose cursor has not yet reached the history floor or quiet window.
func IncompleteHistoryMark(ctx context.Context, q *gen.Queries, merchantID, psp uuid.UUID) (bool, error) {
	cursor, err := q.GetPSPHistoryMark(ctx, gen.GetPSPHistoryMarkParams{
		MerchantID:  merchantID,
		PspID:       psp,
		EventDomain: historyCursorDomain,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	answered, err := q.GetPSPHistoryMark(ctx, gen.GetPSPHistoryMarkParams{
		MerchantID:  merchantID,
		PspID:       psp,
		EventDomain: historyRowsDomain,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		answered = cursor
	} else if err != nil {
		return false, err
	}
	floor := historyFloor
	if quiet := answered.UTC().Add(-historyQuiet); quiet.After(floor) {
		floor = quiet
	}
	return cursor.UTC().After(floor), nil
}

// PSPCatchUpArgs asks whether a PSP can be read and, if it is stale and can,
// reads its gap. Queued by a read that succeeds while the PSP is stale, when
// an archived PSP is unarchived, and every hour for each stale PSP.
type PSPCatchUpArgs struct {
	MerchantID uuid.UUID `json:"merchant_id" river:"unique"`
	PSPID      uuid.UUID `json:"psp_id" river:"unique"`
}

func (PSPCatchUpArgs) Kind() string { return KindPSPCatchUp }

// InsertOpts coalesces a PSP's catch-ups while one is outstanding, at highest
// priority on the billing queue.
func (PSPCatchUpArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: Queue, Priority: 1, MaxAttempts: 3, UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: UniqueStates}}
}

// PSPReadsArgs names the PSP whose due rows a job reads.
type PSPReadsArgs struct {
	MerchantID uuid.UUID `json:"merchant_id" river:"unique"`
	PSPID      uuid.UUID `json:"psp_id" river:"unique"`
	// Again follows a run that was running when a read was queued: that run
	// may have checked its queue before the read, so this one reads after it.
	Again bool `json:"again,omitzero" river:"unique"`
}

func (PSPReadsArgs) Kind() string { return KindPSPReads }

// InsertOpts: one job per PSP at highest priority on the billing queue, so its
// reads keep one pace and never wait behind lower-priority sweeps.
func (PSPReadsArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: Queue, Priority: 1, UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: UniqueStates}}
}

// WakePSPReads runs the PSP's reads job now, in the transaction q runs in: one
// asleep until a later row is due is woken; one running, which may have checked
// its queue already, is followed by another run (Again), which waits for it.
func WakePSPReads(ctx context.Context, q *gen.Queries, merchantID, psp uuid.UUID) error {
	res, err := db.InsertRiverJobWith(ctx, q, PSPReadsArgs{MerchantID: merchantID, PSPID: psp}, nil)
	if err != nil || res == nil || !res.UniqueSkippedAsDuplicate || res.Job == nil {
		return err
	}
	if res.Job.State == rivertype.JobStateRunning {
		again, err := db.InsertRiverJobWith(ctx, q, PSPReadsArgs{MerchantID: merchantID, PSPID: psp, Again: true}, nil)
		if err != nil || again == nil || !again.UniqueSkippedAsDuplicate || again.Job == nil {
			return err
		}
		if s := again.Job.State; s != rivertype.JobStateScheduled && s != rivertype.JobStateRetryable {
			return nil
		}
		res = again
	}
	// Asleep until a later row is due (scheduled, retrying, or a short
	// snooze River keeps available): it runs now.
	_, err = db.RetryRiverJobWith(ctx, q, res.Job.ID)
	return err
}
