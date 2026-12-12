package intents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// InitialMembershipOperationID computes the deterministic UUIDv5 operation
// identity for one initial-membership or engine-change charge across copies of
// the same billing book. A restored copy replaying the same request derives the
// same operation ID and Stripe idempotency key, while a new attempt after a
// terminal decline uses a new key and derives a distinct ID.
func InitialMembershipOperationID(merchantID, pspID, customerID uuid.UUID, idempotencyKey string) uuid.UUID {
	key := fmt.Sprintf("openrails:initial-membership:v1:%s:%s:%s:%s", merchantID, pspID, customerID, strings.TrimSpace(idempotencyKey))
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(key))
}

func (s *Store) enqueueInitialMembership(ctx context.Context, p EnqueueParams) (gen.BillingAction, error) {
	var row gen.BillingAction
	mid, err := merchant.Require(ctx)
	if err != nil || mid.UUID() != p.MerchantID {
		return row, errors.New("initial enrollment merchant does not match context")
	}
	raw, err := json.Marshal(p.Payload)
	if err != nil {
		return row, err
	}
	target := p.PspID
	if target == uuid.Nil {
		target, err = db.RequirePSPID(ctx)
		if err != nil {
			return row, err
		}
	}
	// Read only the requested lock coordinates here. Full canonical validation
	// runs against the real inserted/existing row before this transaction commits.
	var terms subscriptions.InitialMembershipPayload
	if err := json.Unmarshal(raw, &terms); err != nil {
		return row, err
	}
	customer, err := uuid.Parse(terms.Terms.CustomerID.String())
	if err != nil || customer == uuid.Nil || p.PriceID == nil || *p.PriceID != terms.Terms.PriceID || terms.Instrument.PSPID != target {
		return row, errors.New("initial enrollment admission coordinates contradict requested enrollment")
	}
	err = s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := s.db.NewWithPgxTx(tx)
		if _, err := d.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: p.MerchantID, ID: customer}); err != nil {
			return err
		}
		store := s.withTxDB(d)
		previous, err := store.GetByIdempotencyKey(ctx, p.IdempotencyKey)
		if err == nil {
			accepted, err := subscriptions.DecodeInitialMembershipPayload(previous)
			if err != nil {
				return err
			}
			if accepted.Terms.CustomerID.String() != terms.Terms.CustomerID.String() || accepted.Terms.PriceID != terms.Terms.PriceID || accepted.RequestFingerprint != terms.RequestFingerprint || accepted.Terms.PaymentMethodID != terms.Terms.PaymentMethodID || accepted.Instrument.PSPID != terms.Instrument.PSPID {
				return apperr.Conflictf("purchase key belongs to another accepted enrollment")
			}
			row = previous
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		// An upgrade replaces, and a seat increase changes, exactly one live
		// membership of its tier group; the partial unique index admits no
		// second one, so that row is the only conflict it may name.
		changed, change := terms.Terms.Changed()
		if change {
			if p.SubscriptionID == nil || *p.SubscriptionID != changed {
				return errors.New("engine change must name the membership it changes")
			}
			lock := subscriptions.LockReplacedMembership
			if terms.Terms.ItemChange != nil {
				lock = subscriptions.LockItemMutationSubscription
			} else if !terms.Upgrade() {
				lock = subscriptions.LockSeatMembership
			}
			if _, err := lock(ctx, d, terms.Terms, models.Rail(p.Provider), true); err != nil {
				return err
			}
			if _, err := d.Gen(ctx).GetUnresolvedSubscriptionInitialMembership(ctx, gen.GetUnresolvedSubscriptionInitialMembershipParams{
				MerchantID:     p.MerchantID,
				SubscriptionID: changed,
			}); err == nil {
				return apperr.New(http.StatusConflict, billing.CodeSubscriptionChangeInFlight, "another change is already in flight for this subscription")
			} else if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		if mut := terms.Terms.ItemChange; mut != nil {
			if mut.Action == subscriptions.ItemMutationAdd {
				liveItems, err := d.Gen(ctx).ListLiveSubscriptionItems(ctx, gen.ListLiveSubscriptionItemsParams{
					MerchantID:     p.MerchantID,
					SubscriptionID: changed,
				})
				if err != nil {
					return err
				}
				if len(liveItems) >= billing.MaxSubscriptionItems {
					return subscriptions.ErrSubscriptionItemLimitExceeded
				}
			}
			if err := subscriptions.RecheckItemTaxProfile(ctx, d.Gen(ctx), p.MerchantID, changed, customer, mut); err != nil {
				return err
			}
			var excludeItem *uuid.UUID
			if mut.Action == subscriptions.ItemMutationUpdate {
				id := mut.ItemID
				excludeItem = &id
			}
			conflict, err := d.Gen(ctx).HasCustomerLiveSubscriptionItemConflict(ctx, gen.HasCustomerLiveSubscriptionItemConflictParams{
				MerchantID:    p.MerchantID,
				CustomerID:    customer,
				ExcludeItemID: excludeItem,
				ProductID:     terms.Terms.ProductID,
				TierGroup:     mut.TierGroup,
			})
			if err != nil {
				return err
			}
			if conflict {
				return apperr.New(http.StatusConflict, billing.CodeAlreadyOwned, "customer already holds this product or another product in its tier group")
			}
			sameProductUpdate := mut.Action == subscriptions.ItemMutationUpdate && mut.FromProductID != nil && *mut.FromProductID == terms.Terms.ProductID
			if !sameProductUpdate {
				slot := MembershipSlot{MerchantID: p.MerchantID, CustomerID: customer, ProductID: terms.Terms.ProductID, At: terms.Terms.AcceptedAt}
				if err := slot.Refuse(ctx, d.Gen(ctx)); err != nil {
					return err
				}
			}
		} else {
			if !change {
				product, err := d.Gen(ctx).GetProductByID(ctx, gen.GetProductByIDParams{MerchantID: p.MerchantID, ID: terms.Terms.ProductID})
				if err != nil {
					return err
				}
				conflict, err := d.Gen(ctx).HasCustomerLiveSubscriptionItemConflict(ctx, gen.HasCustomerLiveSubscriptionItemConflictParams{
					MerchantID: p.MerchantID,
					CustomerID: customer,
					ProductID:  terms.Terms.ProductID,
					TierGroup:  product.TierGroup,
				})
				if err != nil {
					return err
				}
				if conflict {
					return apperr.New(http.StatusConflict, billing.CodeAlreadyOwned, "customer already holds this product or another product in its tier group")
				}
			}
			slot := MembershipSlot{MerchantID: p.MerchantID, CustomerID: customer, ProductID: terms.Terms.ProductID, At: terms.Terms.AcceptedAt}
			if change {
				slot.Changes = &changed
			}
			if err := slot.Refuse(ctx, d.Gen(ctx)); err != nil {
				return err
			}
		}
		method, err := d.Gen(ctx).GetPaymentMethodForShare(ctx, gen.GetPaymentMethodForShareParams{MerchantID: p.MerchantID, ID: terms.Terms.PaymentMethodID})
		if err != nil {
			return err
		}
		if method.CustomerID != customer || method.Rail != p.Provider || !payments.Chargeable(method) {
			return apperr.Conflictf("initial enrollment instrument changed before admission")
		}
		if err := terms.Instrument.Matches(method); err != nil {
			return err
		}
		if err := payments.RecheckMandate(ctx, d.Gen(ctx), p.MerchantID, terms.Instrument.Mandate); err != nil {
			return err
		}
		if terms.Terms.CollectionPolicy == models.CollectionPolicyEngine {
			if err := payments.RecheckCustodianBinding(ctx, nil, d.Gen(ctx), payments.CustodyOf(d), method, terms.Instrument.PSPID, "", terms.CustodianBinding); err != nil {
				return err
			}
		}
		p.operationID = InitialMembershipOperationID(p.MerchantID, target, customer, p.IdempotencyKey)
		row, err = store.enqueue(ctx, p)
		if err != nil {
			return err
		}
		accepted, err := subscriptions.DecodeInitialMembershipPayload(row)
		if err != nil {
			return err
		}
		if accepted.Terms.CustomerID.String() != terms.Terms.CustomerID.String() || accepted.Terms.PriceID != terms.Terms.PriceID || accepted.RequestFingerprint != terms.RequestFingerprint || accepted.Terms.PaymentMethodID != terms.Terms.PaymentMethodID || accepted.Instrument.PSPID != terms.Instrument.PSPID {
			return apperr.Conflictf("purchase key belongs to another accepted enrollment")
		}
		return nil
	})
	return row, err
}
