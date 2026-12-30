package entitlements

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/servicelog"
)

type RefundAccessPolicy struct {
	WaitForCredit bool
	// ConfirmedCash is set when a provider read verifies a full refund before
	// the individual refund receipts reach the payment ledger.
	ConfirmedCash bool
}

// RevokeRefundedPaymentAccess records the payment's refund-revocation decision
// (which derived subscription & grace reads honor directly), ends any purchase
// product_access rows and paid invoice service lines funded by the payment, and
// notifies when revoking closed a customer's last live access to a product.
// The default rule waits for any prepaid share to be returned. Cancellation
// is a separate decision.
func (s *EntitlementService) RevokeRefundedPaymentAccess(ctx context.Context, paymentID uuid.UUID, rule RefundAccessPolicy) error {
	now := s.now().UTC()
	return s.db.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		mid, err := merchant.Require(ctx)
		if err != nil {
			return err
		}
		payment, err := q.GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: mid.UUID(), ID: paymentID})
		if err != nil {
			return err
		}

		if err := lockOwner(ctx, q, mid.UUID(), payment.CustomerID); err != nil {
			return err
		}
		if _, err := q.LockPaymentSubscriptions(ctx, gen.LockPaymentSubscriptionsParams{MerchantID: mid.UUID(), PaymentID: paymentID}); err != nil {
			return err
		}
		if _, err := q.LockPaymentForRefund(ctx, gen.LockPaymentForRefundParams{MerchantID: mid.UUID(), PaymentID: paymentID}); err != nil {
			return err
		}
		if rule.WaitForCredit && payment.InvoiceID != nil {
			invoice, err := q.GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: mid.UUID(), ID: *payment.InvoiceID})
			if err != nil {
				return err
			}
			if invoice.PaymentID != nil && *invoice.PaymentID == paymentID && invoice.CreditedAmount > 0 &&
				(invoice.Origin == string(billing.InvoiceOriginCheckout) || invoice.Origin == string(billing.InvoiceOriginSubscription)) {
				lines, err := q.ListInvoiceLines(ctx, gen.ListInvoiceLinesParams{MerchantID: mid.UUID(), InvoiceIds: []uuid.UUID{invoice.ID}})
				if err != nil {
					return err
				}
				captured, err := q.ListInvoiceRefundablePayments(ctx, gen.ListInvoiceRefundablePaymentsParams{MerchantID: mid.UUID(), InvoiceID: invoice.ID})
				if err != nil {
					return err
				}
				if models.IsMixedMembershipPeriod(invoice, lines, captured) {
					if !rule.ConfirmedCash {
						refunds, err := q.ListReversalsForPayment(ctx, gen.ListReversalsForPaymentParams{MerchantID: mid.UUID(), RefundedPaymentID: &paymentID})
						if err != nil {
							return err
						}
						var settledCash int64
						for _, refund := range refunds {
							if models.DerefStr(refund.ReversalKind) == string(billing.PaymentRefund) && models.DerefStr(refund.Status) == string(billing.PaymentSucceeded) {
								settledCash -= refund.Amount
							}
						}
						if settledCash < payment.Amount {
							return nil
						}
					}
					returns, err := q.ListPrepaidCreditReturns(ctx, gen.ListPrepaidCreditReturnsParams{MerchantID: mid.UUID(), InvoiceID: invoice.ID})
					if err != nil {
						return err
					}
					remaining := invoice.CreditedAmount
					for _, credit := range returns {
						remaining -= credit.Amount
					}
					if remaining > 0 {
						return q.DeferRefundAccessUntilCreditReturn(ctx, gen.DeferRefundAccessUntilCreditReturnParams{MerchantID: mid.UUID(), PaymentID: paymentID})
					}
				}
			}
		}
		review, err := q.RefundAccessNeedsReview(ctx, gen.RefundAccessNeedsReviewParams{MerchantID: mid.UUID(), PaymentID: paymentID})
		if err != nil {
			return err
		}
		if review {
			evidence, err := json.Marshal(struct {
				PaymentID  billing.PaymentID  `json:"payment_id"`
				CustomerID billing.CustomerID `json:"customer_id"`
				Reason     string             `json:"reason"`
			}{billing.PaymentID(paymentID), billing.CustomerID(payment.CustomerID), "payment access was combined or cannot be matched to its accepted period"})
			if err != nil {
				return err
			}
			action := "Refund recorded. Review this payment's access after the seat or plan change; unrelated paid access and renewal were preserved."
			_, err = incidents.Raise(ctx, q, incidents.Incident{Merchant: mid.UUID(), Type: incidents.AccessRefunded, Action: action, Evidence: evidence},
				incidents.Item{Key: billing.PaymentID(paymentID).String(), Body: evidence})
			return err
		}

		vacated, err := q.ListLiveFiniteProductAccessByPayment(ctx, gen.ListLiveFiniteProductAccessByPaymentParams{
			MerchantID: mid.UUID(), PaymentID: paymentID, At: now,
		})
		if err != nil {
			return err
		}
		if err := lockVacatedTimelines(ctx, tx, vacated); err != nil {
			return err
		}
		if err := q.MarkPaymentAccessRevoked(ctx, gen.MarkPaymentAccessRevokedParams{
			MerchantID: mid.UUID(), PaymentID: paymentID, AccessRevokedAt: now,
		}); err != nil {
			return err
		}
		removed, err := q.RetractFutureProductAccessByPayment(ctx, gen.RetractFutureProductAccessByPaymentParams{
			MerchantID: mid.UUID(), PaymentID: paymentID, Now: now, EndsAt: now,
		})
		if err != nil {
			return err
		}
		revoked, err := q.RevokeActiveProductAccessByPayment(ctx, gen.RevokeActiveProductAccessByPaymentParams{
			MerchantID: mid.UUID(), PaymentID: paymentID, EndsAt: now, Now: now, RevokeReason: string(models.AccessRevokeRefund),
		})
		if err != nil {
			return err
		}
		changed := append(removed, revoked...)
		if err := servicelog.EndAccess(ctx, q, mid.UUID(), changed); err != nil {
			return err
		}
		if err := servicelog.EndPaymentLines(ctx, q, mid.UUID(), paymentID, now); err != nil {
			return err
		}
		if err := pullBackVacatedGrants(ctx, NewAccess(q, mid.UUID(), func() time.Time { return now }), vacated, changed, now); err != nil {
			return err
		}
		if s.onAccessEnded == nil {
			return nil
		}
		policy, err := LoadDunningAccessPolicy(ctx, s.db)
		if err != nil {
			return err
		}
		affected, err := q.ListPaymentAffectedProducts(ctx, gen.ListPaymentAffectedProductsParams{
			MerchantID: mid.UUID(), PaymentID: paymentID,
		})
		if err != nil {
			return err
		}
		txDB := s.db.NewWithPgxTx(tx)
		for _, item := range affected {
			live, err := q.HasLiveProductAccess(ctx, gen.HasLiveProductAccessParams{
				MerchantID:           mid.UUID(),
				CustomerID:           payment.CustomerID,
				ProductID:            item.ProductID,
				AtTime:               now,
				SuspendDuringDunning: policy.SuspendDuringDunning,
				SuspendWhenHeld:      policy.SuspendWhenHeld,
			})
			if err != nil || live {
				if err != nil {
					return err
				}
				continue
			}
			var subID billing.SubscriptionID
			if item.SubscriptionID != nil {
				subID = billing.SubscriptionID(*item.SubscriptionID)
			}
			if err := s.onAccessEnded(ctx, txDB, payment.CustomerID, billing.ProductID(item.ProductID), subID, now, now, models.AccessRevokeRefund); err != nil {
				return err
			}
		}
		return nil
	})
}
