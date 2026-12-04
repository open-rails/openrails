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

// CCBillNoticeWait is how long a refund CCBill shows waits for its Refund
// notice before the sale's repair asks a person to have CCBill send it.
const CCBillNoticeWait = 24 * time.Hour

// CCBillReadWindow is how long after its send a refund CCBill does not show is
// read again; past it, it waits on CCBill's notice or an operator.
const CCBillReadWindow = 72 * time.Hour

// refundConfirmedKey is when a status read first showed the refund: the
// operation then waits for CCBill's notice to book it.
const refundConfirmedKey = "refund_confirmed_at"

// ccbillRefundAdapter refunds a subscription that is one untouched sale:
//
//   - execute: a status read first; the refund is sent only while CCBill shows
//     the one sale, never rebilled, refunded, voided or charged back. Then
//     refundTransaction, and a status read confirming the refund and cancel.
//   - verify: an answer that may have refunded (-7, a timeout, an unreadable
//     body) is decided by a status read for CCBillReadWindow, never by
//     resending. A refund CCBill still does not show raises the repair.
//   - book: CCBill's Refund notice completes the reservation (BookCCBillRefund)
//     and the operation with it; a refund it does not book within
//     CCBillNoticeWait raises the repair.
//   - resolve: an operator releases a refund CCBill shows none of, or confirms
//     one it shows, which then waits for its notice.
//
// A refusal releases the reservation and raises the repair: refund the sale
// and cancel its subscription in CCBill's admin.
type ccbillRefundAdapter struct {
	refundReservations
	Rails railresolve.Source
	// DataLinkBaseURL overrides the DataLink endpoint (test seam).
	DataLinkBaseURL string
	Log             *slog.Logger
}

func NewCCBillRefundAdapter(d *db.DB, rails railresolve.Source, clock clockwork.Clock, dataLinkBaseURL string) RefundAdapter {
	return &ccbillRefundAdapter{
		refundReservations: refundReservations{DB: d, Clock: clock},
		Rails:              rails,
		DataLinkBaseURL:    dataLinkBaseURL,
		Log:                d.Log,
	}
}

func (*ccbillRefundAdapter) Rail() string                { return string(models.RailCCBill) }
func (*ccbillRefundAdapter) KeepRelevantAfterSend() bool { return true }

func (a *ccbillRefundAdapter) BeforeFence(ctx context.Context, intent gen.BillingProviderIntent, p RefundPayload) (any, *Outcome) {
	// A refund carrying its send fence may have refunded: it is read back,
	// never resent.
	if EvidenceString(intent, refundSentKey) != "" {
		out := a.Verify(ctx, intent, p)
		return nil, &out
	}
	client, err := ccbillDataLinkForMerchant(ctx, a.Log, controls.View{DB: a.DB}.Posture(ctx, intent.MerchantID).ReadOnly(), a.Rails, a.DataLinkBaseURL)
	switch {
	case errors.Is(err, errNoDataLink):
		out := a.refuse(ctx, intent, p, "its CCBill PSP has no DataLink credentials", nil)
		return nil, &out
	case err != nil:
		out := parkedBeforeEffect("ccbill rail not armable (fail closed): " + err.Error())
		return nil, &out
	}
	switch err := client.Writable(); {
	case errors.Is(err, ccbill.ErrProviderReadOnly):
		out := parkedBeforeEffect("ccbill provider writes blocked (readonly write posture)")
		return nil, &out
	case err != nil:
		out := unprovenBeforeEffect(intent, "ccbill refund held by sandbox posture gate: "+err.Error())
		return nil, &out
	}
	status, err := client.ViewSubscriptionStatus(ctx, p.ProviderTarget)
	if err != nil {
		out := Retryable("provider read before refund failed: " + err.Error())
		return nil, &out
	}
	if why := status.SoleSale(); why != "" {
		out := a.refuse(ctx, intent, p, "CCBill subscription "+p.ProviderTarget+" is not one untouched sale ("+why+")", statusEvidence(p, status))
		return nil, &out
	}
	return client, nil
}

func (a *ccbillRefundAdapter) Send(ctx context.Context, intent gen.BillingProviderIntent, p RefundPayload, fence sendFence, prepared any) Outcome {
	if !fence.first {
		// Another claim fenced it: that claim's send is read back, not repeated.
		return a.Verify(ctx, intent, p)
	}
	client := prepared.(*ccbill.DataLinkClient)
	res, err := client.RefundTransaction(ctx, p.ProviderTarget, p.AmountCents, p.Currency)
	evidence := map[string]any{"rail_subscription_id": p.ProviderTarget, "amount": res.Amount}
	if res.Results != "" {
		evidence["results"] = res.Results
	}
	switch {
	case err == nil:
		return a.readBack(ctx, intent, p, client, evidence)
	case errors.Is(err, ccbill.ErrRefundRejected), errors.Is(err, ccbill.ErrDataLinkAuth):
		// A documented refusal: the read confirms nothing was refunded.
		evidence[refundRefusedKey] = err.Error()
		return a.readBack(ctx, intent, p, client, evidence)
	case errors.Is(err, ccbill.ErrProviderReadOnly):
		return a.unsent(ctx, intent, parkedBeforeEffect("ccbill provider writes blocked (readonly write posture)"))
	case errors.Is(err, providerposture.ErrDisarmed):
		return a.unsent(ctx, intent, unprovenBeforeEffect(intent, "ccbill refund held by sandbox posture gate: "+err.Error()))
	default:
		return AmbiguousWithEvidence("refundTransaction outcome unknown: "+err.Error(), evidence)
	}
}

// readBack decides a sent refund from CCBill's status read.
func (a *ccbillRefundAdapter) readBack(ctx context.Context, intent gen.BillingProviderIntent, p RefundPayload, client *ccbill.DataLinkClient, evidence map[string]any) Outcome {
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
		return a.refunded(ctx, p, evidence)
	}
	if refused, _ := evidence[refundRefusedKey].(string); refused != "" {
		return a.refuse(ctx, intent, p, "CCBill refused the refund ("+refused+")", evidence)
	}
	return AmbiguousWithEvidence("CCBill accepted the refund but its status does not show it yet", evidence)
}

// refunded is a refund CCBill shows: done once its notice booked it, else it
// waits for the notice from now.
func (a *ccbillRefundAdapter) refunded(ctx context.Context, p RefundPayload, evidence map[string]any) Outcome {
	if a.booked(ctx, p) {
		evidence["booked"] = true
		return Succeeded(evidence)
	}
	evidence[refundConfirmedKey] = a.Clock.Now().UTC().Format(time.RFC3339Nano)
	return AmbiguousWithEvidence("CCBill refunded subscription "+p.ProviderTarget+"; its Refund notice books it", evidence)
}

// booked reports the reservation completed: CCBill's notice booked the refund.
func (a *ccbillRefundAdapter) booked(ctx context.Context, p RefundPayload) bool {
	reservation, err := a.payments().GetByID(ctx, p.ReservationID)
	return err == nil && reservation.Status == payments.PaymentStatusSucceededValue
}

// Verify settles a refund its notice booked; waits for the notice of one
// CCBill shows, raising the repair past CCBillNoticeWait; and reads CCBill
// for one it has not shown, within CCBillReadWindow of its send. One CCBill
// does not show after an answer that may have carried it out stays
// unresolved, its repair raised, and is never resent.
func (a *ccbillRefundAdapter) Verify(ctx context.Context, intent gen.BillingProviderIntent, p RefundPayload) Outcome {
	if a.booked(ctx, p) {
		return Succeeded(map[string]any{"rail_subscription_id": p.ProviderTarget, "booked": true})
	}
	now := a.Clock.Now()
	if confirmed, ok := evidenceTime(intent, refundConfirmedKey); ok {
		reason := "CCBill refunded subscription " + p.ProviderTarget + " at " + confirmed.UTC().Format(time.RFC3339) + "; its Refund notice books it"
		if now.Sub(confirmed) >= CCBillNoticeWait {
			reason = "CCBill shows the refund of subscription " + p.ProviderTarget + ", but no Refund notice has booked it since " + confirmed.UTC().Format(time.RFC3339)
			a.raiseUnbooked(ctx, intent, p, confirmed)
		}
		return Ambiguous(reason)
	}
	sent, wasSent := evidenceTime(intent, refundSentKey)
	if wasSent && now.Sub(sent) > CCBillReadWindow {
		return Ambiguous("CCBill showed no refund of subscription " + p.ProviderTarget + " in the " + CCBillReadWindow.String() + " after its send: it waits on CCBill's Refund notice or an operator (openrails intents resolve)")
	}
	client, err := ccbillDataLinkForMerchant(ctx, a.Log, true, a.Rails, a.DataLinkBaseURL)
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
		return a.refunded(ctx, p, evidence)
	case refused != "":
		return a.refuse(ctx, intent, p, "CCBill refused the refund ("+refused+")", evidence)
	case !wasSent:
		return Retryable("refund never sent; CCBill shows none")
	}
	reason := "CCBill shows no refund of subscription " + p.ProviderTarget + " after an answer that may have carried it out; it is not sent again"
	a.raiseRepair(ctx, intent, p, reason)
	return Ambiguous(reason)
}

// Resolve closes a refund its verifier cannot: a release needs CCBill's status
// read to show no refund of the subscription, and frees its reservation; a
// confirmation needs the read to show one, and the operation then waits for
// CCBill's notice to book it. It never sends the refund again.
func (a *ccbillRefundAdapter) Resolve(ctx context.Context, intent gen.BillingProviderIntent, p RefundPayload, resolution Resolution) (Outcome, error) {
	if a.booked(ctx, p) {
		return Succeeded(map[string]any{"rail_subscription_id": p.ProviderTarget, "booked": true}), nil
	}
	client, err := ccbillDataLinkForMerchant(ctx, a.Log, true, a.Rails, a.DataLinkBaseURL)
	if err != nil {
		return Outcome{}, RejectResolution("ccbill rail not armable: %v", err)
	}
	status, err := client.ViewSubscriptionStatus(ctx, p.ProviderTarget)
	if err != nil {
		return Outcome{}, RejectResolution("read CCBill subscription %s: %v", p.ProviderTarget, err)
	}
	refunds, counted := status.Count(ccbill.StatusRefunds)
	evidence := statusEvidence(p, status)
	evidence["operator_resolution"] = OperatorResolutionRecord(ctx)
	if resolution.NotExecuted {
		if !counted || refunds > 0 {
			return Outcome{}, RejectResolution("CCBill shows %d refunds of subscription %s (read %v): its Refund notice books this one", refunds, p.ProviderTarget, counted)
		}
		return a.terminally(ctx, intent, p, "operator attested release; CCBill shows no refund of subscription "+p.ProviderTarget, evidence), nil
	}
	if refunded, err := status.Refunded(); err != nil || !refunded {
		return Outcome{}, RejectResolution("CCBill shows no refund of subscription %s", p.ProviderTarget)
	}
	evidence["provider_reference"] = resolution.ProviderReference
	return a.refunded(ctx, p, evidence), nil
}

// refuse releases the reservation of a refund not carried out and raises the
// repair that asks for it at CCBill.
func (a *ccbillRefundAdapter) refuse(ctx context.Context, intent gen.BillingProviderIntent, p RefundPayload, why string, evidence map[string]any) Outcome {
	a.raiseRepair(ctx, intent, p, why)
	return a.terminally(ctx, intent, p, "ccbill refund not carried out: "+why, evidence)
}

// raiseRepair raises the ledger.unbooked item of a CCBill sale OpenRails
// could not refund: the merchant refunds and cancels it in CCBill's admin, and
// CCBill's Refund notice books it.
func (a *ccbillRefundAdapter) raiseRepair(ctx context.Context, intent gen.BillingProviderIntent, p RefundPayload, why string) {
	a.recordRepair(ctx, intent, p, func(original *models.Payment) incidents.LedgerRepair {
		return ccbillRefundRepair(intent.ID, original, p.ProviderTarget, why,
			fmt.Sprintf("OpenRails could not refund CCBill sale %s (payment %s) through DataLink: %s. Refund transaction %s and cancel subscription %s in CCBill's admin unless CCBill already shows its refund; CCBill's Refund notice books it.",
				original.TransactionID, billing.PaymentID(original.ID), why, original.TransactionID, p.ProviderTarget))
	})
}

// raiseUnbooked raises the repair of a refund CCBill shows that no notice
// booked: CCBill is to send it.
func (a *ccbillRefundAdapter) raiseUnbooked(ctx context.Context, intent gen.BillingProviderIntent, p RefundPayload, confirmed time.Time) {
	why := "no Refund notice has booked it since " + confirmed.UTC().Format(time.RFC3339)
	a.recordRepair(ctx, intent, p, func(original *models.Payment) incidents.LedgerRepair {
		return ccbillRefundRepair(intent.ID, original, p.ProviderTarget, why,
			fmt.Sprintf("CCBill refunded sale %s (payment %s) of subscription %s, but %s. Check that CCBill's webhook sends Refund events and redeliver this one from CCBill's admin; its notice books the refund.",
				original.TransactionID, billing.PaymentID(original.ID), p.ProviderTarget, why))
	})
}

func (a *ccbillRefundAdapter) recordRepair(ctx context.Context, intent gen.BillingProviderIntent, p RefundPayload, repair func(*models.Payment) incidents.LedgerRepair) {
	wctx, cancel := LedgerWriteContext(ctx)
	defer cancel()
	original, err := a.payments().GetByID(wctx, p.OriginalPaymentID)
	if err != nil {
		a.DB.Log.ErrorContext(ctx, "ccbill refund: could not load the charge to raise its repair", logx.Err(err), "operation_id", intent.ID)
		return
	}
	if err := incidents.RecordLedgerRepair(wctx, a.DB, a.Clock.Now(), repair(original)); err != nil {
		a.DB.Log.ErrorContext(ctx, "ccbill refund: could not raise its repair", logx.Err(err), "operation_id", intent.ID)
	}
}

// ccbillRefundRepair is the repair of a CCBill sale OpenRails did not refund
// or book: one item per sale.
func ccbillRefundRepair(operation uuid.UUID, original *models.Payment, subscription, why, action string) incidents.LedgerRepair {
	return incidents.LedgerRepair{
		Provider: string(models.RailCCBill), Operation: TypeRefund, TransactionID: original.TransactionID,
		CustomerID: original.CustomerID.String(), IdempotencyKey: ccbillRefundRepairKey(original.TransactionID),
		OriginalPaymentID: &original.ID, Err: errors.New(why), Action: action,
		Metadata: map[string]any{"rail_subscription_id": subscription, "operation_id": billing.ProviderIntentID(operation).String()},
	}
}

func ccbillRefundRepairKey(transaction string) string { return "ccbill_refund:" + transaction }

// ClearCCBillRefundRepair clears, in d's transaction, the repair of a CCBill
// sale once a refund of it is booked.
func ClearCCBillRefundRepair(ctx context.Context, d *db.DB, original *models.Payment) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	_, err = incidents.Clear(ctx, d.Gen(ctx), mid.UUID(), incidents.LedgerUnbooked, ccbillRefundRepairKey(original.TransactionID))
	return err
}

// evidenceTime is an instant the operation recorded under key.
func evidenceTime(intent gen.BillingProviderIntent, key string) (time.Time, bool) {
	at, err := time.Parse(time.RFC3339Nano, EvidenceString(intent, key))
	return at, err == nil
}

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
// transaction, as the refund a CCBill refund operation reserved for amount:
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
			IntentType: TypeRefund, ReservationID: r.ID.String()})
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
		return true, ClearCCBillRefundRepair(ctx, d, original)
	}
	return false, nil
}

// BookCCBillRefundOfSubscription is BookCCBillRefund for a notice naming no
// recorded charge (CCBill may name the refund, not the sale): the refund an
// operation reserved on subscription for amount in currency books it.
func BookCCBillRefundOfSubscription(ctx context.Context, d *db.DB, clock clockwork.Clock, subscription, currency, refundID string, amount int64) (bool, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return false, err
	}
	operations, err := d.Gen(ctx).ListCCBillRefundsOfSubscription(ctx, gen.ListCCBillRefundsOfSubscriptionParams{MerchantID: mid.UUID(), Subscription: subscription})
	if err != nil {
		return false, err
	}
	svc := payments.NewPaymentService(d, clock)
	for _, operation := range operations {
		p, err := DecodeRefundPayload(operation)
		if err != nil || p.Currency != currency {
			continue
		}
		original, err := svc.GetByID(ctx, p.OriginalPaymentID)
		if err != nil {
			return false, err
		}
		if booked, err := BookCCBillRefund(ctx, d, clock, original, refundID, amount); err != nil || booked {
			return booked, err
		}
	}
	return false, nil
}
