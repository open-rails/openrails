package intents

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
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/history"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// CancelFilter names the intents an operator cancels: any of ids, a type, an
// origin reason and a rail, combined. It names at least one of the first
// three.
type CancelFilter struct {
	IDs          []uuid.UUID
	Type         string
	OriginReason string
	Rail         string
}

// CancelRequest is one operator's cancel. By names the operator when the
// context carries no staff identity (the CLI); DryRun writes nothing.
type CancelRequest struct {
	Filter CancelFilter
	By     string
	Reason string
	DryRun bool
}

// CancelResult is what a cancel did: the intents it canceled (with their
// status before), and the matching live ones it left because they may be
// executing or reached their provider.
type CancelResult struct {
	Canceled []CanceledIntent
	Skipped  []gen.BillingProviderIntent
}

// CanceledIntent is one canceled intent, as it now is, with its status before.
type CanceledIntent struct {
	Intent gen.BillingProviderIntent
	Was    string
}

// cancelBatch is how many intents one cancel transaction takes.
const cancelBatch = 500

// Cancel supersedes the merchant's intents the filter names that are not
// executing and never reached their provider, each with an operations-history
// entry naming who and why. An intent in flight, unknown or past a submission
// fence is left and reported. A destructive action whose last live effect it
// cancels finishes with what its other effects did. A later producer of the
// same intent may queue it again.
func (s *Store) Cancel(ctx context.Context, req CancelRequest) (CancelResult, error) {
	var out CancelResult
	mid, err := merchant.Require(ctx)
	if err != nil {
		return out, err
	}
	f := req.Filter
	f.Type, f.OriginReason, f.Rail = strings.TrimSpace(f.Type), strings.TrimSpace(f.OriginReason), strings.ToLower(strings.TrimSpace(f.Rail))
	if len(f.IDs) == 0 {
		f.IDs = nil // no id filter, not an empty one
	}
	if len(f.IDs) == 0 && f.Type == "" && f.OriginReason == "" {
		return out, apperr.Invalidf("a cancel names intent ids, a type or an origin reason")
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" || len(reason) > 1024 {
		return out, apperr.Invalidf("a cancel needs its reason (at most 1024 bytes)")
	}
	p := history.ProvenanceAt(ctx, time.Time{})
	if by := strings.TrimSpace(req.By); by != "" {
		p.Actor = history.Staff(by)
	}
	if p.Actor == billing.LogActorSystem {
		return out, apperr.Invalidf("a cancel names who cancels")
	}
	p.Reason = reason
	note := "canceled by " + strings.TrimPrefix(string(p.Actor), "staff:") + ": " + reason
	after := uuid.Nil
	for {
		page, err := s.db.Gen(ctx).ListProviderIntentsForCancel(ctx, gen.ListProviderIntentsForCancelParams{
			MerchantID: mid.UUID(), Ids: f.IDs, IntentType: textOrNil(f.Type), OriginReason: textOrNil(f.OriginReason),
			Rail: textOrNil(f.Rail), AfterID: after, RowLimit: cancelBatch,
		})
		if err != nil {
			return out, fmt.Errorf("intents: list for cancel: %w", err)
		}
		if len(page) == 0 {
			return out, nil
		}
		after = page[len(page)-1].ID
		was := make(map[uuid.UUID]string, len(page))
		var ids []uuid.UUID
		for _, row := range page {
			if Cancelable(row) {
				was[row.ID] = row.Status
				ids = append(ids, row.ID)
			} else {
				out.Skipped = append(out.Skipped, row)
			}
		}
		if req.DryRun {
			for _, row := range page {
				if _, ok := was[row.ID]; ok {
					out.Canceled = append(out.Canceled, CanceledIntent{Intent: row, Was: row.Status})
				}
			}
		} else if len(ids) > 0 {
			canceled, err := s.cancelPage(ctx, mid.UUID(), ids, note, p)
			if err != nil {
				return out, err
			}
			got := map[uuid.UUID]bool{}
			for _, row := range canceled {
				got[row.ID] = true
				out.Canceled = append(out.Canceled, CanceledIntent{Intent: row, Was: was[row.ID]})
			}
			// One its executor claimed meanwhile is left to it.
			for _, row := range page {
				if _, ok := was[row.ID]; ok && !got[row.ID] {
					out.Skipped = append(out.Skipped, row)
				}
			}
		}
		if len(page) < cancelBatch {
			return out, nil
		}
	}
}

// Cancelable reports an intent an operator may cancel: waiting, never past a
// submission fence, never a collection.
func Cancelable(in gen.BillingProviderIntent) bool {
	if in.Status != StatusPending && in.Status != StatusFailedRetryable || in.IntentType == subscriptions.TypeSubscriptionCollection {
		return false
	}
	var evidence map[string]json.RawMessage
	if len(in.ResultEvidence) > 0 && json.Unmarshal(in.ResultEvidence, &evidence) != nil {
		return false
	}
	for _, fence := range []string{"initial_submitted", "sale_submitted", "submitted_at"} {
		if _, ok := evidence[fence]; ok {
			return false
		}
	}
	return true
}

// cancelPage cancels ids in one transaction with their history entries and
// the destructive actions they end.
func (s *Store) cancelPage(ctx context.Context, mid uuid.UUID, ids []uuid.UUID, note string, p history.Provenance) ([]gen.BillingProviderIntent, error) {
	var canceled []gen.BillingProviderIntent
	err := s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		rows, err := q.CancelProviderIntents(ctx, gen.CancelProviderIntentsParams{Reason: note, MerchantID: mid, Ids: ids})
		if err != nil {
			return fmt.Errorf("intents: cancel: %w", err)
		}
		actions := map[uuid.UUID]bool{}
		for _, row := range rows {
			entry := p
			entry.OperationID = &row.ID
			payload := history.Operation{Version: history.Version, Kind: row.IntentType, Attempt: row.Attempts, Origin: row.Origin,
				Executor: "operator", IdempotencyKey: row.IdempotencyKey, Reason: scrubOperationString(note)}
			payload, actor, err := payload.Fit(entry.Actor)
			if err != nil {
				return fmt.Errorf("intents: cancel entry: %w", err)
			}
			entry.Actor = actor
			if err := history.Record(ctx, q, history.OperationLog, mid, entry, history.Entry{
				ObjectType: history.ObjectProviderIntent, ObjectID: row.ID.String(), Action: billing.LogAction(OperationCanceled), Changes: payload,
				Address: &history.Address{Rail: row.Rail, PSPID: row.PspID, CustodianID: row.CustodianID, SubscriptionID: row.SubscriptionID},
			}); err != nil {
				return err
			}
			if row.DestructiveActionID != nil {
				actions[*row.DestructiveActionID] = true
			}
			// A canceled NMI delete leaves its subscription's end a claim:
			// a read of the schedule settles it, as an import's does.
			if row.IntentType == TypeNMIDeleteSubscription && row.SubscriptionID != nil {
				if _, err := q.ClaimEndOfCanceledStop(ctx, gen.ClaimEndOfCanceledStopParams{MerchantID: mid, SubscriptionID: *row.SubscriptionID}); err != nil {
					return fmt.Errorf("intents: claim the end of %s: %w", *row.SubscriptionID, err)
				}
			}
		}
		for action := range actions {
			if err := finishCanceledAction(ctx, tx, mid, action); err != nil {
				return err
			}
		}
		canceled = rows
		return nil
	})
	return canceled, err
}

// finishCanceledAction finishes an admitted action none of whose effects is
// still live: succeeded when one reached its provider, else with no effect.
func finishCanceledAction(ctx context.Context, tx pgx.Tx, mid, action uuid.UUID) error {
	state, err := gen.New(tx).DestructiveActionProviderState(ctx, gen.DestructiveActionProviderStateParams{MerchantID: mid, ID: action})
	if err != nil || state.Pending {
		return err
	}
	admissions := destructive.AdmissionsFromContext(ctx)
	if admissions == nil {
		return errors.New("intents: a canceled admitted effect needs the destructive admissions")
	}
	outcome := destructive.OutcomeNoEffect
	if state.Succeeded {
		outcome = destructive.OutcomeSucceeded
	}
	err = admissions.FinishTx(ctx, tx, mid, action, outcome, "canceled")
	if errors.Is(err, destructive.ErrActionFinal) {
		return nil
	}
	return err
}

// View is an intent on the wire.
func View(in gen.BillingProviderIntent) billing.ProviderIntent {
	v := billing.ProviderIntent{ID: billing.ProviderIntentID(in.ID), Type: in.IntentType, Rail: billing.Rail(in.Rail),
		Status: billing.ProviderIntentStatus(in.Status), Origin: billing.ProviderIntentOrigin(in.Origin),
		OriginReason: in.OriginReason, LastFailureReason: in.LastFailureReason, CreatedAt: in.CreatedAt.UTC()}
	if in.PspID != nil {
		psp := billing.PSPID(*in.PspID)
		v.PSPID = &psp
	}
	if in.SubscriptionID != nil {
		sub := billing.SubscriptionID(*in.SubscriptionID)
		v.SubscriptionID = &sub
	}
	return v
}

// View is a cancel's result on the wire.
func (r CancelResult) View(dryRun bool) billing.ProviderIntentCancelResult {
	out := billing.ProviderIntentCancelResult{Canceled: []billing.CanceledProviderIntent{}, Skipped: []billing.ProviderIntent{}, DryRun: dryRun}
	for _, c := range r.Canceled {
		out.Canceled = append(out.Canceled, billing.CanceledProviderIntent{ProviderIntent: View(c.Intent), WasStatus: billing.ProviderIntentStatus(c.Was)})
	}
	for _, s := range r.Skipped {
		out.Skipped = append(out.Skipped, View(s))
	}
	return out
}
