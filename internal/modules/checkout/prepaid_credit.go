package checkout

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// availableFiatCredit returns how much same-currency fiat credit the customer
// can currently spend. Short-circuits before reading unposted usage or gate
// holds when the customer holds no positive balance in the currency. When no
// usage ledger is bound (isolated tests without usage billing), a customer
// with no usage_postings row can spend row.Balance - row.Overdraft; any
// customer with usage postings still fails closed via ledger.Available.
func availableFiatCredit(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID, currency string, now time.Time) (int64, error) {
	if customerID == uuid.Nil || invoices.InMerchantUnit(currency) || moneyutil.RequireFiatCurrency(currency) != nil {
		return 0, nil
	}
	row, found, err := ledger.NewBook(q, merchantID, func() time.Time { return now }).Get(ctx, customerID, currency)
	if err != nil || !found || row.Balance <= 0 {
		return 0, err
	}
	grants, err := q.ListSpendableWalletGrants(ctx, gen.ListSpendableWalletGrantsParams{
		MerchantID: merchantID,
		CustomerID: customerID,
		Currency:   currency,
		AsOf:       now.UTC(),
	})
	if err != nil {
		return 0, err
	}
	var eligible int64
	for _, g := range grants {
		if g.FundingSource == string(ledger.Recurring) || g.Source == "allowance" {
			continue
		}
		eligible += g.Available
	}
	if eligible <= 0 {
		return 0, nil
	}
	var avail int64
	if db.UsageLedgerOf(q) != nil {
		avail, err = ledger.Available(ctx, q, merchantID, customerID, currency, now)
	} else if _, uerr := q.GetUsagePosting(ctx, gen.GetUsagePostingParams{
		MerchantID: merchantID,
		CustomerID: customerID,
		Currency:   currency,
	}); uerr != nil {
		if errors.Is(uerr, pgx.ErrNoRows) {
			avail = max(row.Balance-row.Overdraft, 0)
		} else {
			return 0, uerr
		}
	} else {
		avail, err = ledger.Available(ctx, q, merchantID, customerID, currency, now)
	}
	if err != nil {
		return 0, err
	}
	return min(eligible, max(avail, 0)), nil
}

// previewFiatCredit returns how much of total a customer's same-currency fiat
// prepaid credit balance can offset at now. Strictly currency-firewalled: a
// currency only ever draws grants denominated in that exact fiat currency,
// never another currency and never a merchant unit.
func previewFiatCredit(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID, currency string, total int64, now time.Time) (int64, error) {
	if customerID == uuid.Nil || total <= 0 || invoices.InMerchantUnit(currency) || moneyutil.RequireFiatCurrency(currency) != nil {
		return 0, nil
	}
	available, err := availableFiatCredit(ctx, q, merchantID, customerID, currency, now)
	if err != nil {
		return 0, err
	}
	if available <= 0 {
		return 0, nil
	}
	return min(available, total), nil
}

// customerHasFiatCreditBalance reports whether the customer currently has a
// positive fiat credit balance in the exact currency (fast read used to decide
// whether to acquire LockCustomerForSpend before freezing a checkout).
func customerHasFiatCreditBalance(ctx context.Context, d *db.DB, customerID uuid.UUID, currency string, clock clockwork.Clock) (bool, error) {
	if customerID == uuid.Nil || invoices.InMerchantUnit(currency) || moneyutil.RequireFiatCurrency(currency) != nil {
		return false, nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return false, err
	}
	row, found, err := ledger.NewBook(d.Gen(ctx), mid.UUID(), clock.Now).Get(ctx, customerID, currency)
	if err != nil {
		return false, err
	}
	return found && row.Balance > 0, nil
}

func checkoutCreditLimit(total int64, lines []gen.BillingCheckoutSessionLine) int64 {
	if slices.ContainsFunc(lines, func(line gen.BillingCheckoutSessionLine) bool { return len(line.CreditGrant) > 0 }) {
		return 0
	}
	return total
}

// upgradeCreditDraw is where an upgrade paid partly by card draws credit.
func upgradeCreditDraw(key string) ledger.Draw {
	return ledger.Draw{Coord: ledger.Coord{Operation: ledger.OpInvoice, Source: "upgrade_credit", SourceID: "upgrade:" + key}}
}

// drawFiatCredit atomically draws up to need from the customer's same-currency
// fiat prepaid credit balance under the caller's LockCustomerForSpend tx.
// Returns the amount actually drawn in this call (0 on replay or when no
// spendable balance is available).
func drawFiatCredit(ctx context.Context, d *db.DB, clock clockwork.Clock, customerID uuid.UUID, currency string, need int64, resource string, coord ledger.Coord, into *ledger.SpendLine) (int64, error) {
	if customerID == uuid.Nil || need <= 0 || invoices.InMerchantUnit(currency) || moneyutil.RequireFiatCurrency(currency) != nil {
		return 0, nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return 0, err
	}
	q := d.Gen(ctx)
	book := ledger.NewBook(q, mid.UUID(), clock.Now)
	book.ExcludeRecurring()
	now := clock.Now().UTC()
	live, err := settleBeforeFiatDraw(ctx, book, customerID, currency, now)
	if err != nil || !live {
		return 0, err
	}
	available, err := availableFiatCredit(ctx, q, mid.UUID(), customerID, currency, now)
	if err != nil {
		return 0, err
	}
	apply := min(available, need)
	if apply <= 0 {
		return 0, nil
	}
	applied, err := book.SpendInto(ctx, customerID, currency, apply, "openrails", resource, coord, into)
	if err != nil {
		return 0, err
	}
	if !applied {
		return 0, nil
	}
	return apply, nil
}

// settleBeforeFiatDraw makes a payment quote and its debit use the same wallet facts.
func settleBeforeFiatDraw(ctx context.Context, book *ledger.Book, customer uuid.UUID, currency string, now time.Time) (bool, error) {
	row, found, err := book.Get(ctx, customer, currency)
	if err != nil || !found || row.Balance <= 0 {
		return false, err
	}
	if err := book.IssueCredit(ctx, customer, currency, false); err != nil {
		return false, err
	}
	if _, err := book.SettleRunningCharges(ctx, customer, currency, now); err != nil {
		return false, err
	}
	_, err = book.ExpireLapsed(ctx, customer, currency)
	return err == nil, err
}

// restoreFiatCredit idempotently returns amount from the end of the fiat
// credit still held from draw, lapsing with the grants it came from.
// key has the form "<prefix>:<uuid>" so the grant key can name its origin.
func restoreFiatCredit(ctx context.Context, d *db.DB, clock clockwork.Clock, customerID uuid.UUID, currency string, draw ledger.Draw, held, amount int64, source, key string, invoiceID *uuid.UUID) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	return restoreFiatCreditQ(ctx, d.Gen(ctx), mid.UUID(), clock, customerID, currency, draw, held, amount, source, key, invoiceID)
}

func restoreFiatCreditQ(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, clock clockwork.Clock, customerID uuid.UUID, currency string, draw ledger.Draw, held, amount int64, source, key string, invoiceID *uuid.UUID) error {
	if customerID == uuid.Nil || amount <= 0 || invoices.InMerchantUnit(currency) || moneyutil.RequireFiatCurrency(currency) != nil {
		return nil
	}
	book := ledger.NewBook(q, merchantID, clock.Now)
	if err := book.GiveBackDrawn(ctx, customerID, currency, draw, held, amount, ledger.Coord{
		Operation: ledger.OpCreditRelease,
		Source:    source,
		SourceID:  key,
	}, invoiceID); err != nil {
		return fmt.Errorf("restore fiat credit (%s): %w", key, err)
	}
	return nil
}

// freezeCheckoutCredit draws the live amount under the same locks as payment
// admission. A changed amount rolls the entire admission back.
func freezeCheckoutCredit(ctx context.Context, d *db.DB, row gen.BillingCheckoutSession, lines []gen.BillingCheckoutSessionLine, draw ledger.Draw, now time.Time) error {
	if err := releaseCheckoutCredit(ctx, d.Gen(ctx), row, uuid.Nil, now); err != nil {
		return err
	}
	limit := checkoutCreditLimit(models.DerefInt64(row.Total), lines)
	drawn, err := drawFiatCredit(ctx, d, clockwork.NewFakeClockAt(now), sessionCustomerUUID(row), models.DerefStr(row.Currency), limit, "checkout", draw.Coord, nil)
	if err == nil && drawn != row.CreditedAmount {
		return invoices.ErrTotalChanged
	}
	return err
}

func releaseCheckoutCredit(ctx context.Context, q *gen.Queries, row gen.BillingCheckoutSession, attempt uuid.UUID, now time.Time) error {
	return ledger.NewBook(q, row.MerchantID, func() time.Time { return now }).ReturnCheckoutCredit(ctx, row, attempt)
}
