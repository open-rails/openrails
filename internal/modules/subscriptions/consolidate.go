package subscriptions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ccoveille/go-safecast/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/tax"
	"github.com/open-rails/openrails/internal/ownership"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// UpdateConsolidateWithUsage sets or clears consolidate_with_usage on an
// engine-owned subscription. Provider-owned and NMI-schedule subscriptions are
// strictly refused.
func (s *AdminSubscriptionService) UpdateConsolidateWithUsage(ctx context.Context, subscriptionID uuid.UUID, consolidate bool) error {
	d := s.SubscriptionRepo.Database()
	now := s.now()
	return d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txDB := d.NewWithPgxTx(tx)
		q := txDB.Gen(ctx)
		sub, err := NewSubscriptionRepo(txDB).GetByIDForUpdate(ctx, subscriptionID)
		if err != nil {
			return err
		}
		if sub.CollectionPolicy != models.CollectionPolicyEngine {
			if consolidate {
				return apperr.Invalidf("consolidate_with_usage is only supported on engine-owned subscriptions").WithParam("consolidate_with_usage")
			}
			return nil
		}
		if sub.ConsolidateWithUsage == consolidate {
			return nil
		}
		by := subscriptionlog.By(ctx, "update_consolidate_with_usage")
		rows, err := subscriptionlog.SetConsolidateWithUsage(ctx, q, by, gen.UpdateSubscriptionConsolidateWithUsageParams{
			MerchantID:           sub.MerchantID,
			ID:                   sub.ID,
			ConsolidateWithUsage: consolidate,
			Now:                  now,
		})
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			return ErrSubscriptionNotFound
		}
		return nil
	})
}

// ConsolidateSubscriptionsTx attaches aligned due renewal lines for all
// consolidate_with_usage = true engine subscriptions belonging to
// (merchantID, customerID) in currency onto draftInvoiceID, advancing each
// subscription's billing period via subscription facts and ReprojectEngine in
// the same transaction. Returns the total face amount added, its tax, and
// per-line scoped credit allocations (origin = subscription, product =
// line.ProductID). An externally taxed renewal's tax lines and provider go on
// the draft; its tax must be calculated before the transaction
// (ledger.ConsolidatedTaxNeeded).
func ConsolidateSubscriptionsTx(
	ctx context.Context,
	d *db.DB,
	merchantID, customerID uuid.UUID,
	currency string,
	draftInvoiceID uuid.UUID,
	periodEnd, now time.Time,
) (ledger.ConsolidateDraftResult, error) {
	var res ledger.ConsolidateDraftResult
	q := d.Gen(ctx)
	rows, err := q.ListDueConsolidatedSubscriptionsForCustomer(ctx, gen.ListDueConsolidatedSubscriptionsForCustomerParams{
		MerchantID: merchantID,
		CustomerID: customerID,
		PeriodEnd:  periodEnd.UTC(),
	})
	if err != nil || len(rows) == 0 {
		return res, err
	}

	normCur := strings.ToUpper(strings.TrimSpace(currency))

	for _, row := range rows {
		sub, err := models.SubscriptionFromGen(row)
		if err != nil {
			return res, err
		}
		if sub.CurrentPeriodEndsAt == nil {
			continue
		}
		terms, err := PrepareRenewalTerms(ctx, d, sub, periodEnd.UTC())
		if errors.Is(err, tax.ErrExternalRecalcNeeded) {
			return res, &ledger.ConsolidatedTaxNeeded{SubscriptionID: sub.ID, At: periodEnd.UTC()}
		}
		if err != nil {
			return res, fmt.Errorf("prepare consolidated renewal for subscription %s: %w", sub.ID, err)
		}
		if strings.ToUpper(strings.TrimSpace(terms.Currency)) != normCur {
			continue
		}
		exists, err := q.HasConsolidatedSubLineForPeriod(ctx, gen.HasConsolidatedSubLineForPeriodParams{
			MerchantID:      merchantID,
			SubscriptionID:  sub.ID,
			ServiceStartsAt: terms.PeriodStart.UTC(),
		})
		if err != nil {
			return res, err
		}
		if exists {
			continue
		}

		items := terms.Items
		if len(items) == 0 {
			var primaryItemID uuid.UUID
			if primary, perr := q.GetPrimarySubscriptionItem(ctx, gen.GetPrimarySubscriptionItemParams{
				MerchantID:     merchantID,
				SubscriptionID: sub.ID,
			}); perr == nil {
				primaryItemID = primary.ID
			} else if !errors.Is(perr, pgx.ErrNoRows) {
				return res, perr
			}
			items = []RenewalItemTerms{{
				SubscriptionItemID:    primaryItemID,
				Position:              0,
				IsPrimary:             true,
				PriceID:               terms.PriceID,
				ProductID:             terms.ProductID,
				ProductName:           terms.ProductName,
				Description:           terms.ProductName,
				Quantity:              terms.Quantity,
				UnitAmount:            terms.UnitAmount(),
				Amount:                terms.GrossAmount(),
				DiscountAmount:        terms.DiscountAmount,
				TaxAmount:             terms.TaxAmount,
				TaxInclusiveAmount:    terms.TaxInclusiveAmount,
				AccessDurationHours:   terms.AccessDurationHours,
				ProviderAccessDefault: terms.ProviderAccessDefault,
				CreditGrant:           terms.CreditGrant,
			}}
		}

		var intervalMonths, intervalHours *int32
		if terms.RecurringIntervalMonths != nil && *terms.RecurringIntervalMonths > 0 {
			m := int32(*terms.RecurringIntervalMonths) // #nosec G115 -- validated cadence
			intervalMonths = &m
		} else {
			hours := int(terms.PeriodEnd.Sub(terms.PeriodStart) / time.Hour)
			if hours > 0 {
				h := int32(hours) // #nosec G115 -- validated cadence
				intervalHours = &h
			}
		}

		lineIDs := make([]uuid.UUID, len(items))
		for i, item := range items {
			product, err := q.GetProductByID(ctx, gen.GetProductByIDParams{
				MerchantID: merchantID,
				ID:         item.ProductID,
			})
			if err != nil {
				return res, err
			}
			claim := ownership.Key(product.ID, product.TierGroup)
			desc := strings.TrimSpace(item.Description)
			if desc == "" {
				desc = strings.TrimSpace(item.ProductName)
			}
			if desc == "" {
				desc = product.DisplayName
			}
			if desc == "" {
				desc = "Subscription renewal"
			}
			var qtyPtr *int32
			if item.Quantity != nil {
				v := int32(*item.Quantity) // #nosec G115 -- bounded seat count
				qtyPtr = &v
			}
			var accessPtr *int32
			if item.AccessDurationHours != nil && *item.AccessDurationHours > 0 {
				v := int32(*item.AccessDurationHours) // #nosec G115 -- bounded access duration
				accessPtr = &v
			}
			var creditJSON []byte
			if item.CreditGrant != nil {
				creditJSON, err = json.Marshal(item.CreditGrant)
				if err != nil {
					return res, err
				}
			}
			var subItemID *uuid.UUID
			if item.SubscriptionItemID != uuid.Nil {
				id := item.SubscriptionItemID
				subItemID = &id
			}
			lineIDs[i] = uuidutil.NewV7()
			if err := q.AddUsageConsolidatedSubLine(ctx, gen.AddUsageConsolidatedSubLineParams{
				MerchantID:            merchantID,
				ID:                    lineIDs[i],
				InvoiceID:             draftInvoiceID,
				CustomerID:            customerID,
				PriceID:               item.PriceID,
				ProductID:             item.ProductID,
				Description:           desc,
				Quantity:              qtyPtr,
				UnitAmount:            item.UnitAmount,
				Amount:                item.Amount,
				DiscountAmount:        item.DiscountAmount,
				TaxAmount:             item.TaxAmount,
				TaxInclusiveAmount:    item.TaxInclusiveAmount,
				Ownership:             string(catalogwire.OwnershipUnique),
				ClaimKey:              &claim,
				BillingIntervalHours:  intervalHours,
				BillingIntervalMonths: intervalMonths,
				AccessDurationHours:   accessPtr,
				CreditGrant:           creditJSON,
				SubscriptionID:        sub.ID,
				SubscriptionItemID:    subItemID,
				ServiceStartsAt:       terms.PeriodStart.UTC(),
				ServiceEndsAt:         terms.PeriodEnd.UTC(),
				Now:                   now,
			}); err != nil {
				return res, err
			}

			lineNet := max(item.Amount-item.DiscountAmount+item.TaxAmount, 0)
			res.AddedTotal += lineNet
			res.Tax.Amount += item.TaxAmount
			res.Tax.Inclusive += item.TaxInclusiveAmount
			if lineNet > 0 && item.CreditGrant == nil {
				pid := item.ProductID
				res.Allocations = append(res.Allocations, ledger.ScopedAllocation{
					Scope:  ledger.DrawScope{Origin: billing.InvoiceOriginSubscription, ProductID: &pid},
					Amount: lineNet,
				})
			}
		}
		if terms.TaxProvider == billing.TaxProviderExternal {
			if err := addConsolidatedTax(ctx, q, merchantID, draftInvoiceID, terms, lineIDs, now); err != nil {
				return res, err
			}
		}

		// Advance the subscription period via canonical subscription facts and
		// ReprojectEngine so billing.subscriptions, facts, and MRR stay in sync.
		by := subscriptionlog.By(ctx, "consolidated_renewal")
		renewFactAt := now.UTC()
		if terms.ScheduledChangeAt != nil {
			appAt, err := monotonicFactTime(ctx, q, sub.MerchantID, sub.ID, now, subscriptionlog.FactScheduledChangeApplied)
			if err != nil {
				return res, err
			}
			pid := terms.PriceID
			prodID := terms.ProductID
			if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
				MerchantID:     sub.MerchantID,
				SubscriptionID: sub.ID,
				FactType:       subscriptionlog.FactScheduledChangeApplied,
				EffectiveAt:    appAt,
				ObservedAt:     now.UTC(),
				DedupeKey:      "consolidated_sched_apply:" + terms.SubscriptionID.String() + ":" + terms.PeriodStart.UTC().Format(time.RFC3339Nano),
				Source:         subscriptionlog.NormalizeFactSource(by.Origin, "system"),
				Actor:          by.Actor,
				Executor:       by.Executor,
				OperationID:    by.OperationID,
				PriceID:        &pid,
				ProductID:      &prodID,
				Payload: map[string]any{
					"from_price_id":                    terms.FromPriceID,
					"price_id":                         terms.PriceID,
					"product_id":                       terms.ProductID,
					"quantity":                         CloneQuantity(terms.Quantity),
					"calendar_anchor_at":               utcTimePtr(terms.CalendarAnchor),
					"access_duration_hours_snapshot":   terms.AccessDurationHours,
					"provider_access_default_snapshot": terms.ProviderAccessDefault,
					"decision":                         "applied",
				},
			}); err != nil {
				return res, err
			}
			renewFactAt = maxTime(renewFactAt, appAt)
		}

		planAt, err := monotonicFactTime(ctx, q, sub.MerchantID, sub.ID, maxTime(now, renewFactAt), subscriptionlog.FactPlanChanged)
		if err != nil {
			return res, err
		}
		pid := terms.PriceID
		prodID := terms.ProductID
		if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
			MerchantID:     sub.MerchantID,
			SubscriptionID: sub.ID,
			FactType:       subscriptionlog.FactPlanChanged,
			EffectiveAt:    planAt,
			ObservedAt:     now.UTC(),
			DedupeKey:      "consolidated_renewal:" + terms.SubscriptionID.String() + ":" + terms.PeriodStart.UTC().Format(time.RFC3339Nano),
			Source:         subscriptionlog.NormalizeFactSource(by.Origin, "system"),
			Actor:          by.Actor,
			Executor:       by.Executor,
			OperationID:    by.OperationID,
			PriceID:        &pid,
			ProductID:      &prodID,
			Payload: map[string]any{
				"price_id":                         terms.PriceID,
				"product_id":                       terms.ProductID,
				"quantity":                         CloneQuantity(terms.Quantity),
				"calendar_anchor_at":               utcTimePtr(terms.CalendarAnchor),
				"access_duration_hours_snapshot":   terms.AccessDurationHours,
				"provider_access_default_snapshot": terms.ProviderAccessDefault,
				"period_start":                     terms.PeriodStart.UTC(),
				"period_end":                       terms.PeriodEnd.UTC(),
			},
		}); err != nil {
			return res, err
		}
		renewFactAt = maxTime(renewFactAt, planAt)

		if _, err := ReprojectEngine(ctx, d, sub, maxTime(now, renewFactAt), by); err != nil {
			return res, fmt.Errorf("reproject consolidated subscription %s: %w", sub.ID, err)
		}
	}

	return res, nil
}

// addConsolidatedTax records on the draft usage invoice a consolidated
// renewal's external tax lines, after any earlier renewal's, against the
// lines lineIDs (by item position), and the provider and tax facts it was
// calculated with.
func addConsolidatedTax(ctx context.Context, q *gen.Queries, merchantID, invoiceID uuid.UUID, terms RenewalTerms, lineIDs []uuid.UUID, now time.Time) error {
	held, err := q.ListInvoiceTaxLines(ctx, gen.ListInvoiceTaxLinesParams{MerchantID: merchantID, InvoiceIds: []uuid.UUID{invoiceID}})
	if err != nil {
		return err
	}
	for _, tl := range terms.TaxLines {
		var lineID *uuid.UUID
		if tl.LinePosition != nil && *tl.LinePosition >= 0 && *tl.LinePosition < len(lineIDs) {
			lineID = &lineIDs[*tl.LinePosition]
		}
		position, err := safecast.Convert[int32](len(held) + tl.Position)
		if err != nil {
			return err
		}
		ratePPM, err := safecast.Convert[int32](tl.RatePPM)
		if err != nil {
			return err
		}
		if err := q.CreateInvoiceTaxLine(ctx, gen.CreateInvoiceTaxLineParams{
			MerchantID: merchantID, ID: uuidutil.NewV7(), InvoiceID: invoiceID, Position: position, InvoiceLineID: lineID,
			DisplayName: tl.DisplayName, Jurisdiction: tl.Jurisdiction, TaxType: string(tl.TaxType), RatePpm: ratePPM, Inclusive: tl.Inclusive,
			TaxableAmount: tl.TaxableAmount, TaxAmount: tl.TaxAmount, TaxabilityReason: string(tl.TaxabilityReason), ProviderRef: tl.ProviderRef,
			Now: now,
		}); err != nil {
			return err
		}
	}
	address, err := tax.MarshalOptionalJSON(terms.TaxAddress)
	if err != nil {
		return err
	}
	taxID, err := tax.MarshalOptionalJSON(terms.CustomerTaxID)
	if err != nil {
		return err
	}
	valuation, err := tax.MarshalOptionalJSON(terms.TaxValuation)
	if err != nil {
		return err
	}
	exempt := terms.TaxExempt
	if exempt == "" {
		exempt = billing.TaxExemptNone
	}
	return q.SetUsageDraftTax(ctx, gen.SetUsageDraftTaxParams{
		MerchantID: merchantID, ID: invoiceID, TaxProvider: string(terms.TaxProvider), TaxProviderKey: terms.TaxProviderKey,
		TaxBehavior: tax.BehaviorStringPtr(terms.TaxBehavior), TaxValuation: valuation, TaxAddress: address,
		TaxExempt: string(exempt), CustomerTaxID: taxID, Now: now,
	})
}
