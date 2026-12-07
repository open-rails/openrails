package nmi

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/transient"
)

const (
	// nmiResidualSweepBatchSize bounds how many residual candidate
	// subscriptions one Phase 3 step probes before handing off its cursor to
	// the next River job turn.
	nmiResidualSweepBatchSize = 100

	// nmiResidualSweepConcurrency bounds concurrent GET /v5/subscriptions/{id}
	// tombstone probes per wave so NMI rate limits and pacer slots are honored.
	nmiResidualSweepConcurrency = 8
)

// StepResidualSweep executes one bounded Phase 3 post-history residual sweep
// step for an NMI PSP: it loads legacy book-imported canceled NMI
// subscriptions with provider_read_at IS NULL and zero recorded billing
// evidence, probes NMI in bounded concurrent waves, hydrates real schedules
// (live or deleted tombstones), and evaluates the strict 6-point certainty
// guard on definitive 404 (E_RESOURCE_NOT_FOUND / E_NOT_FOUND) responses.
func StepResidualSweep(ctx context.Context, d *db.DB, client *nmiint.NMIClient, req reconcile.ResidualSweepRequest) (reconcile.ResidualSweepResult, error) {
	return stepResidualSweepBatch(ctx, d, client, req, nmiResidualSweepBatchSize, nmiResidualSweepConcurrency)
}

type residualProbeOutcome struct {
	rec   nmiint.V5Subscription
	state nmiint.SubscriptionProbeState
	err   error
}

// isCollateralWaveCancel reports whether err came from cancelWave() canceling
// a sibling goroutine while the parent ctx is still live. NMI's pacer wraps
// waveCtx cancellation as errors.Join(ErrRateLimited, context.Canceled), which
// must not masquerade as a real provider 429 or mask the triggering wave error.
func isCollateralWaveCancel(ctx context.Context, err error) bool {
	return err != nil && ctx.Err() == nil && errors.Is(err, context.Canceled)
}

// isWaveAbortTransient reports whether err represents a provider outage,
// network failure, or timeout that should halt the current wave without
// advancing LastID so River retries from the last cleanly completed wave.
func isWaveAbortTransient(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil || isCollateralWaveCancel(ctx, err) {
		return false
	}
	return transient.Is(err) || errors.Is(err, context.DeadlineExceeded)
}

func stepResidualSweepBatch(ctx context.Context, d *db.DB, client *nmiint.NMIClient, req reconcile.ResidualSweepRequest, batchSize, concurrency int) (reconcile.ResidualSweepResult, error) {
	var res reconcile.ResidualSweepResult
	if client == nil || d == nil {
		return res, nil
	}
	if batchSize <= 0 {
		batchSize = nmiResidualSweepBatchSize
	}
	if concurrency <= 0 {
		concurrency = nmiResidualSweepConcurrency
	}
	now := req.Now.UTC().Truncate(time.Second)
	mctx := merchant.WithID(ctx, billing.MerchantID(req.MerchantID))

	candidates, err := d.Gen(mctx).ListResidualSweepCandidates(mctx, gen.ListResidualSweepCandidatesParams{
		MerchantID: req.MerchantID,
		PspID:      req.PSPID,
		Now:        now,
		AfterID:    req.AfterID,
		RowLimit:   int32(batchSize + 1),
	})
	if err != nil {
		return res, fmt.Errorf("nmi residual sweep: list candidates: %w", err)
	}
	if len(candidates) == 0 {
		return res, nil
	}
	hasMore := false
	if len(candidates) > batchSize {
		hasMore = true
		candidates = candidates[:batchSize]
	}
	res.Batches = 1
	res.LastID = req.AfterID

	for start := 0; start < len(candidates); start += concurrency {
		if err := ctx.Err(); err != nil {
			if res.LastID != uuid.Nil && res.LastID != req.AfterID {
				res.HasMore = true
			}
			return res, err
		}
		wave := candidates[start:min(start+concurrency, len(candidates))]
		outcomes := make([]residualProbeOutcome, len(wave))

		waveCtx, cancelWave := context.WithCancel(ctx)
		var wg sync.WaitGroup
		for i, cand := range wave {
			wg.Add(1)
			go func(idx int, railSubID string) {
				defer wg.Done()
				rec, state, probeErr := client.ProbeSubscriptionState(nmiint.Bulk(waveCtx), railSubID)
				outcomes[idx] = residualProbeOutcome{rec: rec, state: state, err: probeErr}
				if probeErr != nil && !isCollateralWaveCancel(ctx, probeErr) {
					if reconcile.IsCredentialsRefused(probeErr) ||
						errors.Is(probeErr, nmiint.ErrRateLimited) ||
						isWaveAbortTransient(ctx, probeErr) {
						cancelWave()
					} else if _, backoff := reconcile.BackoffUntil(probeErr); backoff {
						cancelWave()
					}
				}
			}(i, strings.TrimSpace(cand.RailSubscriptionID))
		}
		wg.Wait()
		cancelWave()

		// Check abort conditions across the wave BEFORE applying any write in
		// the wave so credentials refusal, pacing backoff, or 5xx/network
		// outages never mutate a partial wave or advance LastID past it.
		// Ignore collateral context.Canceled errors produced by cancelWave().
		for _, o := range outcomes {
			if o.err != nil && !isCollateralWaveCancel(ctx, o.err) && reconcile.IsCredentialsRefused(o.err) {
				return res, fmt.Errorf("nmi residual sweep: %w", o.err)
			}
		}
		for _, o := range outcomes {
			if o.err != nil && !isCollateralWaveCancel(ctx, o.err) {
				if _, backoff := reconcile.BackoffUntil(o.err); backoff {
					if res.LastID != uuid.Nil && res.LastID != req.AfterID {
						res.HasMore = true
					}
					return res, fmt.Errorf("nmi residual sweep: %w", o.err)
				}
				if errors.Is(o.err, nmiint.ErrRateLimited) {
					if res.LastID != uuid.Nil && res.LastID != req.AfterID {
						res.HasMore = true
					}
					return res, fmt.Errorf("nmi residual sweep: %w", &nmiint.Backoff{
						Until: now.Add(30 * time.Second),
						Cause: o.err.Error(),
					})
				}
			}
		}
		for _, o := range outcomes {
			if o.err != nil && isWaveAbortTransient(ctx, o.err) {
				if res.LastID != uuid.Nil && res.LastID != req.AfterID {
					res.HasMore = true
				}
				return res, fmt.Errorf("nmi residual sweep: %w", o.err)
			}
		}
		if err := ctx.Err(); err != nil {
			if res.LastID != uuid.Nil && res.LastID != req.AfterID {
				res.HasMore = true
			}
			return res, err
		}

		for i, cand := range wave {
			o := outcomes[i]
			res.Probed++
			if o.err != nil {
				res.ProbeErrors++
				if d.Log != nil {
					d.Log.WarnContext(ctx, "psp residual sweep: NMI schedule probe failed; preserving subscription",
						"psp_id", req.PSPID, "subscription_id", cand.ID, "rail_subscription_id", cand.RailSubscriptionID, logx.Err(o.err))
				}
				continue
			}
			switch o.state {
			case nmiint.SubscriptionStateLive, nmiint.SubscriptionStateTombstone:
				// NMI holds this schedule (live or historical deletion tombstone).
				live := o.state == nmiint.SubscriptionStateLive
				if live {
					res.FoundLive++
				} else {
					res.FoundTombstone++
				}
				startedAt := nmiTerms(o.rec, live, now).StartedAt
				if err := reconcile.HydrateResidualSubscriptionFound(mctx, d, reconcile.HydrateResidualFoundParams{
					MerchantID:     req.MerchantID,
					PSPID:          req.PSPID,
					SubscriptionID: cand.ID,
					Live:           live,
					StartedAt:      startedAt,
					Advisory:       req.Advisory,
					Now:            now,
				}); err != nil {
					if res.LastID != uuid.Nil && res.LastID != req.AfterID {
						res.HasMore = true
					}
					return res, err
				}
			case nmiint.SubscriptionStateNotFound:
				// Definitive 404 (E_RESOURCE_NOT_FOUND / E_NOT_FOUND -> ErrV5Missing).
				res.NotFound++
				outcome, err := reconcile.SoftDeleteBogusImportedStub(mctx, d, reconcile.SoftDeleteBogusStubParams{
					MerchantID:        req.MerchantID,
					PSPID:             req.PSPID,
					SubscriptionID:    cand.ID,
					ConfirmedNotFound: true,
					ReadinessVerified: req.ReadinessVerified,
					BreakerVerified:   req.BreakerVerified,
					PSPActive:         req.PSPActive,
					Advisory:          req.Advisory,
					Now:               now,
				})
				if err != nil {
					if res.LastID != uuid.Nil && res.LastID != req.AfterID {
						res.HasMore = true
					}
					return res, err
				}
				if outcome.SoftDeleted {
					res.SoftDeleted++
					res.SoftDeletedIDs = append(res.SoftDeletedIDs, cand.ID)
					continue
				}
				if outcome.WouldDelete {
					res.WouldSoftDelete++
				}
				switch outcome.Guard {
				case reconcile.ResidualGuard1NotImported:
					res.SkippedGuard1++
				case reconcile.ResidualGuard2NotCanceledPastEnded:
					res.SkippedGuard2++
				case reconcile.ResidualGuard3NotDefinitiveAbsence:
					res.SkippedGuard3++
				case reconcile.ResidualGuard4HasBillingEvidence:
					res.SkippedGuard4++
				case reconcile.ResidualGuard5HasActiveObligations:
					res.SkippedGuard5++
				case reconcile.ResidualGuard6NotArmedOrAdvisory:
					res.SkippedGuard6++
				}
			default:
				res.ProbeErrors++
				if d.Log != nil {
					d.Log.WarnContext(ctx, "psp residual sweep: NMI schedule probe returned unknown state; preserving subscription",
						"psp_id", req.PSPID, "subscription_id", cand.ID, "rail_subscription_id", cand.RailSubscriptionID)
				}
			}
		}
		res.LastID = wave[len(wave)-1].ID
	}

	res.HasMore = hasMore
	if d.Log != nil {
		d.Log.InfoContext(ctx, "psp residual sweep: NMI step",
			"psp_id", req.PSPID, "probed", res.Probed,
			"found_live", res.FoundLive, "found_tombstone", res.FoundTombstone,
			"not_found", res.NotFound, "soft_deleted", res.SoftDeleted,
			"would_soft_delete", res.WouldSoftDelete, "probe_errors", res.ProbeErrors,
			"has_more", res.HasMore, "advisory", req.Advisory)
	}
	return res, nil
}
