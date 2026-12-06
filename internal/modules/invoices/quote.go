package invoices

import (
	"context"
	"fmt"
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
	"github.com/open-rails/openrails/internal/ownership"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// Quote is lines priced as an invoice freezes them.
type Quote struct {
	Currency       string
	Subtotal       int64
	DiscountAmount int64
	Total          int64
	Discount       *models.DiscountSnapshot
	Lines          []QuotedLine
	Reg            currency.Registry
}

// QuotedLine is one priced line, or why it cannot be bought.
type QuotedLine struct {
	Price   *models.Price
	Product *models.Product
	// Quantity is nil on a recurring line of a price without seats.
	Quantity       *int
	UnitAmount     int64
	Amount         int64
	DiscountAmount int64
	Ownership      catalog.Ownership
	ClaimKey       string
	Credit         *models.CreditGrantSnapshot
	Refusal        *billing.LineRefusal
}

// ApplyDiscount writes a validated discount allocation onto the quote.
func (q *Quote) ApplyDiscount(applied *discounts.Applied) {
	if applied == nil {
		return
	}
	q.Subtotal = applied.Allocation.Subtotal
	q.DiscountAmount = applied.Allocation.DiscountAmount
	q.Total = applied.Allocation.Total
	snap := applied.Snapshot
	q.Discount = &snap
	for i := range q.Lines {
		if i < len(applied.Allocation.LineDiscounts) {
			q.Lines[i].DiscountAmount = applied.Allocation.LineDiscounts[i]
		}
	}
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
		Currency:       catalog.Currency(q.Currency),
		Subtotal:       amount(subtotal, q.Currency),
		DiscountAmount: amount(q.DiscountAmount, q.Currency),
		Total:          amount(q.Total, q.Currency),
		Discount:       q.Discount.Wire(&money),
		Lines:          make([]billing.PreviewLine, 0, len(q.Lines)),
		PaymentOptions: options,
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
			DiscountAmount: amount(l.DiscountAmount, cur), Ownership: l.Ownership, Refusal: l.Refusal,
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
