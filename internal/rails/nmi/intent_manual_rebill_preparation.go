package nmi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"

	"github.com/open-rails/openrails/internal/modules/subscriptions"

	"github.com/open-rails/openrails/internal/db/gen"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/intents"
)

func snapshotRebillPreparation(in gen.BillingAction, p subscriptions.ManualRebillPayload, remote nmiint.V5Subscription) (intents.RebillPreparation, error) {
	var out intents.RebillPreparation
	if remote.ID != p.RailSubscriptionID || remote.CustomerVaultID != p.Instrument.RailCustomerRef || remote.Plan == nil || strings.TrimSpace(remote.NextBillingDate) == "" || strings.TrimSpace(remote.Plan.ID) == "" {
		return out, errors.New("provider subscription does not match the accepted recurring obligation")
	}
	if strings.TrimSpace(remote.DelayedCondition) != "active" {
		return out, errors.New("provider subscription is not active")
	}
	// This provider boolean arrives as false, "0", or numeric 0. Its text
	// form avoids routing any monetary value through floating-point arithmetic.
	switch fmt.Sprint(remote.PausedSubscription) {
	case "false", "0":
	default:
		return out, errors.New("provider subscription is paused or has no qualified pause state")
	}
	if _, err := nmiint.SubscriptionAmountMinor(remote, p.Renewal.Currency); err != nil {
		return out, err
	}
	binding, err := intents.CollectionBinding(in)
	if err != nil {
		return out, err
	}
	out = intents.RebillPreparation{
		Binding:         binding,
		SubscriptionID:  remote.ID,
		CustomerVaultID: remote.CustomerVaultID,
		Amount:          remote.Amount,
		NextBillingDate: remote.NextBillingDate,
		Plan: intents.RebillPlanSnapshot{
			Object:         remote.Plan.Object,
			ID:             remote.Plan.ID,
			PlanName:       remote.Plan.PlanName,
			PlanAmount:     remote.Plan.PlanAmount,
			PlanPayments:   remote.Plan.PlanPayments,
			DayFrequency:   remote.Plan.DayFrequency,
			MonthFrequency: remote.Plan.MonthFrequency,
			DayOfMonth:     remote.Plan.DayOfMonth,
		},
	}
	if err := intents.ValidateRebillPreparation(p, out); err != nil {
		return out, err
	}
	return out, nil
}

func (h *ManualRebillHandler) prepareProvider(ctx context.Context, in gen.BillingAction, p subscriptions.ManualRebillPayload, client *nmiint.NMIClient) error {
	accountMerchant, accountPSP := client.AccountIdentity()
	if accountMerchant != in.MerchantID || accountPSP != *in.PspID {
		return errors.New("rebill client is armed for another provider account")
	}
	remote, found, err := client.GetSubscription(ctx, p.RailSubscriptionID)
	if err != nil {
		return err
	}
	if !found {
		return errors.New("provider recurring obligation is not visible")
	}
	observed, err := snapshotRebillPreparation(in, p, remote)
	if err != nil {
		return err
	}
	frozen, retained, err := intents.LoadRebillPreparation(in)
	if err != nil {
		return err
	}
	if !retained {
		raw, err := json.Marshal(observed)
		if err != nil {
			return err
		}
		token, err := intents.ClaimTokenForRow(ctx, in)
		if err != nil {
			return err
		}
		writeCtx, cancel := intents.LedgerWriteContext(ctx)
		defer cancel()
		n, err := h.DB.Gen(writeCtx).RetainProviderIntentRebillPreparation(writeCtx, gen.RetainProviderIntentRebillPreparationParams{ID: in.ID, MerchantID: in.MerchantID, PspID: *in.PspID, Payload: in.Payload, ClaimToken: token, Preparation: raw})
		if err != nil {
			return err
		}
		if n != 1 {
			return intents.ErrClaimLost
		}
		current, err := intents.NewStore(h.DB).Get(writeCtx, in.ID)
		if err != nil {
			return err
		}
		frozen, retained, err = intents.LoadRebillPreparation(current)
		if err != nil {
			return err
		}
		if !retained {
			return errors.New("provider preparation was not retained")
		}
	}
	// Amount is the only field preparation may deliberately change. All
	// identifying, schedule and finite-installment facts remain the first read.
	comparison := observed
	comparison.Amount, comparison.Plan.PlanAmount = frozen.Amount, frozen.Plan.PlanAmount
	if !reflect.DeepEqual(comparison, frozen) {
		return errors.New("provider recurring preconditions changed after acceptance")
	}
	actual, err := nmiint.SubscriptionAmountMinor(remote, p.Renewal.Currency)
	if err != nil {
		return err
	}
	if actual == p.AmountMinor {
		return nil
	}
	if p.Renewal.PriceID == p.Renewal.FromPriceID {
		return errors.New("provider amount contradicts the accepted recurring price")
	}
	initial, err := nmiint.SubscriptionAmountMinor(nmiint.V5Subscription{ID: frozen.SubscriptionID, Amount: frozen.Amount, Plan: &nmiint.V5Plan{
		Object: frozen.Plan.Object, ID: frozen.Plan.ID, PlanName: frozen.Plan.PlanName, PlanAmount: frozen.Plan.PlanAmount,
		PlanPayments: frozen.Plan.PlanPayments, DayFrequency: frozen.Plan.DayFrequency, MonthFrequency: frozen.Plan.MonthFrequency, DayOfMonth: frozen.Plan.DayOfMonth,
	}}, p.Renewal.Currency)
	if err != nil || actual != initial {
		return errors.New("provider amount changed independently of this preparation")
	}
	wireAmount, err := nmiint.WireAmount(p.AmountMinor, p.Renewal.Currency)
	if err != nil {
		return err
	}
	count, _ := strconv.Atoi(strings.TrimSpace(frozen.Plan.PlanPayments))
	if _, err := client.UpdateRecurringSubscription(ctx, p.RailSubscriptionID, wireAmount, count); err != nil {
		return fmt.Errorf("prepare recurring amount: %w", err)
	}
	after, found, err := client.GetSubscription(ctx, p.RailSubscriptionID)
	if err != nil {
		return err
	}
	if !found {
		return errors.New("provider recurring obligation disappeared after preparation")
	}
	prepared, err := snapshotRebillPreparation(in, p, after)
	if err != nil {
		return err
	}
	prepared.Amount, prepared.Plan.PlanAmount = frozen.Amount, frozen.Plan.PlanAmount
	if !reflect.DeepEqual(prepared, frozen) {
		return errors.New("provider schedule changed during amount preparation")
	}
	amount, err := nmiint.SubscriptionAmountMinor(after, p.Renewal.Currency)
	if err != nil || amount != p.AmountMinor {
		return errors.New("provider did not converge to the accepted recurring amount")
	}
	return nil
}
