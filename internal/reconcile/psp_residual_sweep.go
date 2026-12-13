package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/history"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// KindPSPResidualSweep runs Phase 3 post-history residual sweep for one PSP
// after Phase 2b transaction history reaches completion.
const KindPSPResidualSweep = jobargs.KindPSPResidualSweep

// PSPResidualSweepArgs names one PSP and optional subscription-ID cursor for a
// bounded Phase 3 residual sweep step.
type PSPResidualSweepArgs = jobargs.PSPResidualSweepArgs

// PSPWrongKeySuspected is the incident subject raised when the wrong-key /
// mismatched-account circuit breaker refuses Phase 3 auto-soft-delete.
const PSPWrongKeySuspected = "psp_wrong_key_suspected"

const (
	// WrongKeyMinImportedSubs is the minimum count of legacy book-imported NMI
	// subscriptions on a PSP before a 0% match rate trips the wrong-key circuit
	// breaker.
	WrongKeyMinImportedSubs int64 = 10

	// WrongKeyMinLiveImportedSubs is the minimum count of non-canceled legacy
	// book-imported NMI subscriptions before a high unmatched-live ratio trips
	// the wrong-key circuit breaker.
	WrongKeyMinLiveImportedSubs int64 = 5

	// WrongKeyMaxUnmatchedLiveRatio is the maximum tolerated fraction of
	// non-canceled imported subscriptions failing to match NMI (50%).
	WrongKeyMaxUnmatchedLiveRatio = 0.50
)

// ResidualSweepGuard identifies which of the 6 certainty guards decided a
// residual-sweep auto-soft-delete candidate.
type ResidualSweepGuard uint8

const (
	ResidualGuardPassed ResidualSweepGuard = iota
	ResidualGuard1NotImported
	ResidualGuard2NotCanceledPastEnded
	ResidualGuard3NotDefinitiveAbsence
	ResidualGuard4HasBillingEvidence
	ResidualGuard5HasActiveObligations
	ResidualGuard6NotArmedOrAdvisory
)

// queuePSPResidualSweep queues the PSP's Phase 3 post-history residual sweep
// job, in d's transaction.
func queuePSPResidualSweep(ctx context.Context, d *db.DB, merchantID, psp uuid.UUID) error {
	return d.QueueRiverJobNowTx(ctx, d.Tx(), PSPResidualSweepArgs{MerchantID: merchantID, PSPID: psp}, nil)
}

// EvaluateWrongKeyCircuitBreaker evaluates legacy book-imported match stats
// for a PSP and returns whether the wrong-key / mismatched-account circuit
// breaker must refuse Phase 3 auto-soft-delete.
func EvaluateWrongKeyCircuitBreaker(stats gen.GetPSPImportedMatchStatsRow) (tripped bool, reason string) {
	if stats.TotalImported >= WrongKeyMinImportedSubs && stats.MatchedImported == 0 {
		return true, fmt.Sprintf("wrong-key circuit breaker tripped: 0 of %d legacy-imported subscriptions matched NMI schedules or transactions", stats.TotalImported)
	}
	if stats.TotalLiveImported > 0 && stats.UnmatchedLiveImported == stats.TotalLiveImported {
		return true, fmt.Sprintf("wrong-key circuit breaker tripped: 0 of %d live legacy-imported subscriptions matched NMI", stats.TotalLiveImported)
	}
	if stats.TotalLiveImported >= WrongKeyMinLiveImportedSubs && stats.UnmatchedLiveImported*2 >= stats.TotalLiveImported {
		return true, fmt.Sprintf("wrong-key circuit breaker tripped: %d of %d live legacy-imported subscriptions failed to match NMI (threshold >= 50%%)", stats.UnmatchedLiveImported, stats.TotalLiveImported)
	}
	return false, ""
}

// checkResidualSweepReadiness verifies that Phase 1 live roster streaming and
// Phase 2b historical scan both completed cleanly with zero active credential
// refusal before Phase 3 may run. retryable is true when readiness failed due
// to transient pending Phase 1 import reads so the worker can snooze and retry.
func checkResidualSweepReadiness(ctx context.Context, q *gen.Queries, merchantID, psp uuid.UUID, now time.Time) (ready bool, retryable bool, reason string, err error) {
	if _, err := q.GetPSPRosterMark(ctx, gen.GetPSPRosterMarkParams{
		MerchantID: merchantID,
		PspID:      psp,
	}); errors.Is(err, pgx.ErrNoRows) {
		return false, false, "phase 1 live roster has not completed", nil
	} else if err != nil {
		return false, false, "", err
	}

	if pendingImport, err := q.HasPendingImportPSPReads(ctx, gen.HasPendingImportPSPReadsParams{
		MerchantID: merchantID,
		PspID:      psp,
	}); err != nil {
		return false, false, "", err
	} else if pendingImport {
		return false, true, "phase 1 import subscription reads are still pending", nil
	}

	cursor, cursorStarted, err := HistoryMark(ctx, q, merchantID, psp, HistoryCursor)
	if err != nil {
		return false, false, "", err
	}
	answered, rowsStarted, err := HistoryMark(ctx, q, merchantID, psp, HistoryRows)
	if err != nil {
		return false, false, "", err
	}
	if !cursorStarted || !rowsStarted {
		return false, false, "phase 2b transaction history has not started", nil
	}
	cursor = cursor.UTC().Truncate(time.Second)
	answered = answered.UTC().Truncate(time.Second)
	floor := HistoryFloor
	if quiet := answered.Add(-HistoryQuiet); quiet.After(floor) {
		floor = quiet
	}
	if cursor.After(floor) {
		return false, false, fmt.Sprintf("phase 2b transaction history cursor %s has not reached completion floor %s", cursor.Format(time.RFC3339), floor.Format(time.RFC3339)), nil
	}

	_, rows, err := PSPFreshness(ctx, q, merchantID, &psp, now)
	if err != nil {
		return false, false, "", err
	}
	if len(rows) == 1 && rows[0].Failure != nil && *rows[0].Failure == "credentials_refused" {
		return false, false, "PSP credentials are refused", nil
	}
	return true, false, "", nil
}

// checkResidualWriteArmed reports whether merchant writes are fully armed
// (writes == 'full', book armed, replicas agree, and destructive_armed == true)
// for Phase 3 auto-soft-delete.
func checkResidualWriteArmed(ctx context.Context, d *db.DB, merchantID uuid.UUID) (bool, string) {
	verdict := destructive.New(d).Check(ctx, merchantID)
	if !verdict.Allowed || !verdict.EnforceArmed {
		if verdict.Reason != "" {
			return false, verdict.Reason
		}
		return false, "merchant writes/enforce are not armed"
	}
	posture, err := (controls.View{DB: d}).Read(ctx, merchantID)
	if err != nil {
		return false, fmt.Sprintf("merchant controls unreadable: %v", err)
	}
	if posture.Mode != controls.Full {
		reason := posture.Reason
		if reason == "" {
			reason = fmt.Sprintf("merchant writes posture is %s (requires full)", posture.Mode.String())
		}
		return false, reason
	}
	return true, ""
}

// StepResidualSweep executes one bounded Phase 3 post-history residual sweep
// step for psp starting after afterID. Archived or duplicate-account PSPs are
// skipped with zero provider requests and zero local mutations. When advisory
// is true, no local rows, watermarks, sync states, or incidents are mutated.
func (v *Verifier) StepResidualSweep(ctx context.Context, mid billing.MerchantID, psp uuid.UUID, afterID uuid.UUID, advisory bool) (ResidualSweepResult, time.Duration, error) {
	return v.StepResidualSweepPass(ctx, mid, psp, afterID, false, advisory)
}

// StepResidualSweepPass is StepResidualSweep carrying priorIncompletePass
// across multi-batch continuations so ResidualSweepDone is never stamped if an
// earlier batch encountered probe errors or Guard 6 refusals.
func (v *Verifier) StepResidualSweepPass(ctx context.Context, mid billing.MerchantID, psp uuid.UUID, afterID uuid.UUID, priorIncompletePass bool, advisory bool) (ResidualSweepResult, time.Duration, error) {
	v.init()
	var (
		res  ResidualSweepResult
		wait time.Duration
	)
	err := v.DB.RunInMerchantConn(merchant.WithID(ctx, mid), func(ctx context.Context) error {
		now := v.Clock.Now().Truncate(time.Second)
		if v.Builder.Merchants != nil {
			scope, ok, err := v.Builder.Merchants.PSPScopeByID(ctx, mid, psp)
			if err != nil {
				return fmt.Errorf("psp residual sweep %s: %w", psp, ErrPSPConfigUnavailable)
			}
			if !ok || scope.Archived || scope.DuplicateAccount {
				return nil
			}
		}
		armed, provider, arming := v.Builder.ArmPSP(ctx, mid, psp)
		switch {
		case arming == PSPArmingUnavailable:
			return fmt.Errorf("psp residual sweep %s: %w", psp, ErrPSPConfigUnavailable)
		case arming == PSPDisabled:
			return nil
		case arming != PSPArmed:
			wait = time.Hour
			return nil
		}
		rp, ok := rails.As[ResidualSweepProvider](v.Builder.Rails, models.Rail(provider))
		if !ok {
			return nil
		}
		q := v.DB.Gen(ctx)
		ready, retryable, notReadyReason, err := checkResidualSweepReadiness(ctx, q, mid.UUID(), psp, now)
		if err != nil {
			return err
		}
		if !ready {
			res.NotReady = true
			res.NotReadyReason = notReadyReason
			res.NotReadyRetryable = retryable
			return nil
		}
		if !advisory {
			if writesArmed, reason := checkResidualWriteArmed(ctx, v.DB, mid.UUID()); !writesArmed {
				res.NotReady = true
				res.NotReadyReason = reason
				res.SkippedGuard6 = 1
				return nil
			}
		}
		stats, err := q.GetPSPImportedMatchStats(ctx, gen.GetPSPImportedMatchStatsParams{
			MerchantID: mid.UUID(),
			PspID:      psp,
			Rail:       string(provider),
		})
		if err != nil {
			return err
		}
		if tripped, reason := EvaluateWrongKeyCircuitBreaker(stats); tripped {
			res.CircuitBreakerTripped = true
			res.CircuitBreakerReason = reason
			v.Log.WarnContext(ctx, "psp residual sweep: wrong-key circuit breaker tripped; refusing auto-soft-delete",
				"merchant_id", mid.String(), "psp_id", psp, "rail", provider,
				"total_imported", stats.TotalImported, "matched_imported", stats.MatchedImported,
				"total_live_imported", stats.TotalLiveImported, "unmatched_live_imported", stats.UnmatchedLiveImported,
				"reason", reason, "advisory", advisory)
			if !advisory {
				if incErr := raiseWrongKeyIncident(ctx, v.DB, mid.UUID(), psp, provider, stats, reason); incErr != nil {
					return incErr
				}
			}
			return nil
		}
		res, err = rp.StepResidualSweep(ctx, ResidualSweepRequest{
			Armed:             armed,
			DB:                v.DB,
			MerchantID:        mid.UUID(),
			PSPID:             psp,
			AfterID:           afterID,
			Advisory:          advisory,
			ReadinessVerified: true,
			BreakerVerified:   true,
			PSPActive:         true,
			Now:               now,
		})
		if err != nil {
			if !advisory && isCredentialsRefused(err) {
				recordPSPReads(ctx, v.DB, mid.UUID(), psp, now, err)
			}
			return err
		}
		if !advisory && !priorIncompletePass && !res.HasMore && !res.CircuitBreakerTripped && !res.NotReady && res.SkippedGuard6 == 0 && res.ProbeErrors == 0 {
			if err := v.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				_, err := v.DB.NewWithPgxTx(tx).Gen(ctx).SetPSPResidualSweepState(ctx, gen.SetPSPResidualSweepStateParams{
					MerchantID: mid.UUID(),
					PspID:      psp,
					State:      jobargs.ResidualSweepDone,
				})
				return err
			}); err != nil {
				return err
			}
		}
		return nil
	})
	return residualSweepOutcome(res, wait, err, v.Clock.Now())
}

func residualSweepOutcome(res ResidualSweepResult, wait time.Duration, err error, now time.Time) (ResidualSweepResult, time.Duration, error) {
	if isCredentialsRefused(err) {
		return ResidualSweepResult{}, 0, err
	}
	if until, ok := BackoffUntil(err); ok {
		return res, max(until.Sub(now), time.Second), nil
	}
	return res, wait, err
}

func raiseWrongKeyIncident(ctx context.Context, d *db.DB, merchantID, psp uuid.UUID, provider Provider, stats gen.GetPSPImportedMatchStatsRow, reason string) error {
	evidence, err := json.Marshal(map[string]any{
		"psp_id":                  billing.PSPID(psp).String(),
		"rail":                    string(provider),
		"total_imported":          stats.TotalImported,
		"matched_imported":        stats.MatchedImported,
		"total_live_imported":     stats.TotalLiveImported,
		"unmatched_live_imported": stats.UnmatchedLiveImported,
		"reason":                  reason,
	})
	if err != nil {
		return err
	}
	action := fmt.Sprintf(
		"Phase 3 residual sweep refused to soft-delete any subscriptions on %s PSP %s because %s. "+
			"Verify that the configured API credentials match the merchant gateway account that owns the imported subscriptions before re-running.",
		provider, billing.PSPID(psp), reason)
	return d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := incidents.Raise(ctx, d.NewWithPgxTx(tx).Gen(ctx), incidents.Incident{
			Merchant: merchantID,
			PSP:      &psp,
			Type:     incidents.ProviderUnapplied,
			Subject:  PSPWrongKeySuspected,
			Severity: incidents.Critical,
			Action:   action,
			Evidence: evidence,
		}, incidents.Item{Key: "psp:" + psp.String(), Body: evidence})
		return err
	})
}

// SoftDeleteBogusStubParams carries the evidence and safety context required
// to evaluate the strict 6-point certainty guard and soft-delete a provably
// bogus legacy-imported canceled NMI stub atomically inside MerchantTx.
type SoftDeleteBogusStubParams struct {
	MerchantID        uuid.UUID
	PSPID             uuid.UUID
	SubscriptionID    uuid.UUID
	ConfirmedNotFound bool
	ReadinessVerified bool
	BreakerVerified   bool
	PSPActive         bool
	Advisory          bool
	Now               time.Time
}

// SoftDeleteBogusStubOutcome summarizes the atomic 6-point certainty guard
// evaluation for one candidate subscription.
type SoftDeleteBogusStubOutcome struct {
	Guard       ResidualSweepGuard
	SoftDeleted bool
	WouldDelete bool
	Reason      string
}

// SoftDeleteBogusImportedStub atomically locks the subscription row FOR UPDATE
// inside MerchantTx, verifies ALL 6 certainty guards, and only when every
// guard holds soft-deletes the bogus stub (deleted_at = now) while keeping
// subscriptionlog, mrr_log, and Layer 2/3 MRR recomputation consistent.
//
// In Advisory mode (params.Advisory == true), it evaluates Guards 1-5 on a
// read-only check without executing any DB writes and reports WouldDelete=true
// when Guards 1-5 all pass.
func SoftDeleteBogusImportedStub(ctx context.Context, d *db.DB, params SoftDeleteBogusStubParams) (SoftDeleteBogusStubOutcome, error) {
	now := params.Now.UTC().Truncate(time.Second)
	var out SoftDeleteBogusStubOutcome
	if params.Advisory {
		q := d.Gen(ctx)
		sub, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{
			MerchantID: params.MerchantID,
			ID:         params.SubscriptionID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return SoftDeleteBogusStubOutcome{Guard: ResidualGuard2NotCanceledPastEnded, Reason: "subscription not found"}, nil
		}
		if err != nil {
			return out, err
		}
		guard, reason, err := evaluateResidualGuards1To5(ctx, q, sub, params, now)
		if err != nil {
			return out, err
		}
		if guard != ResidualGuardPassed {
			return SoftDeleteBogusStubOutcome{Guard: guard, Reason: reason}, nil
		}
		return SoftDeleteBogusStubOutcome{
			Guard:       ResidualGuard6NotArmedOrAdvisory,
			WouldDelete: true,
			Reason:      "advisory mode: zero DB mutations permitted",
		}, nil
	}

	err := d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := d.NewWithPgxTx(tx)
		txq := txdb.Gen(ctx)
		sub, err := txq.LockSubscriptionForResidualSweep(ctx, gen.LockSubscriptionForResidualSweepParams{
			MerchantID: params.MerchantID,
			ID:         params.SubscriptionID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			out = SoftDeleteBogusStubOutcome{Guard: ResidualGuard2NotCanceledPastEnded, Reason: "subscription not found"}
			return nil
		}
		if err != nil {
			return err
		}
		guard, reason, err := evaluateResidualGuards1To5(ctx, txq, sub, params, now)
		if err != nil {
			return err
		}
		if guard != ResidualGuardPassed {
			out = SoftDeleteBogusStubOutcome{Guard: guard, Reason: reason}
			return nil
		}

		// Guard 6: Writes fully armed & non-advisory & PSP active.
		if !params.PSPActive {
			out = SoftDeleteBogusStubOutcome{Guard: ResidualGuard6NotArmedOrAdvisory, Reason: "PSP is archived or inactive"}
			return nil
		}
		if writesArmed, reason := checkResidualWriteArmed(ctx, txdb, params.MerchantID); !writesArmed {
			out = SoftDeleteBogusStubOutcome{Guard: ResidualGuard6NotArmedOrAdvisory, Reason: reason}
			return nil
		}

		// Check whether any non-imported (live) MRR level rows exist. For
		// legacy book-imported stubs (imported=true only), use ForRestate so
		// subscriptionlog.Write does not append a phantom CausePrune row at
		// now before mrrhistory.Restate wipes the imported levels and enqueues
		// Layer 2/3 recomputation.
		liveLevels, err := txq.FirstLiveMRRLevels(ctx, gen.FirstLiveMRRLevelsParams{
			MerchantID:      params.MerchantID,
			SubscriptionIds: []uuid.UUID{sub.ID},
		})
		if err != nil {
			return fmt.Errorf("inspect live mrr levels for %s: %w", sub.ID, err)
		}
		writeCtx := ctx
		if len(liveLevels) == 0 {
			writeCtx = mrrhistory.ForRestate(ctx)
		}
		by := subscriptionlog.Attribution{
			Attribution: history.Attribution{
				Origin: "system",
				Actor:  "reconcile:phase3_residual_sweep",
			},
			Decision: "bogus_import_soft_delete",
		}
		updated, err := subscriptionlog.Write(writeCtx, txq, params.MerchantID, []uuid.UUID{sub.ID}, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
			return q.SoftDeleteBogusImportedSubscription(ctx, gen.SoftDeleteBogusImportedSubscriptionParams{
				MerchantID: params.MerchantID,
				ID:         sub.ID,
				PspID:      params.PSPID,
				Now:        now,
			})
		})
		if err != nil {
			return fmt.Errorf("soft-delete bogus imported subscription %s: %w", sub.ID, err)
		}
		if len(updated) == 0 {
			out = SoftDeleteBogusStubOutcome{Guard: ResidualGuard2NotCanceledPastEnded, Reason: "subscription no longer matched canceled unread soft-delete predicates"}
			return nil
		}
		if _, err := txq.ReadSubscriptionImportRecords(ctx, gen.ReadSubscriptionImportRecordsParams{
			MerchantID: params.MerchantID,
			ID:         sub.ID,
			Status:     string(models.StatusEnded),
		}); err != nil {
			return fmt.Errorf("mark soft-deleted import record read %s: %w", sub.ID, err)
		}
		if err := mrrhistory.Restate(ctx, txq, params.MerchantID, []uuid.UUID{sub.ID}, now); err != nil {
			return fmt.Errorf("restate mrr after bogus stub soft-delete %s: %w", sub.ID, err)
		}
		if err := txq.DeletePSPReads(ctx, gen.DeletePSPReadsParams{
			MerchantID: params.MerchantID,
			Ids:        []uuid.UUID{sub.ID},
		}); err != nil {
			return fmt.Errorf("clear psp_reads for soft-deleted stub %s: %w", sub.ID, err)
		}
		out = SoftDeleteBogusStubOutcome{
			Guard:       ResidualGuardPassed,
			SoftDeleted: true,
		}
		return nil
	})
	return out, err
}

func evaluateResidualGuards1To5(ctx context.Context, q *gen.Queries, sub gen.BillingSubscription, params SoftDeleteBogusStubParams, now time.Time) (ResidualSweepGuard, string, error) {
	guards, err := q.InspectResidualSweepGuards(ctx, gen.InspectResidualSweepGuardsParams{
		MerchantID:     params.MerchantID,
		CustomerID:     sub.CustomerID,
		SubscriptionID: sub.ID,
		Now:            now,
	})
	if err != nil {
		return ResidualGuardPassed, "", err
	}

	// Guard 1: Origin = legacy book import (never checkout-created).
	if sub.CheckoutSessionID != nil || !guards.FromLegacyImport {
		return ResidualGuard1NotImported, "subscription did not originate from a legacy book import", nil
	}

	// Guard 2: Already canceled, past-ended (including any future paid period
	// when ended_at is NULL), never provider-read, not deleted.
	if sub.Rail != string(models.RailNMI) ||
		sub.PspID != params.PSPID ||
		sub.Status != string(models.StatusEnded) ||
		(sub.EndedAt != nil && sub.EndedAt.After(now)) ||
		(sub.CurrentPeriodEndsAt != nil && sub.CurrentPeriodEndsAt.After(now)) ||
		sub.ProviderReadAt != nil ||
		sub.DeletedAt != nil ||
		sub.RailSubscriptionID == nil ||
		strings.TrimSpace(*sub.RailSubscriptionID) == "" {
		return ResidualGuard2NotCanceledPastEnded, "subscription is not an unread past-ended canceled NMI row", nil
	}

	// Guard 3: Definitive provider 404 absence + Phase 1 roster & Phase 2b
	// history completion + wrong-key circuit breaker clear.
	if !params.ConfirmedNotFound {
		return ResidualGuard3NotDefinitiveAbsence, "provider did not definitively confirm E_RESOURCE_NOT_FOUND", nil
	}
	if !params.ReadinessVerified || !params.BreakerVerified {
		return ResidualGuard3NotDefinitiveAbsence, "phase 1/2b completion or wrong-key circuit breaker not verified", nil
	}
	ready, _, notReadyReason, err := checkResidualSweepReadiness(ctx, q, params.MerchantID, params.PSPID, now)
	if err != nil {
		return ResidualGuardPassed, "", err
	}
	if !ready {
		return ResidualGuard3NotDefinitiveAbsence, notReadyReason, nil
	}

	// Guard 4: Zero money / zero billing evidence in OpenRails.
	if guards.HasBillingEvidence {
		return ResidualGuard4HasBillingEvidence, "subscription has recorded payments, invoices, attempts, or billing evidence", nil
	}

	// Guard 5: Zero active entitlements / zero open obligations.
	if guards.HasActiveObligations || sub.PendingPriceID != nil || sub.DeletionScheduledAt != nil {
		return ResidualGuard5HasActiveObligations, "subscription has active product access or open obligations", nil
	}

	return ResidualGuardPassed, "", nil
}

// HydrateResidualFoundParams carries the provider schedule facts returned when
// Phase 3 probes a candidate and NMI actually holds the schedule (live or
// deleted tombstone).
type HydrateResidualFoundParams struct {
	MerchantID     uuid.UUID
	PSPID          uuid.UUID
	SubscriptionID uuid.UUID
	Live           bool
	StartedAt      *time.Time
	Advisory       bool
	Now            time.Time
}

// HydrateResidualSubscriptionFound stamps provider_read_at (and recovers
// started_at if supplied by NMI) when Phase 3 discovers that NMI actually holds
// the schedule either live or as a deleted tombstone. For live schedules it
// also queues a full requested read so normal reconciliation converges terms
// and status. Zero DB mutations occur when Advisory is true.
func HydrateResidualSubscriptionFound(ctx context.Context, d *db.DB, params HydrateResidualFoundParams) error {
	if params.Advisory {
		return nil
	}
	now := params.Now.UTC().Truncate(time.Second)
	return d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := d.NewWithPgxTx(tx)
		txq := txdb.Gen(ctx)
		if params.StartedAt != nil && !params.StartedAt.IsZero() {
			start := params.StartedAt.UTC()
			if now.IsZero() || !start.After(now) {
				if _, err := subscriptionlog.Write(mrrhistory.ForRestate(ctx), txq, params.MerchantID, []uuid.UUID{params.SubscriptionID}, subscriptionlog.By(ctx, ""), func(q *gen.Queries) ([]gen.BillingSubscription, error) {
					return q.RecoverSubscriptionStart(ctx, gen.RecoverSubscriptionStartParams{
						MerchantID: params.MerchantID,
						ID:         params.SubscriptionID,
						StartedAt:  start,
						Now:        now,
					})
				}); err != nil {
					return fmt.Errorf("recover start of residual subscription %s: %w", params.SubscriptionID, err)
				}
			}
		}
		stamped, err := subscriptionlog.Write(mrrhistory.ForRestate(ctx), txq, params.MerchantID, []uuid.UUID{params.SubscriptionID}, subscriptionlog.By(ctx, ""), func(q *gen.Queries) ([]gen.BillingSubscription, error) {
			return q.StampProviderRead(ctx, gen.StampProviderReadParams{
				MerchantID: params.MerchantID,
				ID:         params.SubscriptionID,
				ReadAt:     now,
			})
		})
		if err != nil {
			return fmt.Errorf("stamp provider read on residual subscription %s: %w", params.SubscriptionID, err)
		}
		status := string(models.StatusEnded)
		if len(stamped) > 0 {
			status = stamped[0].Status
		}
		if _, err := txq.ReadSubscriptionImportRecords(ctx, gen.ReadSubscriptionImportRecordsParams{
			MerchantID: params.MerchantID,
			ID:         params.SubscriptionID,
			Status:     status,
		}); err != nil {
			return fmt.Errorf("mark residual import record read %s: %w", params.SubscriptionID, err)
		}
		if err := mrrhistory.Restate(ctx, txq, params.MerchantID, []uuid.UUID{params.SubscriptionID}, now); err != nil {
			return fmt.Errorf("restate mrr for residual subscription %s: %w", params.SubscriptionID, err)
		}
		if params.Live {
			if err := QueuePSPReads(ctx, txdb, params.MerchantID, PSPReadRequested, []uuid.UUID{params.SubscriptionID}, now); err != nil && !errors.Is(err, db.ErrNoRiverProducer) {
				return fmt.Errorf("queue full read for live residual subscription %s: %w", params.SubscriptionID, err)
			}
		}
		return nil
	})
}
