package invoices

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/catalogrules"
	"github.com/open-rails/openrails/internal/catalogrules/syntax"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/discounts"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/modules/shipping"
	"github.com/open-rails/openrails/internal/modules/tax"
	"github.com/open-rails/openrails/internal/ownership"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// Quote is lines priced as an invoice freezes them.
type Quote struct {
	Currency               string
	Subtotal               int64
	DiscountAmount         int64
	CollectShipping        bool
	ShippingProvider       billing.ShippingProvider
	ShippingQuoteID        *string
	ShippingQuoteExpiresAt *time.Time
	ShippingAddress        *billing.ShippingAddress
	BillingAddress         *billing.ShippingAddress
	ShippingOptions        []shipping.QuotedOption
	ShippingOption         *shipping.QuotedOption
	ShippingAmount         int64
	TaxAmount              int64
	TaxInclusiveAmount     int64
	TaxProvider            billing.TaxProvider
	TaxProviderKey         *string
	TaxBehavior            *billing.TaxBehavior
	TaxValuation           *billing.TaxValuation
	TaxCalculationID       *string
	TaxAddress             *billing.TaxAddress
	TaxExempt              billing.TaxExempt
	CustomerTaxID          *billing.TaxID
	TaxLines               []tax.CalculatedTaxLine
	Total                  int64
	CreditedAmount         int64
	Discount               *models.DiscountSnapshot
	Lines                  []QuotedLine
	Reg                    currency.Registry
}

// AmountDue returns what remains owed on the quote after same-currency prepaid
// credit balance is applied (never negative).
func (q *Quote) AmountDue() int64 {
	return max(q.Total-q.CreditedAmount, 0)
}

// HasRecurring reports whether any line of the quote is a recurring price.
func (q *Quote) HasRecurring() bool {
	for _, l := range q.Lines {
		if l.Price != nil && l.Price.IsRecurring() {
			return true
		}
	}
	return false
}

// BuysCredit reports whether any line of the quote buys credit.
func (q *Quote) BuysCredit() bool {
	for _, l := range q.Lines {
		if l.Credit != nil {
			return true
		}
	}
	return false
}

// QuotedLine is one priced line, or why it cannot be bought.
type QuotedLine struct {
	Price   *models.Price
	Product *models.Product
	// Quantity is nil on a recurring line of a price without seats.
	Quantity           *int
	UnitAmount         int64
	Amount             int64
	DiscountAmount     int64
	TaxAmount          int64
	TaxInclusiveAmount int64
	Ownership          catalog.Ownership
	ClaimKey           string
	Credit             *models.CreditGrantSnapshot
	Refusal            *billing.LineRefusal
}

// HasShippableLines reports whether any buyable line has a non-empty product
// shipping_profile.
func (q *Quote) HasShippableLines() bool {
	if q == nil {
		return false
	}
	for _, l := range q.Lines {
		if l.Refusal == nil && l.Product != nil && l.Product.ShippingProfile != nil && strings.TrimSpace(*l.Product.ShippingProfile) != "" {
			return true
		}
	}
	return false
}

// RequiresShipping reports whether shipping collection or calculation applies
// to this quote (either a shippable product line or explicit collect_shipping).
func (q *Quote) RequiresShipping() bool {
	return q != nil && (q.CollectShipping || q.HasShippableLines())
}

// ApplyDiscount writes a validated discount allocation onto the quote.
func (q *Quote) ApplyDiscount(applied *discounts.Applied) {
	if applied == nil {
		return
	}
	q.Subtotal = applied.Allocation.Subtotal
	q.DiscountAmount = applied.Allocation.DiscountAmount
	q.Total = applied.Allocation.Total + q.ShippingAmount + q.TaxAmount
	snap := applied.Snapshot
	q.Discount = &snap
	for i := range q.Lines {
		if i < len(applied.Allocation.LineDiscounts) {
			q.Lines[i].DiscountAmount = applied.Allocation.LineDiscounts[i]
		}
	}
}

// ApplyShipping writes a validated shipping calculation onto the quote using
// Discounts -> Shipping -> Tax composition:
// total = subtotal - discount_amount + shipping_amount + tax_amount.
func (q *Quote) ApplyShipping(calc *shipping.Calculation) {
	if calc == nil {
		return
	}
	q.CollectShipping = q.CollectShipping || calc.RequiresShipping
	q.ShippingProvider = calc.Provider
	q.ShippingQuoteID = calc.QuoteID
	q.ShippingQuoteExpiresAt = calc.ExpiresAt
	if calc.Destination != nil {
		q.ShippingAddress = calc.Destination
	}
	q.ShippingOptions = calc.Options
	q.ShippingOption = calc.Selected
	q.ShippingAmount = calc.ShippingAmount
	q.Total = q.Subtotal - q.DiscountAmount + q.ShippingAmount + q.TaxAmount
}

// ApplyTax writes a validated tax calculation onto the quote using
// Discounts -> Shipping -> Tax composition:
// total = subtotal - discount_amount + shipping_amount + tax_amount.
func (q *Quote) ApplyTax(calc *tax.Calculation) {
	if calc == nil {
		return
	}
	q.TaxProvider = calc.Provider
	q.TaxProviderKey = calc.ProviderKey
	q.TaxBehavior = calc.Behavior
	q.TaxValuation = calc.Valuation
	q.TaxCalculationID = calc.CalculationID
	q.TaxAddress = calc.Address
	q.TaxExempt = calc.TaxExempt
	q.CustomerTaxID = calc.CustomerTaxID
	q.TaxAmount = calc.TaxAmount
	q.TaxInclusiveAmount = calc.TaxInclusiveAmount
	q.TaxLines = calc.Lines
	q.Total = q.Subtotal - q.DiscountAmount + q.ShippingAmount + q.TaxAmount
	for i := range q.Lines {
		q.Lines[i].TaxAmount = calc.LineTaxAmounts[i]
		q.Lines[i].TaxInclusiveAmount = calc.LineInclusiveTax[i]
	}
}

// QuoteShippingOptions configures CalculateQuoteShipping and
// PrecomputeQuoteExternalShipping.
type QuoteShippingOptions struct {
	CollectShipping       bool
	ShippingAddress       *billing.ShippingAddress
	ShippingAddressID     uuid.UUID
	BillingAddress        *billing.ShippingAddress
	SelectedOptionID      string
	SelectedCode          string
	CachedOptions         []shipping.QuotedOption
	CachedProvider        billing.ShippingProvider
	CachedQuoteID         *string
	CachedExpiresAt       *time.Time
	AllowMissingAddress   bool
	AllowMissingSelection bool
	Now                   time.Time
	Config                *models.MerchantConfiguration
}

// ResolveQuoteShippingDestination resolves the shipping address from explicit
// ShippingAddress, saved ShippingAddressID, or the customer's default_address_id.
func ResolveQuoteShippingDestination(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID, explicit *billing.ShippingAddress, addressID uuid.UUID, autoDefault bool) (*billing.ShippingAddress, error) {
	if explicit != nil && addressID != uuid.Nil {
		return nil, apperr.Invalidf("send shipping_address or shipping_address_id, not both").WithParam("shipping_address_id")
	}
	if explicit != nil {
		return shipping.NormalizeAddress(explicit, "shipping_address")
	}
	if addressID != uuid.Nil {
		return shipping.ResolveCustomerAddress(ctx, q, merchantID, customerID, addressID)
	}
	if autoDefault && customerID != uuid.Nil {
		return shipping.LoadDefaultCustomerAddress(ctx, q, merchantID, customerID)
	}
	return nil, nil
}

// CalculateQuoteShipping evaluates shipping for quote after any discount has
// been applied. Digital-only orders (no product with shipping_profile and
// !CollectShipping) short-circuit immediately with zero shipping DB queries
// and zero external calls.
func CalculateQuoteShipping(ctx context.Context, d *db.DB, q *gen.Queries, merchantID, customerID uuid.UUID, quote *Quote, opts QuoteShippingOptions) error {
	if quote == nil || quote.Refused() >= 0 || quote.Currency == "" {
		return nil
	}
	if opts.BillingAddress != nil {
		normBill, err := shipping.NormalizeAddress(opts.BillingAddress, "billing_address")
		if err != nil {
			return err
		}
		quote.BillingAddress = normBill
	}
	hasShippable := quote.HasShippableLines()
	if !hasShippable && !opts.CollectShipping {
		// Digital-only zero-overhead fast path: skip all shipping DB/config/carrier lookups.
		if opts.ShippingAddress != nil || opts.ShippingAddressID != uuid.Nil {
			dest, err := ResolveQuoteShippingDestination(ctx, q, merchantID, customerID, opts.ShippingAddress, opts.ShippingAddressID, false)
			if err != nil {
				return err
			}
			quote.ShippingAddress = dest
		}
		quote.ShippingProvider = billing.ShippingProviderNone
		return nil
	}
	quote.CollectShipping = true
	dest, err := ResolveQuoteShippingDestination(ctx, q, merchantID, customerID, opts.ShippingAddress, opts.ShippingAddressID, true)
	if err != nil {
		return err
	}
	quote.ShippingAddress = dest
	if !hasShippable {
		quote.ShippingProvider = billing.ShippingProviderNone
		return nil
	}
	cfg := opts.Config
	if cfg == nil {
		cfg, err = loadMerchantPricingConfig(ctx, d)
		if err != nil {
			return err
		}
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC() //openrails:clock default when no clock is supplied
	}
	wantFreeShipping := quote.Discount != nil && quote.Discount.Kind == string(billing.DiscountKindFreeShipping)
	if dest != nil && ShippingQuoteFresh(opts.CachedOptions, opts.CachedExpiresAt, now, wantFreeShipping, false, false) {
		selected, err := shipping.SelectFromCachedOptions(cfg.Shipping, opts.CachedOptions, opts.SelectedOptionID, opts.SelectedCode, opts.AllowMissingSelection)
		if err != nil {
			return err
		}
		var shipAmt int64
		if selected != nil {
			shipAmt = selected.Amount
		}
		provider := opts.CachedProvider
		if provider == "" {
			provider = billing.ShippingProvider(cfg.Shipping.Mode)
		}
		quote.ApplyShipping(&shipping.Calculation{
			RequiresShipping: true,
			Provider:         provider,
			QuoteID:          opts.CachedQuoteID,
			ExpiresAt:        opts.CachedExpiresAt,
			Destination:      dest,
			Options:          opts.CachedOptions,
			Selected:         selected,
			ShippingAmount:   shipAmt,
		})
		return nil
	}
	shipIn := buildQuoteShippingInput(merchantID, customerID, quote, dest, cfg.AccountingTimezone, opts)
	var res *shipping.Calculation
	if d != nil && d.Pool() == nil {
		res, err = shipping.CalculateInTx(ctx, q, d.Log, cfg.Shipping, shipIn)
	} else {
		var calc billing.ShippingCalculator
		var log *slog.Logger
		if d != nil {
			calc = d.ShippingCalculator()
			log = d.Log
		}
		res, err = shipping.Calculate(ctx, q, log, cfg.Shipping, calc, shipIn)
	}
	if err != nil {
		return err
	}
	quote.ApplyShipping(res)
	return nil
}

// PrecomputeQuoteExternalShipping evaluates external ShippingCalculator.Quote
// (or manual shipping for external tax precompute) outside any Postgres
// transaction. Returns (nil, nil) when no shippable lines exist or when
// shipping mode is not external.
func PrecomputeQuoteExternalShipping(ctx context.Context, d *db.DB, merchantID, customerID uuid.UUID, quote *Quote, opts QuoteShippingOptions) (*shipping.Precomputed, error) {
	if quote == nil || quote.Refused() >= 0 || quote.Currency == "" || InMerchantUnit(quote.Currency) {
		return nil, nil
	}
	if !quote.HasShippableLines() {
		return nil, nil
	}
	cfg := opts.Config
	var err error
	if cfg == nil {
		cfg, err = loadMerchantPricingConfig(ctx, d)
		if err != nil {
			return nil, err
		}
	}
	if cfg.Shipping.Mode != billing.ShippingModeExternal {
		return nil, nil
	}
	dest, err := ResolveQuoteShippingDestination(ctx, d.Gen(ctx), merchantID, customerID, opts.ShippingAddress, opts.ShippingAddressID, true)
	if err != nil {
		return nil, err
	}
	quote.ShippingAddress = dest
	shipIn := buildQuoteShippingInput(merchantID, customerID, quote, dest, cfg.AccountingTimezone, opts)
	return shipping.PrecomputeExternalShipping(ctx, d.Log, cfg.Shipping, d.ShippingCalculator(), shipIn)
}

func buildQuoteShippingInput(merchantID, customerID uuid.UUID, quote *Quote, dest *billing.ShippingAddress, timezone string, opts QuoteShippingOptions) shipping.Input {
	lines := make([]shipping.LineInput, 0, len(quote.Lines))
	for i, l := range quote.Lines {
		if l.Refusal != nil || l.Price == nil || l.Product == nil {
			continue
		}
		qty := 1
		if l.Quantity != nil && *l.Quantity > 0 {
			qty = *l.Quantity
		}
		lines = append(lines, shipping.LineInput{
			Position:        i,
			ProductID:       l.Product.ID,
			PriceID:         l.Price.PublicID,
			ShippingProfile: models.DerefStr(l.Product.ShippingProfile),
			ShippingSpec:    l.Product.ShippingSpec,
			Description:     l.Product.DisplayName,
			Quantity:        qty,
			Amount:          l.Amount,
			DiscountAmount:  l.DiscountAmount,
		})
	}
	var custPtr *uuid.UUID
	if customerID != uuid.Nil {
		c := customerID
		custPtr = &c
	}
	return shipping.Input{
		MerchantID:            merchantID,
		CustomerID:            custPtr,
		Currency:              quote.Currency,
		Destination:           dest,
		Subtotal:              quote.Subtotal,
		DiscountAmount:        quote.DiscountAmount,
		FreeShippingCoupon:    quote.Discount != nil && quote.Discount.Kind == string(billing.DiscountKindFreeShipping),
		SelectedOptionID:      opts.SelectedOptionID,
		SelectedCode:          opts.SelectedCode,
		Lines:                 lines,
		Timezone:              timezone,
		Now:                   opts.Now,
		AllowMissingAddress:   opts.AllowMissingAddress,
		AllowMissingSelection: opts.AllowMissingSelection,
	}
}

// QuoteTaxOptions configures optional behaviors of CalculateQuoteTaxWithOptions.
type QuoteTaxOptions struct {
	// AllowMissingAddress allows a zero-tax draft view when RequireAddress is
	// enabled and the customer has not yet supplied a tax address.
	AllowMissingAddress bool
	// AllowMissingWhenShippingUnaddressed allows missing tax address when the
	// evaluated quote requires shipping and has no shipping or tax address yet.
	AllowMissingWhenShippingUnaddressed bool
	// Config avoids reloading merchant pricing config when already fetched.
	Config *models.MerchantConfiguration
}

// CalculateQuoteTax evaluates tax for quote after any discount has been applied.
// When the merchant's tax mode is "none" (the default), this runs zero DB
// queries and returns immediately. Inside a Postgres transaction (d.Pool() == nil),
// external tax mode NEVER performs network I/O and instead validates a
// precomputed calculation from ctx (returning tax.ErrExternalRecalcNeeded if
// inputs changed concurrently under lock).
func CalculateQuoteTax(ctx context.Context, d *db.DB, q *gen.Queries, merchantID, customerID uuid.UUID, quote *Quote, overrideAddr *billing.TaxAddress) error {
	return CalculateQuoteTaxWithOptions(ctx, d, q, merchantID, customerID, quote, overrideAddr, QuoteTaxOptions{})
}

// CalculateQuoteTaxWithOptions evaluates tax for quote with explicit options.
func CalculateQuoteTaxWithOptions(ctx context.Context, d *db.DB, q *gen.Queries, merchantID, customerID uuid.UUID, quote *Quote, overrideAddr *billing.TaxAddress, opts QuoteTaxOptions) error {
	if quote == nil || quote.Refused() >= 0 || quote.Currency == "" {
		return nil
	}
	normOverride, err := tax.NormalizeAddress(overrideAddr, "tax_address")
	if err != nil {
		return err
	}
	cfg := opts.Config
	if cfg == nil {
		cfg, err = loadMerchantPricingConfig(ctx, d)
		if err != nil {
			return err
		}
	}
	taxSettings := cfg.Tax
	if taxSettings.Mode == "" || taxSettings.Mode == billing.TaxModeNone {
		effectiveAddr := normOverride
		if effectiveAddr == nil {
			effectiveAddr = tax.AddressFromShipping(quote.ShippingAddress)
		}
		quote.ApplyTax(&tax.Calculation{
			Provider:  billing.TaxProviderNone,
			Address:   effectiveAddr,
			TaxExempt: billing.TaxExemptNone,
		})
		return nil
	}
	taxInput, err := buildQuoteTaxInput(ctx, d, q, merchantID, customerID, quote, normOverride, cfg.Shipping, opts.AllowMissingAddress)
	if err != nil {
		return err
	}
	var res *tax.Calculation
	if d != nil && d.Pool() == nil {
		// Inside a Postgres transaction: never invoke external TaxCalculator over the network.
		res, err = tax.CalculateInTx(ctx, q, d.Log, taxSettings, taxInput)
	} else {
		var calc billing.TaxCalculator
		if d != nil {
			calc = d.TaxCalculator()
		}
		var log *slog.Logger
		if d != nil {
			log = d.Log
		}
		res, err = tax.Calculate(ctx, q, log, taxSettings, calc, taxInput)
	}
	if err != nil {
		return err
	}
	quote.ApplyTax(res)
	return nil
}

// PrecomputeQuoteExternalTax runs external TaxCalculator.Calculate outside any
// Postgres transaction so write transactions never hold row locks or DB
// connections across network I/O. Returns (nil, nil) when tax mode is not external.
func PrecomputeQuoteExternalTax(ctx context.Context, d *db.DB, merchantID, customerID uuid.UUID, quote *Quote, overrideAddr *billing.TaxAddress) (*tax.Precomputed, error) {
	return precomputeQuoteExternalTaxWithConfig(ctx, d, merchantID, customerID, quote, overrideAddr, nil)
}

func precomputeQuoteExternalTaxWithConfig(ctx context.Context, d *db.DB, merchantID, customerID uuid.UUID, quote *Quote, overrideAddr *billing.TaxAddress, cfg *models.MerchantConfiguration) (*tax.Precomputed, error) {
	if quote == nil || quote.Refused() >= 0 || quote.Currency == "" || InMerchantUnit(quote.Currency) {
		return nil, nil
	}
	var err error
	if cfg == nil {
		cfg, err = loadMerchantPricingConfig(ctx, d)
		if err != nil {
			return nil, err
		}
	}
	taxSettings := cfg.Tax
	if taxSettings.Mode != billing.TaxModeExternal {
		return nil, nil
	}
	normOverride, err := tax.NormalizeAddress(overrideAddr, "tax_address")
	if err != nil {
		return nil, err
	}
	taxInput, err := buildQuoteTaxInput(ctx, d, d.Gen(ctx), merchantID, customerID, quote, normOverride, cfg.Shipping, false)
	if err != nil {
		return nil, err
	}
	res, err := tax.Calculate(ctx, nil, d.Log, taxSettings, d.TaxCalculator(), taxInput)
	if err != nil {
		return nil, err
	}
	return &tax.Precomputed{
		Fingerprint: tax.InputFingerprint(taxInput),
		Calculation: res,
	}, nil
}

func loadMerchantTaxSettings(ctx context.Context, d *db.DB) (billing.TaxSettings, error) {
	cfg, err := loadMerchantPricingConfig(ctx, d)
	if err != nil {
		return billing.TaxSettings{}, err
	}
	return cfg.Tax, nil
}

func loadMerchantPricingConfig(ctx context.Context, d *db.DB) (*models.MerchantConfiguration, error) {
	if d == nil {
		return &models.MerchantConfiguration{
			Tax:                tax.DefaultSettings(),
			Shipping:           shipping.DefaultSettings(),
			AccountingTimezone: "UTC",
		}, nil
	}
	cfg, ok, err := merchantconfig.NewStore(d).Get(ctx)
	if err != nil {
		return nil, fmt.Errorf("load merchant pricing settings: %w", err)
	}
	if !ok {
		return &models.MerchantConfiguration{
			Tax:                tax.DefaultSettings(),
			Shipping:           shipping.DefaultSettings(),
			AccountingTimezone: "UTC",
		}, nil
	}
	return &cfg, nil
}

func buildQuoteTaxInput(ctx context.Context, d *db.DB, q *gen.Queries, merchantID, customerID uuid.UUID, quote *Quote, normOverride *billing.TaxAddress, shipSettings billing.ShippingSettings, allowMissingAddress bool) (tax.Input, error) {
	var (
		custAddr  *billing.TaxAddress
		custTaxID *billing.TaxID
		exempt    = billing.TaxExemptNone
		custName  string
		custEmail string
	)
	if customerID != uuid.Nil {
		if cust, err := q.GetCustomer(ctx, gen.GetCustomerParams{MerchantID: merchantID, ID: customerID}); err == nil {
			custAddr = tax.ParseStoredAddress(cust.TaxAddress)
			custTaxID = tax.TaxIDFromCustomer(cust.TaxIDType, cust.TaxIDValue)
			if e := billing.TaxExempt(cust.TaxExempt); e.Valid() {
				exempt = e
			}
		} else if !db.IsNotFound(err) {
			return tax.Input{}, err
		}
		custName, custEmail = tax.LoadCustomerContact(ctx, q, merchantID, customerID)
	}
	effectiveAddr := normOverride
	if effectiveAddr == nil {
		effectiveAddr = tax.AddressFromShipping(quote.ShippingAddress)
	}
	if effectiveAddr == nil {
		effectiveAddr = custAddr
	}
	lines := make([]tax.LineInput, 0, len(quote.Lines))
	for i, l := range quote.Lines {
		if l.Refusal != nil || l.Price == nil || l.Product == nil {
			continue
		}
		taxable := l.Amount - l.DiscountAmount
		if taxable < 0 {
			taxable = 0
		}
		qty := 1
		if l.Quantity != nil && *l.Quantity > 0 {
			qty = *l.Quantity
		}
		lines = append(lines, tax.LineInput{
			Position:      i,
			ProductID:     l.Product.ID,
			ProductKey:    l.Product.Key,
			PriceID:       l.Price.PublicID,
			TaxCode:       models.DerefStr(l.Product.TaxCode),
			Description:   l.Product.DisplayName,
			Quantity:      qty,
			TaxableAmount: taxable,
		})
	}
	var valuator tax.AssetValuator
	if d != nil {
		valuator = tax.ValuatorFrom(d.TaxValuator())
	}
	return tax.Input{
		MerchantID:          merchantID,
		CustomerID:          customerID,
		Currency:            quote.Currency,
		CustomerIP:          tax.CustomerIPFromContext(ctx),
		CustomerName:        custName,
		CustomerEmail:       custEmail,
		Valuator:            valuator,
		Address:             effectiveAddr,
		CustomerTaxID:       custTaxID,
		TaxExempt:           exempt,
		Lines:               lines,
		ShippingAmount:      quote.ShippingAmount,
		ShippingTaxable:     shipSettings.Taxable,
		ShippingTaxCode:     shipSettings.TaxCode,
		AllowMissingAddress: allowMissingAddress,
	}, nil
}

// Refused is the first refused line, -1 when every line can be bought.
func (q *Quote) Refused() int {
	for i, l := range q.Lines {
		if l.Refusal != nil {
			return i
		}
	}
	return -1
}

// Preview is the quote as the customer reads it.
// A quote whose every line is refused names no currency: its amounts are
// zero.
func (q *Quote) Preview(options []billing.PaymentOption) (billing.Preview, error) {
	money := moneyutil.Wire{Reg: q.Reg}
	amount := func(n int64, code string) catalog.Decimal {
		if code == "" && n == 0 {
			return "0"
		}
		return money.Amount(n, code)
	}
	subtotal := q.Subtotal
	if subtotal == 0 && q.DiscountAmount == 0 && q.Total != 0 {
		subtotal = q.Total
	}
	out := billing.Preview{
		Currency:           catalog.Currency(q.Currency),
		Subtotal:           amount(subtotal, q.Currency),
		DiscountAmount:     amount(q.DiscountAmount, q.Currency),
		TaxAmount:          amount(q.TaxAmount, q.Currency),
		TaxInclusiveAmount: amount(q.TaxInclusiveAmount, q.Currency),
		Total:              amount(q.Total, q.Currency),
		CreditedAmount:     amount(q.CreditedAmount, q.Currency),
		AmountDue:          amount(q.AmountDue(), q.Currency),
		Discount:           q.Discount.Wire(&money),
		TaxLines:           tax.WireTaxLines(&money, q.Currency, q.TaxLines),
		Lines:              make([]billing.PreviewLine, 0, len(q.Lines)),
		PaymentOptions:     options,
	}
	hasShipping := q.CollectShipping || q.ShippingAmount > 0 || (q.ShippingProvider != "" && q.ShippingProvider != billing.ShippingProviderNone) || q.ShippingAddress != nil
	if hasShipping {
		out.CollectShipping = q.CollectShipping
		out.ShippingAddress = q.ShippingAddress
		if len(q.ShippingOptions) > 0 {
			out.ShippingOptions = shipping.WireQuotedOptions(&money, q.Currency, q.ShippingOptions)
		}
		if q.ShippingOption != nil {
			out.ShippingOption = shipping.WireSnapshot(&money, q.Currency, &shipping.Calculation{
				Provider: q.ShippingProvider,
				QuoteID:  q.ShippingQuoteID,
				Selected: q.ShippingOption,
			})
		}
		if q.Currency != "" {
			out.ShippingAmount = amount(q.ShippingAmount, q.Currency)
		}
		if q.ShippingProvider != "" && q.ShippingProvider != billing.ShippingProviderNone {
			out.ShippingProvider = q.ShippingProvider
		}
		out.ShippingQuoteID = q.ShippingQuoteID
		out.ShippingQuoteExpiresAt = q.ShippingQuoteExpiresAt
	}
	if out.PaymentOptions == nil {
		out.PaymentOptions = []billing.PaymentOption{}
	}
	for _, l := range q.Lines {
		cur := q.Currency
		if l.Price != nil && l.Price.Currency != "" {
			cur = l.Price.Currency
		}
		line := billing.PreviewLine{
			Quantity: l.Quantity, UnitAmount: amount(l.UnitAmount, cur), Amount: amount(l.Amount, cur),
			DiscountAmount: amount(l.DiscountAmount, cur), TaxAmount: amount(l.TaxAmount, cur), TaxInclusiveAmount: amount(l.TaxInclusiveAmount, cur),
			Ownership: l.Ownership, Refusal: l.Refusal,
		}
		if l.Price != nil {
			line.PriceID, line.BillingIntervalHours, line.BillingIntervalMonths, line.AccessDurationHours = l.Price.PublicID, l.Price.BillingIntervalHours, l.Price.BillingIntervalMonths, l.Price.AccessDurationHours
		}
		if l.Product != nil {
			line.ProductID, line.Description = billing.ProductID(l.Product.ID), l.Product.DisplayName
		}
		out.Lines = append(out.Lines, line)
	}
	return out, money.Err
}

// Prices are the buyable lines' prices, for routing.
func (q *Quote) Prices() []*models.Price {
	out := make([]*models.Price, 0, len(q.Lines))
	for _, l := range q.Lines {
		if l.Refusal == nil {
			out = append(out, l.Price)
		}
	}
	return out
}

// Products are the buyable lines' products, beside Prices.
func (q *Quote) Products() []*models.Product {
	out := make([]*models.Product, 0, len(q.Lines))
	for _, l := range q.Lines {
		if l.Refusal == nil {
			out = append(out, l.Product)
		}
	}
	return out
}

func refusal(code, message string) *billing.LineRefusal {
	return &billing.LineRefusal{Code: code, Message: message}
}

// CheckLines refuses a malformed request before anything is read.
func CheckLines(lines []billing.LineParams) error {
	if len(lines) == 0 || len(lines) > billing.MaxLines {
		return apperr.Invalidf("an invoice has 1 to %d lines", billing.MaxLines).WithParam("lines")
	}
	seen := map[billing.PriceID]bool{}
	for i, l := range lines {
		if l.PriceID.IsZero() {
			return apperr.Invalidf("price_id required").WithParam(fmt.Sprintf("lines[%d].price_id", i))
		}
		if seen[l.PriceID] {
			return apperr.Invalidf("each price is one line; set its quantity").WithParam(fmt.Sprintf("lines[%d].price_id", i))
		}
		seen[l.PriceID] = true
		if l.Quantity != nil && *l.Quantity < 1 {
			return apperr.Invalidf("quantity must be positive").WithParam(fmt.Sprintf("lines[%d].quantity", i))
		}
	}
	return nil
}

// Quote prices lines for customer through q and refuses the unique lines the
// customer already owns. It takes no lock: a payment's start checks again.
func (s *Service) Quote(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID, lines []billing.LineParams, at time.Time) (*Quote, error) {
	if err := CheckLines(lines); err != nil {
		return nil, err
	}
	ids := make([]string, len(lines))
	for i, l := range lines {
		ids[i] = l.PriceID.String()
	}
	stored, err := db.ResolvePriceIDs(ctx, q, merchantID, ids)
	if err != nil {
		return nil, err
	}
	rows, err := q.ListPricesWithProductByIDs(ctx, gen.ListPricesWithProductByIDsParams{MerchantID: merchantID, Ids: stored})
	if err != nil {
		return nil, err
	}
	prices := map[billing.PriceID]*models.Price{}
	products := map[uuid.UUID]*models.Product{}
	for _, row := range rows {
		price, err := models.PriceFromGen(row.BillingPrice)
		if err != nil {
			return nil, err
		}
		product, err := models.ProductFromGen(row.BillingProduct)
		if err != nil {
			return nil, err
		}
		prices[price.PublicID], products[product.ID] = price, product
	}
	productIDs := make([]uuid.UUID, 0, len(products))
	for id := range products {
		productIDs = append(productIDs, id)
	}
	current, err := q.ListCurrentPricesByProducts(ctx, gen.ListCurrentPricesByProductsParams{MerchantID: merchantID, ProductIds: productIDs})
	if err != nil {
		return nil, err
	}
	sold := map[uuid.UUID][]catalogrules.OwnershipPrice{}
	for _, p := range current {
		sold[p.ProductID] = append(sold[p.ProductID], catalogrules.OwnershipPrice{Recurring: p.BillingIntervalHours != nil || p.BillingIntervalMonths != nil, AccessDuration: p.AccessDurationHours != nil})
	}

	out := &Quote{Lines: make([]QuotedLine, len(lines))}
	claims := map[string]int{}
	seenProducts := map[uuid.UUID]int{}
	credits := 0
	for i, l := range lines {
		line := &out.Lines[i]
		line.Quantity = l.Quantity
		price := prices[l.PriceID]
		if price == nil {
			line.Refusal = refusal(RefusalUnavailable, "The price does not exist.")
			continue
		}
		product := products[price.ProductID]
		if j, dup := seenProducts[product.ID]; dup {
			return nil, apperr.Invalidf("lines[%d] buys the product lines[%d] buys; set one line's quantity", i, j).WithParam(fmt.Sprintf("lines[%d].price_id", i))
		}
		seenProducts[product.ID] = i
		line.Price, line.Product = price, product
		line.Ownership = catalogrules.DeriveOwnership(product.Ownership, product.CreditGrant != nil, sold[product.ID])
		if price.IsRecurring() {
			line.Ownership = catalog.OwnershipUnique
		}
		if chosen, refused := chosenAmount(price, l.Amount); refused != nil {
			line.Refusal = refused
		} else {
			line.Price = chosen
		}
		price = line.Price
		line.UnitAmount = price.Amount
		switch {
		case line.Refusal != nil:
		case !price.IsPurchasable() || !product.IsPurchasable():
			line.Refusal = refusal(RefusalUnavailable, "The price is not for sale.")
		case price.IsRecurring() && price.Amount <= 0:
			line.Refusal = refusal(RefusalUnavailable, "A free recurring price is not sold in an invoice.")
		case price.IsRecurring() && InMerchantUnit(price.Currency):
			line.Refusal = refusal(RefusalUnavailable, "A price in a merchant's unit is paid once, from the balance.")
		default:
			line.Quantity, line.Refusal = lineQuantity(price, line.Ownership, l.Quantity)
		}
		if line.Refusal != nil {
			continue
		}
		if out.Currency == "" {
			out.Currency = price.Currency
		} else if !strings.EqualFold(out.Currency, price.Currency) {
			line.Refusal = refusal(RefusalCurrencyMismatch, "The price is in "+price.Currency+"; the invoice is in "+out.Currency+".")
			continue
		}
		units := int64(1)
		if line.Quantity != nil {
			units = int64(*line.Quantity)
		}
		if line.UnitAmount > 0 && units > math.MaxInt64/line.UnitAmount {
			line.Refusal = refusal(RefusalQuantityInvalid, "The line's amount is too large.")
			continue
		}
		line.Amount = line.UnitAmount * units
		if product.CreditGrant != nil {
			credit, err := creditSnapshot(ctx, q, merchantID, product, price)
			if err != nil || price.Amount <= 0 || credits > 0 {
				line.Refusal = refusal(RefusalUnavailable, "An invoice buys at most one credit product, at a price.")
				continue
			}
			credits++
			line.Credit = credit
		}
		if line.Ownership == catalog.OwnershipUnique || price.IsRecurring() {
			line.ClaimKey = ownership.Key(product.ID, product.TierGroup)
			if j, dup := claims[line.ClaimKey]; dup {
				return nil, apperr.Invalidf("lines[%d] buys what lines[%d] buys", i, j).WithParam(fmt.Sprintf("lines[%d].price_id", i))
			}
			claims[line.ClaimKey] = i
		}
	}
	if customerID != uuid.Nil {
		if err := refuseHeld(ctx, q, merchantID, customerID, out.Lines, uuid.Nil, false, at); err != nil {
			return nil, err
		}
		if err := refuseUnentitled(ctx, s.DB, q, merchantID, customerID, out.Lines, at, true); err != nil {
			return nil, err
		}
	}
	for _, l := range out.Lines {
		if l.Refusal == nil {
			if out.Total > math.MaxInt64-l.Amount {
				return nil, apperr.Invalidf("the invoice's total is too large").WithParam("lines")
			}
			out.Total += l.Amount
		}
	}
	out.Subtotal = out.Total
	if currency.IsUnitCode(out.Currency) {
		if out.Reg, err = merchantconfig.StoredRegistry(ctx, q, merchantID); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// chosenAmount is the price a line buys at: the price, or, when its customer
// chooses the amount, a copy at the amount chosen within its bounds.
func chosenAmount(price *models.Price, amount *catalog.Decimal) (*models.Price, *billing.LineRefusal) {
	if price.CustomerAmount == nil {
		if amount != nil {
			return price, refusal(RefusalAmountNotAllowed, "The price is fixed: send no amount.")
		}
		return price, nil
	}
	bounds := price.CustomerAmount
	if amount == nil {
		return price, refusal(RefusalAmountRequired, "The customer chooses this price's amount: send one.")
	}
	minAmt, minErr := moneyutil.FormatMoney(bounds.MinAmount, price.Currency)
	maxAmt, maxErr := moneyutil.FormatMoney(bounds.MaxAmount, price.Currency)
	if price.IsRecurring() || minErr != nil || maxErr != nil || bounds.MinAmount <= 0 || bounds.MaxAmount < bounds.MinAmount {
		return price, refusal(RefusalUnavailable, "The price is not for sale.")
	}
	parsed, err := moneyutil.ParseMoney(price.Currency, *amount)
	if err != nil {
		return price, refusal(RefusalAmountInvalid, "The amount is invalid.")
	}
	if parsed < bounds.MinAmount || parsed > bounds.MaxAmount {
		return price, refusal(RefusalAmountInvalid, fmt.Sprintf("The amount is %s to %s.", minAmt, maxAmt))
	}
	if _, err := moneyutil.NativeToRailMinorExact(price.Currency, parsed); err != nil {
		return price, refusal(RefusalAmountInvalid, "The amount is not a whole number of the currency's smallest unit.")
	}
	chosen := *price
	chosen.Amount = parsed
	return &chosen, nil
}

// lineQuantity is a line's quantity under its price: seats within a per-seat
// price's bounds (its minimum when omitted), none on another recurring price,
// units of a consumable, and 1 on another one-time price.
func lineQuantity(price *models.Price, ownership catalog.Ownership, asked *int) (*int, *billing.LineRefusal) {
	one := 1
	if price.IsRecurring() {
		low, high, perSeat := SeatBounds(price)
		switch {
		case !perSeat && asked != nil:
			return nil, refusal(RefusalQuantityNotAllowed, "The price has no seats: send no quantity.")
		case !perSeat:
			return nil, nil
		case asked == nil:
			return &low, nil
		case *asked < low || *asked > high:
			return asked, refusal(RefusalQuantityInvalid, fmt.Sprintf("The price sells %d to %d seats.", low, high))
		}
		return asked, nil
	}
	qty := &one
	if asked != nil {
		qty = asked
		switch {
		case *qty > MaxQuantity:
			return qty, refusal(RefusalQuantityInvalid, fmt.Sprintf("The maximum quantity is %d.", MaxQuantity))
		case *qty > 1 && ownership != catalog.OwnershipConsumable:
			return qty, refusal(RefusalQuantityInvalid, "Only a consumable line takes a quantity above 1.")
		}
	}
	if price.AccessDurationHours != nil {
		if _, ok := accessDuration(*price.AccessDurationHours, *qty); !ok {
			if *price.AccessDurationHours > 0 {
				if maxQty := syntax.MaxDurationHours / *price.AccessDurationHours; maxQty > 0 {
					return qty, refusal(RefusalQuantityInvalid, fmt.Sprintf("The maximum quantity for this pass is %d.", maxQty))
				}
			}
			return qty, refusal(RefusalQuantityInvalid, "The line's access duration is too large.")
		}
	}
	return qty, nil
}

// accessDuration is one line's stacked pass duration (hours * quantity), false
// when non-positive or past what time.Duration holds.
func accessDuration(hours, quantity int) (time.Duration, bool) {
	if hours <= 0 || quantity <= 0 || hours > syntax.MaxDurationHours/quantity {
		return 0, false
	}
	return time.Duration(int64(hours)*int64(quantity)) * time.Hour, true
}

// SeatBounds is a per-seat price's quantity bounds; a recurring price
// without them has no seats.
func SeatBounds(price *models.Price) (low, high int, ok bool) {
	if price == nil || price.Quantity == nil {
		return 0, 0, false
	}
	return price.Quantity.Min, price.Quantity.Max, true
}

// creditSnapshot is a credit product's frozen benefit for one unit of price.
func creditSnapshot(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, product *models.Product, price *models.Price) (*models.CreditGrantSnapshot, error) {
	if price.IsRecurring() && price.ProviderOwned {
		return nil, fmt.Errorf("recurring credit benefits require an engine-owned price")
	}
	if price.IsRecurring() && product.CreditGrant.FromPayment {
		return nil, fmt.Errorf("credit_grant.from_payment only applies to one-off deposit prices")
	}
	scale, err := ledger.UnitScaleOf(ctx, q, merchantID, string(product.CreditGrant.Currency))
	if err != nil {
		return nil, err
	}
	return models.AcceptCreditGrant(product.CreditGrant, price.Currency, price.Amount, scale)
}
