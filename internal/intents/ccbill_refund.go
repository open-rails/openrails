package intents

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/providerposture"
	"github.com/open-rails/openrails/internal/railresolve"
)

// TypeCCBillRefund refunds a CCBill subscription's one charge through
// DataLink's refundTransaction, which also cancels and expires the
// subscription. CCBill's Refund notice books it; DataLink's answer never does.
const TypeCCBillRefund = "ccbill_refund"

// refundRefusedKey keeps CCBill's definite refusal of a sent refund for the
// read that confirms it moved nothing.
const refundRefusedKey = "refund_refused"

// CCBillRefundTarget is the CCBill subscription whose refund returns payment
// whole: the one its subscription holds as its only charge, or the one a sale
// held for refund opened (ccbill.SaleSubscriptionKey). amount is the refund
// asked for and refunded what payment's refunds already hold. Any other
// refund wraps ccbill.ErrRefundUnsupported, saying why.
func CCBillRefundTarget(ctx context.Context, q *gen.Queries, payment *models.Payment, amount, refunded int64) (string, error) {
	id := billing.PaymentID(payment.ID)
	refuse := func(format string, args ...any) (string, error) {
		return "", fmt.Errorf("%w; %s: refund it in CCBill's admin", ccbill.ErrRefundUnsupported, fmt.Sprintf(format, args...))
	}
	switch {
	case payment.Rail != models.RailCCBill || payment.PspID == nil:
		return refuse("payment %s is not a CCBill charge", id)
	case refunded > 0:
		return refuse("payment %s is already partly refunded", id)
	case amount != payment.Amount:
		return refuse("this refunds part of payment %s", id)
	}
	if payment.SubscriptionID == nil {
		if ref, _ := payment.Metadata[ccbill.SaleSubscriptionKey].(string); strings.TrimSpace(ref) != "" {
			return strings.TrimSpace(ref), nil
		}
		return refuse("payment %s names no CCBill subscription", id)
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return "", err
	}
	sub := billing.SubscriptionID(*payment.SubscriptionID)
	row, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: *payment.SubscriptionID})
	if err != nil {
		return "", fmt.Errorf("load subscription %s: %w", sub, err)
	}
	ref := strings.TrimSpace(models.DerefStr(row.RailSubscriptionID))
	if ref == "" {
		return refuse("subscription %s names no CCBill subscription", sub)
	}
	charges, err := q.CountSubscriptionCharges(ctx, gen.CountSubscriptionChargesParams{MerchantID: mid.UUID(), SubscriptionID: *payment.SubscriptionID})
	if err != nil {
		return "", fmt.Errorf("count the charges of subscription %s: %w", sub, err)
	}
	if charges != 1 {
		return refuse("subscription %s holds %d charges", sub, charges)
	}
	return ref, nil
}

// CCBillRefundsReady reports whether the ctx PSP can refund through DataLink:
// it declares a DataLink login and its rail is armed.
func CCBillRefundsReady(ctx context.Context, src railresolve.Source) error {
	_, err := ccbillDataLinkForMerchant(ctx, slog.New(slog.DiscardHandler), true, src, "")
	return err
}

// CCBillRefundHandler refunds a subscription that is one untouched sale:
//
//   - execute: a status read first; the refund is sent only while CCBill shows
//     the one sale, never rebilled, refunded, voided or charged back. Then
//     refundTransaction, and a status read confirming the refund and cancel.
//   - verify: an answer that may have refunded (-7, a timeout, an unreadable
//     body) is decided by a status read, never by resending. A refund CCBill
//     still does not show raises the merchant's repair and is not sent again.
//   - book: CCBill's Refund notice completes the reservation (BookCCBillRefund).
//
// A refusal releases the reservation and raises the repair: refund the sale
// and cancel its subscription in CCBill's admin.
type CCBillRefundHandler struct {
	refundReservations
	Rails railresolve.Source
	// DataLinkBaseURL overrides the DataLink endpoint (test seam).
	DataLinkBaseURL string
	Policy          BackoffPolicy
	Log             *slog.Logger
}

func NewCCBillRefundHandler(d *db.DB, rails railresolve.Source, clock clockwork.Clock) *CCBillRefundHandler {
	return &CCBillRefundHandler{refundReservations: refundReservations{DB: d, Clock: clock}, Rails: rails, Policy: DefaultBackoff, Log: d.Log}
}

func (h *CCBillRefundHandler) Type() string                         { return TypeCCBillRefund }
func (h *CCBillRefundHandler) Backoff(attempts int32) time.Duration { return h.Policy.Delay(attempts) }

// PrunePolicy retains the operation payload; the booked reservation is the
// record of the refund.
func (h *CCBillRefundHandler) PrunePolicy() (keepPayload, keepEvidence bool) { return true, false }

// CheckRelevance: a refund applies while its reservation is pending, and once
// sent until its outcome is read.
func (h *CCBillRefundHandler) CheckRelevance(ctx context.Context, intent gen.BillingProviderIntent) (Relevance, error) {
	if EvidenceString(intent, refundSentKey) != "" {
		return StillRelevant(), nil
	}
	return h.checkRelevance(ctx, intent)
}

func (h *CCBillRefundHandler) Execute(ctx context.Context, intent gen.BillingProviderIntent) Outcome {
	p, err := DecodeRefundPayload(intent)
	if err != nil {
		return Terminal(err.Error())
	}
	// Its send fence is stamped just before the request leaves: a refund
	// carrying it may have refunded, so it is read back, never resent.
	if EvidenceString(intent, refundSentKey) != "" {
		return h.Verify(ctx, intent)
	}
	client, err := ccbillDataLinkForMerchant(ctx, h.Log, controls.View{DB: h.DB}.Posture(ctx, intent.MerchantID).ReadOnly(), h.Rails, h.DataLinkBaseURL)
	switch {
	case errors.Is(err, errNoDataLink):
		return h.refuse(ctx, intent, p, "its CCBill PSP has no DataLink credentials", nil)
	case err != nil:
		return parkedBeforeEffect("ccbill rail not armable (fail closed): " + err.Error())
	}
	switch err := client.Writable(); {
	case errors.Is(err, ccbill.ErrProviderReadOnly):
		return parkedBeforeEffect("ccbill provider writes blocked (readonly write posture)")
	case err != nil:
		return unprovenBeforeEffect(intent, "ccbill refund held by sandbox posture gate: "+err.Error())
	}
	status, err := client.ViewSubscriptionStatus(ctx, p.ProviderTarget)
	if err != nil {
		return Retryable("provider read before refund failed: " + err.Error())
	}
	if why := status.SoleSale(); why != "" {
		return h.refuse(ctx, intent, p, "CCBill subscription "+p.ProviderTarget+" is not one untouched sale ("+why+")", statusEvidence(p, status))
	}
	ctx, err = startProtectedEffect(ctx, h.DB, intent, h.Clock)
	if err != nil {
		return parkedBeforeEffect(err.Error())
	}
	if err := NewStore(h.DB).RequireClaim(ctx, intent.ID); err != nil {
		return Ambiguous("nothing sent: " + err.Error())
	}
	if err := h.fenceSend(ctx, intent, p, h.Clock.Now()); err != nil {
		return h.refusedSend(ctx, intent, p, err)
	}
	res, err := client.RefundTransaction(ctx, p.ProviderTarget, p.AmountCents, p.Currency)
	evidence := map[string]any{"rail_subscription_id": p.ProviderTarget, "amount": res.Amount}
	if res.Results != "" {
		evidence["results"] = res.Results
	}
	switch {
	case err == nil:
		return h.readBack(ctx, intent, p, client, evidence)
	case errors.Is(err, ccbill.ErrRefundRejected), errors.Is(err, ccbill.ErrDataLinkAuth):
		// A definite refusal: the read confirms nothing was refunded.
		evidence[refundRefusedKey] = err.Error()
		return h.readBack(ctx, intent, p, client, evidence)
	case errors.Is(err, ccbill.ErrProviderReadOnly), errors.Is(err, providerposture.ErrDisarmed):
		return AmbiguousWithEvidence("refund refused before the wire: "+err.Error(), evidence)
	default:
		return AmbiguousWithEvidence("refundTransaction outcome unknown: "+err.Error(), evidence)
	}
}

// readBack decides a sent refund from CCBill's status read: refunded and no
// longer billing is done, its booking left to CCBill's Refund notice.
func (h *CCBillRefundHandler) readBack(ctx context.Context, intent gen.BillingProviderIntent, p RefundPayload, client *ccbill.DataLinkClient, evidence map[string]any) Outcome {
	status, err := client.ViewSubscriptionStatus(ctx, p.ProviderTarget)
	if err != nil {
		return AmbiguousWithEvidence("refund sent; its status read failed: "+err.Error(), evidence)
	}
	refunded, err := status.Refunded()
	switch {
	case err != nil:
		return AmbiguousWithEvidence("refund sent; its status read is undecidable: "+err.Error(), evidence)
	case refunded:
		for k, v := range statusEvidence(p, status) {
			evidence[k] = v
		}
		return Succeeded(evidence)
	}
	if refused, _ := evidence[refundRefusedKey].(string); refused != "" {
		return h.refuse(ctx, intent, p, "CCBill refused the refund ("+refused+")", evidence)
	}
	return AmbiguousWithEvidence("CCBill accepted the refund but its status does not show it yet", evidence)
}

// Verify reads CCBill: a refund it shows is done; one it does not show after
// an answer that may have carried it out stays unresolved, its repair raised,
// and is never resent.
func (h *CCBillRefundHandler) Verify(ctx context.Context, intent gen.BillingProviderIntent) Outcome {
	p, err := DecodeRefundPayload(intent)
	if err != nil {
		return Terminal(err.Error())
	}
	if reservation, err := h.payments().GetByID(ctx, p.ReservationID); err == nil && payments.PaymentStatusSucceeded(reservation.Status) {
		return Succeeded(map[string]any{"rail_subscription_id": p.ProviderTarget, "booked": true})
	}
	client, err := ccbillDataLinkForMerchant(ctx, h.Log, true, h.Rails, h.DataLinkBaseURL)
	if err != nil {
		return Ambiguous("ccbill rail not armable; cannot verify: " + err.Error())
	}
	status, err := client.ViewSubscriptionStatus(ctx, p.ProviderTarget)
	if err != nil {
		return Ambiguous("provider read failed: " + err.Error())
	}
	refunded, err := status.Refunded()
	if err != nil {
		return Ambiguous("provider read undecidable: " + err.Error())
	}
	evidence := statusEvidence(p, status)
	evidence["via_verifier"] = true
	switch refused := EvidenceString(intent, refundRefusedKey); {
	case refunded:
		return Succeeded(evidence)
	case refused != "":
		return h.refuse(ctx, intent, p, "CCBill refused the refund ("+refused+")", evidence)
	case EvidenceString(intent, refundSentKey) == "":
		return Retryable("refund never sent; CCBill shows none")
	}
	reason := "CCBill shows no refund of subscription " + p.ProviderTarget + " after an answer that may have carried it out; it is not sent again"
	h.raiseRepair(ctx, intent, p, reason)
	return Ambiguous(reason)
}

// refuse releases the reservation of a refund not carried out and raises the
// repair that asks for it at CCBill.
func (h *CCBillRefundHandler) refuse(ctx context.Context, intent gen.BillingProviderIntent, p RefundPayload, why string, evidence map[string]any) Outcome {
	h.raiseRepair(ctx, intent, p, why)
	return h.terminally(ctx, intent, p, "ccbill refund not carried out: "+why, evidence)
}

// raiseRepair raises the ledger.unbooked item of a CCBill sale OpenRails
// could not refund: the merchant refunds and cancels it in CCBill's admin, and
// CCBill's Refund notice books it.
func (h *CCBillRefundHandler) raiseRepair(ctx context.Context, intent gen.BillingProviderIntent, p RefundPayload, why string) {
	wctx, cancel := LedgerWriteContext(ctx)
	defer cancel()
	original, err := h.payments().GetByID(wctx, p.OriginalPaymentID)
	if err != nil {
		h.DB.Log.ErrorContext(ctx, "ccbill refund: could not load the charge to raise its repair", logx.Err(err), "operation_id", intent.ID)
		return
	}
	if err := incidents.RecordLedgerRepair(wctx, h.DB, h.Clock.Now(), ccbillRefundRepair(intent.ID, original, p.ProviderTarget, why)); err != nil {
		h.DB.Log.ErrorContext(ctx, "ccbill refund: could not raise its repair", logx.Err(err), "operation_id", intent.ID)
	}
}

// ccbillRefundRepair is the repair of a CCBill sale OpenRails did not refund.
func ccbillRefundRepair(operation uuid.UUID, original *models.Payment, subscription, why string) incidents.LedgerRepair {
	return incidents.LedgerRepair{
		Provider: string(models.RailCCBill), Operation: TypeCCBillRefund, TransactionID: original.TransactionID,
		CustomerID: original.CustomerID.String(), IdempotencyKey: ccbillRefundRepairKey(original.TransactionID),
		OriginalPaymentID: &original.ID, Err: errors.New(why),
		Action: fmt.Sprintf("OpenRails could not refund CCBill sale %s (payment %s) through DataLink: %s. Refund transaction %s and cancel subscription %s in CCBill's admin unless CCBill already shows its refund; CCBill's Refund notice books it.",
			original.TransactionID, billing.PaymentID(original.ID), why, original.TransactionID, subscription),
		Metadata: map[string]any{"rail_subscription_id": subscription, "operation_id": billing.ProviderIntentID(operation).String()},
	}
}

func ccbillRefundRepairKey(transaction string) string { return TypeCCBillRefund + ":" + transaction }

// statusEvidence is what a status read showed of the refunded subscription.
func statusEvidence(p RefundPayload, status ccbill.SubscriptionStatusResult) map[string]any {
	ev := map[string]any{"rail_subscription_id": p.ProviderTarget, "raw_status": status.RawStatus}
	for _, field := range []string{ccbill.StatusRebills, ccbill.StatusRefunds, ccbill.StatusVoids, ccbill.StatusChargebacks} {
		if n, ok := status.Count(field); ok {
			ev[field] = n
		}
	}
	return ev
}

// BookCCBillRefund books CCBill's Refund notice of original, in d's
// transaction, as the refund a ccbill_refund operation reserved for amount:
// the reservation completes under the notice's refund id with the
// operation's access choice, and the sale's repair clears. false when no such
// reservation is pending: the notice books as any other refund.
func BookCCBillRefund(ctx context.Context, d *db.DB, clock clockwork.Clock, original *models.Payment, refundID string, amount int64) (bool, error) {
	if d == nil || d.Pool() != nil {
		return false, errors.New("a CCBill refund is booked in its notice's transaction")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return false, err
	}
	refunds, err := payments.NewPaymentService(d, clock).ListRefunds(ctx, original.ID)
	if err != nil {
		return false, err
	}
	for _, r := range refunds {
		if r.Status != payments.PaymentStatusPendingValue || r.Amount != -amount {
			continue
		}
		intent, err := d.Gen(ctx).GetRefundIntentByReservation(ctx, gen.GetRefundIntentByReservationParams{MerchantID: mid.UUID(), PaymentID: original.ID,
			IntentType: TypeCCBillRefund, ReservationID: r.ID.String()})
		if db.IsNotFound(err) {
			continue
		}
		if err != nil {
			return false, err
		}
		p, err := DecodeRefundPayload(intent)
		if err != nil {
			return false, err
		}
		if err := (refundReservations{DB: d, Clock: clock}).finalize(ctx, intent, p, refundID); err != nil {
			return false, err
		}
		_, err = incidents.Clear(ctx, d.Gen(ctx), mid.UUID(), incidents.LedgerUnbooked, ccbillRefundRepairKey(original.TransactionID))
		return true, err
	}
	return false, nil
}
