package receivable

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	unit "github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/money/balance"
)

// SyncUsageReversals records, once each and in the order they were stored
// (at one instant a won dispute after the chargebacks it may recover), the
// chargebacks and won disputes of a usage invoice payment, in the caller's
// transaction. A chargeback reopens what the payment settled, less what its
// refunds already gave back: the usage was delivered and the network took
// the cash back, so the debt stands again, a chargeback line on the
// customer's usage invoice, issued at once whatever its minimum. Its won
// dispute settles the reopened debt again, the invoices that claim it
// oldest first; what it brings beyond that and the chargeback's loss is the
// customer's, an overpayment grant naming the recovery. Each reversal
// records what it moved (payments.receivable_change), once: that is the
// guard every replay meets. A merchant's refund reopens nothing. A payment
// that settled nothing due has nothing to sync.
func SyncUsageReversals(ctx context.Context, d *db.DB, merchantID, paymentID uuid.UUID, now time.Time) error {
	q := d.Gen(ctx)
	p, err := q.GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: merchantID, ID: paymentID})
	if err != nil || p.RefundedPaymentID != nil || unit.IsUnitCode(p.Currency) {
		return err
	}
	paid, err := q.GetPaymentSettledDue(ctx, gen.GetPaymentSettledDueParams{MerchantID: merchantID, PaymentID: p.ID})
	if errors.Is(err, pgx.ErrNoRows) || err == nil && paid <= 0 {
		return nil
	}
	if err != nil {
		return err
	}
	if err := q.LockUsagePaymentReversals(ctx, gen.LockUsagePaymentReversalsParams{MerchantID: merchantID, PaymentID: p.ID}); err != nil {
		return err
	}
	reversals, err := q.ListUsagePaymentReversals(ctx, gen.ListUsagePaymentReversalsParams{MerchantID: merchantID, PaymentID: p.ID})
	if err != nil {
		return err
	}
	s := reversalSync{d: d, q: q, book: balance.New(q, merchantID, func() time.Time { return now }), merchant: merchantID, p: p, now: now}
	// What the payment's chargebacks have reopened, its refunds given back
	// and its chargebacks lost beyond what they reopened, as of each reversal
	// in turn.
	var reopened, refunded, lost int64
	for _, r := range reversals {
		kind := ""
		if r.ReversalKind != nil {
			kind = *r.ReversalKind
		}
		switch {
		case kind == "refund" && r.Amount < 0:
			refunded += -r.Amount
		case kind == "chargeback" && r.Amount < 0:
			owed := min(-r.Amount, max(paid-reopened-refunded, 0))
			if r.ReceivableChange != nil {
				owed = *r.ReceivableChange
			} else if err := s.chargeback(ctx, r, owed); err != nil {
				return err
			}
			reopened, lost = reopened+owed, lost+(-r.Amount-owed)
		case kind == "dispute_reversal" && r.Amount > 0:
			done := r.ReceivableChange != nil
			var settled int64
			if done {
				settled = -*r.ReceivableChange
			} else if settled, err = s.recovery(ctx, r, min(r.Amount, reopened)); err != nil {
				return err
			}
			reversed := min(r.Amount-settled, lost)
			if excess := r.Amount - settled - reversed; excess > 0 && !done {
				if err := s.credit(ctx, r, excess); err != nil {
					return err
				}
			}
			reopened, lost = reopened-settled, lost-reversed
		}
	}
	return nil
}

type reversalSync struct {
	d        *db.DB
	q        *gen.Queries
	book     *balance.Book
	merchant uuid.UUID
	p        gen.BillingPayment
	now      time.Time
}

// BillReopened owes amount again on the customer's usage invoice in
// currency, as its chargeback line, and issues that invoice at once: the
// customer is never held to debt no invoice lets them pay. The money module
// installs it.
var BillReopened func(ctx context.Context, d *db.DB, merchantID, customerID uuid.UUID, currency string, amount int64, now time.Time) error

// mark records once what reversal r moved of what is owed.
func (s reversalSync) mark(ctx context.Context, r gen.BillingPayment, change int64) error {
	n, err := s.q.MarkReversalReceivable(ctx, gen.MarkReversalReceivableParams{MerchantID: s.merchant, ID: r.ID, Change: change})
	if err == nil && n != 1 {
		err = fmt.Errorf("receivable: reversal %s was already synced", r.ID)
	}
	return err
}

// chargeback owes owed again and bills it at once.
func (s reversalSync) chargeback(ctx context.Context, r gen.BillingPayment, owed int64) error {
	if err := s.mark(ctx, r, owed); err != nil || owed <= 0 {
		return err
	}
	if BillReopened == nil {
		return errors.New("receivable: no usage biller is installed to bill a chargeback's reopened debt")
	}
	return BillReopened(ctx, s.d, s.merchant, s.p.CustomerID, s.p.Currency, owed, s.now)
}

// recovery settles up to reopened of the debt again with the won dispute's
// cash and returns what it settled.
func (s reversalSync) recovery(ctx context.Context, r gen.BillingPayment, reopened int64) (int64, error) {
	recovery := r.ID
	settled, err := settle(ctx, s.d, s.merchant, s.p.CustomerID, s.p.Currency, reopened, &recovery, s.now, nil)
	if err != nil {
		return 0, err
	}
	return settled, s.mark(ctx, r, -settled)
}

// credit gives the customer the cash a won dispute brought beyond the debt
// and the loss: an overpayment grant, paid at face, naming the recovery.
func (s reversalSync) credit(ctx context.Context, r gen.BillingPayment, excess int64) error {
	currency := s.p.Currency
	_, err := s.book.Issue(ctx, balance.Issue{Customer: s.p.CustomerID, Currency: currency, Amount: excess, Funding: balance.Overpayment,
		PaidAmount: excess, PaidCurrency: &currency, Source: "dispute_won_credit", SourceID: r.ID.String(), Invoker: s.p.CustomerID.String(), Payment: &r.ID})
	return err
}
