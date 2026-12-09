package payments

import (
	"github.com/open-rails/openrails/internal/history"
	"github.com/open-rails/openrails/internal/merchant"

	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/shared/timeutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// MirrorAttachedStripePaymentMethod fetches the instrument before mirroring it.
// A stale attached event therefore cannot revive a method Stripe now reports as
// detached. A method already mirrored takes the card Stripe now holds, as
// source reported it.
func MirrorAttachedStripePaymentMethod(
	ctx context.Context,
	database *db.DB,
	clock clockwork.Clock,
	reader StripePaymentStateReader,
	paymentMethodID string,
	source CardSource,
) (*models.PaymentMethod, CardLifecycle, error) {
	if reader == nil {
		return nil, CardLifecycle{}, errors.New("stripe payment state reader is not configured")
	}
	truth, err := reader.PaymentMethod(ctx, paymentMethodID)
	if err != nil {
		return nil, CardLifecycle{}, err
	}
	if truth == nil || strings.TrimSpace(truth.CustomerID) == "" || truth.Card == nil {
		return nil, CardLifecycle{}, nil
	}
	pm, created, err := UpsertStripeCardForCustomer(ctx, database, clock, truth.CustomerID, truth)
	if err != nil || pm == nil || created {
		return pm, CardLifecycle{}, err
	}
	life, err := ObserveStripeCard(ctx, database, clock, pm.ID, truth, source)
	if err != nil {
		return nil, life, err
	}
	pm, err = models.PaymentMethodFromGen(life.Method)
	return pm, life, err
}

// ObserveStripeCard applies the card Stripe holds for a mirrored method.
// Stripe reissues under the same pm_ and reports a brand change the same way,
// so brand and fingerprint are compared on every observation.
func ObserveStripeCard(ctx context.Context, database *db.DB, clock clockwork.Clock, methodID uuid.UUID, truth *StripePaymentMethodState, source CardSource) (CardLifecycle, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return CardLifecycle{}, err
	}
	if truth == nil || truth.Card == nil {
		return CardLifecycle{}, errors.New("stripe card observation carries no card")
	}
	now := time.Now().UTC() //openrails:clock default, replaced by the supplied clock
	if clock != nil {
		now = clock.Now()
	}
	q := database.Gen(ctx)
	life, err := ApplyCardLifecycle(ctx, q, CardEvent{
		MerchantID: mid.UUID(), PaymentMethodID: methodID, Source: source, At: now,
		Card: Card{Card: *truth.Card, Fingerprint: truth.Fingerprint},
	})
	if err != nil {
		return life, err
	}
	if _, err := MarkPaymentMethodVerified(ctx, q, mid.UUID(), methodID, now); err != nil {
		return life, err
	}
	checkedAt := now.UTC()
	life.Method.SyncStatus = string(models.SyncStatusVerified)
	life.Method.SyncCheckedAt = &checkedAt
	return life, nil
}

// ConvergeStripeCustomerPaymentState applies Stripe's current subscription
// default selections. It deliberately does not treat event ordering as truth.
func ConvergeStripeCustomerPaymentState(
	ctx context.Context,
	database *db.DB,
	clock clockwork.Clock,
	reader StripePaymentStateReader,
	customerID string,
) error {
	queryMerchant, queryScopeErr := merchant.Require(ctx)
	if queryScopeErr != nil {
		return queryScopeErr
	}

	if database == nil {
		return errors.New("stripe payment state dependencies are not configured")
	}
	if reader == nil {
		return errors.New("stripe payment state reader is not configured")
	}
	state, err := reader.CustomerPaymentState(ctx, customerID)
	if err != nil {
		return err
	}
	if state == nil {
		return nil
	}
	pspID, err := db.RequirePSPID(ctx)
	if err != nil {
		return fmt.Errorf("converge stripe customer payment state: %w", err)
	}

	q := database.Gen(ctx)
	for _, remote := range state.Subscriptions {
		railSubscriptionID := strings.TrimSpace(remote.SubscriptionID)
		if railSubscriptionID == "" {
			continue
		}
		var localMethodID *uuid.UUID
		if method := remote.PaymentMethod; method != nil && method.Card != nil {
			local, _, err := UpsertStripeCardForCustomer(ctx, database, clock, state.CustomerID, method)
			if err != nil {
				return err
			}
			if local != nil && local.Chargeable() {
				id := local.ID
				localMethodID = &id
			}
		}
		ids, err := q.ListStripeSubscriptionIDsByRef(ctx, gen.ListStripeSubscriptionIDsByRefParams{MerchantID: queryMerchant.UUID(), PspID: pspID, RailSubscriptionID: railSubscriptionID})
		if err != nil {
			return fmt.Errorf("set stripe subscription %s payment method: %w", railSubscriptionID, err)
		}
		if _, err := subscriptionlog.Write(ctx, q, queryMerchant.UUID(), ids, stripeObservation("provider_card_observed"), func(q *gen.Queries) ([]gen.BillingSubscription, error) {
			return q.SetStripeSubscriptionPaymentMethod(ctx, gen.SetStripeSubscriptionPaymentMethodParams{MerchantID: queryMerchant.UUID(),
				PaymentMethodID:    localMethodID,
				PspID:              pspID,
				RailSubscriptionID: railSubscriptionID,
				Ids:                ids,
				Now:                timeutil.FirstClock(clock).Now(),
			})
		}); err != nil {
			return fmt.Errorf("set stripe subscription %s payment method: %w", railSubscriptionID, err)
		}
	}
	return nil
}

// RemoveDetachedStripePaymentMethod removes a detached method, keeping its row
// as evidence: its mandates end and every exact-PSP subscription link that
// could otherwise charge it is cleared, at now.
func RemoveDetachedStripePaymentMethod(ctx context.Context, database *db.DB, paymentMethodID string, now time.Time) (*models.PaymentMethod, error) {
	queryMerchant, queryScopeErr := merchant.Require(ctx)
	if queryScopeErr != nil {
		return nil, queryScopeErr
	}

	if database == nil {
		return nil, errors.New("stripe payment state database is not configured")
	}
	pspID, err := db.RequirePSPID(ctx)
	if err != nil {
		return nil, fmt.Errorf("remove stripe payment method: %w", err)
	}
	paymentMethodID = strings.TrimSpace(paymentMethodID)
	if paymentMethodID == "" {
		return nil, nil
	}
	repo := NewPaymentMethodRepo(database)
	method, err := repo.GetByRailMethodRefForPSP(ctx, string(models.RailStripe), pspID, paymentMethodID)
	if errors.Is(err, ErrPaymentMethodNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load detached stripe payment method: %w", err)
	}
	q := database.Gen(ctx)
	_, removeErr := q.RemoveStripePaymentMethodByRef(ctx, gen.RemoveStripePaymentMethodByRefParams{MerchantID: queryMerchant.UUID(),
		PspID:         pspID,
		RailMethodRef: paymentMethodID,
		Now:           now,
	})
	if removeErr != nil && !errors.Is(removeErr, pgx.ErrNoRows) {
		return nil, fmt.Errorf("remove detached stripe payment method: %w", removeErr)
	}
	if removeErr == nil {
		brand, last4, month, year := method.Card.Columns()
		if err := hostevents.RecordPaymentMethod(ctx, q, queryMerchant.UUID(), billing.HostEventPaymentMethodDetached, billing.PaymentMethodHostEvent{
			PaymentMethodID: billing.PaymentMethodID(method.ID),
			CustomerID:      billing.CustomerID(method.CustomerID),
			Rail:            billing.Rail(method.Rail),
			Status:          CardStatusRemoved,
			CardBrand:       models.DerefStr(brand),
			CardLast4:       models.DerefStr(last4),
			CardExpMonth:    month,
			CardExpYear:     year,
		}, now, "payment_method.detached:"+method.ID.String()); err != nil {
			return nil, err
		}
	}
	if err := subscriptionlog.ReleaseInactiveDefault(ctx, q, queryMerchant.UUID(), method.ID); err != nil {
		return nil, err
	}
	if _, err := EndMandatesForPaymentMethod(ctx, q, queryMerchant.UUID(), method.ID, MandateEndPaymentMethodRemoved, now); err != nil {
		return nil, fmt.Errorf("end detached stripe payment method mandates: %w", err)
	}
	ids, err := q.ListStripeSubscriptionIDsOnPaymentMethod(ctx, gen.ListStripeSubscriptionIDsOnPaymentMethodParams{MerchantID: queryMerchant.UUID(), PspID: pspID, PaymentMethodID: method.ID})
	if err != nil {
		return nil, fmt.Errorf("clear detached stripe payment method links: %w", err)
	}
	if _, err := subscriptionlog.Write(ctx, q, queryMerchant.UUID(), ids, stripeObservation("provider_card_detached"), func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.ClearStripePaymentMethodSubscriptions(ctx, gen.ClearStripePaymentMethodSubscriptionsParams{MerchantID: queryMerchant.UUID(),
			PspID:           pspID,
			PaymentMethodID: method.ID,
			Ids:             ids,
			Now:             now,
		})
	}); err != nil {
		return nil, fmt.Errorf("clear detached stripe payment method links: %w", err)
	}
	method.Status = CardStatusRemoved
	return method, nil
}

// stripeObservation attributes a card Stripe reported to the provider.
func stripeObservation(decision string) subscriptionlog.Attribution {
	return subscriptionlog.Attribution{Attribution: history.Attribution{Origin: "provider", Executor: "stripe_observation"}, Decision: decision}
}
