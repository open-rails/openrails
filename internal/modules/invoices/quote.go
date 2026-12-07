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
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/discounts"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/modules/tax"
	"github.com/open-rails/openrails/internal/ownership"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// Quote is lines priced as an invoice freezes them.
type Quote struct {
	Currency           string
	Subtotal           int64
	DiscountAmount     int64
	TaxAmount          int64
	TaxInclusiveAmount int64
	TaxProvider        billing.TaxProvider
	TaxCalculationID   *string
	TaxAddress         *billing.TaxAddress
	TaxExempt          billing.TaxExempt
	CustomerTaxID      *billing.TaxID
	TaxLines           []tax.CalculatedTaxLine
	Total              int64
	Discount           *models.DiscountSnapshot
	Lines              []QuotedLine
	Reg                currency.Registry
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

// ApplyDiscount writes a validated discount allocation onto the quote.
func (q *Quote) ApplyDiscount(applied *discounts.Applied) {
	if applied == nil {
		return
	}
	q.Subtotal = applied.Allocation.Subtotal
	q.DiscountAmount = applied.Allocation.DiscountAmount
	q.Total = applied.Allocation.Total + q.TaxAmount
	snap := applied.Snapshot
	q.Discount = &snap
	for i := range q.Lines {
		if i < len(applied.Allocation.LineDiscounts) {
			q.Lines[i].DiscountAmount = applied.Allocation.LineDiscounts[i]
		}
	}
}

// ApplyTax writes a validated tax calculation onto the quote using
// discount-before-tax composition: total = subtotal - discount_amount + tax_amount.
func (q *Quote) ApplyTax(calc *tax.Calculation) {
	if calc == nil {
		return
	}
	q.TaxProvider = calc.Provider
	q.TaxCalculationID = calc.CalculationID
	q.TaxAddress = calc.Address
	q.TaxExempt = calc.TaxExempt
	q.CustomerTaxID = calc.CustomerTaxID
	q.TaxAmount = calc.TaxAmount
	q.TaxInclusiveAmount = calc.TaxInclusiveAmount
	q.TaxLines = calc.Lines
	q.Total = q.Subtotal - q.DiscountAmount + q.TaxAmount
	for i := range q.Lines {
		q.Lines[i].TaxAmount = calc.LineTaxAmounts[i]
		q.Lines[i].TaxInclusiveAmount = calc.LineInclusiveTax[i]
	}
}

// QuoteTaxOptions configures optional behaviors of CalculateQuoteTaxWithOptions.
type QuoteTaxOptions struct {
	// AllowMissingAddress allows a zero-tax draft view when RequireAddress is
	// enabled and the customer has not yet supplied a tax address.
	AllowMissingAddress bool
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
	taxSettings, err := loadMerchantTaxSettings(ctx, d)
	if err != nil {
		return err
	}
	if taxSettings.Mode == "" || taxSettings.Mode == billing.TaxModeNone {
		quote.ApplyTax(&tax.Calculation{
			Provider:  billing.TaxProviderNone,
			Address:   normOverride,
			TaxExempt: billing.TaxExemptNone,
		})
		return nil
	}
	taxInput, err := buildQuoteTaxInput(ctx, q, merchantID, customerID, quote, normOverride, opts.AllowMissingAddress)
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
	if quote == nil || quote.Refused() >= 0 || quote.Currency == "" || InMerchantUnit(quote.Currency) {
		return nil, nil
	}
	taxSettings, err := loadMerchantTaxSettings(ctx, d)
	if err != nil {
		return nil, err
	}
	if taxSettings.Mode != billing.TaxModeExternal {
		return nil, nil
	}
	normOverride, err := tax.NormalizeAddress(overrideAddr, "tax_address")
	if err != nil {
		return nil, err
	}
	taxInput, err := buildQuoteTaxInput(ctx, d.Gen(ctx), merchantID, customerID, quote, normOverride, false)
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
	if d == nil {
		return tax.DefaultSettings(), nil
	}
	cfg, ok, err := merchantconfig.NewStore(d).Get(ctx)
	if err != nil {
		return billing.TaxSettings{}, fmt.Errorf("load merchant tax settings: %w", err)
	}
	if !ok {
		return tax.DefaultSettings(), nil
	}
	return cfg.Tax, nil
}

func buildQuoteTaxInput(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID, quote *Quote, normOverride *billing.TaxAddress, allowMissingAddress bool) (tax.Input, error) {
	var (
		custAddr  *billing.TaxAddress
		custTaxID *billing.TaxID
		exempt    = billing.TaxExemptNone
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
	}
	effectiveAddr := normOverride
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
			PriceID:       l.Price.PublicID,
			TaxCode:       models.DerefStr(l.Product.TaxCode),
			Description:   l.Product.DisplayName,
			Quantity:      qty,
			TaxableAmount: taxable,
		})
	}
	return tax.Input{
		MerchantID:          merchantID,
		CustomerID:          customerID,
		Currency:            quote.Currency,
		Address:             effectiveAddr,
		CustomerTaxID:       custTaxID,
		TaxExempt:           exempt,
		Lines:               lines,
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
		Discount:           q.Discount.Wire(&money),
		TaxLines:           tax.WireTaxLines(&money, q.Currency, q.TaxLines),
		Lines:              make([]billing.PreviewLine, 0, len(q.Lines)),
		PaymentOptions:     options,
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
		if line.Ownership == catalog.OwnershipUnique {
			line.ClaimKey = ownership.Key(product.ID, product.TierGroup)
			if j, dup := claims[line.ClaimKey]; dup {
				return nil, apperr.Invalidf("lines[%d] buys what lines[%d] buys", i, j).WithParam(fmt.Sprintf("lines[%d].price_id", i))
			}
			claims[line.ClaimKey] = i
		}
	}
	if err := refuseHeld(ctx, q, merchantID, customerID, out.Lines, uuid.Nil, false, at); err != nil {
		return nil, err
	}
	if err := refuseUnentitled(ctx, q, merchantID, customerID, out.Lines, at); err != nil {
		return nil, err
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
	switch {
	case asked == nil:
		return &one, nil
	case *asked > MaxQuantity:
		return asked, refusal(RefusalQuantityInvalid, fmt.Sprintf("The maximum quantity is %d.", MaxQuantity))
	case *asked > 1 && ownership != catalog.OwnershipConsumable:
		return asked, refusal(RefusalQuantityInvalid, "Only a consumable line takes a quantity above 1.")
	}
	return asked, nil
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
