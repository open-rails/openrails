package ccbill

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/open-rails/openrails/internal/disputerules"
	"github.com/open-rails/openrails/internal/modules/disputes"

	"github.com/open-rails/openrails/internal/incidents"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/subscriptionlog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	ccbillint "github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

func (s *CCBillWebhookService) handleRefund(ctx context.Context) error {
	s.Log.InfoContext(ctx, "Processing CCBill refund notification", "eventType", s.Data.EventType)

	var data CCBillRefundEvent
	if err := json.Unmarshal(s.Data.EventBody, &data); err != nil {
		return err
	}

	pSubscriptionID := data.SubscriptionID
	refundAmountStr := data.Amount
	refundTransactionID := data.TransactionID
	refundReason := data.Reason
	currency, err := requireCCBillCurrency(data.CurrencyCode, "currencyCode")
	if err != nil {
		return err
	}
	refundAmountCents, err := parseCCBillPositiveAmountCents(currency, refundAmountStr, "refund amount", "amount")
	if err != nil {
		return err
	}
	reversalID, identified := ccbillRefundID(&data)
	amount, err := moneyutil.RailMinorToNative(currency, refundAmountCents)
	if err != nil {
		return err
	}
	o := ccbillNoticeReversal(payments.ReversalRefund, data.ClientSubacc, pSubscriptionID, data.Timestamp, currency, amount, refundAmountCents)
	bookingID := reversalID
	if o.hasDataLinkIdentity() {
		// The same receipt can close a reservation or arrive in the export.
		bookingID = o.receiptID()
	}

	unknown := false
	unknownCharge := false
	canonicalRefundRef := ccbillint.TransactionID(refundTransactionID)
	if err := s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := s.DB.NewWithPgxTx(tx)
		svc := payments.NewPaymentService(txdb, s.Clock)
		// A sale held for refund opened a subscription OpenRails never took:
		// its payment names it instead (ccbillint.SaleSubscriptionKey).
		sub, err := lockCCBillSubscription(ctx, txdb, pSubscriptionID)
		if err != nil && !db.IsNotFound(err) {
			return fmt.Errorf("lock refunded CCBill subscription: %w", err)
		}
		existing, err := svc.GetByPSPTransactionID(ctx, models.RailCCBill, reversalID)
		var original *gen.BillingPayment
		if identified && err == nil && existing.RefundedPaymentID != nil {
			original, err = svc.GetByID(ctx, *existing.RefundedPaymentID)
		} else if canonicalRefundRef != "" && (!identified || db.IsNotFound(err)) {
			original, err = svc.GetByPSPTransactionID(ctx, models.RailCCBill, canonicalRefundRef)
		}
		if err != nil && !db.IsNotFound(err) {
			return err
		}
		if db.IsNotFound(err) {
			original = nil
		}
		if identified && original == nil && (sub == nil || sub.CCBillSubacc() == "" || sub.CCBillSubacc() == o.subaccount) {
			// CCBill may name the refund rather than the sale: the refund an
			// operation sent on the subscription for this amount books it.
			if booked, err := BookCCBillRefundOfSubscription(ctx, txdb, s.Clock, o, bookingID); err != nil || booked {
				if err == nil && sub != nil {
					return o.clear(ctx, txdb, sub)
				}
				return err
			}
		}
		held := original != nil && original.SubscriptionID == nil && ccbillint.TransactionID(saleSubscription(original)) == ccbillint.TransactionID(pSubscriptionID)
		if sub == nil && !held {
			unknown = true
			return nil
		}
		unbooked := func(original *uuid.UUID, reason error) error {
			repair := incidents.LedgerRepair{
				Provider: "ccbill", Operation: "refund_reversal", TransactionID: refundTransactionID, OriginalPaymentID: original, Err: reason,
				Metadata: map[string]any{"rail_subscription_id": pSubscriptionID, "refund_amount_cents": refundAmountCents, "refund_reason": refundReason, "refund_timestamp": data.Timestamp},
			}
			if sub != nil {
				repair.CustomerID, repair.SubscriptionID = sub.CustomerID.String(), &sub.ID
			}
			if identified {
				repair.IdempotencyKey = "ccbill:" + db.PSPIDFromContext(ctx).String() + ":" + reversalID
			}
			return incidents.RecordLedgerRepair(ctx, txdb, s.now(), repair)
		}
		if !identified || o.at.IsZero() {
			return unbooked(nil, fmt.Errorf("CCBill refund has no timestamp to tell it from another refund of the transaction"))
		}
		if original == nil {
			if canonicalRefundRef != "" {
				unknownCharge = true
				return nil
			}
			// The notice does not prove which paid period was refunded. Never
			// substitute the latest charge: it may fund unrelated newer access.
			return unbooked(nil, fmt.Errorf("CCBill refund does not identify a recorded original payment"))
		}
		if (!held && !o.matchesCharge(sub, original)) || !payments.IsCharge(original) || original.Currency != currency {
			return unbooked(&original.ID, errCCBillReversalConflict)
		}
		if held {
			if subacc, _ := payments.MetadataOf(original)[ccbillint.SaleSubaccountKey].(string); subacc != "" && subacc != o.subaccount {
				return unbooked(&original.ID, errCCBillReversalConflict)
			}
		}
		if !held {
			receipts, err := o.receipts(ctx, txdb, sub)
			if err != nil {
				return err
			}
			matches := 0
			for _, receipt := range receipts {
				if receipt.RefundedPaymentID != nil && *receipt.RefundedPaymentID == original.ID {
					matches++
				} else if receipt.TransactionID == o.receiptID() || payments.MetadataOf(&receipt)["source"] == "ccbill_datalink_history" {
					return unbooked(&original.ID, errCCBillReversalConflict)
				}
			}
			if matches > 1 {
				return unbooked(&original.ID, errCCBillReversalConflict)
			}
			if matches == 1 {
				if len(receipts) == 1 {
					if err := o.clear(ctx, txdb, sub); err != nil {
						return err
					}
				}
				return ClearCCBillRefundRepair(ctx, txdb, original)
			}
		}
		// The refund OpenRails sent through DataLink is booked here, once.
		if booked, err := BookCCBillRefund(ctx, txdb, s.Clock, original, bookingID, amount); err != nil || booked {
			if err == nil && sub != nil {
				return o.clear(ctx, txdb, sub)
			}
			return err
		}
		metadata := map[string]any{ccbillint.SaleSubaccountKey: o.subaccount}
		if o.hasDataLinkIdentity() {
			metadata["ccbill_datalink_receipt"] = o.receiptID()
		}
		_, err = svc.RecordObservedRefund(ctx, original.ID, reversalID, amount, payments.ReversalRefund, o.at, metadata)
		if errors.Is(err, payments.ErrRefundExceedsPayment) || errors.Is(err, payments.ErrMovementMismatch) {
			return unbooked(&original.ID, err)
		}
		if err != nil {
			return err
		}
		if sub != nil {
			if err := o.clear(ctx, txdb, sub); err != nil {
				return err
			}
		}
		return ClearCCBillRefundRepair(ctx, txdb, original)
	}); err != nil {
		return err
	}
	if unknown {
		// Its subscription may yet land (the sale's notice racing it): the
		// refund applies then; until then a person sees it kept.
		return s.keepForSubscription(ctx, pSubscriptionID)
	}
	if unknownCharge {
		// Its charge may yet land (a renewal notice racing it): the refund
		// applies once the charge is recorded.
		return s.keepForCharge(ctx, canonicalRefundRef)
	}
	return nil
}

// saleSubscription is the CCBill subscription a sale's payment names.
func saleSubscription(p *gen.BillingPayment) string {
	ref, _ := payments.MetadataOf(p)[ccbillint.SaleSubscriptionKey].(string)
	return strings.TrimSpace(ref)
}

func (s *CCBillWebhookService) handleVoid(ctx context.Context) error {
	s.Log.InfoContext(ctx, "Processing CCBill void notification", "eventType", s.Data.EventType)

	var data CCBillVoidEvent
	if err := json.Unmarshal(s.Data.EventBody, &data); err != nil {
		return err
	}

	pSubscriptionID := data.SubscriptionID
	voidAmountStr := data.Amount
	voidTransactionID := data.TransactionID
	currency, err := requireCCBillCurrency(data.CurrencyCode, "currencyCode")
	if err != nil {
		return err
	}
	voidAmountCents, err := parseCCBillPositiveAmountCents(currency, voidAmountStr, "void amount", "amount")
	if err != nil {
		return err
	}

	unknown := false
	unknownCharge := false
	canonicalVoidRef := ccbillint.TransactionID(voidTransactionID)
	if err := s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := s.DB.NewWithPgxTx(tx)
		repo := subscriptions.NewSubscriptionRepo(txdb)
		paymentService := payments.NewPaymentService(txdb, s.Clock)

		sub, err := lockCCBillSubscription(ctx, txdb, pSubscriptionID)
		if err != nil {
			if db.IsNotFound(err) {
				unknown = true
				return nil
			}
			return fmt.Errorf("failed to get subscription: %w", err)
		}

		s.Log.InfoContext(ctx, "Void event for existing subscription", "subscriptionID", sub.ID, "userID", sub.CustomerID.String(), "voidAmount", moneyutil.FormatRailMinor(voidAmountCents, currency), "voidTransactionID", voidTransactionID, "originalTransactionID", voidTransactionID)

		originalPayment, paymentErr := paymentService.GetByPSPTransactionID(ctx, models.RailCCBill, voidTransactionID)
		if paymentErr != nil && !db.IsNotFound(paymentErr) {
			return fmt.Errorf("lookup original payment for void: %w", paymentErr)
		}
		if originalPayment != nil {
			reversalID := payments.VoidTransactionID(voidTransactionID)
			if existingVoid, lookupErr := paymentService.GetByPSPTransactionID(ctx, models.RailCCBill, reversalID); lookupErr == nil && existingVoid != nil {
				s.Log.InfoContext(ctx, "Void reversal already recorded", "void_transaction_id", reversalID)
			} else if lookupErr != nil && !db.IsNotFound(lookupErr) {
				return fmt.Errorf("lookup existing void reversal: %w", lookupErr)
			} else {
				amount := int64(moneyutil.CentsToMicros(moneyutil.Cents(voidAmountCents)))
				if amount > originalPayment.Amount {
					amount = originalPayment.Amount
				}
				if _, refundErr := paymentService.Refund(ctx, originalPayment.ID, reversalID, int64(amount), payments.ReversalRefund); refundErr != nil {
					return fmt.Errorf("record void reversal: %w", refundErr)
				}
			}
			if originalPayment.SubscriptionID != nil {
				voided := sub
				if *originalPayment.SubscriptionID != sub.ID {
					if voided, err = repo.GetByIDForUpdate(ctx, *originalPayment.SubscriptionID); err != nil {
						return fmt.Errorf("lock voided subscription: %w", err)
					}
				}
				now := s.now().UTC()
				cancelReason := ""
				if voided.Status != models.StatusEnded {
					cancelReason = "CCBill void processed"
				}
				if _, err := s.cancelAndMirrorSubscription(ctx, txdb, ccbillCancelMirrorParams{
					Sub:               voided,
					RailSubID:         pSubscriptionID,
					Now:               now,
					DedupeKey:         "ccbill_void:" + s.stableDedupeEventKey(),
					Source:            "system",
					EndReason:         models.EndReasonMerchant,
					Immediate:         true,
					CancelReason:      cancelReason,
					IncludeReasonKey:  true,
					RawStatus:         string(EventTypeVoid),
					EndedNoticeReason: subscriptions.SubscriptionEndReasonRail,
					ErrPrefix:         fmt.Sprintf("cancel voided subscription %s", voided.ID),
				}); err != nil {
					return err
				}
			}
		} else if canonicalVoidRef != "" {
			unknownCharge = true
			return nil
		} else {
			s.Log.WarnContext(ctx, "Unable to resolve original payment for CCBill void", "void_transaction_id", voidTransactionID, "subscription_id", sub.ID)
			return fmt.Errorf("unable to resolve original payment for CCBill void transaction %q", voidTransactionID)
		}

		s.Log.InfoContext(ctx, "Processed void successfully", "subscriptionID", sub.ID, "userID", sub.CustomerID.String(), "voidAmount", moneyutil.FormatRailMinor(voidAmountCents, currency), "voidTransactionID", voidTransactionID)

		return nil
	}); err != nil {
		return err
	}
	if unknown {
		// The void may race NewSaleSuccess: it applies once the sale lands,
		// so the sale never grants access for a voided charge.
		return s.keepForSubscription(ctx, pSubscriptionID)
	}
	if unknownCharge {
		// The void may race a renewal notice: it applies once the charge lands.
		return s.keepForCharge(ctx, canonicalVoidRef)
	}
	return nil
}

func (s *CCBillWebhookService) handleChargeback(ctx context.Context) error {
	s.Log.WarnContext(ctx, "Processing CCBill chargeback notification - immediate termination required", "eventType", s.Data.EventType)

	var data CCBillChargebackEvent
	if err := json.Unmarshal(s.Data.EventBody, &data); err != nil {
		return err
	}

	pSubscriptionID := data.SubscriptionID
	chargebackAmountStr := data.Amount
	chargebackTransactionID := data.TransactionID
	chargebackReason := data.Reason
	currency, err := requireCCBillCurrency(data.CurrencyCode, "currencyCode")
	if err != nil {
		return err
	}
	chargebackAmountCents, err := parseCCBillPositiveAmountCents(currency, chargebackAmountStr, "chargeback amount", "amount")
	if err != nil {
		return err
	}
	amount, err := moneyutil.RailMinorToNative(currency, chargebackAmountCents)
	if err != nil {
		return err
	}
	o := ccbillNoticeReversal(payments.ReversalChargeback, data.ClientSubacc, data.SubscriptionID, data.Timestamp, currency, amount, chargebackAmountCents)
	var ledgerErr error
	var chargebackRepairAlert *incidents.LedgerRepair
	unknown := false
	unknownCharge := false
	canonicalChargeRef := ccbillint.TransactionID(chargebackTransactionID)

	if err := s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := db.NewWithPgxTx(s.Log, tx)
		paymentService := payments.NewPaymentService(txdb, s.Clock)

		sub, err := lockCCBillSubscription(ctx, txdb, pSubscriptionID)
		if err != nil {
			if db.IsNotFound(err) {
				unknown = true
				return nil
			}
			return fmt.Errorf("failed to get subscription: %w", err)
		}

		var originalPayment *gen.BillingPayment
		if canonicalChargeRef != "" {
			originalPayment, err = paymentService.GetByPSPTransactionID(ctx, models.RailCCBill, canonicalChargeRef)
			if err != nil && !db.IsNotFound(err) {
				return fmt.Errorf("lookup original payment for CCBill chargeback: %w", err)
			}
		}
		if originalPayment != nil && !o.matchesCharge(sub, originalPayment) {
			ledgerErr = errCCBillReversalConflict
		} else {
			c, serviceErr := s.recordCCBillChargeback(ctx, txdb, data, sub.CustomerID, originalPayment, amount, currency)
			switch {
			case errors.Is(serviceErr, errCCBillReversalConflict):
				ledgerErr = serviceErr
			case serviceErr != nil:
				return serviceErr
			case originalPayment != nil:
				ledgerErr = applyCCBillChargeback(ctx, txdb, s.Clock, sub, c, originalPayment, o)
				if ledgerErr != nil && !errors.Is(ledgerErr, payments.ErrMovementMismatch) {
					return ledgerErr
				}
				if _, err := incidents.Clear(ctx, txdb.Gen(ctx), sub.MerchantID, incidents.PullChargeAfterCancel, "payment:"+originalPayment.ID.String()); err != nil {
					return fmt.Errorf("clear charge-after-cancel for charged-back payment %s: %w", originalPayment.ID, err)
				}
			case canonicalChargeRef != "":
				unknownCharge = true
			default:
				ledgerErr = errors.New("CCBill chargeback does not identify an original charge")
			}
		}

		// A chargeback ends access now, even inside a paid period.
		now := s.now().UTC()
		cancelReason := ""
		if sub.Status != models.StatusEnded {
			cancelReason = fmt.Sprintf("CHARGEBACK: %s", chargebackReason)
		}
		factRef := canonicalChargeRef
		if factRef == "" {
			factRef = "subscription:" + o.subscription
		}
		if _, err := s.cancelAndMirrorSubscription(ctx, txdb, ccbillCancelMirrorParams{
			Sub:               sub,
			RailSubID:         pSubscriptionID,
			Now:               now,
			DedupeKey:         "ccbill_chargeback:" + factRef,
			Source:            "system",
			EndReason:         models.EndReasonChargeback,
			Immediate:         true,
			CancelReason:      cancelReason,
			IncludeReasonKey:  true,
			RawStatus:         string(EventTypeChargeback),
			EndedNoticeReason: subscriptions.SubscriptionEndReasonChargeback,
			ErrPrefix:         fmt.Sprintf("cancel charged-back subscription %s", sub.ID),
		}); err != nil {
			return err
		}
		if ledgerErr != nil {
			var originalPaymentID *uuid.UUID
			if originalPayment != nil {
				id := originalPayment.ID
				originalPaymentID = &id
			}
			subscriptionID := sub.ID
			chargebackRepairAlert = &incidents.LedgerRepair{
				Provider:          "ccbill",
				Operation:         "chargeback_reversal",
				TransactionID:     chargebackTransactionID,
				CustomerID:        sub.CustomerID.String(),
				OriginalPaymentID: originalPaymentID,
				SubscriptionID:    &subscriptionID,
				Err:               ledgerErr,
				Metadata: map[string]any{
					"rail_subscription_id":    pSubscriptionID,
					"chargeback_amount_cents": chargebackAmountCents,
					"chargeback_reason":       chargebackReason,
				},
			}
			if originalPayment == nil {
				psp, err := db.RequirePSPID(ctx)
				if err != nil {
					return err
				}
				ref := strings.TrimSpace(chargebackTransactionID)
				if ref == "" {
					ref = strings.TrimSpace(pSubscriptionID)
				}
				chargebackRepairAlert.Operation = "chargeback_unmatched"
				chargebackRepairAlert.IdempotencyKey = "ccbill:chargeback_unmatched:chargeback:" + ref + ":" + psp.String()
				chargebackRepairAlert.TransactionID = "chargeback:" + ref
				chargebackRepairAlert.Action = fmt.Sprintf("CCBill chargeback %s (%s, subscription %s) names no recorded charge that can hold it, so OpenRails books nothing for it and will not book it later; the subscription was canceled and its access ended; review the chargeback in CCBill (OpenRails has no command to attach a CCBill chargeback to a charge).", ref, moneyutil.FormatRailMinor(chargebackAmountCents, currency), pSubscriptionID)
			}
		}

		s.Log.WarnContext(ctx, "User account involved in chargeback - consider fraud review", "user_id", sub.CustomerID.String(), "chargeback_amount", moneyutil.FormatRailMinor(chargebackAmountCents, currency), "dispute_id", "unknown")

		s.Log.ErrorContext(ctx, "Processed chargeback - subscription terminated immediately", "subscriptionID", sub.ID, "userID", sub.CustomerID.String(), "chargebackAmount", moneyutil.FormatRailMinor(chargebackAmountCents, currency), "chargebackTransactionID", chargebackTransactionID, "chargebackReasonCode", "unknown", "disputeID", "unknown", "subscriptionTerminated", true, "fraudFlag", true)

		return nil
	}); err != nil {
		return err
	}
	if unknown {
		// The chargeback may race the sale webhook: it terminates the
		// subscription once the sale lands.
		s.Log.WarnContext(ctx, "Chargeback event for unknown subscription; kept until the sale lands", "rail_subscription_id", pSubscriptionID, "chargeback_amount", moneyutil.FormatRailMinor(chargebackAmountCents, currency))
		return s.keepForSubscription(ctx, pSubscriptionID)
	}
	if unknownCharge {
		// The chargeback may race its charge webhook: keep it as an orphan
		// until the named charge lands rather than booking against another charge.
		s.Log.WarnContext(ctx, "Chargeback event for unknown charge; kept until the charge lands", "rail_subscription_id", pSubscriptionID, "chargeback_transaction_id", canonicalChargeRef)
		return s.keepForCharge(ctx, canonicalChargeRef)
	}
	if chargebackRepairAlert != nil {
		if err := incidents.RecordLedgerRepair(ctx, s.DB, s.now(), *chargebackRepairAlert); err != nil {
			return fmt.Errorf("record CCBill chargeback ledger repair alert: %w", err)
		}
	}
	return nil
}

// recordCCBillChargeback records the chargeback with its reason and card
// network. CCBill reports no outcome.
// customer is the subscription's, recorded on a case no charge holds.
func (s *CCBillWebhookService) recordCCBillChargeback(ctx context.Context, d *db.DB, data CCBillChargebackEvent, customer uuid.UUID, original *gen.BillingPayment, amount int64, currency string) (disputes.Case, error) {
	psp, err := db.RequirePSPID(ctx)
	if err != nil {
		return disputes.Case{}, fmt.Errorf("record CCBill chargeback: %w", err)
	}
	ref := ccbillint.TransactionID(data.TransactionID)
	if ref == "" {
		ref = strings.TrimSpace(data.SubscriptionID)
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return disputes.Case{}, err
	}
	existing, err := d.Gen(ctx).GetDisputeForUpdate(ctx, gen.GetDisputeForUpdateParams{MerchantID: mid.UUID(), PspID: psp, ProviderRef: ref})
	if err != nil && !db.IsNotFound(err) {
		return disputes.Case{}, err
	}
	if err == nil && ((existing.Amount != nil && *existing.Amount != amount) ||
		(existing.Currency != nil && *existing.Currency != currency) ||
		(original != nil && existing.PaymentID != nil && *existing.PaymentID != original.ID)) {
		return disputes.Case{}, errCCBillReversalConflict
	}
	service := s.Disputes
	if service == nil {
		service = disputes.New(s.DB, s.Clock)
	}
	var network billing.CardNetwork
	if strings.TrimSpace(data.CardType) != "" {
		network = disputerules.Network(data.CardType)
	}
	var at time.Time
	if reported := ccbillEventPurchasedAt(data.Timestamp); reported != nil {
		at = *reported
	}
	return service.Record(ctx, d, disputes.Report{PSPID: psp, Rail: models.RailCCBill, ProviderRef: ref, Payment: original, Customer: &customer,
		Kind: billing.DisputeChargeback, Status: billing.DisputeUnreported, Network: network, DisputedAt: at,
		ProviderReason: data.Reason, Amount: amount, Currency: currency})
}

// handleCancel mirrors CCBill stopping a membership's renewal (applyEnd).
func (s *CCBillWebhookService) handleCancel(ctx context.Context) error {
	var data CCBillCancellationEvent
	if err := json.Unmarshal(s.Data.EventBody, &data); err != nil {
		return err
	}
	return s.applyEnd(ctx, ccbillEndNotice{SubscriptionID: data.SubscriptionID, Timestamp: data.Timestamp, Reason: data.Reason,
		FailedRebill: ccbillFailedRebill(data.Source, data.Reason)})
}

// handleExpiration mirrors CCBill ending a membership's paid time
// (applyEnd). An expiry names no cause: its reason is unknown unless an
// earlier cancel decided it, and its notice is access_ended.
func (s *CCBillWebhookService) handleExpiration(ctx context.Context) error {
	var data CCBillExpirationEvent
	if err := json.Unmarshal(s.Data.EventBody, &data); err != nil {
		return err
	}
	return s.applyEnd(ctx, ccbillEndNotice{SubscriptionID: data.SubscriptionID, Timestamp: data.Timestamp, Expired: true})
}

// ccbillEndNotice is a Cancellation (CCBill stopped the renewal) or an
// Expiration (Expired: the paid time ran out).
type ccbillEndNotice struct {
	SubscriptionID, Timestamp, Reason string
	Expired, FailedRebill             bool
}

// applyEnd applies a Cancellation or Expiration under the row lock, its
// reason from decideEnd. CCBill already stopped billing, so no remote cancel
// is queued. A notice for a subscription OpenRails does not hold yet is kept
// until it lands. An Expiration dated before the paid-through's day is inside
// the paid period and changes nothing; one on or after it ends access at the
// period end. A notice CCBill dates before a charge OpenRails already holds is
// stale (CCBill retried it late): it is answered and changes nothing, unless
// it is the member's cancel before that renewal's period began. One dated
// before a reactivation or resume OpenRails recorded is held: the row is
// unverified, keeping access, until CCBill's status read decides, as is a
// Cancellation on a row with no known paid period. A stated
// failed rebill also gives an end of no stated reason its dunning_exhausted,
// so either order of Cancellation and Expiration ends the same.
func (s *CCBillWebhookService) applyEnd(ctx context.Context, n ccbillEndNotice) error {
	if n.SubscriptionID == "" {
		return fmt.Errorf("missing required field: subscriptionId")
	}
	now := s.now().UTC()
	at := now
	dated := false
	if t := ccbillEventPurchasedAt(n.Timestamp); t != nil && !t.After(now) {
		at, dated = t.UTC(), true
	}
	facts := endFacts{Ended: n.Expired, FailedRebill: n.FailedRebill}
	dedupe, endedNoticeReason := "ccbill_cancel:", subscriptions.SubscriptionEndReasonRail
	switch {
	case n.Expired:
		dedupe, endedNoticeReason = "ccbill_expiration:", subscriptions.SubscriptionEndReasonAccessEnded
	case n.FailedRebill:
		endedNoticeReason = subscriptions.SubscriptionEndReasonExpired
	}
	if !n.Expired {
		facts.CanceledOn = &at
	}
	unknown := false
	if err := s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := db.NewWithPgxTx(s.Log, tx)
		sub, err := lockCCBillSubscription(ctx, d, n.SubscriptionID)
		if err != nil {
			if db.IsNotFound(err) {
				unknown = true
				return nil
			}
			return fmt.Errorf("failed to get subscription: %w", err)
		}
		if n.Expired && sub.CurrentPeriodEndsAt != nil && ccbillDay(at).Before(ccbillDay(*sub.CurrentPeriodEndsAt)) {
			s.Log.WarnContext(ctx, "Ignoring CCBill expiration inside a paid period", "subscription_id", sub.ID, "current_period_ends_at", sub.CurrentPeriodEndsAt)
			return nil
		}
		facts.PaidThrough = sub.CurrentPeriodEndsAt
		end := decideEnd(facts)
		cancelReason, immediate := end.Reason, end.Immediate
		needsPostCancelRefundCheck := false
		if dated {
			newerCharge, disputed, err := s.ccbillNewerThan(ctx, d, sub, at)
			if err != nil {
				return err
			}
			if newerCharge != nil {
				var previousPeriodEnd *time.Time
				if newerCharge.InvoiceID != nil {
					if inv, ierr := d.Gen(ctx).GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: sub.MerchantID, ID: *newerCharge.InvoiceID}); ierr == nil && inv.PeriodStartsAt != nil {
						t := inv.PeriodStartsAt.UTC()
						previousPeriodEnd = &t
					}
				}
				if previousPeriodEnd == nil && sub.CurrentPeriodStartsAt != nil {
					t := sub.CurrentPeriodStartsAt.UTC()
					previousPeriodEnd = &t
				}
				facts.PaidThrough = previousPeriodEnd
				if decideEnd(facts).Reason == models.EndReasonUser {
					// The member canceled before the period boundary of a renewal
					// that landed first: apply the member cancel and raise refund
					// review for the post-cancel charge so Renewal->Cancel
					// converges with Cancel->Renewal.
					cancelReason = models.EndReasonUser
					immediate = false
					needsPostCancelRefundCheck = true
				} else {
					s.Log.WarnContext(ctx, "Ignoring a CCBill end notice dated before a charge CCBill dates after it", "event_type", s.Data.EventType, "subscription_id", sub.ID, "dated_at", at, "status", sub.Status)
					return nil
				}
			}
			if disputed && !sub.CancelAtPeriodEnd {
				// Our record and CCBill's date are on different clocks: CCBill's
				// own status read decides, the row unverified until then. What
				// the notice said is kept for the end that read confirms.
				s.Log.WarnContext(ctx, "Holding a CCBill end notice dated before a reactivation; CCBill's status read decides", "event_type", s.Data.EventType, "subscription_id", sub.ID, "dated_at", at, "status", sub.Status)
				return s.holdForStatusRead(ctx, d, sub, string(cancelReason), n.Reason, now)
			}
		}
		if !n.Expired && !immediate && end.PaidThrough == nil && sub.Status != models.StatusEnded {
			// No paid period is known to keep: CCBill's status read states it,
			// the row unverified and its access unchanged until then.
			s.Log.WarnContext(ctx, "Holding a CCBill cancellation with no known paid period; CCBill's status read decides", "subscription_id", sub.ID, "dated_at", at, "status", sub.Status)
			return s.holdForStatusRead(ctx, d, sub, string(cancelReason), n.Reason, now)
		}
		detailReason := ""
		if sub.Status != models.StatusEnded && !sub.CancelAtPeriodEnd {
			detailReason = n.Reason
		}
		var canceledAtPayload *time.Time
		if dated && !n.Expired {
			canceledAtPayload = &at
		}
		outcome, err := s.cancelAndMirrorSubscription(ctx, d, ccbillCancelMirrorParams{
			Sub:               sub,
			RailSubID:         n.SubscriptionID,
			Now:               now,
			DedupeKey:         dedupe + s.stableDedupeEventKey(),
			Source:            "provider",
			EndReason:         cancelReason,
			Immediate:         immediate,
			CancelReason:      detailReason,
			IncludeReasonKey:  !n.Expired,
			CanceledAtPayload: canceledAtPayload,
			MirrorCanceledAt:  &at,
			RawStatus:         string(s.Data.EventType),
			EndedNoticeReason: endedNoticeReason,
		})
		if err != nil {
			return err
		}
		if n.FailedRebill && outcome.After.Status == models.StatusEnded && (outcome.After.EndReason == nil || !outcome.After.EndReason.Reasoned()) {
			if err := reconcile.RecoverCCBillEndReason(ctx, d, sub.ID, models.EndReasonDunningExhausted, canceledAtPayload, "CCBill states a failed rebill", now); err != nil {
				return err
			}
			if err := s.recordNotices(ctx, d, ccbillEndedNotice(outcome.After, subscriptions.SubscriptionEndReasonExpired)); err != nil {
				return err
			}
		}
		if needsPostCancelRefundCheck {
			return reconcile.RaiseRefundsAfterCancel(ctx, d, outcome.After, now, nil)
		}
		return nil
	}); err != nil {
		return err
	}
	if unknown {
		return s.keepForSubscription(ctx, n.SubscriptionID)
	}
	return nil
}

// holdForStatusRead marks sub unverified, keeping access, until CCBill's
// status read decides; the end the notice stated is kept for that read.
func (s *CCBillWebhookService) holdForStatusRead(ctx context.Context, d *db.DB, sub *models.Subscription, endReason, reason string, now time.Time) error {
	queued, err := subscriptionlog.QueueVerification(ctx, d.Gen(ctx), sub.MerchantID, sub.ID, sub.PspID, now)
	if err != nil || !queued {
		return err
	}
	if err := subscriptionlog.AppendFact(ctx, d.Gen(ctx), subscriptionlog.FactParams{
		MerchantID:     sub.MerchantID,
		SubscriptionID: sub.ID,
		FactType:       subscriptionlog.FactNoticeDisputed,
		EffectiveAt:    now,
		ObservedAt:     now,
		DedupeKey:      "ccbill_notice_disputed:" + s.stableDedupeEventKey(),
		Source:         "provider",
		EndReason:      &endReason,
		Reason:         reason,
		Payload: map[string]any{
			"end_reason": endReason,
			"reason":     reason,
		},
	}); err != nil {
		return err
	}
	disputedCtx := subscriptionlog.WithHeldNotice(subscriptions.WithProviderRead(ctx, sub.PspID, now), subscriptionlog.HeldNotice{EndReason: endReason, Reason: reason})
	by := subscriptionlog.By(disputedCtx, "notice_disputed")
	outcome, err := s.lifecycleIn(d).ReprojectAndSync(disputedCtx, d, sub.ID, now, subscriptions.ReprojectOptions{
		Attribution:            &by,
		SuppressEndedNotice:    true,
		SuppressCanceledNotice: true,
		IgnorePSPStale:         true,
	})
	if err != nil {
		return err
	}
	if !outcome.Changed {
		return ccbillRecordNoticeDisputedChange(ctx, d.Gen(ctx), outcome.After, endReason, reason, now, by)
	}
	return nil
}

// ccbillReactivated is the change-log decision of a CCBill UserReactivation
// that found its membership live; one that found it canceled is its resume.
const ccbillReactivated = "ccbill_reactivation"

// ccbillNewerThan reports what OpenRails holds of sub newer than a cancel
// CCBill dates at. newerCharge: the latest charge CCBill dates after at, both
// on CCBill's clock. disputed: a reactivation or resume recorded after at, on
// OpenRails' clock, which CCBill's undeclared zone makes no proof.
func (s *CCBillWebhookService) ccbillNewerThan(ctx context.Context, d *db.DB, sub *models.Subscription, at time.Time) (newerCharge *gen.BillingPayment, disputed bool, err error) {
	q := d.Gen(ctx)
	charge, err := q.GetLatestChargeBySubscriptionID(ctx, gen.GetLatestChargeBySubscriptionIDParams{MerchantID: sub.MerchantID, SubscriptionID: &sub.ID})
	switch {
	case err == nil && charge.OccurredAt.After(at):
		return &charge, false, nil
	case err != nil && !db.IsNotFound(err):
		return nil, false, fmt.Errorf("read latest CCBill charge of %s: %w", sub.ID, err)
	}
	disputed, err = q.SubscriptionDecidedAfter(ctx, gen.SubscriptionDecidedAfterParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID, Decisions: []string{ccbillReactivated, "resume"}, After: at})
	if err != nil {
		return nil, false, fmt.Errorf("read reactivation of %s: %w", sub.ID, err)
	}
	return nil, disputed, nil
}

// ccbillFailedRebill reports a cancellation CCBill states was a failed rebill:
// its failedRB source, or the Failed Rebill reason CCBill's cancellation
// report names.
func ccbillFailedRebill(source, reason string) bool {
	return strings.TrimSpace(source) == "failedRB" || strings.EqualFold(strings.TrimSpace(reason), "Failed Rebill")
}

// ccbillDay is t's day in CCBill's dates.
func ccbillDay(t time.Time) time.Time { return t.UTC().Truncate(24 * time.Hour) }
