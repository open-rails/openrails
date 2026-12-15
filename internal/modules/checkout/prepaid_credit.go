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

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// availableFiatCredit returns how much same-currency fiat credit the customer
// can currently spend against allocations, respecting each grant's product,
// meter and origin applicability scopes. Short-circuits before reading
// unposted usage or gate holds when the customer holds no positive balance in
// the currency. When no usage ledger is bound (isolated tests without usage
// billing), a customer with no usage_postings row can spend
// row.Balance - row.Overdraft; any customer with usage postings still fails
// closed via ledger.Available.
func availableFiatCredit(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID, currency string, allocations []ledger.ScopedAllocation, now time.Time) (int64, error) {
	if customerID == uuid.Nil || len(allocations) == 0 || invoices.InMerchantUnit(currency) || moneyutil.RequireFiatCurrency(currency) != nil {
		return 0, nil
	}
	row, found, err := ledger.NewBook(q, merchantID, func() time.Time { return now }).Get(ctx, customerID, currency)
	if err != nil || !found || row.Balance <= 0 {
		return 0, err
	}
	grants, err := q.ListLiveWalletGrants(ctx, gen.ListLiveWalletGrantsParams{
		MerchantID: merchantID,
		CustomerID: customerID,
		Currency:   currency,
		AsOf:       now.UTC(),
	})
	if err != nil {
		return 0, err
	}
	plan := ledger.PlanScopedDraw(ledger.SpendableGrantsFromLive(grants), allocations, true)
	if plan.Total <= 0 {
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
	return min(plan.Total, max(avail, 0)), nil
}

// previewFiatCredit returns how much of allocations a customer's same-currency
// fiat prepaid credit balance can offset at now. Strictly currency-firewalled:
// a currency only ever draws grants denominated in that exact fiat currency,
// never another currency and never a merchant unit.
func previewFiatCredit(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID, currency string, allocations []ledger.ScopedAllocation, now time.Time) (int64, error) {
	return availableFiatCredit(ctx, q, merchantID, customerID, currency, allocations, now)
}

// customerHasFiatCreditBalance reports whether the customer currently has a
// positive fiat credit balance in the exact currency (fast read used to decide
// whether to acquire LockCustomerForSpend before freezing a checkout).
func customerHasFiatCreditBalance(ctx context.Context, d *db.DB, customerID uuid.UUID, currency string, now time.Time) (bool, error) {
	if customerID == uuid.Nil || invoices.InMerchantUnit(currency) || moneyutil.RequireFiatCurrency(currency) != nil {
		return false, nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return false, err
	}
	row, found, err := ledger.NewBook(d.Gen(ctx), mid.UUID(), func() time.Time { return now }).Get(ctx, customerID, currency)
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

func checkoutQuoteAllocations(quote *invoices.Quote) []ledger.ScopedAllocation {
	if quote == nil || quote.Total <= 0 || quote.BuysCredit() {
		return nil
	}
	allocs := make([]ledger.ScopedAllocation, 0, len(quote.Lines)+1)
	var sum int64
	for _, l := range quote.Lines {
		if l.Product == nil {
			continue
		}
		amt := min(max(l.Amount-l.DiscountAmount+l.TaxAmount, 0), quote.Total-sum)
		if amt <= 0 {
			continue
		}
		pid := l.Product.ID
		allocs = append(allocs, ledger.ScopedAllocation{
			Scope:  ledger.DrawScope{Origin: billing.InvoiceOriginCheckout, ProductID: &pid},
			Amount: amt,
		})
		sum += amt
	}
	if extra := quote.Total - sum; extra > 0 {
		allocs = append(allocs, ledger.ScopedAllocation{
			Scope:  ledger.DrawScope{Origin: billing.InvoiceOriginCheckout},
			Amount: extra,
		})
	}
	return allocs
}

func checkoutSessionAllocations(total int64, lines []gen.BillingCheckoutSessionLine) []ledger.ScopedAllocation {
	if checkoutCreditLimit(total, lines) <= 0 {
		return nil
	}
	allocs := make([]ledger.ScopedAllocation, 0, len(lines)+1)
	var sum int64
	for _, l := range lines {
		amt := min(max(l.Amount-l.DiscountAmount+l.TaxAmount, 0), total-sum)
		if amt <= 0 {
			continue
		}
		pid := l.ProductID
		allocs = append(allocs, ledger.ScopedAllocation{
			Scope:  ledger.DrawScope{Origin: billing.InvoiceOriginCheckout, ProductID: &pid},
			Amount: amt,
		})
		sum += amt
	}
	if extra := total - sum; extra > 0 {
		allocs = append(allocs, ledger.ScopedAllocation{
			Scope:  ledger.DrawScope{Origin: billing.InvoiceOriginCheckout},
			Amount: extra,
		})
	}
	return allocs
}

func renewalTermsAllocations(terms subscriptions.RenewalTerms, alreadyCredited int64) []ledger.ScopedAllocation {
	need := max(terms.Amount-alreadyCredited, 0)
	if need <= 0 || terms.BuysCredit() {
		return nil
	}
	var raw []ledger.ScopedAllocation
	var sum int64
	if len(terms.Items) > 0 {
		raw = make([]ledger.ScopedAllocation, 0, len(terms.Items)+1)
		for _, item := range terms.Items {
			amt := min(max(item.Amount-item.DiscountAmount+item.TaxAmount, 0), terms.Amount-sum)
			if amt <= 0 {
				continue
			}
			pid := item.ProductID
			raw = append(raw, ledger.ScopedAllocation{
				Scope:  ledger.DrawScope{Origin: billing.InvoiceOriginSubscription, ProductID: &pid},
				Amount: amt,
			})
			sum += amt
		}
		if extra := terms.Amount - sum; extra > 0 {
			raw = append(raw, ledger.ScopedAllocation{
				Scope:  ledger.DrawScope{Origin: billing.InvoiceOriginSubscription},
				Amount: extra,
			})
		}
	} else {
		var pid *uuid.UUID
		if terms.ProductID != uuid.Nil {
			p := terms.ProductID
			pid = &p
		}
		raw = []ledger.ScopedAllocation{{
			Scope:  ledger.DrawScope{Origin: billing.InvoiceOriginSubscription, ProductID: pid},
			Amount: terms.Amount,
		}}
	}
	if alreadyCredited <= 0 {
		return raw
	}
	skip := alreadyCredited
	out := make([]ledger.ScopedAllocation, 0, len(raw))
	for _, a := range raw {
		if skip > 0 {
			d := min(skip, a.Amount)
			skip -= d
			a.Amount -= d
		}
		if a.Amount > 0 {
			out = append(out, a)
		}
	}
	return out
}

func singleProductAllocation(origin billing.InvoiceOrigin, productID uuid.UUID, amount int64) []ledger.ScopedAllocation {
	if amount <= 0 {
		return nil
	}
	var pid *uuid.UUID
	if productID != uuid.Nil {
		p := productID
		pid = &p
	}
	return []ledger.ScopedAllocation{{
		Scope:  ledger.DrawScope{Origin: origin, ProductID: pid},
		Amount: amount,
	}}
}

// upgradeCreditDraw is where an upgrade paid partly by card draws credit.
func upgradeCreditDraw(key string) ledger.Draw {
	return ledger.Draw{Coord: ledger.Coord{Operation: ledger.OpInvoice, Source: "upgrade_credit", SourceID: "upgrade:" + key}}
}

// drawFiatCredit atomically draws up to what matching same-currency fiat
// prepaid grants cover across allocations under the caller's
// LockCustomerForSpend tx. Returns the amount actually drawn in this call (0 on
// replay or when no spendable balance is available).
func drawFiatCredit(ctx context.Context, d *db.DB, now time.Time, customerID uuid.UUID, currency string, allocations []ledger.ScopedAllocation, resource string, coord ledger.Coord, invoice *uuid.UUID) (int64, error) {
	if customerID == uuid.Nil || len(allocations) == 0 || invoices.InMerchantUnit(currency) || moneyutil.RequireFiatCurrency(currency) != nil {
		return 0, nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return 0, err
	}
	q := d.Gen(ctx)
	book := ledger.NewBook(q, mid.UUID(), func() time.Time { return now })
	book.ExcludeRecurring()
	live, err := settleBeforeFiatDraw(ctx, book, customerID, currency, now)
	if err != nil || !live {
		return 0, err
	}
	available, err := availableFiatCredit(ctx, q, mid.UUID(), customerID, currency, allocations, now)
	if err != nil {
		return 0, err
	}
	if available <= 0 {
		return 0, nil
	}
	plan, applied, err := book.SpendAllocationsUpTo(ctx, customerID, currency, allocations, available, "openrails", resource, coord, invoice)
	if err != nil {
		return 0, err
	}
	if !applied {
		return 0, nil
	}
	return plan.Total, nil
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
	allocs := checkoutSessionAllocations(models.DerefInt64(row.Total), lines)
	drawn, err := drawFiatCredit(ctx, d, now, sessionCustomerUUID(row), models.DerefStr(row.Currency), allocs, "checkout", draw.Coord, nil)
	if err == nil && drawn != row.CreditedAmount {
		return invoices.ErrTotalChanged
	}
	return err
}

func releaseCheckoutCredit(ctx context.Context, q *gen.Queries, row gen.BillingCheckoutSession, attempt uuid.UUID, now time.Time) error {
	return ledger.NewBook(q, row.MerchantID, func() time.Time { return now }).ReturnCheckoutCredit(ctx, row, attempt)
}
