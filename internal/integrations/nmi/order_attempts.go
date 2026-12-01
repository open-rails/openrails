package nmi

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// OrderAttempts describes the visible transactions for one accepted attempt.
// Any approved or unresolved transaction under the shared obligation order
// prevents another submission. Renewal declines bind the exact attempt, not
// timestamps which can overlap when a customer retries immediately.
type OrderAttempts struct {
	Transactions int
	// Declined is set when the attempt's only transaction is one refused sale
	// with a definite response code.
	Declined             bool
	DeclineCode          int
	DeclineTransactionID string
	// DeclineCardBrand and DeclineCardLast4 are the declined card as the
	// report shows it.
	DeclineCardBrand, DeclineCardLast4 string
	// DeclineIssuer is the issuer's raw answer, the card's BIN and the
	// gateway's response text.
	DeclineIssuer decline.Evidence
	// DeclineAt is when NMI declined the sale.
	DeclineAt time.Time
}

// at is the transaction's first action time; a transaction without one is
// unreadable.
func (t QueryTransaction) at() (time.Time, error) {
	var first time.Time
	for _, action := range t.Actions {
		ts, ok := action.At()
		if !ok {
			return time.Time{}, fmt.Errorf("transaction %s has an unreadable date", t.TransactionID)
		}
		if first.IsZero() || ts.Before(first) {
			first = ts
		}
	}
	if first.IsZero() {
		return time.Time{}, fmt.Errorf("transaction %s has no dated action", t.TransactionID)
	}
	return first, nil
}

// approvedSale is the amount of the transaction's approved sale, or 0.
func (t QueryTransaction) approvedSale() int64 {
	for _, action := range t.Actions {
		if action.Is("sale") && action.Succeeded() {
			if cents, err := moneyutil.DecimalToRailMinor(t.Currency, action.Amount); err == nil && cents > 0 {
				return int64(cents)
			}
			return -1
		}
	}
	return 0
}

func (c *NMIClient) scoped() *NMIClient {
	if c.accountSecurityKey == "" {
		return c
	}
	scoped := *c
	scoped.SecurityKey = c.accountSecurityKey
	return &scoped
}

// ReadOrderAttempts reads every transaction under an order owned by one
// operation. An error is inconclusive; an empty observed result is never proof
// that a previously submitted request did not execute.
func (c *NMIClient) ReadOrderAttempts(ctx context.Context, orderReference string) (OrderAttempts, error) {
	return c.readOrderAttempts(ctx, orderReference, nil)
}

// ReadRecurringOrderAttempts binds a declined sale to the exact transmitted
// attempt and financial terms. Its order remains shared by the whole period.
func (c *NMIClient) ReadRecurringOrderAttempts(ctx context.Context, accepted SaleParams) (OrderAttempts, error) {
	if accepted.OrderDescription == "" || accepted.CustomerVaultID == "" || accepted.BillingID == "" || accepted.Amount <= 0 || accepted.Currency == "" {
		return OrderAttempts{}, errors.New("recurring attempt requires exact description, instrument, amount and currency")
	}
	return c.readOrderAttempts(ctx, accepted.OrderID, &accepted)
}

// ReadCustodianOrderAttempts is ReadRecurringOrderAttempts for a card a
// custodian proxies to NMI: its sale names no NMI vault.
func (c *NMIClient) ReadCustodianOrderAttempts(ctx context.Context, accepted SaleParams) (OrderAttempts, error) {
	if accepted.OrderDescription == "" || accepted.CustomerVaultID != "" || accepted.BillingID != "" || accepted.Amount <= 0 || accepted.Currency == "" {
		return OrderAttempts{}, errors.New("custodian attempt requires exact description, amount and currency and no vault")
	}
	return c.readOrderAttempts(ctx, accepted.OrderID, &accepted)
}

func (c *NMIClient) readOrderAttempts(ctx context.Context, orderReference string, accepted *SaleParams) (OrderAttempts, error) {
	c = c.scoped()
	if strings.TrimSpace(orderReference) == "" {
		return OrderAttempts{}, errors.New("order reference is required")
	}
	report, err := c.TransactionReport(ctx, QueryFilter{OrderID: orderReference})
	if err != nil {
		return OrderAttempts{}, err
	}
	var mine []QueryTransaction
	for _, txn := range report.Transactions {
		if txn.OrderID != orderReference {
			return OrderAttempts{}, receiptMismatch("order search returned another order's transaction")
		}
		// A duplicate refusal was rejected unprocessed; any charge it
		// duplicated is its own transaction.
		if len(txn.Actions) == 1 {
			action := txn.Actions[0]
			code, err := strconv.Atoi(strings.TrimSpace(action.ResponseCode))
			if err == nil && action.Is("sale") && strings.TrimSpace(action.Success) == "0" && duplicateRefusal(code, action.ResponseText) {
				continue
			}
		}
		if accepted != nil && txn.OrderDescription != accepted.OrderDescription {
			// Other attempts' conclusive refusals did not move money. Anything
			// else under this period's order still owns a possible charge, even
			// when its attempt marker differs from the local operation.
			if _, _, closed := txn.definitiveSaleDecline(); closed {
				continue
			}
		}
		mine = append(mine, txn)
	}
	out := OrderAttempts{Transactions: len(mine)}
	if len(mine) != 1 {
		return out, nil
	}
	txn := mine[0]
	action, code, declined := txn.definitiveSaleDecline()
	if !declined {
		return out, nil
	}
	if accepted != nil {
		if txn.CustomerVaultID != accepted.CustomerVaultID || !strings.EqualFold(txn.Currency, accepted.Currency) {
			return OrderAttempts{}, receiptMismatch("decline does not match accepted instrument and currency")
		}
		amount, err := moneyutil.DecimalToRailMinor(txn.Currency, action.Amount)
		if err != nil || amount != accepted.Amount {
			return OrderAttempts{}, receiptMismatch("decline does not match accepted amount")
		}
		if accepted.CustomerVaultID != "" {
			if _, err := c.ReadSingleCardVaultBilling(ctx, accepted.CustomerVaultID, accepted.BillingID); err != nil {
				return OrderAttempts{}, err
			}
		}
	}
	out.Declined, out.DeclineCode, out.DeclineTransactionID = true, code, strings.TrimSpace(txn.TransactionID)
	if at, ok := action.At(); ok {
		out.DeclineAt = at.UTC()
	}
	card := txn.Evidence(action)
	out.DeclineCardBrand, out.DeclineCardLast4 = card.CardBrand, card.CardLast4
	out.DeclineIssuer = decline.Evidence{Text: card.Text, IssuerCode: card.IssuerCode, IssuerText: card.IssuerText, CardBIN: card.CardBIN}
	return out, nil
}

func (t QueryTransaction) definitiveSaleDecline() (QueryAction, int, bool) {
	if strings.TrimSpace(t.TransactionID) == "" || len(t.Actions) != 1 || !t.Actions[0].Is("sale") {
		return QueryAction{}, 0, false
	}
	action := t.Actions[0]
	code, declined := action.DefinitiveDecline(t.Condition)
	return action, code, declined
}

// VaultTransaction is one transaction on a customer vault, of any order and
// outcome.
type VaultTransaction struct {
	TransactionID string
	OrderID       string
	At            time.Time
	// ApprovedMinor is the approved sale's amount; 0 when the transaction is
	// not an approved sale.
	ApprovedMinor int64
}

const (
	vaultPageSize = 100
	vaultMaxPages = 20
)

// ReadVaultTransactions reads every transaction on the vault since since,
// paging through the Query API. A transaction naming no vault is kept: the
// read is evidence of absence only when nothing at all is returned.
func (c *NMIClient) ReadVaultTransactions(ctx context.Context, vaultID string, since time.Time) ([]VaultTransaction, error) {
	c = c.scoped()
	vaultID = strings.TrimSpace(vaultID)
	if vaultID == "" || since.IsZero() {
		return nil, errors.New("vault and start time are required")
	}
	var out []VaultTransaction
	since = since.Truncate(time.Second) // NMI dates whole seconds
	for page := 0; page < vaultMaxPages; page++ {
		report, err := c.TransactionReport(ctx, QueryFilter{CustomerVaultID: vaultID, StartDate: since.UTC().Format(QueryTimeFormat), ResultLimit: vaultPageSize, PageNumber: page})
		if err != nil {
			return nil, err
		}
		for _, txn := range report.Transactions {
			if v := strings.TrimSpace(txn.CustomerVaultID); v != "" && v != vaultID {
				continue
			}
			at, err := txn.at()
			if err != nil {
				return nil, err
			}
			if at.Before(since) {
				continue
			}
			amount := txn.approvedSale()
			if amount < 0 {
				return nil, fmt.Errorf("transaction %s has an unreadable approved amount", txn.TransactionID)
			}
			out = append(out, VaultTransaction{TransactionID: strings.TrimSpace(txn.TransactionID), OrderID: strings.TrimSpace(txn.OrderID), At: at, ApprovedMinor: amount})
		}
		if len(report.Transactions) < vaultPageSize {
			return out, nil
		}
	}
	return nil, fmt.Errorf("vault %s has more than %d transactions since %s", vaultID, vaultPageSize*vaultMaxPages, since.UTC().Format(time.RFC3339))
}
