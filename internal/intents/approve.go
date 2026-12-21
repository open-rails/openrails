package intents

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/history"
	"github.com/open-rails/openrails/internal/holds"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// ApproveRequest is one person's approval of the named waiting system
// operations (or, with DestructiveConfirmed, a person's own action held only
// by disarmed) at At, the caller's clock. By names them when the context
// carries no staff identity. When DestructiveConfirmed is true, each armed
// action without an admission also records a single-action destructive_actions
// admission to clear disarmed for that action alone; Readonly and
// BookArmed=false are NEVER bypassed.
type ApproveRequest struct {
	IDs                  []uuid.UUID
	By                   string
	Reason               string
	At                   time.Time
	DestructiveConfirmed bool
	Admissions           *destructive.Admissions
}

// ApproveResult is what an approval did: the operations it approved, and the
// named ones it left (not waiting, not the system's, or approved before).
type ApproveResult struct {
	Approved []gen.BillingAction
	Skipped  []gen.BillingAction
}

// Submitted reports an operation whose attempt may have reached its
// provider: it is read back, never sent again. A malformed record counts.
func Submitted(in gen.BillingAction) bool {
	submitted, err := hasSubmissionEvidence(in)
	return submitted || err != nil
}

// Approvable reports a waiting system operation no person approved yet, that
// has not reached its provider.
func Approvable(in gen.BillingAction) bool {
	if Origin(in.Origin) != OriginSystem || in.ApprovedAt != nil {
		return false
	}
	switch in.Status {
	case StatusPending, StatusFailedRetryable:
		return true
	case StatusUnknownNeedsVerify:
		return !Submitted(in)
	}
	return false
}

// ValidateOperatorReason trims and validates an operator approval/discard
// reason: required, at most 1024 bytes, valid UTF-8, no NUL bytes, and no
// payment card numbers.
func ValidateOperatorReason(raw string) (string, error) {
	reason := strings.TrimSpace(raw)
	if reason == "" || len(reason) > 1024 {
		return "", apperr.Invalidf("a reason is required (at most 1024 bytes)")
	}
	if !utf8.ValidString(reason) || strings.ContainsRune(reason, 0) {
		return "", apperr.Invalidf("reason must be valid UTF-8 without NUL bytes")
	}
	if cardguard.ContainsPAN(reason) {
		return "", apperr.Invalidf("reason must not contain a payment card number")
	}
	return reason, nil
}

// DisarmedHoldID returns the merchant's open destructive-arming hold, if any.
func DisarmedHoldID(ctx context.Context, q *gen.Queries, mid uuid.UUID) (*uuid.UUID, error) {
	return controlHoldID(ctx, q, mid, incidents.ControlDisarmed)
}

func controlHoldID(ctx context.Context, q *gen.Queries, mid uuid.UUID, subject string) (*uuid.UUID, error) {
	hold, err := q.GetIncidentByIdentity(ctx, gen.GetIncidentByIdentityParams{
		MerchantID: &mid, Type: incidents.HoldControls, Subject: subject,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if hold.State != incidents.StateOpen {
		return nil, nil
	}
	return &hold.ID, nil
}

// ApprovableFor includes single-action confirmation of a row parked on the
// disarmed hold. Ordinary approval of a waiting system action is also allowed.
func ApprovableFor(in gen.BillingAction, destructiveConfirmed bool, disarmedHoldID *uuid.UUID) bool {
	if Approvable(in) {
		return true
	}
	if !destructiveConfirmed || disarmedHoldID == nil || in.BlockedBy == nil ||
		*in.BlockedBy != *disarmedHoldID || !WaitsOnArming(in) {
		return false
	}
	// An already approved system action can acquire an admission. A person's
	// action must already have its admission from when they asked.
	if Origin(in.Origin) == OriginSystem {
		if in.DestructiveActionID != nil {
			return false
		}
	} else if in.ApprovedAt != nil || in.DestructiveActionID == nil {
		return false
	}
	switch in.Status {
	case StatusPending, StatusFailedRetryable:
		return true
	case StatusUnknownNeedsVerify:
		return !Submitted(in)
	}
	return false
}

func destructiveKindForAction(in gen.BillingAction) destructive.Kind {
	switch in.IntentType {
	case TypeRefund:
		return destructive.Refund
	case TypeMethodDelete:
		return destructive.DeletePaymentMethod
	default:
		return destructive.CancelSubscription
	}
}

// Approve makes each named waiting system operation its approver's request,
// recording who approved it and why on it: it runs under a limited write
// posture, and one a posture or a hold parked is due again at once when
// writes >= limited and book is armed. With DestructiveConfirmed, it also
// releases a person's own destructive action held only by disarmed without
// taking a second admission.
// INVIOLABLE RULE: Readonly and BookArmed=false are NEVER bypassed — under
// ReadOnly or BookArmed=false, Approve records pre-approval only and wakes
// nothing until Writes >= Limited and BookArmed = true.
func (s *Store) Approve(ctx context.Context, req ApproveRequest) (ApproveResult, error) {
	var out ApproveResult
	mid, err := merchant.Require(ctx)
	if err != nil {
		return out, err
	}
	reason, err := ValidateOperatorReason(req.Reason)
	if err != nil {
		return out, err
	}
	if len(req.IDs) == 0 {
		return out, apperr.Invalidf("an approval names the operations it approves")
	}
	approver := history.ProvenanceAt(ctx, time.Time{}).Actor
	if by := strings.TrimSpace(req.By); by != "" {
		approver = history.Staff(by)
	}
	if approver == billing.LogActorSystem {
		return out, apperr.Invalidf("an approval names who approves")
	}
	if req.At.IsZero() {
		return out, errors.New("intents: an approval needs its instant")
	}
	at := req.At.UTC()
	for start := 0; start < len(req.IDs); start += cancelBatch {
		ids := req.IDs[start:min(start+cancelBatch, len(req.IDs))]
		// Pre-validate every requested ID belongs to this merchant before
		// admitting any single-action destructive admissions so a 404 or
		// validation failure never leaks earlier reservations.
		admitted := map[uuid.UUID]uuid.UUID{}
		releaseUnbound := func(bound map[uuid.UUID]bool) {
			if req.Admissions == nil || len(admitted) == 0 {
				return
			}
			for _, actID := range admitted {
				if !bound[actID] {
					_ = req.Admissions.Finish(ctx, mid.UUID(), actID, destructive.OutcomeNoEffect, "approve_unbound")
				}
			}
		}
		if req.DestructiveConfirmed {
			if req.Admissions == nil {
				return ApproveResult{}, apperr.Invalidf("destructive confirmation is not wired")
			}
			q := s.db.Gen(ctx)
			disarmedHoldID, err := DisarmedHoldID(ctx, q, mid.UUID())
			if err != nil {
				return ApproveResult{}, err
			}
			preloaded := make([]gen.BillingAction, 0, len(ids))
			for _, id := range ids {
				row, err := q.GetAction(ctx, gen.GetActionParams{MerchantID: mid.UUID(), ID: id})
				if errors.Is(err, pgx.ErrNoRows) {
					return ApproveResult{}, apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "provider operation "+billing.ProviderOperationID(id).String()+" is not the merchant's")
				}
				if err != nil {
					return ApproveResult{}, fmt.Errorf("intents: load for approval: %w", err)
				}
				preloaded = append(preloaded, row)
			}
			for _, row := range preloaded {
				if !ApprovableFor(row, true, disarmedHoldID) || !WaitsOnArming(row) || row.DestructiveActionID != nil {
					continue
				}
				act, err := req.Admissions.Admit(ctx, destructive.Command{
					MerchantID: mid.UUID(),
					Kind:       destructiveKindForAction(row),
					Target:     billing.ProviderOperationID(row.ID).String(),
					Key:        "approve_action:" + row.ID.String(),
					Digest:     destructive.Digest([]string{row.ID.String(), row.IntentType}),
					Units:      1,
					Actor:      approverActor(string(approver)),
				})
				if err != nil {
					releaseUnbound(nil)
					return ApproveResult{}, fmt.Errorf("intents: admit destructive approval for %s: %w", row.ID, err)
				}
				admitted[row.ID] = act.ID
			}
		}

		bound := map[uuid.UUID]bool{}
		if err := s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			local := s.withTxDB(s.db.NewWithPgxTx(tx))
			q := gen.New(tx)
			if err := q.LockMerchantControls(ctx, mid.UUID()); err != nil {
				return err
			}
			ctrl, err := controls.Load(ctx, q, mid.UUID())
			if err != nil {
				return err
			}
			disarmedHoldID, err := DisarmedHoldID(ctx, q, mid.UUID())
			if err != nil {
				return err
			}

			limitedHoldID, err := controlHoldID(ctx, q, mid.UUID(), incidents.ControlLimited)
			if err != nil {
				return err
			}
			readOnly := ctrl.Posture().ReadOnly()
			var waitsOnWrites *uuid.UUID
			for _, id := range ids {
				cand, err := q.GetAction(ctx, gen.GetActionParams{MerchantID: mid.UUID(), ID: id})
				if errors.Is(err, pgx.ErrNoRows) {
					return apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "provider operation "+billing.ProviderOperationID(id).String()+" is not the merchant's")
				}
				if err != nil {
					return fmt.Errorf("intents: load for approval: %w", err)
				}
				if !ApprovableFor(cand, req.DestructiveConfirmed, disarmedHoldID) {
					out.Skipped = append(out.Skipped, cand)
					continue
				}
				var daID *uuid.UUID
				if id, ok := admitted[cand.ID]; ok {
					daID = &id
				}
				confirmed := req.DestructiveConfirmed && (daID != nil || cand.DestructiveActionID != nil)
				clearHold := cand.BlockedBy != nil && (sameOptionalID(cand.BlockedBy, limitedHoldID) ||
					confirmed && sameOptionalID(cand.BlockedBy, disarmedHoldID))
				// A write that is now eligible still waits on readonly, if set.
				if readOnly && waitsOnWrites == nil && (cand.BlockedBy == nil || clearHold) {
					writeHold := holds.Controls(ctrl, holds.Work{Merchant: mid.UUID(), Write: true})[0]
					holdID, err := holds.Park(ctx, q, writeHold)
					if err != nil {
						return err
					}
					waitsOnWrites = &holdID
				}
				row, err := q.ApprovePendingAction(ctx, gen.ApprovePendingActionParams{
					MerchantID:          mid.UUID(),
					ID:                  cand.ID,
					Now:                 at,
					ApprovedBy:          string(approver),
					ApprovalReason:      reason,
					DestructiveActionID: daID,
					ExpectedHold:        cand.BlockedBy,
					WriteHold:           waitsOnWrites,
					ClearHold:           clearHold,
					ClearDisarmed:       confirmed,
				})
				if errors.Is(err, pgx.ErrNoRows) {
					out.Skipped = append(out.Skipped, cand)
					continue
				}
				if err != nil {
					return fmt.Errorf("intents: approve %s: %w", cand.ID, err)
				}
				if daID != nil && row.DestructiveActionID != nil && *row.DestructiveActionID == *daID {
					bound[*daID] = true
				}
				out.Approved = append(out.Approved, row)
				// INVIOLABLE RULE: never wake under ReadOnly / BookArmed=false,
				// nor while another hold (e.g. disarmed without confirmation)
				// still blocks the row.
				if row.BlockedBy == nil {
					if err := jobargs.QueueProviderOperation(ctx, local.db, tx, row); err != nil {
						return fmt.Errorf("intents: wake approved %s: %w", row.ID, err)
					}
				}
			}
			return nil
		}); err != nil {
			releaseUnbound(nil)
			return ApproveResult{}, err
		}
		releaseUnbound(bound)
	}
	return out, nil
}

func approverActor(approvedBy string) destructive.Actor {
	key, ok := strings.CutPrefix(approvedBy, "staff:")
	if !ok || strings.TrimSpace(key) == "" {
		return destructive.Actor{Issuer: destructive.UnqualifiedActorIssuer, ID: approvedBy}
	}
	if issuer, id, foreign := strings.Cut(key, "|"); foreign && issuer != "" && id != "" {
		return destructive.Actor{Issuer: issuer, ID: id}
	}
	return destructive.Actor{Issuer: destructive.UnqualifiedActorIssuer, ID: key}
}
