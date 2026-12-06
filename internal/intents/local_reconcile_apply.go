package intents

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// TypeReconcileApply is a staged local action applying a held reconciliation
// overwrite, ConvergeEngine EXCESS/retraction repair, or Verifier/ApplyDecision
// ending/revocation.
const TypeReconcileApply = "reconcile_apply"

// ReconcileApplyKind identifies which local reconciliation mutation a staged
// reconcile_apply action executes.
const (
	// ReconcileKindApplyDecision applies a staged reconcile.Decision transition
	// (held Verifier/ApplyDecision cancel or held pull subscription overwrite).
	ReconcileKindApplyDecision = "apply_decision"
	// ReconcileKindAdoptPaymentMethod applies a held pull payment-method overwrite.
	ReconcileKindAdoptPaymentMethod = "adopt_payment_method"
	// ReconcileKindBoundSubscriptionAccess bounds live access of a dead
	// subscription (ConvergeEngine EXCESS/retraction repair).
	ReconcileKindBoundSubscriptionAccess = "bound_subscription_access"
)

// ReconcileApplyPayload is the durable payload of a reconcile_apply action.
// Domain-specific payloads (Decision, Adopt) ride as opaque JSON to avoid
// import cycles between internal/intents and internal/reconcile.
type ReconcileApplyPayload struct {
	Kind               string          `json:"kind"`
	SubjectKey         string          `json:"subject_key"`
	StateDigest        string          `json:"state_digest"`
	Reason             string          `json:"reason,omitempty"`
	SubscriptionID     *uuid.UUID      `json:"subscription_id,omitempty"`
	PaymentMethodID    *uuid.UUID      `json:"payment_method_id,omitempty"`
	CustomerID         *uuid.UUID      `json:"customer_id,omitempty"`
	PSPID              *uuid.UUID      `json:"psp_id,omitempty"`
	ExpectedStatus     string          `json:"expected_status,omitempty"`
	ExpectedRowVersion *int64          `json:"expected_row_version,omitempty"`
	ExpectedPeriodEnd  *time.Time      `json:"expected_period_end,omitempty"`
	CloseAt            *time.Time      `json:"close_at,omitempty"`
	Decision           json.RawMessage `json:"decision,omitempty"`
	Adopt              json.RawMessage `json:"adopt,omitempty"`
}

// ReconcileStateDigest returns a deterministic 16-hex-char digest over parts.
func ReconcileStateDigest(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		_, _ = h.Write([]byte(p))
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// ReconcileApplyKey returns the deterministic idempotency key for a staged
// reconcile_apply action: reconcile_apply:<kind>:<subject_key>:<state_digest>.
func ReconcileApplyKey(kind, subjectKey, stateDigest string) string {
	return fmt.Sprintf("%s:%s:%s:%s", TypeReconcileApply, kind, subjectKey, stateDigest)
}

func decodeReconcileApplyPayload(in gen.BillingAction) (ReconcileApplyPayload, error) {
	var p ReconcileApplyPayload
	if err := json.Unmarshal(in.Payload, &p); err != nil {
		return p, fmt.Errorf("reconcile_apply payload decode: %w", err)
	}
	if p.Kind == "" || p.SubjectKey == "" {
		return p, errors.New("reconcile_apply payload is incomplete")
	}
	return p, nil
}

// ReconcileApplyAdapter implements domain-level relevance checking and
// execution for reconcile_apply actions (wired in internal/app/river_register.go
// to internal/reconcile and internal/modules/entitlements).
type ReconcileApplyAdapter interface {
	CheckReconcileRelevance(ctx context.Context, p ReconcileApplyPayload, now time.Time) (Relevance, error)
	ExecuteReconcileApply(ctx context.Context, p ReconcileApplyPayload, now time.Time) (applied bool, err error)
}

// ReconcileApplyHandler executes staged rail='local' reconcile_apply actions.
// Control gate: Runner holds on ReadOnly / !DestructiveArmed (and Limited for
// proactive system repairs). CheckRelevance re-reads the locked target row and
// verifies the divergence still exists; self-cancels (superseded) if already
// converged or moved.
type ReconcileApplyHandler struct {
	DB      *db.DB
	Adapter ReconcileApplyAdapter
	Clock   clockwork.Clock
	Policy  BackoffPolicy
	Log     *slog.Logger
}

// NewReconcileApplyHandler builds a local reconcile_apply handler.
func NewReconcileApplyHandler(database *db.DB, adapter ReconcileApplyAdapter, clock clockwork.Clock) *ReconcileApplyHandler {
	return &ReconcileApplyHandler{
		DB:      database,
		Adapter: adapter,
		Clock:   timeutil.FirstClock(clock),
		Policy:  DefaultBackoff,
		Log:     database.Log,
	}
}

func (*ReconcileApplyHandler) Type() string { return TypeReconcileApply }

func (h *ReconcileApplyHandler) Backoff(attempts int32) time.Duration {
	return h.Policy.Delay(attempts)
}

func (h *ReconcileApplyHandler) now() time.Time { return timeutil.FirstClock(h.Clock).Now() }

func (h *ReconcileApplyHandler) CheckRelevance(ctx context.Context, in gen.BillingAction) (Relevance, error) {
	if h.Adapter == nil {
		return Relevance{}, errors.New("reconcile_apply adapter is not wired")
	}
	p, err := decodeReconcileApplyPayload(in)
	if err != nil {
		return SupersededBy(err.Error()), nil
	}
	return h.Adapter.CheckReconcileRelevance(ctx, p, h.now())
}

func (h *ReconcileApplyHandler) Execute(ctx context.Context, in gen.BillingAction) Outcome {
	if h.Adapter == nil {
		return Parked("reconcile_apply adapter is not wired")
	}
	p, err := decodeReconcileApplyPayload(in)
	if err != nil {
		return Terminal(err.Error())
	}
	if ctx, err = StartLocalCompletion(ctx, in); err != nil {
		return Parked("start destructive admission: " + err.Error())
	}
	applied, err := h.Adapter.ExecuteReconcileApply(ctx, p, h.now())
	if err != nil {
		return Retryable("reconcile_apply failed: " + err.Error())
	}
	return Succeeded(map[string]any{
		"kind":        p.Kind,
		"subject_key": p.SubjectKey,
		"applied":     applied,
	})
}

func (h *ReconcileApplyHandler) Verify(ctx context.Context, in gen.BillingAction) Outcome {
	if h.Adapter == nil {
		return Ambiguous("reconcile_apply adapter is not wired")
	}
	p, err := decodeReconcileApplyPayload(in)
	if err != nil {
		return Terminal(err.Error())
	}
	rel, err := h.Adapter.CheckReconcileRelevance(ctx, p, h.now())
	if err != nil {
		return Ambiguous("verify reconcile_apply: " + err.Error())
	}
	if !rel.Applicable {
		return Succeeded(map[string]any{"kind": p.Kind, "subject_key": p.SubjectKey, "converged": true})
	}
	return Retryable("reconcile_apply still pending")
}

var _ Handler = (*ReconcileApplyHandler)(nil)
