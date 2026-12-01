package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/money/books"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// DestructiveRunKindApproval is an approval run's key in
// billing.maintenance_runs, the ledger `--prune` writes to: one approve call
// of proposals, or an enforcing pull pass.
const DestructiveRunKindApproval = "approval"

// supersededByReverseReason is stamped on every intent the reverse neutralises.
const supersededByReverseReason = "superseded by destructive-run reversal"

// OpenDestructiveRunParams is one approval run's header.
type OpenDestructiveRunParams struct {
	// PspID is set when the pass is account-bound; NULL means merchant-wide.
	PspID *uuid.UUID
	Kind  string
	Actor string
	// Coverage is the SnapshotCoverage absence proof that authorised the pass,
	// stored verbatim. A destructive run is only as trustworthy as its proof.
	Coverage any
	// ExpectedRows is the count the pass predicted before mutating anything.
	// For an operator prune this is a typed confirmation; for converge-enforce
	// it is the plan, and a finished run whose `affected` disagrees with it is
	// evidence that something wrote outside the plan.
	ExpectedRows int
	Note         string
}

// PGDestructiveRunRecorder is the production recorder.
type PGDestructiveRunRecorder struct{ DB *db.DB }

func (r *PGDestructiveRunRecorder) Open(ctx context.Context, params OpenDestructiveRunParams) (uuid.UUID, error) {
	mid, err := requireMerchantUUID(ctx)
	if err != nil {
		return uuid.Nil, err
	}
	var coverage []byte
	if params.Coverage != nil {
		if coverage, err = json.Marshal(params.Coverage); err != nil {
			return uuid.Nil, fmt.Errorf("marshal coverage proof: %w", err)
		}
	}
	actor := params.Actor
	if actor == "" {
		actor = "unknown"
	}
	runID := uuidutil.NewV7()
	expected := int64(params.ExpectedRows)
	var note *string
	if params.Note != "" {
		note = &params.Note
	}
	if _, err := r.DB.Gen(ctx).CreateDestructiveRun(ctx, gen.CreateDestructiveRunParams{
		ID: runID, MerchantID: mid, PspID: params.PspID, Kind: params.Kind,
		Actor: actor, Coverage: coverage, ExpectedRows: &expected, Note: note,
	}); err != nil {
		return uuid.Nil, fmt.Errorf("open destructive run: %w", err)
	}
	return runID, nil
}

func (r *PGDestructiveRunRecorder) CaptureSubscription(ctx context.Context, runID, subscriptionID uuid.UUID) (time.Time, error) {
	mid, err := requireMerchantUUID(ctx)
	if err != nil {
		return time.Time{}, err
	}
	now := time.Now().UTC()
	q := r.DB.Gen(ctx)
	if _, err := q.CaptureSubscriptionBeforeImage(ctx, gen.CaptureSubscriptionBeforeImageParams{
		RunID: runID, MerchantID: mid, SubscriptionID: subscriptionID, Now: now,
	}); err != nil {
		return time.Time{}, fmt.Errorf("capture subscription before-image %s: %w", subscriptionID, err)
	}
	if _, err := q.CaptureSubscriptionAccessBeforeImages(ctx, gen.CaptureSubscriptionAccessBeforeImagesParams{
		RunID: runID, MerchantID: mid, SubscriptionID: subscriptionID, Now: now,
	}); err != nil {
		return time.Time{}, fmt.Errorf("capture entitlement before-images for %s: %w", subscriptionID, err)
	}
	return now, nil
}

func (r *PGDestructiveRunRecorder) Seal(ctx context.Context, runID, subscriptionID uuid.UUID, since time.Time) (int, error) {
	mid, err := requireMerchantUUID(ctx)
	if err != nil {
		return 0, err
	}
	if _, err := r.DB.Gen(ctx).StampSubscriptionAfterImage(ctx, gen.StampSubscriptionAfterImageParams{
		MerchantID: mid, RunID: runID, SubscriptionID: subscriptionID,
	}); err != nil {
		return 0, fmt.Errorf("seal subscription after-image %s: %w", subscriptionID, err)
	}
	n, err := r.DB.Gen(ctx).StampProviderIntentsForRun(ctx, gen.StampProviderIntentsForRunParams{
		RunID: runID, MerchantID: mid, SubscriptionID: subscriptionID, Since: since,
	})
	if err != nil {
		return 0, fmt.Errorf("stamp intents for %s: %w", subscriptionID, err)
	}
	return int(n), nil
}

func (r *PGDestructiveRunRecorder) Finish(ctx context.Context, runID uuid.UUID, status string, affected map[string]int) error {
	mid, err := requireMerchantUUID(ctx)
	if err != nil {
		return err
	}
	payload, _ := json.Marshal(affected)
	if _, err := r.DB.Gen(ctx).FinishDestructiveRun(ctx, gen.FinishDestructiveRunParams{
		MerchantID: mid, ID: runID, Status: status, Now: time.Now().UTC(), Affected: payload,
	}); err != nil {
		return fmt.Errorf("close destructive run %s: %w", runID, err)
	}
	return nil
}

// IntentDivergence is one provider write a reversed run had queued, and what
// became of it.
type IntentDivergence struct {
	IntentID       uuid.UUID  `json:"intent_id"`
	IntentType     string     `json:"intent_type"`
	Rail           string     `json:"rail"`
	SubscriptionID *uuid.UUID `json:"subscription_id,omitempty"`
	Status         string     `json:"status"`
	ExecutedAt     *time.Time `json:"executed_at,omitempty"`
	// Consequence spells out, per intent type, what the provider side now looks
	// like. Only set for irreversible/ambiguous rows.
	Consequence string `json:"consequence,omitempty"`
}

// ConvergeRollbackResult is the reverse's report, explicit about what it could
// not undo: an intent that already fired is divergence, never counted as undone.
type ConvergeRollbackResult struct {
	RunID uuid.UUID `json:"run_id"`
	// SubscriptionsRestored is how many rows were re-asserted from before-images.
	SubscriptionsRestored int64 `json:"subscriptions_restored"`
	// SubscriptionsChanged were moved after the run (a renewal, cancel or
	// payment) and keep that state; their images stay unrestored for review.
	SubscriptionsChanged int64 `json:"subscriptions_changed"`
	// AccessCaptured is how many product-access windows the run closed.
	AccessCaptured int64 `json:"access_captured"`
	// AccessInvalidated is how many of those the reverse soft-deleted so
	// Converge REBUILDS them from the grant log. Class D is invalidated and
	// re-derived, never restored — a restored effect can silently disagree with
	// its grant, a re-derived one cannot.
	AccessInvalidated int64 `json:"access_invalidated"`
	// IntentsSuperseded is the unfired provider writes this reverse neutralised.
	IntentsSuperseded int `json:"intents_superseded"`
	// IntentsIrreversible already reached the provider. Operator work.
	IntentsIrreversible []IntentDivergence `json:"intents_irreversible,omitempty"`
	// IntentsAmbiguous were in flight or awaiting verification: they MAY have
	// reached the provider. Treated as irreversible until the verifier resolves.
	IntentsAmbiguous []IntentDivergence `json:"intents_ambiguous,omitempty"`
	// EnforcementDisarmed records that the merchant's destructive actions were
	// disarmed, so the next pull runs advisory.
	EnforcementDisarmed bool `json:"enforcement_disarmed"`
	// Recomputed records that the derive plane re-ran and rebuilt the
	// invalidated grant effects. False means access for the restored
	// subscriptions is still DOWN and `Converge` must be run now.
	Recomputed bool `json:"recomputed"`
}

// Recomputer re-derives grant effects after a reversal. It exists as a callback
// because `converge` imports `reconcile`, not the other way round — and because
// the ordering is load-bearing: invalidation happens inside the reversal's
// transaction, recomputation strictly after it commits.
//
// Passing nil is allowed and leaves the restored subscriptions WITHOUT access
// until a Converge runs. Callers that can wire it should.
type Recomputer func(ctx context.Context) error

// Complete reports whether the reversal restored everything it touched — i.e.
// nothing reached the provider before the reverse got there.
func (r ConvergeRollbackResult) Complete() bool {
	return len(r.IntentsIrreversible) == 0 && len(r.IntentsAmbiguous) == 0
}

// RollbackApprovalRun reverses one approval run, in this order:
//
//  1. Quiesce: clear the merchant's first-enforce arming and trip its
//     destructive stop, so nothing re-cancels what is being restored and no
//     new intent claim starts.
//  2. Supersede the unfired intents before any row is restored: the intent
//     runner may claim a queued NMI vault delete at any moment, and winning
//     that race is what makes recovery complete rather than partial.
//  3. Restore the stamped rows from their before-images (Class A untouched,
//     Class D not restored).
//  4. Report, including what could not be undone.
//
// Steps 2-3 share one transaction: superseding without restoring would leave
// the operator worse off. A rollback is not a complete operation (`rollback →
// pull → converge` is); entitlements come back through Converge from the
// append-only grant log, never restored here. Must run merchant-scoped.
func RollbackApprovalRun(ctx context.Context, database *db.DB, runID uuid.UUID, actor string, recompute Recomputer) (ConvergeRollbackResult, error) {
	res := ConvergeRollbackResult{RunID: runID}
	mid, err := requireMerchantUUID(ctx)
	if err != nil {
		return res, err
	}
	if actor == "" {
		actor = "unknown"
	}

	run, err := database.Gen(ctx).GetDestructiveRun(ctx, gen.GetDestructiveRunParams{MerchantID: mid, ID: runID})
	if err != nil {
		if isNoRows(err) {
			return res, fmt.Errorf("destructive run %s not found for this merchant", runID)
		}
		return res, fmt.Errorf("load destructive run %s: %w", runID, err)
	}
	if run.Kind != DestructiveRunKindApproval {
		return res, fmt.Errorf("destructive run %s is kind %q, not %q", runID, run.Kind, DestructiveRunKindApproval)
	}
	if run.Status == "reversed" {
		return res, fmt.Errorf("destructive run %s was already reversed", runID)
	}

	// --- step 1: quiesce -------------------------------------------------------
	// Outside the transaction on purpose: the stop must be visible to the intent
	// runner's own connection IMMEDIATELY, not at our commit.
	reason := fmt.Sprintf("reversing destructive run %s", runID)
	disarmed := false
	now := time.Now().UTC()
	if _, _, err := controls.Apply(ctx, database, billing.MerchantID(mid), controls.Change{DestructiveArmed: &disarmed}, actor, reason, now); err != nil {
		return res, fmt.Errorf("quiesce merchant before reversal: %w", err)
	}
	res.EnforcementDisarmed = true

	var manifest []gen.ListProviderIntentsForRunRow
	if err := database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		tq := gen.New(tx)
		now := time.Now().UTC()

		// --- step 2: supersede the unfired intents, FIRST ---------------------
		superseded, e := tq.SupersedeUnfiredProviderIntentsForRun(ctx, gen.SupersedeUnfiredProviderIntentsForRunParams{
			MerchantID: mid, RunID: runID, Reason: supersededByReverseReason,
		})
		if e != nil {
			return fmt.Errorf("supersede unfired intents: %w", e)
		}
		res.IntentsSuperseded = len(superseded)

		// --- step 3: restore ---------------------------------------------------
		// What the restore moves in MRR is a correction, not business.
		if e = db.SetMRRCause(ctx, tq, db.MRRCauseUndo); e != nil {
			return fmt.Errorf("name the restore's MRR cause: %w", e)
		}
		ids, e := tq.ListRestorableSubscriptionIDs(ctx, gen.ListRestorableSubscriptionIDsParams{MerchantID: mid, RunID: runID})
		if e != nil {
			return fmt.Errorf("list subscriptions to restore from before-images: %w", e)
		}
		undo := subscriptionlog.By(ctx, "")
		undo.Undo = true
		restored, e := subscriptionlog.Write(ctx, tq, mid, ids, undo, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
			return q.RestoreSubscriptionsFromBeforeImages(ctx, gen.RestoreSubscriptionsFromBeforeImagesParams{MerchantID: mid, RunID: runID, Now: now, Ids: ids})
		})
		if e != nil {
			return fmt.Errorf("restore subscriptions from before-images: %w", e)
		}
		res.SubscriptionsRestored = int64(len(restored))
		counts, e := tq.CountBeforeImagesForRun(ctx, gen.CountBeforeImagesForRunParams{MerchantID: mid, RunID: runID})
		if e != nil {
			return fmt.Errorf("count before-images: %w", e)
		}
		res.SubscriptionsChanged, res.AccessCaptured = counts.SubscriptionsUnrestored, counts.ProductAccess
		// Class D: invalidate, do not restore. The follow-up Converge rebuilds
		// each window from the grant that justifies it.
		invalidated, e := tq.InvalidateAccessFromBeforeImages(ctx, gen.InvalidateAccessFromBeforeImagesParams{
			MerchantID: mid, RunID: runID, Now: now,
		})
		if e != nil {
			return fmt.Errorf("invalidate derived entitlements: %w", e)
		}
		res.AccessInvalidated = int64(len(invalidated))
		if e := books.SyncAccessEnds(ctx, tq, mid, invalidated); e != nil {
			return e
		}

		// The manifest is read INSIDE the transaction, after the supersede, so
		// every status in it is final with respect to this reversal.
		if manifest, e = tq.ListProviderIntentsForRun(ctx, gen.ListProviderIntentsForRunParams{MerchantID: mid, RunID: runID}); e != nil {
			return fmt.Errorf("read intent divergence manifest: %w", e)
		}
		if _, e = tq.MarkDestructiveRunReversed(ctx, gen.MarkDestructiveRunReversedParams{
			MerchantID: mid, ID: runID, Now: now, ReversedBy: actor,
		}); e != nil {
			return fmt.Errorf("mark run reversed: %w", e)
		}
		return nil
	}); err != nil {
		return ConvergeRollbackResult{RunID: runID, EnforcementDisarmed: res.EnforcementDisarmed}, err
	}

	// --- step 3b: re-derive ----------------------------------------------------
	// Strictly after the commit: Converge reads the restored rows. Until it
	// runs, the invalidated access windows are gone — which is why a nil
	// Recomputer is reported loudly rather than passed over.
	if recompute != nil {
		if rerr := recompute(ctx); rerr != nil {
			return res, fmt.Errorf("rows restored and intents superseded, but re-derivation failed — access for the restored subscriptions stays down until Converge runs (`openrails converge` runs it): %w", rerr)
		}
		res.Recomputed = true
	} else {
		database.Log.WarnContext(ctx, "destructive-run reversal did not re-derive: the restored subscriptions have no access until Converge runs", "run_id", runID)
	}

	// --- step 4: report --------------------------------------------------------
	for i := range manifest {
		m := &manifest[i]
		d := IntentDivergence{
			IntentID: m.ID, IntentType: m.IntentType, Rail: m.Rail,
			SubscriptionID: m.SubscriptionID, Status: m.Status, ExecutedAt: m.ExecutedAt,
		}
		switch m.Status {
		case "succeeded":
			d.Consequence = irreversibleConsequence(m.IntentType)
			res.IntentsIrreversible = append(res.IntentsIrreversible, d)
		case "in_flight", "unknown_needs_verify":
			d.Consequence = "may already have reached the provider (" + irreversibleConsequence(m.IntentType) + "); the verifier resolves it — treat as irreversible until it does"
			res.IntentsAmbiguous = append(res.IntentsAmbiguous, d)
		}
	}
	if !res.Complete() {
		database.Log.ErrorContext(ctx, "destructive-run reversal is INCOMPLETE: provider writes escaped before the reverse reached them", "run_id", runID, "irreversible", len(res.IntentsIrreversible), "ambiguous", len(res.IntentsAmbiguous))
	}
	return res, nil
}

func requireMerchantUUID(ctx context.Context) (uuid.UUID, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return uuid.Nil, err
	}
	return mid.UUID(), nil
}

func isNoRows(err error) bool { return errors.Is(err, pgx.ErrNoRows) }

// irreversibleConsequence names, per intent type, the provider-side fact a
// fired intent created, so the operator knows what work they now own.
func irreversibleConsequence(intentType string) string {
	switch intentType {
	case "nmi_delete_subscription":
		return "the NMI recurring subscription and its vault entry are deleted at the gateway; the stored card is gone and the customer must re-enter one to resubscribe"
	default:
		return "the provider write was executed and cannot be recalled; verify the provider's current state before acting"
	}
}
