package ledger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	unit "github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/modules/invoices/usage"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// SyncUsageReversals records, once each and in the order they were stored
// (at one instant a won dispute after the chargebacks it may recover), the
// chargebacks and won disputes of a usage invoice payment, in the caller's
// transaction. A chargeback reopens what the payment settled, less what its
// refunds already gave back: the usage was delivered and the network took
// the cash back, so the debt stands again, billed at once on a usage invoice
// of its own (invoices.reopens_payment_id) whatever its minimum. Its won
// dispute resolves that invoice: what is still due is written down first
// (the network paid it back), and what it recovered beyond that the
// customer has paid twice in cash, so it is refunded through that payment's
// rail (never a wallet's credit or a void). A win while its collection is in
// flight is resolved when the collection ends (ResolveWonReopened). What the
// merchant keeps is its recovery, but what a chargeback of the debt's own
// payment took back is held for staff. Each reversal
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
	s := reversalSync{d: d, q: q, merchant: merchantID, p: p, now: now, clock: clock}
	// What the payment's chargebacks have reopened (and each its own) and its
	// refunds given back, as of each reversal in turn.
	var reopened, refunded int64
	// A chargeback's debt left open by its wins so far: a later win of it
	// resolves against what remains.
	reopenedBy, charged := map[uuid.UUID]int64{}, map[uuid.UUID]bool{}
	var last uuid.UUID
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
			reopened += owed
			reopenedBy[r.ID], charged[r.ID], last = owed, true, r.ID
		case kind == "dispute_reversal" && r.Amount > 0:
			chargeback := last
			if id, err := uuid.Parse(metadataString(r.Metadata, "reverses_payment_id")); err == nil && charged[id] {
				chargeback = id
			}
			claim := max(min(r.Amount, reopenedBy[chargeback]), 0)
			if r.ReceivableChange == nil {
				if claim == 0 {
					err = s.mark(ctx, r, 0)
				} else {
					err = s.recovery(ctx, r, chargeback, claim)
				}
				if err != nil {
					return err
				}
			}
			reopenedBy[chargeback] -= claim
			reopened -= claim
		}
	}
	return nil
}

type reversalSync struct {
	d        *db.DB
	q        *gen.Queries
	merchant uuid.UUID
	p        gen.BillingPayment
	now      time.Time
	clock    clockwork.Clock
}

// mark records once what reversal r moved of what is owed.
func (s reversalSync) mark(ctx context.Context, r gen.BillingPayment, change int64) error {
	n, err := s.q.MarkReversalReceivable(ctx, gen.MarkReversalReceivableParams{MerchantID: s.merchant, ID: r.ID, Change: change, Now: s.now})
	if err == nil && n != 1 {
		err = fmt.Errorf("receivable: reversal %s was already synced", r.ID)
	}
	return err
}

// chargeback owes owed again and bills it at once, on its own invoice.
func (s reversalSync) chargeback(ctx context.Context, r gen.BillingPayment, owed int64) error {
	if err := s.mark(ctx, r, owed); err != nil || owed <= 0 {
		return err
	}
	return billReopened(ctx, s.d, s.merchant, s.p.CustomerID, s.p.Currency, owed, r.ID, s.now)
}

// recovery resolves the reopened debt of chargeback that won dispute r
// recovered up to claim: it takes off what is still due, then refunds what
// the customer paid on it in cash beyond that. A win while its collection is
// in flight stays unresolved until the collection ends (ResolveWonReopened).
// Nothing it does moves what is owed but the write-down.
func (s reversalSync) recovery(ctx context.Context, r gen.BillingPayment, chargeback uuid.UUID, claim int64) error {
	invoice, err := s.q.GetReopenedInvoice(ctx, gen.GetReopenedInvoiceParams{MerchantID: s.merchant, ChargebackID: chargeback})
	if errors.Is(err, pgx.ErrNoRows) {
		return s.mark(ctx, r, 0)
	}
	if err != nil || invoice.PaymentStatus == string(billing.PaymentIntentProcessing) {
		return err
	}
	off, err := resolveReopened(ctx, s.d, s.merchant, invoice, r.ID, claim, s.now, s.clock)
	if err != nil {
		return err
	}
	// What the win took off what was due is what it moved of what is owed.
	return s.mark(ctx, r, -off)
}

// resolveReopened applies claim, what a win recovered of a chargeback's
// reopened debt, to its invoice: it takes it off what the invoice still has
// due, then refunds what it recovered beyond that to the payments that paid
// the debt in cash (each one's settlement less what was returned or
// reversed of it already) through their rails, and returns what it took
// off. What is left the customer has back already: a staff void or a
// support refund leaves it the merchant's recovery, and only what a
// chargeback of the debt's own payment took is held.
func resolveReopened(ctx context.Context, d *db.DB, merchantID uuid.UUID, invoice gen.BillingInvoice, recovery uuid.UUID, claim int64, now time.Time, clock clockwork.Clock) (int64, error) {
	var off int64
	if invoice.Status == string(billing.InvoiceOpen) || invoice.Status == string(billing.InvoiceUncollectible) {
		off = max(min(usage.Due(invoice), claim), 0)
	}
	if off > 0 {
		if _, err := usage.WriteDownReopened(ctx, d, invoice, off, now); err != nil {
			return 0, err
		}
	}
	left := claim - off
	if left <= 0 {
		return off, nil
	}
	q := d.Gen(ctx)
	paid, err := q.ListInvoiceCashSettlements(ctx, gen.ListInvoiceCashSettlementsParams{MerchantID: merchantID, InvoiceID: invoice.ID})
	if err != nil {
		return 0, err
	}
	var chargedBack int64
	for _, p := range paid {
		chargedBack += p.ChargedBack
		// What support already refunded, or a chargeback took, is the
		// customer's again: never refunded twice.
		refund := min(max(p.Settled-p.Returned-p.Reversed, 0), left)
		if refund <= 0 {
			continue
		}
		if RefundOverpaid == nil {
			return 0, errors.New("ledger: no overpayment refunder is installed")
		}
		if err := RefundOverpaid(ctx, d, p.ID, recovery, refund, clock); err != nil {
			return 0, err
		}
		left -= refund
	}
	if held := min(left, chargedBack); held > 0 {
		if err := holdRecovery(ctx, q, merchantID, invoice, recovery, held, paid); err != nil {
			return 0, err
		}
	}
	return off, nil
}

// holdRecovery holds what a win recovered that neither a write-down nor a
// refund took because a cash payment of the reopened debt was itself charged
// back (a serial chargeback). Staff resolve it from the win's incident item;
// it is no revenue meanwhile.
func holdRecovery(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, invoice gen.BillingInvoice, recovery uuid.UUID, held int64, paid []gen.ListInvoiceCashSettlementsRow) error {
	if err := q.HoldRecovery(ctx, gen.HoldRecoveryParams{MerchantID: merchantID, ID: recovery, Held: held}); err != nil {
		return err
	}
	var reversed []string
	for _, p := range paid {
		if p.ChargedBack > 0 {
			reversed = append(reversed, p.ID.String())
		}
	}
	raw, err := json.Marshal(map[string]any{
		"dispute_reversal_id": recovery.String(), "invoice_id": invoice.ID.String(), "customer_id": invoice.CustomerID.String(),
		"chargeback_id": invoice.ReopensPaymentID.String(), "reversed_payment_ids": reversed,
		"held_amount": strconv.FormatInt(held, 10), "currency": invoice.Currency,
	})
	if err != nil {
		return err
	}
	_, err = incidents.Raise(ctx, q, incidents.Incident{Merchant: merchantID, Type: incidents.ChargeUnexpected, Subject: incidents.ChargeRecoveryHeld, Severity: incidents.High,
		Action:   "A won dispute recovered held_amount of a reopened debt whose payment was itself charged back (reversed_payment_ids): refund it to the customer if that chargeback stands, or keep it if it is won, and dismiss the item saying which.",
		Evidence: raw}, incidents.Item{Key: recovery.String(), Body: raw})
	return err
}

// ResolveWonReopened, as a collection of an invoice ends or a payment
// settles it, resolves a chargeback's reopened debt whose dispute was won
// while its collection was in flight: what the customer paid on it in cash
// is refunded through its rail (it was paid twice), and what is still due is
// voided. Anything else it leaves.
func ResolveWonReopened(ctx context.Context, d *db.DB, merchantID, invoiceID uuid.UUID, clock clockwork.Clock) error {
	q := d.Gen(ctx)
	invoice, err := q.GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: merchantID, ID: invoiceID})
	if err != nil || invoice.ReopensPaymentID == nil {
		return err
	}
	won, err := q.GetChargebackRecovery(ctx, gen.GetChargebackRecoveryParams{MerchantID: merchantID, ChargebackID: *invoice.ReopensPaymentID})
	if err != nil || won.Unresolved == 0 {
		return err
	}
	chargeback, err := q.GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: merchantID, ID: *invoice.ReopensPaymentID})
	if err != nil {
		return err
	}
	var reopened int64
	if chargeback.ReceivableChange != nil {
		reopened = *chargeback.ReceivableChange
	}
	// Earlier wins resolved what they covered: these resolve against what
	// remains.
	claim := max(min(won.UnresolvedAmount, reopened-(won.Recovered-won.UnresolvedAmount)), 0)
	now := timeutil.FirstClock(clock).Now()
	off, err := resolveReopened(ctx, d, merchantID, invoice, won.Latest, claim, now, clock)
	if err != nil {
		return err
	}
	return q.MarkChargebackRecoveries(ctx, gen.MarkChargebackRecoveriesParams{MerchantID: merchantID, ChargebackID: *invoice.ReopensPaymentID, Latest: won.Latest, Change: -off, Now: now})
}

// RefundOverpaid refunds, in d's transaction, excess of a usage invoice
// payment through its rail, or records it for staff where no rail can;
// checkout installs it (intents.RefundOverpayment).
var RefundOverpaid func(ctx context.Context, d *db.DB, paymentID, source uuid.UUID, excess int64, clock clockwork.Clock) error

// metadataString is the string under key in a payment's metadata, "" when
// it has none.
func metadataString(raw []byte, key string) string {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return ""
	}
	v, _ := m[key].(string)
	return v
}
