package subscriptions

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/servicelog"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// ErrUpgradeRenewalDue refuses an engine upgrade while the membership it would
// upgrade has an ended period or an unresolved renewal: the renewal settles
// first, so one paid period is never billed by two operations.
var ErrUpgradeRenewalDue = errors.New("engine upgrade waits for the current renewal to settle")

// ErrRenewalHeldByUpgrade defers a due renewal while an unresolved engine
// upgrade owns the membership; the next due pass admits it if the upgrade is
// refused.
var ErrRenewalHeldByUpgrade = errors.New("renewal waits for an unresolved tier upgrade")

// ErrUpgradeReplacedChanged refuses an engine upgrade whose target membership
// no longer matches the terms the customer accepted.
var ErrUpgradeReplacedChanged = errors.New("membership changed since the upgrade was quoted")

// LockReplacedMembership locks and qualifies the engine membership an upgrade
// mutates, under the caller's customer lock. Admission requires it open and
// unowned by any renewal; completion (admission false) only that it is the
// same obligation the customer accepted to upgrade.
func LockReplacedMembership(ctx context.Context, d *db.DB, terms InitialMembershipTerms, rail models.Rail, admission bool) (*models.Subscription, error) {
	r := terms.Replaces
	if d == nil || d.Pool() != nil || r == nil {
		return nil, errors.New("replaced membership requires its transaction and accepted terms")
	}
	sub, err := NewSubscriptionRepo(d).GetByIDForUpdate(ctx, r.SubscriptionID)
	if err != nil {
		return nil, err
	}
	if err := qualifyReplacedMembership(ctx, d, sub, terms, rail, admission); err != nil {
		return nil, err
	}
	return sub, nil
}

func qualifyReplacedMembership(ctx context.Context, d *db.DB, sub *models.Subscription, terms InitialMembershipTerms, rail models.Rail, admission bool) error {
	r := terms.Replaces
	// Completed, it may have moved to another PSP since: the charge stands where it ran.
	if sub.CustomerID != terms.CustomerID || admission && sub.PspID != terms.PSPID || sub.Rail != rail || sub.CollectionPolicy != models.CollectionPolicyEngine {
		return ErrUpgradeReplacedChanged
	}
	if !admission && sub.Status == models.StatusEnded {
		return nil
	}
	if sub.PriceID != r.PriceID || sub.CurrentPeriodEndsAt == nil || !sub.CurrentPeriodEndsAt.Equal(r.PeriodEnd) {
		return ErrUpgradeReplacedChanged
	}
	if !admission {
		if !sub.CancelAtPeriodEnd && sub.Status != models.StatusActive && sub.Status != models.StatusPastDue {
			return ErrUpgradeReplacedChanged
		}
		return nil
	}
	if sub.Status != models.StatusActive || sub.CancelAtPeriodEnd || !r.PeriodEnd.After(terms.AcceptedAt) || sub.DeletionScheduledAt != nil {
		return ErrUpgradeRenewalDue
	}
	if charged, err := PaymentMethodOf(ctx, d.Gen(ctx), sub); err != nil {
		return err
	} else if charged == nil || *charged != terms.PaymentMethodID {
		return ErrUpgradeReplacedChanged
	}
	if err := RefuseOwnedRebillTerms(ctx, d, sub); err != nil {
		if errors.Is(err, ErrRebillTermsCommitted) {
			return ErrUpgradeRenewalDue
		}
		return err
	}
	if terms.PriceID != sub.PriceID {
		q := d.Gen(ctx)
		currentPrice, err := q.GetPriceByID(ctx, gen.GetPriceByIDParams{MerchantID: sub.MerchantID, ID: sub.PriceID})
		if err != nil {
			return err
		}
		targetPrice, err := q.GetPriceByID(ctx, gen.GetPriceByIDParams{MerchantID: sub.MerchantID, ID: terms.PriceID})
		if err != nil {
			return err
		}
		if err := refusePrimaryCadenceChangeWithAddons(ctx, q, sub.MerchantID, sub.ID, &currentPrice, &targetPrice); err != nil {
			return err
		}
	}
	return nil
}

func upgradeInvoiceSourceKey(terms InitialMembershipTerms) string {
	if terms.PaymentID != uuid.Nil {
		return terms.PaymentID.String()
	}
	return terms.SubscriptionID.String() + ":" + terms.PriceID.String() + ":" + terms.PeriodStart.UTC().Format(time.RFC3339Nano)
}

func upgradeAlreadyApplied(ctx context.Context, txDB *db.DB, sub *models.Subscription, terms InitialMembershipTerms, rail models.Rail, transaction, sourceKey string) (bool, error) {
	if sub.CustomerID != terms.CustomerID || sub.Rail != rail || sub.CollectionPolicy != models.CollectionPolicyEngine {
		return false, nil
	}
	inv, err := txDB.Gen(ctx).GetInvoiceBySource(ctx, gen.GetInvoiceBySourceParams{
		MerchantID: sub.MerchantID, PspID: terms.PSPID, SourceKind: "accepted_upgrade", SourceKey: sourceKey,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if inv.SubscriptionID == nil || *inv.SubscriptionID != sub.ID || inv.CustomerID != terms.CustomerID ||
		inv.Total != terms.Amount || inv.Currency != terms.Currency ||
		inv.PeriodStartsAt == nil || !inv.PeriodStartsAt.Equal(terms.PeriodStart) ||
		inv.PeriodEndsAt == nil || !inv.PeriodEndsAt.Equal(terms.PeriodEnd) {
		return false, errors.New("recorded upgrade invoice contradicts accepted upgrade terms")
	}
	if terms.Amount > 0 {
		payment, err := payments.NewPaymentService(txDB).GetByID(ctx, terms.PaymentID)
		if err != nil {
			return false, err
		}
		landed := terms
		landed.SubscriptionID = sub.ID
		if err := ValidateInitialMembershipPayment(landed, payment, rail, transaction); err != nil {
			return false, err
		}
	}
	return true, nil
}

// UpgradeEngineInPlaceTx commits an accepted engine immediate tier upgrade in
// the caller's transaction, mutating the existing subscription in place; a
// Successor upgrade, recorded earlier, completes on it too.
//
// It preserves SubscriptionID, checkout_session_id, StartedAt, mandates, and
// payment method links; clears any pending scheduled change; updates price,
// product, seats, access snapshot, and the fresh period [PeriodStart, PeriodEnd);
// revokes prior subscription/grace windows at PeriodStart and grants the fresh
// period's access is derived on read; and
// records the prorated adjustment invoice (and payment when Amount > 0) linked
// to the existing SubscriptionID. Replaying the same upgrade terms is idempotent
// even after subsequent mutations on the subscription.
// An upgrade settling after its subscription ended leaves it unchanged and records its charge for refund.
func (s *SubscriptionLifecycleService) UpgradeEngineInPlaceTx(ctx context.Context, txDB *db.DB, terms InitialMembershipTerms, rail models.Rail, transaction, custodian, sourceKey string, staff *StaffChange, paymentMetadata map[string]any) (*models.Subscription, error) {
	if txDB == nil || txDB.Pool() != nil || terms.Replaces == nil {
		return nil, errors.New("engine upgrade requires its transaction and accepted terms")
	}
	if err := terms.ValidateRecorded(); err != nil {
		return nil, err
	}
	if (terms.Amount > 0) != (strings.TrimSpace(transaction) != "") {
		return nil, errors.New("engine upgrade payment contradicts its accepted amount")
	}
	repo := NewSubscriptionRepo(txDB, s.Clock())
	sub, err := repo.GetByIDForUpdate(ctx, terms.Replaces.SubscriptionID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(sourceKey) == "" {
		sourceKey = upgradeInvoiceSourceKey(terms)
	}
	if applied, err := upgradeAlreadyApplied(ctx, txDB, sub, terms, rail, transaction, sourceKey); err != nil {
		return nil, err
	} else if applied {
		return sub, nil
	}
	if err := qualifyReplacedMembership(ctx, txDB, sub, terms, rail, false); err != nil {
		return nil, err
	}
	ended := sub.Status == models.StatusEnded
	if ended && terms.Amount == 0 {
		// Skip the invoice so entitlement recompute cannot grant the new tier for the quoted period.
		return sub, nil
	}
	// The period starts at its quote; the row changes at completion, which
	// the customer's authentication may delay.
	now := s.now()
	var prior models.Subscription
	var lastFactAt time.Time
	if !ended {
		q := txDB.Gen(ctx)
		by := subscriptionlog.By(ctx, "tier_change_paid")
		prior = *sub
		if sub.Pending != nil {
			dropAt, err := monotonicFactTime(ctx, q, sub.MerchantID, sub.ID, now, subscriptionlog.FactScheduledChangeCanceled)
			if err != nil {
				return nil, err
			}
			if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
				MerchantID:     sub.MerchantID,
				SubscriptionID: sub.ID,
				FactType:       subscriptionlog.FactScheduledChangeCanceled,
				EffectiveAt:    dropAt,
				ObservedAt:     now.UTC(),
				DedupeKey:      "upgrade_drop_pending:" + sourceKey + ":" + uuidutil.NewV7().String(),
				Source:         subscriptionlog.NormalizeFactSource(by.Origin, "api"),
				Actor:          by.Actor,
				Executor:       by.Executor,
				OperationID:    by.OperationID,
				Payload:        map[string]any{"decision": "canceled"},
			}); err != nil {
				return nil, err
			}
			lastFactAt = maxTime(lastFactAt, dropAt)
		}
		effAt, err := monotonicFactTime(ctx, q, sub.MerchantID, sub.ID, now, subscriptionlog.FactPlanChanged)
		if err != nil {
			return nil, err
		}
		if sub.CancelAtPeriodEnd && sub.CanceledAt != nil && !terms.PeriodStart.UTC().After(*sub.CanceledAt) {
			effAt = terms.PeriodStart.UTC()
		}
		priceID := terms.PriceID
		productID := terms.ProductID
		if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
			MerchantID:     sub.MerchantID,
			SubscriptionID: sub.ID,
			FactType:       subscriptionlog.FactPlanChanged,
			EffectiveAt:    effAt,
			ObservedAt:     now.UTC(),
			DedupeKey:      "upgrade:" + sourceKey,
			Source:         subscriptionlog.NormalizeFactSource(by.Origin, "api"),
			Actor:          by.Actor,
			Executor:       by.Executor,
			OperationID:    by.OperationID,
			PriceID:        &priceID,
			ProductID:      &productID,
			Payload: map[string]any{
				"price_id":                         terms.PriceID,
				"product_id":                       terms.ProductID,
				"quantity":                         CloneQuantity(terms.Quantity),
				"calendar_anchor_at":               utcTimePtr(terms.CalendarAnchor),
				"access_duration_hours_snapshot":   terms.AccessDurationHours,
				"provider_access_default_snapshot": terms.ProviderAccessDefault,
				"prorated":                         true,
				"period_start":                     terms.PeriodStart.UTC(),
				"period_end":                       terms.PeriodEnd.UTC(),
			},
		}); err != nil {
			return nil, err
		}
		lastFactAt = maxTime(lastFactAt, effAt)
	}
	var payment *gen.BillingPayment
	if terms.Amount > 0 {
		token := charge.TokenTypePSPToken
		if custodian != "" {
			token = payments.DefaultTokenType(string(rail), custodian)
		}
		var meta map[string]any
		if len(paymentMetadata) > 0 {
			meta = maps.Clone(paymentMetadata)
		}
		if ended {
			if meta == nil {
				meta = make(map[string]any)
			}
			meta["refund_review"] = LateChargeReview
		}
		rawMeta, err := models.ToJSONB(staff.Metadata(meta))
		if err != nil {
			return nil, err
		}
		payment = &gen.BillingPayment{
			ID: terms.PaymentID, CustomerID: sub.CustomerID, SubscriptionID: &sub.ID,
			Rail: payments.RailPtr(rail), PspID: &terms.PSPID, TransactionID: transaction,
			Amount: terms.Amount, Currency: terms.Currency, TokenType: &token,
			Metadata:   rawMeta,
			OccurredAt: terms.AcceptedAt, CreatedAt: now,
		}
		if err := payments.SetMethodCard(ctx, txDB.Gen(ctx), sub.MerchantID, terms.PaymentMethodID, payment); err != nil {
			return nil, err
		}
	}
	var interval *int
	if terms.RecurringIntervalMonths == nil {
		h := int(terms.PeriodEnd.Sub(terms.PeriodStart) / time.Hour)
		if terms.RecurringIntervalHours != nil {
			h = *terms.RecurringIntervalHours
		}
		interval = &h
	}
	description := terms.ProductName
	if description == "" {
		description = "Subscription upgrade"
	}
	grossTotal := terms.Amount + terms.CreditedAmount
	settlementSource := "cash"
	if terms.CreditedAmount > 0 {
		if terms.Amount == 0 {
			settlementSource = "credit"
		} else {
			settlementSource = "mixed"
		}
	}
	if _, err := observed.Record(ctx, txDB, observed.Bill{
		PSPID: terms.PSPID, CustomerID: sub.CustomerID, SubscriptionID: &sub.ID,
		Owner: observed.OwnerEngine, Kind: "adjustment", SourceKind: "accepted_upgrade", SourceKey: sourceKey,
		Currency: terms.Currency, Total: grossTotal, CreditedAmount: terms.CreditedAmount, PeriodStart: terms.PeriodStart, PeriodEnd: terms.PeriodEnd, DueAt: terms.PeriodStart,
		Payment: payment, Settled: true, SettlementSource: settlementSource,
		Lines: []observed.Line{{
			PriceID: &terms.PriceID, ProductID: &terms.ProductID, Description: description,
			Quantity: terms.Quantity, UnitAmount: grossTotal / int64(SeatCount(terms.Quantity)), Amount: grossTotal,
			BillingIntervalHours: interval, BillingIntervalMonths: terms.RecurringIntervalMonths,
			AccessDurationHours: terms.AccessDurationHours, ProviderAccessDefault: terms.ProviderAccessDefault,
		}},
	}, now); err != nil {
		return nil, fmt.Errorf("record upgrade invoice: %w", err)
	}
	if !ended {
		if _, err := ReprojectEngine(ctx, txDB, sub, maxTime(now, lastFactAt), subscriptionlog.By(ctx, "tier_change_paid")); err != nil {
			return nil, err
		}
		if prior.ProductID != uuid.Nil && prior.ProductID != terms.ProductID {
			if err := servicelog.EndSubscriptionProductLines(ctx, txDB.Gen(ctx), sub.MerchantID, sub.ID, prior.ProductID, now); err != nil {
				return nil, fmt.Errorf("end replaced tier invoice lines: %w", err)
			}
		}
	}
	if staff != nil && !ended {
		if _, err := QueueStaffChangeNotice(ctx, txDB, &prior, StaffChangeNotice{
			Key: sourceKey, PriceID: terms.PriceID, ProductName: terms.ProductName, Quantity: terms.Quantity,
			Charged: terms.Amount, Currency: terms.Currency, TransactionID: transaction, NextAmount: terms.RecurringAmount, EffectiveAt: terms.AcceptedAt,
		}); err != nil {
			return nil, err
		}
	}
	return sub, nil
}

// InPlaceTierChange is an accepted tier change of a provider-billed
// subscription whose provider schedule was already moved to the new amount.
// The subscription row, its rail reference and its period end are kept.
type InPlaceTierChange struct {
	AccessDurationHours   *int
	ProviderAccessDefault bool
	SubscriptionID        uuid.UUID
	FromPriceID           uuid.UUID
	PriceID               uuid.UUID
	ProductID             uuid.UUID
	RailSubscriptionID    string
	PeriodEnd             time.Time
	At                    time.Time
	Payment               *gen.BillingPayment
	Downgrade             bool
}

// ChangeTierInPlaceTx commits an in-place tier change in the caller's
// transaction. An upgrade switches price, product and access at At and records
// its proration payment; a downgrade schedules the price for the renewal at
// PeriodEnd, when the mirrored renewal applies it.
func (s *SubscriptionLifecycleService) ChangeTierInPlaceTx(ctx context.Context, txDB *db.DB, c InPlaceTierChange) error {
	repo := NewSubscriptionRepo(txDB)
	sub, err := repo.GetByIDForUpdate(ctx, c.SubscriptionID)
	if err != nil {
		return err
	}
	if sub.CollectionPolicy == models.CollectionPolicyEngine || sub.RailSubscriptionID != c.RailSubscriptionID || sub.PriceID != c.FromPriceID ||
		sub.CurrentPeriodEndsAt == nil || !sub.CurrentPeriodEndsAt.Equal(c.PeriodEnd) || sub.CancelAtPeriodEnd || (sub.Status != models.StatusActive && sub.Status != models.StatusPastDue) {
		return fmt.Errorf("subscription changed since the tier change was accepted; the provider schedule already bills the new amount")
	}
	if c.Downgrade {
		return RecordProviderChange(ctx, txDB, sub, c.PriceID, c.At)
	}
	if err := dropPendingChange(ctx, txDB, sub, c.At); err != nil {
		return err
	}
	priorProductID := sub.ProductID
	q := txDB.Gen(ctx)
	by := subscriptionlog.By(ctx, "")
	factAt, err := monotonicFactTime(ctx, q, sub.MerchantID, sub.ID, c.At, subscriptionlog.FactPlanChanged)
	if err != nil {
		return err
	}
	priceID := c.PriceID
	productID := c.ProductID
	if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
		MerchantID:     sub.MerchantID,
		SubscriptionID: sub.ID,
		FactType:       subscriptionlog.FactPlanChanged,
		EffectiveAt:    factAt,
		ObservedAt:     c.At.UTC(),
		DedupeKey:      "tier_change_in_place:" + sub.ID.String() + ":" + uuidutil.NewV7().String(),
		Source:         subscriptionlog.NormalizeFactSource(by.Origin, "api"),
		Actor:          by.Actor,
		Executor:       by.Executor,
		OperationID:    by.OperationID,
		PriceID:        &priceID,
		ProductID:      &productID,
		Payload: map[string]any{
			"price_id":                         c.PriceID,
			"product_id":                       c.ProductID,
			"access_duration_hours_snapshot":   c.AccessDurationHours,
			"provider_access_default_snapshot": c.ProviderAccessDefault,
		},
	}); err != nil {
		return err
	}
	if _, err := ReprojectEngine(ctx, txDB, sub, maxTime(c.At, factAt), by, subscriptionlog.WithSkipVerification()); err != nil {
		return err
	}
	if priorProductID != uuid.Nil && priorProductID != c.ProductID {
		if err := servicelog.EndSubscriptionProductLines(ctx, txDB.Gen(ctx), sub.MerchantID, sub.ID, priorProductID, c.At); err != nil {
			return fmt.Errorf("end replaced tier invoice lines: %w", err)
		}
	}
	if err := s.SwitchTierAccess(ctx, txDB, sub, c.At); err != nil {
		return err
	}
	if c.Payment != nil {
		return payments.NewPaymentService(txDB, s.Clock()).Create(ctx, c.Payment)
	}
	return nil
}

// SwitchTierAccess validates the paid period's end on a tier change. Tier
// access and renewal grace are derived on read from the updated subscription.
func (s *SubscriptionLifecycleService) SwitchTierAccess(_ context.Context, _ *db.DB, sub *models.Subscription, _ time.Time) error {
	if sub.CurrentPeriodEndsAt == nil {
		return errors.New("a tier change needs its paid period's end")
	}
	return nil
}
