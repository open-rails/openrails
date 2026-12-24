package handlers

import (
	"errors"
	"fmt"
	"time"

	safecast "github.com/ccoveille/go-safecast/v2"
	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/merchant"
	solanamodule "github.com/open-rails/openrails/internal/modules/solana"
	"github.com/open-rails/openrails/internal/modules/solana/recurring"
	"github.com/open-rails/openrails/internal/modules/solana/solanasubs"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

func authorizeSolanaTierChange(r *httprequest.Request, subscriptionID uuid.UUID) (*models.Subscription, error) {
	if r.State.SubscriptionRepo == nil || r.State.PriceService == nil || r.State.ProductService == nil {
		return nil, api.Coded(billing.CodeServiceUnavailable, "subscriptions are not configured")
	}
	scope, ok := r.CustomerScope()
	if !ok {
		return nil, api.Coded(billing.CodeAuthenticationRequired, "")
	}

	// Authorize: the acting user must own the OLD lifecycle subscription.
	oldSub, err := r.State.SubscriptionRepo.GetByID(r.Request.Context(), subscriptionID)
	if err != nil {
		if db.IsNotFound(err) {
			return nil, api.Coded(billing.CodeResourceNotFound, "subscription not found").WithParam("subscription")
		}
		return nil, fmt.Errorf("load subscription: %w", err)
	}
	if oldSub.CustomerID != scope.Customer().UUID() {
		return nil, api.Coded(billing.CodeResourceNotFound, "subscription not found").WithParam("subscription")
	}
	if oldSub.Rail != models.RailSolana {
		return nil, api.Coded(billing.CodeSubscriptionChangeUnsupportedOnRail, "subscription is not a Solana subscription")
	}
	return oldSub, nil
}

// nowOrDefault reads the clock the collector uses (so tests can
// pin time), falling back to wall-clock.
func nowOrDefault(r *httprequest.Request) time.Time {
	if r.State != nil && r.State.Collector != nil {
		return timeutil.FirstClock(r.State.Collector.Clock()).Now()
	}
	return r.Clock.Now()
}

// solanaTierChange is change on the Solana rail: one atomic on-chain
// transaction the customer's wallet signs (cancel the old subscription,
// subscribe to the new plan, and for an upgrade the prorated pull), co-signed
// by the new plan's cranker. Without a signature it records the pending change
// and answers requires_action with the transaction. OpenRails then finds the
// landed transaction on chain itself and records the switch; a request
// repeated with the signature only makes it look now, and answers succeeded
// with the new subscription. Nothing is recorded before the chain confirms it.
func solanaTierChange(r *httprequest.Request, subscriptionID uuid.UUID, priceID, signature string) {
	if r.State.SolanaPrepareTierChangeService == nil || !r.State.SolanaRebillingArmed() || r.State.SolanaRPCResolver == nil || r.State.SubscriptionLifecycleService == nil || r.State.PaymentService == nil || r.State.DB == nil {
		r.ErrorCode(billing.CodeServiceUnavailable, "Solana recurring billing is not configured")
		return
	}
	oldSub, err := authorizeSolanaTierChange(r, subscriptionID)
	if err != nil {
		writeRefusal(r, err, "tier change request failed")
		return
	}
	changes := r.State.SolanaPlanChanges(r.State.Clock)
	ctx := db.WithPSPID(r.Request.Context(), oldSub.PspID)
	if signature != "" {
		target, err := billing.ParsePriceID(priceID)
		if err != nil || target.IsZero() {
			r.APIError(api.Coded(billing.CodeInvalidParam, "invalid price_id").WithParam("price_id"))
			return
		}
		targetPrice, err := r.State.PriceService.GetByPublicID(r.Request.Context(), target)
		if err != nil {
			writeRefusal(r, err, "tier change request failed")
			return
		}
		// The chain may have been read already: the recorded change answers.
		result, err := recurring.ReplayTierChange(oldSub, targetPrice.ID, signature)
		if err == nil && result == nil {
			result, err = changes.Hint(ctx, subscriptionID, targetPrice.ID, signature)
		}
		if errors.Is(err, recurring.ErrPaymentNotLanded) {
			r.APIError(api.Coded(billing.CodeSubscriptionChangeInFlight, "the plan change's transaction is not final on-chain yet; confirm again shortly"))
			return
		}
		if err != nil {
			r.APIError(solanaClientError(r.Log, err))
			return
		}
		out, err := solanaTierChangeResponse(result.Receipt, target)
		if err != nil {
			r.InternalError("failed to show the plan change", err)
			return
		}
		r.SuccessJSON(out)
		return
	}
	merchantID, err := merchant.Require(ctx)
	if err != nil {
		r.ErrorCode(billing.CodeInternalError, "no merchant resolved on request")
		return
	}
	// The change's transaction carries the cranker's signature, which moves
	// money: none is prepared while the merchant writes nothing.
	if posture := (controls.View{DB: r.State.DB}).Posture(ctx, merchantID.UUID()); posture.ReadOnly() {
		r.APIError(api.Coded(billing.CodeProviderWritesDisabled, "the merchant is not taking payments right now"))
		return
	}
	// Refuse before lazily minting any target Plan PDA if a renewal pull or
	// another pending change already owns this subscription.
	if err := solanasubs.ChangeAdmissible(ctx, r.State.DB, subscriptionID, nowOrDefault(r).UTC()); errors.Is(err, solanasubs.ErrChangeRefused) {
		r.APIError(api.Coded(billing.CodeSubscriptionChangeProviderConflict, err.Error()))
		return
	} else if err != nil {
		r.InternalError("check pending plan change", err)
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	resolved, err := svc.ResolveSolanaTierChange(r.Request.Context(), oldSub, priceID)
	if err != nil {
		writeRefusal(r, err, "tier change request failed")
		return
	}
	now := nowOrDefault(r).UTC()
	old := billing.SubscriptionID(subscriptionID)
	var money moneyutil.Wire
	out := billing.SubscriptionChange{
		Status:           "requires_action",
		Effective:        "period_end",
		PriceID:          resolved.NewPrice.PublicID,
		Rail:             billing.RailSolana,
		SubscriptionID:   &old,
		Currency:         catalog.Currency(resolved.NewPrice.Currency),
		AmountDueNow:     "0",
		NextChargeAmount: money.Amount(resolved.NewRecurringFiat, resolved.NewPrice.Currency),
		NextChargeDate:   resolved.OldSub.CurrentPeriodEndsAt,
	}
	if resolved.IsUpgrade {
		periodHours, err := safecast.Convert[int64](resolved.NewTerms.Period)
		if err != nil {
			r.ErrorCode(billing.CodeInternalError, "the target plan's period is out of range")
			return
		}
		out.Effective, out.AmountDueNow = "now", money.Amount(resolved.FirstChargeMicros, resolved.NewPrice.Currency)
		next := now.Add(time.Duration(periodHours) * time.Hour)
		out.NextChargeDate = &next
	} else if resolved.OldSub.CurrentPeriodEndsAt == nil {
		// A downgrade takes over at the end of the paid period.
		r.APIError(api.Coded(billing.CodeSubscriptionChangeProviderConflict, "the subscription has no paid period to finish"))
		return
	}
	if money.Err != nil {
		r.InternalError("failed to show the plan change", money.Err)
		return
	}
	reference, err := solanamodule.GenerateReference()
	if err != nil {
		r.InternalError("generate the change's reference", err)
		return
	}
	prep, err := r.State.SolanaPrepareTierChangeService.Prepare(ctx, recurring.PrepareTierChangeInput{
		MerchantID:           merchantID,
		SubscriberWallet:     resolved.OldRow.SubscriberWallet,
		MintSymbol:           resolved.NewTerms.MintSymbol,
		OldPlanPDA:           resolved.OldRow.PlanPDA,
		OldSubscriptionPDA:   resolved.OldRow.SubscriptionPDA,
		NewPlanOwner:         resolved.NewTerms.Owner,
		Treasury:             resolved.NewTreasury(),
		NewPlanID:            resolved.NewTerms.PlanID,
		NewAmountBaseUnits:   resolved.NewTerms.Amount,
		NewPeriodHours:       resolved.NewTerms.Period,
		NewPlanCreatedAt:     resolved.NewTerms.CreatedAt,
		IsUpgrade:            resolved.IsUpgrade,
		FirstChargeBaseUnits: resolved.FirstChargeBaseUnits,
		FirstChargeMicros:    resolved.FirstChargeMicros,
		Currency:             resolved.NewPrice.Currency,
		Reference:            reference,
	})
	if err != nil {
		r.APIError(solanaClientError(r.Log, err))
		return
	}
	// The agreement is durable before the wallet can sign: whatever becomes of
	// this response, a transaction that lands is found by its reference.
	if err := changes.Record(ctx, merchantID.UUID(), resolved.OldSub.PspID, solanasubs.Change{
		Reference: reference, LastValidBlockHeight: prep.LastValidBlockHeight,
		OldSubscriptionID: subscriptionID, CustomerID: resolved.OldSub.CustomerID, OldPeriodEndsAt: resolved.OldSub.CurrentPeriodEndsAt,
		PriceID: resolved.NewPrice.ID, ProductID: resolved.NewPrice.ProductID, NewSubscriptionPDA: prep.NewSubscriptionPDA,
		PlanOwner: resolved.NewTerms.Owner, Treasury: resolved.NewTreasury(), PlanID: resolved.NewTerms.PlanID, MintSymbol: resolved.NewTerms.MintSymbol,
		AmountBaseUnits: resolved.NewTerms.Amount, PeriodHours: resolved.NewTerms.Period, PlanCreatedAt: resolved.NewTerms.CreatedAt,
		Amount: resolved.NewRecurringFiat, Currency: resolved.NewPrice.Currency,
		Upgrade: resolved.IsUpgrade, FirstChargeBaseUnits: resolved.FirstChargeBaseUnits, FirstChargeMicros: resolved.FirstChargeMicros,
		PreparedAt: now,
	}); errors.Is(err, solanasubs.ErrChangeRefused) {
		r.APIError(api.Coded(billing.CodeSubscriptionChangeProviderConflict, err.Error()))
		return
	} else if err != nil {
		r.InternalError("record the pending plan change", err)
		return
	}
	out.NextAction = &billing.NextAction{Type: "solana_sign_transactions", Transactions: []string{prep.Transaction}}
	r.SuccessJSON(out)
}

func solanaTierChangeResponse(receipt *models.SolanaTierChangeReceipt, priceID billing.PriceID) (billing.SubscriptionChange, error) {
	id := billing.SubscriptionID(receipt.SubscriptionID)
	var money moneyutil.Wire
	out := billing.SubscriptionChange{
		Status: "succeeded", Effective: "period_end", PriceID: priceID,
		Rail: billing.RailSolana, SubscriptionID: &id, Currency: catalog.Currency(receipt.Currency),
		AmountDueNow: money.Amount(receipt.AmountDueNow, receipt.Currency), NextChargeAmount: money.Amount(receipt.NextChargeAmount, receipt.Currency),
		NextChargeDate: &receipt.NextChargeDate,
	}
	if receipt.IsUpgrade {
		out.Effective = "now"
	}
	return out, money.Err
}
