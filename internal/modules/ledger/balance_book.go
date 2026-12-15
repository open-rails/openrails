// Package ledger keeps customers' wallets and what they owe, usage rating
// and revenue recognition. Post is the one wallet writer: in the caller's
// transaction it takes the customer's lock, inserts the transaction once at
// its key with the wallet's balance after it, and, only when it inserted,
// draws the grant it names and moves the customer's wallet. The CHECKs on the
// grant (never below zero) and the wallet (never negative) are the backstop
// of every spend. What a customer owes moves only with its usage invoices
// (receivables).
package ledger

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
)

// Type is wallet_transactions.type, the public WalletTransactionType.
type Type string

const (
	// Deposit adds a grant's amount.
	Deposit Type = "deposit"
	// Spend draws a grant (negative); positive, it is usage given back as a
	// new grant.
	Spend Type = "spend"
	// Expire lapses a grant's rest.
	Expire Type = "expire"
	// Refund withdraws from a grant when a refund or chargeback of the
	// purchase that bought it settles.
	Refund Type = "refund"
	// Rollover moves unused prepaid commit balance into a successor rollover
	// grant at tranche expiry without recognizing breakage revenue.
	Rollover Type = "rollover"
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
	OpCreditRollover   Operation = "credit_rollover"
	OpCreditAdjustment Operation = "credit_adjustment"
	OpCreditRelease    Operation = "credit_release"
	// OpUsagePosting is one posting of a customer's usage in a period.
	OpUsagePosting Operation = "usage_posting"
	// OpOverdraftSettle is a new grant in a unit paying the wallet's
	// overdraft.
	OpOverdraftSettle Operation = "overdraft_settle"
)

// Coord is the key a money write posts at, within (merchant, customer,
// currency). All three parts are required.
type Coord struct {
	Operation Operation
	Source    string
	SourceID  string
}

// MaxCoordBytes bounds each part of a key; wallet_transactions checks it.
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
	// ErrInsufficientCredits is a spend the customer's live grants cannot cover.
	ErrInsufficientCredits = billing.ErrInsufficientCredits
	// ErrUndeclaredUnit refuses a grant in a unit the merchant does not
	// declare.
	ErrUndeclaredUnit = errors.New("balance: the merchant does not declare the unit")
)

// UnitsLock is the transaction lock key a unit's first grant takes, and a
// catalog write or settings change that could remove or rescale a unit
// takes, so neither sees the other half done.
func UnitsLock(merchant uuid.UUID) string { return "merchant-units:" + merchant.String() }

// MaxScopeItems bounds the number of products or meters a single credit grant
// applicability scope may list.
const MaxScopeItems = 100

// DrawScope identifies the billing context of a credit drawdown so scoped
// credit grants are matched fail-closed.
type DrawScope struct {
	Origin    billing.InvoiceOrigin
	ProductID *uuid.UUID
	MeterKey  string
}

// ScopedAllocation is one line or charge amount with its applicability scope
// within a multi-line drawdown (such as a usage posting, checkout session, or
// renewal invoice).
type ScopedAllocation struct {
	Scope  DrawScope
	Amount int64
}

// GrantScope holds the optional applicability restrictions of a credit grant.
// An empty or nil slice is unrestricted on that axis.
type GrantScope struct {
	ProductIDs []uuid.UUID
	MeterKeys  []string
	Origins    []billing.InvoiceOrigin
}

// IsScoped reports whether the grant restricts at least one applicability axis.
func (g GrantScope) IsScoped() bool {
	return len(g.ProductIDs) > 0 || len(g.MeterKeys) > 0 || len(g.Origins) > 0
}

// Book is one merchant's balances over a query handle. Compose it inside the
// caller's transaction so a movement and what it moves commit together.
type Book struct {
	q        *gen.Queries
	merchant uuid.UUID
	now      func() time.Time
	// liveAt, when set, is the instant Spend's grants must not have lapsed by,
	// in place of now.
	liveAt *time.Time
	// excludeRecurring omits subscription-included recurring credit lots and
	// usage allowances when drawing prepaid invoice credit.
	excludeRecurring bool
}

// New binds a merchant's balances to a query handle and the caller's clock.
func NewBook(q *gen.Queries, merchant uuid.UUID, now func() time.Time) *Book {
	if now == nil {
		now = time.Now //openrails:clock default when no clock is supplied
	}
	clock := func() time.Time { return now().UTC().Truncate(time.Microsecond) }
	return &Book{q: q, merchant: merchant, now: clock}
}

// DrawLiveAt makes Spend draw the grants that had not lapsed by t in place of
// now: a running charge's posting through the instant after t. nil restores
// now.
func (b *Book) DrawLiveAt(t *time.Time) { b.liveAt = t }

// ExcludeRecurring restricts SpendInto to grants that are not recurring
// subscription credit lots or usage allowances.
func (b *Book) ExcludeRecurring() { b.excludeRecurring = true }

// Transaction is one movement to post.
type Transaction struct {
	Customer uuid.UUID
	Currency string
	Type     Type
	// Grant is the grant it moves.
	Grant uuid.UUID
	// Amount moves the wallet and the grant.
	Amount            int64
	Invoice, Payment  *uuid.UUID
	Coord             Coord
	Invoker, Resource *string
	// At dates it; zero is the book's clock.
	At time.Time
}

// LockCustomer takes the customer's spend lock (its customers row FOR NO KEY
// UPDATE): every movement of its balance serializes on it. A no-op when the
// transaction holds it.
func (b *Book) LockCustomer(ctx context.Context, customer uuid.UUID) error {
	if _, err := b.q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{ID: customer, MerchantID: b.merchant}); err != nil {
		return fmt.Errorf("balance: lock customer %s: %w", customer, err)
	}
	return nil
}

// Post is the one durable wallet write. Under the customer's lock it
// inserts the transaction at its key, dated At or on the book's clock, stored
// after the customer's every movement in the currency (its created_at) and
// carrying the wallet's balance after it; applied is true when this call
// inserted it, drawing its grant by a negative amount and moving the
// customer's wallet. A replay moves nothing and returns the transaction that
// landed, even if the original emptied the wallet.
func (b *Book) Post(ctx context.Context, t Transaction) (gen.BillingCreditTransaction, bool, error) {
	if err := t.Coord.Validate(); err != nil {
		return gen.BillingCreditTransaction{}, false, err
	}
	if t.Grant == uuid.Nil {
		return gen.BillingCreditTransaction{}, false, fmt.Errorf("balance: a movement names its grant")
	}
	if err := b.LockCustomer(ctx, t.Customer); err != nil {
		return gen.BillingCreditTransaction{}, false, err
	}
	// Under the lock no other movement of the customer's wallet commits
	// between this read and the move.
	held, _, err := b.Get(ctx, t.Customer, t.Currency)
	if err != nil {
		return gen.BillingCreditTransaction{}, false, err
	}
	ending := held.Balance + t.Amount
	at := b.now()
	occurred := at
	if !t.At.IsZero() {
		occurred = t.At.UTC().Truncate(time.Microsecond)
	}
	row, err := b.q.InsertWalletTransaction(ctx, gen.InsertWalletTransactionParams{
		MerchantID: b.merchant, CustomerID: t.Customer, Currency: t.Currency, Type: string(t.Type), GrantID: t.Grant,
		Amount: t.Amount, EndingBalance: ending, InvoiceID: t.Invoice, PaymentID: t.Payment,
		Operation: string(t.Coord.Operation), Source: t.Coord.Source, SourceID: t.Coord.SourceID, Invoker: present(t.Invoker), Resource: present(t.Resource),
		OccurredAt: occurred,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		existing, err := b.q.GetWalletTransactionAtKey(ctx, gen.GetWalletTransactionAtKeyParams{
			MerchantID: b.merchant, CustomerID: t.Customer, Currency: t.Currency, Operation: string(t.Coord.Operation),
			Source: t.Coord.Source, SourceID: t.Coord.SourceID, Type: string(t.Type), GrantID: t.Grant,
		})
		if err != nil {
			return gen.BillingCreditTransaction{}, false, fmt.Errorf("balance: %s %s conflicted but no committed movement is at its key: %w", t.Type, t.Coord, err)
		}
		return existing, false, nil
	}
	if err != nil {
		return gen.BillingCreditTransaction{}, false, fmt.Errorf("balance: post %s %s: %w", t.Type, t.Coord, err)
	}
	if t.Amount < 0 {
		n, err := b.q.DrawWalletGrant(ctx, gen.DrawWalletGrantParams{MerchantID: b.merchant, ID: t.Grant, CustomerID: t.Customer, Amount: -t.Amount, At: at})
		if err != nil {
			return gen.BillingCreditTransaction{}, false, fmt.Errorf("balance: draw grant %s: %w", t.Grant, err)
		}
		if n != 1 {
			return gen.BillingCreditTransaction{}, false, fmt.Errorf("balance: grant %s is not the customer's", t.Grant)
		}
	}
	moved, err := b.move(ctx, t)
	if err != nil {
		return gen.BillingCreditTransaction{}, false, fmt.Errorf("balance: move %s's wallet: %w", t.Customer, err)
	}
	if moved != ending {
		return gen.BillingCreditTransaction{}, false, fmt.Errorf("balance: %s's %s wallet moved to %d, not the %d its transaction ends at", t.Customer, t.Currency, moved, ending)
	}
	if err := db.RecordBalanceChange(ctx, b.q, db.BalanceChange{
		MerchantID: b.merchant, CustomerID: t.Customer, Currency: t.Currency, Expired: t.Type == Expire,
	}); err != nil {
		return gen.BillingCreditTransaction{}, false, err
	}
	return row, true, nil
}

// move applies a posted movement to the customer's wallet, opening it at its
// first movement in the currency, and returns its balance after.
func (b *Book) move(ctx context.Context, t Transaction) (int64, error) {
	balance, err := b.q.MoveWallet(ctx, gen.MoveWalletParams{MerchantID: b.merchant, CustomerID: t.Customer, Currency: t.Currency, Amount: t.Amount})
	if !errors.Is(err, pgx.ErrNoRows) {
		return balance, err
	}
	return b.q.AddWallet(ctx, gen.AddWalletParams{MerchantID: b.merchant, CustomerID: t.Customer, Currency: t.Currency, Amount: t.Amount})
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

// Ensure opens a customer's usage account in a currency if it has none: the
// anchor of its usage periods. The customer's row must exist.
func (b *Book) Ensure(ctx context.Context, customer uuid.UUID, currency string) error {
	return b.EnsureMany(ctx, []CustomerCurrency{{customer, currency}})
}

// EnsureMany is Ensure for many accounts in one statement, in (customer,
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
	p := gen.InsertOpenUsageAccountsParams{MerchantID: b.merchant}
	for _, a := range sorted {
		p.CustomerIds, p.Currencies = append(p.CustomerIds, a.Customer), append(p.Currencies, a.Currency)
	}
	// The insert waits out another transaction opening the same account, so
	// the update, in a later snapshot, sees every account the insert met.
	if err := b.q.InsertOpenUsageAccounts(ctx, p); err != nil {
		return fmt.Errorf("balance: open usage accounts: %w", err)
	}
	if err := b.q.OpenUsageAccounts(ctx, gen.OpenUsageAccountsParams(p)); err != nil {
		return fmt.Errorf("balance: open usage accounts: %w", err)
	}
	return nil
}

// Get reads a customer's wallet in a currency; found is false when it never
// opened, a clean zero.
func (b *Book) Get(ctx context.Context, customer uuid.UUID, currency string) (row gen.BillingCreditBalance, found bool, err error) {
	row, err = b.q.GetWallet(ctx, gen.GetWalletParams{MerchantID: b.merchant, CustomerID: customer, Currency: currency})
	if errors.Is(err, pgx.ErrNoRows) {
		return gen.BillingCreditBalance{}, false, nil
	}
	if err != nil {
		return gen.BillingCreditBalance{}, false, fmt.Errorf("balance: read %s's wallet: %w", customer, err)
	}
	return row, row.OpenedAt != nil, nil
}
