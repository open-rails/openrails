package subscriptions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// pushPage bounds the pushes one transaction queues.
const pushPage = 100

// ScanPushes queues the pushes due for every live migration: the
// provider-run subscribers in their last period before their move. The
// billing pass runs it; recording a notice also checks for a due push.
func (s *PriceMigrationService) ScanPushes(ctx context.Context) error {
	var afterAt *time.Time
	var afterMerchant, afterID *uuid.UUID
	var failed []error
	for {
		rows, err := s.db.Gen(ctx).ListLivePriceMigrations(ctx, gen.ListLivePriceMigrationsParams{AfterAt: afterAt, AfterMerchantID: afterMerchant, AfterID: afterID, RowLimit: pushPage})
		if err != nil {
			return errors.Join(append(failed, err)...)
		}
		for _, row := range rows {
			if err := s.pushDue(merchant.WithID(ctx, billing.MerchantID(row.MerchantID)), billing.PriceMigrationID(row.ID), nil); err != nil {
				failed = append(failed, fmt.Errorf("price migration %s: %w", row.ID, err))
			}
		}
		if len(rows) < pushPage {
			return errors.Join(failed...)
		}
		last := rows[len(rows)-1]
		afterAt, afterMerchant, afterID = &last.CreatedAt, &last.MerchantID, &last.ID
	}
}

// pushDue queues due provider moves after their notices are recorded. A due
// subscriber missed by the initial notice scan gets an individual notice job.
func (s *PriceMigrationService) pushDue(ctx context.Context, id billing.PriceMigrationID, subscriptionID *uuid.UUID) error {
	if s.pushes == nil {
		return errors.New("price migration: provider pushes are not wired")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	after := uuid.Nil
	for {
		page, err := s.db.Gen(ctx).ListMigrationPushesDue(ctx, gen.ListMigrationPushesDueParams{MerchantID: mid.UUID(), ID: id.UUID(), AfterID: after, SubscriptionID: subscriptionID, RowLimit: pushPage})
		if err != nil || len(page) == 0 {
			return err
		}
		err = s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			d := s.db.NewWithPgxTx(tx)
			for _, row := range page {
				if !row.Notified {
					if err := queueMigrationNotice(ctx, d.Gen(ctx), id.UUID(), mid.UUID(), row.BillingSubscription.ID); err != nil {
						return err
					}
					continue
				}
				sub, err := models.SubscriptionFromGen(row.BillingSubscription)
				if err != nil {
					return err
				}
				if err := s.pushes.QueuePush(ctx, d, id.UUID(), sub, row.ToPriceID, s.now()); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		if len(page) < pushPage {
			return nil
		}
		after = page[len(page)-1].BillingSubscription.ID
	}
}

// MovePush is what one push of a migration's move came to.
type MovePush struct {
	// AwaitingNotice means no provider call was made.
	AwaitingNotice bool
	// Until is set when the move is not due yet: push again then.
	Until time.Time
	// Blocked is why the provider cannot take the move; the move is blocked.
	Blocked string
	// Superseded is why the push is no longer needed.
	Superseded string
	// Resolution is what happened otherwise: pushed or applied.
	Resolution string
}

// pushRefusal is a push the provider can never take as it stands: retrying
// it changes nothing, so the move blocks with Reason, a stable blocked reason.
type pushRefusal struct{ Reason, Detail string }

func (e *pushRefusal) Error() string {
	if e.Detail == "" {
		return e.Reason
	}
	return e.Reason + ": " + e.Detail
}

func refusePush(reason, detail string, args ...any) error {
	return &pushRefusal{Reason: reason, Detail: fmt.Sprintf(detail, args...)}
}

// MigrationBlocked prefixes the config.invalid subject a move blocked at its
// push raises, one per migration and reason: nothing retries it.
const MigrationBlocked = "price_migration:"

// PushSuperseded is why a subscriber's push is no longer needed: its
// migration was canceled, or it is gone from the migration's prices. Empty
// when it still is.
func (s *PriceMigrationService) PushSuperseded(ctx context.Context, migrationID, subscriptionID uuid.UUID) (string, error) {
	_, _, _, reason, err := s.pushSubject(ctx, migrationID, subscriptionID)
	return reason, err
}

// pushSubject reads a push's migration, subscriber and move, or why it is no
// longer needed.
func (s *PriceMigrationService) pushSubject(ctx context.Context, migrationID, subscriptionID uuid.UUID) (gen.BillingPriceMigration, *models.Subscription, *Move, string, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return gen.BillingPriceMigration{}, nil, nil, "", err
	}
	row, err := s.db.Gen(ctx).GetPriceMigration(ctx, gen.GetPriceMigrationParams{MerchantID: mid.UUID(), ID: migrationID})
	if errors.Is(err, pgx.ErrNoRows) {
		return gen.BillingPriceMigration{}, nil, nil, "the price migration is gone", nil
	}
	if err != nil {
		return gen.BillingPriceMigration{}, nil, nil, "", err
	}
	m := row.BillingPriceMigration
	if m.CanceledAt != nil {
		return m, nil, nil, "the price migration was canceled", nil
	}
	sub, err := s.subscriptions.GetByID(ctx, subscriptionID)
	if db.IsNotFound(err) {
		return m, nil, nil, "the subscription is gone", nil
	}
	if err != nil {
		return m, nil, nil, "", err
	}
	if sub.PriceID == m.ToPriceID {
		return m, sub, nil, "the subscription bills the migration's price", nil
	}
	move, err := migrationMove(ctx, s.db, sub)
	if err != nil {
		return m, nil, nil, "", err
	}
	if move == nil || move.Migration.ID != m.ID {
		return m, sub, nil, "the subscription left the migration's prices", nil
	}
	return m, sub, move, "", nil
}

// PushMove carries one subscriber's move to its provider: the body of its
// price_migration_push operation. A canceled migration, or a subscriber gone
// from its prices, needs no push; one before its last period before the
// move, or with a change of its own pending, waits. sending durably records,
// through d, that the push may reach its provider, before it can. An error is
// a push to retry.
func (s *PriceMigrationService) PushMove(ctx context.Context, migrationID, subscriptionID uuid.UUID, sending func(ctx context.Context, d *db.DB, at time.Time) error) (MovePush, error) {
	m, sub, move, superseded, err := s.pushSubject(ctx, migrationID, subscriptionID)
	if err != nil || superseded != "" {
		return MovePush{Superseded: superseded}, err
	}
	if move.Blocked != "" && move.Blocked != migrationBlockedRailPushFailed {
		return s.block(ctx, m, sub, &pushRefusal{Reason: move.Blocked})
	}
	switch {
	case sub.CurrentPeriodEndsAt == nil || sub.CurrentPeriodEndsAt.IsZero():
		return s.block(ctx, m, sub, &pushRefusal{Reason: migrationBlockedRailPushFailed, Detail: "subscription's current period end is unknown"})
	case sub.Pending != nil:
		// Its own change comes first: look again once its renewal is past.
		return MovePush{Until: *sub.CurrentPeriodEndsAt}, nil
	case move.NoticeRecordedAt == nil:
		err := s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			return queueMigrationNotice(ctx, s.db.NewWithPgxTx(tx).Gen(ctx), m.ID, m.MerchantID, sub.ID)
		})
		return MovePush{AwaitingNotice: true}, err
	case !move.readyAt(*sub.CurrentPeriodEndsAt):
		return MovePush{Until: *sub.CurrentPeriodEndsAt}, nil
	}
	source, err := s.prices.GetByID(ctx, sub.PriceID)
	if err != nil {
		return MovePush{}, err
	}
	product, err := catalog.NewProductService(s.db).GetByID(ctx, move.Target.ProductID)
	if err != nil {
		return MovePush{}, err
	}
	if live, err := s.markSending(ctx, m, sending); err != nil {
		return MovePush{}, err
	} else if !live {
		return MovePush{Superseded: "the price migration was canceled"}, nil
	}
	err = s.pushProvider(ctx, m.ID, sub, source, move.Target, product)
	if blocked := (*rails.PriceMigrationBlockedError)(nil); errors.As(err, &blocked) {
		return s.block(ctx, m, sub, &pushRefusal{Reason: blocked.Reason, Detail: blocked.Detail})
	}
	if refused := (*pushRefusal)(nil); errors.As(err, &refused) {
		return s.block(ctx, m, sub, refused)
	}
	if err != nil {
		return MovePush{}, err
	}
	if sub.Rail == models.RailStripe {
		return MovePush{Resolution: "pushed"}, nil
	}
	return MovePush{Resolution: "applied"}, nil
}

// markSending records the push as sending while it share-locks its live
// migration: a cancel's update waits for the record and then sees it, or the
// push finds the migration canceled and sends nothing.
func (s *PriceMigrationService) markSending(ctx context.Context, m gen.BillingPriceMigration, sending func(ctx context.Context, d *db.DB, at time.Time) error) (bool, error) {
	live := false
	err := s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := s.db.NewWithPgxTx(tx)
		_, err := d.Gen(ctx).LockLivePriceMigration(ctx, gen.LockLivePriceMigrationParams{MerchantID: m.MerchantID, ID: m.ID})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		live = true
		return sending(ctx, d, s.now())
	})
	return live, err
}

// pushProvider dispatches the migration push through the rail's
// PriceMigrationPusher adapter.
func (s *PriceMigrationService) pushProvider(ctx context.Context, migration uuid.UUID, sub *models.Subscription, source, target *models.Price, targetProduct *models.Product) error {
	pusher, ok := rails.As[rails.PriceMigrationPusher](s.rails, sub.Rail)
	if !ok {
		return fmt.Errorf("%s pusher not configured", sub.Rail)
	}
	targetStripeID, _ := target.ForPSP(sub.PspID).GetStripeConfig()
	sourceStripeID, _ := source.ForPSP(sub.PspID).GetStripeConfig()
	req := rails.PriceMigrationPushRequest{
		Subscription:          sub,
		SourceProviderRef:     sourceStripeID,
		TargetProviderRef:     targetStripeID,
		TargetCurrency:        target.Currency,
		TargetAmountNative:    target.Amount,
		BillingCycleDays:      target.RecurringCycleDays(),
		BillingIntervalMonths: target.BillingIntervalMonths,
		IdempotencyKey:        migration.String() + ":" + sub.ID.String(),
	}
	targetPSP := rails.PSPTarget{MerchantID: billing.MerchantID(sub.MerchantID), ID: sub.PspID, Rail: sub.Rail}
	if err := pusher.PushPriceMigration(ctx, targetPSP, req); err != nil {
		return err
	}
	if sub.Rail != models.RailStripe {
		return s.applyNow(ctx, migration, sub.ID, sub.PriceID, target, targetProduct)
	}
	return nil
}

// applyNow moves the subscription to the target now, as the migration's
// move; its access re-derives at the next renewal grant.
func (s *PriceMigrationService) applyNow(ctx context.Context, migration, subscriptionID, from uuid.UUID, target *models.Price, targetProduct *models.Product) error {
	ctx = subscriptionlog.WithPriceMigration(ctx, migration)
	return s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := s.db.NewWithPgxTx(tx)
		repo := NewSubscriptionRepo(txdb)
		sub, err := repo.GetByIDForUpdate(ctx, subscriptionID)
		if err != nil {
			return err
		}
		if sub.PriceID != from || sub.Pending != nil {
			return fmt.Errorf("apply now: the subscription's price changed or a change of its own is pending")
		}
		now := s.now()
		q := txdb.Gen(ctx)
		by := subscriptionlog.By(ctx, "")
		factAt, err := monotonicFactTime(ctx, q, sub.MerchantID, sub.ID, now, subscriptionlog.FactPlanChanged)
		if err != nil {
			return fmt.Errorf("apply now: %w", err)
		}
		priceID := target.ID
		productID := targetProduct.ID
		if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
			MerchantID:     sub.MerchantID,
			SubscriptionID: sub.ID,
			FactType:       subscriptionlog.FactPlanChanged,
			EffectiveAt:    factAt,
			ObservedAt:     now.UTC(),
			DedupeKey:      "price_migration_apply:" + migration.String() + ":" + sub.ID.String() + ":" + uuidutil.NewV7().String(),
			Source:         "system",
			Actor:          by.Actor,
			Executor:       by.Executor,
			OperationID:    by.OperationID,
			PriceID:        &priceID,
			ProductID:      &productID,
			Payload: map[string]any{
				"price_id":                         target.ID,
				"product_id":                       targetProduct.ID,
				"access_duration_hours_snapshot":   sub.AccessDurationHoursSnapshot,
				"provider_access_default_snapshot": sub.ProviderAccessDefaultSnapshot,
			},
		}); err != nil {
			return fmt.Errorf("apply now: %w", err)
		}
		if _, err := ReprojectEngine(ctx, txdb, sub, maxTime(now, factAt), by, subscriptionlog.WithSkipVerification()); err != nil {
			return fmt.Errorf("apply now: %w", err)
		}
		return nil
	})
}

// block ends a push its provider can never take: the move is recorded
// blocked, and the migration's finding for that reason raised, alerting the
// operator once.
func (s *PriceMigrationService) block(ctx context.Context, m gen.BillingPriceMigration, sub *models.Subscription, refused *pushRefusal) (MovePush, error) {
	if err := recordBlocked(ctx, s.db.Gen(ctx), m.MerchantID, m.ID, sub.ID, sub.PriceID, refused.Reason, s.now()); err != nil {
		return MovePush{}, err
	}
	evidence, err := json.Marshal(map[string]any{
		"price_migration_id":   billing.PriceMigrationID(m.ID).String(),
		"subscription_id":      billing.SubscriptionID(sub.ID).String(),
		"rail":                 string(sub.Rail),
		"psp_id":               billing.PSPID(sub.PspID).String(),
		"rail_subscription_id": sub.RailSubscriptionID,
		"reason":               refused.Reason,
		"detail":               refused.Detail,
	})
	if err != nil {
		return MovePush{}, err
	}
	action := "The provider cannot move these subscriptions to the migration's price, and nothing retries it: they keep billing their old price. " + blockedRemedy(refused.Reason)
	key := billing.PriceMigrationID(m.ID).String() + "/" + refused.Reason
	if _, err := incidents.Raise(ctx, s.db.Gen(ctx), incidents.Incident{Merchant: m.MerchantID, Type: incidents.ConfigInvalid, Subject: MigrationBlocked + key,
		Action: action, Evidence: evidence}, incidents.Item{Key: key, Body: evidence}); err != nil {
		return MovePush{}, fmt.Errorf("raise blocked price migration: %w", err)
	}
	return MovePush{Blocked: refused.Reason}, nil
}

func blockedRemedy(reason string) string {
	switch reason {
	case migrationBlockedNMINamedPlan:
		return "NMI changes a named plan's schedule only by moving it to another plan: change each subscription's plan at NMI, or keep it grandfathered."
	case migrationBlockedNMIPaymentsUnknown:
		return "NMI does not state the schedule's plan_payments, which an amount update must send: check the schedule at NMI."
	case migrationBlockedNMIScheduleMissing:
		return "NMI has no such schedule: check the subscription at NMI."
	case migrationBlockedRailUserAction:
		return "No declared account reaches the subscription's provider: declare it, then migrate these subscriptions again."
	case migrationBlockedMissingRailPrice:
		return "Map both prices to their Stripe prices, then migrate these subscriptions again."
	}
	return "Check the subscription at its provider, then migrate it again."
}

// PushedMigration is the migration whose push carried sub to price, when its
// provider switched it: a planted Stripe schedule. Nil otherwise.
func PushedMigration(ctx context.Context, d *db.DB, sub *models.Subscription, price uuid.UUID) (*uuid.UUID, error) {
	id, err := d.Gen(ctx).GetPushedMigrationForPrice(ctx, gen.GetPushedMigrationForPriceParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID, PriceID: price})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &id, nil
}
