// Package credits keeps the credit lots on customers' balances. A lot is a
// credit_grants row; every movement of its units is a units-book transfer
// naming it, and the ledger counts the legs on its balance account, so
// remaining is units_credited - units_debited. A paid lot's money moves with
// its units in the general ledger (books.MoveCredit).
package credits

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/money/books"
	"github.com/open-rails/openrails/internal/modules/money/ledger"
)

// FundingSource is where a lot's units came from.
type FundingSource string

const (
	// Purchase was paid by a one-off invoice line or a charge's change.
	Purchase FundingSource = "purchase"
	// Recurring was paid by a cycle of a recurring price.
	Recurring FundingSource = "recurring"
	// Grant and Promotion were given by the merchant.
	Grant     FundingSource = "grant"
	Promotion FundingSource = "promotion"
	// Import came from another system and may declare what was paid.
	Import FundingSource = "import"
)

// Paid reports whether lots of the source were bought.
func (f FundingSource) Paid() bool { return f == Purchase || f == Recurring }

// Valid reports whether f is a funding source.
func (f FundingSource) Valid() bool {
	switch f {
	case Purchase, Recurring, Grant, Promotion, Import:
		return true
	}
	return false
}

// ErrInsufficientCredits is a spend the customer's live lots cannot cover.
var ErrInsufficientCredits = errors.New("credits: insufficient credits")

// Lots is one merchant's credit lots over a query handle. Compose it inside
// the caller's transaction so a lot and its transfers commit together.
type Lots struct {
	q        *gen.Queries
	merchant uuid.UUID
	money    *ledger.Ledger
	now      func() time.Time
	// liveAt, when set, is the instant Spend's lots must not have lapsed by,
	// in place of now.
	liveAt *time.Time
	books  *books.Books
}

// New binds a merchant's lots to a query handle and the caller's clock.
func New(q *gen.Queries, merchant uuid.UUID, now func() time.Time) *Lots {
	clock := func() time.Time { return now().UTC().Truncate(time.Microsecond) }
	return &Lots{q: q, merchant: merchant, money: ledger.New(q, merchant).SetClock(clock), now: clock, books: books.New(q, merchant)}
}

// DrawLiveAt makes Spend draw the lots that had not lapsed by t in place of
// now: a running charge's posting through the instant after t. nil restores
// now.
func (l *Lots) DrawLiveAt(t *time.Time) { l.liveAt = t }

// Issue is a new lot.
type Issue struct {
	Customer uuid.UUID
	Unit     string
	Units    int64
	Funding  FundingSource
	// PaidAmount and PaidCurrency are what was paid for the lot; both nil
	// for a gift.
	PaidAmount   *int64
	PaidCurrency *string
	// Source and SourceID are the funding's label and once-only key ("" for
	// none); Invoker is who funded it.
	Source, SourceID, Invoker     string
	Product, InvoiceLine, Payment *uuid.UUID
	Description                   *string
	// StartsAt zero is now; ExpiresAt nil never lapses.
	StartsAt  time.Time
	ExpiresAt *time.Time
}

func (in Issue) validate() error {
	switch {
	case in.Customer == uuid.Nil || in.Units <= 0 || in.Unit == "":
		return fmt.Errorf("credits: a lot needs its customer, unit and positive units")
	case !in.Funding.Valid():
		return fmt.Errorf("credits: unknown funding source %q", in.Funding)
	case (in.PaidAmount == nil) != (in.PaidCurrency == nil):
		return fmt.Errorf("credits: a paid amount needs its currency")
	case in.PaidAmount != nil && *in.PaidAmount <= 0:
		return fmt.Errorf("credits: the paid amount must be positive")
	case in.Funding != Import && in.Funding.Paid() != (in.PaidAmount != nil):
		return fmt.Errorf("credits: a %s lot is paid only when it was bought", in.Funding)
	case in.Source == "" || in.Invoker == "":
		return fmt.Errorf("credits: a lot needs its source and invoker")
	}
	return nil
}

// Issue appends a lot and posts its deposit.
func (l *Lots) Issue(ctx context.Context, in Issue) (gen.BillingCreditGrant, error) {
	if err := in.validate(); err != nil {
		return gen.BillingCreditGrant{}, err
	}
	starts := in.StartsAt
	if starts.IsZero() {
		starts = l.now()
	}
	account, err := l.money.EnsureCustomerBalance(ctx, in.Customer, in.Unit)
	if err != nil {
		return gen.BillingCreditGrant{}, err
	}
	var sourceID *string
	if in.SourceID != "" {
		sourceID = &in.SourceID
	}
	if in.Description != nil && *in.Description == "" {
		in.Description = nil
	}
	lot, err := l.q.InsertCreditGrant(ctx, gen.InsertCreditGrantParams{
		MerchantID: l.merchant, CustomerID: in.Customer, AccountID: account, Unit: in.Unit, Units: in.Units,
		FundingSource: string(in.Funding), PaidAmount: in.PaidAmount, PaidCurrency: in.PaidCurrency,
		Source: in.Source, SourceID: sourceID, Invoker: in.Invoker, ProductID: in.Product, InvoiceLineID: in.InvoiceLine,
		PaymentID: in.Payment, Description: in.Description, StartsAt: starts, ExpiresAt: in.ExpiresAt,
	})
	if err != nil {
		return lot, fmt.Errorf("credits: record the lot: %w", err)
	}
	if err := l.Materialize(ctx, lot.ID); err != nil {
		return lot, err
	}
	if lot.PaidAmount != nil {
		if err := books.RequireBooked(ctx, l.q, l.merchant, lot.ID); err != nil {
			return lot, err
		}
	}
	return l.Get(ctx, lot.ID)
}

// Get reads a lot.
func (l *Lots) Get(ctx context.Context, id uuid.UUID) (gen.BillingCreditGrant, error) {
	return l.q.GetCreditLot(ctx, gen.GetCreditLotParams{MerchantID: l.merchant, ID: id})
}

// Remaining is a lot's units left on its balance.
func Remaining(lot gen.BillingCreditGrant) int64 { return lot.UnitsCredited - lot.UnitsDebited }

// Materialize posts what a lot records and its ledger lacks: the deposit and
// price deferral of a lot none of whose units posted. Idempotent; run it under the customer's
// lock.
func (l *Lots) Materialize(ctx context.Context, id uuid.UUID) error {
	lot, err := l.Get(ctx, id)
	if err != nil {
		return fmt.Errorf("credits: load lot %s: %w", id, err)
	}
	if lot.UnitsCredited > 0 {
		return nil
	}
	// A bought lot's units were sold, a gift's granted.
	from := ledger.UnitsGranted
	if lot.PaidAmount != nil {
		from = ledger.UnitsSold
	}
	coord := ledger.Coord{Operation: ledger.OpDeposit, Source: "grant", SourceID: lot.ID.String()}
	if _, err := l.money.DepositFrom(ctx, from, lot.CustomerID, lot.Unit, lot.Units, coord, lot.ID); err != nil {
		return fmt.Errorf("credits: deposit lot %s: %w", lot.ID, err)
	}
	if err := l.deferPrice(ctx, lot); err != nil {
		return err
	}
	// A lot that lapses is expired by its balance's watch.
	if lot.ExpiresAt != nil {
		if err := ledger.WatchLapsingCredit(ctx, l.q, gen.WatchLapsingCreditParams{MerchantID: l.merchant, CustomerID: lot.CustomerID, Currency: lot.Unit, Now: l.now()}); err != nil {
			return fmt.Errorf("credits: watch the lapsing lot: %w", err)
		}
	}
	return nil
}

// deferPrice defers a paid lot's price from its payment, or an import's declared
// price from opening balances. A bought lot recorded before its payment (a
// charge's change) is deferred by Fund once the payment is.
func (l *Lots) deferPrice(ctx context.Context, lot gen.BillingCreditGrant) error {
	if lot.PaidAmount == nil {
		return nil
	}
	var payment *gen.BillingPayment
	if lot.PaymentID != nil {
		p, err := l.q.GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: l.merchant, ID: *lot.PaymentID})
		if err != nil {
			return fmt.Errorf("credits: load lot %s's payment: %w", lot.ID, err)
		}
		payment = &p
	}
	err := l.books.IssueCredit(ctx, books.CreditLotOf(lot), payment)
	if errors.Is(err, books.ErrCreditUnfunded) {
		return nil
	}
	return err
}

// Fund defers a bought lot's price from the payment recorded after it: the
// change a charge paid beyond its invoice. The commit refuses a bought lot left
// undeferred (books.RequireBooked).
func (l *Lots) Fund(ctx context.Context, id uuid.UUID, payment gen.BillingPayment) error {
	lot, err := l.Get(ctx, id)
	if err != nil {
		return fmt.Errorf("credits: load lot %s: %w", id, err)
	}
	return l.books.IssueCredit(ctx, books.CreditLotOf(lot), &payment)
}

// move posts the money of a units-book leg that moved a lot's units.
func (l *Lots) move(ctx context.Context, lot uuid.UUID, kind books.CreditMoveKind, leg gen.BillingLedgerTransfer, into *books.Line) error {
	current, err := l.Get(ctx, lot)
	if err != nil {
		return fmt.Errorf("credits: reload lot %s: %w", lot, err)
	}
	return l.books.MoveCredit(ctx, books.CreditLotOf(current), books.CreditMove{
		Kind: kind, Units: leg.Amount, At: leg.EffectiveAt, Into: into,
		Coord: books.Coord{Operation: books.Operation(leg.Operation), Source: leg.Source, SourceID: leg.SourceID},
	})
}

// SyncRefunding writes what the pending refunds of payment withdrew from the
// lot it bought, if any: after a refund of it is reserved, released or
// settled, in that transaction.
func (l *Lots) SyncRefunding(ctx context.Context, payment uuid.UUID) error {
	return l.q.SyncCreditGrantRefunding(ctx, gen.SyncCreditGrantRefundingParams{MerchantID: l.merchant, PaymentID: payment})
}

// MissingDeposits are lots none of whose units posted
// (derive.grant_effect.missing); customer nil reads the whole merchant.
// Repair = Materialize.
func (l *Lots) MissingDeposits(ctx context.Context, customer *uuid.UUID, limit int32) ([]gen.BillingCreditGrant, error) {
	return l.q.ListCreditLotsMissingDeposit(ctx, gen.ListCreditLotsMissingDepositParams{MerchantID: l.merchant, CustomerID: customer, RowLimit: limit})
}

// RefundingDrifts are purchased lots whose refunding units disagree with
// their payment's pending refunds (derive.credit_refunding.mismatch). Repair
// = SyncRefunding.
func (l *Lots) RefundingDrifts(ctx context.Context, customer *uuid.UUID, limit int32) ([]gen.BillingCreditGrant, error) {
	return l.q.ListCreditRefundingDrifts(ctx, gen.ListCreditRefundingDriftsParams{MerchantID: l.merchant, CustomerID: customer, RowLimit: limit})
}
