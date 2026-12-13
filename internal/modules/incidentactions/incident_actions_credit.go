package incidentactions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/billingfact"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

type creditAndTakeoverPlan struct {
	dupPlan         duplicatePlan
	kept            *models.Subscription
	needsTakeover   bool
	currency        string
	overlapNetTotal int64
}

// creditAndTakeover handles drift.duplicate_billing by canceling the duplicate
// subscription, taking over an eligible kept NMI schedule to engine billing
// (strictly operator-triggered, delete-before-flip), minting a same-currency
// fiat prepaid credit grant for the full overlap overpayment on kept's
// customer, persisting billing.duplicate_resolutions, and queuing a customer
// notice.
func (s *Service) creditAndTakeover(ctx context.Context, row gen.BillingIncident, item gen.BillingIncidentItem, params map[string]any, reason string) (itemWork, error) {
	if row.Type != incidents.DriftDuplicateBilling {
		return nil, paramErrorf("credit_and_takeover only applies to drift.duplicate_billing")
	}
	plan, err := s.checkCreditAndTakeover(ctx, row, item, params)
	if err != nil {
		return nil, err
	}
	return func(workCtx context.Context) (actionDone, error) {
		return s.executeCreditAndTakeover(workCtx, row, plan, reason)
	}, nil
}

func (s *Service) checkCreditAndTakeover(ctx context.Context, row gen.BillingIncident, item gen.BillingIncidentItem, params map[string]any) (creditAndTakeoverPlan, error) {
	var plan creditAndTakeoverPlan
	plan.dupPlan = duplicatePlan{attempt: approvalAttempt(item)}
	var err error
	if plan.dupPlan.dupID, err = paramTypedID(params, "subscription_id", billing.ParseSubscriptionID); err != nil {
		return plan, err
	}
	if plan.dupPlan.keptID, err = paramTypedID(params, "kept_subscription_id", billing.ParseSubscriptionID); err != nil {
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
	q := s.rt.DB.Gen(ctx)
	if _, err := q.GetDuplicateResolutionByDuplicateSub(ctx, gen.GetDuplicateResolutionByDuplicateSubParams{
		MerchantID:              mid.UUID(),
		DuplicateSubscriptionID: plan.dupPlan.dupID.UUID(),
	}); err == nil {
		return plan, factsMovedf("duplicate subscription %s already has a credit resolution", plan.dupPlan.dupID)
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return plan, err
	}

	dup, err := s.rt.SubscriptionRepo.GetByID(ctx, plan.dupPlan.dupID.UUID())
	if err != nil {
		return plan, paramErrorf("duplicate subscription %s not found", plan.dupPlan.dupID)
	}
	kept, err := s.rt.SubscriptionRepo.GetByID(ctx, plan.dupPlan.keptID.UUID())
	if err != nil {
		return plan, paramErrorf("kept subscription %s not found", plan.dupPlan.keptID)
	}
	plan.dupPlan.dup = dup
	plan.kept = kept

	if kept.Status != models.StatusActive || kept.CancelAtPeriodEnd {
		return plan, factsMovedf("kept subscription %s must be active and not scheduled to cancel", plan.dupPlan.keptID)
	}
	switch {
	case kept.CollectionPolicy == models.CollectionPolicyEngine && (kept.Rail == models.RailNMI || kept.Rail == models.RailStripe):
		plan.needsTakeover = false
	case kept.CollectionPolicy == models.CollectionPolicyNMISchedule && kept.Rail == models.RailNMI && strings.TrimSpace(kept.RailSubscriptionID) != "":
		plan.needsTakeover = true
	default:
		return plan, paramErrorf("kept subscription %s (%s/%s) does not support engine prepaid credit billing", plan.dupPlan.keptID, kept.Rail, kept.CollectionPolicy)
	}

	// Resolve currencies for both legs and require same fiat currency.
	keptCurrency, err := s.subscriptionCurrency(ctx, kept)
	if err != nil {
		return plan, err
	}
	dupCurrency, err := s.subscriptionCurrency(ctx, dup)
	if err != nil {
		return plan, err
	}
	if keptCurrency == "" || moneyutil.RequireFiatCurrency(keptCurrency) != nil {
		return plan, paramErrorf("kept subscription %s has no supported fiat currency", plan.dupPlan.keptID)
	}
	if dupCurrency != "" && !strings.EqualFold(keptCurrency, dupCurrency) {
		return plan, paramErrorf("duplicate subscription %s (%s) and kept subscription %s (%s) do not share the same currency", plan.dupPlan.dupID, dupCurrency, plan.dupPlan.keptID, keptCurrency)
	}
	plan.currency = keptCurrency

	// Compute full overlap overpayment across all charges on dup since kept started.
	since := kept.CreatedAt.UTC()
	if kept.StartedAt != nil {
		since = kept.StartedAt.UTC()
	}
	charges, err := q.DuplicateSubscriptionCharges(ctx, gen.DuplicateSubscriptionChargesParams{
		MerchantID:     mid.UUID(),
		SubscriptionID: dup.ID,
		Since:          since,
	})
	if err != nil {
		return plan, fmt.Errorf("read duplicate overlap charges for %s: %w", plan.dupPlan.dupID, err)
	}
	var overlapNet int64
	for _, c := range charges {
		if !strings.EqualFold(c.Currency, keptCurrency) {
			continue
		}
		if net := max(c.Amount-c.Returned, 0); net > 0 {
			overlapNet += net
		}
	}
	if overlapNet <= 0 {
		return plan, factsMovedf("duplicate subscription %s has no positive overlap overpayment in %s", plan.dupPlan.dupID, keptCurrency)
	}
	plan.overlapNetTotal = overlapNet

	// If dup is already ended locally with a provider schedule still live, prepare its stop.
	if _, bills := intents.ProviderCancelType(dup); bills && dup.Status == models.StatusEnded {
		if plan.dupPlan.stop, plan.dupPlan.stopPending, err = s.retryStop(ctx, row, item, incidents.ActionCreditAndTakeover, mid, dup, plan.dupPlan.attempt); err != nil {
			return plan, err
		}
	}

	// For kept nmi_schedule takeover: verify no open nmi_schedule renewal invoice
	// and run MIT card/mandate pre-check (ReadRecurringAgreement + engineCollectionMethod).
	if plan.needsTakeover {
		hasOpen, err := q.HasOpenNMIScheduleRenewalInvoice(ctx, gen.HasOpenNMIScheduleRenewalInvoiceParams{
			MerchantID:     mid.UUID(),
			SubscriptionID: kept.ID,
		})
		if err != nil {
			return plan, err
		}
		if hasOpen {
			return plan, factsMovedf("kept subscription %s has an open nmi_schedule renewal invoice; settle it before takeover", plan.dupPlan.keptID)
		}
		if err := reconcile.ReadRecurringAgreement(ctx, s.rt.DB, kept.ID, nil, s.now()); err != nil {
			return plan, fmt.Errorf("read recurring agreement for %s: %w", plan.dupPlan.keptID, err)
		}
		if s.rt.CheckEngineTakeoverReady == nil {
			return plan, errors.New("engine takeover eligibility check is not wired")
		}
		if err := s.rt.CheckEngineTakeoverReady(ctx, kept); err != nil {
			return plan, factsMovedf("kept subscription %s vaulted card/mandate is not ready for engine MIT billing: %v", plan.dupPlan.keptID, err)
		}
	}
	return plan, nil
}

func (s *Service) subscriptionCurrency(ctx context.Context, sub *models.Subscription) (string, error) {
	if sub.ProviderTerms != nil && strings.TrimSpace(sub.ProviderTerms.Currency) != "" {
		return moneyutil.NormalizeCurrency(sub.ProviderTerms.Currency), nil
	}
	if sub.PriceID != uuid.Nil && s.rt.PriceService != nil {
		price, err := s.rt.PriceService.GetByID(ctx, sub.PriceID)
		if err == nil && strings.TrimSpace(price.Currency) != "" {
			return moneyutil.NormalizeCurrency(price.Currency), nil
		}
	}
	return "", nil
}

func (s *Service) executeCreditAndTakeover(ctx context.Context, row gen.BillingIncident, plan creditAndTakeoverPlan, notes string) (actionDone, error) {
	result := map[string]any{}
	if err := s.executeCancelDuplicate(ctx, row, plan.dupPlan, notes, false, result); err != nil {
		return actionDone{execution: result}, err
	}
	queuedIntents := s.queuedDuplicate(ctx, row, plan.dupPlan.attempt, result)

	mid, err := merchant.Require(ctx)
	if err != nil {
		return actionDone{execution: result, intents: queuedIntents}, err
	}
	actor := strings.TrimSpace(billingauth.ActorIdentity(ctx))
	if actor == "" || actor == "unknown" {
		actor = "staff"
	}

	// Step 2: If kept is an active nmi_schedule, enqueue and run operator-triggered
	// delete-before-flip takeover to engine.
	if plan.needsTakeover {
		takeoverReason := fmt.Sprintf("duplicate billing credit takeover for %s (incident %s)", plan.dupPlan.keptID, billing.IncidentID(row.ID))
		if notes != "" {
			takeoverReason += ": " + notes
		}
		action, err := intents.ScheduleNMIScheduleTakeover(ctx, s.rt.DB, intents.NMIScheduleTakeoverParams{
			MerchantID:         mid.UUID(),
			SubscriptionID:     plan.kept.ID,
			CustomerID:         plan.kept.CustomerID,
			PSPID:              plan.kept.PspID,
			RailSubscriptionID: plan.kept.RailSubscriptionID,
			Actor:              actor,
			Reason:             takeoverReason,
			NextAttemptAt:      s.now().UTC(),
			Inline:             true,
		})
		if err != nil {
			return actionDone{execution: result, intents: queuedIntents}, fmt.Errorf("schedule NMI takeover for %s: %w", plan.dupPlan.keptID, err)
		}
		if s.rt.Intents != nil {
			if runner := s.rt.Intents(); runner != nil {
				if ran, rerr := runner.ExecuteFirstByID(ctx, action.ID); rerr == nil {
					action = ran
				}
			}
		}
		result["takeover_action_id"] = billing.ProviderOperationID(action.ID).String()
		result["takeover_status"] = action.Status
		if action.Status != intents.StatusSucceeded {
			queuedIntents = append(queuedIntents, action.ID)
		}
	}

	// Step 3: Mint prepaid fiat credit grant on kept.CustomerID, persist
	// billing.duplicate_resolutions, and queue customer notice atomically.
	resID := uuidutil.NewV7()
	now := s.now().UTC()
	var grantID uuid.UUID
	err = s.rt.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txDB := s.rt.DB.NewWithPgxTx(tx)
		q := txDB.Gen(ctx)
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{
			MerchantID: mid.UUID(),
			ID:         plan.kept.CustomerID,
		}); err != nil {
			return err
		}
		book := ledger.NewBook(q, mid.UUID(), s.now)
		prio := ledger.FreePriority
		desc := fmt.Sprintf("Duplicate billing credit for %s", plan.dupPlan.dupID)
		grant, err := book.Issue(ctx, ledger.Issue{
			Customer:    plan.kept.CustomerID,
			Currency:    plan.currency,
			Amount:      plan.overlapNetTotal,
			Priority:    &prio,
			Funding:     ledger.Grant,
			Source:      "duplicate_billing_credit",
			SourceID:    "dupr:" + resID.String(),
			Invoker:     actor,
			Description: &desc,
		})
		if err != nil {
			return fmt.Errorf("issue duplicate billing credit grant: %w", err)
		}
		grantID = grant.ID
		incID := row.ID
		if _, err := q.CreateDuplicateResolution(ctx, gen.CreateDuplicateResolutionParams{
			MerchantID:              mid.UUID(),
			ID:                      resID,
			IncidentID:              &incID,
			CustomerID:              plan.kept.CustomerID,
			KeptSubscriptionID:      plan.kept.ID,
			DuplicateSubscriptionID: plan.dupPlan.dup.ID,
			CreditGrantID:           grant.ID,
			Currency:                plan.currency,
			CreditAmount:            plan.overlapNetTotal,
			Now:                     now,
		}); err != nil {
			return fmt.Errorf("record duplicate resolution: %w", err)
		}

		productName := ""
		if prod, perr := q.GetProductByID(ctx, gen.GetProductByIDParams{MerchantID: mid.UUID(), ID: plan.kept.ProductID}); perr == nil {
			productName = prod.DisplayName
		}
		amt := plan.overlapNetTotal
		data := models.NotificationData{
			Amount:         &amt,
			Currency:       catalog.Currency(plan.currency),
			ProductID:      billing.ProductID(plan.kept.ProductID),
			ProductName:    productName,
			SubscriptionID: billing.SubscriptionID(plan.kept.ID),
			ResolutionID:   billing.DuplicateResolutionID(resID),
			Source:         "duplicate_billing_resolution",
		}
		raw, err := json.Marshal(data)
		if err != nil {
			return err
		}
		_, err = billingfact.Record(ctx, q, billingfact.Fact{
			ID:         uuidutil.ChildV7(resID, string(models.NotificationDuplicateBillingResolved)),
			MerchantID: mid.UUID(),
			CustomerID: plan.kept.CustomerID,
			EventType:  string(models.NotificationDuplicateBillingResolved),
			Data:       raw,
			CreatedAt:  now,
		})
		return err
	})
	if err != nil {
		return actionDone{execution: result, intents: queuedIntents}, err
	}

	result["duplicate_resolution_id"] = billing.DuplicateResolutionID(resID).String()
	result["credit_grant_id"] = billing.CreditGrantID(grantID).String()
	result["currency"] = plan.currency
	result["credit_amount"] = strconv.FormatInt(plan.overlapNetTotal, 10)
	return actionDone{execution: result, intents: queuedIntents}, nil
}
