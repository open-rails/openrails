package intents

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/modules/payments"
)

// Helpers exported for concrete custodian MethodDeleteAdapter implementations
// under internal/custodians/*.

func MethodDeleteKeyMatches(key string, id uuid.UUID) bool {
	return methodDeleteKeyMatches(key, id)
}

func DeletedMethodActorMatches(in gen.BillingAction, customer uuid.UUID) bool {
	return deletedMethodActorMatches(in, customer)
}

func PaymentMethodDeleteAuthorityFor(ctx context.Context, req payments.EraseRequest) (Origin, string, string) {
	switch req.By {
	case payments.ErasureByRetention:
		return OriginSystem, "openrails:automation|" + destructive.RetentionSource, "card retention erasure: " + string(req.Reason)
	case payments.ErasureByPurge:
		return OriginSystem, "openrails:automation|merchant_purge", "merchant purge card erasure"
	default:
		origin, actor := paymentMethodDeleteAuthority(ctx, req.PaymentMethod.CustomerID)
		return origin, actor, "user payment-method delete"
	}
}

func MethodDeleteRevivable(in gen.BillingAction) bool {
	return revivable(in)
}

func SameCustodianDeletionTarget(row gen.BillingPaymentMethod, pm *models.PaymentMethod) bool {
	return row.ID == pm.ID && row.CustomerID == pm.CustomerID && row.PspID == nil && pm.PspID == nil &&
		row.Custodian == pm.Custodian && row.CardVaultID == pm.CustodianID &&
		models.DerefStr(row.RailMethodRef) == pm.RailMethodRef && models.DerefStr(row.RailCustomerRef) == pm.RailCustomerRef
}

func deletionMethodUnused(ctx context.Context, q *gen.Queries, mid, id uuid.UUID, accepted int64, autonomous bool) error {
	return CheckDeletionMethodUnused(ctx, q, mid, id, accepted, autonomous)
}

func CheckDeletionMethodUnused(ctx context.Context, q *gen.Queries, mid, id uuid.UUID, accepted int64, autonomous bool) error {
	paid, err := q.ListSubscriptionsPaidByMethods(ctx, gen.ListSubscriptionsPaidByMethodsParams{MerchantID: mid, PaymentMethodIds: []uuid.UUID{id}})
	if err != nil {
		return err
	}
	for _, row := range paid {
		if row.BillingSubscription.CancelAtPeriodEnd {
			continue
		}
		if status := models.SubscriptionStatus(row.BillingSubscription.Status); status.Live() {
			return payments.ErrPaymentMethodInUse
		}
	}
	n, err := q.CountUnlinkedNMISchedulesBillingPaymentMethod(ctx, gen.CountUnlinkedNMISchedulesBillingPaymentMethodParams{MerchantID: mid, PaymentMethodID: id})
	if err != nil {
		return err
	}
	if n > 0 {
		return payments.ErrPaymentMethodInUse
	}
	n, err = q.CountUnresolvedProviderStopsForPaymentMethod(ctx, gen.CountUnresolvedProviderStopsForPaymentMethodParams{MerchantID: mid, PaymentMethodID: id})
	if err != nil {
		return err
	}
	if n > 0 {
		return payments.ErrPaymentMethodInUse
	}
	n, err = q.CountUnresolvedOperationsNamingPaymentMethod(ctx, gen.CountUnresolvedOperationsNamingPaymentMethodParams{MerchantID: mid, PaymentMethodID: id})
	if err != nil {
		return err
	}
	if n > accepted {
		return payments.ErrPaymentMethodInUse
	}
	n, err = q.CountInFlightChargeIntentsForPaymentMethod(ctx, gen.CountInFlightChargeIntentsForPaymentMethodParams{MerchantID: mid, PaymentMethodID: id})
	if err != nil {
		return err
	}
	if n > 0 {
		return payments.ErrPaymentMethodInUse
	}
	n, err = q.CountOpenPayablesForPaymentMethod(ctx, gen.CountOpenPayablesForPaymentMethodParams{MerchantID: mid, PaymentMethodID: id})
	if err != nil {
		return err
	}
	if n > 0 {
		return payments.ErrPaymentMethodInUse
	}
	n, err = q.CountUnresolvedRefundsForPaymentMethod(ctx, gen.CountUnresolvedRefundsForPaymentMethodParams{MerchantID: mid, PaymentMethodID: id})
	if err != nil {
		return err
	}
	if n > 0 {
		return payments.ErrPaymentMethodInUse
	}
	if autonomous {
		isDefault, err := q.IsCustomerDefaultPaymentMethod(ctx, gen.IsCustomerDefaultPaymentMethodParams{MerchantID: mid, PaymentMethodID: id})
		if err != nil {
			return err
		}
		if isDefault {
			return payments.ErrPaymentMethodInUse
		}
		n, err = q.CountLiveRecurringOrUnscheduledMandatesForPaymentMethod(ctx, gen.CountLiveRecurringOrUnscheduledMandatesForPaymentMethodParams{MerchantID: mid, PaymentMethodID: id})
		if err != nil {
			return err
		}
		if n > 0 {
			return payments.ErrPaymentMethodInUse
		}
	}
	return nil
}

func MethodRemovalMatchesCard(in gen.BillingAction, card gen.BillingPaymentMethod) bool {
	return removalOf(in, card)
}

func MarkMethodRemovalPending(ctx context.Context, q *gen.Queries, merchantID, methodID, operationID uuid.UUID, now time.Time) error {
	return removalEnds(ctx, q, merchantID, methodID, operationID, now)
}

func MarkMethodRemovalErased(ctx context.Context, q *gen.Queries, merchantID, methodID uuid.UUID, by payments.ErasureOrigin, reason payments.ErasureReason, now time.Time) error {
	return removalErased(ctx, q, merchantID, methodID, by, reason, now)
}

func FinishIntentActionTx(ctx context.Context, tx pgx.Tx, in gen.BillingAction, outcome destructive.Outcome) error {
	return finishIntentActionTx(ctx, tx, in, outcome)
}
