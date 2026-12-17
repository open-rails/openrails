package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/ccoveille/go-safecast/v2"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/vault"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	solanamodule "github.com/open-rails/openrails/internal/modules/solana"
	"github.com/open-rails/openrails/internal/modules/solana/recurring"
	"github.com/open-rails/openrails/internal/modules/solana/solanasubs"
	solanatokens "github.com/open-rails/openrails/internal/modules/solana/tokens"
	"github.com/open-rails/openrails/internal/modules/tax"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// SolanaResolvedPlanTerms describes the resolved on-chain recurring plan terms
// for a Solana subscription tier change.
type SolanaResolvedPlanTerms struct {
	PlanID     uint64
	MintSymbol string
	Amount     uint64
	Period     uint64
	CreatedAt  int64
	Owner      string
	Treasury   string
}

// ResolvedSolanaTierChange holds the validated old/new plan state and upgrade
// proration quote for a Solana subscription tier change.
type ResolvedSolanaTierChange struct {
	OldSub               *models.Subscription
	OldRow               *models.SolanaSubscription
	NewPrice             *models.Price
	NewRecurringFiat     int64
	NewTerms             SolanaResolvedPlanTerms
	IsUpgrade            bool
	FirstChargeMicros    int64
	FirstChargeBaseUnits uint64
}

// NewTreasury returns the treasury address the new plan pays to.
func (r *ResolvedSolanaTierChange) NewTreasury() string {
	if r.NewTerms.Treasury != "" {
		return r.NewTerms.Treasury
	}
	return r.OldRow.Treasury
}

var errSolanaNilRow = errors.New("no row")

// ResolveSolanaTierChange validates the target price/product, computes
// exclusive tax and upgrade proration, and resolves the on-chain Solana Plan.
func (s *Service) ResolveSolanaTierChange(ctx context.Context, oldSub *models.Subscription, newPriceIDStr string) (*ResolvedSolanaTierChange, error) {
	oldRow, err := solanasubs.NewSolanaSubscriptionRepo(s.rt.DB).GetBySubscriptionID(ctx, oldSub.ID)
	if err != nil || oldRow == nil {
		return nil, api.Coded(billing.CodeSubscriptionChangeProviderConflict, "no on-chain record for this subscription")
	}

	typedNewPriceID, err := billing.ParsePriceID(newPriceIDStr)
	if err != nil || typedNewPriceID.IsZero() {
		return nil, api.Coded(billing.CodeInvalidParam, "invalid price_id").WithParam("price_id")
	}
	newPrice, err := s.rt.PriceService.GetByPublicID(ctx, typedNewPriceID)
	if err != nil || newPrice == nil {
		return nil, api.Coded(billing.CodeResourceNotFound, "target price not found").WithParam("price")
	}
	if !newPrice.IsPurchasable() {
		return nil, api.Coded(billing.CodeSubscriptionChangeTargetInactive, "target price is not available")
	}

	oldPrice, err := s.rt.PriceService.GetByID(ctx, oldSub.PriceID)
	if err != nil || oldPrice == nil {
		return nil, fmt.Errorf("load current price: %w", errors.Join(err, errSolanaNilRow))
	}
	newProduct, err := s.rt.ProductService.GetByID(ctx, newPrice.ProductID)
	if err != nil || newProduct == nil {
		return nil, api.Coded(billing.CodeResourceNotFound, "target product not found").WithParam("product")
	}
	oldProduct, err := s.rt.ProductService.GetByID(ctx, oldPrice.ProductID)
	if err != nil || oldProduct == nil {
		return nil, fmt.Errorf("load current product: %w", errors.Join(err, errSolanaNilRow))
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

	ctx = db.WithPSPID(ctx, oldSub.PspID)
	merchantID, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	mintSymbol := strings.TrimSpace(oldRow.MintSymbol)
	if mintSymbol == "" {
		mintSymbol = solanatokens.USDC
	}
	decimals, err := solanamodule.RequireTokenDecimals(ctx, s.rt.RailConfigs, mintSymbol, s.rt.SolanaMintDecimals)
	if err != nil {
		return nil, solanaServiceFailure(s.Log, err, "resolve token decimals")
	}
	treasury := oldRow.Treasury
	if s.rt.SolanaPlanService != nil {
		if t, terr := s.rt.SolanaPlanService.Treasury(ctx, merchantID); terr == nil && !t.IsZero() {
			treasury = t.String()
		}
	}
	now := s.now()
	newRecurringFiat := newPrice.Amount
	if exclTax, terr := calculateSolanaTierChangeExclusiveTax(ctx, s.rt.DB, s.Log, oldSub, newProduct, newPrice, newPrice.Amount, now); terr != nil {
		return nil, terr
	} else if exclTax > 0 {
		newRecurringFiat += exclTax
	}
	newAmountBaseUnits, err := solanamodule.FiatMicrosToBaseUnitsAtPeg(moneyutil.Micros(newRecurringFiat), mintSymbol, decimals)
	if err != nil {
		return nil, solanaServiceFailure(s.Log, err, "convert target recurring amount")
	}
	periodHours, err := safecast.Convert[uint64](*newPrice.BillingIntervalHours)
	if err != nil {
		return nil, api.Coded(billing.CodeSubscriptionChangeRequiresLinkedPlan, "target price has an invalid Solana recurring interval")
	}
	if s.rt.SolanaPlanService == nil {
		return nil, api.Coded(billing.CodeServiceUnavailable, "Solana recurring billing is not configured")
	}
	handle, err := s.rt.SolanaPlanService.ResolvePlan(ctx, recurring.NewDBPlanStore(s.rt.DB), recurring.ResolvePlanInput{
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
		return nil, solanaServiceFailure(s.Log, err, "resolve target solana plan")
	}
	newTerms := SolanaResolvedPlanTerms{
		PlanID:     handle.PlanID,
		MintSymbol: handle.MintSymbol,
		Amount:     handle.AmountBaseUnits,
		Period:     handle.PeriodHours,
		CreatedAt:  handle.CreatedAt,
		Owner:      handle.MerchantAddress,
		Treasury:   handle.Treasury,
	}

	out := &ResolvedSolanaTierChange{
		OldSub:           oldSub,
		OldRow:           oldRow,
		NewPrice:         newPrice,
		NewRecurringFiat: newRecurringFiat,
		NewTerms:         newTerms,
		IsUpgrade:        isUpgrade,
	}

	if isUpgrade {
		quote, err := checkout.QuoteSolanaUpgrade(ctx, s.rt.DB, oldSub, oldPrice, newPrice, now)
		if err != nil {
			return nil, err
		}
		firstChargeMicros := quote.ChargeNow
		if exclTax, terr := calculateSolanaTierChangeExclusiveTax(ctx, s.rt.DB, s.Log, oldSub, newProduct, newPrice, firstChargeMicros, now); terr != nil {
			return nil, terr
		} else if exclTax > 0 {
			firstChargeMicros = min(firstChargeMicros+exclTax, newRecurringFiat)
		}
		firstChargeBaseUnits, err := solanamodule.FiatMicrosToStablecoinBaseUnits(
			ctx, s.Log, moneyutil.Micros(firstChargeMicros), newTerms.MintSymbol, decimals, s.rt.SolanaPriceProvider,
		)
		if err != nil {
			return nil, solanaServiceFailure(s.Log, err, "convert the first charge")
		}
		if firstChargeBaseUnits == 0 {
			firstChargeBaseUnits = 1
		}
		out.FirstChargeMicros = firstChargeMicros
		out.FirstChargeBaseUnits = firstChargeBaseUnits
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

func solanaServiceFailure(logger *slog.Logger, err error, step string) error {
	switch {
	case errors.Is(err, recurring.ErrWritesReadOnly):
		return api.Coded(billing.CodeProviderWritesDisabled, "the merchant is not taking payments right now")
	case errors.Is(err, vault.ErrUnavailable):
		return api.Coded(billing.CodeServiceUnavailable, "Solana signer is temporarily unavailable; please retry")
	case errors.Is(err, solanamodule.ErrAllRPCEndpointsFailed):
		if logger != nil {
			logger.Warn("solana: RPC chain unavailable; returning a generic error to the client (#SEC-17)", "detail", logx.RedactSecrets(err.Error()))
		}
		return api.Coded(billing.CodeSolanaRPCUnavailable, "Solana RPC is temporarily unavailable; please retry")
	}
	return fmt.Errorf("%s: %w", step, err)
}
