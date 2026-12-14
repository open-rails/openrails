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
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/history"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/solana/solanasubs"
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
	Skipped  []gen.BillingAction
}

// CanceledIntent is one canceled intent, as it now is, with its status before.
type CanceledIntent struct {
	Intent gen.BillingAction
	Was    string
}

// cancelBatch is how many intents one cancel transaction takes.
const cancelBatch = 500

// Cancel supersedes the merchant's intents the filter names that are not
// executing and never reached their provider, each recording who canceled it
// and why (canceled_*, which a revive keeps, and its reason); a refund's
// reservation is released. An intent in flight, unknown, past a fence or a
// collection is left and reported. A
// destructive action whose last live effect it cancels finishes with what its
// other effects did. A later producer of the same intent may queue it again.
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
	canceler := history.ProvenanceAt(ctx, time.Time{}).Actor
	if by := strings.TrimSpace(req.By); by != "" {
		canceler = history.Staff(by)
	}
	if canceler == billing.LogActorSystem {
		return out, apperr.Invalidf("a cancel names who cancels")
	}
	note := "canceled by " + strings.TrimPrefix(string(canceler), "staff:") + ": " + reason
	after := uuid.Nil
	for {
		page, err := s.db.Gen(ctx).ListActionsForCancel(ctx, gen.ListActionsForCancelParams{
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
			canceled, err := s.cancelPage(ctx, mid.UUID(), ids, note, canceler, reason)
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

// cancelFences are the marks an intent type writes before its provider call:
// one carrying any may have reached its provider.
var cancelFences = []string{
	"initial_submitted", "sale_submitted", "submitted_at", // collections, memberships, rebills
	refundSentKey, confirmationSubmitted, pushSentKey,
	"proration", "schedule_update", // an NMI upgrade's steps
	"update", "schedule", "phases", // a Stripe tier change's steps
}

// Cancelable reports an action an operator may cancel: waiting, never past a
// fence, never a collection (a renewal's, or one bound to an invoice), and
// never a Solana plan change the wallet's transaction may still settle.
func Cancelable(in gen.BillingAction) bool {
	if in.Status != StatusPending && in.Status != StatusFailedRetryable {
		return false
	}
	switch in.IntentType {
	case subscriptions.TypeSubscriptionCollection, TypeInvoiceCollection, "card_sale", "initial_membership":
		return false
	}
	var evidence map[string]json.RawMessage
	if len(in.ResultEvidence) > 0 && json.Unmarshal(in.ResultEvidence, &evidence) != nil {
		return false
	}
	for _, fence := range cancelFences {
		if _, ok := evidence[fence]; ok {
			return false
		}
	}
	if in.IntentType == "solana_pull" {
		if _, signed := evidence["transaction_id"]; signed {
			return false
		}
	}
	if in.IntentType == TypeTierChange && in.Rail == string(models.RailSolana) {
		// Its transaction is in the wallet from the moment it is stored.
		_, expired := evidence[solanasubs.ChangeNeverLanded]
		return expired
	}
	return true
}

// cancelPage cancels ids in one transaction with the destructive actions
// they end.
func (s *Store) cancelPage(ctx context.Context, mid uuid.UUID, ids []uuid.UUID, note string, by billing.LogActor, reason string) ([]gen.BillingAction, error) {
	var canceled []gen.BillingAction
	err := s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := s.db.NewWithPgxTx(tx).Gen(ctx)
		lockedCustomers, err := q.LockConversionRefundCustomers(ctx, gen.LockConversionRefundCustomersParams{MerchantID: mid, Ids: ids})
		if err != nil {
			return fmt.Errorf("intents: lock conversion refund customers: %w", err)
		}
		rows, err := q.CancelActions(ctx, gen.CancelActionsParams{Reason: note, CanceledBy: string(by), CancelReason: reason, MerchantID: mid, Ids: ids, Fences: cancelFences})
		if err != nil {
			return fmt.Errorf("intents: cancel: %w", err)
		}
		actions := map[uuid.UUID]bool{}
		superseded := make([]uuid.UUID, 0, len(rows))
		for _, row := range rows {
			superseded = append(superseded, row.ID)
			if row.DestructiveActionID != nil {
				actions[*row.DestructiveActionID] = true
			}
		}
		refunds, err := q.ReleaseCanceledRefundReservations(ctx, gen.ReleaseCanceledRefundReservationsParams{MerchantID: mid, Ids: superseded})
		if err != nil {
			return fmt.Errorf("intents: release canceled refunds: %w", err)
		}
		for _, refund := range refunds {
			if err := payments.ReturnConversionCredit(ctx, q, mid, rows[0].UpdatedAt, refund, lockedCustomers); err != nil {
				return fmt.Errorf("intents: return canceled refund credit: %w", err)
			}
		}
		if len(rows) > 0 {
			if _, err := q.ClearPaymentMethodErasureFence(ctx, gen.ClearPaymentMethodErasureFenceParams{
				MerchantID: mid, OperationIds: superseded, Now: rows[0].UpdatedAt,
			}); err != nil {
				return fmt.Errorf("intents: clear canceled erasure fences: %w", err)
			}
		}
		for action := range actions {
			if err := finishCanceledAction(ctx, tx, mid, action); err != nil {
				return err
			}
		}
		if len(rows) > 0 {
			if err := incidents.Applied(ctx, q, mid); err != nil {
				return fmt.Errorf("intents: record cancel approval: %w", err)
			}
		}
		canceled = rows
		return nil
	})
	if err == nil && len(canceled) > 0 {
		if ferr := failpoint.Hit(ctx, failpoint.Site{Point: failpoint.Committed, Kind: "cancel_operation", Operation: canceled[0].ID}); ferr != nil {
			return canceled, ferr
		}
	}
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
func View(in gen.BillingAction) billing.ProviderOperation {
	v := billing.ProviderOperation{ID: billing.ProviderOperationID(in.ID), Type: in.IntentType, Rail: billing.Rail(in.Rail),
		Status: billing.ProviderOperationStatus(in.Status), Origin: billing.ProviderOperationOrigin(in.Origin),
		OriginReason: in.OriginReason, LastFailureReason: in.LastFailureReason, CreatedAt: in.CreatedAt.UTC()}
	if in.BlockedBy != nil {
		incident := billing.IncidentID(*in.BlockedBy)
		v.BlockedBy = &incident
	}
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
func (r CancelResult) View(dryRun bool) billing.ProviderOperationCancelResult {
	out := billing.ProviderOperationCancelResult{Canceled: []billing.CanceledProviderOperation{}, Skipped: []billing.ProviderOperation{}, DryRun: dryRun}
	for _, c := range r.Canceled {
		out.Canceled = append(out.Canceled, billing.CanceledProviderOperation{ProviderOperation: View(c.Intent), WasStatus: billing.ProviderOperationStatus(c.Was)})
	}
	for _, s := range r.Skipped {
		out.Skipped = append(out.Skipped, View(s))
	}
	return out
}
