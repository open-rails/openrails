package ledger

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	unit "github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// SyncUsageReversals records, once each and in the order they were stored
// (at one instant a won dispute after the chargebacks it may recover), the
// chargebacks and won disputes of a usage invoice payment, in the caller's
// transaction. A chargeback reopens what the payment settled, less what its
// refunds already gave back: the usage was delivered and the network took
// the cash back, so the debt stands again, a chargeback line on the
// customer's usage invoice, issued at once whatever its minimum. Its won
// dispute settles the reopened debt again, the invoices that claim it
// oldest first; what it brings beyond that and the chargeback's loss is
// refunded to the payer through the payment's rail up to what the customer
// paid twice of the reopened debt, and is otherwise the merchant's recovery
// (a voided reopened debt was never paid). Each reversal
// records what it moved (payments.receivable_change), once: that is the
// guard every replay meets. A merchant's refund reopens nothing. A payment
// that settled nothing due has nothing to sync.
func SyncUsageReversals(ctx context.Context, d *db.DB, merchantID, paymentID uuid.UUID, clock clockwork.Clock) error {
	clock = timeutil.FirstClock(clock)
	now := clock.Now()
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
	s := reversalSync{d: d, q: q, book: NewBook(q, merchantID, func() time.Time { return now }), merchant: merchantID, p: p, now: now, clock: clock}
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
		case kind == "refund" && r.Amount < 0 && (r.RefundReason == nil || *r.RefundReason != string(billing.RefundOverpayment)):
			// An overpayment's refund gives back cash nothing settled.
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
				// Only what the customer paid twice goes back: a reopened debt
				// the merchant voided is no payment, and the won money is the
				// merchant's recovery.
				twice, err := s.q.GetReopenedPaidTwice(ctx, gen.GetReopenedPaidTwiceParams{MerchantID: s.merchant, CustomerID: s.p.CustomerID,
					Currency: s.p.Currency, PaymentID: s.p.ID})
				if err != nil {
					return err
				}
				if refund := min(excess, twice); refund > 0 {
					if err := s.refundExcess(ctx, r.ID, refund); err != nil {
						return err
					}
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
	book     *Book
	merchant uuid.UUID
	p        gen.BillingPayment
	now      time.Time
	clock    clockwork.Clock
}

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
	return billReopened(ctx, s.d, s.merchant, s.p.CustomerID, s.p.Currency, owed, s.now)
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

// RefundOverpaid refunds, in d's transaction, excess of a usage invoice
// payment through its rail, or records it for staff where no rail can; the
// money module installs it (intents.RefundOverpayment).
var RefundOverpaid func(ctx context.Context, d *db.DB, paymentID, source uuid.UUID, excess int64, clock clockwork.Clock) error

// refundExcess returns to the payer what a won dispute (recovery) brought
// that the customer had paid twice: cash, never credit.
func (s reversalSync) refundExcess(ctx context.Context, recovery uuid.UUID, excess int64) error {
	if RefundOverpaid == nil {
		return errors.New("ledger: no overpayment refunder is installed")
	}
	return RefundOverpaid(ctx, s.d, s.p.ID, recovery, excess, s.clock)
}
