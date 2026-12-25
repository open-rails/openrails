package subscriptions

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/history"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/modules/tax"
	"github.com/open-rails/openrails/internal/servicelog"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

var (
	ErrSubscriptionItemNotFound            = apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "subscription item not found").WithParam("item_id")
	ErrSubscriptionMultiItemUnsupported    = apperr.New(http.StatusConflict, billing.CodeSubscriptionMultiItemUnsupportedOnRail, "multi-item mutations are only supported on engine-billed Stripe/NMI and provider-billed Stripe subscriptions")
	ErrSubscriptionItemCadenceMismatch     = apperr.New(http.StatusConflict, billing.CodeSubscriptionItemCadenceMismatch, "item billing cadence must match the subscription's primary item")
	ErrSubscriptionPrimaryCadenceMismatch  = apperr.New(http.StatusConflict, billing.CodeSubscriptionItemCadenceMismatch, "cannot change billing cadence while the subscription has add-on items; remove the add-on first")
	ErrSubscriptionItemCannotRemovePrimary = apperr.New(http.StatusConflict, billing.CodeSubscriptionItemCannotRemovePrimary, "the primary subscription item cannot be removed; cancel the subscription or change its base plan instead")
	ErrSubscriptionItemLimitExceeded       = apperr.New(http.StatusConflict, billing.CodeSubscriptionItemLimitExceeded, fmt.Sprintf("subscription cannot exceed %d live items", billing.MaxSubscriptionItems))
	ErrSubscriptionItemCreditUnsupported   = apperr.New(http.StatusConflict, billing.CodeSubscriptionItemCreditUnsupported, "credit-granting products cannot be added or updated as subscription add-on items")
)

// EngineMultiItemSupported reports whether sub supports engine-billed multi-item mutations.
func EngineMultiItemSupported(sub *models.Subscription) bool {
	return SeatsChangeable(sub)
}

// ProviderStripeMultiItemSupported reports whether sub supports provider-billed
// Stripe multi-item mutations.
func ProviderStripeMultiItemSupported(sub *models.Subscription) bool {
	return sub != nil &&
		sub.CollectionPolicy == models.CollectionPolicyProvider &&
		sub.Rail == models.RailStripe &&
		strings.TrimSpace(sub.RailSubscriptionID) != ""
}

// MultiItemSupported reports whether sub supports multi-item mutations (engine
// Stripe/NMI or provider-billed Stripe).
func MultiItemSupported(sub *models.Subscription) bool {
	return EngineMultiItemSupported(sub) || ProviderStripeMultiItemSupported(sub)
}

// PriceCadence is p's recurring billing cadence as one comparable value, or ""
// when none is declared.
func PriceCadence(p *models.Price) string {
	if p == nil {
		return ""
	}
	return mrrhistory.Cadence(models.IntPtrTo32(p.ProviderBillingMonths()), models.IntPtrTo32(p.ProviderBillingInterval()))
}

// SamePriceCadence reports whether a and b have the same non-empty recurring
// billing cadence.
func SamePriceCadence(a, b *models.Price) bool {
	ca, cb := PriceCadence(a), PriceCadence(b)
	return ca != "" && ca == cb
}

// refusePrimaryCadenceChangeWithAddons refuses moving a subscription's primary
// price to another cadence while any live non-primary item exists.
func refusePrimaryCadenceChangeWithAddons(ctx context.Context, q *gen.Queries, merchantID, subID uuid.UUID, current, target *gen.BillingPrice) error {
	if current == nil || target == nil || current.ID == target.ID {
		return nil
	}
	curCadence := mrrhistory.PriceCadence(current)
	tgtCadence := mrrhistory.PriceCadence(target)
	if curCadence != "" && curCadence == tgtCadence {
		return nil
	}
	hasAddons, err := q.HasLiveSubscriptionAddons(ctx, gen.HasLiveSubscriptionAddonsParams{
		MerchantID:     merchantID,
		SubscriptionID: subID,
	})
	if err != nil {
		return err
	}
	if hasAddons {
		return ErrSubscriptionPrimaryCadenceMismatch
	}
	return nil
}

// refuseAddonCadenceMismatch refuses an add-on price whose cadence differs
// from sub's current primary price or from its pending scheduled primary price.
func refuseAddonCadenceMismatch(ctx context.Context, q *gen.Queries, sub *models.Subscription, targetPriceID uuid.UUID) error {
	target, err := q.GetPriceByID(ctx, gen.GetPriceByIDParams{MerchantID: sub.MerchantID, ID: targetPriceID})
	if err != nil {
		return err
	}
	targetCadence := mrrhistory.PriceCadence(&target)
	if targetCadence == "" {
		return ErrSubscriptionItemCadenceMismatch
	}
	primary, err := q.GetPriceByID(ctx, gen.GetPriceByIDParams{MerchantID: sub.MerchantID, ID: sub.PriceID})
	if err != nil {
		return err
	}
	if mrrhistory.PriceCadence(&primary) != targetCadence {
		return ErrSubscriptionItemCadenceMismatch
	}
	if sub.Pending != nil && sub.Pending.PriceID != uuid.Nil && sub.Pending.PriceID != sub.PriceID {
		pending, err := q.GetPriceByID(ctx, gen.GetPriceByIDParams{MerchantID: sub.MerchantID, ID: sub.Pending.PriceID})
		if err != nil {
			return err
		}
		if mrrhistory.PriceCadence(&pending) != targetCadence {
			return ErrSubscriptionItemCadenceMismatch
		}
	}
	return nil
}

// LockItemMutationSubscription locks and qualifies the engine subscription an
// immediate item add/update mutates, under the caller's customer lock.
func LockItemMutationSubscription(ctx context.Context, d *db.DB, terms InitialMembershipTerms, rail models.Rail, admission bool) (*models.Subscription, error) {
	mut := terms.ItemChange
	if d == nil || d.Pool() != nil || mut == nil {
		return nil, errors.New("item mutation requires its transaction and accepted terms")
	}
	sub, err := NewSubscriptionRepo(d).GetByIDForUpdate(ctx, terms.SubscriptionID)
	if err != nil {
		return nil, err
	}
	if sub.CustomerID != terms.CustomerID || (admission && sub.PspID != terms.PSPID) || sub.Rail != rail || !EngineMultiItemSupported(sub) || sub.CurrentPeriodEndsAt == nil || !sub.CurrentPeriodEndsAt.Equal(terms.PeriodEnd) {
		return nil, ErrUpgradeReplacedChanged
	}
	if !admission {
		userCanceled := (sub.Status == models.StatusEnded || sub.CancelAtPeriodEnd) && sub.EndReason != nil && *sub.EndReason == models.EndReasonUser
		if (!sub.CancelAtPeriodEnd && sub.Status != models.StatusActive && sub.Status != models.StatusPastDue) && !userCanceled {
			return nil, ErrUpgradeReplacedChanged
		}
		if sub.CancelAtPeriodEnd && !userCanceled {
			return nil, ErrUpgradeReplacedChanged
		}
		return sub, nil
	}
	if sub.Status != models.StatusActive || sub.CancelAtPeriodEnd || sub.CanceledAt != nil || sub.DeletionScheduledAt != nil {
		return nil, ErrSubscriptionNotActive
	}
	if !terms.PeriodEnd.After(terms.AcceptedAt) {
		return nil, ErrUpgradeRenewalDue
	}
	if terms.Amount > 0 {
		charged, err := PaymentMethodOf(ctx, d.Gen(ctx), sub)
		if err != nil {
			return nil, err
		}
		if charged == nil || *charged != terms.PaymentMethodID {
			return nil, ErrUpgradeReplacedChanged
		}
	}
	if err := RefuseOwnedRebillTerms(ctx, d, sub); err != nil {
		if errors.Is(err, ErrRebillTermsCommitted) {
			return nil, ErrRebillTermsCommitted
		}
		return nil, err
	}
	if _, err := d.Gen(ctx).GetUnresolvedSubscriptionInitialMembership(ctx, gen.GetUnresolvedSubscriptionInitialMembershipParams{
		MerchantID:     sub.MerchantID,
		SubscriptionID: sub.ID,
	}); err == nil {
		return nil, apperr.New(http.StatusConflict, billing.CodeSubscriptionChangeInFlight, "another change is already in flight for this subscription")
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	if !mut.IsPrimary {
		if err := refuseAddonCadenceMismatch(ctx, d.Gen(ctx), sub, terms.PriceID); err != nil {
			return nil, err
		}
	}
	return sub, nil
}

func itemMutationInvoiceSourceKey(terms InitialMembershipTerms, sourceKey string) string {
	if s := strings.TrimSpace(sourceKey); s != "" {
		return s
	}
	if terms.PaymentID != uuid.Nil {
		return terms.PaymentID.String()
	}
	return terms.SubscriptionID.String() + ":" + terms.ItemChange.ItemID.String() + ":" + terms.PeriodStart.UTC().Format(time.RFC3339Nano)
}

func itemMutationAlreadyApplied(ctx context.Context, txDB *db.DB, sub *models.Subscription, terms InitialMembershipTerms, rail models.Rail, transaction, sourceKey string) (bool, error) {
	if terms.Amount > 0 {
		inv, err := txDB.Gen(ctx).GetInvoiceBySource(ctx, gen.GetInvoiceBySourceParams{
			MerchantID: sub.MerchantID,
			PspID:      terms.PSPID,
			SourceKind: "accepted_item_change",
			SourceKey:  sourceKey,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if inv.SubscriptionID == nil || *inv.SubscriptionID != sub.ID || inv.CustomerID != terms.CustomerID || inv.Total != terms.Amount || inv.Currency != terms.Currency {
			return false, errors.New("recorded item adjustment invoice contradicts accepted terms")
		}
		payment, err := payments.NewPaymentService(txDB).GetByID(ctx, terms.PaymentID)
		if err != nil {
			return false, err
		}
		if err := ValidateInitialMembershipPayment(terms, payment, rail, transaction); err != nil {
			return false, err
		}
		return true, nil
	}
	if terms.ItemChange.Action == ItemMutationAdd {
		existing, err := txDB.Gen(ctx).GetSubscriptionItem(ctx, gen.GetSubscriptionItemParams{
			MerchantID:     sub.MerchantID,
			SubscriptionID: sub.ID,
			ID:             terms.ItemChange.ItemID,
		})
		if err == nil && existing.RemovedAt == nil {
			return true, nil
		}
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return false, err
		}
	}
	return false, nil
}

// ApplyItemMutationTx commits an immediate mid-cycle subscription item add or
// update in the caller's transaction: inserts/updates billing.subscription_items,
// mirrors to billing.subscriptions if primary, grants/resizes ONLY that item's
// product_access + renewal grace, records item-scoped MRR + subscription_changes,
// and records a paid 1-line adjustment invoice linked to subscription_item_id
// when terms.Amount > 0.
func (s *SubscriptionLifecycleService) ApplyItemMutationTx(ctx context.Context, txDB *db.DB, terms InitialMembershipTerms, rail models.Rail, transaction, custodian, sourceKey string, staff *StaffChange) (gen.BillingSubscriptionItem, error) {
	var zero gen.BillingSubscriptionItem
	if txDB == nil || txDB.Pool() != nil || terms.ItemChange == nil {
		return zero, errors.New("item mutation requires its transaction and accepted terms")
	}
	if err := terms.ValidateRecorded(); err != nil {
		return zero, err
	}
	if (terms.Amount > 0) != (strings.TrimSpace(transaction) != "") {
		return zero, errors.New("item mutation payment contradicts its accepted amount")
	}
	sub, err := LockItemMutationSubscription(ctx, txDB, terms, rail, false)
	if err != nil {
		return zero, err
	}
	key := itemMutationInvoiceSourceKey(terms, sourceKey)
	if applied, err := itemMutationAlreadyApplied(ctx, txDB, sub, terms, rail, transaction, key); err != nil {
		return zero, err
	} else if applied {
		return txDB.Gen(ctx).GetSubscriptionItem(ctx, gen.GetSubscriptionItemParams{
			MerchantID:     sub.MerchantID,
			SubscriptionID: sub.ID,
			ID:             terms.ItemChange.ItemID,
		})
	}

	mut := terms.ItemChange
	q := txDB.Gen(ctx)
	now := s.now().UTC()
	by := history.FromContext(ctx)
	actor := by.Actor
	if staff != nil {
		actor = staff.Invoker
	}

	var saved gen.BillingSubscriptionItem

	switch mut.Action {
	case ItemMutationAdd:
		liveItems, err := q.ListLiveSubscriptionItems(ctx, gen.ListLiveSubscriptionItemsParams{
			MerchantID:     sub.MerchantID,
			SubscriptionID: sub.ID,
		})
		if err != nil {
			return zero, err
		}
		if len(liveItems) >= billing.MaxSubscriptionItems {
			return zero, ErrSubscriptionItemLimitExceeded
		}
		pos, err := nextItemPosition(liveItems)
		if err != nil {
			return zero, err
		}
		priceID := terms.PriceID
		saved, err = q.CreateSubscriptionItem(ctx, gen.CreateSubscriptionItemParams{
			MerchantID:                    sub.MerchantID,
			ID:                            mut.ItemID,
			SubscriptionID:                sub.ID,
			CustomerID:                    sub.CustomerID,
			Position:                      int32(pos), // #nosec G115 -- bounded to 1..99
			IsPrimary:                     false,
			ProductID:                     terms.ProductID,
			PriceID:                       &priceID,
			TierGroup:                     mut.TierGroup,
			Quantity:                      models.IntPtrTo32(terms.Quantity),
			AccessDurationHoursSnapshot:   models.IntPtrTo32(terms.AccessDurationHours),
			ProviderAccessDefaultSnapshot: terms.ProviderAccessDefault,
			CreatedAt:                     now,
			UpdatedAt:                     now,
		})
		if err != nil {
			return zero, mapSubscriptionItemConstraintError(err)
		}
		decision := "item_added"
		if err := q.InsertSubscriptionItemChange(ctx, gen.InsertSubscriptionItemChangeParams{
			MerchantID:         sub.MerchantID,
			SubscriptionID:     sub.ID,
			SubscriptionItemID: saved.ID,
			Kind:               "item_added",
			OccurredAt:         now,
			Decision:           &decision,
			Origin:             optional(by.Origin),
			Actor:              optional(actor),
			Executor:           optional(by.Executor),
			OperationID:        by.OperationID,
			ToPriceID:          &priceID,
			ToQuantity:         models.IntPtrTo32(terms.Quantity),
			Reason:             optional(mut.Reason),
		}); err != nil {
			return zero, fmt.Errorf("record item_added change %s: %w", saved.ID, err)
		}
		if err := mrrhistory.RebuildCustomerMRR(ctx, q, sub.MerchantID, sub.CustomerID); err != nil {
			return zero, fmt.Errorf("rebuild added item MRR %s: %w", saved.ID, err)
		}

	case ItemMutationUpdate:
		existing, err := q.GetSubscriptionItem(ctx, gen.GetSubscriptionItemParams{
			MerchantID:     sub.MerchantID,
			SubscriptionID: sub.ID,
			ID:             mut.ItemID,
		})
		if db.IsNotFound(err) || (err == nil && existing.RemovedAt != nil) {
			return zero, ErrSubscriptionItemNotFound
		}
		if err != nil {
			return zero, err
		}
		if existing.PriceID == nil || mut.FromPriceID == nil || *existing.PriceID != *mut.FromPriceID || !SameQuantity(models.DerefIntPtr(existing.Quantity), mut.FromQuantity) {
			return zero, ErrUpgradeReplacedChanged
		}
		priceID := terms.PriceID
		if existing.IsPrimary {
			attr := subscriptionlog.By(ctx, "")
			planAt, err := monotonicFactTime(ctx, q, sub.MerchantID, sub.ID, now, subscriptionlog.FactPlanChanged)
			if err != nil {
				return zero, err
			}
			productID := terms.ProductID
			if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
				MerchantID:     sub.MerchantID,
				SubscriptionID: sub.ID,
				FactType:       subscriptionlog.FactPlanChanged,
				EffectiveAt:    planAt,
				ObservedAt:     now.UTC(),
				DedupeKey:      "item_update:" + key,
				Source:         subscriptionlog.NormalizeFactSource(attr.Origin, "api"),
				Actor:          actor,
				Executor:       attr.Executor,
				OperationID:    attr.OperationID,
				PriceID:        &priceID,
				ProductID:      &productID,
				Payload: map[string]any{
					"price_id":                         terms.PriceID,
					"product_id":                       terms.ProductID,
					"quantity":                         CloneQuantity(terms.Quantity),
					"calendar_anchor_at":               utcTimePtr(sub.CalendarAnchorAt),
					"access_duration_hours_snapshot":   terms.AccessDurationHours,
					"provider_access_default_snapshot": terms.ProviderAccessDefault,
				},
			}); err != nil {
				return zero, err
			}
			lastFactAt := planAt
			if pending := sub.Pending; pending != nil && pending.Quantity != nil {
				dropAt, err := monotonicFactTime(ctx, q, sub.MerchantID, sub.ID, maxTime(now, lastFactAt), subscriptionlog.FactScheduledChangeCanceled)
				if err != nil {
					return zero, err
				}
				if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
					MerchantID:     sub.MerchantID,
					SubscriptionID: sub.ID,
					FactType:       subscriptionlog.FactScheduledChangeCanceled,
					EffectiveAt:    dropAt,
					ObservedAt:     now.UTC(),
					DedupeKey:      "item_drop_pending:" + key + ":" + uuidutil.NewV7().String(),
					Source:         subscriptionlog.NormalizeFactSource(attr.Origin, "api"),
					Actor:          actor,
					Executor:       attr.Executor,
					OperationID:    attr.OperationID,
					Payload:        map[string]any{"decision": "canceled"},
				}); err != nil {
					return zero, err
				}
				lastFactAt = maxTime(lastFactAt, dropAt)
				if pending.PriceID != terms.PriceID {
					setAt, err := monotonicFactTime(ctx, q, sub.MerchantID, sub.ID, maxTime(now, lastFactAt), subscriptionlog.FactScheduledChangeSet)
					if err != nil {
						return zero, err
					}
					pendingPriceID := pending.PriceID
					effAt := now.UTC().Truncate(time.Microsecond)
					if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
						MerchantID:     sub.MerchantID,
						SubscriptionID: sub.ID,
						FactType:       subscriptionlog.FactScheduledChangeSet,
						EffectiveAt:    setAt,
						ObservedAt:     now.UTC(),
						DedupeKey:      "item_keep_pending:" + key + ":" + uuidutil.NewV7().String(),
						Source:         subscriptionlog.NormalizeFactSource(attr.Origin, "api"),
						Actor:          actor,
						Executor:       attr.Executor,
						OperationID:    attr.OperationID,
						PriceID:        &pendingPriceID,
						Payload: map[string]any{
							"from_price_id": terms.PriceID,
							"price_id":      pending.PriceID,
							"quantity":      nil,
							"effective_at":  effAt,
							"created_at":    effAt,
							"source":        string(billing.ScheduledChangeChange),
							"decision":      "scheduled",
						},
					}); err != nil {
						return zero, err
					}
					lastFactAt = maxTime(lastFactAt, setAt)
				}
			}
			var extraOpts []subscriptionlog.ReprojectOption
			if sub.CollectionPolicy != models.CollectionPolicyEngine {
				extraOpts = append(extraOpts, subscriptionlog.WithSkipVerification())
			}
			if _, err := ReprojectEngine(ctx, txDB, sub, maxTime(now, lastFactAt), attr, extraOpts...); err != nil {
				return zero, err
			}
			saved, err = q.GetSubscriptionItem(ctx, gen.GetSubscriptionItemParams{
				MerchantID:     sub.MerchantID,
				SubscriptionID: sub.ID,
				ID:             mut.ItemID,
			})
			if err != nil {
				return zero, err
			}
		} else {
			saved, err = q.UpdateSubscriptionItem(ctx, gen.UpdateSubscriptionItemParams{
				MerchantID:                    sub.MerchantID,
				SubscriptionID:                sub.ID,
				ID:                            mut.ItemID,
				ProductID:                     terms.ProductID,
				PriceID:                       &priceID,
				TierGroup:                     mut.TierGroup,
				Quantity:                      models.IntPtrTo32(terms.Quantity),
				AccessDurationHoursSnapshot:   models.IntPtrTo32(terms.AccessDurationHours),
				ProviderAccessDefaultSnapshot: terms.ProviderAccessDefault,
				RailItemID:                    existing.RailItemID,
				UpdatedAt:                     now,
			})
			if err != nil {
				return zero, mapSubscriptionItemConstraintError(err)
			}
			if existing.PendingEffectiveAt != nil && !existing.PendingRemove {
				if _, err := q.SetSubscriptionItemPending(ctx, gen.SetSubscriptionItemPendingParams{
					MerchantID:     sub.MerchantID,
					SubscriptionID: sub.ID,
					ID:             mut.ItemID,
					PendingRemove:  false,
					UpdatedAt:      now,
				}); err != nil {
					return zero, err
				}
			}
		}
		decision := "item_updated"
		if err := q.InsertSubscriptionItemChange(ctx, gen.InsertSubscriptionItemChangeParams{
			MerchantID:         sub.MerchantID,
			SubscriptionID:     sub.ID,
			SubscriptionItemID: saved.ID,
			Kind:               "item_updated",
			OccurredAt:         now,
			Decision:           &decision,
			Origin:             optional(by.Origin),
			Actor:              optional(actor),
			Executor:           optional(by.Executor),
			OperationID:        by.OperationID,
			FromPriceID:        mut.FromPriceID,
			ToPriceID:          &priceID,
			FromQuantity:       existing.Quantity,
			ToQuantity:         models.IntPtrTo32(terms.Quantity),
			Reason:             optional(mut.Reason),
		}); err != nil {
			return zero, fmt.Errorf("record item_updated change %s: %w", saved.ID, err)
		}
		if !existing.IsPrimary {
			if err := mrrhistory.RebuildCustomerMRR(ctx, q, sub.MerchantID, sub.CustomerID); err != nil {
				return zero, fmt.Errorf("rebuild updated item MRR %s: %w", saved.ID, err)
			}
		}

	default:
		return zero, fmt.Errorf("unsupported item mutation action %q", mut.Action)
	}

	if terms.Amount > 0 {
		token := charge.TokenTypePSPToken
		if custodian != "" {
			token = payments.DefaultTokenType(string(rail), custodian)
		}
		meta, err := models.ToJSONB(staff.Metadata(nil))
		if err != nil {
			return zero, err
		}
		payment := &gen.BillingPayment{
			ID:             terms.PaymentID,
			CustomerID:     sub.CustomerID,
			SubscriptionID: &sub.ID,
			Rail:           payments.RailPtr(rail),
			PspID:          &terms.PSPID,
			TransactionID:  transaction,
			Amount:         terms.Amount,
			Currency:       terms.Currency,
			TokenType:      &token,
			Metadata:       meta,
			OccurredAt:     terms.AcceptedAt,
			CreatedAt:      now,
		}
		if err := payments.SetMethodCard(ctx, q, sub.MerchantID, terms.PaymentMethodID, payment); err != nil {
			return zero, err
		}
		description := terms.ProductName
		if description == "" {
			description = "Subscription item adjustment"
		}
		lineQty := CloneQuantity(terms.Quantity)
		if mut.Action == ItemMutationUpdate && mut.FromPriceID != nil && *mut.FromPriceID == terms.PriceID && mut.FromQuantity != nil && terms.Quantity != nil && *terms.Quantity > *mut.FromQuantity {
			delta := *terms.Quantity - *mut.FromQuantity
			lineQty = &delta
		}
		unitAmt := mut.Subtotal
		if lineQty != nil && *lineQty > 1 {
			unitAmt = mut.Subtotal / int64(*lineQty)
		}
		itemID := saved.ID
		priceID := terms.PriceID
		productID := terms.ProductID
		if _, err := observed.Record(ctx, txDB, observed.Bill{
			PSPID:              terms.PSPID,
			CustomerID:         sub.CustomerID,
			SubscriptionID:     &sub.ID,
			Owner:              observed.OwnerEngine,
			Kind:               "adjustment",
			SourceKind:         "accepted_item_change",
			SourceKey:          key,
			Currency:           terms.Currency,
			Total:              terms.Amount,
			TaxAmount:          mut.TaxAmount,
			TaxInclusiveAmount: mut.TaxInclusiveAmount,
			TaxProvider:        mut.TaxProvider,
			TaxProviderKey:     mut.TaxProviderKey,
			TaxBehavior:        mut.TaxBehavior,
			TaxValuation:       mut.TaxValuation,
			TaxCalculationID:   mut.TaxCalculationID,
			TaxAddress:         mut.TaxAddress,
			TaxExempt:          mut.TaxExempt,
			CustomerTaxID:      mut.CustomerTaxID,
			TaxLines:           mut.TaxLines,
			PeriodStart:        terms.PeriodStart,
			PeriodEnd:          terms.PeriodEnd,
			DueAt:              terms.PeriodStart,
			Payment:            payment,
			Settled:            true,
			SettlementSource:   "cash",
			Lines: []observed.Line{{
				SubscriptionItemID:    &itemID,
				PriceID:               &priceID,
				ProductID:             &productID,
				Description:           description,
				Quantity:              lineQty,
				UnitAmount:            unitAmt,
				Amount:                mut.Subtotal,
				TaxAmount:             mut.TaxAmount,
				TaxInclusiveAmount:    mut.TaxInclusiveAmount,
				BillingIntervalHours:  terms.RecurringIntervalHours,
				BillingIntervalMonths: terms.RecurringIntervalMonths,
				AccessDurationHours:   terms.AccessDurationHours,
				ProviderAccessDefault: terms.ProviderAccessDefault,
			}},
		}, now); err != nil {
			return zero, fmt.Errorf("record item adjustment invoice: %w", err)
		}
	}

	return saved, nil
}

// ScheduleItemChangeTx schedules a period-end price and/or quantity change on
// a live non-primary item under the caller's locked subscription transaction.
func ScheduleItemChangeTx(ctx context.Context, txDB *db.DB, sub *models.Subscription, item gen.BillingSubscriptionItem, targetPriceID *uuid.UUID, targetQty *int, staff *StaffChange, reason string, now time.Time) (gen.BillingSubscriptionItem, error) {
	if err := requireTx(txDB); err != nil {
		return gen.BillingSubscriptionItem{}, err
	}
	if err := RefuseOwnedRebillTerms(ctx, txDB, sub); err != nil {
		return gen.BillingSubscriptionItem{}, err
	}
	if sub.CurrentPeriodEndsAt == nil || !sub.CurrentPeriodEndsAt.After(now) {
		return gen.BillingSubscriptionItem{}, ErrUpgradeRenewalDue
	}
	q := txDB.Gen(ctx)
	checkPriceID := item.PriceID
	if targetPriceID != nil {
		checkPriceID = targetPriceID
	}
	if checkPriceID != nil {
		if err := refuseAddonCadenceMismatch(ctx, q, sub, *checkPriceID); err != nil {
			return gen.BillingSubscriptionItem{}, err
		}
	}
	effectiveAt := sub.CurrentPeriodEndsAt.UTC()
	pendingAt := now.UTC()
	updated, err := q.SetSubscriptionItemPending(ctx, gen.SetSubscriptionItemPendingParams{
		MerchantID:         sub.MerchantID,
		SubscriptionID:     sub.ID,
		ID:                 item.ID,
		PendingPriceID:     targetPriceID,
		PendingQuantity:    models.IntPtrTo32(targetQty),
		PendingRemove:      false,
		PendingEffectiveAt: &effectiveAt,
		PendingAt:          &pendingAt,
		UpdatedAt:          pendingAt,
	})
	if err != nil {
		return gen.BillingSubscriptionItem{}, err
	}
	by := history.FromContext(ctx)
	actor := by.Actor
	if staff != nil && staff.Invoker != "" {
		actor = staff.Invoker
	}
	decision := "scheduled"
	if err := q.InsertSubscriptionItemChange(ctx, gen.InsertSubscriptionItemChangeParams{
		MerchantID:         sub.MerchantID,
		SubscriptionID:     sub.ID,
		SubscriptionItemID: item.ID,
		Kind:               "pending_change",
		OccurredAt:         pendingAt,
		Decision:           &decision,
		Origin:             optional(by.Origin),
		Actor:              optional(actor),
		Executor:           optional(by.Executor),
		OperationID:        by.OperationID,
		FromPriceID:        item.PriceID,
		ToPriceID:          targetPriceID,
		ToQuantity:         models.IntPtrTo32(targetQty),
		ToDueAt:            &effectiveAt,
		Reason:             optional(reason),
	}); err != nil {
		return gen.BillingSubscriptionItem{}, err
	}
	return updated, nil
}

// CancelItemPendingChangeTx clears a pending change on a live non-primary item
// under the caller's locked subscription transaction.
func CancelItemPendingChangeTx(ctx context.Context, txDB *db.DB, sub *models.Subscription, item gen.BillingSubscriptionItem, staff *StaffChange, reason string, now time.Time) (gen.BillingSubscriptionItem, error) {
	if err := requireTx(txDB); err != nil {
		return gen.BillingSubscriptionItem{}, err
	}
	if err := RefuseOwnedRebillTerms(ctx, txDB, sub); err != nil {
		return gen.BillingSubscriptionItem{}, err
	}
	if item.PendingEffectiveAt == nil && !item.PendingRemove && item.PendingPriceID == nil && item.PendingQuantity == nil {
		return gen.BillingSubscriptionItem{}, ErrScheduledChangeNotFound
	}
	q := txDB.Gen(ctx)
	at := now.UTC()
	updated, err := q.SetSubscriptionItemPending(ctx, gen.SetSubscriptionItemPendingParams{
		MerchantID:     sub.MerchantID,
		SubscriptionID: sub.ID,
		ID:             item.ID,
		PendingRemove:  false,
		UpdatedAt:      at,
	})
	if err != nil {
		return gen.BillingSubscriptionItem{}, err
	}
	by := history.FromContext(ctx)
	actor := by.Actor
	if staff != nil && staff.Invoker != "" {
		actor = staff.Invoker
	}
	decision := "canceled"
	if err := q.InsertSubscriptionItemChange(ctx, gen.InsertSubscriptionItemChangeParams{
		MerchantID:         sub.MerchantID,
		SubscriptionID:     sub.ID,
		SubscriptionItemID: item.ID,
		Kind:               "pending_change",
		OccurredAt:         at,
		Decision:           &decision,
		Origin:             optional(by.Origin),
		Actor:              optional(actor),
		Executor:           optional(by.Executor),
		OperationID:        by.OperationID,
		FromPriceID:        item.PriceID,
		Reason:             optional(reason),
	}); err != nil {
		return gen.BillingSubscriptionItem{}, err
	}
	return updated, nil
}

// ScheduleItemRemoveTx schedules a non-primary subscription item to drop off at
// the end of the current period under the caller's locked subscription tx.
func ScheduleItemRemoveTx(ctx context.Context, txDB *db.DB, sub *models.Subscription, item gen.BillingSubscriptionItem, staff *StaffChange, reason string, now time.Time) (gen.BillingSubscriptionItem, error) {
	if err := requireTx(txDB); err != nil {
		return gen.BillingSubscriptionItem{}, err
	}
	if item.IsPrimary {
		return gen.BillingSubscriptionItem{}, ErrSubscriptionItemCannotRemovePrimary
	}
	if err := RefuseOwnedRebillTerms(ctx, txDB, sub); err != nil {
		return gen.BillingSubscriptionItem{}, err
	}
	if sub.CurrentPeriodEndsAt == nil || !sub.CurrentPeriodEndsAt.After(now) {
		return gen.BillingSubscriptionItem{}, ErrUpgradeRenewalDue
	}
	effectiveAt := sub.CurrentPeriodEndsAt.UTC()
	at := now.UTC()
	q := txDB.Gen(ctx)
	updated, err := q.SetSubscriptionItemPending(ctx, gen.SetSubscriptionItemPendingParams{
		MerchantID:         sub.MerchantID,
		SubscriptionID:     sub.ID,
		ID:                 item.ID,
		PendingRemove:      true,
		PendingEffectiveAt: &effectiveAt,
		PendingAt:          &at,
		UpdatedAt:          at,
	})
	if err != nil {
		return gen.BillingSubscriptionItem{}, err
	}
	by := history.FromContext(ctx)
	actor := by.Actor
	if staff != nil && staff.Invoker != "" {
		actor = staff.Invoker
	}
	decision := "scheduled_remove"
	if err := q.InsertSubscriptionItemChange(ctx, gen.InsertSubscriptionItemChangeParams{
		MerchantID:         sub.MerchantID,
		SubscriptionID:     sub.ID,
		SubscriptionItemID: item.ID,
		Kind:               "pending_change",
		OccurredAt:         at,
		Decision:           &decision,
		Origin:             optional(by.Origin),
		Actor:              optional(actor),
		Executor:           optional(by.Executor),
		OperationID:        by.OperationID,
		FromPriceID:        item.PriceID,
		ToDueAt:            &effectiveAt,
		Reason:             optional(reason),
	}); err != nil {
		return gen.BillingSubscriptionItem{}, err
	}
	return updated, nil
}

// RemoveItemNowTx immediately soft-removes a non-primary subscription item
// (staff only), revokes ONLY that item's access when revokeAccess is true (or
// its grace window otherwise), logs item_removed MRR, and records the change.
func (s *SubscriptionLifecycleService) RemoveItemNowTx(ctx context.Context, txDB *db.DB, sub *models.Subscription, item gen.BillingSubscriptionItem, revokeAccess bool, staff *StaffChange, reason string, now time.Time) (gen.BillingSubscriptionItem, error) {
	if err := requireTx(txDB); err != nil {
		return gen.BillingSubscriptionItem{}, err
	}
	if item.IsPrimary {
		return gen.BillingSubscriptionItem{}, ErrSubscriptionItemCannotRemovePrimary
	}
	if err := RefuseOwnedRebillTerms(ctx, txDB, sub); err != nil {
		return gen.BillingSubscriptionItem{}, err
	}
	at := now.UTC()
	q := txDB.Gen(ctx)
	removed, err := q.RemoveSubscriptionItem(ctx, gen.RemoveSubscriptionItemParams{
		MerchantID:     sub.MerchantID,
		SubscriptionID: sub.ID,
		ID:             item.ID,
		Now:            at,
	})
	if db.IsNotFound(err) {
		return gen.BillingSubscriptionItem{}, ErrSubscriptionItemNotFound
	}
	if err != nil {
		return gen.BillingSubscriptionItem{}, err
	}
	if revokeAccess {
		if err := servicelog.EndSubscriptionProductLines(ctx, q, sub.MerchantID, sub.ID, item.ProductID, at); err != nil {
			return gen.BillingSubscriptionItem{}, fmt.Errorf("end removed item service %s: %w", item.ID, err)
		}
	}
	by := history.FromContext(ctx)
	actor := by.Actor
	if staff != nil && staff.Invoker != "" {
		actor = staff.Invoker
	}
	decision := "item_removed"
	if err := q.InsertSubscriptionItemChange(ctx, gen.InsertSubscriptionItemChangeParams{
		MerchantID:         sub.MerchantID,
		SubscriptionID:     sub.ID,
		SubscriptionItemID: item.ID,
		Kind:               "item_removed",
		OccurredAt:         at,
		Decision:           &decision,
		Origin:             optional(by.Origin),
		Actor:              optional(actor),
		Executor:           optional(by.Executor),
		OperationID:        by.OperationID,
		FromPriceID:        item.PriceID,
		Reason:             optional(reason),
	}); err != nil {
		return gen.BillingSubscriptionItem{}, err
	}
	if err := mrrhistory.RebuildCustomerMRR(ctx, q, sub.MerchantID, sub.CustomerID); err != nil {
		return gen.BillingSubscriptionItem{}, fmt.Errorf("rebuild removed item MRR %s: %w", item.ID, err)
	}
	return removed, nil
}

func nextItemPosition(live []gen.BillingSubscriptionItem) (int, error) {
	used := make(map[int]bool, len(live))
	maxPos := 0
	for _, it := range live {
		p := int(it.Position)
		used[p] = true
		if p > maxPos {
			maxPos = p
		}
	}
	if maxPos+1 <= 99 {
		return maxPos + 1, nil
	}
	for p := 1; p <= 99; p++ {
		if !used[p] {
			return p, nil
		}
	}
	return 0, ErrSubscriptionItemLimitExceeded
}

func mapSubscriptionItemConstraintError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		switch pgErr.ConstraintName {
		case "subscription_items_live_product_key",
			"subscription_items_live_tier_group_key",
			"subscription_items_customer_live_product_key",
			"subscription_items_customer_live_tier_group_key":
			return apperr.New(http.StatusConflict, billing.CodeAlreadyOwned, "customer already holds this product or another product in its tier group")
		}
	}
	return err
}

// RecheckItemTaxProfile verifies inside a locked admission transaction that the
// customer's tax address, exemption status, and tax ID still match what was
// quoted outside the transaction.
func RecheckItemTaxProfile(ctx context.Context, q *gen.Queries, merchantID, subscriptionID, customerID uuid.UUID, mut *SubscriptionItemMutation) error {
	if mut == nil || mut.TaxProvider == "" {
		return nil
	}
	var (
		custAddr  *billing.TaxAddress
		custTaxID *billing.TaxID
		exempt    = billing.TaxExemptNone
	)
	if cust, err := q.GetCustomer(ctx, gen.GetCustomerParams{MerchantID: merchantID, ID: customerID}); err == nil {
		custAddr = tax.ParseStoredAddress(cust.TaxAddress)
		custTaxID = tax.TaxIDFromCustomer(cust.TaxIDType, cust.TaxIDValue)
		if e := billing.TaxExempt(cust.TaxExempt); e.Valid() {
			exempt = e
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if custAddr == nil {
		if raw, err := q.GetSubscriptionLastInvoiceTaxAddress(ctx, gen.GetSubscriptionLastInvoiceTaxAddressParams{
			MerchantID:     merchantID,
			SubscriptionID: subscriptionID,
		}); err == nil && len(raw) > 0 {
			custAddr = tax.ParseStoredAddress(raw)
		} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
	}
	wantExempt := mut.TaxExempt
	if wantExempt == "" {
		wantExempt = billing.TaxExemptNone
	}
	if exempt != wantExempt || !sameTaxAddress(custAddr, mut.TaxAddress) || !sameTaxID(custTaxID, mut.CustomerTaxID) {
		return apperr.Conflictf("customer tax profile changed before admission; retry")
	}
	return nil
}

func sameTaxAddress(a, b *billing.TaxAddress) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(a.Country), strings.TrimSpace(b.Country)) &&
		strings.EqualFold(strings.TrimSpace(a.State), strings.TrimSpace(b.State)) &&
		strings.EqualFold(strings.TrimSpace(a.PostalCode), strings.TrimSpace(b.PostalCode)) &&
		strings.EqualFold(strings.TrimSpace(a.City), strings.TrimSpace(b.City)) &&
		strings.EqualFold(strings.TrimSpace(a.Line1), strings.TrimSpace(b.Line1))
}

func sameTaxID(a, b *billing.TaxID) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(a.Type), strings.TrimSpace(b.Type)) &&
		strings.TrimSpace(a.Value) == strings.TrimSpace(b.Value)
}
