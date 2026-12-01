package subscriptions

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/catalogrules"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/lifecycle"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/railresolve"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	identity "github.com/open-rails/openrails/internal/billingidentity"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/rails"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/timeutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// Sentinel errors for subscription operations. The typed ones carry the
// status and wire code handlers answer with.
var (
	ErrSubscriptionNotFound  = apperr.New(http.StatusNotFound, billing.CodeSubscriptionNotFound, "subscription not found")
	ErrSubscriptionNotActive = apperr.New(http.StatusConflict, billing.CodeSubscriptionNotActive, "subscription is not active")
	// ErrCancelUnsupportedOnRail refuses a server-side cancel on a rail that has
	// no cancel operation.
	ErrCancelUnsupportedOnRail = apperr.New(http.StatusBadRequest, billing.CodeCancelUnsupportedOnRail, "cancel operation not supported for this rail")
)

// CustomerSubscriptionService handles a customer's own subscription operations.
type CustomerSubscriptionService struct {
	SubscriptionService *SubscriptionService
	ProductService      *catalog.ProductService
	PriceService        *catalog.PriceService
	PaymentService      *payments.PaymentService
	NotificationService *NotificationService
	EntitlementService  *entitlements.EntitlementService
	// NMIResolver arms store-scoped NMI clients per merchant.
	NMIResolver railresolve.NMIClientResolver
	// Breaker admits a customer's own cancel against the destructive-action
	// quotas. nil refuses every cancel.
	Breaker  *destructive.Admissions
	clock    clockwork.Clock
	postures controls.View

	// providerCancel queues the durable provider cancel of a membership the
	// member ends (injected post-construction, after the intent ledger).
	providerCancel ProviderCancelScheduler
	Log            *slog.Logger
}

// ProviderCancelScheduler queues the durable cancel of a provider-billed
// schedule: the NMI delete, the CCBill DataLink cancel, the Stripe cancel.
// WithTx rebinds it onto the caller's transaction so the intent commits
// atomically with the local cancellation that needs it.
type ProviderCancelScheduler interface {
	// ScheduleProviderCancel queues sub's provider cancel (a no-op when no
	// provider bills it). An NMI delete is due at sub.DeletionScheduledAt,
	// else now, and stamps the marker.
	ScheduleProviderCancel(ctx context.Context, sub *models.Subscription, now time.Time) error
	ScheduleNMIDelete(ctx context.Context, userID string, subscriptionID uuid.UUID, runAt time.Time) error
	CancelNMIDelete(ctx context.Context, userID string, subscriptionID uuid.UUID) error
	// HoldNMISchedule queues the pause (paused) or resume of sub's NMI
	// schedule, anchor naming the failure or charge that wants it: a card the
	// customer must replace is not charged again by NMI.
	HoldNMISchedule(ctx context.Context, sub *models.Subscription, paused bool, anchor string, now time.Time) error
	WithTx(tx pgx.Tx) ProviderCancelScheduler
}

// SetProviderCancelScheduler injects the provider-cancel scheduler.
func (s *CustomerSubscriptionService) SetProviderCancelScheduler(c ProviderCancelScheduler) {
	s.providerCancel = c
}

// SetClock sets the clock for this service. Used for testing.
func (s *CustomerSubscriptionService) SetClock(c clockwork.Clock) {
	s.clock = timeutil.FirstClock(c)
}

func (s *CustomerSubscriptionService) Clock() clockwork.Clock {
	return s.clock
}

// now returns the service clock's time, or time.Now() without one.
func (s *CustomerSubscriptionService) now() time.Time {
	if s.clock != nil {
		return s.clock.Now()
	}
	return time.Now()
}

// CustomerSubscriptionResponse is a customer's subscription with the catalog rows
// its wire projection needs. The HTTP layer serves it as billing.Subscription.
type CustomerSubscriptionResponse struct {
	*models.Subscription
	// EvaluatedAt binds derived eligibility flags to the service's business clock.
	EvaluatedAt      time.Time
	Price            *models.Price
	ScheduledPrice   *models.Price
	ScheduledProduct *models.Product
	Access           *billing.SubscriptionAccess
	Dunning          *billing.SubscriptionDunning
}

// EvaluationTime defaults only for responses constructed without a service.
// Service reads stamp EvaluatedAt before either HTTP or library serialization.
func (r *CustomerSubscriptionResponse) EvaluationTime() time.Time {
	if !r.EvaluatedAt.IsZero() {
		return r.EvaluatedAt.UTC()
	}
	return time.Now().UTC()
}

// GetCustomerSubscription retrieves a customer's current subscription with enriched data.
func (s *CustomerSubscriptionService) GetCustomerSubscription(ctx context.Context, userID string) (*CustomerSubscriptionResponse, error) {
	subscription, err := s.SubscriptionService.GetActiveSubscription(ctx, userID)
	switch {
	case err == nil:
		resp := &CustomerSubscriptionResponse{Subscription: subscription}
		if err := s.enrichSubscriptionResponses(ctx, []*CustomerSubscriptionResponse{resp}); err != nil {
			return nil, err
		}
		return resp, nil
	case db.IsNotFound(err):
		access, accessErr := s.activeProductAccess(ctx, userID)
		if accessErr != nil {
			return nil, accessErr
		}
		if access != nil {
			return &CustomerSubscriptionResponse{Access: access}, nil
		}
		return nil, sql.ErrNoRows
	default:
		return nil, fmt.Errorf("failed to get subscription: %w", err)
	}
}

// GetCustomerSubscriptionByID retrieves a subscription by ID with ownership verification and enriched data
func (s *CustomerSubscriptionService) GetCustomerSubscriptionByID(ctx context.Context, userID string, subscriptionID uuid.UUID) (*CustomerSubscriptionResponse, error) {
	subscription, err := s.SubscriptionService.GetByID(ctx, subscriptionID)
	if err != nil {
		if db.IsNotFound(err) {
			return nil, ErrSubscriptionNotFound
		}
		return nil, fmt.Errorf("failed to get subscription: %w", err)
	}

	// Verify ownership
	if subscription.CustomerID.String() != userID {
		return nil, ErrSubscriptionNotFound // Return not found to avoid leaking existence
	}

	resp := &CustomerSubscriptionResponse{
		Subscription: subscription,
	}

	if err := s.enrichSubscriptionResponses(ctx, []*CustomerSubscriptionResponse{resp}); err != nil {
		return nil, err
	}

	return resp, nil
}

// ListCustomerSubscriptions is one page of the customer's own subscriptions
// matching f, newest first.
func (s *CustomerSubscriptionService) ListCustomerSubscriptions(ctx context.Context, userID string, f GetSubscriptionsFilters, page billing.PageRequest) (billing.ListPage[*CustomerSubscriptionResponse], error) {
	customer, err := billing.ParseCustomerID(userID)
	if err != nil || customer.IsZero() {
		return billing.ListPage[*CustomerSubscriptionResponse]{}, ErrSubscriptionNotFound
	}
	f.CustomerID = customer
	subs, err := s.SubscriptionService.ListSubscribers(ctx, f, page)
	if err != nil {
		return billing.ListPage[*CustomerSubscriptionResponse]{}, fmt.Errorf("failed to list subscriptions: %w", err)
	}
	out := pagination.Map(subs, func(sub *models.Subscription) *CustomerSubscriptionResponse {
		return &CustomerSubscriptionResponse{Subscription: sub}
	})
	if err := s.enrichSubscriptionResponses(ctx, out.Items); err != nil {
		return billing.ListPage[*CustomerSubscriptionResponse]{}, err
	}
	return out, nil
}

// enrichSubscriptionResponses loads every current and scheduled price, with its
// product, in one batch; access uses one batch of current entitlement windows.
func (s *CustomerSubscriptionService) enrichSubscriptionResponses(ctx context.Context, responses []*CustomerSubscriptionResponse) error {
	at := s.now().UTC()
	if s.EntitlementService != nil && len(responses) > 0 {
		ids := make([]uuid.UUID, 0, len(responses))
		for _, response := range responses {
			ids = append(ids, response.ID)
		}
		active, err := s.EntitlementService.ListLiveAccessBySubscriptions(ctx, ids, at)
		if err != nil {
			return fmt.Errorf("load subscription access: %w", err)
		}
		applySubscriptionAccess(responses, active)
	}
	if s.SubscriptionService != nil && s.SubscriptionService.Database() != nil {
		if err := LoadScheduledChanges(ctx, s.SubscriptionService.Database(), subscriptionsOf(responses)); err != nil {
			return err
		}
		if err := LoadProviderTerms(ctx, s.SubscriptionService.Database(), subscriptionsOf(responses), at); err != nil {
			return err
		}
	}
	ids := make([]uuid.UUID, 0, 2*len(responses))
	for _, resp := range responses {
		resp.EvaluatedAt = at
		if resp.Subscription.PriceID != uuid.Nil {
			ids = append(ids, resp.Subscription.PriceID)
		}
		if resp.Subscription.ScheduledChange != nil {
			ids = append(ids, resp.Subscription.ScheduledChange.PriceID)
		}
	}
	if s.PriceService == nil {
		return nil
	}
	prices, err := s.PriceService.GetWithProductByIDs(ctx, ids)
	if err != nil {
		return fmt.Errorf("failed to load subscription prices: %w", err)
	}
	subs := make([]*models.Subscription, 0, len(responses))
	for _, resp := range responses {
		if price := prices[resp.Subscription.PriceID]; price != nil {
			resp.Price = price
			resp.Subscription.Product = price.Product
		}
		if resp.Subscription.ScheduledChange != nil {
			if price := prices[resp.Subscription.ScheduledChange.PriceID]; price != nil {
				resp.ScheduledPrice = price
				resp.ScheduledProduct = price.Product
			}
		}
		subs = append(subs, resp.Subscription)
	}
	dunning, err := DunningViews(ctx, s.SubscriptionService.Database(), s.postures, subs, prices)
	if err != nil {
		return fmt.Errorf("load subscription dunning: %w", err)
	}
	for _, resp := range responses {
		resp.Dunning = dunning[resp.Subscription.ID]
	}
	return nil
}

func subscriptionsOf(responses []*CustomerSubscriptionResponse) []*models.Subscription {
	out := make([]*models.Subscription, 0, len(responses))
	for _, r := range responses {
		out = append(out, r.Subscription)
	}
	return out
}

// CancelCustomerSubscription cancels the member's named subscription at period
// end: access stays to the paid period end and a provider schedule is deleted
// through its durable intent before the next billing.
func (s *CustomerSubscriptionService) CancelCustomerSubscription(ctx context.Context, userID string, subscriptionID uuid.UUID, feedback string) error {
	subscription, err := s.SubscriptionService.GetByID(ctx, subscriptionID)
	if err != nil {
		if db.IsNotFound(err) {
			return ErrSubscriptionNotFound
		}
		return fmt.Errorf("load subscription: %w", err)
	}
	if customer := identity.CustomerIDFromString(userID); customer.IsZero() || subscription.CustomerID != customer.UUID() {
		return ErrSubscriptionNotFound
	}
	if !providerCancellable(subscription.Status) {
		return ErrSubscriptionNotActive
	}

	// OpenRails collects these renewals itself: the local cancel stops them.
	if subscription.CollectionPolicy == models.CollectionPolicyEngine || subscription.Rail == models.RailSolana {
		lifecycle := NewSubscriptionLifecycleService(s.SubscriptionService.Database(), s.ProductService, s.PriceService, s.EntitlementService, s.NotificationService, s.PaymentService, s.Clock())
		var held *destructive.HeldError
		err := s.SubscriptionService.Database().MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			if err := s.admitCancel(ctx, tx, subscription); err != nil {
				if errors.As(err, &held) {
					return nil
				}
				return err
			}
			_, err := lifecycle.CancelMembershipTx(ctx, db.NewWithPgxTx(s.Log, tx), &CancelMembershipParams{SubscriptionID: &subscription.ID, CancelType: models.CancelTypeUser, CancelFeedback: &feedback, RefuseOwnedRenewal: true, Requested: true})
			return err
		})
		if held != nil {
			return held
		}
		return err
	}

	now := s.now()

	// enqueueRemoteIntent commits the rail's durable remote-mutation intent in
	// the SAME transaction as the local cancellation (nil = no remote intent).
	var enqueueRemoteIntent func(ctx context.Context, tx pgx.Tx) error
	stripeStop := false

	switch {
	case rails.IsNMI(subscription.Rail):
		// The NMI delete always rides the durable nmi_delete_subscription
		// intent, committed with the cancellation, and is verified before it
		// executes; destructive arming and the card-removal budget never
		// hold a customer's own cancel. With an undo window it is due at
		// period_end - margin, keeping the schedule for a resume; otherwise now.
		if subscription.RailSubscriptionID != "" {
			if s.providerCancel == nil {
				return fmt.Errorf("nmi remote-delete scheduler unavailable")
			}
			deleteAt, deferred := NMIDeferredDeleteAt(subscription, now)
			if !deferred {
				deleteAt = now
			}
			subscription.DeletionScheduledAt = &deleteAt
			enqueueRemoteIntent = func(ctx context.Context, tx pgx.Tx) error {
				if err := resolveProviderCancelHeld(ctx, db.NewWithPgxTx(s.Log, tx), subscription); err != nil {
					return err
				}
				return s.providerCancel.WithTx(tx).ScheduleProviderCancel(ctx, subscription, now)
			}
		}
	case subscription.Rail == models.RailCCBill:
		// CCBill cancel via DataLink SMS: a local cancel with paid runway plus
		// a durable remote-cancel intent in the cancel tx. CCBill keeps access
		// through the paid period itself, so the intent is due immediately and
		// the cancel is not resumable.
		if s.providerCancel == nil {
			return fmt.Errorf("ccbill remote-cancel scheduler unavailable")
		}
		enqueueRemoteIntent = func(ctx context.Context, tx pgx.Tx) error {
			if err := resolveProviderCancelHeld(ctx, db.NewWithPgxTx(s.Log, tx), subscription); err != nil {
				return err
			}
			return s.providerCancel.WithTx(tx).ScheduleProviderCancel(ctx, subscription, now)
		}
	case subscription.Rail == models.RailStripe:
		// The durable stripe_cancel_subscription intent committed with the
		// cancel sets a paid-up subscription to cancel at period end, which a
		// resume before then undoes; any other it ends at Stripe now, which
		// stops the retries of its open invoice, so that cancel is final.
		if subscription.RailSubscriptionID != "" {
			if s.providerCancel == nil {
				return fmt.Errorf("stripe remote-cancel scheduler unavailable")
			}
			stripeStop = true
			enqueueRemoteIntent = func(ctx context.Context, tx pgx.Tx) error {
				return s.providerCancel.WithTx(tx).ScheduleProviderCancel(ctx, subscription, now)
			}
		}
	default:
		return fmt.Errorf("unable to cancel subscription for rail %s", subscription.Rail)
	}

	// Persist the cancellation; any durable remote intent (deferred NMI delete,
	// CCBill remote cancel) is enqueued IN THE SAME TRANSACTION.
	var held *destructive.HeldError
	if err := s.SubscriptionService.Database().MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if err := s.admitCancel(ctx, tx, subscription); err != nil {
			if errors.As(err, &held) {
				return nil
			}
			return err
		}
		txdb := db.NewWithPgxTx(s.Log, tx)
		// Decide on the locked row, never on the snapshot read above.
		locked, err := NewSubscriptionRepo(txdb).GetByIDForUpdate(ctx, subscription.ID)
		if err != nil {
			return fmt.Errorf("lock subscription: %w", err)
		}
		if !providerCancellable(locked.Status) {
			return ErrSubscriptionNotActive
		}
		endsNow := stripeStop && CancelModeFor(locked, now) == CancelModeDestructive
		if _, err := Transition(locked, lifecycle.Cancel{Kind: lifecycle.CancelUser, At: now}, now); err != nil {
			return fmt.Errorf("cancel subscription %s: %w", locked.ID, err)
		}
		if feedback != "" {
			locked.CancelFeedback = &feedback
		}
		locked.DeletionScheduledAt = subscription.DeletionScheduledAt
		if err := NewSubscriptionRepo(txdb).UpdateAt(ctx, locked, now); err != nil {
			return fmt.Errorf("failed to update subscription status: %w", err)
		}
		if endsNow {
			if _, err := subscriptionlog.Write(ctx, txdb.Gen(ctx), locked.MerchantID, []uuid.UUID{locked.ID}, subscriptionlog.By(ctx, ""), func(q *gen.Queries) ([]gen.BillingSubscription, error) {
				return q.MarkSubscriptionProviderEnded(ctx, gen.MarkSubscriptionProviderEndedParams{At: now, ID: locked.ID, MerchantID: locked.MerchantID})
			}); err != nil {
				return fmt.Errorf("record the Stripe end of subscription %s: %w", locked.ID, err)
			}
			locked.ProviderEndedAt = &now
		}
		subscription = locked
		txEntSvc := entitlements.NewEntitlementService(txdb, s.clock)
		if err := txEntSvc.RevokeSourcesForSubscription(ctx, subscription.CustomerID.String(), subscription.ID, models.AccessRevokeSuperseded, models.AccessSourceGrace); err != nil {
			return fmt.Errorf("failed to bound subscription access windows: %w", err)
		}
		if err := NewNotificationService(txdb).CreateIfAbsent(ctx, &models.NotificationEvent{
			ID: uuidutil.DerivedV7(now, subscription.ID, "cancel:user:"+now.UTC().Format(time.RFC3339Nano)), CustomerID: subscription.CustomerID, EventType: models.NotificationPremiumEnded, CreatedAt: now,
			Data: billing.NotificationData{Reason: string(PremiumEndReasonUserCancel), SubscriptionID: billing.SubscriptionID(subscription.ID), ProductID: billing.ProductID(subscription.ProductID)},
		}); err != nil {
			return fmt.Errorf("record cancellation notification: %w", err)
		}
		if enqueueRemoteIntent != nil {
			return enqueueRemoteIntent(ctx, tx)
		}
		return nil
	}); err != nil {
		if enqueueRemoteIntent != nil {
			return fmt.Errorf("failed to persist cancellation with remote intent: %w", err)
		}
		return err
	}
	if held != nil {
		return held
	}
	return nil
}

// admitCancel admits the customer's own cancel against the destructive-action
// breaker in tx before anything is written; the status transition the cancel
// writes in tx is what counts it. A refusal is a *destructive.HeldError whose
// trip tx must commit.
func (s *CustomerSubscriptionService) admitCancel(ctx context.Context, tx pgx.Tx, sub *models.Subscription) error {
	if s.Breaker == nil {
		return errors.New("destructive-action breaker is not configured")
	}
	actor, err := destructive.ActorFromContext(ctx)
	if err != nil {
		return err
	}
	return s.Breaker.AdmitTx(ctx, tx, destructive.Spend{MerchantID: sub.MerchantID, Class: destructive.Actions, Units: 1, Actor: actor,
		Kind: string(destructive.CancelSubscription), Target: sub.ID.String()})
}

// applySubscriptionAccess projects live access windows, never billing status
// or a price snapshot. A canceled membership may retain bought access; a live
// membership may have no access between its independently scheduled grants.
func applySubscriptionAccess(responses []*CustomerSubscriptionResponse, active []*models.ProductAccess) {
	bySource := make(map[[2]string]*billing.SubscriptionAccess)
	for _, window := range active {
		grant := windowAccess(window)
		key := [2]string{window.CustomerID.String(), window.SourceID}
		if current := bySource[key]; current != nil && (current.EndsAt == nil || grant.EndsAt != nil && !grant.EndsAt.After(*current.EndsAt)) {
			continue
		}
		bySource[key] = grant
	}
	for _, response := range responses {
		response.Access = nil
		if grant := bySource[[2]string{response.CustomerID.String(), response.ID.String()}]; grant != nil {
			copy := *grant
			copy.Kind, copy.Rail = "subscription", billing.Rail(response.Rail)
			response.Access = &copy
		}
	}
}

func windowAccess(window *models.ProductAccess) *billing.SubscriptionAccess {
	grant := &billing.SubscriptionAccess{Kind: "product", ProductID: billing.ProductID(window.ProductID), SourceType: string(window.SourceType),
		SourceID: catalogrules.SourceRef(string(window.SourceType), window.SourceID, window.PaymentID), StartsAt: window.StartsAt, EndsAt: window.EndsAt}
	if window.SourceType == models.AccessSourceSubscription || window.SourceType == models.AccessSourceGrace {
		if id, err := uuid.Parse(window.SourceID); err == nil {
			grant.SubscriptionID = billing.SubscriptionID(id)
		}
	}
	return grant
}

// activeProductAccess is the customer's newest live window, when they hold a
// product without a live subscription.
func (s *CustomerSubscriptionService) activeProductAccess(ctx context.Context, userID string) (*billing.SubscriptionAccess, error) {
	if s.EntitlementService == nil {
		return nil, nil
	}
	customer, err := uuid.Parse(userID)
	if err != nil {
		return nil, err
	}
	window, err := s.EntitlementService.FirstLiveAccess(ctx, customer, s.now())
	if err != nil || window == nil {
		return nil, err
	}
	return windowAccess(window), nil
}

// NewCustomerSubscriptionService creates a new CustomerSubscriptionService
func NewCustomerSubscriptionService(logger *slog.Logger,
	subscriptionService *SubscriptionService,
	productService *catalog.ProductService,
	priceService *catalog.PriceService,
	paymentService *payments.PaymentService,
	notificationService *NotificationService,
	entitlementService *entitlements.EntitlementService,
	nmiResolver railresolve.NMIClientResolver,
	postures controls.View,
	clocks ...clockwork.Clock,
) *CustomerSubscriptionService {
	return &CustomerSubscriptionService{
		NMIResolver:         nmiResolver,
		SubscriptionService: subscriptionService,
		ProductService:      productService,
		PriceService:        priceService,
		PaymentService:      paymentService,
		postures:            postures,
		NotificationService: notificationService,
		EntitlementService:  entitlementService,
		clock:               timeutil.FirstClock(clocks...),
		Log:                 logger,
	}
}
