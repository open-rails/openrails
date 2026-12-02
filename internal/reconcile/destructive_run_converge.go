package reconcile

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// DestructiveRunKindApproval is an approval run's key in
// billing.maintenance_runs, the ledger `--prune` writes to: one approve call
// of proposals, or an enforcing pull pass.
const DestructiveRunKindApproval = "approval"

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

func (r *PGDestructiveRunRecorder) RecordProviderIntents(ctx context.Context, runID, subscriptionID uuid.UUID, since time.Time) (int, error) {
	mid, err := requireMerchantUUID(ctx)
	if err != nil {
		return 0, err
	}
	n, err := r.DB.Gen(ctx).StampProviderIntentsForRun(ctx, gen.StampProviderIntentsForRunParams{
		RunID: runID, MerchantID: mid, SubscriptionID: subscriptionID, Since: since,
	})
	if err != nil {
		return 0, fmt.Errorf("stamp intents for %s: %w", subscriptionID, err)
	}
	return int(n), nil
}

// ProviderIntentStart reads the database clock that stamps queued intents.
func (r *PGDestructiveRunRecorder) ProviderIntentStart(ctx context.Context) (time.Time, error) {
	return r.DB.Gen(ctx).ConvergeObservedFrom(ctx)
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

func requireMerchantUUID(ctx context.Context) (uuid.UUID, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return uuid.Nil, err
	}
	return mid.UUID(), nil
}
