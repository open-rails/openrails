package ccbill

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
	ccbillint "github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/providerposture"
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// refundRefusedKey keeps CCBill's definite refusal of a sent refund for the
// read that confirms it moved nothing.
const refundRefusedKey = "refund_refused"

// refundConfirmedKey is when a status read first showed the refund: the
// operation then waits for CCBill's notice to book it.
const refundConfirmedKey = "refund_confirmed_at"

// ccbillRefundAdapter refunds a subscription that is one untouched sale:
//
//   - execute: a status read first; the refund is sent only while CCBill shows
//     the one sale, never rebilled, refunded, voided or charged back. Then
//     refundTransaction, and a status read confirming the refund and cancel.
//   - verify: an answer that may have refunded (-7, a timeout, an unreadable
//     body) is decided by a status read for intents.CCBillReadWindow, never by
//     resending. A refund CCBill still does not show raises the repair.
//   - book: CCBill's Refund notice completes the reservation (BookCCBillRefund)
//     and the operation with it; a refund it does not book within
//     intents.CCBillNoticeWait raises the repair.
//   - resolve: an operator releases a refund CCBill shows none of, or confirms
//     one it shows, which then waits for its notice.
//
// A refusal releases the reservation and raises the repair: refund the sale
// and cancel its subscription in CCBill's admin.
type ccbillRefundAdapter struct {
	intents.RefundReservations
	Rails railresolve.Source
	// DataLinkBaseURL overrides the DataLink endpoint (test seam).
	DataLinkBaseURL string
	// Pacing shares DataLink lockout/slot state across replicas.
	Pacing ccbillint.Pacing
	Log    *slog.Logger
}

func NewCCBillRefundAdapter(d *db.DB, rails railresolve.Source, clock clockwork.Clock, dataLinkBaseURL string, pacing ccbillint.Pacing) intents.RefundAdapter {
	return &ccbillRefundAdapter{
		RefundReservations: intents.RefundReservations{DB: d, Clock: clock},
		Rails:              rails,
		DataLinkBaseURL:    dataLinkBaseURL,
		Pacing:             pacing,
		Log:                d.Log,
	}
}

func (*ccbillRefundAdapter) Rail() string                { return string(models.RailCCBill) }
func (*ccbillRefundAdapter) KeepRelevantAfterSend() bool { return true }

type preparedCCBillRefund struct {
	client     *ccbillint.DataLinkClient
	subaccount string
}

func (a *ccbillRefundAdapter) preferredSubaccount(ctx context.Context, intent gen.BillingAction, p intents.RefundPayload) (string, uuid.UUID) {
	var subID uuid.UUID
	if intent.SubscriptionID != nil {
		subID = *intent.SubscriptionID
	}
	if a.DB != nil && p.OriginalPaymentID != uuid.Nil {
		if orig, err := a.Payments().GetByID(ctx, p.OriginalPaymentID); err == nil && orig != nil {
			if subID == uuid.Nil && orig.SubscriptionID != nil {
				subID = *orig.SubscriptionID
			}
			if subacc, _ := payments.MetadataOf(orig)[ccbillint.SaleSubaccountKey].(string); strings.TrimSpace(subacc) != "" {
				return strings.TrimSpace(subacc), subID
			}
		}
	}
	if a.DB != nil && subID != uuid.Nil {
		if sub, err := subscriptions.NewSubscriptionRepo(a.DB).GetByID(ctx, subID); err == nil && sub != nil {
			return sub.CCBillSubacc(), subID
		}
	}
	if a.DB != nil && intent.PspID != nil && strings.TrimSpace(p.ProviderTarget) != "" {
		if row, err := a.DB.Gen(ctx).GetSubscriptionByPSPSubID(ctx, gen.GetSubscriptionByPSPSubIDParams{
			MerchantID: intent.MerchantID, PspID: *intent.PspID, Rail: string(models.RailCCBill), RailSubscriptionID: strings.TrimSpace(p.ProviderTarget),
		}); err == nil {
			if sub, err := models.SubscriptionFromGen(row); err == nil {
				return sub.CCBillSubacc(), sub.ID
			}
		}
	}
	return "", subID
}

func (a *ccbillRefundAdapter) viewStatus(ctx context.Context, client *ccbillint.DataLinkClient, intent gen.BillingAction, p intents.RefundPayload) (ccbillint.SubscriptionStatusResult, string, error) {
	preferred, subID := a.preferredSubaccount(ctx, intent, p)
	status, resolved, err := client.ViewSubscriptionStatusWithSubaccount(ctx, p.ProviderTarget, preferred)
	if err != nil {
		return status, "", err
	}
	if resolved != "" && resolved != preferred && a.DB != nil && subID != uuid.Nil {
		_, _ = subscriptionlog.SetCCBillSubacc(ctx, a.DB.Gen(ctx), gen.SetSubscriptionCCBillSubaccParams{
			MerchantID: intent.MerchantID,
			ID:         subID,
			Subacc:     resolved,
			Now:        a.Clock.Now(),
		})
	}
	return status, resolved, nil
}

func (a *ccbillRefundAdapter) BeforeFence(ctx context.Context, intent gen.BillingAction, p intents.RefundPayload) (any, *intents.Outcome) {
	// A refund carrying its send fence may have refunded: it is read back,
	// never resent.
	if intents.EvidenceString(intent, intents.RefundSentKey) != "" {
		out := a.Verify(ctx, intent, p)
		return nil, &out
	}
	client, err := dataLinkForMerchant(ctx, a.Log, controls.View{DB: a.DB}.Posture(ctx, intent.MerchantID).ReadOnly(), a.Rails, a.DataLinkBaseURL, a.Pacing)
	switch {
	case errors.Is(err, errNoDataLink):
		out := a.refuse(ctx, intent, p, "its CCBill PSP has no DataLink credentials", nil)
		return nil, &out
	case err != nil:
		out := intents.ParkedBeforeEffect("ccbill rail not armable (fail closed): " + err.Error())
		return nil, &out
	}
	switch err := client.Writable(); {
	case errors.Is(err, ccbillint.ErrProviderReadOnly):
		out := intents.ParkedBeforeEffect("ccbill provider writes blocked (readonly write posture)")
		return nil, &out
	case err != nil:
		out := intents.UnprovenBeforeEffect(intent, "ccbill refund held by sandbox posture gate: "+err.Error())
		return nil, &out
	}
	status, resolvedSubacc, err := a.viewStatus(ctx, client, intent, p)
	if err != nil {
		out := intents.Retryable("provider read before refund failed: " + err.Error())
		return nil, &out
	}
	if why := status.SoleSale(); why != "" {
		out := a.refuse(ctx, intent, p, "CCBill subscription "+p.ProviderTarget+" is not one untouched sale ("+why+")", statusEvidence(p, status))
		return nil, &out
	}
	return preparedCCBillRefund{client: client, subaccount: resolvedSubacc}, nil
}

func (a *ccbillRefundAdapter) Send(ctx context.Context, intent gen.BillingAction, p intents.RefundPayload, fence intents.SendFence, prepared any) intents.Outcome {
	if !fence.First {
		// Another claim fenced it: that claim's send is read back, not repeated.
		return a.Verify(ctx, intent, p)
	}
	prep := prepared.(preparedCCBillRefund)
	client := prep.client
	res, err := client.RefundTransactionForSubaccount(ctx, p.ProviderTarget, prep.subaccount, p.AmountCents, p.Currency)
	evidence := map[string]any{"rail_subscription_id": p.ProviderTarget, "amount": res.Amount}
	if res.Results != "" {
		evidence["results"] = res.Results
	}
	switch {
	case err == nil:
		return a.readBack(ctx, intent, p, client, prep.subaccount, evidence)
	case errors.Is(err, ccbillint.ErrRefundRejected), errors.Is(err, ccbillint.ErrDataLinkAuth):
		// A documented refusal: the read confirms nothing was refunded.
		evidence[refundRefusedKey] = err.Error()
		return a.readBack(ctx, intent, p, client, prep.subaccount, evidence)
	case errors.Is(err, ccbillint.ErrProviderReadOnly):
		return a.Unsent(ctx, intent, intents.ParkedBeforeEffect("ccbill provider writes blocked (readonly write posture)"))
	case errors.Is(err, providerposture.ErrDisarmed):
		return a.Unsent(ctx, intent, intents.UnprovenBeforeEffect(intent, "ccbill refund held by sandbox posture gate: "+err.Error()))
	default:
		return intents.AmbiguousWithEvidence("refundTransaction outcome unknown: "+err.Error(), evidence)
	}
}

// readBack decides a sent refund from CCBill's status read.
func (a *ccbillRefundAdapter) readBack(ctx context.Context, intent gen.BillingAction, p intents.RefundPayload, client *ccbillint.DataLinkClient, subacc string, evidence map[string]any) intents.Outcome {
	status, _, err := client.ViewSubscriptionStatusWithSubaccount(ctx, p.ProviderTarget, subacc)
	if err != nil {
		return intents.AmbiguousWithEvidence("refund sent; its status read failed: "+err.Error(), evidence)
	}
	refunded, err := status.Refunded()
	switch {
	case err != nil:
		return intents.AmbiguousWithEvidence("refund sent; its status read is undecidable: "+err.Error(), evidence)
	case refunded:
		for k, v := range statusEvidence(p, status) {
			evidence[k] = v
		}
		return a.refunded(ctx, p, evidence)
	}
	if refused, _ := evidence[refundRefusedKey].(string); refused != "" {
		return a.refuse(ctx, intent, p, "CCBill refused the refund ("+refused+")", evidence)
	}
	return intents.AmbiguousWithEvidence("CCBill accepted the refund but its status does not show it yet", evidence)
}

// refunded is a refund CCBill shows: done once its notice booked it, else it
// waits for the notice from now.
func (a *ccbillRefundAdapter) refunded(ctx context.Context, p intents.RefundPayload, evidence map[string]any) intents.Outcome {
	if a.booked(ctx, p) {
		evidence["booked"] = true
		return intents.Succeeded(evidence)
	}
	evidence[refundConfirmedKey] = a.Clock.Now().UTC().Format(time.RFC3339Nano)
	return intents.AmbiguousWithEvidence("CCBill refunded subscription "+p.ProviderTarget+"; its Refund notice books it", evidence)
}

// booked reports the reservation completed: CCBill's notice booked the refund.
func (a *ccbillRefundAdapter) booked(ctx context.Context, p intents.RefundPayload) bool {
	reservation, err := a.Payments().GetByID(ctx, p.ReservationID)
	return err == nil && payments.StatusOf(reservation) == payments.PaymentStatusSucceededValue
}

// Verify settles a refund its notice booked; waits for the notice of one
// CCBill shows, raising the repair past intents.CCBillNoticeWait; and reads CCBill
// for one it has not shown, within intents.CCBillReadWindow of its send. One CCBill
// does not show after an answer that may have carried it out stays
// unresolved, its repair raised, and is never resent.
func (a *ccbillRefundAdapter) Verify(ctx context.Context, intent gen.BillingAction, p intents.RefundPayload) intents.Outcome {
	if a.booked(ctx, p) {
		return intents.Succeeded(map[string]any{"rail_subscription_id": p.ProviderTarget, "booked": true})
	}
	now := a.Clock.Now()
	if confirmed, ok := intents.EvidenceTime(intent, refundConfirmedKey); ok {
		reason := "CCBill refunded subscription " + p.ProviderTarget + " at " + confirmed.UTC().Format(time.RFC3339) + "; its Refund notice books it"
		if now.Sub(confirmed) >= intents.CCBillNoticeWait {
			reason = "CCBill shows the refund of subscription " + p.ProviderTarget + ", but no Refund notice has booked it since " + confirmed.UTC().Format(time.RFC3339)
			a.raiseUnbooked(ctx, intent, p, confirmed)
		}
		return intents.Ambiguous(reason)
	}
	sent, wasSent := intents.EvidenceTime(intent, intents.RefundSentKey)
	if wasSent && now.Sub(sent) > intents.CCBillReadWindow {
		return intents.Ambiguous("CCBill showed no refund of subscription " + p.ProviderTarget + " in the " + intents.CCBillReadWindow.String() + " after its send: it waits on CCBill's Refund notice or an operator (openrails intents resolve)")
	}
	client, err := dataLinkForMerchant(ctx, a.Log, true, a.Rails, a.DataLinkBaseURL, a.Pacing)
	if err != nil {
		return intents.Ambiguous("ccbill rail not armable; cannot verify: " + err.Error())
	}
	status, _, err := a.viewStatus(ctx, client, intent, p)
	if err != nil {
		return intents.Ambiguous("provider read failed: " + err.Error())
	}
	refunded, err := status.Refunded()
	if err != nil {
		return intents.Ambiguous("provider read undecidable: " + err.Error())
	}
	evidence := statusEvidence(p, status)
	evidence["via_verifier"] = true
	switch refused := intents.EvidenceString(intent, refundRefusedKey); {
	case refunded:
		return a.refunded(ctx, p, evidence)
	case refused != "":
		return a.refuse(ctx, intent, p, "CCBill refused the refund ("+refused+")", evidence)
	case !wasSent:
		return intents.Retryable("refund never sent; CCBill shows none")
	}
	reason := "CCBill shows no refund of subscription " + p.ProviderTarget + " after an answer that may have carried it out; it is not sent again"
	a.raiseRepair(ctx, intent, p, reason)
	return intents.Ambiguous(reason)
}

// Resolve closes a refund its verifier cannot: a release needs CCBill's status
// read to show no refund of the subscription, and frees its reservation; a
// confirmation needs the read to show one, and the operation then waits for
// CCBill's notice to book it. It never sends the refund again.
func (a *ccbillRefundAdapter) Resolve(ctx context.Context, intent gen.BillingAction, p intents.RefundPayload, resolution intents.Resolution) (intents.Outcome, error) {
	if a.booked(ctx, p) {
		return intents.Succeeded(map[string]any{"rail_subscription_id": p.ProviderTarget, "booked": true}), nil
	}
	client, err := dataLinkForMerchant(ctx, a.Log, true, a.Rails, a.DataLinkBaseURL, a.Pacing)
	if err != nil {
		return intents.Outcome{}, intents.RejectResolution("ccbill rail not armable: %v", err)
	}
	status, _, err := a.viewStatus(ctx, client, intent, p)
	if err != nil {
		return intents.Outcome{}, intents.RejectResolution("read CCBill subscription %s: %v", p.ProviderTarget, err)
	}
	refunds, counted := status.Count(ccbillint.StatusRefunds)
	evidence := statusEvidence(p, status)
	evidence["operator_resolution"] = intents.OperatorResolutionRecord(ctx)
	if resolution.NotExecuted {
		if !counted || refunds > 0 {
			return intents.Outcome{}, intents.RejectResolution("CCBill shows %d refunds of subscription %s (read %v): its Refund notice books this one", refunds, p.ProviderTarget, counted)
		}
		return a.Terminally(ctx, intent, p, "operator attested release; CCBill shows no refund of subscription "+p.ProviderTarget, evidence), nil
	}
	if refunded, err := status.Refunded(); err != nil || !refunded {
		return intents.Outcome{}, intents.RejectResolution("CCBill shows no refund of subscription %s", p.ProviderTarget)
	}
	evidence["provider_reference"] = resolution.ProviderReference
	return a.refunded(ctx, p, evidence), nil
}

// refuse releases the reservation of a refund not carried out and raises the
// repair that asks for it at CCBill.
func (a *ccbillRefundAdapter) refuse(ctx context.Context, intent gen.BillingAction, p intents.RefundPayload, why string, evidence map[string]any) intents.Outcome {
	a.raiseRepair(ctx, intent, p, why)
	return a.Terminally(ctx, intent, p, "ccbill refund not carried out: "+why, evidence)
}

// raiseRepair raises the ledger.unbooked item of a CCBill sale OpenRails
// could not refund: the merchant refunds and cancels it in CCBill's admin, and
// CCBill's Refund notice books it.
func (a *ccbillRefundAdapter) raiseRepair(ctx context.Context, intent gen.BillingAction, p intents.RefundPayload, why string) {
	a.recordRepair(ctx, intent, p, func(original *gen.BillingPayment) incidents.LedgerRepair {
		return ccbillRefundRepair(intent.ID, original, p.ProviderTarget, why,
			fmt.Sprintf("OpenRails could not refund CCBill sale %s (payment %s) through DataLink: %s. Refund transaction %s and cancel subscription %s in CCBill's admin unless CCBill already shows its refund; CCBill's Refund notice books it.",
				original.TransactionID, billing.PaymentID(original.ID), why, original.TransactionID, p.ProviderTarget))
	})
}

// raiseUnbooked raises the repair of a refund CCBill shows that no notice
// booked: CCBill is to send it.
func (a *ccbillRefundAdapter) raiseUnbooked(ctx context.Context, intent gen.BillingAction, p intents.RefundPayload, confirmed time.Time) {
	why := "no Refund notice has booked it since " + confirmed.UTC().Format(time.RFC3339)
	a.recordRepair(ctx, intent, p, func(original *gen.BillingPayment) incidents.LedgerRepair {
		return ccbillRefundRepair(intent.ID, original, p.ProviderTarget, why,
			fmt.Sprintf("CCBill refunded sale %s (payment %s) of subscription %s, but %s. Check that CCBill's webhook sends Refund events and redeliver this one from CCBill's admin; its notice books the refund.",
				original.TransactionID, billing.PaymentID(original.ID), p.ProviderTarget, why))
	})
}

func (a *ccbillRefundAdapter) recordRepair(ctx context.Context, intent gen.BillingAction, p intents.RefundPayload, repair func(*gen.BillingPayment) incidents.LedgerRepair) {
	wctx, cancel := intents.LedgerWriteContext(ctx)
	defer cancel()
	original, err := a.Payments().GetByID(wctx, p.OriginalPaymentID)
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
func ccbillRefundRepair(operation uuid.UUID, original *gen.BillingPayment, subscription, why, action string) incidents.LedgerRepair {
	return incidents.LedgerRepair{
		Provider: string(models.RailCCBill), Operation: intents.TypeRefund, TransactionID: original.TransactionID,
		CustomerID: original.CustomerID.String(), IdempotencyKey: ccbillRefundRepairKey(original.TransactionID),
		OriginalPaymentID: &original.ID, Err: errors.New(why), Action: action,
		Metadata: map[string]any{"rail_subscription_id": subscription, "operation_id": billing.ProviderOperationID(operation).String()},
	}
}

func ccbillRefundRepairKey(transaction string) string { return "ccbill_refund:" + transaction }

// ClearCCBillRefundRepair clears, in d's transaction, the repair of a CCBill
// sale once a refund of it is booked.
func ClearCCBillRefundRepair(ctx context.Context, d *db.DB, original *gen.BillingPayment) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	_, err = incidents.Clear(ctx, d.Gen(ctx), mid.UUID(), incidents.LedgerUnbooked, ccbillRefundRepairKey(original.TransactionID))
	return err
}

// statusEvidence is what a status read showed of the refunded subscription.
func statusEvidence(p intents.RefundPayload, status ccbillint.SubscriptionStatusResult) map[string]any {
	ev := map[string]any{"rail_subscription_id": p.ProviderTarget, "raw_status": status.RawStatus}
	for _, field := range []string{ccbillint.StatusRebills, ccbillint.StatusRefunds, ccbillint.StatusVoids, ccbillint.StatusChargebacks} {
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
func BookCCBillRefund(ctx context.Context, d *db.DB, clock clockwork.Clock, original *gen.BillingPayment, refundID string, amount int64) (bool, error) {
	if d == nil || d.Pool() != nil {
		return false, errors.New("a CCBill refund is booked in its notice's transaction")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return false, err
	}
	if _, err := d.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: original.CustomerID}); err != nil {
		return false, err
	}
	reversals, err := payments.NewPaymentService(d, clock).ListReversals(ctx, original.ID)
	if err != nil {
		return false, err
	}
	for i := range reversals {
		r := &reversals[i]
		if models.DerefStr(r.ReversalKind) != payments.ReversalRefund || payments.StatusOf(r) != payments.PaymentStatusPendingValue || r.Amount != -amount {
			continue
		}
		intent, err := d.Gen(ctx).GetRefundIntentByReservation(ctx, gen.GetRefundIntentByReservationParams{MerchantID: mid.UUID(), PaymentID: original.ID,
			IntentType: intents.TypeRefund, ReservationID: r.ID.String()})
		if db.IsNotFound(err) {
			continue
		}
		if err != nil {
			return false, err
		}
		p, err := intents.DecodeRefundPayload(intent)
		if err != nil {
			return false, err
		}
		if err := (intents.RefundReservations{DB: d, Clock: clock}).Finalize(ctx, intent, p, refundID); err != nil {
			return false, err
		}
		return true, ClearCCBillRefundRepair(ctx, d, original)
	}
	return false, nil
}

// BookCCBillRefundOfSubscription is BookCCBillRefund for a notice naming no
// recorded charge (CCBill may name the refund, not the sale): the refund an
// operation reserved on subscription for amount in currency books it.
func BookCCBillRefundOfSubscription(ctx context.Context, d *db.DB, clock clockwork.Clock, o ccbillReversalObservation, refundID string) (bool, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return false, err
	}
	psp, err := db.RequirePSPID(ctx)
	if err != nil {
		return false, err
	}
	operations, err := d.Gen(ctx).ListCCBillRefundsOfSubscription(ctx, gen.ListCCBillRefundsOfSubscriptionParams{MerchantID: mid.UUID(), Subscription: o.subscription})
	if err != nil {
		return false, err
	}
	svc := payments.NewPaymentService(d, clock)
	for _, operation := range operations {
		if operation.PspID == nil || *operation.PspID != psp {
			continue
		}
		p, err := intents.DecodeRefundPayload(operation)
		if err != nil || p.Currency != o.currency {
			continue
		}
		original, err := svc.GetByID(ctx, p.OriginalPaymentID)
		if err != nil {
			return false, err
		}
		if subaccount, _ := payments.MetadataOf(original)[ccbillint.SaleSubaccountKey].(string); subaccount != "" && subaccount != o.subaccount {
			continue
		}
		if booked, err := BookCCBillRefund(ctx, d, clock, original, refundID, o.amount); err != nil || booked {
			return booked, err
		}
	}
	return false, nil
}
