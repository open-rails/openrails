package ccbill

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/open-rails/openrails/internal/rails"

	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/logx"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/modules/webhooks"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/subscriptionlog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	ccbillint "github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// handleBillingDateChange records CCBill moving its next rebill date. A date is
// not a payment, so the paid period never moves here; the next RenewalSuccess
// pays for the next period.
func (s *CCBillWebhookService) handleBillingDateChange(ctx context.Context) error {
	var data CCBillBillingDateChangeEvent
	if err := json.Unmarshal(s.Data.EventBody, &data); err != nil {
		return err
	}
	next, err := parseCCBillDateUsingTimestamp(data.NextRenewalDate)
	if err != nil {
		return fmt.Errorf("failed to parse nextRenewalDate '%s': %w", data.NextRenewalDate, err)
	}
	if next == nil {
		return fmt.Errorf("missing nextRenewalDate")
	}
	unknown := false
	if err := s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		sub, err := subscriptions.NewSubscriptionRepo(db.NewWithPgxTx(s.Log, tx)).GetByPSPSubscriptionID(ctx, string(models.RailCCBill), data.SubscriptionID)
		if err != nil {
			if db.IsNotFound(err) {
				unknown = true
				return nil
			}
			return fmt.Errorf("failed to get subscription: %w", err)
		}
		s.Log.InfoContext(ctx, "CCBill moved the next rebill date; the paid period is unchanged", "subscription_id", sub.ID, "rail_subscription_id", data.SubscriptionID, "next_rebill", next, "current_period_ends_at", sub.CurrentPeriodEndsAt)
		s.mirrorSchedule(ctx, db.NewWithPgxTx(s.Log, tx), sub, reconcile.RemoteSubscription{
			RailSubscriptionID: strings.TrimSpace(data.SubscriptionID),
			Status:             reconcile.SubscriptionStatusActive,
			RawStatus:          string(EventTypeBillingDateChange),
			NextBillingAt:      next,
		}, s.now())
		return webhooks.MarkWebhookProcessedInTx(ctx, tx)
	}); err != nil {
		return err
	}
	if unknown {
		return s.keepForSubscription(ctx, data.SubscriptionID)
	}
	return nil
}

func (s *CCBillWebhookService) handleCustomerDataUpdate(ctx context.Context) error {
	s.Log.InfoContext(ctx, "Processing CCBill customer data update notification", "eventType", s.Data.EventType)

	var data CCBillCustomerDataUpdateEvent
	if err := json.Unmarshal(s.Data.EventBody, &data); err != nil {
		return err
	}

	pSubscriptionID := data.SubscriptionID

	if err := s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := db.NewWithPgxTx(s.Log, tx)
		subRepo := subscriptions.NewSubscriptionRepo(txdb, s.Clock)

		sub, err := subRepo.GetByPSPSubscriptionID(ctx, string(models.RailCCBill), pSubscriptionID)
		if err != nil {
			if db.IsNotFound(err) {
				s.Log.WarnContext(ctx, "CCBill notice names a subscription OpenRails does not hold; answered without effect", "eventType", s.Data.EventType, "rail_subscription_id", pSubscriptionID)
				return webhooks.MarkWebhookProcessedInTx(ctx, tx)
			}
			return fmt.Errorf("failed to get subscription: %w", err)
		}

		s.Log.InfoContext(ctx, "Processed customer data update successfully", "subscriptionID", sub.ID, "userID", sub.CustomerID.String(), "railSubscriptionID", pSubscriptionID)

		// The dedup mark commits atomically with the customer-data effect.
		return webhooks.MarkWebhookProcessedInTx(ctx, tx)
	}); err != nil {
		return err
	}

	return nil
}

// handleUserReactivation carries no payment. It resumes a canceled membership
// only inside a period already paid for; anything else is a finding, never
// access.
func (s *CCBillWebhookService) handleUserReactivation(ctx context.Context) error {
	var data CCBillUserReactivationEvent
	if err := json.Unmarshal(s.Data.EventBody, &data); err != nil {
		return err
	}
	railSubID := strings.TrimSpace(data.SubscriptionID)
	if railSubID == "" {
		return fmt.Errorf("missing required field: subscriptionId")
	}
	if strings.TrimSpace(data.TransactionID) == "" {
		return fmt.Errorf("missing required field: transactionId")
	}
	unknown := false
	err := s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := db.NewWithPgxTx(s.Log, tx)
		sub, err := lockCCBillSubscription(ctx, d, railSubID)
		if err != nil {
			if db.IsNotFound(err) {
				unknown = true
				return nil
			}
			return fmt.Errorf("load subscription for reactivation: %w", err)
		}
		now := s.now().UTC()
		if sub.Status != models.StatusEnded && !sub.CancelAtPeriodEnd {
			// Its cancel may still be on its way (CCBill retries a failed
			// post): the reactivation is kept so that cancel is held.
			s.Log.InfoContext(ctx, "CCBill UserReactivation on a live subscription; access follows payments", "subscription_id", sub.ID, "status", sub.Status)
			rs := reconcile.RemoteSubscription{RailSubscriptionID: railSubID, Status: reconcile.SubscriptionStatusActive, RawStatus: string(EventTypeUserReactivation)}
			if next, err := parseCCBillDateUsingTimestamp(data.NextRenewalDate); err == nil && next != nil {
				rs.NextBillingAt = next
			}
			s.mirrorSchedule(ctx, d, sub, rs, now)
			return subscriptionlog.Reactivated(ctx, d.Gen(ctx), sub.MerchantID, sub.ID, now, subscriptionlog.By(ctx, ccbillReactivated))
		}
		rs := reconcile.RemoteSubscription{RailSubscriptionID: railSubID, Status: reconcile.SubscriptionStatusActive, RawStatus: string(EventTypeUserReactivation)}
		if next, err := parseCCBillDateUsingTimestamp(data.NextRenewalDate); err == nil && next != nil {
			rs.NextBillingAt = next
		}
		s.mirrorSchedule(ctx, d, sub, rs, now)
		if !ccbillCanResume(sub, now) {
			return raiseCCBillIncident(ctx, d, sub, ccbillReactivationUnapplied,
				"CCBill reactivated a membership with no paid period left. Access returns with CCBill's next RenewalSuccess; confirm the charge in CCBill.",
				map[string]any{"transaction_id": data.TransactionID, "next_renewal_date": data.NextRenewalDate, "end_reason": subscriptions.NormalizeEndReason(sub.EndReason)})
		}
		if err := subscriptionlog.AppendFact(ctx, d.Gen(ctx), subscriptionlog.FactParams{
			MerchantID:     sub.MerchantID,
			SubscriptionID: sub.ID,
			FactType:       subscriptionlog.FactResumeRequested,
			EffectiveAt:    now,
			ObservedAt:     now,
			DedupeKey:      "ccbill_reactivation:" + s.stableDedupeEventKey(),
			Source:         "provider",
		}); err != nil {
			return fmt.Errorf("append ccbill resume fact: %w", err)
		}
		by := subscriptionlog.By(ctx, "resume")
		reprojectCtx := subscriptions.WithProviderRead(ctx, sub.PspID, now)
		outcome, err := s.lifecycleIn(d).ReprojectAndSync(reprojectCtx, d, sub.ID, now, subscriptions.ReprojectOptions{
			Attribution:            &by,
			SuppressEndedNotice:    true,
			SuppressCanceledNotice: true,
			IgnorePSPStale:         true,
		})
		if err != nil {
			return err
		}
		if outcome.Changed {
			return s.recordNotices(ctx, d, &models.NotificationEvent{CustomerID: sub.CustomerID, EventType: models.NotificationSubscriptionStarted, Data: models.NotificationData{SubscriptionID: billing.SubscriptionID(sub.ID)}})
		}
		return nil
	})
	if err != nil {
		return err
	}
	if unknown {
		return s.keepForSubscription(ctx, railSubID)
	}
	return nil
}

func (s *CCBillWebhookService) handleRenewalSuccess(ctx context.Context) error {
	s.Log.InfoContext(ctx, "Processing CCBill renewal success notification", "eventType", s.Data.EventType)

	var data CCBillRenewalSuccessEvent
	if err := json.Unmarshal(s.Data.EventBody, &data); err != nil {
		return err
	}

	process := func(ctx context.Context) error {
		return wrapCCBillWebhookErrorForRetry(s.handleRenewalSuccessInternal(ctx, &data))
	}

	if s.DeduplicationService != nil && strings.TrimSpace(data.TransactionID) != "" {
		return s.DeduplicationService.ProcessWebhook(
			ctx,
			data.TransactionID,
			string(s.Data.EventType),
			models.RailCCBill.EventSource(),
			process,
		)
	}

	return process(ctx)
}

// handleRenewalSuccessInternal applies a CCBill rebill under the row lock. A
// charge is never dropped: one that cannot renew (a terminal row, or a period
// already paid) is recorded without renewal, and on a terminal row it goes to
// refund review.
func (s *CCBillWebhookService) handleRenewalSuccessInternal(ctx context.Context, data *CCBillRenewalSuccessEvent) error {
	railSubID := data.SubscriptionID
	transactionID := strings.TrimSpace(data.TransactionID)
	if transactionID == "" {
		return webhooks.NewBillingError(webhooks.ErrorTypeValidation, "missing required field: transactionId", map[string]interface{}{"field": "transactionId"}, nil)
	}
	currencyValue, err := requireCCBillCurrency(data.BilledCurrencyCode, "billedCurrencyCode")
	if err != nil {
		return err
	}
	billedAmountCents, err := parseCCBillPositiveAmountCents(currencyValue, data.BilledAmount, "billedAmount", "billedAmount")
	if err != nil {
		return err
	}
	announced, err := parseCCBillDateUsingTimestamp(data.NextRenewalDate)
	if err != nil {
		return fmt.Errorf("failed to parse nextRenewalDate '%s': %w", data.NextRenewalDate, err)
	}
	at := ccbillEventPurchasedAt(data.Timestamp)
	psp, err := db.RequirePSPID(ctx)
	if err != nil {
		return err
	}
	repairKey := "ccbill:renewal:" + psp.String() + ":" + transactionID

	var blocked error
	var sub *models.Subscription
	err = s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := db.NewWithPgxTx(s.Log, tx)
		var err error
		if sub, err = subscriptions.NewSubscriptionRepo(d).GetByPSPSubscriptionIDForUpdate(ctx, string(models.RailCCBill), railSubID); err != nil {
			return fmt.Errorf("failed to get subscription for renewal: %w", err)
		}
		if at == nil || announced == nil {
			return errors.New("CCBill renewal requires its actual receipt time and next billing boundary")
		}
		amount, err := moneyutil.RailMinorToNative(currencyValue, billedAmountCents)
		if err != nil {
			return err
		}
		// What the renewal states of an unknown price, or of a schedule
		// none was accepted for, is applied before it is billed.
		if terms, ok := ccbillRenewalTerms(data, transactionID, currencyValue, *at); ok {
			changed, err := reconcile.ApplyCCBillRenewal(ctx, d, sub, terms, s.now())
			if err != nil {
				return err
			}
			if changed {
				if sub, err = subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, sub.ID); err != nil {
					return err
				}
			}
		}
		// The callback names its own next date, and the charge's when it
		// states its renewal date.
		chargeDay, _ := ccbillint.ParseDate(data.RenewalDate)
		bill, err := observed.ScheduleBill(ctx, d, sub, observed.ScheduleReceipt{TransactionID: transactionID, Amount: amount,
			Currency: currencyValue, OccurredAt: *at, NextBillingAt: *announced, Approved: true, Announced: true, ChargeDay: chargeDay})
		if err != nil {
			return err
		}
		bill.Payment = &gen.BillingPayment{CustomerID: sub.CustomerID, SubscriptionID: &sub.ID, PspID: &sub.PspID, Rail: new(string(models.RailCCBill)),
			TransactionID: transactionID, Amount: amount, Currency: currencyValue, OccurredAt: *at, CreatedAt: s.now()}
		payments.SetCard(bill.Payment, models.ParseCard(data.CardType, data.Last4, ""))
		bill.Settled, bill.SettlementSource = true, "cash"
		// CCBill signs nothing: its announced date is the paid-through only
		// within the verified cycle plus grace.
		periodEnd := announced.UTC()
		if limit := bill.PeriodEnd.Add(ccbillGraceCap); periodEnd.After(limit) {
			s.Log.WarnContext(ctx, "CCBill announced a period end beyond the verified cycle; bounded", "subscription_id", sub.ID, "announced", periodEnd, "bounded", limit)
			periodEnd = limit
		}
		params := &subscriptions.RenewMembershipParams{ProviderBill: &bill,
			Rail: models.RailCCBill, RailSubscriptionID: railSubID, CurrentPeriodStartsAt: &bill.PeriodStart, CurrentPeriodEndsAt: &periodEnd,
			TransactionID: transactionID, Amount: amount, AmountProvided: true, Currency: currencyValue, PurchasedAt: at}
		priorToCancel := false
		if sub.Status == models.StatusEnded || sub.CancelAtPeriodEnd {
			cancelAt := sub.CanceledAt
			if cancelAt == nil {
				cancelAt = sub.EndedAt
			}
			if cancelAt != nil && at.Before(*cancelAt) {
				priorToCancel = true
			}
		}
		reactivated := false
		if !priorToCancel {
			reactivated, err = memberReactivated(ctx, d, sub)
			if err != nil {
				return err
			}
			params.AllowTerminalReactivation = reactivated
			if _, terminal := subscriptions.TerminalCancelReason(sub); terminal && !reactivated {
				blocked = subscriptions.ErrTerminalTransitionBlocked
			}
		}
		// A payment of the rebill no attempt records came from a read, which
		// listed it under this subscription before its callback: the
		// callback's first attempt is listed then. A redelivered callback
		// finds its own attempt and stamps nothing.
		q := d.Gen(ctx)
		rail := string(models.RailCCBill)
		prior, err := q.GetPaymentByPSPTransactionID(ctx, gen.GetPaymentByPSPTransactionIDParams{MerchantID: sub.MerchantID, PspID: &sub.PspID, Channel: "rail", Rail: &rail, TransactionID: transactionID})
		if err != nil && !db.IsNotFound(err) {
			return err
		}
		read := err == nil && prior.SubscriptionID != nil && *prior.SubscriptionID == sub.ID
		inserted, err := payments.InsertAttempt(ctx, q, payments.Attempt{MerchantID: sub.MerchantID, CustomerID: sub.CustomerID, PSPID: sub.PspID, Rail: rail, Kind: payments.AttemptKindRebill, Owner: payments.OwnerProvider, ProviderSchedule: true, ObservedVia: "webhook", Approved: true, TransactionID: transactionID, Amount: bill.Total, Currency: bill.Currency, At: *at, SubscriptionID: &sub.ID, Renewal: &payments.RenewalAttempt{SubscriptionID: sub.ID, DueAt: bill.PeriodStart}, InvoiceID: nil})
		if err != nil {
			return err
		}
		if read && inserted {
			key := transactionID
			if err := q.StampListedRebills(ctx, gen.StampListedRebillsParams{MerchantID: sub.MerchantID, PspID: sub.PspID, Keys: []string{key},
				Listings: []string{key + ":" + rails.SubscriptionKey(rail, railSubID)}, ListedAt: prior.CreatedAt}); err != nil {
				return err
			}
		}
		if priorToCancel {
			// An earlier renewal arriving after a later cancellation records
			// its bill and payment without erasing the cancellation or reviving
			// the subscription past it.
			_, err = observed.Record(ctx, d, bill, s.now())
			if err != nil {
				return err
			}
			_, err = incidents.Clear(ctx, q, sub.MerchantID, incidents.LedgerUnbooked, repairKey)
			return err
		}
		rs := reconcile.RemoteSubscription{
			RailSubscriptionID: strings.TrimSpace(railSubID),
			Status:             reconcile.SubscriptionStatusActive,
			RawStatus:          string(EventTypeRenewalSuccess),
			AmountCents:        int64(billedAmountCents),
			Currency:           currencyValue,
			LastBilledAt:       at,
			NextBillingAt:      announced,
		}
		if terms, ok := ccbillRenewalTerms(data, transactionID, currencyValue, *at); ok && terms.CycleDays > 0 {
			rs.IntervalDays = terms.CycleDays
		}
		s.mirrorSchedule(ctx, d, sub, rs, s.now())
		if err := s.lifecycleIn(d).RenewMembership(ctx, params); err != nil {
			return err
		}
		_, err = incidents.Clear(ctx, q, sub.MerchantID, incidents.LedgerUnbooked, repairKey)
		return err

	})
	if err != nil {
		if holdErr := incidents.RecordLedgerRepair(ctx, s.DB, s.now(), incidents.LedgerRepair{Provider: string(models.RailCCBill),
			Operation: "provider_bill_unresolved", TransactionID: transactionID, IdempotencyKey: repairKey, Err: err,
			Action:   fmt.Sprintf("CCBill renewal %s on subscription %s could not be booked: %v. CCBill redelivers the notice, which books it once the cause is fixed. `openrails provider-refresh --merchant NAME` books it only while the PSP's refresh watermark (psp_sync_state) is still before the rebill: a refresh reads forward from its watermark and never reads an earlier rebill again. Otherwise, or if this incident stays open, escalate it to engineering.", transactionID, railSubID, err),
			Metadata: map[string]any{"psp_id": psp.String(), "rail_subscription_id": railSubID, "next_renewal_date": data.NextRenewalDate}}); holdErr != nil {
			return holdErr
		}
		return err
	}
	if blocked == nil {
		return nil
	}
	var chargedBack bool
	if err := s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := db.NewWithPgxTx(s.Log, tx)
		q := d.Gen(ctx)
		if disp, err := q.GetDisputeForUpdate(ctx, gen.GetDisputeForUpdateParams{MerchantID: sub.MerchantID, PspID: sub.PspID, ProviderRef: ccbillint.TransactionID(transactionID)}); err == nil && disp.Kind == string(billing.DisputeChargeback) {
			chargedBack = true
			return nil
		} else if err != nil && !db.IsNotFound(err) {
			return err
		}
		rail := string(models.RailCCBill)
		payment, err := q.GetPaymentByPSPTransactionID(ctx, gen.GetPaymentByPSPTransactionIDParams{MerchantID: sub.MerchantID, PspID: &sub.PspID, Channel: string(models.ChannelRail), Rail: &rail, TransactionID: transactionID})
		if db.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		decides, err := q.PaymentDisputeDecides(ctx, gen.PaymentDisputeDecidesParams{MerchantID: sub.MerchantID, PaymentID: payment.ID})
		if err != nil {
			return err
		}
		chargedBack = decides
		return nil
	}); err != nil {
		return err
	}
	if chargedBack {
		s.Log.InfoContext(ctx, "CCBill RenewalSuccess arrived for a charge already under chargeback; skipping refund review", "rail_subscription_id", railSubID, "transaction_id", transactionID)
		return nil
	}
	s.Log.WarnContext(ctx, "CCBill RenewalSuccess on a canceled subscription; charge recorded for refund review", logx.Err(blocked), "rail_subscription_id", railSubID, "transaction_id", transactionID)
	if err := incidents.RecordLedgerRepair(ctx, s.DB, s.now(), incidents.LedgerRepair{
		Provider: string(models.RailCCBill), Operation: "terminal_blocked_renewal_success", TransactionID: transactionID,
		Action:     fmt.Sprintf("CCBill charged canceled membership %s again (transaction %s); the cancel stands and the charge grants nothing. OpenRails cannot refund at CCBill: refund the charge in CCBill's admin, then dismiss its pull.charge.after_cancel incident saying why.", billing.SubscriptionID(sub.ID), transactionID),
		CustomerID: sub.CustomerID.String(), SubscriptionID: &sub.ID, Err: blocked,
		Metadata: map[string]any{"rail_subscription_id": railSubID, "amount_cents": billedAmountCents, "currency": currencyValue, "event_type": string(s.Data.EventType)},
	}); err != nil {
		return fmt.Errorf("record terminal-blocked CCBill renewal success repair alert: %w", err)
	}
	// The cancel stands: the charge's refund is a person's, and a member's
	// schedule is stopped at CCBill.
	return s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := db.NewWithPgxTx(s.Log, tx)
		locked, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, sub.ID)
		if err != nil {
			return err
		}
		if err := reconcile.RaiseRefundAfterCancel(ctx, d, locked, transactionID, s.now()); err != nil {
			return err
		}
		return reconcile.StopMemberCanceled(ctx, d, locked, s.now())
	})
}

// ccbillRenewalTerms is what a RenewalSuccess states of the terms it billed:
// its billed amount and currency, and its cycle from its renewal date to the
// next. CCBill names the zone of neither its timestamp nor its dates, so its
// renewal date may fall a day either side of the charge's UTC day; without
// one, the charge's UTC day stands in for it and the cycle may be a day off.
// False when its dates name no whole cycle.
func ccbillRenewalTerms(data *CCBillRenewalSuccessEvent, transactionID, currency string, at time.Time) (reconcile.CCBillTerms, bool) {
	renewed, inferred := at.UTC().Truncate(24*time.Hour), true
	if strings.TrimSpace(data.RenewalDate) != "" {
		day, err := ccbillint.ParseDate(data.RenewalDate)
		if err != nil || day.Sub(renewed).Abs() > 24*time.Hour {
			return reconcile.CCBillTerms{}, false
		}
		renewed, inferred = day, false
	}
	next, err := ccbillint.ParseDate(data.NextRenewalDate)
	if err != nil || !next.After(renewed) || next.Sub(renewed)%(24*time.Hour) != 0 {
		return reconcile.CCBillTerms{}, false
	}
	return reconcile.CCBillTerms{Source: reconcile.CCBillRenewal, TransactionID: transactionID, At: at, Amount: strings.TrimSpace(data.BilledAmount), Currency: currency,
		CycleDays: int(next.Sub(renewed) / (24 * time.Hour)), RenewedOn: renewed, NextOn: next, DayInferred: inferred}, true
}

// memberReactivated reports a member's own canceled membership that its
// member reactivated at CCBill after its paid time ran out (the open
// reactivation incident): CCBill's next rebill restores it, as the member
// asked. The incident resolves with that rebill.
func memberReactivated(ctx context.Context, d *db.DB, sub *models.Subscription) (bool, error) {
	if (sub.Status != models.StatusEnded && !sub.CancelAtPeriodEnd) || sub.EndReason == nil || *sub.EndReason != models.EndReasonUser {
		return false, nil
	}
	// An open item of it is the open incident; clearing it resolves that.
	n, err := incidents.ClearSubject(ctx, d.Gen(ctx), sub.MerchantID, incidents.ProviderUnapplied, ccbillReactivationUnapplied, "subscription:"+sub.ID.String())
	return err == nil && n > 0, err
}

// handleRenewalFailure mirrors a declined CCBill rebill. CCBill owns its
// retries, so the row only moves to past_due, never further, and only for the
// period still unpaid; a decline of a paid period or on a canceled row changes
// nothing.
func (s *CCBillWebhookService) handleRenewalFailure(ctx context.Context) error {
	var data CCBillRenewalFailureEvent
	if err := json.Unmarshal(s.Data.EventBody, &data); err != nil {
		return err
	}
	railSubID, transactionID := data.SubscriptionID, strings.TrimSpace(data.TransactionID)
	nextRetryAt, err := parseCCBillDateUsingTimestamp(data.NextRetryDate)
	if err != nil {
		return fmt.Errorf("failed to parse nextRetryDate '%s': %w", data.NextRetryDate, err)
	}
	renewalAt, err := parseCCBillDateUsingTimestamp(data.RenewalDate)
	if err != nil {
		return fmt.Errorf("failed to parse renewalDate '%s': %w", data.RenewalDate, err)
	}

	unknown := false
	err = s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := db.NewWithPgxTx(s.Log, tx)
		sub, err := lockCCBillSubscription(ctx, d, railSubID)
		if err != nil {
			if db.IsNotFound(err) {
				unknown = true
				return nil
			}
			return fmt.Errorf("subscription not found: %w", err)
		}
		now := s.now().UTC()
		at := ccbillEventPurchasedAt(data.Timestamp)
		if at == nil {
			return errors.New("CCBill decline requires its actual receipt time")
		}
		receipt := observed.ScheduleReceipt{TransactionID: transactionID, OccurredAt: *at}
		if renewalAt != nil {
			receipt.DueAt = *renewalAt
		}
		answer := decline.Evidence{Code: strings.TrimSpace(data.FailureCode), Text: strings.TrimSpace(data.FailureReason)}
		bill, err := observed.ScheduleBill(ctx, d, sub, receipt)
		if paid := (*observed.CyclePaidError)(nil); errors.As(err, &paid) {
			// Delivered after the retry that paid its cycle: it bills
			// nothing and is still that renewal's attempt.
			due := paid.Due
			if due.IsZero() {
				due = ccbillDeclinedPeriod(sub, renewalAt)
			}
			s.Log.InfoContext(ctx, "CCBill RenewalFailure of a period already paid changes nothing", "subscription_id", sub.ID, "renewal_date", data.RenewalDate)
			return s.recordCCBillDecline(ctx, d, sub, due, nil, transactionID, *at, answer)
		}
		if err != nil {
			return err
		}
		placed, err := observed.Record(ctx, d, bill, now)
		if err != nil {
			return err
		}
		if err := s.recordCCBillDecline(ctx, d, sub, bill.PeriodStart, &placed.Invoice.ID, transactionID, *at, answer); err != nil {
			return err
		}
		// The paid-through is CCBill's day boundary; the declined bill's due
		// day on or after it is the unpaid period.
		period := ccbillDeclinedPeriod(sub, &bill.PeriodStart)
		unpaid := sub.Status.Live() && !sub.CancelAtPeriodEnd && sub.CurrentPeriodEndsAt != nil && period.Equal(sub.CurrentPeriodEndsAt.UTC())
		if !unpaid {
			s.Log.InfoContext(ctx, "CCBill RenewalFailure changes nothing: the period is paid or the membership ended", "subscription_id", sub.ID, "status", sub.Status, "renewal_date", data.RenewalDate)
			return nil
		}
		s.mirrorSchedule(ctx, d, sub, reconcile.RemoteSubscription{
			RailSubscriptionID: strings.TrimSpace(railSubID),
			Status:             reconcile.SubscriptionStatusPastDue,
			RawStatus:          string(EventTypeRenewalFailure),
			NextBillingAt:      nextRetryAt,
		}, now)
		by := subscriptionlog.By(ctx, "renewal_declined")
		reprojectCtx := subscriptions.WithProviderRead(ctx, sub.PspID, now)
		outcome, err := s.lifecycleIn(d).ReprojectAndSync(reprojectCtx, d, sub.ID, now, subscriptions.ReprojectOptions{
			Attribution:            &by,
			SuppressEndedNotice:    true,
			SuppressCanceledNotice: true,
			IgnorePSPStale:         true,
		})
		if err != nil {
			return err
		}
		if outcome.After.Status != models.StatusPastDue {
			s.Log.InfoContext(ctx, "CCBill RenewalFailure changes nothing: the period is paid or the membership ended", "subscription_id", sub.ID, "status", outcome.After.Status, "renewal_date", data.RenewalDate)
			return nil
		}
		// CCBill's announced retry is informational and runs at CCBill:
		// OpenRails stores no schedule it does not run, and tells the
		// customer the date in the notice.
		retry := capCCBillRetryAt(nextRetryAt, outcome.After.CurrentPeriodEndsAt)
		return s.recordNotices(ctx, d, ccbillPaymentFailedNotice(outcome.After, models.NotificationData{
			Rail:               billing.RailCCBill,
			RailSubscriptionID: railSubID,
			TransactionID:      transactionID,
			FailureCode:        data.FailureCode,
			FailureReason:      data.FailureReason,
			NextAttemptAt:      retry,
		}))
	})
	if err != nil {
		return err
	}
	if unknown {
		return s.keepForSubscription(ctx, railSubID)
	}
	return nil
}

// ccbillDeclinedPeriod is the period a CCBill decline is for. CCBill dates its
// renewals by day, so a renewal date on or after the paid-through day is the
// unpaid period; an earlier one is for a period already paid.
func ccbillDeclinedPeriod(sub *models.Subscription, renewalAt *time.Time) time.Time {
	if sub.CurrentPeriodEndsAt == nil {
		return time.Time{}
	}
	paidThrough := sub.CurrentPeriodEndsAt.UTC()
	if renewalAt != nil && renewalAt.Before(paidThrough.Truncate(24*time.Hour)) {
		return renewalAt.UTC()
	}
	return paidThrough
}

// recordCCBillDecline records CCBill's declined rebill as the attempt of the
// renewal due at due (none when zero), the cycle's start as an approved
// rebill's is, naming the cycle invoice it was placed on, if any. Each answer is an attempt, once
// per transaction. CCBill's RenewalFailure states no amount or currency: the
// attempt's stay unknown, and its renewal bills its terms.
func (s *CCBillWebhookService) recordCCBillDecline(ctx context.Context, d *db.DB, sub *models.Subscription, due time.Time, invoice *uuid.UUID, transactionID string, at time.Time, answer decline.Evidence) error {
	a := payments.Attempt{
		MerchantID: sub.MerchantID, CustomerID: sub.CustomerID, PSPID: sub.PspID, Rail: string(models.RailCCBill),
		Kind: payments.AttemptKindRebill, Owner: payments.OwnerOf(sub.CollectionPolicy), ProviderSchedule: true, ObservedVia: "webhook",
		Answer: answer, TransactionID: strings.TrimSpace(transactionID), At: at, SubscriptionID: &sub.ID, PaymentMethodID: sub.PaymentMethodID,
		InvoiceID: invoice,
	}
	if !due.IsZero() {
		a.Renewal = &payments.RenewalAttempt{SubscriptionID: sub.ID, DueAt: due}
	}
	return payments.RecordAttempt(ctx, d.Gen(ctx), a)
}
