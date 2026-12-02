package subscriptions

import (
	"context"

	"github.com/open-rails/openrails/billing"
	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/shared/normalize"
)

// renewalAmountDue is what a failed renewal of sub asked of the member, for
// its notices: the accepted engine terms, else its price for its seats; nil
// when unknown.
func renewalAmountDue(ctx context.Context, prices *catalog.PriceService, sub *models.Subscription, failure *FailMembershipParams) (*int64, catalogwire.Currency) {
	if p := failure.Prepared; p != nil {
		amount := p.Amount
		return &amount, catalogwire.Currency(p.Currency)
	}
	price := sub.Price
	if price == nil || price.ID != sub.PriceID {
		var err error
		if price, err = prices.GetByID(ctx, sub.PriceID); err != nil {
			return nil, ""
		}
	}
	amount, err := SeatAmount(price.Amount, sub.Quantity)
	if err != nil {
		return nil, ""
	}
	return &amount, catalogwire.Currency(price.Currency)
}

// UnpaidEndOptions are the notice options of sub's end for failure to pay
// that no decline of its own ended (a renewal unpaid past the resume
// cutoff): the reason, and the renewal it did not pay.
func UnpaidEndOptions(ctx context.Context, d *db.DB, sub *models.Subscription) EffectOptions {
	amount, currency := renewalAmountDue(ctx, catalog.NewPriceService(d), sub, &FailMembershipParams{})
	return EffectOptions{EndedReason: PremiumEndReasonExpired, Notice: billing.NotificationData{AmountDue: amount, Currency: currency}}
}

// retriesLeft is how many more times sub's renewal is retried while it is in
// dunning on OpenRails' schedule; nil otherwise.
func retriesLeft(ctx context.Context, d *db.DB, sub *models.Subscription) (*int, error) {
	if !inDunningStatus(sub.Status) {
		return nil, nil
	}
	view, err := dunningOf(ctx, d, sub, sub.Price)
	if err != nil {
		return nil, err
	}
	return view.RetriesLeft, nil
}

// subscriptionFailureNotice describes the committed collection decision. It
// never derives a retry promise from a decline code alone.
func subscriptionFailureNotice(sub *models.Subscription, failure *FailMembershipParams, held bool) billing.NotificationData {
	data := billing.NotificationData{
		SubscriptionID: billing.SubscriptionID(sub.ID), ProductID: billing.ProductID(sub.ProductID),
		FailureCode: normalize.FromPtr(failure.FailureCode), FailureReason: normalize.FromPtr(failure.FailureReason),
		DeclineOutcome: failure.Decline.String(), Rail: billing.Rail(sub.Rail), RailSubscriptionID: sub.RailSubscriptionID,
		RetryStatus: billing.NotificationRetryUnknown, RecoveryAction: billing.NotificationRecoveryContactSupport,
	}
	if data.FailureReason == "" && data.FailureCode != "" {
		data.FailureReason = decline.ReasonFor(string(sub.Rail), data.FailureCode)
	}
	switch {
	case held:
		// The engine cannot confirm whether collection should stop or resume.
	case sub.Status == models.StatusCanceled:
		data.RetryStatus, data.RecoveryAction = billing.NotificationRetryStopped, billing.NotificationRecoveryResubscribe
	case sub.Status == models.StatusAwaitingMethod:
		data.RetryStatus, data.RecoveryAction = billing.NotificationRetryPaymentMethodRequired, billing.NotificationRecoveryUpdatePaymentMethod
	case sub.NextRetryAt != nil:
		next := sub.NextRetryAt.UTC()
		data.NextAttemptAt = &next
		data.RetryStatus, data.RecoveryAction = billing.NotificationRetryScheduled, billing.NotificationRecoveryUpdatePaymentMethod
	}
	return data
}
