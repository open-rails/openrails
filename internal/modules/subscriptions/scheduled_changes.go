package subscriptions

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// A subscription's one pending change of its own (Subscription.Pending, its
// pending_ columns): a price, a seat count, or both, applied at its first
// renewal on or after EffectiveAt, from the customer or staff. Every writer
// holds the subscription's row lock, the same lock renewal admission and
// completion take, and records the change as a pending_change subscription
// change. A price migration's move is its rule's (price_migration.go), read
// beside it.

var (
	ErrChangeAlreadyScheduled = apperr.New(http.StatusConflict, billing.CodeScheduledChangeExists, "the subscription already has a scheduled change")
	// ErrScheduledChangeNotFound: CancelPendingChange found nothing pending.
	ErrScheduledChangeNotFound = errors.New("the subscription has no scheduled change")
	// errChangeNotScheduled: a transition lost to another.
	errChangeNotScheduled = errors.New("scheduled change is no longer scheduled")
)

// NewScheduledChange is one change to schedule.
type NewScheduledChange struct {
	// PriceID is the price billed from the change on; a seat change passes
	// the subscription's own.
	PriceID uuid.UUID
	// Quantity is the seats from then on; nil keeps the subscription's.
	Quantity *int
	// EffectiveAt zero is now: the next renewal.
	EffectiveAt time.Time
	// Staff scheduled the change at the customer's request.
	Staff *StaffChange
}

func requireTx(d *db.DB) error {
	if d == nil || d.Pool() != nil {
		return errors.New("scheduled changes are written in the caller's transaction")
	}
	return nil
}

// ScheduleChange makes c sub's pending change and answers the change that
// records it. d is the caller's transaction, in which sub was locked
// (GetByIDForUpdate). It refuses ErrChangeAlreadyScheduled while another is
// pending, ErrRebillTermsCommitted while an accepted renewal owns the terms
// and ErrUpgradeRenewalDue once the period has ended: the change would apply
// to a renewal already due.
func ScheduleChange(ctx context.Context, d *db.DB, sub *models.Subscription, c NewScheduledChange, now time.Time) (uuid.UUID, error) {
	if err := requireTx(d); err != nil {
		return uuid.Nil, err
	}
	if sub.CurrentPeriodEndsAt == nil || !sub.CurrentPeriodEndsAt.After(now) {
		return uuid.Nil, ErrUpgradeRenewalDue
	}
	q := d.Gen(ctx)
	var currentPrice, targetPrice gen.BillingPrice
	for i, priceID := range []uuid.UUID{sub.PriceID, c.PriceID} {
		price, err := q.GetPriceByID(ctx, gen.GetPriceByIDParams{MerchantID: sub.MerchantID, ID: priceID})
		if err != nil {
			return uuid.Nil, err
		}
		if i == 0 {
			currentPrice = price
		} else {
			targetPrice = price
		}
		product, err := q.GetProductByID(ctx, gen.GetProductByIDParams{MerchantID: sub.MerchantID, ID: price.ProductID})
		if err != nil {
			return uuid.Nil, err
		}
		if len(product.CreditGrant) > 0 && string(product.CreditGrant) != "null" {
			return uuid.Nil, apperr.New(http.StatusConflict, billing.CodeSubscriptionChangeRefused,
				"credit subscriptions cannot change plans or seats; cancel and purchase the new plan")
		}
	}
	if err := refusePrimaryCadenceChangeWithAddons(ctx, q, sub.MerchantID, sub.ID, &currentPrice, &targetPrice); err != nil {
		return uuid.Nil, err
	}
	// A paid add-on still settling was priced on the current cadence.
	if cadence := mrrhistory.PriceCadence(&currentPrice); cadence == "" || cadence != mrrhistory.PriceCadence(&targetPrice) {
		if _, err := q.GetUnresolvedSubscriptionInitialMembership(ctx, gen.GetUnresolvedSubscriptionInitialMembershipParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID}); err == nil {
			return uuid.Nil, apperr.New(http.StatusConflict, billing.CodeSubscriptionChangeInFlight, "another change is already in flight for this subscription")
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, err
		}
	}
	if err := RefuseOwnedRebillTerms(ctx, d, sub); err != nil {
		return uuid.Nil, err
	}
	return insertChange(ctx, d, sub, c, now)
}

// RecordProviderChange records a tier change the provider already holds (its
// schedule was moved when the change was accepted), in the caller's
// transaction on the locked subscription.
func RecordProviderChange(ctx context.Context, d *db.DB, sub *models.Subscription, priceID uuid.UUID, now time.Time) error {
	_, err := insertChange(ctx, d, sub, NewScheduledChange{PriceID: priceID}, now)
	return err
}

// insertChange records a change whose provider side was already decided
// (an accepted in-place tier change): no rebill-ownership refusal.
func insertChange(ctx context.Context, d *db.DB, sub *models.Subscription, c NewScheduledChange, now time.Time) (uuid.UUID, error) {
	if c.PriceID == uuid.Nil || (c.Quantity != nil && *c.Quantity < 1) || (c.Staff != nil && !c.Staff.valid()) {
		return uuid.Nil, errors.New("scheduled change is incomplete")
	}
	if sub.Pending != nil {
		return uuid.Nil, ErrChangeAlreadyScheduled
	}
	effective := c.EffectiveAt
	if effective.IsZero() {
		effective = now
	}
	change := &models.ScheduledChange{FromPriceID: sub.PriceID, PriceID: c.PriceID, Quantity: CloneQuantity(c.Quantity),
		EffectiveAt: effective.UTC().Truncate(time.Microsecond), Source: billing.ScheduledChangeChange, CreatedAt: now.UTC().Truncate(time.Microsecond)}
	id, err := setPending(ctx, d, sub, change, "scheduled", c.Staff, now)
	if errors.Is(err, errChangeNotScheduled) {
		return uuid.Nil, ErrChangeAlreadyScheduled
	}
	return id, err
}

// setPending makes change sub's pending change, or clears it (nil), and
// answers the pending_change that records it with decision.
func setPending(ctx context.Context, d *db.DB, sub *models.Subscription, change *models.ScheduledChange, decision string, staff *StaffChange, now time.Time) (uuid.UUID, error) {
	if err := requireTx(d); err != nil {
		return uuid.Nil, err
	}
	q := d.Gen(ctx)
	curRow, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: sub.MerchantID, ID: sub.ID})
	if err != nil {
		return uuid.Nil, err
	}
	if (curRow.PendingPriceID == nil) != (change != nil) {
		return uuid.Nil, errChangeNotScheduled
	}
	by := subscriptionlog.By(ctx, decision)
	if staff != nil {
		by.Actor = staff.Invoker
		by.CancelReason = staff.Reason
	}
	var (
		factType  string
		dedupeKey string
		priceID   *uuid.UUID
		payload   map[string]any
	)
	if change != nil {
		factType = subscriptionlog.FactScheduledChangeSet
		dedupeKey = "pending_set:" + uuidutil.NewV7().String()
		pid := change.PriceID
		priceID = &pid
		payload = map[string]any{
			"from_price_id": change.FromPriceID,
			"price_id":      change.PriceID,
			"quantity":      change.Quantity,
			"effective_at":  change.EffectiveAt.UTC(),
			"created_at":    change.CreatedAt.UTC(),
			"source":        string(change.Source),
			"decision":      decision,
		}
	} else if decision == "applied" {
		factType = subscriptionlog.FactScheduledChangeApplied
		dedupeKey = "pending_apply:" + uuidutil.NewV7().String()
		payload = map[string]any{
			"decision": decision,
		}
	} else {
		factType = subscriptionlog.FactScheduledChangeCanceled
		dedupeKey = "pending_cancel:" + uuidutil.NewV7().String()
		payload = map[string]any{
			"decision": decision,
		}
	}
	factAt, err := monotonicFactTime(ctx, q, sub.MerchantID, sub.ID, now, factType)
	if err != nil {
		return uuid.Nil, err
	}
	if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
		MerchantID:     sub.MerchantID,
		SubscriptionID: sub.ID,
		FactType:       factType,
		EffectiveAt:    factAt,
		ObservedAt:     now.UTC(),
		DedupeKey:      dedupeKey,
		Source:         subscriptionlog.NormalizeFactSource(by.Origin, "api"),
		Actor:          by.Actor,
		Executor:       by.Executor,
		OperationID:    by.OperationID,
		Reason:         by.CancelReason,
		PriceID:        priceID,
		Payload:        payload,
	}); err != nil {
		return uuid.Nil, err
	}
	var extraOpts []subscriptionlog.ReprojectOption
	if sub.CollectionPolicy != models.CollectionPolicyEngine {
		extraOpts = append(extraOpts, subscriptionlog.WithSkipVerification())
	}
	_, changeID, err := reprojectEngineWithPending(ctx, d, sub, maxTime(now, factAt), by, extraOpts...)
	if err != nil {
		return uuid.Nil, err
	}
	return changeID, nil
}

// PriceUnitMRR is what one seat of the price adds to MRR, which a price
// migration records.
func PriceUnitMRR(ctx context.Context, q *gen.Queries, merchant, priceID uuid.UUID) (int64, error) {
	price, err := q.GetPriceByID(ctx, gen.GetPriceByIDParams{MerchantID: merchant, ID: priceID})
	if err != nil {
		return 0, err
	}
	return mrrhistory.UnitMRR(&price), nil
}

// LoadScheduledChanges fills each subscription's ScheduledChange for the
// wire: its own change, else its price migration's move.
func LoadScheduledChanges(ctx context.Context, d *db.DB, subs []*models.Subscription) error {
	if len(subs) == 0 {
		return nil
	}
	var priceIDs []uuid.UUID
	var withoutPending []*models.Subscription
	for _, sub := range subs {
		if sub == nil {
			continue
		}
		if sub.Pending != nil {
			priceIDs = append(priceIDs, sub.Pending.PriceID)
		} else {
			withoutPending = append(withoutPending, sub)
		}
	}
	refs, err := db.PriceReferences(ctx, d.ReadGen(ctx), priceIDs)
	if err != nil {
		return err
	}
	moves, err := MigrationMoves(ctx, d, withoutPending)
	if err != nil {
		return err
	}
	for _, sub := range subs {
		if sub == nil {
			continue
		}
		if sub.ScheduledChange = sub.Pending; sub.Pending != nil {
			sub.Pending.PublicPriceID = refs[sub.Pending.PriceID]
		} else if move := moves[sub.ID]; move != nil && move.Blocked == "" {
			sub.ScheduledChange = move.Change()
		}
	}
	return nil
}

// CancelPendingChange cancels sub's scheduled change in the caller's
// transaction (sub locked) and answers the change that records it, or
// ErrScheduledChangeNotFound. A change back to the subscription's current
// price and seats calls it.
func CancelPendingChange(ctx context.Context, d *db.DB, sub *models.Subscription, now time.Time) (uuid.UUID, error) {
	if sub.Pending == nil {
		return uuid.Nil, ErrScheduledChangeNotFound
	}
	if err := RefuseOwnedRebillTerms(ctx, d, sub); err != nil {
		return uuid.Nil, err
	}
	return setPending(ctx, d, sub, nil, "canceled", nil, now)
}

// ApplyChange clears sub's pending change once the subscription bills it: at
// the renewal it applies to, or when a provider moved it. Call in the
// transaction that moves the subscription.
func ApplyChange(ctx context.Context, d *db.DB, sub *models.Subscription, at time.Time) error {
	_, err := setPending(ctx, d, sub, nil, "applied", nil, at)
	return err
}

// ProviderMovedPrice settles the pending change when the provider (Stripe)
// moved the subscription to priceID: the change asking for it is applied; one
// asking for another price is dropped.
func ProviderMovedPrice(ctx context.Context, d *db.DB, sub *models.Subscription, priceID uuid.UUID, now time.Time) error {
	if sub.Pending != nil && sub.Pending.PriceID == priceID {
		return ApplyChange(ctx, d, sub, now)
	}
	return dropPendingChange(ctx, d, sub, now)
}

// dropPendingChange cancels sub's scheduled change, if any, when the
// subscription itself moved on (superseded, changed tier in place).
func dropPendingChange(ctx context.Context, d *db.DB, sub *models.Subscription, now time.Time) error {
	if sub.Pending == nil {
		return nil
	}
	_, err := setPending(ctx, d, sub, nil, "canceled", nil, now)
	return err
}
