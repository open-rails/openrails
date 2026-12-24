package ledger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/invoices/fulfil"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// CreditFulfilmentHandler delivers a paid invoice line's frozen service-credit
// promise inside the settlement transaction.
func CreditFulfilmentHandler() fulfil.Handler {
	return fulfil.HandlerFunc(func(ctx context.Context, d *db.DB, req fulfil.Request) (fulfil.Result, error) {
		if req.Charge == nil {
			return fulfil.Result{}, errors.New("a credit line needs its charge")
		}
		return fulfil.Result{}, fundCreditLine(ctx, d, req.Line, req.Charge.PaymentID, req.Now, req.Clock)
	})
}

// purchasedCreditParams contains the accepted payment's immutable benefit and
// cash funding. Expiry is frozen by the purchase, never recomputed on replay.
type purchasedCreditParams struct {
	CustomerID    billing.CustomerID
	PaymentID     uuid.UUID
	ProductID     uuid.UUID
	InvoiceLineID uuid.UUID
	Currency      string
	Amount        int64
	PaidAmount    int64
	StartsAt      time.Time
	ExpiresAt     *time.Time
	Description   string
}

// creditOf reads a line's frozen credit benefit.
func creditOf(l gen.BillingInvoiceLine) (*models.CreditGrantSnapshot, error) {
	if len(l.CreditGrant) == 0 || string(l.CreditGrant) == "null" {
		return nil, nil
	}
	var out models.CreditGrantSnapshot
	if err := json.Unmarshal(l.CreditGrant, &out); err != nil {
		return nil, err
	}
	return &out, out.Validate()
}

// fundCreditLine delivers the invoice's frozen service-credit promise. Money paid
// is the line's amount, independently of the credit granted. The caller owns
// the settlement transaction, so payment, grant and renewal advance together.
func fundCreditLine(ctx context.Context, d *db.DB, line gen.BillingInvoiceLine, paymentID uuid.UUID, now time.Time, clock clockwork.Clock) error {
	credit, err := creditOf(line)
	if err != nil || credit == nil {
		return err
	}
	if err := credit.Validate(); err != nil {
		return err
	}
	quantity := int64(fulfil.Seats(line.Quantity))
	if quantity <= 0 || credit.Amount > math.MaxInt64/quantity {
		return fmt.Errorf("invoice credit amount overflows")
	}
	expires := now.AddDate(0, 0, credit.ExpiresAfterDays)
	_, err = fundPurchasedCredit(ctx, d, clock, purchasedCreditParams{
		CustomerID: billing.CustomerID(line.CustomerID), PaymentID: paymentID, ProductID: models.DerefUUID(line.ProductID), InvoiceLineID: line.ID,
		Amount: credit.Amount * quantity, PaidAmount: creditFunding(line), Currency: credit.Currency, StartsAt: now, ExpiresAt: &expires,
		Description: line.Description,
	})
	return err
}

// creditFunding is the frozen line's pre-tax cash basis.
func creditFunding(line gen.BillingInvoiceLine) int64 {
	return line.Amount - line.DiscountAmount - line.TaxInclusiveAmount
}

// fundPurchasedCredit appends one wallet grant per successful payment. A DB bound
// to the payment transaction keeps settlement, grant and funding atomic.
func fundPurchasedCredit(ctx context.Context, d *db.DB, clock clockwork.Clock, p purchasedCreditParams) (uuid.UUID, error) {
	if d == nil {
		return uuid.Nil, fmt.Errorf("money service not initialized")
	}
	if p.InvoiceLineID == uuid.Nil || p.PaymentID == uuid.Nil || p.ProductID == uuid.Nil || p.CustomerID.IsZero() || p.Amount <= 0 || p.PaidAmount <= 0 || p.StartsAt.IsZero() {
		return uuid.Nil, fmt.Errorf("purchased credit requires payment, product, customer, positive amounts and accepted start time")
	}
	p.Currency = strings.ToUpper(strings.TrimSpace(p.Currency))
	if err := moneyutil.ValidateBalanceCurrency(p.Currency); err != nil {
		return uuid.Nil, err
	}
	p.StartsAt = p.StartsAt.UTC().Truncate(time.Microsecond)
	if p.ExpiresAt != nil {
		t := p.ExpiresAt.UTC().Truncate(time.Microsecond)
		p.ExpiresAt = &t
		if !t.After(p.StartsAt) {
			return uuid.Nil, fmt.Errorf("credit expiry must follow accepted start")
		}
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return uuid.Nil, err
	}
	now := timeutil.FirstClock(clock).Now
	var result uuid.UUID
	err = d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		book := NewBook(q, mid.UUID(), now)
		// A unit's first grant takes the units lock before the customer's.
		if _, err := book.UnitScale(ctx, p.Currency); err != nil {
			return err
		}
		held, _, err := lockCustomerBalance(ctx, q, mid.UUID(), p.CustomerID.UUID(), p.Currency, now)
		if err != nil {
			return err
		}
		payment, err := q.GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: mid.UUID(), ID: p.PaymentID})
		if err != nil {
			return fmt.Errorf("load credit funding payment: %w", err)
		}
		// A grant is of a merchant's unit, or of the currency its payment was
		// in.
		if payment.CustomerID != p.CustomerID.UUID() || payment.ReversalKind != nil || (!currency.IsUnitCode(p.Currency) && p.Currency != payment.Currency) {
			return fmt.Errorf("credit funding does not match its charge")
		}
		line, err := q.GetInvoiceLine(ctx, gen.GetInvoiceLineParams{MerchantID: mid.UUID(), ID: p.InvoiceLineID})
		if err != nil {
			return fmt.Errorf("load credit invoice line: %w", err)
		}
		if payment.InvoiceID == nil || line.InvoiceID != *payment.InvoiceID || line.ProductID == nil || *line.ProductID != p.ProductID || creditFunding(line) != p.PaidAmount {
			return fmt.Errorf("credit funding does not match its invoice line")
		}
		existing, err := q.GetPurchasedWalletGrant(ctx, gen.GetPurchasedWalletGrantParams{MerchantID: mid.UUID(), PaymentID: p.PaymentID})
		if err == nil {
			if existing.CustomerID != p.CustomerID.UUID() || existing.ProductID == nil || *existing.ProductID != p.ProductID || existing.Amount != p.Amount || existing.Currency != p.Currency || !existing.EffectiveAt.Equal(p.StartsAt) || !sameCreditExpiry(existing.ExpiresAt, p.ExpiresAt) || existing.PaidAmount != p.PaidAmount {
				return fmt.Errorf("payment credit terms changed: %w", billing.ErrIdempotencyKeyReused)
			}
			result = existing.ID
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if held > math.MaxInt64-p.Amount {
			return fmt.Errorf("credit purchase would overflow balance")
		}
		// A recurring price's line delivers its cycle's credit.
		funding := Purchase
		if line.BillingIntervalHours != nil || line.BillingIntervalMonths != nil {
			funding = Recurring
		}
		var description *string
		if p.Description != "" {
			description = &p.Description
		}
		grant, err := book.Issue(ctx, Issue{
			Customer: p.CustomerID.UUID(), Currency: p.Currency, Amount: p.Amount, Funding: funding,
			PaidAmount: p.PaidAmount, PaidCurrency: &payment.Currency,
			Source: "payment", SourceID: p.PaymentID.String(), Invoker: p.CustomerID.String(),
			Product: &p.ProductID, InvoiceLine: &p.InvoiceLineID, Payment: &p.PaymentID, Description: description,
			EffectiveAt: p.StartsAt, ExpiresAt: p.ExpiresAt,
		})
		if err != nil {
			return err
		}
		result = grant.ID
		return nil
	})
	return result, err
}

func sameCreditExpiry(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

// lockCustomerBalance takes the customer's spend lock and reads its balance in
// the currency and what the balance has not taken of it: pending usage and
// running charges' accrual.
func lockCustomerBalance(ctx context.Context, q *gen.Queries, mid, customer uuid.UUID, currency string, now func() time.Time) (int64, int64, error) {
	book := NewBook(q, mid, now)
	if err := book.LockCustomer(ctx, customer); err != nil {
		return 0, 0, err
	}
	row, found, err := book.Get(ctx, customer, currency)
	if err != nil || !found {
		return 0, 0, err
	}
	unposted, err := ReadUnposted(ctx, q, Ledger(q), mid, customer, currency, now(), nil)
	if err != nil {
		return 0, 0, err
	}
	return row.Balance, unposted.Pending + unposted.Accrued, nil
}
