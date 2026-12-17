package invoices

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/discounts"
	"github.com/open-rails/openrails/internal/modules/shipping"
	"github.com/open-rails/openrails/internal/modules/tax"
)

// PricingMode controls how EvaluatePricing executes discounts, shipping, and tax.
type PricingMode int

const (
	// PricingModePreview evaluates read-only pricing without row locks and may
	// call external calculators directly.
	PricingModePreview PricingMode = iota
	// PricingModePrecompute evaluates external shipping/tax calculators outside
	// any Postgres transaction so write transactions never hold locks across I/O.
	PricingModePrecompute
	// PricingModeCommit evaluates authoritative pricing inside a transaction,
	// locking discounts and validating any precomputed external results.
	PricingModeCommit
)

// PricingSnapshot holds the inputs for one Discounts -> Shipping -> Tax
// evaluation pass over an already-quoted set of lines.
type PricingSnapshot struct {
	MerchantID                uuid.UUID
	CustomerID                uuid.UUID
	Quote                     *Quote
	DiscountCode              string
	AllowCustomerAutoDiscount bool
	Shipping                  QuoteShippingOptions
	TaxAddress                *billing.TaxAddress
	TaxOptions                QuoteTaxOptions
	Now                       time.Time
	Config                    *models.MerchantConfiguration
}

// PricingResult carries the outcome of EvaluatePricing.
type PricingResult struct {
	AppliedDiscount *discounts.Applied
	ShipPre         *shipping.Precomputed
	TaxPre          *tax.Precomputed
	Config          *models.MerchantConfiguration
}

// LoadMerchantPricingConfig loads the merchant's tax, shipping, and timezone
// pricing configuration (falling back to defaults when unset).
func LoadMerchantPricingConfig(ctx context.Context, d *db.DB) (*models.MerchantConfiguration, error) {
	return loadMerchantPricingConfig(ctx, d)
}

// HasExternalPricing reports whether the merchant has an external shipping or
// external tax provider configured, returning the loaded configuration so
// callers can reuse it without an extra DB round-trip.
func HasExternalPricing(ctx context.Context, d *db.DB) (hasExtShip, hasExtTax bool, cfg *models.MerchantConfiguration, err error) {
	cfg, err = loadMerchantPricingConfig(ctx, d)
	if err != nil {
		return false, false, nil, err
	}
	return cfg.Shipping.Mode == billing.ShippingModeExternal, cfg.Tax.Mode == billing.TaxModeExternal, cfg, nil
}

// ShippingQuoteFresh reports whether cached shipping options can be reused
// without re-quoting. Every precompute, commit, and draft path calls this
// single predicate so cache eligibility never diverges across passes.
func ShippingQuoteFresh(
	cachedOpts []shipping.QuotedOption,
	expiresAt *time.Time,
	now time.Time,
	freeShippingCoupon bool,
	forceRequote bool,
	discountChanged bool,
) bool {
	if forceRequote || discountChanged || len(cachedOpts) == 0 {
		return false
	}
	if expiresAt != nil && !now.Before(*expiresAt) {
		return false
	}
	return shipping.CachedOptionsMatchFreeShipping(cachedOpts, freeShippingCoupon)
}

// DiscountCandidates projects quote lines into discount pricing candidates.
func DiscountCandidates(quote *Quote) []discounts.PriceCandidate {
	out := make([]discounts.PriceCandidate, len(quote.Lines))
	for i, l := range quote.Lines {
		if l.Price == nil || l.Product == nil {
			continue
		}
		out[i] = discounts.PriceCandidate{
			ProductID:     l.Product.ID,
			PriceID:       l.Price.ID,
			Amount:        l.Amount,
			Recurring:     l.Price.IsRecurring(),
			ProviderOwned: l.Price.ProviderOwned,
			Credit:        l.Credit != nil,
			Shippable:     l.Product.ShippingProfile != nil && strings.TrimSpace(*l.Product.ShippingProfile) != "",
		}
	}
	return out
}

// EvaluatePricing runs the single Discounts -> Shipping -> Tax pricing pipeline
// across preview, outside-TX external precomputation, and inside-TX commit.
func EvaluatePricing(ctx context.Context, d *db.DB, q *gen.Queries, mode PricingMode, snap PricingSnapshot) (*PricingResult, error) {
	quote := snap.Quote
	res := &PricingResult{Config: snap.Config}
	if quote == nil {
		return res, nil
	}
	if res.Config == nil {
		cfg, err := loadMerchantPricingConfig(ctx, d)
		if err != nil {
			return nil, err
		}
		res.Config = cfg
	}
	hasExtShip := res.Config.Shipping.Mode == billing.ShippingModeExternal
	hasExtTax := res.Config.Tax.Mode == billing.TaxModeExternal

	if mode == PricingModePrecompute {
		if (!hasExtShip && !hasExtTax) || quote.Refused() >= 0 || quote.Currency == "" || InMerchantUnit(quote.Currency) {
			return res, nil
		}
	}

	shipOpts := snap.Shipping
	shipOpts.Config = res.Config
	if shipOpts.Now.IsZero() {
		shipOpts.Now = snap.Now
	}
	taxOpts := snap.TaxOptions
	taxOpts.Config = res.Config

	// Stage 1: Discounts.
	if quote.Refused() < 0 && quote.Currency != "" {
		forUpdate := mode == PricingModeCommit
		var (
			applied *discounts.Applied
			derr    error
		)
		if snap.DiscountCode != "" {
			applied, derr = discounts.ValidateAndPrice(ctx, q, snap.MerchantID, snap.CustomerID, snap.DiscountCode, quote.Currency, DiscountCandidates(quote), snap.Now, forUpdate)
		} else if snap.AllowCustomerAutoDiscount && snap.CustomerID != uuid.Nil {
			applied, derr = discounts.SelectCustomerDiscount(ctx, q, snap.MerchantID, snap.CustomerID, quote.Currency, DiscountCandidates(quote), snap.Now, forUpdate)
		}
		if derr != nil {
			if mode == PricingModePrecompute && snap.DiscountCode != "" {
				return res, nil
			}
			return nil, derr
		}
		quote.ApplyDiscount(applied)
		res.AppliedDiscount = applied
	}

	// Stage 2: Shipping.
	if mode == PricingModePrecompute {
		if hasExtShip {
			shipPre, err := PrecomputeQuoteExternalShipping(ctx, d, snap.MerchantID, snap.CustomerID, quote, shipOpts)
			if err != nil {
				return nil, err
			}
			res.ShipPre = shipPre
			if hasExtTax {
				evalCtx := ctx
				if shipPre != nil {
					evalCtx = shipping.WithPrecomputed(ctx, shipPre)
				}
				if err := CalculateQuoteShipping(evalCtx, d, q, snap.MerchantID, snap.CustomerID, quote, shipOpts); err != nil {
					return nil, err
				}
			}
		} else if hasExtTax {
			if err := CalculateQuoteShipping(ctx, d, q, snap.MerchantID, snap.CustomerID, quote, shipOpts); err != nil {
				return nil, err
			}
		}
		if hasExtTax {
			taxPre, err := precomputeQuoteExternalTaxWithConfig(ctx, d, snap.MerchantID, snap.CustomerID, quote, snap.TaxAddress, res.Config)
			if err != nil {
				return nil, err
			}
			res.TaxPre = taxPre
		}
		return res, nil
	}

	if err := CalculateQuoteShipping(ctx, d, q, snap.MerchantID, snap.CustomerID, quote, shipOpts); err != nil {
		return nil, err
	}

	// Stage 3: Tax.
	if taxOpts.AllowMissingWhenShippingUnaddressed && quote.RequiresShipping() && quote.ShippingAddress == nil && snap.TaxAddress == nil {
		taxOpts.AllowMissingAddress = true
	}
	if err := CalculateQuoteTaxWithOptions(ctx, d, q, snap.MerchantID, snap.CustomerID, quote, snap.TaxAddress, taxOpts); err != nil {
		return nil, err
	}
	return res, nil
}

// PersistedPricingCols holds the canonical marshaled shipping and tax columns
// written to checkout_sessions and invoices tables.
type PersistedPricingCols struct {
	TaxProvider            string
	TaxProviderKey         *string
	TaxBehavior            *string
	TaxValuation           []byte
	TaxCalculationID       *string
	TaxAddress             []byte
	TaxExempt              string
	CustomerTaxID          []byte
	ShippingProvider       string
	ShippingAddress        []byte
	BillingAddress         []byte
	ShippingOptions        []byte
	ShippingOption         []byte
	ShippingAmount         int64
	ShippingQuoteID        *string
	ShippingQuoteExpiresAt *time.Time
}

// PersistedPricingColsFromQuote marshals all tax and shipping columns from quote.
func PersistedPricingColsFromQuote(quote *Quote) (PersistedPricingCols, error) {
	cols, err := marshalTaxCols(quote.TaxProvider, quote.TaxProviderKey, quote.TaxBehavior, quote.TaxValuation, quote.TaxCalculationID, quote.TaxAddress, quote.TaxExempt, quote.CustomerTaxID)
	if err != nil {
		return PersistedPricingCols{}, err
	}
	shipProvider := string(quote.ShippingProvider)
	if shipProvider == "" {
		shipProvider = string(billing.ShippingProviderNone)
	}
	var shipSnap *shipping.StoredSnapshot
	if quote.ShippingOption != nil {
		shipSnap = &shipping.StoredSnapshot{
			Provider:     billing.ShippingProvider(shipProvider),
			QuoteID:      quote.ShippingQuoteID,
			QuotedOption: *quote.ShippingOption,
		}
	}
	if err := marshalShippingCols(&cols, shipProvider, quote.ShippingAddress, quote.BillingAddress, quote.ShippingOptions, shipSnap, quote.ShippingAmount, quote.ShippingQuoteID, quote.ShippingQuoteExpiresAt); err != nil {
		return PersistedPricingCols{}, err
	}
	return cols, nil
}

// PersistedPricingColsFromCalculations marshals all tax and shipping columns
// from standalone shipping and tax calculation results.
func PersistedPricingColsFromCalculations(
	shipCalc *shipping.Calculation,
	taxCalc *tax.Calculation,
	dest, billAddr *billing.ShippingAddress,
) (PersistedPricingCols, error) {
	cols, err := marshalTaxCols(taxCalc.Provider, taxCalc.ProviderKey, taxCalc.Behavior, taxCalc.Valuation, taxCalc.CalculationID, taxCalc.Address, taxCalc.TaxExempt, taxCalc.CustomerTaxID)
	if err != nil {
		return PersistedPricingCols{}, err
	}
	shipProvider := string(shipCalc.Provider)
	if shipProvider == "" {
		shipProvider = string(billing.ShippingProviderNone)
	}
	shipSnap := shipping.StoredSnapshotFromCalculation(shipCalc)
	if err := marshalShippingCols(&cols, shipProvider, dest, billAddr, shipCalc.Options, shipSnap, shipCalc.ShippingAmount, shipCalc.QuoteID, shipCalc.ExpiresAt); err != nil {
		return PersistedPricingCols{}, err
	}
	return cols, nil
}

func marshalTaxCols(
	provider billing.TaxProvider,
	providerKey *string,
	behavior *billing.TaxBehavior,
	valuation *billing.TaxValuation,
	calcID *string,
	addr *billing.TaxAddress,
	exempt billing.TaxExempt,
	custTaxID *billing.TaxID,
) (PersistedPricingCols, error) {
	taxProvider := string(provider)
	if taxProvider == "" {
		taxProvider = string(billing.TaxProviderNone)
	}
	taxExempt := string(exempt)
	if taxExempt == "" {
		taxExempt = string(billing.TaxExemptNone)
	}
	taxAddrRaw, err := tax.MarshalOptionalJSON(addr)
	if err != nil {
		return PersistedPricingCols{}, err
	}
	custTaxIDRaw, err := tax.MarshalOptionalJSON(custTaxID)
	if err != nil {
		return PersistedPricingCols{}, err
	}
	taxValRaw, err := tax.MarshalOptionalJSON(valuation)
	if err != nil {
		return PersistedPricingCols{}, err
	}
	return PersistedPricingCols{
		TaxProvider:      taxProvider,
		TaxProviderKey:   providerKey,
		TaxBehavior:      tax.BehaviorStringPtr(behavior),
		TaxValuation:     taxValRaw,
		TaxCalculationID: calcID,
		TaxAddress:       taxAddrRaw,
		TaxExempt:        taxExempt,
		CustomerTaxID:    custTaxIDRaw,
	}, nil
}

func marshalShippingCols(
	cols *PersistedPricingCols,
	provider string,
	dest, billAddr *billing.ShippingAddress,
	opts []shipping.QuotedOption,
	snap *shipping.StoredSnapshot,
	amount int64,
	quoteID *string,
	expiresAt *time.Time,
) error {
	shipAddrRaw, err := shipping.MarshalOptionalJSON(dest)
	if err != nil {
		return err
	}
	billAddrRaw, err := shipping.MarshalOptionalJSON(billAddr)
	if err != nil {
		return err
	}
	shipOptsRaw, err := shipping.MarshalOptionalJSON(opts)
	if err != nil {
		return err
	}
	shipOptRaw, err := shipping.MarshalOptionalJSON(snap)
	if err != nil {
		return err
	}
	cols.ShippingProvider = provider
	cols.ShippingAddress = shipAddrRaw
	cols.BillingAddress = billAddrRaw
	cols.ShippingOptions = shipOptsRaw
	cols.ShippingOption = shipOptRaw
	cols.ShippingAmount = amount
	cols.ShippingQuoteID = quoteID
	cols.ShippingQuoteExpiresAt = expiresAt
	return nil
}
