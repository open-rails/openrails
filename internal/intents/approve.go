package intents

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/history"
	"github.com/open-rails/openrails/internal/intents/wake"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// OperationApproved is a person's approval of a waiting system operation.
const OperationApproved OperationPhase = "approved"

// ApproveRequest is one person's approval of the named waiting system
// operations at At, the caller's clock. By names them when the context
// carries no staff identity.
type ApproveRequest struct {
	IDs    []uuid.UUID
	By     string
	Reason string
	At     time.Time
}

// ApproveResult is what an approval did: the operations it approved, and the
// named ones it left (not waiting, not the system's, or approved before).
type ApproveResult struct {
	Approved []gen.BillingProviderIntent
	Skipped  []gen.BillingProviderIntent
}

// Submitted reports an operation whose attempt may have reached its
// provider: it is read back, never sent again. A malformed record counts.
func Submitted(in gen.BillingProviderIntent) bool {
	submitted, err := hasSubmissionEvidence(in)
	return submitted || err != nil
}

// Approvable reports a waiting system operation no person approved yet, that
// has not reached its provider.
func Approvable(in gen.BillingProviderIntent) bool {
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

// Approve makes each named waiting system operation its approver's request,
// with an operations-history entry naming who and why: it runs under a limited
// write posture and is no longer held by held rebills, and one a posture or a
// hold parked is due again at once. Readonly still holds it, and destructive
// arming still holds a destructive one.
func (s *Store) Approve(ctx context.Context, req ApproveRequest) (ApproveResult, error) {
	var out ApproveResult
	mid, err := merchant.Require(ctx)
	if err != nil {
		return out, err
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" || len(reason) > 1024 {
		return out, apperr.Invalidf("an approval needs its reason (at most 1024 bytes)")
	}
	if len(req.IDs) == 0 {
		return out, apperr.Invalidf("an approval names the operations it approves")
	}
	p := history.ProvenanceAt(ctx, time.Time{})
	if by := strings.TrimSpace(req.By); by != "" {
		p.Actor = history.Staff(by)
	}
	if p.Actor == billing.LogActorSystem {
		return out, apperr.Invalidf("an approval names who approves")
	}
	p.Reason = reason
	actorID := strings.TrimPrefix(string(p.Actor), "staff:")
	actorIssuer := destructive.UnqualifiedActorIssuer
	if actor, err := destructive.ActorFromContext(ctx); err == nil {
		actorIssuer, actorID = actor.Issuer, actor.ID
	}
	note := "approved by " + strings.TrimPrefix(string(p.Actor), "staff:") + ": " + reason
	if req.At.IsZero() {
		return out, errors.New("intents: an approval needs its instant")
	}
	at := req.At.UTC()
	for start := 0; start < len(req.IDs); start += cancelBatch {
		ids := req.IDs[start:min(start+cancelBatch, len(req.IDs))]
		if err := s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			local := s.withTxDB(s.db.NewWithPgxTx(tx))
			q := gen.New(tx)
			var rows []gen.BillingProviderIntent
			var approvable []uuid.UUID
			for _, id := range ids {
				row, err := q.GetProviderIntent(ctx, gen.GetProviderIntentParams{MerchantID: mid.UUID(), ID: id})
				if errors.Is(err, pgx.ErrNoRows) {
					return apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "provider operation "+billing.ProviderIntentID(id).String()+" is not the merchant's")
				}
				if err != nil {
					return fmt.Errorf("intents: load for approval: %w", err)
				}
				rows = append(rows, row)
				if Approvable(row) {
					approvable = append(approvable, row.ID)
				} else {
					out.Skipped = append(out.Skipped, row)
				}
			}
			if len(approvable) == 0 {
				return nil
			}
			approved, err := q.ApproveProviderIntents(ctx, gen.ApproveProviderIntentsParams{Now: at, ApprovedBy: string(p.Actor), OriginatorIssuer: actorIssuer, OriginatorID: actorID, MerchantID: mid.UUID(), Ids: approvable})
			if err != nil {
				return fmt.Errorf("intents: approve: %w", err)
			}
			got := map[uuid.UUID]bool{}
			for _, row := range approved {
				got[row.ID] = true
				entry := p
				entry.OperationID = &row.ID
				payload := history.Operation{Version: history.Version, Kind: row.IntentType, Attempt: row.Attempts, Origin: row.Origin,
					Executor: "operator", IdempotencyKey: row.IdempotencyKey, Reason: scrubOperationString(note)}
				payload, actor, err := payload.Fit(entry.Actor)
				if err != nil {
					return fmt.Errorf("intents: approval entry: %w", err)
				}
				entry.Actor = actor
				if err := history.Record(ctx, q, history.OperationLog, mid.UUID(), entry, history.Entry{
					ObjectType: history.ObjectProviderIntent, ObjectID: row.ID.String(), Action: billing.LogAction(OperationApproved), Changes: payload,
					Address: &history.Address{Rail: row.Rail, PSPID: row.PspID, CustodianID: row.CustodianID, SubscriptionID: row.SubscriptionID},
				}); err != nil {
					return err
				}
				if err := wake.Queue(ctx, local.db, tx, row); err != nil {
					return fmt.Errorf("intents: wake approved %s: %w", row.ID, err)
				}
			}
			// One its executor claimed meanwhile is left to it.
			for _, row := range rows {
				if !got[row.ID] && Approvable(row) {
					out.Skipped = append(out.Skipped, row)
				}
			}
			out.Approved = append(out.Approved, approved...)
			return nil
		}); err != nil {
			return ApproveResult{}, err
		}
	}
	return out, nil
}
