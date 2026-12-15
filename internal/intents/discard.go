package intents

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/history"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/solana/solanasubs"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// DiscardRequest permanently discards unsubmitted actions named by Filter.
// Unlike Cancel (which marks rows superseded so a later producer may revive
// them), Discard marks rows discarded and EnqueueAction never revives them.
type DiscardRequest struct {
	Filter CancelFilter
	By     string
	Reason string
	DryRun bool
}

// DiscardResult reports what a Discard call discarded and what matching live
// actions it skipped (already submitted, in_flight, unknown, or past a fence).
type DiscardResult struct {
	Discarded []DiscardedAction
	Skipped   []gen.BillingAction
}

// DiscardedAction is one discarded action with its status before discard.
type DiscardedAction struct {
	Action gen.BillingAction
	Was    string
}

// Discardable reports whether an action can be permanently discarded: pending
// or failed_retryable, never admitted/submitted (sent_attempt IS NULL), not
// past a submission fence, not an interactive checkout direct charge (card_sale,
// initial_membership), not a signed Solana pull, and not an in-wallet Solana
// tier change. Unsubmitted staged charges (subscription_collection,
// invoice_collection, manual_rebill, solana_pull) CAN be discarded cleanly
// while held; DiscardActions also enforces NOT EXISTS on live processing
// collection_bound_at IS NULL in SQL.
func Discardable(in gen.BillingAction) bool {
	if in.SentAttempt != nil {
		return false
	}
	if in.Status != StatusPending && in.Status != StatusFailedRetryable {
		return false
	}
	if in.IntentType == "card_sale" || in.IntentType == "initial_membership" {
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
		_, expired := evidence[solanasubs.ChangeNeverLanded]
		return expired
	}
	return true
}

// Discard permanently discards matching unsubmitted actions, recording who
// discarded them and why, clearing blocked_by, releasing any pending refund
// reservations, closing any bound processing collections, and finishing any
// admitted destructive commands.
func (s *Store) Discard(ctx context.Context, req DiscardRequest, at time.Time) (DiscardResult, error) {
	var out DiscardResult
	mid, err := merchant.Require(ctx)
	if err != nil {
		return out, err
	}
	f := req.Filter
	f.Type, f.OriginReason, f.Rail = strings.TrimSpace(f.Type), strings.TrimSpace(f.OriginReason), strings.ToLower(strings.TrimSpace(f.Rail))
	if len(f.IDs) == 0 {
		f.IDs = nil
	}
	if len(f.IDs) == 0 && f.Type == "" && f.OriginReason == "" {
		return out, apperr.Invalidf("a discard names action ids, a type or an origin reason")
	}
	reason, err := ValidateOperatorReason(req.Reason)
	if err != nil {
		return out, err
	}
	actor := history.ProvenanceAt(ctx, time.Time{}).Actor
	if by := strings.TrimSpace(req.By); by != "" {
		actor = history.Staff(by)
	}
	if actor == billing.LogActorSystem {
		return out, apperr.Invalidf("a discard names who discards")
	}
	note := "discarded by " + strings.TrimPrefix(string(actor), "staff:") + ": " + reason
	after := uuid.Nil
	for {
		page, err := s.db.Gen(ctx).ListActionsForCancel(ctx, gen.ListActionsForCancelParams{
			MerchantID: mid.UUID(), Ids: f.IDs, IntentType: textOrNil(f.Type), OriginReason: textOrNil(f.OriginReason),
			Rail: textOrNil(f.Rail), AfterID: after, RowLimit: cancelBatch,
		})
		if err != nil {
			return out, fmt.Errorf("intents: list for discard: %w", err)
		}
		if len(page) == 0 {
			return out, nil
		}
		after = page[len(page)-1].ID
		was := make(map[uuid.UUID]string, len(page))
		var ids, renewals []uuid.UUID
		for _, row := range page {
			if Discardable(row) {
				was[row.ID] = row.Status
				ids = append(ids, row.ID)
				if row.Origin == "system" && row.SubscriptionID != nil &&
					(row.IntentType == subscriptions.TypeManualRebill || row.IntentType == subscriptions.TypeSubscriptionCollection) {
					renewals = append(renewals, *row.SubscriptionID)
				}
			} else {
				out.Skipped = append(out.Skipped, row)
			}
		}
		if req.DryRun {
			for _, row := range page {
				if _, ok := was[row.ID]; ok {
					out.Discarded = append(out.Discarded, DiscardedAction{Action: row, Was: row.Status})
				}
			}
		} else if len(ids) > 0 {
			discarded, err := s.discardPage(ctx, mid.UUID(), ids, renewals, note, actor, reason, at)
			if err != nil {
				return out, err
			}
			got := map[uuid.UUID]bool{}
			for _, row := range discarded {
				got[row.ID] = true
				out.Discarded = append(out.Discarded, DiscardedAction{Action: row, Was: was[row.ID]})
			}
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

func (s *Store) discardPage(ctx context.Context, mid uuid.UUID, ids, renewals []uuid.UUID, note string, by billing.LogActor, reason string, at time.Time) ([]gen.BillingAction, error) {
	var discarded []gen.BillingAction
	err := s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := s.db.NewWithPgxTx(tx).Gen(ctx)
		lockedCustomers, err := q.LockActionCustomers(ctx, gen.LockActionCustomersParams{MerchantID: mid, Ids: ids, RenewalIds: renewals})
		if err != nil {
			return fmt.Errorf("intents: lock discard customers: %w", err)
		}
		if len(renewals) > 0 {
			if _, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{MerchantID: mid, Ids: renewals}); err != nil {
				return fmt.Errorf("intents: lock discarded renewals: %w", err)
			}
		}
		rows, err := q.DiscardActions(ctx, gen.DiscardActionsParams{
			Reason: note, CanceledBy: string(by), CancelReason: reason, CanceledAt: at.UTC(),
			MerchantID: mid, Ids: ids, Fences: cancelFences,
		})
		if err != nil {
			return fmt.Errorf("intents: discard: %w", err)
		}
		actions := map[uuid.UUID]bool{}
		discardedIDs := make([]uuid.UUID, 0, len(rows))
		for _, row := range rows {
			discardedIDs = append(discardedIDs, row.ID)
			if row.DestructiveActionID != nil {
				actions[*row.DestructiveActionID] = true
			}
		}
		if len(discardedIDs) > 0 {
			refunds, err := q.ReleaseCanceledRefundReservations(ctx, gen.ReleaseCanceledRefundReservationsParams{MerchantID: mid, Ids: discardedIDs})
			if err != nil {
				return fmt.Errorf("intents: release discarded refunds: %w", err)
			}
			for _, refund := range refunds {
				if err := payments.ReturnConversionCredit(ctx, q, mid, rows[0].UpdatedAt, refund, lockedCustomers); err != nil {
					return fmt.Errorf("intents: return discarded refund credit: %w", err)
				}
			}
			if _, err := q.ClearPaymentMethodErasureFence(ctx, gen.ClearPaymentMethodErasureFenceParams{
				MerchantID: mid, OperationIds: discardedIDs, Now: rows[0].UpdatedAt,
			}); err != nil {
				return fmt.Errorf("intents: clear discarded erasure fences: %w", err)
			}
			stalled, err := q.StallDiscardedRenewals(ctx, gen.StallDiscardedRenewalsParams{
				MerchantID: mid, Ids: discardedIDs, Now: rows[0].UpdatedAt,
			})
			if err != nil {
				return fmt.Errorf("intents: stall discarded renewals: %w", err)
			}
			for _, row := range stalled {
				due := row.DueAt.UTC()
				key := incidents.DiscardedRenewalKey(row.SubscriptionID, due)
				evidence, _ := json.Marshal(map[string]string{
					"subscription_id":     row.SubscriptionID.String(),
					"collection_policy":   row.CollectionPolicy,
					"status":              row.Status,
					"due_at":              due.Format(time.RFC3339Nano),
					"discarded_action_id": row.ActionID.String(),
					"reason":              reason,
				})
				const action = "Staff discarded these renewal charges. End the subscription or charge an engine subscription from now. A verified payment or a later billing period closes the item."
				if _, err := incidents.Raise(ctx, q, incidents.Incident{
					Merchant: mid, Type: incidents.RenewalStalled, Subject: incidents.RenewalDiscarded, Action: action, Evidence: evidence,
				}, incidents.Item{Key: key, Body: evidence}); err != nil {
					return fmt.Errorf("intents: raise discarded renewal %s: %w", key, err)
				}
			}
		}
		for action := range actions {
			if err := finishCanceledAction(ctx, tx, mid, action); err != nil {
				return err
			}
		}
		discarded = rows
		return nil
	})
	return discarded, err
}
