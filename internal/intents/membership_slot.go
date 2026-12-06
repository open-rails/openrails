package intents

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/ownership"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// MembershipSlot is the one membership a customer holds of a product or of
// its tier group, as a purchase asks for it. Callers hold the customer lock.
type MembershipSlot struct {
	MerchantID, CustomerID, ProductID uuid.UUID
	At                                time.Time
	// Changes is the membership a change replaces; it holds the slot the
	// change takes over.
	Changes *uuid.UUID
}

// Refuse refuses a new membership while the slot is held: by a live
// subscription or a canceled one its provider may still bill, by a canceled
// one paid through At, by access the customer owns, by an enrollment
// awaiting its first payment, or by another purchase whose payment is in
// progress.
func (s MembershipSlot) Refuse(ctx context.Context, q *gen.Queries) error {
	held, err := q.GetConflictingInitialEnrollmentSubscription(ctx, gen.GetConflictingInitialEnrollmentSubscriptionParams{MerchantID: s.MerchantID, CustomerID: s.CustomerID, ProductID: s.ProductID})
	switch {
	case err == nil && (s.Changes == nil || held.ID != *s.Changes):
		if held.Status == string(models.StatusCanceled) || (held.CancelAtPeriodEnd && held.DeletionScheduledAt != nil) {
			return apperr.Conflictf("the customer's canceled subscription for this product or tier group may still bill at its provider until its stop is confirmed; resume it, or retry once the stop completes")
		}
		if held.CancelAtPeriodEnd && held.CurrentPeriodEndsAt != nil && held.CurrentPeriodEndsAt.After(s.At) {
			sub, err := models.SubscriptionFromGen(held)
			if err != nil {
				return err
			}
			return subscriptions.PaidRunwayRefusal(sub, s.At)
		}
		return apperr.Conflictf("customer already has a subscription for this product or tier group")
	case err != nil && !errors.Is(err, pgx.ErrNoRows):
		return err
	}
	if s.Changes == nil {
		runway, err := q.GetPaidRunwaySubscription(ctx, gen.GetPaidRunwaySubscriptionParams{MerchantID: s.MerchantID, CustomerID: s.CustomerID, ProductID: s.ProductID, Now: s.At})
		if err == nil {
			sub, err := models.SubscriptionFromGen(runway)
			if err != nil {
				return err
			}
			return subscriptions.PaidRunwayRefusal(sub, s.At)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
	}
	reason, err := s.Pending(ctx, q)
	if err != nil {
		return err
	}
	if reason != "" {
		return apperr.Conflictf("%s", reason)
	}
	product, err := q.GetProductByID(ctx, gen.GetProductByIDParams{MerchantID: s.MerchantID, ID: s.ProductID})
	if err != nil {
		return err
	}
	line := ownership.Line{Product: product.ID, TierGroup: product.TierGroup, Key: ownership.Key(product.ID, product.TierGroup)}
	holders, err := ownership.Holders(ctx, q, s.MerchantID, s.CustomerID, []ownership.Line{line}, uuid.Nil, s.At)
	if err != nil {
		return err
	}
	for _, h := range holders {
		switch h.HolderType {
		case "product_access":
			return apperr.Conflictf("the customer already owns this product or another of its tier group")
		case "checkout_session", "invoice":
			return apperr.Conflictf("another purchase of this product or tier group by the customer is being paid; retry once it settles")
		}
	}
	return nil
}

// Pending names another purchase of the slot awaiting its first payment: an
// unresolved enrollment. It is "" when there is none.
func (s MembershipSlot) Pending(ctx context.Context, q *gen.Queries) (string, error) {
	_, err := q.GetConflictingInitialEnrollmentOperation(ctx, gen.GetConflictingInitialEnrollmentOperationParams{MerchantID: s.MerchantID, CustomerID: s.CustomerID, ProductID: s.ProductID})
	if err == nil {
		return "another enrollment of this product or tier group is unresolved", nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	return "", nil
}
