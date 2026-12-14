package subscriptions

import (
	"context"
	"errors"
	"fmt"
	"time"

	catalogwire "github.com/open-rails/openrails/catalog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// SeatsChangeable reports whether a subscription's seats can change: an
// engine-owned NMI or Stripe subscription. Provider-owned and Solana
// subscriptions have none.
func SeatsChangeable(sub *models.Subscription) bool {
	return sub != nil && sub.CollectionPolicy == models.CollectionPolicyEngine && (sub.Rail == models.RailNMI || sub.Rail == models.RailStripe)
}

// LockSeatMembership locks and qualifies the engine membership a seat increase
// changes, under the caller's customer lock. Admission requires it open,
// unowned by any renewal and on the accepted card; completion only that it is
// the same obligation at the same seats.
func LockSeatMembership(ctx context.Context, d *db.DB, terms InitialMembershipTerms, rail models.Rail, admission bool) (*models.Subscription, error) {
	a := terms.Adds
	if d == nil || d.Pool() != nil || a == nil {
		return nil, errors.New("seat increase requires its transaction and accepted terms")
	}
	if terms.RecurringIntervalMonths != nil {
		return nil, errors.New("calendar subscription seat changes are not supported")
	}
	sub, err := NewSubscriptionRepo(d).GetByIDForUpdate(ctx, terms.SubscriptionID)
	if err != nil {
		return nil, err
	}
	// Completed, it may have moved to another PSP since: the charge stands where it ran.
	if sub.CustomerID != terms.CustomerID || admission && sub.PspID != terms.PSPID || sub.Rail != rail || !SeatsChangeable(sub) || sub.PriceID != terms.PriceID || sub.Quantity == nil || *sub.Quantity != a.FromQuantity || sub.CurrentPeriodEndsAt == nil || !sub.CurrentPeriodEndsAt.Equal(terms.PeriodEnd) {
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
	if sub.Status != models.StatusActive || sub.CancelAtPeriodEnd || !terms.PeriodEnd.After(terms.AcceptedAt) || sub.DeletionScheduledAt != nil {
		return nil, ErrUpgradeRenewalDue
	}
	if charged, err := PaymentMethodOf(ctx, d.Gen(ctx), sub); err != nil {
		return nil, err
	} else if charged == nil || *charged != terms.PaymentMethodID {
		return nil, ErrUpgradeReplacedChanged
	}
	if err := RefuseOwnedRebillTerms(ctx, d, sub); err != nil {
		if errors.Is(err, ErrRebillTermsCommitted) {
			return nil, ErrUpgradeRenewalDue
		}
		return nil, err
	}
	return sub, nil
}

// AddSeatsTx commits a paid seat increase in the caller's transaction: the
// membership bills the new seats from its next renewal, its access gives them
// from the accepted instant to the end it already had, and the charge is
// recorded with the seats it added. A pending change's seats are dropped. A
// staff change keeps its staff member and reason on the payment and queues
// the customer's notice.
func (s *SubscriptionLifecycleService) AddSeatsTx(ctx context.Context, txDB *db.DB, terms InitialMembershipTerms, rail models.Rail, transaction, custodian string, staff *StaffChange) error {
	sub, err := LockSeatMembership(ctx, txDB, terms, rail, false)
	if err != nil {
		return err
	}
	added := *terms.Quantity - terms.Adds.FromQuantity
	now := s.now()
	sourceKey := terms.PaymentID.String()
	if terms.PaymentID == uuid.Nil {
		sourceKey = fmt.Sprintf("seats:%s:%d:%d", sub.ID, *terms.Quantity, terms.AcceptedAt.UnixMicro())
	}
	q := txDB.Gen(ctx)
	by := subscriptionlog.By(ctx, "")
	planAt, err := monotonicFactTime(ctx, q, sub.MerchantID, sub.ID, now, subscriptionlog.FactPlanChanged)
	if err != nil {
		return err
	}
	priceID := sub.PriceID
	productID := sub.ProductID
	if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
		MerchantID:     sub.MerchantID,
		SubscriptionID: sub.ID,
		FactType:       subscriptionlog.FactPlanChanged,
		EffectiveAt:    planAt,
		ObservedAt:     now.UTC(),
		DedupeKey:      "seats:" + sourceKey,
		Source:         subscriptionlog.NormalizeFactSource(by.Origin, "api"),
		Actor:          by.Actor,
		Executor:       by.Executor,
		OperationID:    by.OperationID,
		PriceID:        &priceID,
		ProductID:      &productID,
		Payload: map[string]any{
			"price_id":                         sub.PriceID,
			"product_id":                       sub.ProductID,
			"quantity":                         CloneQuantity(terms.Quantity),
			"calendar_anchor_at":               utcTimePtr(sub.CalendarAnchorAt),
			"access_duration_hours_snapshot":   sub.AccessDurationHoursSnapshot,
			"provider_access_default_snapshot": sub.ProviderAccessDefaultSnapshot,
		},
	}); err != nil {
		return err
	}
	lastFactAt := planAt
	if pending := sub.Pending; pending != nil && pending.Quantity != nil {
		dropAt, err := monotonicFactTime(ctx, q, sub.MerchantID, sub.ID, maxTime(now, lastFactAt), subscriptionlog.FactScheduledChangeCanceled)
		if err != nil {
			return err
		}
		if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
			MerchantID:     sub.MerchantID,
			SubscriptionID: sub.ID,
			FactType:       subscriptionlog.FactScheduledChangeCanceled,
			EffectiveAt:    dropAt,
			ObservedAt:     now.UTC(),
			DedupeKey:      "seats_drop_pending:" + sourceKey + ":" + uuidutil.NewV7().String(),
			Source:         subscriptionlog.NormalizeFactSource(by.Origin, "api"),
			Actor:          by.Actor,
			Executor:       by.Executor,
			OperationID:    by.OperationID,
			Payload:        map[string]any{"decision": "canceled"},
		}); err != nil {
			return err
		}
		lastFactAt = maxTime(lastFactAt, dropAt)
		if pending.PriceID != sub.PriceID {
			setAt, err := monotonicFactTime(ctx, q, sub.MerchantID, sub.ID, maxTime(now, lastFactAt), subscriptionlog.FactScheduledChangeSet)
			if err != nil {
				return err
			}
			pendingPriceID := pending.PriceID
			effAt := terms.AcceptedAt.UTC().Truncate(time.Microsecond)
			if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
				MerchantID:     sub.MerchantID,
				SubscriptionID: sub.ID,
				FactType:       subscriptionlog.FactScheduledChangeSet,
				EffectiveAt:    setAt,
				ObservedAt:     now.UTC(),
				DedupeKey:      "seats_keep_pending:" + sourceKey + ":" + uuidutil.NewV7().String(),
				Source:         subscriptionlog.NormalizeFactSource(by.Origin, "api"),
				Actor:          by.Actor,
				Executor:       by.Executor,
				OperationID:    by.OperationID,
				PriceID:        &pendingPriceID,
				Payload: map[string]any{
					"from_price_id": sub.PriceID,
					"price_id":      pending.PriceID,
					"quantity":      nil,
					"effective_at":  effAt,
					"created_at":    effAt,
					"source":        string(billing.ScheduledChangeChange),
					"decision":      "scheduled",
				},
			}); err != nil {
				return err
			}
			lastFactAt = maxTime(lastFactAt, setAt)
		}
	}
	var payment *gen.BillingPayment
	if terms.Amount > 0 {
		token := charge.TokenTypePSPToken
		if custodian != "" {
			token = payments.DefaultTokenType(string(rail), custodian)
		}
		meta, err := models.ToJSONB(staff.Metadata(nil))
		if err != nil {
			return err
		}
		payment = &gen.BillingPayment{
			ID: terms.PaymentID, CustomerID: sub.CustomerID, SubscriptionID: &sub.ID,
			Rail: payments.RailPtr(rail), PspID: &terms.PSPID, TransactionID: transaction,
			Amount: terms.Amount, Currency: terms.Currency, TokenType: &token,
			Metadata:   meta,
			OccurredAt: terms.AcceptedAt, CreatedAt: now,
		}
		if err := payments.SetMethodCard(ctx, q, sub.MerchantID, terms.PaymentMethodID, payment); err != nil {
			return err
		}
	}
	description := terms.ProductName
	if description == "" {
		description = "Subscription seat increase"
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
		Owner: observed.OwnerEngine, Kind: "adjustment", SourceKind: "accepted_seat_change", SourceKey: sourceKey,
		Currency: terms.Currency, Total: grossTotal, CreditedAmount: terms.CreditedAmount, PeriodStart: terms.PeriodStart, PeriodEnd: terms.PeriodEnd,
		Payment: payment, Settled: true, SettlementSource: settlementSource,
		Lines: []observed.Line{{PriceID: &terms.PriceID, ProductID: &terms.ProductID, Description: description,
			Quantity: &added, UnitAmount: grossTotal / int64(added), Amount: grossTotal,
			BillingIntervalHours: terms.RecurringIntervalHours, AccessDurationHours: terms.AccessDurationHours}},
	}, now); err != nil {
		return fmt.Errorf("record seat increase invoice: %w", err)
	}
	if _, err := ReprojectEngine(ctx, txDB, sub, maxTime(now, lastFactAt), by); err != nil {
		return err
	}
	if err := s.resizeAccess(ctx, txDB, sub, terms.PeriodStart); err != nil || staff == nil {
		return err
	}
	_, err = QueueStaffChangeNotice(ctx, txDB, sub, StaffChangeNotice{
		Key: terms.PaymentID.String(), PriceID: terms.PriceID, ProductName: terms.ProductName, Quantity: terms.Quantity,
		Charged: terms.Amount, Currency: terms.Currency, TransactionID: transaction, NextAmount: terms.RecurringAmount, EffectiveAt: terms.AcceptedAt,
	})
	return err
}

// resizeAccess is a no-op because subscription seat access is derived on read
// from billing.subscription_items and billing.subscriptions.
func (s *SubscriptionLifecycleService) resizeAccess(_ context.Context, _ *db.DB, _ *models.Subscription, _ time.Time) error {
	return nil
}

// RenewalChange is what a deferred change asks the next renewal of an engine
// subscription to bill, computed from the subscription and its pending change
// as read.
type RenewalChange struct {
	ExpectedPriceID  uuid.UUID
	ExpectedQuantity *int
	// ExpectedPending is the pending change the target was computed from.
	ExpectedPending *models.ScheduledChange
	PriceID         uuid.UUID
	// Quantity is the seats from the renewal on; nil for a price without them.
	Quantity *int
	// Staff schedule the change at the customer's request.
	Staff *StaffChange
}

// ReplaceScheduledChange makes c the subscription's pending change, replacing
// a pending tier or seat change. A target that is what the subscription bills
// now only cancels the pending change. Nothing is charged; a renewal that
// already froze its terms refuses. A price migration's move waits while it
// is pending.
func (r *SubscriptionRepo) ReplaceScheduledChange(ctx context.Context, id uuid.UUID, c RenewalChange, now time.Time) error {
	return r.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := r.db.NewWithPgxTx(tx)
		sub, err := NewSubscriptionRepo(d).GetByIDForUpdate(ctx, id)
		if err != nil {
			return err
		}
		if sub.PriceID != c.ExpectedPriceID || !SameQuantity(sub.Quantity, c.ExpectedQuantity) || sub.CollectionPolicy != models.CollectionPolicyEngine {
			return ErrUpgradeReplacedChanged
		}
		if c.Quantity != nil && !SeatsChangeable(sub) {
			return errors.New("only an NMI or Stripe engine subscription has seats")
		}
		pending := sub.Pending
		if !pending.Same(c.ExpectedPending) {
			return ErrUpgradeReplacedChanged
		}
		clears := c.PriceID == sub.PriceID && SameQuantity(c.Quantity, sub.Quantity)
		var canceled uuid.UUID
		if pending != nil {
			if pending.PriceID == c.PriceID && SameQuantity(pending.Quantity, c.Quantity) {
				return nil
			}
			if canceled, err = CancelPendingChange(ctx, d, sub, now); err != nil {
				return err
			}
		}
		if clears {
			if err := RefuseOwnedRebillTerms(ctx, d, sub); err != nil {
				return err
			}
			if c.Staff == nil || pending == nil {
				return nil
			}
			return queueScheduledStaffNotice(ctx, d, sub, c.PriceID, c.Quantity, "canceled:"+canceled.String(), now)
		}
		scheduled, err := ScheduleChange(ctx, d, sub, NewScheduledChange{PriceID: c.PriceID, Quantity: CloneQuantity(c.Quantity), Staff: c.Staff}, now)
		if err != nil || c.Staff == nil {
			return err
		}
		return queueScheduledStaffNotice(ctx, d, sub, c.PriceID, c.Quantity, "scheduled:"+scheduled.String(), sub.Pending.EffectiveAt)
	})
}

// keepPendingPrice settles the pending change when seats were added now: its
// seats no longer apply, its price (another tier's) still does.
func keepPendingPrice(ctx context.Context, d *db.DB, sub *models.Subscription, now time.Time) error {
	pending := sub.Pending
	if pending == nil || pending.Quantity == nil {
		return nil
	}
	if err := dropPendingChange(ctx, d, sub, now); err != nil {
		return err
	}
	if pending.PriceID == sub.PriceID {
		return nil
	}
	_, err := insertChange(ctx, d, sub, NewScheduledChange{PriceID: pending.PriceID}, now)
	return err
}

// StaffChangeNotice is the customer's receipt of a change staff made at their
// request: the plan and seats from EffectiveAt, and what it charged now.
type StaffChangeNotice struct {
	// Key names the change: its operation or scheduled change.
	Key           string
	PriceID       uuid.UUID
	ProductName   string
	Quantity      *int
	Charged       int64
	Currency      string
	TransactionID string
	NextAmount    int64
	EffectiveAt   time.Time
}

// QueueStaffChangeNotice queues the notice once per change in the caller's
// transaction. OpenRails emails it when the merchant turns its type on.
func QueueStaffChangeNotice(ctx context.Context, d *db.DB, sub *models.Subscription, n StaffChangeNotice) (*models.NotificationEvent, error) {
	refs, err := db.PriceReferences(ctx, d.Gen(ctx), []uuid.UUID{sub.PriceID, n.PriceID})
	if err != nil {
		return nil, err
	}
	next, at := n.NextAmount, n.EffectiveAt.UTC()
	data := models.NotificationData{
		Source: "staff", Message: "Changed by support at your request.",
		SubscriptionID: billing.SubscriptionID(sub.ID), FromPriceID: refs[sub.PriceID], ToPriceID: refs[n.PriceID], ToProductName: n.ProductName,
		Quantity: CloneQuantity(n.Quantity), Currency: catalogwire.Currency(n.Currency), NewAmount: &next, EffectiveAt: &at, TransactionID: n.TransactionID,
	}
	if n.Charged > 0 {
		charged := n.Charged
		data.Amount = &charged
	}
	notice := &models.NotificationEvent{ID: uuidutil.ChildV7(sub.ID, "staff_change:"+n.Key), CustomerID: sub.CustomerID, EventType: models.NotificationSubscriptionChanged, Data: data}
	if err := CreateNotificationIfAbsent(ctx, d, notice); err != nil {
		return nil, fmt.Errorf("queue staff change notice for %s: %w", sub.ID, err)
	}
	return notice, nil
}

// queueScheduledStaffNotice snapshots the committed schedule, without any
// channel or presentation work after the transaction has ended.
func queueScheduledStaffNotice(ctx context.Context, d *db.DB, sub *models.Subscription, priceID uuid.UUID, quantity *int, key string, at time.Time) error {
	price, err := catalog.NewPriceService(d).GetByID(ctx, priceID)
	if err != nil {
		return err
	}
	product, err := catalog.NewProductService(d).GetByID(ctx, price.ProductID)
	if err != nil {
		return err
	}
	amount, err := SeatAmount(price.Amount, quantity)
	if err != nil {
		return err
	}
	_, err = QueueStaffChangeNotice(ctx, d, sub, StaffChangeNotice{Key: key, PriceID: priceID, ProductName: product.DisplayName, Quantity: quantity, Currency: price.Currency, NextAmount: amount, EffectiveAt: at})
	return err
}
