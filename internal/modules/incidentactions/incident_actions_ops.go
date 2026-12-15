package incidentactions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/modules/tax"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

func (s *Service) chargeFromNow(_ context.Context, row gen.BillingIncident, item gen.BillingIncidentItem, _ map[string]any, reason string) (itemWork, error) {
	return s.recoverRenewal(item, reason, true, row.Subject), nil
}

func (s *Service) endSubscription(ctx context.Context, row gen.BillingIncident, item gen.BillingIncidentItem, params map[string]any, reason string) (itemWork, error) {
	if row.Type == incidents.DriftWrongAccount {
		return s.endWrongAccountSubscription(ctx, row, item, params)
	}
	return s.recoverRenewal(item, reason, false, row.Subject), nil
}

func (s *Service) recoverRenewal(item gen.BillingIncidentItem, reason string, reanchor bool, subject string) itemWork {
	return func(ctx context.Context) (actionDone, error) {
		stale := actionDone{skipped: "the subscription no longer has an elapsed OpenRails renewal"}
		discarded := subject == incidents.RenewalDiscarded
		periodScoped := discarded || subject == incidents.RenewalExpired
		if discarded {
			stale.skipped = "the subscription no longer has this discarded OpenRails renewal"
		}
		key := item.Key
		if periodScoped {
			key, _, _ = strings.Cut(key, ":")
		}
		id, err := uuid.Parse(key)
		if err != nil {
			return stale, nil
		}
		sub, err := s.rt.SubscriptionRepo.GetByID(ctx, id)
		if db.IsNotFound(err) {
			return stale, nil
		}
		if err != nil {
			return actionDone{}, err
		}
		if periodScoped && (sub.CurrentPeriodEndsAt == nil || item.Key != incidents.RenewalPeriodKey(id, *sub.CurrentPeriodEndsAt)) {
			return stale, nil
		}
		if discarded && sub.CollectionPolicy == models.CollectionPolicyNMISchedule {
			if reanchor {
				return actionDone{skipped: "NMI bills this schedule independently"}, nil
			}
			if sub.Status != models.StatusPastDue || sub.CancelAtPeriodEnd || sub.CanceledAt != nil {
				return stale, nil
			}
			err = s.rt.AdminSubscriptionService.CancelSubscription(ctx, sub, reason, true, false)
			if errors.Is(err, subscriptions.ErrSubscriptionNotFound) || errors.Is(err, subscriptions.ErrSubscriptionNotActive) {
				return stale, nil
			}
			return actionDone{}, err
		}
		inProgress := actionDone{skipped: "the previous engine renewal is still being collected"}
		now := s.now()
		if sub.CollectionPolicy != models.CollectionPolicyEngine || !subscriptions.EngineRenewalDue(sub, now) {
			return stale, nil
		}
		if !reanchor {
			if !discarded {
				elapsed, err := subscriptions.EngineRenewalElapsed(ctx, s.rt.DB, sub, now)
				if err != nil {
					return actionDone{}, err
				}
				if !elapsed {
					return stale, nil
				}
			}
			collecting, err := subscriptions.RenewalCollectionInProgress(ctx, s.rt.DB.Gen(ctx), sub)
			if err != nil {
				return actionDone{}, err
			}
			if collecting {
				return inProgress, nil
			}
			err = s.rt.AdminSubscriptionService.EndElapsedRenewal(ctx, sub, reason)
			if errors.Is(err, subscriptions.ErrRenewalInProgress) {
				return inProgress, nil
			}
			if errors.Is(err, subscriptions.ErrSubscriptionNotFound) || errors.Is(err, subscriptions.ErrSubscriptionNotActive) {
				return stale, nil
			}
			if refusal := s.refusalOf(err); refusal != nil && refusal.Code == billing.CodeResourceConflict {
				current, readErr := s.rt.SubscriptionRepo.GetByID(ctx, id)
				if db.IsNotFound(readErr) || readErr == nil &&
					(current.CustomerID != sub.CustomerID || current.CollectionPolicy != sub.CollectionPolicy || current.Lifecycle() != sub.Lifecycle()) {
					return stale, nil
				}
			}
			return actionDone{}, err
		}
		pre, err := subscriptions.PrecomputeRenewalExternalTax(ctx, s.rt.DB, sub, now)
		if err != nil {
			return actionDone{}, err
		}
		var elapsed, collecting bool
		err = s.rt.DB.MerchantTx(tax.WithPrecomputed(ctx, pre), func(ctx context.Context, tx pgx.Tx) error {
			d := s.rt.DB.NewWithPgxTx(tx)
			q := d.Gen(ctx)
			_, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: sub.MerchantID, ID: sub.CustomerID})
			if db.IsNotFound(err) {
				return nil
			}
			if err != nil {
				return err
			}
			current, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, id)
			if db.IsNotFound(err) {
				return nil
			}
			if err != nil {
				return err
			}
			if current.CustomerID != sub.CustomerID || current.CollectionPolicy != models.CollectionPolicyEngine ||
				!subscriptions.EngineRenewalDue(current, now) || !current.CurrentPeriodEndsAt.Equal(*sub.CurrentPeriodEndsAt) {
				return nil
			}
			terms, err := subscriptions.PrepareRenewalTerms(ctx, d, current, now)
			if err != nil {
				return err
			}
			_, err = subscriptions.SelectEngineRenewalPeriod(terms, current.Status, now)
			if !errors.Is(err, subscriptions.ErrRenewalElapsed) {
				if err != nil || !discarded {
					return err
				}
			}
			collecting, err = subscriptions.RenewalCollectionInProgress(ctx, q, current)
			if err != nil || collecting {
				return err
			}
			elapsed = true
			if err := incidents.Applied(ctx, q, current.MerchantID); err != nil {
				return err
			}
			// A same-instant recovery still needs a fresh renewal key.
			at := now
			if discarded && at.Equal(*current.CurrentPeriodEndsAt) {
				at = at.Add(time.Microsecond)
			}
			if err := s.rt.SubscriptionLifecycleService.ReanchorRenewal(ctx, d, current, at, terms.CalendarAnchor != nil); err != nil {
				return err
			}
			return controls.QueueDue(ctx, q, current.MerchantID)
		})
		if err == nil && collecting {
			return inProgress, nil
		}
		if err == nil && !elapsed {
			return stale, nil
		}
		return actionDone{}, err
	}
}

// refundCharge re-reads the charge at its PSP, and that a duplicate
// purchase's kept one stands, then refunds it through the admin refund
// producer, admitted and keyed by the incident.
func (s *Service) refundCharge(ctx context.Context, row gen.BillingIncident, item gen.BillingIncidentItem, params map[string]any, reason string) (itemWork, error) {
	payID, err := paramTypedID(params, "refund_payment_id", billing.ParsePaymentID)
	if err != nil {
		return nil, err
	}
	if err := s.keptPurchaseStands(ctx, params); err != nil {
		return nil, err
	}
	if err := s.rereadCharge(ctx, payID.UUID()); err != nil {
		return nil, err
	}
	attempt := approvalAttempt(item)
	return func(workCtx context.Context) (actionDone, error) {
		result := map[string]any{}
		workCtx, err := s.admitRefunds(workCtx, row, []uuid.UUID{payID.UUID()}, attempt, params, reason)
		if err != nil {
			return actionDone{}, err
		}
		if err := s.refundPaymentForIncident(workCtx, row, payID.UUID(), attempt, params, reason, result); err != nil {
			return actionDone{execution: result}, err
		}
		return actionDone{execution: result, intents: s.queuedRefund(workCtx, row, payID.UUID(), attempt, result)}, nil
	}, nil
}

// keptPurchaseStands refuses the action on a duplicate purchase once the
// purchase it keeps (kept_access_id) ended, or was revoked or refunded: the
// duplicate is gone, and acting would leave the customer none.
func (s *Service) keptPurchaseStands(ctx context.Context, params map[string]any) error {
	if paramString(params, "kept_access_id") == "" {
		return nil
	}
	id, err := paramUUID(params, "kept_access_id")
	if err != nil {
		return err
	}
	access, err := s.rt.EntitlementService.GetAccessByID(ctx, id)
	switch {
	case db.IsNotFound(err):
		return factsMovedf("the purchase kept, access %s, is gone", id)
	case err != nil:
		return fmt.Errorf("re-read the purchase kept, access %s: %w", id, err)
	case !entitlements.AccessIsActiveAt(access, s.now()):
		return factsMovedf("the purchase kept, access %s, has ended", id)
	case access.PaymentID == nil:
		return nil
	}
	charge, err := s.rt.PaymentService.GetByID(ctx, *access.PaymentID)
	if err != nil {
		return err
	}
	totals, err := s.rt.PaymentService.ChargeReversals(ctx, charge.ID)
	if err != nil {
		return fmt.Errorf("re-read reversals for kept payment %s: %w", billing.PaymentID(charge.ID), err)
	}
	if totals.RefundRoom < charge.Amount {
		return factsMovedf("kept payment %s has reversals", billing.PaymentID(charge.ID))
	}
	return nil
}

// rereadCharge refuses a charge its PSP no longer holds settled, or that was
// refunded, voided or charged back there.
func (s *Service) rereadCharge(ctx context.Context, paymentID uuid.UUID) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	payment, err := s.rt.PaymentService.GetByID(ctx, paymentID)
	if err != nil {
		return paramErrorf("payment %s not found", billing.PaymentID(paymentID))
	}
	if payment.PspID == nil {
		return paramErrorf("payment %s names no PSP to refund it at", billing.PaymentID(paymentID))
	}
	standing, err := s.rt.PullClients().ReadCharge(ctx, mid, *payment.PspID, payment.TransactionID, payment.OccurredAt)
	switch {
	case errors.Is(err, reconcile.ErrUnreadable):
		return paramErrorf("payment %s's PSP cannot be read back: refund it at the provider, then dismiss the item", billing.PaymentID(paymentID))
	case err != nil:
		return fmt.Errorf("re-read charge %s at its PSP: %w", payment.TransactionID, err)
	case !standing.Settled:
		return factsMovedf("the PSP no longer holds charge %s settled", payment.TransactionID)
	case standing.Reversed:
		return factsMovedf("charge %s is already refunded, voided or charged back at the PSP", payment.TransactionID)
	}
	return nil
}

// admitRefunds admits the destructive refunds of payments a call has not
// asked for yet, binding them to the context.
func (s *Service) admitRefunds(ctx context.Context, row gen.BillingIncident, payments []uuid.UUID, attempt string, params map[string]any, reason string) (context.Context, error) {
	if s.rt.DestructiveAdmissions == nil {
		return ctx, errors.New("destructive incident admission is not wired")
	}
	var commands []destructive.Command
	for _, id := range payments {
		key := incidentRefundKey(row.ID, id, attempt)
		if found, err := s.rt.Refunds.RefundReplayed(ctx, id, key); err != nil {
			return ctx, err
		} else if found {
			continue
		}
		payment, err := s.rt.PaymentService.GetByID(ctx, id)
		if err != nil {
			return ctx, paramErrorf("refund payment %s not found", id)
		}
		request, err := incidentRefundRequest(params, reason, payment.Currency)
		if err != nil {
			return ctx, err
		}
		command, err := s.rt.Refunds.RefundCommand(ctx, id, request, key)
		if err != nil {
			return ctx, err
		}
		commands = append(commands, command)
	}
	if len(commands) == 0 {
		return ctx, nil
	}
	actions, err := s.rt.DestructiveAdmissions.AdmitBatch(ctx, commands)
	if err != nil {
		return ctx, err
	}
	return destructive.BindPreparedActions(ctx, actions), nil
}

// queuedRefund is the refund operation of payment an action queued, none
// when its refund completed or none was asked.
func (s *Service) queuedRefund(ctx context.Context, row gen.BillingIncident, payment uuid.UUID, attempt string, result map[string]any) []uuid.UUID {
	if result["refund"] != "queued" {
		return nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil
	}
	in, err := s.rt.DB.Gen(ctx).GetActionByIdempotencyKey(ctx, gen.GetActionByIdempotencyKeyParams{MerchantID: mid.UUID(),
		IdempotencyKey: intents.RefundIdempotencyKey(payment, incidentRefundKey(row.ID, payment, attempt))})
	if err != nil {
		return nil
	}
	return []uuid.UUID{in.ID}
}

// queuedCancel is the provider cancel of subscription an action's cancel
// queued, none when it queued none.
func (s *Service) queuedCancel(ctx context.Context, subscription string, result map[string]any) []uuid.UUID {
	id, err := billing.ParseSubscriptionID(subscription)
	if result["provider_cancel"] != "queued" || err != nil {
		return nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil
	}
	sub, err := s.rt.SubscriptionRepo.GetByID(ctx, id.UUID())
	if err != nil {
		return nil
	}
	typ, ok := intents.ProviderCancelType(sub)
	if !ok {
		return nil
	}
	in, err := s.rt.DB.Gen(ctx).LatestSubscriptionIntent(ctx, gen.LatestSubscriptionIntentParams{MerchantID: mid.UUID(), SubscriptionID: sub.ID, IntentType: typ})
	if err != nil {
		return nil
	}
	return []uuid.UUID{in}
}

// duplicatePlan is a duplicate subscription's cancel and refunds as its
// re-check found them.
type duplicatePlan struct {
	dupID, keptID billing.SubscriptionID
	dup           *models.Subscription
	// reviveKept is set when the winning kept subscription is locally marked
	// canceled with a non-terminal end_reason but proven still billing live at
	// its provider; executeCancelDuplicate restores it to active alongside
	// canceling dup.
	reviveKept       *models.Subscription
	keptLatestCharge *gen.GetLatestDriftStillBillingChargeRow
	keptRemote       *reconcile.RemoteSubscription
	// refunds are the charges re-read settled at their PSPs, or a CCBill
	// subscription's one charge, which DataLink refunds; atCCBill are the
	// other CCBill charges, each reported refused with why.
	refunds  []uuid.UUID
	atCCBill map[uuid.UUID]string
	// attempt is the approval's (approvalAttempt); stop, an admitted stop of a
	// duplicate already canceled locally whose provider still bills it.
	attempt     string
	stop        *destructive.Command
	stopPending bool
}

// cancelAndRefund cancels a duplicate or still-billing/unlinked schedule at its
// provider and refunds its targeted charges, each re-read at its PSP first.
// A retry keys its refunds and its provider stop to the attempt.
func (s *Service) cancelAndRefund(ctx context.Context, row gen.BillingIncident, item gen.BillingIncidentItem, params map[string]any, reason string) (itemWork, error) {
	switch row.Type {
	case incidents.DriftStillBillingCanceled:
		return s.cancelAndRefundSolo(ctx, row, item, params, reason)
	case incidents.DriftUnlinkedSchedule:
		return s.cancelAndRefundUnlinked(ctx, row, item, params, reason)
	}
	plan, err := s.checkDuplicate(ctx, row, item, params, incidents.ActionCancelAndRefund, true)
	if err != nil {
		return nil, err
	}
	return func(workCtx context.Context) (actionDone, error) {
		result := map[string]any{}
		err := s.executeCancelDuplicate(workCtx, row, plan, reason, true, result)
		return actionDone{execution: result, intents: s.queuedDuplicate(workCtx, row, plan.attempt, result)}, err
	}, nil
}

// checkDuplicate re-checks a duplicate subscription's facts, sending
// nothing: the subscription it duplicates is live (or a non-terminal canceled
// schedule proven still billing live at its provider), and when withRefunds is
// true each charge it refunds is held settled and unrefunded at its PSP. When
// withRefunds is false (cancel_provider_schedule), it requires a live provider
// schedule with no stop already queued, refusing incident_facts_moved once the
// schedule is no longer billing at the provider.
func (s *Service) checkDuplicate(ctx context.Context, row gen.BillingIncident, item gen.BillingIncidentItem, params map[string]any, action incidents.Action, withRefunds bool) (duplicatePlan, error) {
	plan := duplicatePlan{attempt: approvalAttempt(item)}
	var err error
	if plan.dupID, err = paramTypedID(params, "subscription_id", billing.ParseSubscriptionID); err != nil {
		return plan, err
	}
	if plan.keptID, err = paramTypedID(params, "kept_subscription_id", billing.ParseSubscriptionID); err != nil {
		return plan, err
	}
	if s.rt.DB == nil || s.rt.AdminSubscriptionService == nil || s.rt.SubscriptionRepo == nil || s.rt.PaymentService == nil {
		return plan, errors.New("subscription and payment services unavailable")
	}
	if s.rt.DestructiveAdmissions == nil {
		return plan, errors.New("destructive incident admission is not wired")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return plan, err
	}
	if plan.dup, err = s.rt.SubscriptionRepo.GetByID(ctx, plan.dupID.UUID()); err != nil {
		return plan, paramErrorf("duplicate subscription %s not found", plan.dupID)
	}
	kept, err := s.rt.SubscriptionRepo.GetByID(ctx, plan.keptID.UUID())
	if err != nil {
		return plan, paramErrorf("kept subscription %s not found", plan.keptID)
	}
	if !kept.Status.Live() {
		if err := s.checkRevivableKept(ctx, mid, kept, &plan); err != nil {
			return plan, err
		}
	}
	_, bills := intents.ProviderCancelType(plan.dup)
	if !withRefunds {
		if !bills {
			return plan, paramErrorf("no provider schedule bills subscription %s", plan.dupID)
		}
		if err := stopPending(ctx, s.rt.DB.Gen(ctx), plan.dup); err != nil {
			return plan, err
		}
		live, err := s.scheduleBills(ctx, mid, plan.dup)
		if err != nil {
			return plan, err
		}
		if !live {
			return plan, factsMovedf("the provider no longer bills schedule %s", plan.dup.RailSubscriptionID)
		}
		if plan.dup.Status == models.StatusEnded || plan.dup.CancelAtPeriodEnd {
			stop, err := providerStop(ctx, row, item, action, mid, plan.dup, plan.attempt)
			if err != nil {
				return plan, err
			}
			plan.stop = &stop
		}
		return plan, nil
	}
	if bills && plan.dup.Status == models.StatusEnded {
		if plan.stop, plan.stopPending, err = s.retryStop(ctx, row, item, action, mid, plan.dup, plan.attempt); err != nil {
			return plan, err
		}
	}
	if err := s.selectDuplicateRefunds(ctx, mid, kept, params, &plan); err != nil {
		return plan, err
	}
	if err := s.requireDuplicateRefundHistoryReady(ctx, mid, &plan); err != nil {
		return plan, err
	}
	if plan.dup.Status == models.StatusEnded && plan.stop == nil && !plan.stopPending && plan.reviveKept == nil && len(plan.refunds) == 0 && len(plan.atCCBill) == 0 {
		return plan, factsMovedf("schedule %s is no longer billing and no refundable duplicate charges remain", plan.dup.RailSubscriptionID)
	}
	return plan, nil
}

// requireDuplicateRefundHistoryReady refuses cancel_and_refund with zero
// refundable charges while the duplicate subscription's PSP has an open stale
// episode or has not completed catch-up, preventing a silent $0 cancel before
// provider transaction history has landed.
func (s *Service) requireDuplicateRefundHistoryReady(ctx context.Context, mid billing.MerchantID, plan *duplicatePlan) error {
	if len(plan.refunds) > 0 || len(plan.atCCBill) > 0 || plan.dup == nil || plan.dup.PspID == uuid.Nil {
		return nil
	}
	state, err := s.rt.DB.Gen(ctx).LockPSPFreshness(ctx, gen.LockPSPFreshnessParams{
		MerchantID: mid.UUID(),
		PspID:      plan.dup.PspID,
	})
	if err != nil {
		if db.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("read PSP sync state for %s: %w", plan.dupID, err)
	}
	if state.CaughtUpAt == nil || state.StaleSince != nil {
		return factsMovedf("provider transaction history for PSP %s has not finished syncing yet — wait for provider history sync, or use Cancel & delete schedule (no refund)", billing.PSPID(plan.dup.PspID))
	}
	return nil
}

// checkRevivableKept verifies that a non-live kept subscription is a
// non-terminal canceled schedule whose provider schedule is still live, so
// executeCancelDuplicate can safely revive it to keep the customer's
// older/lower-priced plan — using its latest post-cancel charge when present,
// or the live probed provider schedule when payment history has not yet landed.
func (s *Service) checkRevivableKept(ctx context.Context, mid billing.MerchantID, kept *models.Subscription, plan *duplicatePlan) error {
	if !reconcile.IsNonTerminalCanceled(kept) {
		return factsMovedf("%s, the subscription kept, has ended: dismiss this record instead", plan.keptID)
	}
	if strings.TrimSpace(kept.RailSubscriptionID) == "" {
		return factsMovedf("%s, the subscription kept, has no provider schedule: dismiss this record instead", plan.keptID)
	}
	remote, _, err := s.probeScheduleForAction(ctx, mid, kept.PspID, kept.ID, kept.RailSubscriptionID)
	if err != nil {
		return err
	}
	if !remoteScheduleLive(remote) {
		return factsMovedf("the provider no longer bills kept schedule %s: dismiss this record instead", kept.RailSubscriptionID)
	}
	if end := reconcile.CanceledEndBoundary(kept); end != nil {
		latest, lerr := s.rt.DB.Gen(ctx).GetLatestDriftStillBillingCharge(ctx, gen.GetLatestDriftStillBillingChargeParams{
			MerchantID:     mid.UUID(),
			SubscriptionID: kept.ID,
			AfterAt:        end.UTC(),
			Since:          s.now().UTC().Add(-reconcile.StillBillingActiveWindow),
		})
		if lerr == nil {
			plan.keptLatestCharge = &latest
		} else if !errors.Is(lerr, pgx.ErrNoRows) {
			return fmt.Errorf("read latest charge of kept %s: %w", plan.keptID, lerr)
		}
	}
	plan.reviveKept = kept
	plan.keptRemote = remote
	return nil
}

func (s *Service) selectDuplicateRefunds(ctx context.Context, mid billing.MerchantID, kept *models.Subscription, params map[string]any, plan *duplicatePlan) error {
	refundScope := paramString(params, "refund_scope")
	refundPayID, hasRefundPayID, err := paramOptionalTypedID(params, "refund_payment_id", billing.ParsePaymentID)
	if err != nil {
		return err
	}
	if refundScope != "" && refundScope != "latest" {
		return paramErrorf("unsupported refund_scope %q", refundScope)
	}
	return s.selectLatestDuplicateRefund(ctx, mid, kept, refundPayID, hasRefundPayID, plan)
}

// selectLatestDuplicateRefund chooses at most one charge — the single most
// recent refundable duplicate payment within IncidentRefundWindow (31d), and
// not before kept's start when dup is still live.
func (s *Service) selectLatestDuplicateRefund(ctx context.Context, mid billing.MerchantID, kept *models.Subscription, refundPayID billing.PaymentID, hasRefundPayID bool, plan *duplicatePlan) error {
	since := s.now().UTC().Add(-reconcile.IncidentRefundWindow)
	if kept != nil && plan.dup != nil && plan.dup.Status != models.StatusEnded {
		keptSince := kept.CreatedAt.UTC()
		if kept.StartedAt != nil {
			keptSince = kept.StartedAt.UTC()
		}
		if keptSince.After(since) {
			since = keptSince
		}
	}
	if hasRefundPayID {
		pay, err := s.rt.PaymentService.GetByID(ctx, refundPayID.UUID())
		if err != nil {
			return paramErrorf("refund payment %s not found", refundPayID)
		}
		if pay.SubscriptionID == nil || *pay.SubscriptionID != plan.dup.ID {
			return paramErrorf("refund payment %s does not belong to duplicate subscription %s", refundPayID, plan.dupID)
		}
		if pay.Amount <= 0 || pay.ReversalKind != nil {
			return paramErrorf("refund payment %s is not a refundable charge", refundPayID)
		}
		if pay.OccurredAt.Before(since) {
			return nil
		}
		room, err := s.rt.PaymentService.RefundRoom(ctx, pay)
		if err != nil {
			return fmt.Errorf("read refund total for %s: %w", refundPayID, err)
		}
		return s.addRefundableCharge(ctx, pay.ID, pay.Amount, pay.Amount-room, models.DerefStr(pay.Rail), plan)
	}
	var afterAt *time.Time
	if plan.dup.Status == models.StatusEnded {
		afterAt = reconcile.CanceledEndBoundary(plan.dup)
	}
	charges, err := s.rt.DB.Gen(ctx).ListDriftRefundableCharges(ctx, gen.ListDriftRefundableChargesParams{
		MerchantID:     mid.UUID(),
		SubscriptionID: plan.dup.ID,
		Since:          since,
		AfterAt:        afterAt,
	})
	if err != nil {
		return fmt.Errorf("read recent charges of %s: %w", plan.dupID, err)
	}
	for _, c := range charges {
		if c.Amount <= c.Returned || c.OccurredAt.Before(since) {
			continue
		}
		return s.addRefundableCharge(ctx, c.ID, c.Amount, c.Returned, models.DerefStr(c.Rail), plan)
	}
	return nil
}

func (s *Service) addRefundableCharge(ctx context.Context, id uuid.UUID, amount, returned int64, rail string, plan *duplicatePlan) error {
	switch {
	case amount <= returned:
		return nil
	case rail == string(models.RailCCBill):
		if why := s.rt.Refunds.CCBillRefundable(ctx, id); why != nil {
			if plan.atCCBill == nil {
				plan.atCCBill = map[uuid.UUID]string{}
			}
			plan.atCCBill[id] = why.Error()
			return nil
		}
		plan.refunds = append(plan.refunds, id)
	default:
		if err := s.rereadCharge(ctx, id); err != nil {
			return err
		}
		plan.refunds = append(plan.refunds, id)
	}
	return nil
}

// retryStop prepares a provider stop for dup when dup is already canceled
// locally: none while another stop of it may still run (pending=true), or once
// its provider no longer bills it.
func (s *Service) retryStop(ctx context.Context, row gen.BillingIncident, item gen.BillingIncidentItem, action incidents.Action, mid billing.MerchantID, dup *models.Subscription, attempt string) (*destructive.Command, bool, error) {
	var moved *factsMoved
	if err := stopPending(ctx, s.rt.DB.Gen(ctx), dup); errors.As(err, &moved) {
		return nil, true, nil
	} else if err != nil {
		return nil, false, err
	}
	live, err := s.scheduleBills(ctx, mid, dup)
	if err != nil || !live {
		return nil, false, err
	}
	stop, err := providerStop(ctx, row, item, action, mid, dup, attempt)
	if err != nil {
		return nil, false, err
	}
	return &stop, false, nil
}

// executeCancelDuplicate cancels a subscription that bills one account a
// second time beside the one kept (one customer, or customers sharing an
// email: each keeps its own), now and as the merchant's, or stops its provider
// schedule when already canceled locally, revives kept when kept is a
// still-billing non-terminal canceled schedule, and when withRefunds is true
// refunds the charges its check re-read, keyed to the approval's attempt. The
// cancel and refunds are admitted together. While destructive provider actions
// are disarmed the cancel lands and its provider stop waits for arming; while
// writes are read-only the stop and any refunds wait on the intent ledger: the
// approval stands and the writes are held. Each refund's outcome is reported;
// one the provider refuses leaves the others standing.
func (s *Service) executeCancelDuplicate(ctx context.Context, incident gen.BillingIncident, plan duplicatePlan, notes string, withRefunds bool, result map[string]any) error {
	dup, dupID, keptID, refunds, atCCBill := plan.dup, plan.dupID, plan.keptID, plan.refunds, plan.atCCBill
	reason := "duplicate of " + keptID.String() + " (incident " + billing.IncidentID(incident.ID).String() + ")"
	if notes != "" {
		reason += ": " + notes
	}
	request := billing.RefundPaymentParams{Full: true, Reason: reason, RefundReason: billing.RefundDuplicate}

	var commands []destructive.Command
	if dup.Status != models.StatusEnded {
		command, err := subscriptions.CancellationCommand(ctx, dup, reason, true, false, false)
		if err != nil {
			return err
		}
		commands = append(commands, command)
	}
	if plan.stop != nil {
		commands = append(commands, *plan.stop)
	}
	if withRefunds {
		for _, id := range refunds {
			key := incidentRefundKey(incident.ID, id, plan.attempt)
			if found, err := s.rt.Refunds.RefundReplayed(ctx, id, key); err != nil {
				return err
			} else if found {
				continue
			}
			command, err := s.rt.Refunds.RefundCommand(ctx, id, request, key)
			if err != nil {
				return err
			}
			commands = append(commands, command)
		}
	}
	if len(commands) > 0 {
		actions, err := s.rt.DestructiveAdmissions.AdmitBatch(ctx, commands)
		if err != nil {
			return err
		}
		ctx = destructive.BindPreparedActions(ctx, actions)
	}

	result["subscription_id"], result["kept_subscription_id"] = dupID.String(), keptID.String()
	if dup.Status == models.StatusEnded {
		result["cancel"] = "noop_already_canceled"
		if plan.stop != nil {
			if _, err := s.stopProviderSchedule(ctx, incident, *plan.stop, dup, notes); err != nil {
				return fmt.Errorf("stop %s at its provider: %w", dupID, err)
			}
			result["provider_cancel"] = "queued"
		}
	} else {
		if err := s.rt.AdminSubscriptionService.CancelDuplicate(ctx, dup, reason); err != nil {
			return fmt.Errorf("cancel %s: %w", dupID, err)
		}
		result["cancel"] = "canceled"
		if plan.stop != nil {
			if _, err := s.stopProviderSchedule(ctx, incident, *plan.stop, dup, notes); err != nil {
				return fmt.Errorf("stop %s at its provider: %w", dupID, err)
			}
			result["provider_cancel"] = "queued"
		} else if dup.RailSubscriptionID != "" {
			result["provider_cancel"] = "queued"
		}
	}
	if plan.reviveKept != nil && (plan.keptLatestCharge != nil || plan.keptRemote != nil) {
		lc := subscriptions.NewSubscriptionLifecycleService(s.rt.DB, nil, nil, nil, nil, s.rt.Clock)
		lc.SetConfig(s.rt.Config)
		var revived bool
		var err error
		if plan.keptLatestCharge != nil {
			revived, err = reconcile.ReviveStillBillingSubscription(
				ctx, s.rt.DB, lc, plan.reviveKept.ID,
				plan.keptLatestCharge.OccurredAt, plan.keptLatestCharge.InvoiceID, nil, s.now(), true,
			)
		} else {
			revived, err = reconcile.ReviveDriftSubscription(
				ctx, s.rt.DB, lc, plan.reviveKept.ID,
				time.Time{}, nil, plan.keptRemote, s.now(),
			)
		}
		if err != nil {
			return fmt.Errorf("revive kept subscription %s: %w", keptID, err)
		}
		result["kept_revived"] = revived
	}
	if !withRefunds {
		return nil
	}
	outcomes := make([]map[string]any, 0, len(refunds)+len(atCCBill))
	defer func() { result["refunds"] = outcomes }()
	for id, why := range atCCBill {
		outcomes = append(outcomes, map[string]any{"payment_id": billing.PaymentID(id).String(), "refund": "refused", "error": why})
	}
	for _, id := range refunds {
		outcome := map[string]any{"payment_id": billing.PaymentID(id).String()}
		refund, settled, err := s.rt.Refunds.ExecuteRefund(ctx, id, request, incidentRefundKey(incident.ID, id, plan.attempt))
		var refused *api.APIError
		switch {
		case err != nil && (s.refusalOf(err) != nil || errors.As(err, &refused)):
			outcome["refund"], outcome["error"] = "refused", err.Error()
		case err != nil:
			outcomes = append(outcomes, outcome)
			return fmt.Errorf("refund payment %s: %w", billing.PaymentID(id), err)
		case !settled:
			outcome["refund"] = "queued"
		default:
			outcome["refund"] = "completed"
		}
		if refund != nil {
			outcome["amount"] = strconv.FormatInt(-refund.Amount, 10)
		}
		outcomes = append(outcomes, outcome)
	}
	return nil
}

// queuedDuplicate is every operation a duplicate's cancel queued: its
// refunds, keyed to attempt, and its provider cancel.
func (s *Service) queuedDuplicate(ctx context.Context, row gen.BillingIncident, attempt string, result map[string]any) []uuid.UUID {
	subscription, _ := result["subscription_id"].(string)
	out := s.queuedCancel(ctx, subscription, result)
	refunds, _ := result["refunds"].([]map[string]any)
	for _, o := range refunds {
		id, _ := o["payment_id"].(string)
		if pay, err := billing.ParsePaymentID(id); err == nil {
			out = append(out, s.queuedRefund(ctx, row, pay.UUID(), attempt, o)...)
		}
	}
	return out
}

// cancelProviderSchedule stops an item's provider schedule without issuing any
// refund: on drift.duplicate_billing it cancels the duplicate subscription
// (locally if still active, and at its provider) beside its kept subscription;
// on drift.unlinked_schedule it queues an unlinked provider stop; on
// drift.terms_mismatch it cancels the live subscription and stops its provider
// schedule; on drift.still_billing_canceled it re-reads the ended
// subscription's schedule at its provider and queues its stop there.
func (s *Service) cancelProviderSchedule(ctx context.Context, row gen.BillingIncident, item gen.BillingIncidentItem, params map[string]any, reason string) (itemWork, error) {
	switch row.Type {
	case incidents.DriftDuplicateBilling:
		plan, err := s.checkDuplicate(ctx, row, item, params, incidents.ActionCancelProviderSchedule, false)
		if err != nil {
			return nil, err
		}
		return func(workCtx context.Context) (actionDone, error) {
			result := map[string]any{}
			err := s.executeCancelDuplicate(workCtx, row, plan, reason, false, result)
			return actionDone{execution: result, intents: s.queuedDuplicate(workCtx, row, plan.attempt, result)}, err
		}, nil
	case incidents.DriftUnlinkedSchedule:
		return s.cancelUnlinkedSchedule(ctx, row, item, params, reason)
	case incidents.DriftTermsMismatch:
		return s.cancelLiveSchedule(ctx, row, item, params, reason)
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	subID, err := itemSubscription(item, params)
	if err != nil {
		return nil, err
	}
	sub, err := s.rt.SubscriptionRepo.GetByID(ctx, subID)
	if err != nil {
		return nil, paramErrorf("subscription %s not found", billing.SubscriptionID(subID))
	}
	if sub.Status.Live() {
		return nil, factsMovedf("subscription %s is live again", billing.SubscriptionID(subID))
	}
	if _, ok := intents.ProviderCancelType(sub); !ok {
		return nil, paramErrorf("no provider schedule bills subscription %s", billing.SubscriptionID(subID))
	}
	if err := stopPending(ctx, s.rt.DB.Gen(ctx), sub); err != nil {
		return nil, err
	}
	live, err := s.scheduleBills(ctx, mid, sub)
	if err != nil {
		return nil, err
	}
	if !live {
		return nil, factsMovedf("the provider no longer bills schedule %s", sub.RailSubscriptionID)
	}
	if s.rt.DestructiveAdmissions == nil {
		return nil, errors.New("destructive incident admission is not wired")
	}
	command, err := providerStop(ctx, row, item, incidents.ActionCancelProviderSchedule, mid, sub, approvalAttempt(item))
	if err != nil {
		return nil, err
	}
	return func(workCtx context.Context) (actionDone, error) {
		intent, err := s.stopProviderSchedule(workCtx, row, command, sub, reason)
		if err != nil {
			return actionDone{}, err
		}
		return actionDone{execution: map[string]any{"subscription_id": command.Target, "provider_cancel": "queued"}, intents: []uuid.UUID{intent}}, nil
	}, nil
}

// scheduleBills re-reads at its provider whether sub's schedule still bills;
// a PSP that cannot be read back, or a schedule it states no status for,
// refuses.
func (s *Service) scheduleBills(ctx context.Context, mid billing.MerchantID, sub *models.Subscription) (bool, error) {
	live, err := s.rt.PullClients().ScheduleLive(ctx, mid, sub)
	switch {
	case errors.Is(err, reconcile.ErrUnreadable):
		return false, paramErrorf("its PSP cannot be read back: stop schedule %s at the provider, then dismiss the item", sub.RailSubscriptionID)
	case errors.Is(err, reconcile.ErrNoStatus):
		return false, paramErrorf("its provider states no status for schedule %s: stop it there if it bills, then dismiss the item", sub.RailSubscriptionID)
	case err != nil:
		return false, fmt.Errorf("re-read schedule %s at its provider: %w", sub.RailSubscriptionID, err)
	}
	return live, nil
}

// stopPending refuses a stop of sub's provider schedule while another may
// still run (a customer's deferred delete, a cancel's): it would be a second.
func stopPending(ctx context.Context, q *gen.Queries, sub *models.Subscription) error {
	id, err := q.PendingProviderStop(ctx, gen.PendingProviderStopParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil
	case err != nil:
		return fmt.Errorf("read the pending stops of %s: %w", billing.SubscriptionID(sub.ID), err)
	}
	return factsMovedf("a stop of schedule %s is queued already (operation %s)", sub.RailSubscriptionID, billing.ProviderOperationID(id))
}

// providerStop is the person's admitted stop of sub's provider schedule for
// an item of the incident, by action: keyed on the item and its target, and
// on attempt for a retry. A replay finds the stop it queued; a retry is a
// new admission, whose id keys a stop of its own (intents.ProviderCancelKey).
func providerStop(ctx context.Context, row gen.BillingIncident, item gen.BillingIncidentItem, action incidents.Action, mid billing.MerchantID, sub *models.Subscription, attempt string) (destructive.Command, error) {
	actor, err := destructive.ActorFromContext(ctx)
	if err != nil {
		return destructive.Command{}, err
	}
	target := billing.SubscriptionID(sub.ID).String()
	digest := destructive.Digest([]any{row.ID, item.Key, target})
	key := "incident:" + string(action) + ":" + digest
	if attempt != "" {
		key += ":after:" + attempt
	}
	return destructive.Command{MerchantID: mid.UUID(), Kind: destructive.CancelSubscription, Target: target, Units: 1, Actor: actor, Digest: digest, Key: key}, nil
}

// stopProviderSchedule queues the stop of sub's provider schedule under
// command, unless its subscription is live again, and answers the operation:
// the one command queued before, on a replay. Another person's approval of
// the same stop answers resource_conflict.
func (s *Service) stopProviderSchedule(ctx context.Context, row gen.BillingIncident, command destructive.Command, sub *models.Subscription, reason string) (uuid.UUID, error) {
	var intent uuid.UUID
	err := destructive.RunLocal(ctx, s.rt.DB, s.rt.DestructiveAdmissions, command, func(ctx context.Context, _ pgx.Tx, txdb *db.DB) (bool, error) {
		locked, err := subscriptions.NewSubscriptionRepo(txdb).GetByIDForUpdate(ctx, sub.ID)
		if err != nil {
			return false, err
		}
		if locked.Status.Live() {
			return false, factsMovedf("subscription %s is live again", billing.SubscriptionID(sub.ID))
		}
		// The stop this admission queued before: a replay.
		if key, ok := intents.ProviderCancelKey(ctx, locked); ok {
			in, err := txdb.Gen(ctx).GetActionByIdempotencyKey(ctx, gen.GetActionByIdempotencyKeyParams{MerchantID: command.MerchantID, IdempotencyKey: key})
			if err == nil {
				intent = in.ID
				return false, nil
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return false, err
			}
		}
		if err := stopPending(ctx, txdb.Gen(ctx), locked); err != nil {
			return false, err
		}
		why := "incident " + billing.IncidentID(row.ID).String() + ": " + reason
		if err := intents.NewProviderCancelScheduler(txdb, intents.OriginAdmin, why).ScheduleProviderCancel(ctx, locked, s.now()); err != nil {
			return false, err
		}
		key, _ := intents.ProviderCancelKey(ctx, locked)
		in, err := txdb.Gen(ctx).GetActionByIdempotencyKey(ctx, gen.GetActionByIdempotencyKeyParams{MerchantID: command.MerchantID, IdempotencyKey: key})
		if err != nil {
			return false, fmt.Errorf("read the queued provider cancel: %w", err)
		}
		intent = in.ID
		return true, nil
	})
	if errors.Is(err, destructive.ErrConflict) {
		return uuid.Nil, api.Coded(billing.CodeResourceConflict, "another person approved this item's stop: read the incident again")
	}
	return intent, err
}

// itemSubscription is the subscription an item names: its params', else its
// key ("<uuid>" or "subscription:<uuid>").
func itemSubscription(item gen.BillingIncidentItem, params map[string]any) (uuid.UUID, error) {
	if id, ok, err := paramOptionalTypedID(params, "subscription_id", billing.ParseSubscriptionID); err != nil || ok {
		return id.UUID(), err
	}
	id, err := uuid.Parse(strings.TrimPrefix(item.Key, "subscription:"))
	if err != nil {
		return uuid.Nil, paramErrorf("item %s names no subscription", item.Key)
	}
	return id, nil
}

// revokeAccess ends one product-access window (as of a time), or what a
// live subscription grants.
func (s *Service) revokeAccess(ctx context.Context, _ gen.BillingIncident, item gen.BillingIncidentItem, params map[string]any, _ string) (itemWork, error) {
	if _, ok := params["access_id"]; ok {
		if _, err := paramUUID(params, "access_id"); err != nil {
			return nil, err
		}
		return func(workCtx context.Context) (actionDone, error) {
			result := map[string]any{}
			return actionDone{execution: result}, s.executeRevokeProductAccess(workCtx, params, result)
		}, nil
	}
	subID, err := itemSubscription(item, params)
	if err != nil {
		return nil, err
	}
	customer, err := paramUUID(params, "customer_id")
	if err != nil {
		return nil, err
	}
	sub, err := s.rt.SubscriptionRepo.GetByID(ctx, subID)
	if err != nil {
		return nil, paramErrorf("subscription %s not found", billing.SubscriptionID(subID))
	}
	if !sub.Status.Live() {
		return nil, factsMovedf("subscription %s has ended", billing.SubscriptionID(subID))
	}
	return func(workCtx context.Context) (actionDone, error) {
		now := s.now().UTC()
		mid, err := merchant.Require(workCtx)
		if err != nil {
			return actionDone{}, err
		}
		lc := subscriptions.NewSubscriptionLifecycleService(s.rt.DB, nil, nil, nil, nil, s.rt.Clock)
		if err := s.rt.DB.MerchantTx(workCtx, func(ctx context.Context, tx pgx.Tx) error {
			txdb := s.rt.DB.NewWithPgxTx(tx)
			tq := txdb.Gen(ctx)
			if _, err := tq.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: customer}); err != nil {
				return err
			}
			cur, err := subscriptions.NewSubscriptionRepo(txdb).GetByIDForUpdate(ctx, subID)
			if err != nil {
				return err
			}
			if err := lc.ApplyLocalCancellation(ctx, txdb, cur, subscriptions.LocalCancellation{
				EndedAt:      now,
				EndReason:    models.EndReasonChargeback,
				RevokeReason: models.AccessRevokeChargeback,
				RevokeAsOf:   now,
				Requested:    true,
			}); err != nil {
				return err
			}
			return incidents.Applied(ctx, tq, mid.UUID())
		}); err != nil {
			return actionDone{}, err
		}
		if err := failpoint.Hit(workCtx, failpoint.Site{Point: failpoint.Committed, Kind: "revoke_subscription_access", Subscription: subID}); err != nil {
			return actionDone{}, err
		}
		return actionDone{execution: map[string]any{"subscription_id": billing.SubscriptionID(subID).String(), "access": "revoked"}}, nil
	}, nil
}

// grantAccess grants the product the item names free.
func (s *Service) grantAccess(_ context.Context, row gen.BillingIncident, item gen.BillingIncidentItem, params map[string]any, _ string) (itemWork, error) {
	if _, err := paramUUID(params, "customer_id"); err != nil {
		return nil, err
	}
	if _, err := paramTypedID(params, "product_id", billing.ParseProductID); err != nil {
		return nil, err
	}
	return func(workCtx context.Context) (actionDone, error) {
		result := map[string]any{}
		return actionDone{execution: result}, s.executeGrantProduct(workCtx, row, item.Key, params, result)
	}, nil
}

// cancelOperation cancels the provider operation an item names, unless it
// may have reached its provider.
func (s *Service) cancelOperation(_ context.Context, _ gen.BillingIncident, item gen.BillingIncidentItem, _ map[string]any, reason string) (itemWork, error) {
	id, err := uuid.Parse(item.Key)
	if err != nil {
		return nil, paramErrorf("item %s names no provider operation", item.Key)
	}
	return func(workCtx context.Context) (actionDone, error) {
		workCtx = destructive.BindAdmissions(workCtx, s.rt.DestructiveAdmissions)
		out, err := intents.NewStore(s.rt.DB).Cancel(workCtx, intents.CancelRequest{Filter: intents.CancelFilter{IDs: []uuid.UUID{id}}, Reason: reason})
		if err != nil {
			return actionDone{}, err
		}
		op := billing.ProviderOperationID(id).String()
		if len(out.Canceled) == 0 {
			return actionDone{skipped: "operation " + op + " may be running or have reached its provider: it is read back there"}, nil
		}
		return actionDone{execution: map[string]any{"operation_id": op, "canceled": true}}, nil
	}, nil
}

// confirmSale settles the unresolved NMI card sale item names as charged by
// the transaction a person names, through the operator resolution `openrails
// intents resolve --receipt` runs: NMI must show it as the sale's approval.
func (s *Service) confirmSale(ctx context.Context, _ gen.BillingIncident, item gen.BillingIncidentItem, params map[string]any, reason string) (itemWork, error) {
	return s.settleSale(ctx, item, intents.Resolution{ProviderReference: paramString(params, "transaction_id"), Reason: reason})
}

// releaseSale releases the unresolved NMI card sale item names as not
// charged, through the operator resolution `openrails intents resolve
// --not-executed` runs: NMI's order search must show no sale, or its
// definitive decline.
func (s *Service) releaseSale(ctx context.Context, _ gen.BillingIncident, item gen.BillingIncidentItem, _ map[string]any, reason string) (itemWork, error) {
	return s.settleSale(ctx, item, intents.Resolution{NotExecuted: true, Reason: reason})
}

func (s *Service) settleSale(ctx context.Context, item gen.BillingIncidentItem, resolution intents.Resolution) (itemWork, error) {
	id, err := uuid.Parse(item.Key)
	if err != nil {
		return nil, paramErrorf("item %s names no provider operation", item.Key)
	}
	sale, err := intents.NewStore(s.rt.DB).Get(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("load operation %s: %w", item.Key, err)
	}
	if sale.IntentType != payments.TypeCardSale || sale.Rail != string(models.RailNMI) {
		return nil, paramErrorf("operation %s is no NMI card sale", item.Key)
	}
	if sale.Status != intents.StatusUnknownNeedsVerify {
		return nil, factsMovedf("sale %s is %s", item.Key, sale.Status)
	}
	resolution.Actor = billingauth.ActorIdentity(ctx)
	return func(workCtx context.Context) (actionDone, error) {
		settled, err := s.rt.Intents().Resolve(workCtx, id, resolution)
		switch {
		case errors.Is(err, intents.ErrResolutionNotUnknown), errors.Is(err, intents.ErrResolutionBusy):
			return actionDone{}, factsMovedf("the sale is settled or being read at NMI: %v", err)
		case errors.Is(err, intents.ErrResolutionRejected):
			return actionDone{}, paramErrorf("%v", err)
		case err != nil:
			return actionDone{}, err
		case settled.Status != intents.StatusSucceeded && settled.Status != intents.StatusFailedTerminal:
			// Booked with work left (a card still to store), or not settled:
			// the operation says which; the record clears only when it booked.
			why := ""
			if settled.LastFailureReason != nil {
				why = ": " + *settled.LastFailureReason
			}
			return actionDone{skipped: fmt.Sprintf("the sale is %s%s", settled.Status, why)}, nil
		}
		return actionDone{execution: map[string]any{"operation_id": billing.ProviderOperationID(id).String(), "status": settled.Status}}, nil
	}, nil
}

// nmiSaleItem reports whether an unresolved sale item is an NMI sale's,
// whose evidence names its NMI order reference.
func nmiSaleItem(item gen.BillingIncidentItem) bool {
	var body struct {
		OrderReference string `json:"order_reference"`
	}
	return json.Unmarshal(item.Body, &body) == nil && body.OrderReference != ""
}

// executeRevokeProductAccess revokes one product-access window as of a time.
func (s *Service) executeRevokeProductAccess(ctx context.Context, params map[string]any, result map[string]any) error {
	svc, err := s.productAccess()
	if err != nil {
		return err
	}
	accessID, err := paramUUID(params, "access_id")
	if err != nil {
		return err
	}
	var asOf *time.Time
	if raw := paramString(params, "as_of"); raw != "" {
		parsed, perr := time.Parse(time.RFC3339, raw)
		if perr != nil {
			return paramErrorf("recommendation param \"as_of\" must be RFC3339: %s", raw)
		}
		t := parsed.UTC()
		asOf = &t
	}
	access, err := s.rt.EntitlementService.GetAccessByID(ctx, accessID)
	if err != nil {
		return paramErrorf("product access %s not found", accessID)
	}
	if access.RevokedAt != nil {
		result["revoke"] = "noop_already_revoked"
		return nil
	}
	if _, err := svc.RevokeProductAccessAsOf(ctx, accessID, models.AccessRevokeAdmin, asOf); err != nil {
		return fmt.Errorf("revoke product access %s: %w", accessID, err)
	}
	result["revoke"] = "revoked"
	result["access_id"] = accessID.String()
	return nil
}

// executeGrantProduct grants the product free (makes freeloader access
// legitimate), once per incident.
func (s *Service) executeGrantProduct(ctx context.Context, incident gen.BillingIncident, item string, params map[string]any, result map[string]any) error {
	svc, err := s.productAccess()
	if err != nil {
		return err
	}
	customerID, err := paramUUID(params, "customer_id")
	if err != nil {
		return err
	}
	productID, err := paramTypedID(params, "product_id", billing.ParseProductID)
	if err != nil {
		return err
	}
	admin, ok := billingauth.StaffFromContext(ctx)
	if !ok {
		return errors.New("missing admin identity")
	}
	grant := entitlements.Grant{CustomerID: customerID, ProductID: productID.UUID(), Reason: models.GrantReasonStaff, Actor: admin.Subject, IdempotencyKey: fmt.Sprintf("incident:%s:%d:%s", incident.ID, incident.Episode, item)}
	if reason := paramString(params, "reason"); reason != "" {
		grant.Note = &reason
		result["reason"] = reason
	}
	window, created, err := svc.GrantProduct(ctx, grant)
	if err != nil {
		return fmt.Errorf("grant product: %w", err)
	}
	result["access_id"] = window.ID.String()
	result["grant_created"] = created
	return nil
}

// refundPaymentForIncident refunds through the admin refund producer, as POST
// /v1/payments/{id}/refunds does, keyed by the incident and attempt
// (incidentRefundKey).
func (s *Service) refundPaymentForIncident(ctx context.Context, incident gen.BillingIncident, paymentID uuid.UUID, attempt string, params map[string]any, reason string, result map[string]any) error {
	if s.rt.PaymentService == nil {
		return errors.New("payment service unavailable")
	}
	payment, err := s.rt.PaymentService.GetByID(ctx, paymentID)
	if err != nil {
		return paramErrorf("refund payment %s not found", paymentID)
	}
	request, err := incidentRefundRequest(params, reason, payment.Currency)
	if err != nil {
		return err
	}
	idempotencyKey := incidentRefundKey(incident.ID, paymentID, attempt)
	refund, settled, err := s.rt.Refunds.ExecuteRefund(ctx, paymentID, request, idempotencyKey)
	if err != nil {
		return fmt.Errorf("refund payment %s: %w", paymentID, err)
	}
	result["refund_payment_id"] = billing.PaymentID(paymentID).String()
	if refund != nil {
		result["refund_amount"] = strconv.FormatInt(-refund.Amount, 10)
	}
	if refund != nil {
		result["refund_id"] = refund.ID.String()
	}
	// 201 = executed inline; 202 = queued on the durable intent ledger (the
	// scheduled executor/verifier owns completion — effectively-once).
	if !settled {
		result["refund"] = "queued"
	} else {
		result["refund"] = "completed"
	}
	return nil
}

// incidentRefundKey keys an incident's refund of payment: its first
// approval's, or a retry's after the failed approval whose last operation
// attempt names, so the retry reserves and sends a refund of its own while
// concurrent retries of one failure share one.
func incidentRefundKey(incident, payment uuid.UUID, attempt string) string {
	key := "incident:" + incident.String() + ":refund:" + payment.String()
	if attempt != "" {
		key += ":after:" + attempt
	}
	return key
}

// approvalAttempt is the attempt an approval of item is: none for its first,
// else its failed approval's last operation (a retry runs only once every
// one failed: recorded).
func approvalAttempt(item gen.BillingIncidentItem) string {
	if item.Action == nil || len(item.IntentIds) == 0 {
		return ""
	}
	return item.IntentIds[len(item.IntentIds)-1].String()
}

// incidentRefundRequest is the refund a recommendation's params ask of a
// payment in currency: its amount, native units in the evidence, as the
// request's decimal.
func incidentRefundRequest(params map[string]any, reason, currency string) (billing.RefundPaymentParams, error) {
	request := billing.RefundPaymentParams{Full: true, Reason: reason}
	if raw, ok := params["amount"]; ok && raw != nil {
		native, err := paramAmount(raw)
		if err != nil {
			return request, err
		}
		amount, err := moneyutil.FormatMoney(native, currency)
		if err != nil {
			return request, err
		}
		request = billing.RefundPaymentParams{Amount: amount, Reason: reason}
	}
	if keep, ok := params["keep_access"].(bool); ok {
		request.KeepAccess = keep
	}
	if why := billing.RefundReason(paramString(params, "refund_reason")); why != "" {
		request.RefundReason = why
	}
	return request, nil
}
