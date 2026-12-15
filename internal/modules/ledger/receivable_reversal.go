package ledger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	unit "github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/modules/invoices/usage"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// SyncUsageReversals records, once each in the order their cash was confirmed
// (at one instant an issuer credit follows the debits it may recover), the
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
	pending, err := q.HasSentPendingRefundForPayment(ctx, gen.HasSentPendingRefundForPaymentParams{MerchantID: merchantID, PaymentID: p.ID})
	if err != nil || pending {
		return err
	}
	reversals, err := q.ListUsagePaymentReversals(ctx, gen.ListUsagePaymentReversalsParams{MerchantID: merchantID, PaymentID: p.ID})
	if err != nil {
		return err
	}
	s := reversalSync{d: d, q: q, merchant: merchantID, p: p, now: now, clock: clock}
	exposure := UsageReversalExposure{Principal: paid, Excess: max(p.Amount-paid, 0)}
	open := make(map[uuid.UUID]int64)
	var debits []uuid.UUID
	for _, r := range reversals {
		kind := ReversalKind(models.DerefStr(r.ReversalKind))
		if kind == ReversalDisputeWon && r.ChargebackPaymentID == nil {
			continue
		}
		change, _, _ := exposure.Apply(kind, r.Amount, isOriginalOverpayment(r, p.ID))
		if kind == ReversalChargeback {
			if r.ReceivableChange != nil {
				change = *r.ReceivableChange
			} else if err := s.chargeback(ctx, r, change); err != nil {
				return err
			}
			open[r.ID] = change
			debits = append(debits, r.ID)
			continue
		}
		if kind == ReversalRefund && change >= 0 {
			continue
		}
		pending, err := s.reduceReopened(ctx, r, debits, open, max(-change, 0))
		if err != nil || pending {
			return err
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

// reduceReopened allocates a drop in exposed principal to the actual
// reopened invoices. While any affected collection might be at the rail,
// its outcome decides whether the reduction is a write-down or a refund.
func (s reversalSync) reduceReopened(ctx context.Context, r gen.BillingPayment, debits []uuid.UUID, open map[uuid.UUID]int64, claim int64) (bool, error) {
	refund := models.DerefStr(r.ReversalKind) == string(ReversalRefund)
	if claim == 0 {
		if !refund && r.ReceivableChange == nil {
			return false, s.mark(ctx, r, 0)
		}
		return false, nil
	}
	prior, err := s.q.ListUsageReversalAdjustments(ctx, gen.ListUsageReversalAdjustmentsParams{MerchantID: s.merchant, PaymentID: r.ID})
	if err != nil {
		return false, err
	}
	if len(prior) > 0 {
		for _, adjustment := range prior {
			open[models.DerefUUID(adjustment.ChargebackID)] -= adjustment.Principal
		}
		return false, nil
	}
	type reduction struct {
		debit   uuid.UUID
		invoice gen.BillingInvoice
		amount  int64
	}
	var adjustments []reduction
	// Tie-breaking follows the credit's debit, then booking order.
	order := debits
	if r.ChargebackPaymentID != nil {
		order = []uuid.UUID{*r.ChargebackPaymentID}
		for _, debit := range debits {
			if debit != *r.ChargebackPaymentID {
				order = append(order, debit)
			}
		}
	}
	for _, debit := range order {
		if open[debit] <= 0 {
			continue
		}
		inv, err := s.q.GetReopenedInvoice(ctx, gen.GetReopenedInvoiceParams{MerchantID: s.merchant, ChargebackID: debit})
		if err != nil {
			return false, err
		}
		if inv.PaymentStatus == string(billing.PaymentIntentProcessing) || inv.PaymentStatus == string(billing.PaymentIntentRequiresAction) && inv.CollectionID != nil {
			return true, nil
		}
		adjustments = append(adjustments, reduction{debit: debit, invoice: inv})
	}
	// Apply against due debt across the sale before reimbursing collected cash.
	for _, dueOnly := range []bool{true, false} {
		for i := range adjustments {
			a := &adjustments[i]
			room := open[a.debit] - a.amount
			if dueOnly {
				room = min(room, usage.Due(a.invoice))
			}
			take := min(claim, max(room, 0))
			a.amount += take
			claim -= take
		}
	}
	var off int64
	for _, a := range adjustments {
		if a.amount == 0 {
			continue
		}
		n, err := resolveReopened(ctx, s.d, s.merchant, a.invoice, r.ID, a.amount, refund, s.now, s.clock)
		if err != nil {
			return false, err
		}
		off += n
		open[a.debit] -= a.amount
		if err := s.q.MarkUsageReversalAdjustment(ctx, gen.MarkUsageReversalAdjustmentParams{
			MerchantID: s.merchant, InvoiceID: a.invoice.ID, PaymentID: r.ID, Principal: a.amount, Now: s.now,
		}); err != nil {
			return false, err
		}
	}
	if refund || r.ReceivableChange != nil {
		return false, nil
	}
	return false, s.mark(ctx, r, -off)
}

// resolveReopened applies claim, what a win recovered of a chargeback's
// reopened debt, to its invoice: it takes it off what the invoice still has
// due, then refunds what it recovered beyond that to the payments that paid
// the debt in cash (each one's settlement less what was returned or
// reversed of it already) through their rails, and returns what it took
// off. What is left the customer has back already: a staff void or a
// support refund leaves it the merchant's recovery, and only what a
// chargeback of the debt's own payment took is held.
func resolveReopened(ctx context.Context, d *db.DB, merchantID uuid.UUID, invoice gen.BillingInvoice, recovery uuid.UUID, claim int64, refundAdjustment bool, now time.Time, clock clockwork.Clock) (int64, error) {
	var off int64
	if invoice.Status == string(billing.InvoiceOpen) || invoice.Status == string(billing.InvoiceUncollectible) {
		off = max(min(usage.Due(invoice), claim), 0)
	}
	if off > 0 {
		if err := usage.WriteDownReopened(ctx, d, invoice, off, claim, recovery, now); err != nil {
			return 0, err
		}
	}
	left := claim - off
	if left <= 0 {
		return off, nil
	}
	q := d.Gen(ctx)
	paid, err := q.ListUsageCashSettlements(ctx, gen.ListUsageCashSettlementsParams{MerchantID: merchantID, InvoiceID: &invoice.ID})
	if err != nil {
		return 0, err
	}
	var chargedBack int64
	for _, p := range paid {
		chargedBack += min(p.ChargedBack, claim-chargedBack)
		// What support already refunded, or a chargeback took, is the
		// customer's again: never refunded twice.
		refund := min(p.Room, left)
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
	if held := min(left, chargedBack); held > 0 && !refundAdjustment {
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
func holdRecovery(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, invoice gen.BillingInvoice, recovery uuid.UUID, held int64, paid []gen.ListUsageCashSettlementsRow) error {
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
	chargeback, err := q.GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: merchantID, ID: *invoice.ReopensPaymentID})
	if err != nil {
		return err
	}
	return SyncUsageReversals(ctx, d, merchantID, *chargeback.RefundedPaymentID, clock)
}

// RefundOverpaid refunds, in d's transaction, excess of a usage invoice
// payment through its rail, or records it for staff where no rail can;
// checkout installs it (intents.RefundOverpayment).
var RefundOverpaid func(ctx context.Context, d *db.DB, paymentID, source uuid.UUID, excess int64, clock clockwork.Clock) error

// UsageReversalExposure bounds loss to a receipt's original cash and reopened
// debt to the principal it settled. A refund of the original overpayment
// gives back only unapplied cash.
type UsageReversalExposure struct {
	Principal, Excess int64
	outstanding       big.Int
	loss              int64
}

func (e *UsageReversalExposure) Apply(kind ReversalKind, amount int64, overpayment bool) (debtChange, refundPrincipal, chargebackChange int64) {
	reopened := max(e.loss-e.Excess, 0)
	switch kind {
	case ReversalRefund:
		if overpayment {
			e.Excess = max(e.Excess+amount, 0)
		} else {
			refundPrincipal = min(e.Principal, -amount)
			e.Principal -= refundPrincipal
		}
	case ReversalChargeback, ReversalDisputeWon:
		e.outstanding.Sub(&e.outstanding, big.NewInt(amount))
	}
	// Include unapplied original cash in the loss. Debt excludes it.
	loss := e.Principal + e.Excess
	if e.outstanding.Sign() <= 0 {
		loss = 0
	} else if e.outstanding.Cmp(big.NewInt(loss)) < 0 {
		loss = e.outstanding.Int64()
	}
	chargebackChange = loss - e.loss
	e.loss = loss
	return max(loss-e.Excess, 0) - reopened, refundPrincipal, chargebackChange
}

func isOriginalOverpayment(r gen.BillingPayment, original uuid.UUID) bool {
	if models.DerefStr(r.RefundReason) != string(billing.RefundOverpayment) {
		return false
	}
	var source struct {
		PaymentID string `json:"overpayment_of"`
	}
	return json.Unmarshal(r.Metadata, &source) == nil && source.PaymentID == original.String()
}
