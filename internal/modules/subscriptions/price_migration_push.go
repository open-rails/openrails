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
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// pushPage bounds the pushes one transaction queues.
const pushPage = 100

// ScanPushes queues the pushes due for every live migration: the
// provider-run subscribers in their last period before their move. The
// billing pass runs it; a migration's creation runs PushDue at once.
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
			if err := s.PushDue(merchant.WithID(ctx, billing.MerchantID(row.MerchantID)), billing.PriceMigrationID(row.ID)); err != nil {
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

// PushDue queues the migration's pushes due now, a page per transaction:
// each provider-run subscriber whose period ends at or after its move, with
// no change of its own pending and no push yet.
func (s *PriceMigrationService) PushDue(ctx context.Context, id billing.PriceMigrationID) error {
	if s.pushes == nil {
		return errors.New("price migration: provider pushes are not wired")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	row, err := s.db.Gen(ctx).GetPriceMigration(ctx, gen.GetPriceMigrationParams{MerchantID: mid.UUID(), ID: id.UUID()})
	if err != nil {
		return err
	}
	m := row.BillingPriceMigration
	after := uuid.Nil
	for {
		page, err := s.db.Gen(ctx).ListMigrationPushesDue(ctx, gen.ListMigrationPushesDueParams{MerchantID: mid.UUID(), ID: m.ID, AfterID: after, RowLimit: pushPage})
		if err != nil || len(page) == 0 {
			return err
		}
		err = s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			d := s.db.NewWithPgxTx(tx)
			for _, row := range page {
				sub, err := models.SubscriptionFromGen(row)
				if err != nil {
					return err
				}
				if err := s.pushes.QueuePush(ctx, d, m.ID, sub, m.ToPriceID, s.now()); err != nil {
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
		after = page[len(page)-1].ID
	}
}

// MovePush is what one push of a migration's move came to.
type MovePush struct {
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
// move, or with a change of its own pending, waits. sending durably records
// that the push may reach its provider, before it can. An error is a push to
// retry.
func (s *PriceMigrationService) PushMove(ctx context.Context, migrationID, subscriptionID uuid.UUID, sending func(ctx context.Context, at time.Time) error) (MovePush, error) {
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
	case sub.CurrentPeriodEndsAt.Before(move.EffectiveAt):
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
	if err := sending(ctx, s.now()); err != nil {
		return MovePush{}, err
	}
	switch sub.Rail {
	case models.RailStripe:
		err = s.pushStripe(ctx, m.ID, sub, source, move.Target)
	default:
		err = s.pushNMI(ctx, m.ID, sub, move.Target, product)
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

// pushNMI points the gateway schedule's amount at the target (schedule and
// plan_payments untouched, read back) and moves the subscription now: NMI
// bills the new amount from its next rebill. Nothing is charged here.
func (s *PriceMigrationService) pushNMI(ctx context.Context, migration uuid.UUID, sub *models.Subscription, target *models.Price, targetProduct *models.Product) error {
	if s.nmi == nil {
		return fmt.Errorf("nmi pusher not configured")
	}
	if err := s.nmi.PushPlanAmount(ctx, sub, target.Currency, target.Amount); err != nil {
		return err
	}
	return s.applyNow(ctx, migration, sub.ID, sub.PriceID, target, targetProduct)
}

// pushStripe plants a Stripe subscription schedule switching at the current
// period end (no proration, no anchor move, same seats), idempotent on the
// move; converge applies the change from Stripe's truth.
func (s *PriceMigrationService) pushStripe(ctx context.Context, migration uuid.UUID, sub *models.Subscription, source, target *models.Price) error {
	if s.stripe == nil {
		return fmt.Errorf("stripe pusher not configured")
	}
	// The subscription's own PSP names its Stripe prices: a price may link
	// several Stripe accounts.
	targetStripeID, _ := target.ForPSP(sub.PspID).GetStripeConfig()
	sourceStripeID, _ := source.ForPSP(sub.PspID).GetStripeConfig()
	if sub.CurrentPeriodStartsAt == nil || sub.CurrentPeriodStartsAt.IsZero() {
		return refusePush(migrationBlockedRailPushFailed, "subscription's current period start is unknown")
	}
	key := migration.String() + ":" + sub.ID.String()
	return s.stripe.ScheduleSubscriptionPriceChange(ctx, key, sub.RailSubscriptionID, sourceStripeID, targetStripeID, *sub.CurrentPeriodStartsAt, *sub.CurrentPeriodEndsAt, target.RecurringCycleDays(), target.BillingIntervalMonths)
}

// applyNow moves the subscription to the target now, as the migration's
// move; its access re-derives at the next renewal grant.
func (s *PriceMigrationService) applyNow(ctx context.Context, migration, subscriptionID, from uuid.UUID, target *models.Price, targetProduct *models.Product) error {
	ctx = subscriptionlog.WithPriceMigration(ctx, migration)
	return s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		repo := NewSubscriptionRepo(s.db.NewWithPgxTx(tx))
		sub, err := repo.GetByIDForUpdate(ctx, subscriptionID)
		if err != nil {
			return err
		}
		if sub.PriceID != from || sub.Pending != nil {
			return fmt.Errorf("apply now: the subscription's price changed or a change of its own is pending")
		}
		sub.PriceID, sub.ProductID = target.ID, targetProduct.ID
		if err := repo.UpdateAt(ctx, sub, s.now()); err != nil {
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
