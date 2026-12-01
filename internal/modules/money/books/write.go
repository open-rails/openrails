package books

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/findings"
)

var (
	// ErrInsufficientFunds is a units-book transfer that would take its
	// debit account below its sign rule: the units book refuses it.
	ErrInsufficientFunds = errors.New("ledger: transfer breaches the debit account's sign constraint")
	// ErrCreditConstraint is a units-book transfer that would take its
	// credit account above its sign rule.
	ErrCreditConstraint = errors.New("ledger: transfer breaches the credit account's sign constraint")
)

// SignBreachFindingType is a general-ledger account across its sign rule.
const SignBreachFindingType = "books.sign_breach"

// Write appends one transfer of either book once at its coordinate: the one
// insert every posting funnels through. It locks the accounts that keep
// counters (every units-book account, a customer's general-ledger account)
// in id order and never a merchant-wide general-ledger account, refuses a
// units-book sign breach before it writes, and with a new row moves those
// accounts' counters and its lot's, and queues the rollups for commit. A
// general-ledger breach is recorded (SignBreachFindingType), never refused.
// applied is false when the coordinate already holds a transfer: nothing
// moved, and the caller reads that row. Write runs in the caller's
// transaction, or one of its own when there is none.
func Write(ctx context.Context, q *gen.Queries, p gen.InsertLedgerTransferParams) (tr gen.BillingLedgerTransfer, applied bool, err error) {
	err = db.Atomic(ctx, q, func(q *gen.Queries) error {
		tr, applied, err = write(ctx, q, p)
		return err
	})
	return tr, applied, err
}

func write(ctx context.Context, q *gen.Queries, p gen.InsertLedgerTransferParams) (tr gen.BillingLedgerTransfer, applied bool, err error) {
	rows, err := q.LockLedgerTransferAccounts(ctx, gen.LockLedgerTransferAccountsParams{MerchantID: p.MerchantID, DebitAccountID: p.DebitAccountID, CreditAccountID: p.CreditAccountID})
	if err != nil {
		return tr, false, fmt.Errorf("books: lock the transfer's accounts: %w", err)
	}
	var debit, credit *gen.LockLedgerTransferAccountsRow
	for i := range rows {
		switch rows[i].ID {
		case p.DebitAccountID:
			debit = &rows[i]
		case p.CreditAccountID:
			credit = &rows[i]
		}
	}
	if debit == nil || credit == nil {
		return tr, false, fmt.Errorf("books: the transfer's debit or credit account does not exist")
	}
	var breaches []gen.LockLedgerTransferAccountsRow
	if keepsCounters(*debit) && debit.DebitsMustNotExceedCredits && debit.CreditsPosted-debit.DebitsPosted-p.Amount < 0 {
		if debit.Book == string(Units) {
			return refuse(ctx, q, p, fmt.Errorf("%w: balance %d, amount %d", ErrInsufficientFunds, debit.CreditsPosted-debit.DebitsPosted, p.Amount))
		}
		b := *debit
		b.DebitsPosted += p.Amount
		breaches = append(breaches, b)
	}
	if keepsCounters(*credit) && credit.CreditsMustNotExceedDebits && credit.DebitsPosted-credit.CreditsPosted-p.Amount < 0 {
		if credit.Book == string(Units) {
			return refuse(ctx, q, p, fmt.Errorf("%w: account %s", ErrCreditConstraint, credit.ID))
		}
		b := *credit
		b.CreditsPosted += p.Amount
		breaches = append(breaches, b)
	}
	tr, err = q.InsertLedgerTransfer(ctx, p)
	if errors.Is(err, pgx.ErrNoRows) {
		return gen.BillingLedgerTransfer{}, false, nil
	}
	if err != nil {
		return tr, false, err
	}
	if keepsCounters(*debit) || keepsCounters(*credit) {
		if err := q.AddLedgerAccountCounters(ctx, gen.AddLedgerAccountCountersParams{MerchantID: tr.MerchantID, DebitAccountID: tr.DebitAccountID, CreditAccountID: tr.CreditAccountID, Amount: tr.Amount}); err != nil {
			return tr, false, fmt.Errorf("books: move the accounts' counters: %w", err)
		}
	}
	if tr.CreditGrantID != nil {
		lot := gen.AddCreditLotUnitsParams{MerchantID: tr.MerchantID, CreditGrantID: *tr.CreditGrantID, DebitAccountID: tr.DebitAccountID, CreditAccountID: tr.CreditAccountID, Amount: tr.Amount}
		if tr.Book == string(Units) {
			err = q.AddCreditLotUnits(ctx, lot)
		} else if debit.AccountType == string(DeferredRevenueCredit) || credit.AccountType == string(DeferredRevenueCredit) {
			err = q.AddCreditLotDeferred(ctx, gen.AddCreditLotDeferredParams(lot))
		}
		if err != nil {
			return tr, false, fmt.Errorf("books: move lot %s's counters: %w", *tr.CreditGrantID, err)
		}
	}
	for _, b := range breaches {
		if err := raiseSignBreach(ctx, q, b.MerchantID, b.AccountType, b.Currency, b.CustomerID, b.CreditsPosted, b.DebitsPosted); err != nil {
			return tr, false, err
		}
	}
	if err := queueRollups(ctx, q, tr, *debit, *credit); err != nil {
		return tr, false, err
	}
	return tr, true, nil
}

// keepsCounters reports an account whose balance is its own counters: a
// merchant-wide general-ledger account's is its type total.
func keepsCounters(a gen.LockLedgerTransferAccountsRow) bool {
	return a.Book == string(Units) || a.CustomerID != nil
}

// refuse is a units-book breach, unless the coordinate already posted: a
// replay never rechecks.
func refuse(ctx context.Context, q *gen.Queries, p gen.InsertLedgerTransferParams, breach error) (gen.BillingLedgerTransfer, bool, error) {
	_, err := q.GetLedgerTransferAtCoordinate(ctx, gen.GetLedgerTransferAtCoordinateParams{
		MerchantID: p.MerchantID, Book: p.Book, CustomerID: p.CustomerID, Currency: p.Currency, TransferType: p.TransferType,
		Operation: p.Operation, Source: p.Source, SourceID: p.SourceID, CreditGrantID: p.CreditGrantID, InvoiceLineID: p.InvoiceLineID,
	})
	switch {
	case err == nil:
		return gen.BillingLedgerTransfer{}, false, nil
	case errors.Is(err, pgx.ErrNoRows):
		return gen.BillingLedgerTransfer{}, false, breach
	default:
		return gen.BillingLedgerTransfer{}, false, fmt.Errorf("books: resolve transfer at %s/%s/%s: %w", p.Operation, p.Source, p.SourceID, err)
	}
}

// raiseSignBreach records a general-ledger account across its sign rule:
// one finding per account type and currency, each customer's account a
// record of it.
func raiseSignBreach(ctx context.Context, q *gen.Queries, merchant uuid.UUID, accountType, currency string, customer *uuid.UUID, credits, debits int64) error {
	cause := accountType + "/" + currency
	subject := cause
	evidence := map[string]any{"account_type": accountType, "currency": currency,
		"credits_posted": strconv.FormatInt(credits, 10), "debits_posted": strconv.FormatInt(debits, 10)}
	if customer != nil {
		subject, evidence["customer_id"] = "customer:"+customer.String(), customer.String()
	}
	raw, err := json.Marshal(evidence)
	if err != nil {
		return err
	}
	action := "The general ledger's " + accountType + " in " + currency + " crossed its sign rule. Find the posting that drew it (a reversal of money received before the books, or a writer bound by a balance it cannot read) and correct it."
	if _, err := findings.Raise(ctx, q, findings.Observation{
		MerchantID: merchant, FindingType: SignBreachFindingType, CauseKey: cause, SubjectKey: subject,
		Status: findings.StatusRequiresReview, RecommendedAction: &action, Evidence: raw,
	}); err != nil {
		return fmt.Errorf("books: raise %s: %w", SignBreachFindingType, err)
	}
	return nil
}

// queueRollups counts a new transfer's legs in its transaction's rollups,
// written at commit; in a transaction OpenRails does not commit, at once.
func queueRollups(ctx context.Context, q *gen.Queries, tr gen.BillingLedgerTransfer, debit, credit gen.LockLedgerTransferAccountsRow) error {
	if r, ok := db.CommitWork(q, db.StageLedger, newRollups); ok {
		r.add(tr, debit, credit)
		return nil
	}
	r := newRollups()
	r.add(tr, debit, credit)
	return r.settle(ctx, q)
}
