package nmi

import (
	"context"
	"fmt"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

func (h *ManualRebillHandler) Resolve(ctx context.Context, in gen.BillingProviderIntent, resolution intents.Resolution) (intents.Outcome, error) {
	ctx = intents.PinIntentAddress(ctx, in)
	p, err := subscriptions.DecodeManualRebillPayload(in)
	if err != nil {
		return intents.Outcome{}, err
	}
	if resolution.Step != "" {
		return intents.Outcome{}, fmt.Errorf("%w: rebill resolution has no external step selector", intents.ErrResolutionInvalid)
	}
	if _, found, err := intents.LoadCollectedReceipt(in); err != nil {
		return intents.Outcome{}, intents.RejectResolution("retained receipt is invalid: %v", err)
	} else if found {
		return intents.Outcome{}, intents.RejectResolution("collected rebill must complete from retained receipt")
	}
	if resolution.NotExecuted {
		if intents.EvidenceString(in, rebillSubmittedAt) != "" {
			return intents.Outcome{}, intents.RejectResolution("NMI absence cannot prove a submitted rebill did not execute")
		}
		return h.finalizeNotExecuted(ctx, in, p, "operator released unsubmitted rebill"), nil
	}
	reference := resolution.ProviderReference
	receipt, found, err := intents.ReadNMICollectionReceipt(ctx, in, h.Resolver, reference)
	if err != nil {
		return intents.Outcome{}, intents.RejectResolution("rebill receipt did not qualify: %v", err)
	}
	if !found {
		return intents.Outcome{}, intents.RejectResolution("provider reference is not this accepted rebill")
	}
	return h.finalizeSuccess(ctx, in, p, receipt), nil
}
