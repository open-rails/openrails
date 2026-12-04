package intents

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/internal/db"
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

func DeletedMethodActorMatches(in gen.BillingProviderIntent, customer uuid.UUID) bool {
	return deletedMethodActorMatches(in, customer)
}

func PaymentMethodDeleteAuthority(ctx context.Context, customer uuid.UUID) (Origin, string) {
	return paymentMethodDeleteAuthority(ctx, customer)
}

func MethodDeleteRevivable(in gen.BillingProviderIntent) bool {
	return revivable(in)
}

func SameCustodianDeletionTarget(row gen.BillingPaymentMethod, pm *models.PaymentMethod) bool {
	return row.ID == pm.ID && row.CustomerID == pm.CustomerID && row.PspID == nil && pm.PspID == nil &&
		row.Custodian == pm.Custodian && row.CustodianID == pm.CustodianID &&
		models.DerefStr(row.RailMethodRef) == pm.RailMethodRef && models.DerefStr(row.RailCustomerRef) == pm.RailCustomerRef
}

func deletionMethodUnused(ctx context.Context, q *gen.Queries, mid, id uuid.UUID, accepted int64) error {
	return CheckDeletionMethodUnused(ctx, q, mid, id, accepted)
}

func CheckDeletionMethodUnused(ctx context.Context, q *gen.Queries, mid, id uuid.UUID, accepted int64) error {
	paid, err := q.ListSubscriptionsPaidByMethods(ctx, gen.ListSubscriptionsPaidByMethodsParams{MerchantID: mid, PaymentMethodIds: []uuid.UUID{id}})
	if err != nil {
		return err
	}
	for _, row := range paid {
		if status := models.SubscriptionStatus(row.BillingSubscription.Status); status.Live() || status == models.StatusPending {
			return payments.ErrPaymentMethodInUse
		}
	}
	n, err := q.CountUnresolvedOperationsNamingPaymentMethod(ctx, gen.CountUnresolvedOperationsNamingPaymentMethodParams{MerchantID: mid, PaymentMethodID: id})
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
	return nil
}

func MethodRemovalMatchesCard(in gen.BillingProviderIntent, card gen.BillingPaymentMethod) bool {
	return removalOf(in, card)
}

func MarkMethodRemovalPending(ctx context.Context, q *gen.Queries, merchantID, methodID uuid.UUID, now time.Time) error {
	return removalEnds(ctx, q, merchantID, methodID, now)
}

func MarkMethodRemovalErased(ctx context.Context, q *gen.Queries, merchantID, methodID uuid.UUID, now time.Time) error {
	return removalErased(ctx, q, merchantID, methodID, now)
}

func StartProtectedEffect(ctx context.Context, database *db.DB, in gen.BillingProviderIntent, clock clockwork.Clock) (context.Context, error) {
	return startProtectedEffect(ctx, database, in, clock)
}

func ParkedBeforeEffect(reason string) Outcome {
	return parkedBeforeEffect(reason)
}

func FinishIntentActionTx(ctx context.Context, tx pgx.Tx, in gen.BillingProviderIntent, outcome destructive.Outcome) error {
	return finishIntentActionTx(ctx, tx, in, outcome)
}
