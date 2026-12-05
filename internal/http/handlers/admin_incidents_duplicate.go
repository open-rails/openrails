package handlers

import (
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/destructive"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	billingservice "github.com/open-rails/openrails/internal/service"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// duplicatePlan is a duplicate subscription's cancel and refunds as its
// re-check found them.
type duplicatePlan struct {
	dupID, keptID billing.SubscriptionID
	dup           *models.Subscription
	// refunds are the charges re-read settled at their PSPs, or a CCBill
	// subscription's one charge, which DataLink refunds; atCCBill are the
	// other CCBill charges, each reported refused with why.
	refunds  []uuid.UUID
	atCCBill map[uuid.UUID]string
	// attempt is the approval's (approvalAttempt); stop, a retry's admitted
	// stop of a duplicate canceled already whose provider still bills it.
	attempt string
	stop    *destructive.Command
}

// checkDuplicate re-checks a duplicate subscription's facts, sending
// nothing: the subscription it duplicates is live, each charge it refunds
// since that began is held settled and unrefunded at its PSP, and, on a
// retry of a duplicate canceled already, its provider still bills it.
func checkDuplicate(r *httprequest.Request, row gen.BillingIncident, item gen.BillingIncidentItem, params map[string]any) (duplicatePlan, error) {
	plan := duplicatePlan{attempt: approvalAttempt(item)}
	var err error
	if plan.dupID, err = paramTypedID(params, "subscription_id", billing.ParseSubscriptionID); err != nil {
		return plan, err
	}
	if plan.keptID, err = paramTypedID(params, "kept_subscription_id", billing.ParseSubscriptionID); err != nil {
		return plan, err
	}
	if r.State.DB == nil || r.State.AdminSubscriptionService == nil || r.State.SubscriptionRepo == nil || r.State.PaymentService == nil {
		return plan, errors.New("subscription and payment services unavailable")
	}
	if r.State.DestructiveAdmissions == nil {
		return plan, errors.New("destructive incident admission is not wired")
	}
	ctx := r.Request.Context()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return plan, err
	}
	if plan.dup, err = r.State.SubscriptionRepo.GetByID(ctx, plan.dupID.UUID()); err != nil {
		return plan, paramErrorf("duplicate subscription %s not found", plan.dupID)
	}
	kept, err := r.State.SubscriptionRepo.GetByID(ctx, plan.keptID.UUID())
	if err != nil {
		return plan, paramErrorf("kept subscription %s not found", plan.keptID)
	}
	if !kept.Status.Live() {
		return plan, factsMovedf("%s, the subscription kept, has ended: dismiss this record instead", plan.keptID)
	}
	if _, bills := intents.ProviderCancelType(plan.dup); bills && plan.attempt != "" && plan.dup.Status == models.StatusCanceled {
		if plan.stop, err = retryStop(r, row, item, mid, plan.dup, plan.attempt); err != nil {
			return plan, err
		}
	}
	since := kept.CreatedAt
	if kept.StartedAt != nil {
		since = *kept.StartedAt
	}
	charges, err := r.State.DB.Gen(ctx).DuplicateSubscriptionCharges(ctx, gen.DuplicateSubscriptionChargesParams{MerchantID: mid.UUID(), SubscriptionID: plan.dup.ID, Since: since})
	if err != nil {
		return plan, fmt.Errorf("read the charges of %s: %w", plan.dupID, err)
	}
	for _, c := range charges {
		switch {
		case c.Amount <= c.Returned:
		case models.DerefStr(c.Rail) == string(models.RailCCBill):
			billingSvc, err := billingservice.New(r.Log, r.State)
			if err != nil {
				return plan, err
			}
			if why := billingSvc.CCBillRefundable(ctx, c.ID); why != nil {
				if plan.atCCBill == nil {
					plan.atCCBill = map[uuid.UUID]string{}
				}
				plan.atCCBill[c.ID] = why.Error()
				continue
			}
			plan.refunds = append(plan.refunds, c.ID)
		default:
			if err := rereadCharge(r, c.ID); err != nil {
				return plan, err
			}
			plan.refunds = append(plan.refunds, c.ID)
		}
	}
	return plan, nil
}

// retryStop is a retry's stop of dup, canceled already: none while another
// stop of it may still run (a customer's deferred delete), or once its
// provider no longer bills it.
func retryStop(r *httprequest.Request, row gen.BillingIncident, item gen.BillingIncidentItem, mid billing.MerchantID, dup *models.Subscription, attempt string) (*destructive.Command, error) {
	ctx := r.Request.Context()
	var moved *factsMoved
	if err := stopPending(ctx, r.State.DB.Gen(ctx), dup); errors.As(err, &moved) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	live, err := scheduleBills(r, mid, dup)
	if err != nil || !live {
		return nil, err
	}
	stop, err := providerStop(ctx, row, item, incidents.ActionCancelAndRefund, mid, dup, attempt)
	if err != nil {
		return nil, err
	}
	return &stop, nil
}

// executeCancelDuplicate cancels a subscription that bills one account a
// second time beside the one kept (one customer, or customers sharing an
// email: each keeps its own), now and as the merchant's, or on a retry stops
// its provider schedule, and refunds the charges its check re-read, keyed to
// the approval's attempt. The cancel and refunds are admitted together.
// While destructive provider actions are disarmed the cancel lands and its
// provider stop waits for arming; while writes are read-only the stop and
// the refunds wait on the intent ledger: the approval stands and the writes
// are held. Each refund's outcome is reported; one the provider refuses
// leaves the others standing.
func executeCancelDuplicate(r *httprequest.Request, incident gen.BillingIncident, plan duplicatePlan, notes string, result map[string]any) error {
	ctx := r.Request.Context()
	dup, dupID, keptID, refunds, atCCBill := plan.dup, plan.dupID, plan.keptID, plan.refunds, plan.atCCBill
	reason := "duplicate of " + keptID.String() + " (incident " + billing.IncidentID(incident.ID).String() + ")"
	if notes != "" {
		reason += ": " + notes
	}
	request := billing.RefundPaymentParams{Full: true, Reason: reason, RefundReason: billing.RefundDuplicate}
	billingSvc, err := billingservice.New(r.Log, r.State)
	if err != nil {
		return err
	}

	var commands []destructive.Command
	switch {
	case dup.Status != models.StatusCanceled:
		command, err := subscriptions.CancellationCommand(ctx, dup, reason, true, false, false)
		if err != nil {
			return err
		}
		commands = append(commands, command)
	case plan.stop != nil:
		commands = append(commands, *plan.stop)
	}
	for _, id := range refunds {
		key := incidentRefundKey(incident.ID, id, plan.attempt)
		if found, err := billingSvc.RefundReplayed(ctx, id, key); err != nil {
			return err
		} else if found {
			continue
		}
		command, err := billingSvc.RefundCommand(ctx, id, request, key)
		if err != nil {
			return err
		}
		commands = append(commands, command)
	}
	if len(commands) > 0 {
		actions, err := r.State.DestructiveAdmissions.AdmitBatch(ctx, commands)
		if err != nil {
			return err
		}
		original := r.Request
		r.Request = original.WithContext(destructive.BindPreparedActions(original.Context(), actions))
		defer func() { r.Request = original }()
		ctx = r.Request.Context()
	}

	result["subscription_id"], result["kept_subscription_id"] = dupID.String(), keptID.String()
	if dup.Status == models.StatusCanceled {
		result["cancel"] = "noop_already_canceled"
		if plan.stop != nil {
			if _, err := stopProviderSchedule(r, incident, *plan.stop, dup, notes); err != nil {
				return fmt.Errorf("stop %s at its provider: %w", dupID, err)
			}
			result["provider_cancel"] = "queued"
		}
	} else {
		if err := r.State.AdminSubscriptionService.CancelDuplicate(ctx, dup, reason); err != nil {
			return fmt.Errorf("cancel %s: %w", dupID, err)
		}
		result["cancel"] = "canceled"
		if dup.RailSubscriptionID != "" {
			result["provider_cancel"] = "queued"
		}
	}
	outcomes := make([]map[string]any, 0, len(refunds)+len(atCCBill))
	defer func() { result["refunds"] = outcomes }()
	for id, why := range atCCBill {
		outcomes = append(outcomes, map[string]any{"payment_id": billing.PaymentID(id).String(), "refund": "refused", "error": why})
	}
	for _, id := range refunds {
		outcome := map[string]any{"payment_id": billing.PaymentID(id).String()}
		refund, settled, err := billingSvc.ExecuteRefund(ctx, id, request, incidentRefundKey(incident.ID, id, plan.attempt))
		var refused *api.APIError
		switch {
		case err != nil && (refusalOf(err) != nil || errors.As(err, &refused)):
			outcome["refund"], outcome["error"] = "refused", err.Error()
		case err != nil:
			outcomes = append(outcomes, outcome)
			return fmt.Errorf("refund payment %s: %w", billing.PaymentID(id), err)
		case !settled:
			outcome["refund"] = "queued"
		default:
			outcome["refund"] = "completed"
		}
		if refund != nil {
			outcome["amount"] = string(moneyutil.FormatWire(-refund.Amount, refund.Currency))
		}
		outcomes = append(outcomes, outcome)
	}
	return nil
}
