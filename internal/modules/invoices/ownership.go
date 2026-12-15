package invoices

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/ownership"
)

// refuseHeld refuses the unique lines another holder holds (package
// ownership): one the customer owns and, when paying, another purchase whose
// payment is in progress (except is the payable being paid) or an unresolved
// enrollment.
func refuseHeld(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID, lines []QuotedLine, except uuid.UUID, paying bool, at time.Time) error {
	unique := uniqueLines(lines)
	if len(unique) == 0 {
		return nil
	}
	holders, err := ownership.Holders(ctx, q, merchantID, customerID, unique, except, at)
	if err != nil {
		return err
	}
	for i := range lines {
		l := &lines[i]
		if l.Refusal != nil || l.ClaimKey == "" {
			continue
		}
		if l.Refusal = ownership.HeldBy(lineOf(*l), holders, paying); l.Refusal != nil || !paying {
			continue
		}
		reason, err := intents.MembershipSlot{MerchantID: merchantID, CustomerID: customerID, ProductID: l.Product.ID, At: at}.Pending(ctx, q)
		if err != nil {
			return err
		}
		if reason != "" {
			l.Refusal = refusal(RefusalAlreadyOwned, "Another purchase of this by the customer awaits its payment.")
		}
	}
	return nil
}

func lineOf(l QuotedLine) ownership.Line {
	return ownership.Line{Product: l.Product.ID, TierGroup: l.Product.TierGroup, Key: l.ClaimKey}
}

func uniqueLines(lines []QuotedLine) []ownership.Line {
	var out []ownership.Line
	for _, l := range lines {
		if l.Refusal == nil && l.ClaimKey != "" {
			out = append(out, lineOf(l))
		}
	}
	return out
}

// frozen are a payable's frozen unique lines as quoted lines, with their
// products as they are now.
func frozen(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, lines []gen.BillingInvoiceLine) ([]QuotedLine, error) {
	out := make([]QuotedLine, len(lines))
	var ids []uuid.UUID
	for _, l := range lines {
		if l.ClaimKey != nil && l.ProductID != nil {
			ids = append(ids, *l.ProductID)
		}
	}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := q.ListProductsByIDs(ctx, gen.ListProductsByIDsParams{MerchantID: merchantID, Ids: ids})
	if err != nil {
		return nil, err
	}
	products := make(map[uuid.UUID]*models.Product, len(rows))
	for _, row := range rows {
		p, err := models.ProductFromGen(row)
		if err != nil {
			return nil, err
		}
		products[p.ID] = p
	}
	for i, l := range lines {
		if l.ClaimKey == nil || l.ProductID == nil || products[*l.ProductID] == nil {
			continue
		}
		out[i] = QuotedLine{Product: products[*l.ProductID], ClaimKey: *l.ClaimKey}
	}
	return out, nil
}

// Owned are the positions of the frozen lines the customer owns now, read
// under the customer lock as a payment settles: they are not delivered.
func Owned(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID, lines []gen.BillingInvoiceLine, at time.Time) ([]int, error) {
	held, err := frozen(ctx, q, merchantID, lines)
	if err != nil {
		return nil, err
	}
	holders, err := ownership.Holders(ctx, q, merchantID, customerID, uniqueLines(held), uuid.Nil, at)
	if err != nil {
		return nil, err
	}
	var out []int
	for i, l := range held {
		if l.ClaimKey != "" && ownership.HeldBy(lineOf(l), holders, false) != nil {
			out = append(out, i)
		}
	}
	return out, nil
}

// CheckoutLines are a checkout's frozen lines as the invoice lines they become.
func CheckoutLines(lines []gen.BillingCheckoutSessionLine) []gen.BillingInvoiceLine {
	out := make([]gen.BillingInvoiceLine, 0, len(lines))
	for _, line := range lines {
		product := line.ProductID
		out = append(out, gen.BillingInvoiceLine{ProductID: &product, ClaimKey: line.ClaimKey, Amount: line.Amount, Description: line.Description, Position: line.Position})
	}
	return out
}

// QuoteStillBuyable refuses paying a quote as it is created: the payment
// starts with it, under the customer lock.
func (s *Service) QuoteStillBuyable(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID, quote *Quote, at time.Time) error {
	if err := refuseHeld(ctx, q, merchantID, customerID, quote.Lines, uuid.Nil, true, at); err != nil {
		return err
	}
	if i := quote.Refused(); i >= 0 {
		return &LineError{Index: i, Refusal: *quote.Lines[i].Refusal}
	}
	return nil
}

// CheckoutEntitled refuses a checkout whose products require entitlements the
// customer no longer holds.
func (s *Service) CheckoutEntitled(ctx context.Context, q *gen.Queries, session gen.BillingCheckoutSession, lines []gen.BillingCheckoutSessionLine, at time.Time) error {
	return entitled(ctx, s.DB, q, session.MerchantID, uuidOf(session.CustomerID), CheckoutLines(lines), at, true)
}
