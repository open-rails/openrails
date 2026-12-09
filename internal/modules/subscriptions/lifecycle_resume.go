package subscriptions

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/lifecycle"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/solana/solanasubs"
)

// ResumeFailpointKind names a resume's transaction (failpoint.BeforeLock).
const ResumeFailpointKind = "subscription_resume"

// ResumeMembership restores a reversibly-canceled subscription and its
// standing entitlement projection in one transaction.
func (s *SubscriptionLifecycleService) ResumeMembership(ctx context.Context, params *ResumeMembershipParams) (*models.Subscription, error) {
	if params == nil || params.SubscriptionID == uuid.Nil {
		return nil, fmt.Errorf("resume membership: subscription id is required")
	}

	observed, err := NewSubscriptionRepo(s.DB).GetByID(ctx, params.SubscriptionID)
	if err != nil {
		return nil, fmt.Errorf("resume membership: load subscription: %w", err)
	}
	now := s.now()
	var resumed *models.Subscription
	err = s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := s.DB.NewWithPgxTx(tx)
		if err := failpoint.Hit(ctx, failpoint.Site{Point: failpoint.BeforeLock, Kind: ResumeFailpointKind, Subscription: params.SubscriptionID}); err != nil {
			return err
		}
		if observed.CollectionPolicy == models.CollectionPolicyEngine {
			if _, err := txdb.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: observed.MerchantID, ID: observed.CustomerID}); err != nil {
				return err
			}
		}
		subscription, err := NewSubscriptionRepo(txdb).GetByIDForUpdate(ctx, params.SubscriptionID)
		if err != nil {
			return fmt.Errorf("resume membership: load subscription: %w", err)
		}
		if subscription.CustomerID != observed.CustomerID || subscription.CollectionPolicy != observed.CollectionPolicy {
			return errors.New("resume membership: accepted customer or collection ownership changed")
		}
		if !Resumable(subscription, now) {
			return ErrNotResumable
		}

		if CardSubscription(subscription) {
			q := txdb.Gen(ctx)
			charged, err := PaymentMethodOf(ctx, q, subscription)
			if err != nil {
				return err
			}
			if charged == nil {
				return fmt.Errorf("resume engine: %w", ErrDefaultPaymentMethodRequired)
			}
			method, err := q.GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: subscription.MerchantID, ID: *charged})
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return fmt.Errorf("resume engine: %w", ErrCardUnusable)
				}
				return err
			}
			observedInstrument := payments.FreezeInstrument(method, subscription.PspID)
			if method.PspID == nil {
				handle := payments.CustodianHandle{Custodian: method.CardVaultID, Method: models.DerefStr(method.RailMethodRef)}
				if err := payments.LockCustodianHandles(ctx, q, subscription.MerchantID, handle); err != nil {
					return err
				}
				if err := payments.RequireCustodianHandleAvailable(ctx, q, subscription.MerchantID, handle); err != nil {
					if errors.Is(err, payments.ErrPaymentMethodDeleteProcessing) || errors.Is(err, payments.ErrPaymentMethodDeleteUnsafe) {
						return fmt.Errorf("resume engine: %w", ErrCardUnusable)
					}
					return err
				}
			}
			method, err = q.GetPaymentMethodForShare(ctx, gen.GetPaymentMethodForShareParams{MerchantID: subscription.MerchantID, ID: *charged})
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return fmt.Errorf("resume engine: %w", ErrCardUnusable)
				}
				return err
			}
			if err := payments.MayCharge(ctx, q, method, subscription.PspID); err != nil {
				return fmt.Errorf("resume engine: %w", err)
			}
			desc, knownCustodian := custodians.DescriptorOf(method.Custodian)
			if method.CustomerID != subscription.CustomerID || !payments.Chargeable(method) || method.Rail != string(subscription.Rail) || (method.RailCustomerRef == nil && desc.RequiresCustomerRef) || method.RailMethodRef == nil || !knownCustodian || observedInstrument.Matches(method) != nil {
				return fmt.Errorf("resume engine: %w", ErrCardUnusable)
			}
			if _, err := payments.MandateForSubscription(ctx, q, subscription.MerchantID, subscription.CustomerID, subscription.ID, method.ID, subscription.PspID); err != nil {
				return fmt.Errorf("resume engine: %w", err)
			}
		}
		var canceledAt time.Time
		switch {
		case subscription.CanceledAt != nil:
			canceledAt = *subscription.CanceledAt
		case subscription.EndedAt != nil:
			canceledAt = *subscription.EndedAt
		default:
			return fmt.Errorf("resume membership: canceled subscription %s records no cancel", subscription.ID)
		}
		if _, err := Transition(subscription, lifecycle.Resume{At: now}, now); err != nil {
			return fmt.Errorf("resume membership %s: %w", subscription.ID, err)
		}
		if err := NewSubscriptionRepo(txdb).UpdateAt(ctx, subscription, now); err != nil {
			return fmt.Errorf("resume membership: update subscription: %w", err)
		}
		// The cranker pulls a resumed Solana subscription's next period.
		if subscription.Rail == models.RailSolana {
			if err := solanasubs.SchedulePull(ctx, txdb, subscription.ID); err != nil {
				return fmt.Errorf("resume membership: %w", err)
			}
		}
		entSvc := s.newLifecycleEntitlementService(txdb)
		if subscription.CurrentPeriodEndsAt != nil {
			if err := pushRenewalGrace(ctx, txdb, entSvc, subscription, subscription.CurrentPeriodStartsAt, *subscription.CurrentPeriodEndsAt); err != nil {
				return fmt.Errorf("resume membership: %w", err)
			}
		}
		if params.Within != nil {
			if err := params.Within(ctx, tx, subscription, canceledAt); err != nil {
				return fmt.Errorf("resume membership: %w", err)
			}
		}
		resumed = subscription
		return nil
	})
	if err != nil {
		return nil, err
	}
	return resumed, nil
}

// ReactivateMembership reactivates a previously canceled subscription and restores
// its paid entitlement windows from the accepted subscription benefits.
func (s *SubscriptionLifecycleService) ReactivateMembership(ctx context.Context, params *ReactivateMembershipParams) (*models.Subscription, error) {
	if params == nil {
		return nil, fmt.Errorf("reactivation params are required")
	}

	railSubID := strings.TrimSpace(params.RailSubscriptionID)
	if railSubID == "" {
		return nil, fmt.Errorf("rail subscription id is required")
	}

	now := s.now()
	if params.CurrentPeriodEndsAt == nil || params.CurrentPeriodEndsAt.IsZero() || !params.CurrentPeriodEndsAt.After(now) {
		return nil, fmt.Errorf("reactivation requires a future paid-through period end")
	}

	s.Log.DebugContext(ctx, "Starting membership reactivation flow", "rail", params.Rail, "rail_subscription_id", railSubID, "has_period_override", params.CurrentPeriodEndsAt != nil, "allow_terminal_reactivate", params.AllowTerminalReactivation)

	var reactivated *models.Subscription

	err := s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := db.NewWithPgxTx(s.Log, tx)
		subRepo := NewSubscriptionRepo(txdb, s.Clock())
		entitlementService := entitlements.NewEntitlementService(txdb, s.Clock())

		subscription, err := subRepo.GetByPSPSubscriptionIDForUpdate(ctx, string(params.Rail), railSubID)
		if err != nil {
			return fmt.Errorf("failed to get subscription for reactivation: %w", err)
		}

		if err := s.assertActiveTransitionAllowed(ctx, subscription, "reactivation", params.AllowTerminalReactivation); err != nil {
			return err
		}
		if params.Guard != nil {
			if err := params.Guard(ctx, txdb, subscription); err != nil {
				return err
			}
		}

		// Reactivation buys no period: the paid period keeps its start, which
		// stays unknown when no source recorded it.
		var periodStartsAt *time.Time
		if start := subscription.CurrentPeriodStartsAt; start != nil && start.Before(now) {
			at := start.UTC()
			periodStartsAt = &at
		}
		periodEndsAt := params.CurrentPeriodEndsAt.UTC()

		// An explicit reactivation decision; it is not a payment fact.
		reinstate := lifecycle.Reinstate{PeriodEnd: periodEndsAt}
		if periodStartsAt != nil {
			reinstate.PeriodStart = *periodStartsAt
		}
		if _, err := Transition(subscription, reinstate, now); err != nil {
			return fmt.Errorf("reactivate membership %s: %w", subscription.ID, err)
		}
		subscription.CurrentPeriodStartsAt = periodStartsAt
		subscription.CurrentPeriodEndsAt = &periodEndsAt
		if err := subRepo.Update(ctx, subscription); err != nil {
			return fmt.Errorf("failed to update reactivated subscription: %w", err)
		}

		graceSource := models.AccessSourceGrace
		subID := subscription.ID.String()
		if err := entitlementService.RevokeAccess(ctx, entitlements.RevokeAccessParams{
			UserID: subscription.CustomerID.String(), ProductID: subscription.ProductID,
			SourceType: &graceSource, SourceID: &subID, Reason: models.AccessRevokeSuperseded,
		}); err != nil {
			return fmt.Errorf("failed to clear grace access on reactivation: %w", err)
		}
		// Reactivation charges nothing: access is restored to the paid end,
		// then the renewal grace the cancel took.
		if _, err := entitlementService.PushAccess(ctx, paidPeriodAccess(subscription, now, periodEndsAt)); err != nil {
			return fmt.Errorf("failed to restore access on reactivation: %w", err)
		}
		if err := s.EnsureRenewalGrace(ctx, txdb, subscription); err != nil {
			return fmt.Errorf("restore renewal grace on reactivation: %w", err)
		}

		reactivated = subscription
		return nil
	})
	if err != nil {
		return nil, err
	}

	s.Log.DebugContext(ctx, "Membership reactivation flow completed", "subscription_id", reactivated.ID, "user_id", reactivated.CustomerID.String(), "rail", reactivated.Rail, "rail_subscription_id", reactivated.RailSubscriptionID, "current_period_ends_at", reactivated.CurrentPeriodEndsAt)

	return reactivated, nil
}
