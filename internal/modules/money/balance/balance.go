// Package balance keeps customers' balances: credit lots and the append-only,
// single-entry balance_transactions that move them and what customers owe.
// Post is the one writer: in the caller's transaction it takes the customer's
// lock, inserts the transaction once at its key and, only when it inserted,
// draws the lot it names and moves the customer's money account. The CHECKs on
// the lot (never below zero) and the balance (never negative) are the
// backstop of every spend.
package balance

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	unit "github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
)

// Type is balance_transactions.type, the public BalanceTransactionType.
type Type string

const (
	// Deposit adds a lot's units.
	Deposit Type = "deposit"
	// Spend draws a lot (negative); positive, it is usage given back as a
	// new lot.
	Spend Type = "spend"
	// Expire lapses a lot's rest.
	Expire Type = "expire"
	// Refund withdraws live units when a refund or chargeback settles.
	Refund Type = "refund"
	// OwedAccrual owes usage (negative: usage taken back).
	OwedAccrual Type = "owed_accrual"
	// OwedPayment is owed a rail collected.
	OwedPayment Type = "owed_payment"
	// OwedWriteoff cancels owed without money moving: a voided usage invoice.
	OwedWriteoff Type = "owed_writeoff"
	// OwedRepayment pays owed from a newly funded lot: the balance and owed
	// fall together.
	OwedRepayment Type = "owed_repayment"
	// OwedReopened owes again what a charged-back usage payment paid.
	OwedReopened Type = "owed_reopened"
)

// Operation is the kind of money write a transaction records, part of its
// key. The engine composes it and a caller supplies only (source,
// source_id), so two operations never alias on one caller key.
type Operation string

const (
	OpSpend    Operation = "spend"
	OpCapture  Operation = "capture"
	OpWithdraw Operation = "withdraw"
	OpDeposit  Operation = "deposit"
	// OpInvoice is an invoice line in a merchant's unit, paid from the
	// balance.
	OpInvoice          Operation = "order"
	OpCreditExpire     Operation = "credit_expire"
	OpCreditAdjustment Operation = "credit_adjustment"
	OpArrearsAccrual   Operation = "arrears_accrual"
	// OpUsagePosting is one posting of a customer's usage in a period.
	OpUsagePosting Operation = "usage_posting"
	// A usage invoice's owed payment and write-off.
	OpInvoicePayment       Operation = "invoice_payment"
	OpManualInvoicePayment Operation = "manual_invoice_payment"
	OpInvoiceVoid          Operation = "invoice_void"

	usageOpPrefix = "usage:"
)

// UsageOperation is the operation of a charged failed usage item's
// movements, at its lease and number.
func UsageOperation(eventType string) Operation {
	return Operation(usageOpPrefix + strings.TrimSpace(eventType))
}

// Coord is the key a money write posts at, within (merchant, customer,
// currency). All three parts are required.
type Coord struct {
	Operation Operation
	Source    string
	SourceID  string
}

// MaxCoordBytes bounds each part of a key; balance_transactions checks it.
const MaxCoordBytes = 512

// Validate refuses a partial key: a blank part, or an operation that is only
// a prefix, makes a write non-idempotent or ambiguous.
func (c Coord) Validate() error {
	if op := strings.TrimSpace(string(c.Operation)); op == "" || strings.HasSuffix(op, ":") {
		return fmt.Errorf("balance: operation required on the idempotency key")
	}
	if strings.TrimSpace(c.Source) == "" || strings.TrimSpace(c.SourceID) == "" {
		return fmt.Errorf("balance: source and source_id required on the idempotency key")
	}
	if len(c.Operation) > MaxCoordBytes || len(c.Source) > MaxCoordBytes || len(c.SourceID) > MaxCoordBytes {
		return fmt.Errorf("balance: each part of the idempotency key is at most %d bytes", MaxCoordBytes)
	}
	return nil
}

func (c Coord) String() string {
	return string(c.Operation) + "/" + c.Source + "/" + c.SourceID
}

var (
	// ErrInsufficientCredits is a spend the customer's live lots cannot cover.
	ErrInsufficientCredits = errors.New("balance: insufficient credits")
	// ErrMerchantUnitOwed refuses debt in a merchant's own unit: its units
	// are prepaid, never owed.
	ErrMerchantUnitOwed = errors.New("balance: nothing is owed in a merchant's unit")
	// ErrUndeclaredUnit refuses a lot in a unit the merchant does not
	// declare.
	ErrUndeclaredUnit = errors.New("balance: the merchant does not declare the unit")
)

// UnitsLock is the transaction lock key a unit's first lot takes, and a
// catalog write or settings change that could remove or rescale a unit
// takes, so neither sees the other half done.
func UnitsLock(merchant uuid.UUID) string { return "merchant-units:" + merchant.String() }

// Book is one merchant's balances over a query handle. Compose it inside the
// caller's transaction so a movement and what it moves commit together.
type Book struct {
	q        *gen.Queries
	merchant uuid.UUID
	now      func() time.Time
	// liveAt, when set, is the instant Spend's lots must not have lapsed by,
	// in place of now.
	liveAt *time.Time
}

// New binds a merchant's balances to a query handle and the caller's clock.
func New(q *gen.Queries, merchant uuid.UUID, now func() time.Time) *Book {
	if now == nil {
		now = time.Now
	}
	clock := func() time.Time { return now().UTC().Truncate(time.Microsecond) }
	return &Book{q: q, merchant: merchant, now: clock}
}

// DrawLiveAt makes Spend draw the lots that had not lapsed by t in place of
// now: a running charge's posting through the instant after t. nil restores
// now.
func (b *Book) DrawLiveAt(t *time.Time) { b.liveAt = t }

// Transaction is one movement to post.
type Transaction struct {
	Customer uuid.UUID
	Currency string
	Type     Type
	// Lot is the lot it moves: required on lot movements, nil on owed ones.
	Lot *uuid.UUID
	// Amount moves the balance and the lot; Owed what the customer owes.
	Amount, Owed      int64
	Invoice, Payment  *uuid.UUID
	Coord             Coord
	Invoker, Resource *string
	// PeriodStartsAt is when the charges an owed accrual bills began.
	PeriodStartsAt *time.Time
	// At dates it; zero is the book's clock.
	At time.Time
}

// fundingTypes re-arm a customer's balance notices: money added to its
// balance, and debt it paid.
var fundingTypes = map[Type]bool{Deposit: true, OwedPayment: true}

// LockCustomer takes the customer's spend lock (its customers row FOR NO KEY
// UPDATE): every movement of its balance serializes on it. A no-op when the
// transaction holds it.
func (b *Book) LockCustomer(ctx context.Context, customer uuid.UUID) error {
	if _, err := b.q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{ID: customer, MerchantID: b.merchant}); err != nil {
		return fmt.Errorf("balance: lock customer %s: %w", customer, err)
	}
	return nil
}

// Post is the one durable balance write. Under the customer's lock it
// inserts the transaction at its key, dated At or on the book's clock, and
// stored after the customer's every movement in the currency (its
// created_at); applied is true when this call inserted it, drawing its lot by a
// negative amount and moving the customer's balance and owed. A replay moves
// nothing and returns the transaction that landed, even if the original
// emptied the balance.
func (b *Book) Post(ctx context.Context, t Transaction) (gen.BillingBalanceTransaction, bool, error) {
	if err := t.Coord.Validate(); err != nil {
		return gen.BillingBalanceTransaction{}, false, err
	}
	if t.Owed != 0 && unit.IsUnitCode(t.Currency) {
		return gen.BillingBalanceTransaction{}, false, fmt.Errorf("%w: %s", ErrMerchantUnitOwed, t.Currency)
	}
	if err := b.LockCustomer(ctx, t.Customer); err != nil {
		return gen.BillingBalanceTransaction{}, false, err
	}
	at := b.now().UTC().Truncate(time.Microsecond)
	occurred := at
	if !t.At.IsZero() {
		occurred = t.At.UTC().Truncate(time.Microsecond)
	}
	row, err := b.q.InsertBalanceTransaction(ctx, gen.InsertBalanceTransactionParams{
		MerchantID: b.merchant, CustomerID: t.Customer, Currency: t.Currency, Type: string(t.Type), LotID: t.Lot,
		Amount: t.Amount, Owed: t.Owed, InvoiceID: t.Invoice, PaymentID: t.Payment,
		Operation: string(t.Coord.Operation), Source: t.Coord.Source, SourceID: t.Coord.SourceID, Invoker: present(t.Invoker), Resource: present(t.Resource),
		PeriodStartsAt: t.PeriodStartsAt, OccurredAt: occurred,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		existing, err := b.q.GetBalanceTransactionAtKey(ctx, gen.GetBalanceTransactionAtKeyParams{
			MerchantID: b.merchant, CustomerID: t.Customer, Currency: t.Currency, Operation: string(t.Coord.Operation),
			Source: t.Coord.Source, SourceID: t.Coord.SourceID, Type: string(t.Type), LotID: t.Lot,
		})
		if err != nil {
			return gen.BillingBalanceTransaction{}, false, fmt.Errorf("balance: %s %s conflicted but no committed movement is at its key: %w", t.Type, t.Coord, err)
		}
		return existing, false, nil
	}
	if err != nil {
		return gen.BillingBalanceTransaction{}, false, fmt.Errorf("balance: post %s %s: %w", t.Type, t.Coord, err)
	}
	if t.Amount < 0 && t.Lot != nil {
		n, err := b.q.DrawCreditLot(ctx, gen.DrawCreditLotParams{MerchantID: b.merchant, ID: *t.Lot, CustomerID: t.Customer, Units: -t.Amount, At: at})
		if err != nil {
			return gen.BillingBalanceTransaction{}, false, fmt.Errorf("balance: draw lot %s: %w", *t.Lot, err)
		}
		if n != 1 {
			return gen.BillingBalanceTransaction{}, false, fmt.Errorf("balance: lot %s is not the customer's", *t.Lot)
		}
	}
	if err := b.move(ctx, t); err != nil {
		return gen.BillingBalanceTransaction{}, false, fmt.Errorf("balance: move %s's balance: %w", t.Customer, err)
	}
	if err := db.RecordBalanceChange(ctx, b.q, db.BalanceChange{
		MerchantID: b.merchant, CustomerID: t.Customer, Currency: t.Currency,
		Funded: fundingTypes[t.Type], Expired: t.Type == Expire,
	}); err != nil {
		return gen.BillingBalanceTransaction{}, false, err
	}
	return row, true, nil
}

// move applies a posted movement to the customer's money account, opening
// its balance at the first movement in the currency.
func (b *Book) move(ctx context.Context, t Transaction) error {
	n, err := b.q.MoveBalance(ctx, gen.MoveBalanceParams{MerchantID: b.merchant, CustomerID: t.Customer, Currency: t.Currency, Amount: t.Amount, Owed: t.Owed})
	if err != nil || n == 1 {
		return err
	}
	return b.q.AddBalance(ctx, gen.AddBalanceParams{MerchantID: b.merchant, CustomerID: t.Customer, Currency: t.Currency, Amount: t.Amount, Owed: t.Owed})
}

// present is s, or nil when it names nothing: absent text is NULL.
func present(s *string) *string {
	if s == nil || *s == "" {
		return nil
	}
	return s
}

// CustomerCurrency names one customer's balance in a currency.
type CustomerCurrency struct {
	Customer uuid.UUID
	Currency string
}

// Ensure opens a customer's balance in a currency (zero) if it has none: the
// anchor of its usage periods. The customer's row must exist.
func (b *Book) Ensure(ctx context.Context, customer uuid.UUID, currency string) error {
	return b.EnsureMany(ctx, []CustomerCurrency{{customer, currency}})
}

// EnsureMany is Ensure for many balances in one statement, in (customer,
// currency) order.
func (b *Book) EnsureMany(ctx context.Context, balances []CustomerCurrency) error {
	if len(balances) == 0 {
		return nil
	}
	sorted := slices.Clone(balances)
	slices.SortFunc(sorted, func(a, c CustomerCurrency) int {
		if x := strings.Compare(string(a.Customer[:]), string(c.Customer[:])); x != 0 {
			return x
		}
		return strings.Compare(a.Currency, c.Currency)
	})
	sorted = slices.Compact(sorted)
	p := gen.InsertOpenBalancesParams{MerchantID: b.merchant}
	for _, a := range sorted {
		p.CustomerIds, p.Currencies = append(p.CustomerIds, a.Customer), append(p.Currencies, a.Currency)
	}
	// The insert waits out another transaction opening the same account, so
	// the update, in a later snapshot, sees every account the insert met.
	if err := b.q.InsertOpenBalances(ctx, p); err != nil {
		return fmt.Errorf("balance: open balances: %w", err)
	}
	if err := b.q.OpenBalances(ctx, gen.OpenBalancesParams(p)); err != nil {
		return fmt.Errorf("balance: open balances: %w", err)
	}
	return nil
}

// Get reads a customer's money account in a currency; found is false when
// its balance never opened, a clean zero.
func (b *Book) Get(ctx context.Context, customer uuid.UUID, currency string) (row gen.BillingMoneyAccount, found bool, err error) {
	row, err = b.q.GetMoneyAccount(ctx, gen.GetMoneyAccountParams{MerchantID: b.merchant, CustomerID: customer, Currency: currency})
	if errors.Is(err, pgx.ErrNoRows) {
		return gen.BillingMoneyAccount{}, false, nil
	}
	if err != nil {
		return gen.BillingMoneyAccount{}, false, fmt.Errorf("balance: read %s's balance: %w", customer, err)
	}
	return row, row.BalanceOpenedAt != nil, nil
}

// Owed is what the customer owes in arrears in a currency, positive, read in
// one row: the only exposure source (usage invoices lag it and only mirror
// its accruals).
func (b *Book) Owed(ctx context.Context, customer uuid.UUID, currency string) (int64, error) {
	row, _, err := b.Get(ctx, customer, currency)
	return max(row.Owed, 0), err
}

// owedMove posts a movement of what the customer owes, refusing a
// merchant's unit.
func (b *Book) owedMove(ctx context.Context, t Transaction) (gen.BillingBalanceTransaction, bool, error) {
	if unit.IsUnitCode(t.Currency) {
		return gen.BillingBalanceTransaction{}, false, fmt.Errorf("%w: %s", ErrMerchantUnitOwed, t.Currency)
	}
	return b.Post(ctx, t)
}

// ReopenedLine is the usage invoice line of owed a chargeback reopened.
const ReopenedLine = "chargeback"

// Billed is what a usage invoice bills an owed accrual as.
type Billed struct {
	// Line is the invoice line that bills it; empty bills it as its source.
	Line string
	// StartsAt is when its charges began; zero is when it occurred.
	StartsAt time.Time
	// At dates it; zero is the book's clock.
	At time.Time
}

// Accrue owes postpaid usage (owed_accrual), leaving the balance untouched,
// billed as billed says; applied is false when the key replayed.
func (b *Book) Accrue(ctx context.Context, customer uuid.UUID, currency string, amount int64, coord Coord, billed Billed) (gen.BillingBalanceTransaction, bool, error) {
	t := Transaction{Customer: customer, Currency: currency, Type: OwedAccrual, Owed: amount, Coord: coord, At: billed.At}
	if billed.Line != "" {
		t.Resource = &billed.Line
	}
	if !billed.StartsAt.IsZero() {
		starts := billed.StartsAt.UTC().Truncate(time.Microsecond)
		t.PeriodStartsAt = &starts
	}
	return b.owedMove(ctx, t)
}

// TakeBack reduces owed by usage a period gave back beyond its price, when
// no lot takes it (owed_accrual, negative).
func (b *Book) TakeBack(ctx context.Context, customer uuid.UUID, currency string, amount int64, coord Coord) (gen.BillingBalanceTransaction, error) {
	tx, _, err := b.owedMove(ctx, Transaction{Customer: customer, Currency: currency, Type: OwedAccrual, Owed: -amount, Coord: coord})
	return tx, err
}

// Pay settles owed by a rail charge or a remittance (owed_payment), naming
// the payment that paid it.
func (b *Book) Pay(ctx context.Context, customer uuid.UUID, currency string, amount int64, coord Coord, invoice, payment *uuid.UUID) (gen.BillingBalanceTransaction, error) {
	tx, _, err := b.owedMove(ctx, Transaction{Customer: customer, Currency: currency, Type: OwedPayment, Owed: -amount, Coord: coord, Invoice: invoice, Payment: payment})
	return tx, err
}

// WriteOff cancels owed without money moving (owed_writeoff): a voided
// usage invoice.
func (b *Book) WriteOff(ctx context.Context, customer uuid.UUID, currency string, amount int64, coord Coord, invoice *uuid.UUID) (gen.BillingBalanceTransaction, error) {
	tx, _, err := b.owedMove(ctx, Transaction{Customer: customer, Currency: currency, Type: OwedWriteoff, Owed: -amount, Coord: coord, Invoice: invoice})
	return tx, err
}

// Reopen owes again what a charged-back usage invoice payment paid
// (owed_reopened), billed on its own line.
func (b *Book) Reopen(ctx context.Context, customer uuid.UUID, currency string, amount int64, coord Coord, invoice *uuid.UUID) (gen.BillingBalanceTransaction, error) {
	line := ReopenedLine
	tx, _, err := b.owedMove(ctx, Transaction{Customer: customer, Currency: currency, Type: OwedReopened, Owed: amount, Coord: coord, Invoice: invoice, Resource: &line})
	return tx, err
}

// Repay pays owed from a lot (owed_repayment): the balance and owed fall
// together.
func (b *Book) Repay(ctx context.Context, customer uuid.UUID, currency string, amount int64, coord Coord, lot uuid.UUID, invoice *uuid.UUID) (gen.BillingBalanceTransaction, error) {
	tx, _, err := b.Post(ctx, Transaction{Customer: customer, Currency: currency, Type: OwedRepayment, Lot: &lot, Amount: -amount, Owed: -amount, Coord: coord, Invoice: invoice})
	return tx, err
}
