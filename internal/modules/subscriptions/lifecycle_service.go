package subscriptions

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// SubscriptionLifecycleService handles the complete lifecycle of subscriptions
// including membership creation, renewal, cancellation, and expiration
type SubscriptionLifecycleService struct {
	DB                 *db.DB
	Config             *billing.Config
	configFn           func() *billing.Config
	clock              clockwork.Clock
	ProductService     *catalog.ProductService
	PriceService       *catalog.PriceService
	EntitlementService *entitlements.EntitlementService
	PaymentService     *payments.PaymentService // For creating Payment records on renewal

	// providerCancel queues the durable provider cancel of a membership the
	// lifecycle ends (QueueProviderCancel). Injected in the composition root;
	// when nil a terminal outcome cannot stop the provider schedule.
	providerCancel ProviderCancelScheduler
	// preferredPSPs is the merchant's routing preference for a renewal;
	// injected in the composition root, nil moves nothing.
	preferredPSPs PreferredPSPs
	Log           *slog.Logger
}

func (s *SubscriptionLifecycleService) newLifecycleEntitlementService(dbb *db.DB) *entitlements.EntitlementService {
	return entitlements.NewEntitlementService(dbb, s.Clock())
}

func (s *SubscriptionLifecycleService) assertActiveTransitionAllowed(ctx context.Context, subscription *models.Subscription, trigger string, allowOverride bool) error {
	reason, terminal := TerminalCancelReason(subscription)
	if !terminal {
		return nil
	}

	if allowOverride {
		s.Log.WarnContext(ctx, "Bypassing terminal transition guard via explicit manual override", "subscription_id", subscription.ID, "rail", subscription.Rail, "trigger", trigger, "reason", reason)
		return nil
	}

	return &TerminalTransitionBlockedError{
		SubscriptionID: subscription.ID,
		Rail:           subscription.Rail,
		FromStatus:     subscription.Status,
		ToStatus:       models.StatusActive,
		CancelType:     NormalizeCancelType(subscription.CancelType),
		Trigger:        trigger,
		Reason:         reason,
	}
}

// NewSubscriptionLifecycleService creates a new instance of SubscriptionLifecycleService
func NewSubscriptionLifecycleService(db *db.DB, productService *catalog.ProductService, priceService *catalog.PriceService, entitlementService *entitlements.EntitlementService, paymentService *payments.PaymentService, clocks ...clockwork.Clock) *SubscriptionLifecycleService {
	return &SubscriptionLifecycleService{
		DB:                 db,
		Config:             nil,                            // Set via SetConfig if feature flags are needed
		clock:              timeutil.FirstClock(clocks...), // Default to real clock, can be overridden for tests
		ProductService:     productService,
		PriceService:       priceService,
		EntitlementService: entitlementService,
		PaymentService:     paymentService,
		Log:                db.Log,
	}
}

// SetClock allows replacing the clock for testing
func (s *SubscriptionLifecycleService) SetClock(c clockwork.Clock) {
	s.clock = timeutil.FirstClock(c)
}

func (s *SubscriptionLifecycleService) Clock() clockwork.Clock {
	return s.clock
}

// SetConfig sets the config for feature flag access
func (s *SubscriptionLifecycleService) SetConfig(cfg *billing.Config) {
	s.Config = cfg
}

// SetConfigFunc installs a live deployment configuration reader.
func (s *SubscriptionLifecycleService) SetConfigFunc(fn func() *billing.Config) {
	s.configFn = fn
}

func (s *SubscriptionLifecycleService) effectiveConfig() *billing.Config {
	if s == nil {
		return nil
	}
	if s.configFn != nil {
		if cfg := s.configFn(); cfg != nil {
			return cfg
		}
	}
	return s.Config
}

// SetProviderCancelScheduler injects the provider-cancel scheduler.
func (s *SubscriptionLifecycleService) SetProviderCancelScheduler(c ProviderCancelScheduler) {
	s.providerCancel = c
}

// SetPreferredPSPs injects the merchant's routing preference for renewals.
func (s *SubscriptionLifecycleService) SetPreferredPSPs(p PreferredPSPs) {
	s.preferredPSPs = p
}

// ProviderCancelScheduler is the scheduler terminal outcomes queue their
// provider cancel on; nil when none is wired.
func (s *SubscriptionLifecycleService) ProviderCancelScheduler() ProviderCancelScheduler {
	return s.providerCancel
}

// now returns the current time from the service's clock
func (s *SubscriptionLifecycleService) now() time.Time { return timeutil.FirstClock(s.clock).Now() }

// withLockedSubscription refreshes a caller snapshot under the same row lock
// used by interactive lifecycle operations. Reconciliation/dunning snapshots can
// become stale while provider evidence is fetched, so their guards must inspect
// the locked current row too.
func withLockedSubscription(ctx context.Context, database *db.DB, snapshot *models.Subscription, apply func(context.Context, *db.DB, *models.Subscription) error) error {
	if database == nil || snapshot == nil {
		return errors.New("subscription mutation requires a database and subscription")
	}
	var current *models.Subscription
	err := database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := database.NewWithPgxTx(tx)
		var err error
		current, err = NewSubscriptionRepo(txdb).GetByIDForUpdate(ctx, snapshot.ID)
		if err != nil {
			return err
		}
		return apply(ctx, txdb, current)
	})
	if err == nil {
		*snapshot = *current
	}
	return err
}

// samePeriodEnd reports whether the locked row is still on the period a caller
// decided on. A caller with no period belief (nil) accepts any.
func samePeriodEnd(belief, current *time.Time) bool {
	if belief == nil {
		return true
	}
	return current != nil && current.Equal(*belief)
}

func validateCompletedPayment(payment *models.Payment, expectedAmount int64, expectedCurrency string) error {
	if payment == nil {
		return errors.New("payment is required")
	}
	if !payment.IsCharge() {
		return fmt.Errorf("payment transaction is not a charge")
	}
	if expectedAmount > 0 && payment.Amount != expectedAmount {
		return fmt.Errorf("payment transaction amount mismatch")
	}
	if expectedCurrency != "" && !strings.EqualFold(strings.TrimSpace(payment.Currency), strings.TrimSpace(expectedCurrency)) {
		return fmt.Errorf("payment transaction currency mismatch")
	}
	return nil
}

// pspIDOf is the subscription's PSP as a payment stamp: a signup, rebill or
// decline marker belongs to the account the subscription names.
func pspIDOf(subscription *models.Subscription) *uuid.UUID {
	if subscription == nil || subscription.PspID == uuid.Nil {
		return nil
	}
	id := subscription.PspID
	return &id
}

// dunningAccess applies the merchant's policy through an explicit grace grant.
// It never changes the expiry of purchased access.
func dunningAccess(ctx context.Context, d *db.DB, ent *entitlements.EntitlementService, sub *models.Subscription, now time.Time) error {
	if sub.CurrentPeriodEndsAt == nil {
		return nil
	}
	policy, err := DunningPolicy(ctx, d)
	if err != nil {
		return err
	}
	if policy.SuspendAccess {
		if err := ent.RevokeSourcesForSubscriptionAsOf(ctx, sub.CustomerID.String(), sub.ID, now, models.AccessRevokeDunning, models.AccessSourceGrace); err != nil {
			return fmt.Errorf("end renewal grace for %s: %w", sub.ID, err)
		}
		return nil
	}
	liveItems, err := d.Gen(ctx).ListLiveSubscriptionItems(ctx, gen.ListLiveSubscriptionItemsParams{
		MerchantID:     sub.MerchantID,
		SubscriptionID: sub.ID,
	})
	if err != nil {
		return fmt.Errorf("load live items for dunning access %s: %w", sub.ID, err)
	}
	if len(liveItems) > 0 {
		for _, item := range liveItems {
			if !itemAccessMatchesBillingPeriod(sub, item, sub.CurrentPeriodStartsAt, *sub.CurrentPeriodEndsAt) {
				continue
			}
			end := itemAccessEnd(sub, item, sub.CurrentPeriodStartsAt)
			if end == nil {
				continue
			}
			start := *end
			if _, err := ent.PushAccess(ctx, entitlements.PushAccessParams{
				UserID:     sub.CustomerID.String(),
				ProductID:  item.ProductID,
				NotBefore:  &start,
				Indefinite: true,
				SourceType: models.AccessSourceGrace,
				SourceID:   sub.ID.String(),
				Quantity:   models.DerefIntPtr(item.Quantity),
			}); err != nil {
				return fmt.Errorf("keep item %s access through dunning for %s: %w", item.ID, sub.ID, err)
			}
		}
		return nil
	}
	if !accessMatchesBillingPeriod(sub, sub.CurrentPeriodStartsAt, *sub.CurrentPeriodEndsAt) {
		return nil
	}
	start := *subscriptionAccessEnd(sub, sub.CurrentPeriodStartsAt)
	if _, err := ent.PushAccess(ctx, entitlements.PushAccessParams{UserID: sub.CustomerID.String(), ProductID: sub.ProductID, NotBefore: &start, Indefinite: true, SourceType: models.AccessSourceGrace, SourceID: sub.ID.String(), Quantity: sub.Quantity}); err != nil {
		return fmt.Errorf("keep access through dunning for %s: %w", sub.ID, err)
	}
	return nil
}

// suppliedAmount renders a caller's amount for logs; a missing currency is
// the price's.
func suppliedAmount(amount int64, currency string) string {
	if strings.TrimSpace(currency) == "" {
		return fmt.Sprintf("%d native units in the price's currency", amount)
	}
	return moneyutil.FormatAmount(amount, currency)
}
