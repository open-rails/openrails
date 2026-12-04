package intents

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
)

// Resolution is operator evidence for an operation the engine could not
// resolve from provider reads. Exactly one of ProviderReference and
// NotExecuted is set. A reference is accepted only after the handler reads
// that exact provider object and matches it to the frozen operation;
// NotExecuted records provider-confirmed non-execution. Neither authorizes
// another send of the unresolved mutation.
type Resolution struct {
	// Step names the provider step of a multi-step operation (e.g. an
	// upgrade's "successor" or "proration"); empty for single-step types.
	Step              string
	ProviderReference string
	NotExecuted       bool
	Actor             string
	Reason            string
}

var (
	ErrResolutionInvalid     = errors.New("invalid operator resolution")
	ErrResolutionUnsupported = errors.New("operation type has no operator resolution")
	ErrResolutionNotUnknown  = errors.New("only an unknown_needs_verify operation can be resolved (a pending or retryable one only where its type accepts the evidence)")
	ErrResolutionBusy        = errors.New("operation is leased by another worker")
	ErrResolutionRejected    = errors.New("provider evidence does not establish this operation's outcome")
)

// OperatorResolver is implemented by handlers whose unknown operations accept
// operator evidence. A returned error rejects the evidence and leaves the
// operation unchanged; an Outcome is applied exactly like a verifier result.
type OperatorResolver interface {
	Resolve(ctx context.Context, intent gen.BillingProviderIntent, resolution Resolution) (Outcome, error)
}

// UnsentResolver is implemented by handlers whose pending or retryable
// operations accept operator evidence; the handler names which. A release
// with NotExecuted needs the operation's own write-ahead fence to prove
// nothing was ever submitted (a parked-forever operation holding a local
// claim), so the handler rejects any operation carrying a submission fence;
// only its verifier may close those. A rejection parks the operation.
type UnsentResolver interface {
	ResolveUnsent(ctx context.Context, intent gen.BillingProviderIntent, resolution Resolution) (Outcome, error)
}

// resolveSupport and unsentResolveSupport let a rail-agnostic handler declare
// per-row resolution capability before the runner claims the operation.
type resolveSupport interface {
	SupportsResolve(gen.BillingProviderIntent) bool
}

type unsentResolveSupport interface {
	SupportsUnsentResolve(gen.BillingProviderIntent) bool
}

func (r Resolution) normalized() (Resolution, error) {
	r.Step = strings.TrimSpace(r.Step)
	r.ProviderReference = strings.TrimSpace(r.ProviderReference)
	r.Actor = strings.TrimSpace(r.Actor)
	r.Reason = strings.TrimSpace(r.Reason)
	choices := 0
	if r.ProviderReference != "" {
		choices++
	}
	if r.NotExecuted {
		choices++
	}
	switch {
	case r.Actor == "":
		return r, fmt.Errorf("%w: actor is required", ErrResolutionInvalid)
	case r.Reason == "":
		return r, fmt.Errorf("%w: reason is required", ErrResolutionInvalid)
	case choices != 1:
		return r, fmt.Errorf("%w: supply exactly one of a provider reference or not-executed", ErrResolutionInvalid)
	}
	return r, nil
}

// Record is the durable audit form stored with the operation and its result entry.
func (r Resolution) Record(at time.Time) map[string]any {
	out := map[string]any{"actor": r.Actor, "reason": r.Reason, "resolved_at": at.UTC().Format(time.RFC3339Nano)}
	if r.Step != "" {
		out["step"] = r.Step
	}
	if r.NotExecuted {
		out["not_executed"] = true
	} else {
		out["provider_reference"] = r.ProviderReference
	}
	return out
}

type operatorResolutionContextKey struct{}

// OperatorResolutionRecord exposes the runner-verified attribution to internal
// domain transactions that commit their own terminal outcome.
func OperatorResolutionRecord(ctx context.Context) map[string]any {
	record, _ := ctx.Value(operatorResolutionContextKey{}).(map[string]any)
	return record
}

// RejectResolution wraps a handler's reason for refusing operator evidence.
func RejectResolution(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrResolutionRejected, fmt.Sprintf(format, args...))
}

// Resolve applies operator evidence to one unknown operation in the caller's
// merchant scope. The handler validates the evidence and derives the outcome;
// local effects then commit through the same paths a provider receipt uses.
func (r *Runner) Resolve(ctx context.Context, id uuid.UUID, resolution Resolution) (gen.BillingProviderIntent, error) {
	resolution, err := resolution.normalized()
	if err != nil {
		return gen.BillingProviderIntent{}, err
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return gen.BillingProviderIntent{}, err
	}
	row, err := r.Store.Get(ctx, id)
	if err != nil {
		return gen.BillingProviderIntent{}, err
	}
	if row.MerchantID != mid.UUID() {
		return gen.BillingProviderIntent{}, fmt.Errorf("%w: operation belongs to another merchant", ErrResolutionInvalid)
	}
	if row.Status == StatusPending || row.Status == StatusFailedRetryable {
		return r.resolveUnsent(ctx, row, resolution)
	}
	if row.Status != StatusUnknownNeedsVerify {
		return row, fmt.Errorf("%w (status=%s)", ErrResolutionNotUnknown, row.Status)
	}
	resolver, ok := r.Registry.Lookup(row.IntentType).(OperatorResolver)
	if !ok {
		return row, fmt.Errorf("%w: %s", ErrResolutionUnsupported, row.IntentType)
	}
	if support, ok := resolver.(resolveSupport); ok && !support.SupportsResolve(row) {
		return row, fmt.Errorf("%w: %s", ErrResolutionUnsupported, row.IntentType)
	}
	now := r.now()
	// Bound before the claim: a failure leaves nothing claimed.
	if ctx, err = r.bindIntentAction(ctx, row); err != nil {
		return row, err
	}
	claimed, ok, err := r.Store.ClaimUnknownByID(ctx, id, r.lease())
	if err != nil {
		return row, err
	}
	if !ok {
		return row, ErrResolutionBusy
	}
	ctx = pinIntentAddress(ctx, claimed)
	ctx = context.WithValue(ctx, operatorResolutionContextKey{}, resolution.Record(now))
	logEntry := r.resolutionLog(ctx, claimed, resolution)
	ctx, stopBeat := r.renewClaimWhile(ctx, logEntry, claimed)
	outcome, rerr := resolver.Resolve(ctx, claimed, resolution)
	stopBeat()
	if rerr != nil {
		releaseCtx, cancel := LedgerWriteContext(ctx)
		defer cancel()
		if _, err := r.Store.ReleaseUnknownClaim(releaseCtx, claimed); err != nil {
			logEntry.ErrorContext(ctx, "operator resolution: lease release failed; lease expiry will re-surface the operation", logx.Err(err))
		}
		return claimed, rerr
	}
	return r.applyResolution(ctx, logEntry, claimed, resolution, outcome, now)
}

// resolveUnsent applies operator evidence to a pending or retryable
// operation. The lease is the executor's; a rejection parks the operation.
func (r *Runner) resolveUnsent(ctx context.Context, row gen.BillingProviderIntent, resolution Resolution) (gen.BillingProviderIntent, error) {
	resolver, ok := r.Registry.Lookup(row.IntentType).(UnsentResolver)
	if !ok {
		return row, fmt.Errorf("%w (status=%s)", ErrResolutionNotUnknown, row.Status)
	}
	if support, ok := resolver.(unsentResolveSupport); ok && !support.SupportsUnsentResolve(row) {
		return row, fmt.Errorf("%w (status=%s)", ErrResolutionNotUnknown, row.Status)
	}
	now := r.now()
	ctx, err := r.bindIntentAction(ctx, row)
	if err != nil {
		return row, err
	}
	claimed, ok, err := r.Store.ClaimNowByID(ctx, row.ID, now, r.lease())
	if err != nil {
		return row, err
	}
	if !ok {
		return row, ErrResolutionBusy
	}
	ctx = pinIntentAddress(ctx, claimed)
	ctx = context.WithValue(ctx, operatorResolutionContextKey{}, resolution.Record(now))
	logEntry := r.resolutionLog(ctx, claimed, resolution)
	ctx, stopBeat := r.renewClaimWhile(ctx, logEntry, claimed)
	outcome, rerr := resolver.ResolveUnsent(ctx, claimed, resolution)
	stopBeat()
	if rerr != nil {
		if err := r.Store.Park(ctx, claimed, now.Add(ParkRetryInterval), "operator resolution rejected: "+rerr.Error()); err != nil {
			logEntry.ErrorContext(ctx, "operator resolution: park failed; lease expiry will re-surface the operation", logx.Err(err))
		}
		return claimed, rerr
	}
	return r.applyResolution(ctx, logEntry, claimed, resolution, outcome, now)
}

func (r *Runner) resolutionLog(ctx context.Context, claimed gen.BillingProviderIntent, resolution Resolution) *slog.Logger {
	return r.Log.With("intent_id", claimed.ID, "intent_type", claimed.IntentType, "provider", claimed.Rail, "actor", resolution.Actor)
}

func (r *Runner) applyResolution(ctx context.Context, logEntry *slog.Logger, claimed gen.BillingProviderIntent, resolution Resolution, outcome Outcome, now time.Time) (gen.BillingProviderIntent, error) {
	record := resolution.Record(now)
	evidence := map[string]any{"operator_resolution": record}
	for k, v := range outcome.Evidence {
		evidence[k] = v
	}
	outcome.Evidence = evidence
	logEntry.WarnContext(ctx, "operator resolution applied", "outcome", outcome.Class.String())
	var stats Stats
	r.record(ctx, logEntry, &stats, r.Registry.Lookup(claimed.IntentType), claimed, outcome, true)
	return r.Store.Get(ctx, claimed.ID)
}
