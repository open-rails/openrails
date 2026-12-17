package intents

import (
	"context"
	"strings"

	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
)

// CheckUnlinkedCancelRelevance reports whether an unlinked provider_cancel
// (SubscriptionID == nil) still applies: it is superseded if the target cannot
// be decoded or if the schedule was adopted as a live local subscription.
func CheckUnlinkedCancelRelevance(
	ctx context.Context,
	d *db.DB,
	intent gen.BillingAction,
	rail models.Rail,
	decodeTarget func(gen.BillingAction) (string, error),
) (Relevance, error) {
	psid, err := decodeTarget(intent)
	if err != nil {
		return SupersededBy(err.Error()), nil
	}
	if d != nil && intent.PspID != nil {
		sub, err := d.Gen(ctx).GetSubscriptionByPSPSubID(ctx, gen.GetSubscriptionByPSPSubIDParams{
			MerchantID:         intent.MerchantID,
			PspID:              *intent.PspID,
			Rail:               string(rail),
			RailSubscriptionID: psid,
		})
		if err == nil && models.SubscriptionStatus(sub.Status).Live() {
			return SupersededBy("unlinked schedule was adopted as a live local subscription"), nil
		}
		if err != nil && !db.IsNotFound(err) {
			return Relevance{}, err
		}
	}
	return StillRelevant(), nil
}

// DisputeCancelRelevance evaluates the dispute-triggered relevance fallback
// when a linked subscription is no longer locally canceled. If disputeID names
// an active chargeback or actionable fraud warning, onActive is invoked (or
// StillRelevant when nil); otherwise it returns SupersededBy.
func DisputeCancelRelevance(
	ctx context.Context,
	d *db.DB,
	intent gen.BillingAction,
	disputeID string,
	defaultReason string,
	onActive func() (Relevance, error),
) (Relevance, error) {
	if d != nil && strings.TrimSpace(disputeID) != "" {
		active, reason, err := DisputeCancelActive(ctx, d.Gen(ctx), intent.MerchantID, disputeID)
		if err != nil {
			return Relevance{}, err
		}
		if active {
			if onActive != nil {
				return onActive()
			}
			return StillRelevant(), nil
		}
		if reason != "" {
			return SupersededBy(reason), nil
		}
	}
	return SupersededBy(defaultReason), nil
}

// CancelSpec parameterizes the shared verify-then-execute and verify
// cancellation state machine across payment rails (Stripe, NMI, CCBill).
type CancelSpec[T any] struct {
	DB    *db.DB
	Clock clockwork.Clock

	// Prepare resolves credentials/client and target state for Execute.
	// Returning a non-nil *Outcome short-circuits Execute.
	Prepare func(ctx context.Context, intent gen.BillingAction) (T, *Outcome)

	// PrepareVerify resolves credentials/client and target state for Verify.
	// Returning a non-nil *Outcome short-circuits Verify.
	PrepareVerify func(ctx context.Context, intent gen.BillingAction) (T, *Outcome)

	// Probe reads current remote state. stopped=true means billing is already
	// stopped at the provider and Finalize can complete the intent.
	Probe func(ctx context.Context, intent gen.BillingAction, target T, viaVerifier bool) (stopped bool, evidence map[string]any, err error)

	// ClassifyProbeErr translates a pre-write Probe error during Execute.
	ClassifyProbeErr func(intent gen.BillingAction, err error) Outcome

	// ProbeVerifyErrPrefix prefixes Probe errors during Verify.
	// Defaults to "provider read failed: ".
	ProbeVerifyErrPrefix string

	// StillActiveMsg is returned as Retryable by Verify when Probe confirms
	// the remote subscription is still active/billing.
	StillActiveMsg string

	// BeforeWrite runs optional rail-specific pre-write guards (destructive
	// arming, local finalization, locked re-check) before StartProtectedEffect.
	BeforeWrite func(ctx context.Context, intent gen.BillingAction, target T) *Outcome

	// Write sends the provider cancel request. Return either success evidence
	// (passed to Finalize) or a non-nil *Outcome to return directly.
	Write func(ctx context.Context, intent gen.BillingAction, target T) (evidence map[string]any, outcome *Outcome)

	// Finalize mirrors the stopped schedule locally, releases the provider
	// stop, and returns Succeeded(evidence) or Ambiguous on local persistence
	// failure.
	Finalize func(ctx context.Context, intent gen.BillingAction, target T, evidence map[string]any) Outcome
}

// VerifyThenExecuteCancel runs the shared verify-then-execute cancel sequence:
// prepare -> pre-write probe (already stopped -> finalize) -> optional pre-write
// checks -> StartProtectedEffect -> provider write -> finalize.
func VerifyThenExecuteCancel[T any](ctx context.Context, intent gen.BillingAction, spec CancelSpec[T]) Outcome {
	target, early := spec.Prepare(ctx, intent)
	if early != nil {
		return *early
	}
	stopped, evidence, err := spec.Probe(ctx, intent, target, false)
	if err != nil {
		return spec.ClassifyProbeErr(intent, err)
	}
	if stopped {
		return spec.Finalize(ctx, intent, target, evidence)
	}
	if spec.BeforeWrite != nil {
		if early := spec.BeforeWrite(ctx, intent, target); early != nil {
			return *early
		}
	}
	ctx, err = StartProtectedEffect(ctx, spec.DB, intent, spec.Clock)
	if err != nil {
		return ParkedBeforeEffect(err.Error())
	}
	writeEvidence, outcome := spec.Write(ctx, intent, target)
	if outcome != nil {
		return *outcome
	}
	return spec.Finalize(ctx, intent, target, writeEvidence)
}

// VerifyCancel runs the shared ambiguous-cancel verification sequence:
// prepare -> probe (stopped -> finalize, active -> retryable, error -> ambiguous).
func VerifyCancel[T any](ctx context.Context, intent gen.BillingAction, spec CancelSpec[T]) Outcome {
	target, early := spec.PrepareVerify(ctx, intent)
	if early != nil {
		return *early
	}
	stopped, evidence, err := spec.Probe(ctx, intent, target, true)
	if err != nil {
		prefix := spec.ProbeVerifyErrPrefix
		if prefix == "" {
			prefix = "provider read failed: "
		}
		return Ambiguous(prefix + err.Error())
	}
	if stopped {
		return spec.Finalize(ctx, intent, target, evidence)
	}
	return Retryable(spec.StillActiveMsg)
}

// SettleCancelRefusal re-probes the provider once after a deterministic write
// refusal: if already stopped it finalizes as Succeeded; if re-probe fails it
// stays Ambiguous so the verifier resolves it; only when confirmed still active
// does it fail terminally.
func SettleCancelRefusal[T any](
	ctx context.Context,
	intent gen.BillingAction,
	spec CancelSpec[T],
	target T,
	probeErrMsg func(error) string,
	terminalMsg string,
) Outcome {
	stopped, evidence, err := spec.Probe(ctx, intent, target, false)
	if err != nil {
		return Ambiguous(probeErrMsg(err))
	}
	if stopped {
		return spec.Finalize(ctx, intent, target, evidence)
	}
	return Terminal(terminalMsg)
}
