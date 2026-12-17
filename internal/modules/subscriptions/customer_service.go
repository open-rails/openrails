package subscriptions

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/catalogrules"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/pagination"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/timeutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// Sentinel errors for subscription operations. The typed ones carry the
// status and wire code handlers answer with.
var (
	ErrSubscriptionNotFound  = apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "subscription not found").WithParam("subscription")
	ErrSubscriptionNotActive = apperr.New(http.StatusConflict, billing.CodeSubscriptionNotActive, "subscription is not active")
	// ErrCancelUnsupportedOnRail refuses a server-side cancel on a rail that has
	// no cancel operation.
	ErrCancelUnsupportedOnRail = apperr.New(http.StatusBadRequest, billing.CodeCancelUnsupportedOnRail, "cancel operation not supported for this rail")
)

// CustomerSubscriptionService handles a customer's own subscription operations.
type CustomerSubscriptionService struct {
	SubscriptionRepo   *SubscriptionRepo
	ProductService     *catalog.ProductService
	PriceService       *catalog.PriceService
	PaymentService     *payments.PaymentService
	EntitlementService *entitlements.EntitlementService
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

func (s *CustomerSubscriptionService) Clock() clockwork.Clock {
	return s.clock
}

// now returns the service clock's time, or time.Now() without one.
func (s *CustomerSubscriptionService) now() time.Time { return timeutil.FirstClock(s.clock).Now() }

// CustomerSubscriptionResponse is a customer's subscription with the catalog rows
// its wire projection needs. The HTTP layer serves it as billing.Subscription.
type CustomerSubscriptionResponse struct {
	*models.Subscription
	// EvaluatedAt binds derived eligibility flags to the service's business clock.
	EvaluatedAt      time.Time
	Price            *models.Price
	ScheduledPrice   *models.Price
	ScheduledProduct *models.Product
	CanCancel        bool
	Access           *billing.SubscriptionAccess
	Dunning          *billing.SubscriptionDunning
}

// EvaluationTime defaults only for responses constructed without a service.
// Service reads stamp EvaluatedAt before either HTTP or library serialization.
func (r *CustomerSubscriptionResponse) EvaluationTime() time.Time {
	if !r.EvaluatedAt.IsZero() {
		return r.EvaluatedAt.UTC()
	}
	return time.Now().UTC() //openrails:clock default when no clock is supplied
}

// GetCustomerSubscriptionByID retrieves a subscription by ID with ownership verification and enriched data
func (s *CustomerSubscriptionService) GetCustomerSubscriptionByID(ctx context.Context, userID string, subscriptionID uuid.UUID) (*CustomerSubscriptionResponse, error) {
	subscription, err := s.SubscriptionRepo.GetByID(ctx, subscriptionID)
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
	subs, err := s.SubscriptionRepo.ListSubscribers(ctx, f, page)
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
	if len(responses) == 0 {
		return nil
	}
	at := s.now()
	if s.EntitlementService != nil {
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
	if s.SubscriptionRepo != nil && s.SubscriptionRepo.Database() != nil {
		subModels := subscriptionsOf(responses)
		if err := LoadScheduledChanges(ctx, s.SubscriptionRepo.Database(), subModels); err != nil {
			return err
		}
		if err := LoadSubscriptionItems(ctx, s.SubscriptionRepo.Database(), subModels); err != nil {
			return err
		}
	}
	// Batch NMI book-only end provenance checks into a single read transaction
	// instead of opening a MerchantTx + ReprojectInTx per canceling subscription.
	var cancelingNMIIDs []uuid.UUID
	var cancelingNMIMerchant uuid.UUID
	for _, resp := range responses {
		sub := resp.Subscription
		if CancelModeFor(sub, at) != CancelModeExternalPortal &&
			providerCancellable(sub.Status) &&
			sub.CancelAtPeriodEnd &&
			sub.CollectionPolicy == models.CollectionPolicyNMISchedule {
			cancelingNMIIDs = append(cancelingNMIIDs, sub.ID)
			cancelingNMIMerchant = sub.MerchantID
		}
	}
	var bookOnlyNMI map[uuid.UUID]bool
	if len(cancelingNMIIDs) > 0 && s.SubscriptionRepo != nil && s.SubscriptionRepo.Database() != nil {
		var err error
		bookOnlyNMI, err = subscriptionlog.BookOnlyNMIEnds(ctx, s.SubscriptionRepo.Database(), cancelingNMIMerchant, cancelingNMIIDs, at)
		if err != nil {
			return err
		}
	}
	ids := make([]uuid.UUID, 0, 2*len(responses))
	for _, resp := range responses {
		resp.EvaluatedAt = at
		if CancelModeFor(resp.Subscription, at) != CancelModeExternalPortal {
			sub := resp.Subscription
			resp.CanCancel = providerCancellable(sub.Status) && (!sub.CancelAtPeriodEnd || bookOnlyNMI[sub.ID])
		}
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
	dunning, err := DunningViews(ctx, s.SubscriptionRepo.Database(), s.postures, subs, prices)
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
// through its durable intent before the next billing. reason is the system's,
// kept on the cancel decision.
func (s *CustomerSubscriptionService) CancelCustomerSubscription(ctx context.Context, userID string, subscriptionID uuid.UUID, reason string) error {
	subscription, err := s.SubscriptionRepo.GetByID(ctx, subscriptionID)
	if err != nil {
		if db.IsNotFound(err) {
			return ErrSubscriptionNotFound
		}
		return fmt.Errorf("load subscription: %w", err)
	}
	if customer, _ := billing.ParseCustomerID(userID); customer.IsZero() || subscription.CustomerID != customer.UUID() {
		return ErrSubscriptionNotFound
	}
	if err := checkCustomerCancel(ctx, s.SubscriptionRepo.Database(), subscription, s.now()); err != nil {
		return err
	}

	// OpenRails collects these renewals itself: the local cancel stops them.
	if subscription.CollectionPolicy == models.CollectionPolicyEngine || subscription.Rail == models.RailSolana {
		lifecycle := NewSubscriptionLifecycleService(s.SubscriptionRepo.Database(), s.ProductService, s.PriceService, s.EntitlementService, s.PaymentService, s.Clock())
		var held *destructive.HeldError
		err := s.SubscriptionRepo.Database().MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			if err := s.admitCancel(ctx, tx, subscription); err != nil {
				if errors.As(err, &held) {
					return nil
				}
				return err
			}
			_, err := lifecycle.CancelMembershipTx(ctx, db.NewWithPgxTx(s.Log, tx), &CancelMembershipParams{SubscriptionID: &subscription.ID, EndReason: models.EndReasonUser, Reason: &reason, RefuseOwnedRenewal: true, Requested: true})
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

	switch {
	case rails.IsNMI(subscription.Rail):
		// The NMI delete always rides the durable provider_cancel (rail=nmi)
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
			return s.providerCancel.WithTx(tx).ScheduleProviderCancel(ctx, subscription, now)
		}
	case subscription.Rail == models.RailStripe:
		// The durable Stripe provider_cancel intent committed with the
		// cancel sets a paid-up subscription to cancel at period end, which a
		// resume before then undoes; any other it ends at Stripe now, which
		// stops the retries of its open invoice, so that cancel is final.
		if subscription.RailSubscriptionID != "" {
			if s.providerCancel == nil {
				return fmt.Errorf("stripe remote-cancel scheduler unavailable")
			}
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
	if err := s.SubscriptionRepo.Database().MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if err := s.admitCancel(ctx, tx, subscription); err != nil {
			if errors.As(err, &held) {
				return nil
			}
			return err
		}
		txdb := db.NewWithPgxTx(s.Log, tx)
		desiredDeletionScheduledAt := subscription.DeletionScheduledAt
		if subscription.CustomerID != uuid.Nil {
			if _, err := txdb.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: subscription.MerchantID, ID: subscription.CustomerID}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("lock customer: %w", err)
			}
		}
		// Decide on the locked row, never on the snapshot read above.
		locked, err := NewSubscriptionRepo(txdb).GetByIDForUpdate(ctx, subscription.ID)
		if err != nil {
			return fmt.Errorf("lock subscription: %w", err)
		}
		if err := checkCustomerCancel(ctx, txdb, locked, now); err != nil {
			return err
		}
		q := txdb.Gen(ctx)
		by := subscriptionlog.By(ctx, "cancel")
		by.CancelReason = reason
		if locked.Pending != nil {
			dropAt, err := monotonicFactTime(ctx, q, locked.MerchantID, locked.ID, now, subscriptionlog.FactScheduledChangeCanceled)
			if err != nil {
				return fmt.Errorf("order pending cancel: %w", err)
			}
			if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
				MerchantID:     locked.MerchantID,
				SubscriptionID: locked.ID,
				FactType:       subscriptionlog.FactScheduledChangeCanceled,
				EffectiveAt:    dropAt,
				ObservedAt:     now.UTC(),
				DedupeKey:      "cancel_drop_pending:" + uuidutil.NewV7().String(),
				Source:         subscriptionlog.NormalizeFactSource(by.Origin, "user"),
				Actor:          by.Actor,
				Executor:       by.Executor,
				OperationID:    by.OperationID,
				Payload:        map[string]any{"decision": "canceled"},
			}); err != nil {
				return fmt.Errorf("failed to append pending cancel: %w", err)
			}
		}
		if err := q.ClearPendingSubscriptionItems(ctx, gen.ClearPendingSubscriptionItemsParams{
			MerchantID:     locked.MerchantID,
			SubscriptionID: locked.ID,
			UpdatedAt:      now,
		}); err != nil {
			return fmt.Errorf("failed to clear pending subscription items: %w", err)
		}
		factAt, err := monotonicFactTime(ctx, q, locked.MerchantID, locked.ID, now, subscriptionlog.FactCancelRequested)
		if err != nil {
			return fmt.Errorf("order cancel fact: %w", err)
		}
		er := string(models.EndReasonUser)
		imm := false
		payload := map[string]any{
			"reason":        er,
			"immediate":     imm,
			"cancel_reason": reason,
			"canceled_at":   now.UTC(),
		}
		if locked.Status == models.StatusActive && locked.CurrentPeriodEndsAt != nil && locked.CurrentPeriodEndsAt.After(now) {
			payload["cancel_at_period_end"] = true
		} else {
			endAt := now.UTC()
			if locked.CurrentPeriodEndsAt != nil && locked.CurrentPeriodEndsAt.After(now) {
				endAt = locked.CurrentPeriodEndsAt.UTC()
			}
			payload["ended_at"] = endAt
		}
		if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
			MerchantID:     locked.MerchantID,
			SubscriptionID: locked.ID,
			FactType:       subscriptionlog.FactCancelRequested,
			EffectiveAt:    factAt,
			ObservedAt:     now.UTC(),
			DedupeKey:      "cancel_customer:" + uuidutil.NewV7().String(),
			Source:         subscriptionlog.NormalizeFactSource(by.Origin, "user"),
			Actor:          by.Actor,
			Executor:       by.Executor,
			OperationID:    by.OperationID,
			EndReason:      &er,
			Immediate:      &imm,
			Reason:         reason,
			Payload:        payload,
		}); err != nil {
			return fmt.Errorf("failed to append cancel fact: %w", err)
		}
		if _, err := ReprojectEngine(ctx, txdb, locked, maxTime(now, factAt), by); err != nil {
			return fmt.Errorf("failed to reproject subscription status: %w", err)
		}
		subscription = locked
		if desiredDeletionScheduledAt != nil {
			subscription.DeletionScheduledAt = desiredDeletionScheduledAt
		}
		noticeType := models.NotificationSubscriptionEnded
		noticeData := models.NotificationData{Reason: string(SubscriptionEndReasonUserCancel), SubscriptionID: billing.SubscriptionID(subscription.ID), ProductID: billing.ProductID(subscription.ProductID)}
		if subscription.CancelAtPeriodEnd {
			noticeType = models.NotificationSubscriptionCanceled
			noticeData.AccessEnded = false
			if subscription.CurrentPeriodEndsAt != nil {
				at := subscription.CurrentPeriodEndsAt.UTC()
				noticeData.EndedAt = &at
			}
		}
		if err := CreateNotificationIfAbsent(ctx, txdb, &models.NotificationEvent{
			ID: uuidutil.DerivedV7(now, subscription.ID, "cancel:user:"+now.UTC().Format(time.RFC3339Nano)), CustomerID: subscription.CustomerID, EventType: noticeType, CreatedAt: now,
			Data: noticeData,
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

func checkCustomerCancel(ctx context.Context, d *db.DB, sub *models.Subscription, now time.Time) error {
	if !providerCancellable(sub.Status) {
		return ErrSubscriptionNotActive
	}
	if sub.CancelAtPeriodEnd {
		bookOnly, err := subscriptionlog.BookOnlyNMIEnd(ctx, d, sub, now)
		if err != nil {
			return err
		}
		if !bookOnly {
			return ErrSubscriptionNotActive
		}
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
func applySubscriptionAccess(responses []*CustomerSubscriptionResponse, active []gen.BillingProductAccess) {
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

func windowAccess(window gen.BillingProductAccess) *billing.SubscriptionAccess {
	grant := &billing.SubscriptionAccess{Kind: "product", ProductID: billing.ProductID(window.ProductID), SourceType: window.SourceType,
		SourceID: catalogrules.SourceRef(window.SourceType, window.SourceID, window.PaymentID), StartsAt: window.StartsAt, EndsAt: window.EndsAt}
	if window.SourceType == string(models.AccessSourceSubscription) || window.SourceType == string(models.AccessSourceGrace) {
		if id, err := uuid.Parse(window.SourceID); err == nil {
			grant.SubscriptionID = billing.SubscriptionID(id)
		}
	}
	return grant
}

// NewCustomerSubscriptionService creates a new CustomerSubscriptionService
func NewCustomerSubscriptionService(logger *slog.Logger,
	subscriptionRepo *SubscriptionRepo,
	productService *catalog.ProductService,
	priceService *catalog.PriceService,
	paymentService *payments.PaymentService,
	entitlementService *entitlements.EntitlementService,
	postures controls.View,
	clocks ...clockwork.Clock,
) *CustomerSubscriptionService {
	return &CustomerSubscriptionService{
		SubscriptionRepo:   subscriptionRepo,
		ProductService:     productService,
		PriceService:       priceService,
		PaymentService:     paymentService,
		postures:           postures,
		EntitlementService: entitlementService,
		clock:              timeutil.FirstClock(clocks...),
		Log:                logger,
	}
}
