package intents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// FailoverHopOperationID derives the deterministic action ID for hop k > 0 of
// a cascading failover chain so retries and replays converge on one row and
// each hop receives a unique NMI orderid and Stripe Idempotency-Key.
func FailoverHopOperationID(failoverGroupID uuid.UUID, hop int16) uuid.UUID {
	return uuidutil.ChildV7(failoverGroupID, fmt.Sprintf("failover-hop:%d", hop))
}

// FailoverHopIdempotencyKey derives the action idempotency key for hop k > 0.
func FailoverHopIdempotencyKey(rootKey string, hop int16) string {
	return fmt.Sprintf("%s:hop:%d", strings.TrimSpace(rootKey), hop)
}

// BaseFailoverIdempotencyKey strips the ":hop:<k>" suffix for hop > 0.
func BaseFailoverIdempotencyKey(key string, hop int16) (string, bool) {
	if hop <= 0 {
		return key, true
	}
	suffix := fmt.Sprintf(":hop:%d", hop)
	if !strings.HasSuffix(key, suffix) {
		return "", false
	}
	return strings.TrimSuffix(key, suffix), true
}

// NonexecutionPSPUnavailable identifies an action skipped before its send fence.
const NonexecutionPSPUnavailable = "psp_unavailable"

// ActionFailureCertainty determines how certain a failed action is to have NOT
// moved money. Only AttemptCertaintyDefinitive and
// AttemptCertaintyPreDispatchRefused may ever authorize a failover hop.
func ActionFailureCertainty(in gen.BillingAction) billing.AttemptCertainty {
	if in.Status != StatusFailedTerminal {
		return billing.AttemptCertaintyUnknown
	}
	if _, paid, err := LoadCollectedReceipt(in); err != nil || paid {
		return billing.AttemptCertaintyUnknown
	}
	var ev map[string]any
	if len(in.ResultEvidence) == 0 || json.Unmarshal(in.ResultEvidence, &ev) != nil || ev == nil {
		return billing.AttemptCertaintyUnknown
	}
	if ev["released_unconfirmed"] == true || ev["authentication_required"] == true {
		return billing.AttemptCertaintyUnknown
	}
	if ev["declined"] == true || ev["gateway_refused"] == true {
		return billing.AttemptCertaintyDefinitive
	}
	if ev["duplicate_refused"] == true {
		return billing.AttemptCertaintyDefinitive
	}
	if ev["not_executed"] == true {
		code, _ := ev["not_executed_code"].(string)
		if code == "not_dispatched" {
			return billing.AttemptCertaintyPreDispatchRefused
		}
		if (code == "not_executed" || code == NonexecutionPSPUnavailable) && EvidenceString(in, "submitted_at") == "" {
			return billing.AttemptCertaintyPreDispatchRefused
		}
		if _, proved, err := LoadCollectionNonexecution(in); err == nil && proved && code == "not_dispatched" {
			return billing.AttemptCertaintyPreDispatchRefused
		}
		return billing.AttemptCertaintyUnknown
	}
	if ev["request_refused"] == true {
		return billing.AttemptCertaintyPreDispatchRefused
	}
	return billing.AttemptCertaintyUnknown
}

// ErrFailoverFenceRefused reports that a prior hop does not satisfy the hard
// double-charge prevention fence required before admitting hop k+1.
var ErrFailoverFenceRefused = errors.New("prior failover hop does not prove non-collection")

// CheckFailoverFence verifies the non-negotiable safety invariants on prev
// (which must be locked FOR UPDATE inside the admission transaction) before
// admitting the next failover hop.
func CheckFailoverFence(prev gen.BillingAction) (billing.AttemptCertainty, error) {
	if prev.Status != StatusFailedTerminal {
		return billing.AttemptCertaintyUnknown, fmt.Errorf("%w: status=%s", ErrFailoverFenceRefused, prev.Status)
	}
	if _, paid, err := LoadCollectedReceipt(prev); err != nil {
		return billing.AttemptCertaintyUnknown, fmt.Errorf("%w: read receipt: %v", ErrFailoverFenceRefused, err)
	} else if paid {
		return billing.AttemptCertaintyUnknown, fmt.Errorf("%w: collected receipt retained", ErrFailoverFenceRefused)
	}
	if EvidenceBool(prev, "duplicate_refused") || EvidenceBool(prev, "released_unconfirmed") || EvidenceBool(prev, "authentication_required") {
		return billing.AttemptCertaintyUnknown, fmt.Errorf("%w: non-cascadable evidence", ErrFailoverFenceRefused)
	}
	certainty := ActionFailureCertainty(prev)
	if certainty != billing.AttemptCertaintyDefinitive && certainty != billing.AttemptCertaintyPreDispatchRefused {
		return certainty, fmt.Errorf("%w: certainty=%s", ErrFailoverFenceRefused, certainty)
	}
	return certainty, nil
}

// GetLatestByFailoverGroup returns the highest-hop action in failoverGroupID.
func (s *Store) GetLatestByFailoverGroup(ctx context.Context, failoverGroupID uuid.UUID) (gen.BillingAction, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return gen.BillingAction{}, err
	}
	return s.db.Gen(ctx).GetLatestActionByFailoverGroup(ctx, gen.GetLatestActionByFailoverGroupParams{
		MerchantID:      mid.UUID(),
		FailoverGroupID: failoverGroupID,
	})
}

// ListByFailoverGroup returns all actions in failoverGroupID ordered by hop.
func (s *Store) ListByFailoverGroup(ctx context.Context, failoverGroupID uuid.UUID) ([]gen.BillingAction, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	return s.db.Gen(ctx).ListActionsByFailoverGroup(ctx, gen.ListActionsByFailoverGroupParams{
		MerchantID:      mid.UUID(),
		FailoverGroupID: failoverGroupID,
	})
}

// LockForFailover locks an action row FOR UPDATE inside the caller's tx.
func (s *Store) LockForFailover(ctx context.Context, id uuid.UUID) (gen.BillingAction, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return gen.BillingAction{}, err
	}
	return s.db.Gen(ctx).LockActionForFailover(ctx, gen.LockActionForFailoverParams{
		MerchantID: mid.UUID(),
		ID:         id,
	})
}
