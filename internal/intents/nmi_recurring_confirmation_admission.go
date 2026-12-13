package intents

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

const TypeNMIRecurringConfirmation = "nmi_recurring_confirmation"

const ConfirmationSubmittedKey = "confirmation_submitted_at"

const confirmationSubmitted = ConfirmationSubmittedKey

// ConfirmationTerms identifies one missing-agreement episode. Request keys do
// not create new attempts for the same card and unpaid period.
type ConfirmationTerms struct {
	SubscriptionID  uuid.UUID                 `json:"subscription_id"`
	CustomerID      uuid.UUID                 `json:"customer_id"`
	PaymentMethodID uuid.UUID                 `json:"payment_method_id"`
	FollowsDefault  bool                      `json:"follows_default"`
	CardVersion     int64                     `json:"card_version"`
	MandateID       uuid.UUID                 `json:"mandate_id"`
	Instrument      payments.FrozenInstrument `json:"instrument"`
	Rail            string                    `json:"rail"`
	Schedule        string                    `json:"schedule"`
	PeriodEnd       time.Time                 `json:"period_end"`
}

type RecurringConfirmation struct {
	ConfirmationTerms
	OrderReference string    `json:"order_reference"`
	AcceptedAt     time.Time `json:"accepted_at"`
}

// DecodeConfirmation decodes and validates an NMI recurring confirmation
// operation payload.
func DecodeConfirmation(in gen.BillingAction) (RecurringConfirmation, error) {
	var p RecurringConfirmation
	if err := json.Unmarshal(in.Payload, &p); err != nil {
		return p, err
	}
	if in.IntentType != TypeNMIRecurringConfirmation || in.SubscriptionID == nil || *in.SubscriptionID != p.SubscriptionID || in.PspID == nil || *in.PspID != p.Instrument.PSPID || in.Rail != p.Rail || p.OrderReference == "" || p.AcceptedAt.IsZero() || p.PeriodEnd.IsZero() {
		return p, errors.New("invalid recurring confirmation binding")
	}
	return p, nil
}

// EnqueueNMIRecurringConfirmation admits only an explicit confirmation of the
// effective current card. A nil result leaves ordinary method selection with
// its existing owner.
func EnqueueNMIRecurringConfirmation(ctx context.Context, database *db.DB, clock clockwork.Clock, subID, customer uuid.UUID, requested *uuid.UUID) (*gen.BillingAction, error) {
	var accepted *gen.BillingAction
	now := timeutil.FirstClock(clock).Now()
	err := database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := database.NewWithPgxTx(tx)
		sub, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, subID)
		if err != nil {
			return err
		}
		if customer == uuid.Nil || sub.CustomerID != customer {
			return pgx.ErrNoRows
		}
		p, eligible, err := ConfirmationSnapshot(ctx, d, sub)
		if err != nil || !eligible {
			return err
		}
		// null is a change to following the default, not explicit same-card consent.
		if requested == nil || *requested != p.PaymentMethodID {
			return nil
		}
		raw, err := json.Marshal(p)
		if err != nil {
			return err
		}
		episode := uuid.NewSHA1(sub.MerchantID, raw).String()
		key := TypeNMIRecurringConfirmation + ":" + episode
		store := NewStore(d)
		prior, err := store.GetByIdempotencyKey(ctx, key)
		if err == nil {
			accepted = &prior
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err := subscriptions.RefuseOwnedRebillTerms(ctx, d, sub); err != nil {
			return err
		}
		row, err := store.Enqueue(ctx, EnqueueParams{
			MerchantID: sub.MerchantID, Provider: string(sub.Rail), IntentType: TypeNMIRecurringConfirmation,
			SubscriptionID: &sub.ID, PspID: sub.PspID,
			Payload: RecurringConfirmation{p, "pmr-" + episode, now}, IdempotencyKey: key,
			NextAttemptAt: now, Origin: OriginUser, OriginReason: "customer confirmed current card for recurring recovery", Actor: customer.String(), Inline: true,
		})
		if err == nil {
			accepted = &row
		}
		return err
	})
	return accepted, err
}

// ConfirmationSnapshot excludes revoked/reconsent agreements and unrelated
// holds. It is read while holding the subscription and card locks.
func ConfirmationSnapshot(ctx context.Context, d *db.DB, sub *models.Subscription) (ConfirmationTerms, bool, error) {
	var p ConfirmationTerms
	if sub.CollectionPolicy != models.CollectionPolicyNMISchedule || !rails.IsNMI(sub.Rail) || sub.Status != models.StatusPastDue || sub.CanceledAt != nil || sub.CurrentPeriodEndsAt == nil || sub.RailSubscriptionID == "" {
		return p, false, nil
	}
	c, hasCase, err := subscriptions.LockCase(ctx, d, sub)
	if err != nil {
		return p, false, err
	}
	if collection.DeriveDunningState(sub.Status, sub.CollectionPolicy, c, hasCase) != models.DunningStateAwaitingMethod {
		return p, false, nil
	}
	methodID, err := subscriptions.PaymentMethodOf(ctx, d.Gen(ctx), sub)
	if err != nil || methodID == nil {
		return p, false, err
	}
	method, err := d.Gen(ctx).GetPaymentMethodForShare(ctx, gen.GetPaymentMethodForShareParams{MerchantID: sub.MerchantID, ID: *methodID})
	if err != nil {
		return p, false, err
	}
	if method.CustomerID != sub.CustomerID || method.Custodian != models.CustodianNMI || !payments.Chargeable(method) || method.Rail != string(sub.Rail) {
		return p, false, nil
	}
	if err := payments.MayCharge(ctx, d.Gen(ctx), method, sub.PspID); errors.Is(err, payments.ErrPSPCannotCharge) {
		return p, false, nil
	} else if err != nil {
		return p, false, err
	}
	instrument := payments.FreezeInstrument(method, sub.PspID)
	if instrument.RailCustomerRef == "" {
		return p, false, nil
	}
	agreement, err := d.Gen(ctx).GetLiveRecurringMandateForShare(ctx, gen.GetLiveRecurringMandateForShareParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		existed, err := d.Gen(ctx).HasSubscriptionMandate(ctx, gen.HasSubscriptionMandateParams{MerchantID: sub.MerchantID, CustomerID: sub.CustomerID, SubscriptionID: sub.ID})
		if err != nil || existed {
			return p, false, err
		}
	case err != nil:
		return p, false, err
	default:
		if agreement.Status != payments.MandateStatusActive || agreement.CustomerID != sub.CustomerID || agreement.PaymentMethodID == nil || *agreement.PaymentMethodID != method.ID || agreement.PspID != sub.PspID || agreement.InitialTransactionID != nil {
			return p, false, nil
		}
		p.MandateID = agreement.ID
	}
	p.SubscriptionID, p.CustomerID, p.PaymentMethodID, p.CardVersion = sub.ID, sub.CustomerID, method.ID, method.Version
	p.FollowsDefault = subscriptions.FollowsDefault(sub)
	p.Instrument, p.Rail, p.Schedule, p.PeriodEnd = instrument, string(sub.Rail), sub.RailSubscriptionID, sub.CurrentPeriodEndsAt.UTC()
	return p, true, nil
}
