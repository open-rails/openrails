package subscriptions

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/incidents"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/lifecycle"
	"github.com/open-rails/openrails/internal/merchant"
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

// Additional sentinel errors for admin operations
var (
	ErrUserNotFound      = errors.New("user not found")
	ErrRoleNotFound      = errors.New("role not found")
	ErrRoleGrantNotFound = errors.New("role grant not found")
)

// AdminSubscriptionService handles administrative subscription operations
type AdminSubscriptionService struct {
	destructiveAdmissions *destructive.Admissions
	SubscriptionRepo      *SubscriptionRepo
	ProductService        *catalog.ProductService
	PriceService          *catalog.PriceService
	EntitlementService    *entitlements.EntitlementService
	PaymentService        *payments.PaymentService
	clock                 clockwork.Clock
	postures              controls.View

	// providerCancel queues the durable, admin-origin provider cancel of a
	// merchant-initiated cancel.
	providerCancel ProviderCancelScheduler
}

// SetProviderCancelScheduler injects the admin-origin provider-cancel scheduler.
func (s *AdminSubscriptionService) SetProviderCancelScheduler(c ProviderCancelScheduler) {
	s.providerCancel = c
}

func (s *AdminSubscriptionService) Clock() clockwork.Clock {
	return s.clock
}

// now returns the service clock's time, or time.Now() without one.
func (s *AdminSubscriptionService) now() time.Time { return timeutil.FirstClock(s.clock).Now() }

// AdminSubscriptionResponse represents a subscription with enriched admin data
type AdminSubscriptionResponse struct {
	*models.Subscription

	Price   *models.Price `json:"price,omitempty"`
	Dunning *billing.SubscriptionDunning
}

// ListSubscriptions is one page of the merchant's subscriptions matching f,
// newest first, with their prices and products.
func (s *AdminSubscriptionService) ListSubscriptions(ctx context.Context, f GetSubscriptionsFilters, page billing.PageRequest) (billing.ListPage[*AdminSubscriptionResponse], error) {
	subs, err := s.SubscriptionRepo.ListSubscribers(ctx, f, page)
	if err != nil {
		return billing.ListPage[*AdminSubscriptionResponse]{}, err
	}
	ids := make([]uuid.UUID, 0, len(subs.Items))
	for _, sub := range subs.Items {
		ids = append(ids, sub.PriceID)
	}
	prices, err := s.PriceService.GetWithProductByIDs(ctx, ids)
	if err != nil {
		return billing.ListPage[*AdminSubscriptionResponse]{}, fmt.Errorf("failed to load subscription prices: %w", err)
	}
	if err := LoadScheduledChanges(ctx, s.SubscriptionRepo.Database(), subs.Items); err != nil {
		return billing.ListPage[*AdminSubscriptionResponse]{}, err
	}
	if err := LoadSubscriptionItems(ctx, s.SubscriptionRepo.Database(), subs.Items); err != nil {
		return billing.ListPage[*AdminSubscriptionResponse]{}, err
	}
	dunning, err := DunningViews(ctx, s.SubscriptionRepo.Database(), s.postures, subs.Items, prices)
	if err != nil {
		return billing.ListPage[*AdminSubscriptionResponse]{}, fmt.Errorf("failed to load subscription dunning: %w", err)
	}
	views := pagination.Map(subs, func(sub *models.Subscription) *AdminSubscriptionResponse {
		out := &AdminSubscriptionResponse{Subscription: sub, Dunning: dunning[sub.ID]}
		if price := prices[sub.PriceID]; price != nil {
			out.Price = price
		}
		return out
	})
	if err := s.attachProducts(ctx, subs.Items); err != nil {
		return billing.ListPage[*AdminSubscriptionResponse]{}, err
	}
	return views, nil
}

// attachProducts sets each subscription's product, the one it grants
// (product_id), its price or none.
func (s *AdminSubscriptionService) attachProducts(ctx context.Context, subs []*models.Subscription) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	ids := make([]uuid.UUID, 0, len(subs))
	seen := map[uuid.UUID]bool{}
	for _, sub := range subs {
		if !seen[sub.ProductID] {
			seen[sub.ProductID] = true
			ids = append(ids, sub.ProductID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	d := s.SubscriptionRepo.Database()
	rows, err := d.Gen(ctx).ListProductsByIDs(ctx, gen.ListProductsByIDsParams{MerchantID: mid.UUID(), Ids: ids})
	if err != nil {
		return fmt.Errorf("load subscription products: %w", err)
	}
	products := make(map[uuid.UUID]*models.Product, len(rows))
	for _, row := range rows {
		product, err := models.ProductFromGen(row)
		if err != nil {
			return err
		}
		products[product.ID] = product
	}
	for _, sub := range subs {
		sub.Product = products[sub.ProductID]
	}
	return nil
}

// requireSubscription loads a subscription or returns the typed not-found
// refusal; raw driver errors never travel beneath it.
func (s *AdminSubscriptionService) requireSubscription(ctx context.Context, subscriptionID uuid.UUID) (*models.Subscription, error) {
	subscription, err := s.SubscriptionRepo.GetByID(ctx, subscriptionID)
	if err != nil {
		if db.IsNotFound(err) {
			return nil, ErrSubscriptionNotFound
		}
		return nil, fmt.Errorf("load subscription %s: %w", subscriptionID, err)
	}
	return subscription, nil
}

// GetSubscriptionByID retrieves a specific subscription with full details (admin)
func (s *AdminSubscriptionService) GetSubscriptionByID(ctx context.Context, subscriptionID uuid.UUID) (*AdminSubscriptionResponse, error) {
	subscription, err := s.requireSubscription(ctx, subscriptionID)
	if err != nil {
		return nil, err
	}

	if err := LoadScheduledChanges(ctx, s.SubscriptionRepo.Database(), []*models.Subscription{subscription}); err != nil {
		return nil, err
	}
	if err := LoadSubscriptionItems(ctx, s.SubscriptionRepo.Database(), []*models.Subscription{subscription}); err != nil {
		return nil, err
	}
	response := &AdminSubscriptionResponse{Subscription: subscription}
	if subscription.PriceID != uuid.Nil {
		if price, err := s.PriceService.GetByID(ctx, subscription.PriceID); err == nil {
			response.Price = price
		}
	}
	if err := s.attachProducts(ctx, []*models.Subscription{subscription}); err != nil {
		return nil, err
	}

	dunning, err := DunningViews(ctx, s.SubscriptionRepo.Database(), s.postures, []*models.Subscription{subscription}, map[uuid.UUID]*models.Price{subscription.PriceID: response.Price})
	if err != nil {
		return nil, fmt.Errorf("load subscription dunning: %w", err)
	}
	response.Dunning = dunning[subscription.ID]

	return response, nil
}

// Partial admin commands must read their input image after taking the same
// subscription lock as payment admission/completion. A metadata/status change
// cannot replay an older price, card, period or pending quote from preflight.
func (s *AdminSubscriptionService) requireLockedSubscription(ctx context.Context, d *db.DB, id uuid.UUID) (*models.Subscription, error) {
	sub, err := NewSubscriptionRepo(d).GetByIDForUpdate(ctx, id)
	if db.IsNotFound(err) {
		return nil, ErrSubscriptionNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("load subscription %s: %w", id, err)
	}
	return sub, nil
}

// rebillInFlight reports whether an OpenRails rebill of sub is still unresolved.
func rebillInFlight(ctx context.Context, d *db.DB, sub *models.Subscription) (bool, error) {
	rows, err := d.Gen(ctx).ListRebillTermOwners(ctx, gen.ListRebillTermOwnersParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID})
	if err != nil {
		return false, err
	}
	for _, row := range rows {
		switch row.Status {
		case "in_flight", "unknown_needs_verify":
			return true, nil
		case "pending", "failed_retryable":
			if row.SentAttempt != nil || row.CollectionBoundAt != nil || row.Origin != "system" {
				return true, nil
			}
		}
	}
	return false, nil
}

// providerCancellable is every state in which a provider schedule may still
// bill: the merchant (or a host's account-deletion callback) can always stop it.
func providerCancellable(status models.SubscriptionStatus) bool {
	return status.Live()
}

// Subscription reads a subscription for a staff cancel.
func (s *AdminSubscriptionService) Subscription(ctx context.Context, subscriptionID uuid.UUID) (*models.Subscription, error) {
	return s.requireSubscription(ctx, subscriptionID)
}

// CancelSubscription cancels sub, as its caller read it, for the merchant.
// The local cancellation and the provider-cancel intent commit in one
// transaction, so the row is never terminal while the rail-side schedule
// survives unconfirmed. Its command (CancellationCommand) is keyed by that
// read: a caller that admitted the command first passes the same read.
func (s *AdminSubscriptionService) CancelSubscription(ctx context.Context, sub *models.Subscription, reason string, revokeAccess, accountDeletion bool) error {
	return s.cancel(ctx, sub, reason, revokeAccess, accountDeletion, false, false)
}

// EndElapsedRenewal is a merchant cancel revoking access of a subscription
// whose engine renewal elapsed; under the cancel's locks it refuses with
// ErrRenewalInProgress while that renewal's collection is unresolved.
func (s *AdminSubscriptionService) EndElapsedRenewal(ctx context.Context, sub *models.Subscription, reason string) error {
	return s.cancel(ctx, sub, reason, true, false, false, true)
}

// StopDunning ends a subscription in dunning now, as a payment that failed
// (expired): access ends, and its provider schedule's stop is queued, held
// while destructive provider actions are disarmed.
func (s *AdminSubscriptionService) StopDunning(ctx context.Context, sub *models.Subscription, reason string) error {
	return s.cancel(ctx, sub, reason, true, false, true, false)
}

// CancelDuplicate ends, now, a subscription that bills its customer a second
// time for a product, as the merchant's cancel: its access ends (the
// customer keeps the product through the other), and its provider stop is
// queued, held while destructive provider actions are disarmed.
func (s *AdminSubscriptionService) CancelDuplicate(ctx context.Context, sub *models.Subscription, reason string) error {
	return s.cancel(ctx, sub, reason, true, false, false, false)
}

// CheckCancel is the refusal a merchant cancel of sub would meet now, nil
// when it would run: an account deletion checks every subscription before
// canceling any.
func (s *AdminSubscriptionService) CheckCancel(ctx context.Context, sub *models.Subscription, revokeAccess bool) error {
	return s.cancelRefusal(ctx, sub, revokeAccess, false)
}

// cancelRefusal is what refuses a cancel of sub before anything is written:
// its state, a renewal still in flight, a rail it cannot stop.
func (s *AdminSubscriptionService) cancelRefusal(ctx context.Context, sub *models.Subscription, revokeAccess, stopDunning bool) error {
	switch {
	case (sub.Status == models.StatusEnded || sub.CancelAtPeriodEnd) && !revokeAccess:
		return ErrSubscriptionNotActive
	case stopDunning && (sub.CancelAtPeriodEnd || sub.Status != models.StatusPastDue):
		return ErrSubscriptionNotActive
	case sub.CollectionPolicy == models.CollectionPolicyEngine && !sub.Status.Live() && sub.Status != models.StatusEnded:
		return ErrSubscriptionNotActive
	case sub.Rail == models.RailSolana && sub.Status != models.StatusEnded && !sub.CancelAtPeriodEnd:
		submitted, err := s.SubscriptionRepo.Database().Gen(ctx).HasSubmittedSolanaPull(ctx, gen.HasSubmittedSolanaPullParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID})
		if err != nil {
			return err
		}
		if submitted {
			return ErrRenewalInProgress
		}
	}
	if sub.CollectionPolicy == models.CollectionPolicyEngine || sub.Rail == models.RailSolana || sub.Status == models.StatusEnded || (sub.CancelAtPeriodEnd && revokeAccess) {
		return nil
	}
	if !providerCancellable(sub.Status) {
		return ErrSubscriptionNotActive
	}
	switch {
	case rails.IsNMI(sub.Rail), sub.Rail == models.RailCCBill, sub.Rail == models.RailStripe:
		if sub.RailSubscriptionID != "" && s.providerCancel == nil {
			return fmt.Errorf("provider cancel scheduler unavailable")
		}
	default:
		return fmt.Errorf("%w: %s", ErrCancelUnsupportedOnRail, sub.Rail)
	}
	if sub.Status == models.StatusActive {
		return nil
	}
	moving, err := rebillInFlight(ctx, s.SubscriptionRepo.Database(), sub)
	if err == nil && moving {
		err = ErrSubscriptionNotActive
	}
	return err
}

// cancel cancels it locally now; a provider stop it needs is queued with it,
// and waits for the merchant's destructive arming when that holds it.
func (s *AdminSubscriptionService) cancel(ctx context.Context, subscription *models.Subscription, reason string, revokeAccess, accountDeletion, stopDunning, refuseRenewalCollection bool) error {
	subscriptionID := subscription.ID
	if err := s.cancelRefusal(ctx, subscription, revokeAccess, stopDunning); err != nil {
		return err
	}
	endReason, endedReason, reasonKind := models.EndReasonMerchant, SubscriptionEndReasonAdmin, lifecycle.EndMerchant
	if stopDunning {
		endReason, endedReason, reasonKind = models.EndReasonDunningExhausted, SubscriptionEndReasonExpired, lifecycle.EndDunningExhausted
	}
	if subscription.CollectionPolicy == models.CollectionPolicyEngine || subscription.Rail == models.RailSolana || (subscription.Status == models.StatusEnded || subscription.CancelAtPeriodEnd) && revokeAccess {
		command, err := CancellationCommand(ctx, subscription, reason, revokeAccess, accountDeletion, stopDunning)
		if err != nil {
			return err
		}
		if err := destructive.RunLocal(ctx, s.SubscriptionRepo.Database(), s.destructiveAdmissions, command, func(ctx context.Context, _ pgx.Tx, txDB *db.DB) (bool, error) {
			if err := failpoint.Hit(ctx, failpoint.Site{Point: failpoint.BeforeLock, Kind: string(destructive.CancelSubscription), Subscription: subscription.ID}); err != nil {
				return false, err
			}
			if _, err := txDB.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: subscription.MerchantID, ID: subscription.CustomerID}); err != nil {
				return false, err
			}
			current, err := s.requireLockedSubscription(ctx, txDB, subscriptionID)
			if err != nil {
				return false, err
			}
			if current.CustomerID != subscription.CustomerID || current.CollectionPolicy != subscription.CollectionPolicy {
				return false, apperr.Conflictf("subscription changed before cancellation; retry")
			}
			if current.Lifecycle() != subscription.Lifecycle() {
				return false, apperr.Conflictf("subscription changed before cancellation; retry")
			}
			if refuseRenewalCollection {
				collecting, err := RenewalCollectionInProgress(ctx, txDB.Gen(ctx), current)
				if err != nil {
					return false, err
				}
				if collecting {
					return false, ErrRenewalInProgress
				}
			}
			if err := incidents.Applied(ctx, txDB.Gen(ctx), subscription.MerchantID); err != nil {
				return false, fmt.Errorf("record cancel approval: %w", err)
			}
			lifecycle := NewSubscriptionLifecycleService(txDB, nil, nil, nil, nil, s.Clock())
			_, err = lifecycle.CancelMembershipTx(ctx, txDB, &CancelMembershipParams{SubscriptionID: &subscription.ID, EndReason: endReason, Reason: &reason, RevokeAccess: revokeAccess, EndedReason: endedReason, RefuseOwnedRenewal: true, Requested: true})
			if err != nil {
				return false, err
			}
			after, err := s.requireLockedSubscription(ctx, txDB, subscriptionID)
			return err == nil && after.Lifecycle() != current.Lifecycle(), err
		}); err != nil {
			return err
		}
		return failpoint.Hit(ctx, failpoint.Site{Point: failpoint.Committed, Kind: string(destructive.CancelSubscription), Subscription: subscription.ID})
	}

	now := s.now()
	// The provider cancel commits in the SAME transaction as the local
	// cancellation: the row is never terminal while the provider schedule
	// survives unqueued, and an unavailable provider only delays the intent.
	remote := subscription.RailSubscriptionID != ""

	observedPSP, observedRail, observedReference := subscription.PspID, subscription.Rail, subscription.RailSubscriptionID

	command, err := CancellationCommand(ctx, subscription, reason, revokeAccess, accountDeletion, stopDunning)
	if err != nil {
		return err
	}
	observed := subscription.Lifecycle()
	if err := destructive.RunLocal(ctx, s.SubscriptionRepo.Database(), s.destructiveAdmissions, command, func(ctx context.Context, tx pgx.Tx, txdb *db.DB) (bool, error) {
		changed := false
		err := func() error {
			if _, err := txdb.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: subscription.MerchantID, ID: subscription.CustomerID}); err != nil {
				return err
			}
			var err error
			subscription, err = s.requireLockedSubscription(ctx, txdb, subscriptionID)
			if err != nil {
				return err
			}
			if subscription.Status == models.StatusEnded || (subscription.CancelAtPeriodEnd && !revokeAccess) {
				return nil
			}
			if subscription.Lifecycle() != observed {
				return apperr.Conflictf("subscription changed before cancellation; retry")
			}
			if !providerCancellable(subscription.Status) {
				return ErrSubscriptionNotActive
			}
			// A delinquent member whose OpenRails rebill is in flight is settled
			// first: the cancel waits for the money to resolve, never races it.
			if subscription.Status != models.StatusActive {
				if err := subscriptionlog.SupersedeUnsubmittedManualRebill(ctx, txdb.Gen(ctx), subscription.MerchantID, subscription.ID, nil, uuid.Nil, "superseded by merchant cancellation", now); err != nil {
					return err
				}
				if moving, err := rebillInFlight(ctx, txdb, subscription); err != nil {
					return err
				} else if moving {
					return ErrSubscriptionNotActive
				}
			}
			if subscription.PspID != observedPSP || subscription.Rail != observedRail || subscription.RailSubscriptionID != observedReference {
				return apperr.Conflictf("subscription provider binding changed before cancellation")
			}
			if subscription.CollectionPolicy == models.CollectionPolicyEngine {
				changed = true
				q := txdb.Gen(ctx)
				if err := incidents.Applied(ctx, q, subscription.MerchantID); err != nil {
					return fmt.Errorf("record cancel approval: %w", err)
				}
				by := subscriptionlog.By(ctx, lifecycle.Name(lifecycle.Cancel{}))
				by.CancelReason = reason
				if subscription.Pending != nil {
					dropAt, err := monotonicFactTime(ctx, q, subscription.MerchantID, subscription.ID, now, subscriptionlog.FactScheduledChangeCanceled)
					if err != nil {
						return fmt.Errorf("order pending cancel: %w", err)
					}
					if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
						MerchantID:     subscription.MerchantID,
						SubscriptionID: subscription.ID,
						FactType:       subscriptionlog.FactScheduledChangeCanceled,
						EffectiveAt:    dropAt,
						ObservedAt:     now.UTC(),
						DedupeKey:      "cancel_drop_pending:" + uuidutil.NewV7().String(),
						Source:         subscriptionlog.NormalizeFactSource(by.Origin, "admin"),
						Actor:          by.Actor,
						Executor:       by.Executor,
						OperationID:    by.OperationID,
						Payload:        map[string]any{"decision": "canceled"},
					}); err != nil {
						return fmt.Errorf("failed to append pending cancel: %w", err)
					}
				}
				if err := q.ClearPendingSubscriptionItems(ctx, gen.ClearPendingSubscriptionItemsParams{
					MerchantID:     subscription.MerchantID,
					SubscriptionID: subscription.ID,
					UpdatedAt:      now,
				}); err != nil {
					return fmt.Errorf("failed to clear pending subscription items: %w", err)
				}
				factAt, err := monotonicFactTime(ctx, q, subscription.MerchantID, subscription.ID, now, subscriptionlog.FactCancelRequested)
				if err != nil {
					return fmt.Errorf("order cancel fact: %w", err)
				}
				er := string(endReason)
				imm := revokeAccess
				payload := map[string]any{
					"reason":        er,
					"immediate":     imm,
					"cancel_reason": reason,
					"canceled_at":   now.UTC(),
				}
				if subscription.Status == models.StatusActive && !imm && subscription.CurrentPeriodEndsAt != nil && subscription.CurrentPeriodEndsAt.After(now) {
					payload["cancel_at_period_end"] = true
				} else {
					payload["ended_at"] = now.UTC()
				}
				if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
					MerchantID:     subscription.MerchantID,
					SubscriptionID: subscription.ID,
					FactType:       subscriptionlog.FactCancelRequested,
					EffectiveAt:    factAt,
					ObservedAt:     now.UTC(),
					DedupeKey:      "cancel_admin:" + uuidutil.NewV7().String(),
					Source:         subscriptionlog.NormalizeFactSource(by.Origin, "admin"),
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
				if _, err := ReprojectEngine(ctx, txdb, subscription, maxTime(now, factAt), by); err != nil {
					return fmt.Errorf("failed to reproject subscription: %w", err)
				}
			} else {
				if _, err := Transition(subscription, lifecycle.Cancel{Reason: reasonKind, Immediate: revokeAccess, At: now}, now); err != nil {
					return fmt.Errorf("cancel subscription %s: %w", subscription.ID, err)
				}
				subscription.SetCancelReason(reason)

				changed = true
				if remote {
					subscription.DeletionScheduledAt = nil // a merchant's cancel is due now
					if err := s.providerCancel.WithTx(tx).ScheduleProviderCancel(ctx, subscription, now); err != nil {
						return fmt.Errorf("queue provider cancel: %w", err)
					}
				} else if err := incidents.Applied(ctx, txdb.Gen(ctx), subscription.MerchantID); err != nil {
					return fmt.Errorf("record cancel approval: %w", err)
				}
				if err := dropPendingChange(ctx, txdb, subscription, now); err != nil {
					return fmt.Errorf("failed to clear pending change: %w", err)
				}
				if err := txdb.Gen(ctx).ClearPendingSubscriptionItems(ctx, gen.ClearPendingSubscriptionItemsParams{
					MerchantID:     subscription.MerchantID,
					SubscriptionID: subscription.ID,
					UpdatedAt:      now,
				}); err != nil {
					return fmt.Errorf("failed to clear pending subscription items: %w", err)
				}
				if err := NewSubscriptionRepo(txdb).UpdateAt(ctx, subscription, now); err != nil {
					return fmt.Errorf("failed to update subscription: %w", err)
				}
			}
			noticeType := models.NotificationSubscriptionEnded
			noticeData := models.NotificationData{Reason: string(endedReason), SubscriptionID: billing.SubscriptionID(subscription.ID), ProductID: billing.ProductID(subscription.ProductID)}
			if subscription.CancelAtPeriodEnd {
				noticeType = models.NotificationSubscriptionCanceled
				noticeData.AccessEnded = false
				if subscription.CurrentPeriodEndsAt != nil {
					at := subscription.CurrentPeriodEndsAt.UTC()
					noticeData.EndedAt = &at
				}
			}
			if err := CreateNotificationIfAbsent(ctx, txdb, &models.NotificationEvent{
				ID: uuidutil.DerivedV7(now, subscription.ID, "cancel:admin:"+now.UTC().Format(time.RFC3339Nano)), CustomerID: subscription.CustomerID, EventType: noticeType, CreatedAt: now,
				Data: noticeData,
			}); err != nil {
				return fmt.Errorf("record cancellation notification: %w", err)
			}
			return nil
		}()
		return changed, err
	}); err != nil {
		return err
	}
	return failpoint.Hit(ctx, failpoint.Site{Point: failpoint.Committed, Kind: string(destructive.CancelSubscription), Subscription: subscription.ID})
}

// CancellationCommand is the command shared by ordinary and finding-driven
// cancellation, keyed by the row version it was decided on: a re-cancel
// after a resume is a new command even when the lifecycle state is the same
// as the first cancel's.
func CancellationCommand(ctx context.Context, sub *models.Subscription, reason string, revokeAccess, accountDeletion, stopDunning bool) (destructive.Command, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return destructive.Command{}, err
	}
	if sub.MerchantID != mid.UUID() {
		return destructive.Command{}, apperr.Conflictf("subscription merchant mismatch")
	}
	key := fmt.Sprintf("cancel:%s:%d:%t", sub.ID, sub.RowVersion, revokeAccess)
	if stopDunning {
		key += ":stop_dunning"
	}
	return destructive.CommandFromContext(ctx, destructive.CancelSubscription, sub.ID.String(), key, struct {
		RowVersion                                 int64
		Reason                                     string
		RevokeAccess, AccountDeletion, StopDunning bool
	}{sub.RowVersion, reason, revokeAccess, accountDeletion, stopDunning})
}

// NewAdminSubscriptionService creates a new AdminSubscriptionService
func NewAdminSubscriptionService(
	subscriptionRepo *SubscriptionRepo,
	productService *catalog.ProductService,
	priceService *catalog.PriceService,
	entitlementService *entitlements.EntitlementService,
	paymentService *payments.PaymentService,
	postures controls.View,
	clocks ...clockwork.Clock,
) *AdminSubscriptionService {
	return &AdminSubscriptionService{
		SubscriptionRepo:   subscriptionRepo,
		ProductService:     productService,
		PriceService:       priceService,
		EntitlementService: entitlementService,
		PaymentService:     paymentService,
		postures:           postures,
		clock:              timeutil.FirstClock(clocks...),
	}
}

// SetDestructiveAdmissions wires the shared staff-command admission boundary.
func (s *AdminSubscriptionService) SetDestructiveAdmissions(a *destructive.Admissions) {
	s.destructiveAdmissions = a
}
