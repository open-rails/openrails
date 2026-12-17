package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	safecast "github.com/ccoveille/go-safecast/v2"
	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	solanamodule "github.com/open-rails/openrails/internal/modules/solana"
	"github.com/open-rails/openrails/internal/modules/solana/recurring"
	"github.com/open-rails/openrails/internal/modules/solana/solanasubs"
	solanatokens "github.com/open-rails/openrails/internal/modules/solana/tokens"
	"github.com/open-rails/openrails/internal/modules/tax"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// resolvedTierChange holds the server-resolved facts both tier-change endpoints
// need: the OLD lifecycle subscription + its stored on-chain row, the NEW price +
// its canonical plan terms, the upgrade/downgrade direction, and (for an upgrade)
// the Model-B prorated first charge in token base units.
type resolvedTierChange struct {
	oldSub           *models.Subscription
	oldRow           *models.SolanaSubscription
	newPrice         *models.Price
	newRecurringFiat int64
	newTerms         solanaResolvedPlanTerms
	isUpgrade        bool
	// firstChargeMicros and firstChargeBaseUnits are the Model-B prorated
	// first pull for an upgrade (fiat micros, token base units); 0 for a
	// downgrade.
	firstChargeMicros    int64
	firstChargeBaseUnits uint64
}

// newTreasury is where the new plan pays: the treasury it was published
// with, or the subscription's own.
func (r *resolvedTierChange) newTreasury() string {
	if r.newTerms.treasury != "" {
		return r.newTerms.treasury
	}
	return r.oldRow.Treasury
}

type solanaResolvedPlanTerms struct {
	planID     uint64
	mintSymbol string
	amount     uint64
	period     uint64
	createdAt  int64
	// owner is the plan's owner; treasury the destination it was published
	// with.
	owner    string
	treasury string
}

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

func resolveSolanaTierChange(r *httprequest.Request, oldSub *models.Subscription, newPriceIDStr string) (*resolvedTierChange, error) {
	subscriptionID := oldSub.ID

	// Load the OLD on-chain row (subscriber/merchant identifiers for the atomic tx).
	oldRow, err := solanasubs.NewSolanaSubscriptionRepo(r.State.DB).GetBySubscriptionID(r.Request.Context(), subscriptionID)
	if err != nil || oldRow == nil {
		return nil, api.Coded(billing.CodeSubscriptionChangeProviderConflict, "no on-chain record for this subscription")
	}

	// Resolve the NEW price + its published plan terms.
	typedNewPriceID, err := billing.ParsePriceID(newPriceIDStr)
	if err != nil || typedNewPriceID.IsZero() {
		return nil, api.Coded(billing.CodeInvalidParam, "invalid price_id").WithParam("price_id")
	}
	newPrice, err := r.State.PriceService.GetByPublicID(r.Request.Context(), typedNewPriceID)
	if err != nil || newPrice == nil {
		return nil, api.Coded(billing.CodeResourceNotFound, "target price not found").WithParam("price")
	}
	if !newPrice.IsPurchasable() {
		return nil, api.Coded(billing.CodeSubscriptionChangeTargetInactive, "target price is not available")
	}

	// Load OLD + NEW products: SolanaTierChange decides the change before any
	// lazy on-chain Plan PDA is minted.
	oldPrice, err := r.State.PriceService.GetByID(r.Request.Context(), oldSub.PriceID)
	if err != nil || oldPrice == nil {
		return nil, fmt.Errorf("load current price: %w", errors.Join(err, errNilRow))
	}
	newProduct, err := r.State.ProductService.GetByID(r.Request.Context(), newPrice.ProductID)
	if err != nil || newProduct == nil {
		return nil, api.Coded(billing.CodeResourceNotFound, "target product not found").WithParam("product")
	}
	oldProduct, err := r.State.ProductService.GetByID(r.Request.Context(), oldPrice.ProductID)
	if err != nil || oldProduct == nil {
		return nil, fmt.Errorf("load current product: %w", errors.Join(err, errNilRow))
	}
	if newPrice.ProviderOwned || !newPrice.IsRecurring() || !newPrice.SellsVia(catalog.SellViaSolana) ||
		newPrice.Amount <= 0 || newPrice.CustomerAmount != nil || newPrice.Quantity != nil ||
		!strings.EqualFold(newPrice.Currency, "USD") ||
		newPrice.BillingIntervalHours == nil || *newPrice.BillingIntervalHours <= 0 || *newPrice.BillingIntervalHours > 8760 ||
		newProduct.CreditGrant != nil {
		return nil, api.Coded(billing.CodeSubscriptionChangeRequiresLinkedPlan, "target price is not configured for Solana recurring billing")
	}
	isUpgrade, err := checkout.SolanaTierChange(oldSub, oldProduct, newProduct, oldPrice, newPrice)
	if err != nil {
		return nil, err
	}

	ctx := db.WithPSPID(r.Request.Context(), oldSub.PspID)
	merchantID, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	mintSymbol := strings.TrimSpace(oldRow.MintSymbol)
	if mintSymbol == "" {
		mintSymbol = solanatokens.USDC
	}
	decimals, err := solanamodule.RequireTokenDecimals(ctx, r.State.RailConfigs, mintSymbol, r.State.SolanaMintDecimals)
	if err != nil {
		return nil, solanaFailure(r.Log, err, "resolve token decimals")
	}
	treasury := oldRow.Treasury
	if r.State.SolanaPlanService != nil {
		if t, terr := r.State.SolanaPlanService.Treasury(ctx, merchantID); terr == nil && !t.IsZero() {
			treasury = t.String()
		}
	}
	now := nowOrDefault(r)
	newRecurringFiat := newPrice.Amount
	if exclTax, terr := calculateSolanaTierChangeExclusiveTax(ctx, r.State.DB, r.Log, oldSub, newProduct, newPrice, newPrice.Amount, now); terr != nil {
		return nil, terr
	} else if exclTax > 0 {
		newRecurringFiat += exclTax
	}
	newAmountBaseUnits, err := solanamodule.FiatMicrosToBaseUnitsAtPeg(moneyutil.Micros(newRecurringFiat), mintSymbol, decimals)
	if err != nil {
		return nil, solanaFailure(r.Log, err, "convert target recurring amount")
	}
	periodHours, err := safecast.Convert[uint64](*newPrice.BillingIntervalHours)
	if err != nil {
		return nil, api.Coded(billing.CodeSubscriptionChangeRequiresLinkedPlan, "target price has an invalid Solana recurring interval")
	}
	if r.State.SolanaPlanService == nil {
		return nil, api.Coded(billing.CodeServiceUnavailable, "Solana recurring billing is not configured")
	}
	handle, err := r.State.SolanaPlanService.ResolvePlan(ctx, recurring.NewDBPlanStore(r.State.DB), recurring.ResolvePlanInput{
		MerchantID:       merchantID,
		PSPID:            oldSub.PspID,
		SubscriberWallet: oldRow.SubscriberWallet,
		TokenSymbol:      mintSymbol,
		AmountBaseUnits:  newAmountBaseUnits,
		AmountDecimals:   decimals,
		PeriodHours:      periodHours,
		Treasury:         treasury,
	})
	if err != nil {
		return nil, solanaFailure(r.Log, err, "resolve target solana plan")
	}
	newTerms := solanaResolvedPlanTerms{
		planID:     handle.PlanID,
		mintSymbol: handle.MintSymbol,
		amount:     handle.AmountBaseUnits,
		period:     handle.PeriodHours,
		createdAt:  handle.CreatedAt,
		owner:      handle.MerchantAddress,
		treasury:   handle.Treasury,
	}

	out := &resolvedTierChange{
		oldSub:           oldSub,
		oldRow:           oldRow,
		newPrice:         newPrice,
		newRecurringFiat: newRecurringFiat,
		newTerms:         newTerms,
		isUpgrade:        isUpgrade,
	}

	if isUpgrade {
		quote, err := checkout.QuoteSolanaUpgrade(ctx, r.State.DB, oldSub, oldPrice, newPrice, now)
		if err != nil {
			return nil, err
		}
		firstChargeMicros := quote.ChargeNow
		if exclTax, terr := calculateSolanaTierChangeExclusiveTax(ctx, r.State.DB, r.Log, oldSub, newProduct, newPrice, firstChargeMicros, now); terr != nil {
			return nil, terr
		} else if exclTax > 0 {
			firstChargeMicros = min(firstChargeMicros+exclTax, newRecurringFiat)
		}
		firstChargeBaseUnits, err := solanamodule.FiatMicrosToStablecoinBaseUnits(
			ctx, r.Log, moneyutil.Micros(firstChargeMicros), newTerms.mintSymbol, decimals, r.State.SolanaPriceProvider,
		)
		if err != nil {
			return nil, solanaFailure(r.Log, err, "convert the first charge")
		}
		// A genuine upgrade can round to 0 base units only when the unused old credit
		// fully covers the new price; we still need a non-zero pull to activate the
		// new on-chain subscription, so charge the smallest unit (a fraction of a
		// cent) in that degenerate case.
		if firstChargeBaseUnits == 0 {
			firstChargeBaseUnits = 1
		}
		out.firstChargeMicros = firstChargeMicros
		out.firstChargeBaseUnits = firstChargeBaseUnits
	}

	return out, nil
}

func calculateSolanaTierChangeExclusiveTax(ctx context.Context, d *db.DB, logger *slog.Logger, oldSub *models.Subscription, newProduct *models.Product, newPrice *models.Price, taxableAmount int64, now time.Time) (int64, error) {
	if d == nil || taxableAmount <= 0 {
		return 0, nil
	}
	cfg, ok, err := merchantconfig.NewStore(d).Get(ctx)
	if err != nil {
		return 0, fmt.Errorf("load merchant tax settings: %w", err)
	}
	if !ok || cfg.Tax.Mode == "" || cfg.Tax.Mode == billing.TaxModeNone {
		return 0, nil
	}
	q := d.Gen(ctx)
	var (
		custAddr  *billing.TaxAddress
		custTaxID *billing.TaxID
		exempt    = billing.TaxExemptNone
	)
	if cust, err := q.GetCustomer(ctx, gen.GetCustomerParams{MerchantID: oldSub.MerchantID, ID: oldSub.CustomerID}); err == nil {
		custAddr = tax.ParseStoredAddress(cust.TaxAddress)
		custTaxID = tax.TaxIDFromCustomer(cust.TaxIDType, cust.TaxIDValue)
		if e := billing.TaxExempt(cust.TaxExempt); e.Valid() {
			exempt = e
		}
	} else if !db.IsNotFound(err) {
		return 0, err
	}
	if custAddr == nil {
		if raw, err := q.GetSubscriptionLastInvoiceTaxAddress(ctx, gen.GetSubscriptionLastInvoiceTaxAddressParams{
			MerchantID:     oldSub.MerchantID,
			SubscriptionID: oldSub.ID,
		}); err == nil && len(raw) > 0 {
			custAddr = tax.ParseStoredAddress(raw)
		} else if err != nil && !db.IsNotFound(err) {
			return 0, err
		}
	}
	taxCode := ""
	if newProduct != nil && newProduct.TaxCode != nil {
		taxCode = *newProduct.TaxCode
	}
	custName, custEmail := tax.LoadCustomerContact(ctx, q, oldSub.MerchantID, oldSub.CustomerID)
	var extCalc billing.TaxCalculator
	if c, ok := d.TaxCalculator().(billing.TaxCalculator); ok {
		extCalc = c
	}
	calc, err := tax.Calculate(ctx, q, logger, cfg.Tax, extCalc, tax.Input{
		MerchantID:          oldSub.MerchantID,
		CustomerID:          oldSub.CustomerID,
		Currency:            newPrice.Currency,
		CalculatedAt:        now,
		CustomerName:        custName,
		CustomerEmail:       custEmail,
		SettlementCurrency:  solanatokens.USDC,
		AllowMissingAddress: true,
		Valuator:            tax.ValuatorFrom(d.TaxValuator()),
		Address:             custAddr,
		CustomerTaxID:       custTaxID,
		TaxExempt:           exempt,
		Lines: []tax.LineInput{{
			Position:      0,
			ProductID:     newPrice.ProductID,
			ProductKey:    newProduct.Key,
			PriceID:       newPrice.PublicID,
			TaxCode:       taxCode,
			Description:   newProduct.DisplayName,
			Quantity:      1,
			TaxableAmount: taxableAmount,
		}},
	})
	if err != nil {
		return 0, err
	}
	if calc == nil {
		return 0, nil
	}
	return calc.TaxAmount, nil
}

var errNilRow = errors.New("no row")

// solanaFailure is a transient outage's refusal, or err as an internal
// failure.
func solanaFailure(logger *slog.Logger, err error, step string) error {
	if refusal := solanaUnavailable(logger, err); refusal != nil {
		return refusal
	}
	return fmt.Errorf("%s: %w", step, err)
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
	resolved, err := resolveSolanaTierChange(r, oldSub, priceID)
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
		PriceID:          resolved.newPrice.PublicID,
		Rail:             billing.RailSolana,
		SubscriptionID:   &old,
		Currency:         catalog.Currency(resolved.newPrice.Currency),
		AmountDueNow:     "0",
		NextChargeAmount: money.Amount(resolved.newRecurringFiat, resolved.newPrice.Currency),
		NextChargeDate:   resolved.oldSub.CurrentPeriodEndsAt,
	}
	if resolved.isUpgrade {
		periodHours, err := safecast.Convert[int64](resolved.newTerms.period)
		if err != nil {
			r.ErrorCode(billing.CodeInternalError, "the target plan's period is out of range")
			return
		}
		out.Effective, out.AmountDueNow = "now", money.Amount(resolved.firstChargeMicros, resolved.newPrice.Currency)
		next := now.Add(time.Duration(periodHours) * time.Hour)
		out.NextChargeDate = &next
	} else if resolved.oldSub.CurrentPeriodEndsAt == nil {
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
		SubscriberWallet:     resolved.oldRow.SubscriberWallet,
		MintSymbol:           resolved.newTerms.mintSymbol,
		OldPlanPDA:           resolved.oldRow.PlanPDA,
		OldSubscriptionPDA:   resolved.oldRow.SubscriptionPDA,
		NewPlanOwner:         resolved.newTerms.owner,
		Treasury:             resolved.newTreasury(),
		NewPlanID:            resolved.newTerms.planID,
		NewAmountBaseUnits:   resolved.newTerms.amount,
		NewPeriodHours:       resolved.newTerms.period,
		NewPlanCreatedAt:     resolved.newTerms.createdAt,
		IsUpgrade:            resolved.isUpgrade,
		FirstChargeBaseUnits: resolved.firstChargeBaseUnits,
		FirstChargeMicros:    resolved.firstChargeMicros,
		Currency:             resolved.newPrice.Currency,
		Reference:            reference,
	})
	if err != nil {
		r.APIError(solanaClientError(r.Log, err))
		return
	}
	// The agreement is durable before the wallet can sign: whatever becomes of
	// this response, a transaction that lands is found by its reference.
	if err := changes.Record(ctx, merchantID.UUID(), resolved.oldSub.PspID, solanasubs.Change{
		Reference: reference, LastValidBlockHeight: prep.LastValidBlockHeight,
		OldSubscriptionID: subscriptionID, CustomerID: resolved.oldSub.CustomerID, OldPeriodEndsAt: resolved.oldSub.CurrentPeriodEndsAt,
		PriceID: resolved.newPrice.ID, ProductID: resolved.newPrice.ProductID, NewSubscriptionPDA: prep.NewSubscriptionPDA,
		PlanOwner: resolved.newTerms.owner, Treasury: resolved.newTreasury(), PlanID: resolved.newTerms.planID, MintSymbol: resolved.newTerms.mintSymbol,
		AmountBaseUnits: resolved.newTerms.amount, PeriodHours: resolved.newTerms.period, PlanCreatedAt: resolved.newTerms.createdAt,
		Amount: resolved.newRecurringFiat, Currency: resolved.newPrice.Currency,
		Upgrade: resolved.isUpgrade, FirstChargeBaseUnits: resolved.firstChargeBaseUnits, FirstChargeMicros: resolved.firstChargeMicros,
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
