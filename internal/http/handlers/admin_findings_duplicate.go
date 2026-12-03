package handlers

import (
	"errors"
	"fmt"
	"strconv"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/destructive"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/reconcile"
	billingservice "github.com/open-rails/openrails/internal/service"
)

// executeCancelDuplicate cancels a subscription that bills one account a
// second time beside the one kept (one customer, or customers sharing an
// email: each keeps its own), now and as the merchant's, and refunds
// each of its charges from when the kept one began. The cancel and refunds
// are admitted together. While destructive provider actions are disarmed the
// cancel lands and its provider stop waits for arming; while writes are
// read-only the stop and the refunds wait on the intent ledger: the approval
// stands and the writes are held. Each refund's outcome is reported; one the
// provider refuses leaves the others standing.
func executeCancelDuplicate(r *httprequest.Request, finding reconcile.FindingRecord, params map[string]any, notes string, result map[string]any) error {
	dupID, err := paramTypedID(params, "subscription_id", billing.ParseSubscriptionID)
	if err != nil {
		return err
	}
	keptID, err := paramTypedID(params, "kept_subscription_id", billing.ParseSubscriptionID)
	if err != nil {
		return err
	}
	if r.State.DB == nil || r.State.AdminSubscriptionService == nil || r.State.SubscriptionService == nil || r.State.PaymentService == nil {
		return errors.New("subscription and payment services unavailable")
	}
	if r.State.DestructiveAdmissions == nil {
		return errors.New("destructive finding admission is not wired")
	}
	ctx := r.Request.Context()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	dup, err := r.State.SubscriptionService.GetByID(ctx, dupID.UUID())
	if err != nil {
		return paramErrorf("duplicate subscription %s not found", dupID)
	}
	kept, err := r.State.SubscriptionService.GetByID(ctx, keptID.UUID())
	if err != nil {
		return paramErrorf("kept subscription %s not found", keptID)
	}
	if !kept.Status.Live() {
		return paramErrorf("%s, the subscription kept, has ended: dismiss this record instead", keptID)
	}
	since := kept.CreatedAt
	if kept.StartedAt != nil {
		since = *kept.StartedAt
	}
	charges, err := r.State.DB.Gen(ctx).DuplicateSubscriptionCharges(ctx, gen.DuplicateSubscriptionChargesParams{MerchantID: mid.UUID(), SubscriptionID: dup.ID, Since: since})
	if err != nil {
		return fmt.Errorf("read the charges of %s: %w", dupID, err)
	}
	// CCBill refunds are made at CCBill: each is reported refused.
	var refunds, atCCBill []uuid.UUID
	for _, c := range charges {
		switch {
		case c.Amount <= c.Returned:
		case models.DerefStr(c.Rail) == string(models.RailCCBill):
			atCCBill = append(atCCBill, c.ID)
		default:
			refunds = append(refunds, c.ID)
		}
	}
	reason := "duplicate of " + keptID.String() + " (finding " + billing.FindingID(finding.ID).String() + ")"
	if notes != "" {
		reason += ": " + notes
	}
	request := billing.RefundPaymentParams{Full: true, Reason: reason, RefundReason: billing.RefundDuplicate}
	billingSvc, err := billingservice.New(r.Log, r.State)
	if err != nil {
		return err
	}

	var commands []destructive.Command
	if dup.Status != models.StatusCanceled {
		command, err := subscriptions.CancellationCommand(ctx, dup, reason, true, false, false)
		if err != nil {
			return err
		}
		commands = append(commands, command)
	}
	for _, id := range refunds {
		key := findingRefundKey(finding.ID, id)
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
	for _, id := range atCCBill {
		outcomes = append(outcomes, map[string]any{"payment_id": billing.PaymentID(id).String(), "refund": "refused",
			"error": "refund it at CCBill: " + ccbill.ErrRefundUnsupported.Error()})
	}
	for _, id := range refunds {
		outcome := map[string]any{"payment_id": billing.PaymentID(id).String()}
		refund, settled, err := billingSvc.ExecuteRefund(ctx, id, request, findingRefundKey(finding.ID, id))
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
			outcome["amount"] = strconv.FormatInt(-refund.Amount, 10)
		}
		outcomes = append(outcomes, outcome)
	}
	return nil
}
