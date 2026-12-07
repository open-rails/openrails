package paymentpage

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
)

// AttachCheckout attaches a capability in the session's creation transaction.
// A customer's retry rotates its embedded secret. A merchant retry may recover
// the original secret for as long as the session is payable.
func AttachCheckout(ctx context.Context, q *gen.Queries, origin string, session gen.BillingCheckoutSession, c PayURL, replay bool, now time.Time) (string, error) {
	if session.Status != string(billing.CheckoutSessionOpen) || !session.ExpiresAt.After(now) ||
		session.PaymentStatus == string(billing.PaymentIntentProcessing) {
		return "", nil
	}
	id := billing.CheckoutSessionID(session.ID)
	isMerchant := session.Origin == string(billing.CheckoutSessionOriginMerchant)
	if isMerchant && replay {
		secret, err := replaySecret(ctx, q, gen.GetIdempotencyKeyParams{
			MerchantID: session.MerchantID, Operation: "checkout_pay_url_creation", IdempotencyKey: session.ID.String(),
		}, session.PayUrlSecretHash, now)
		if secret == "" || err != nil {
			return "", err
		}
		return documentURL(origin, id.String(), secret), nil
	}
	secret, hash, err := NewSecret()
	if err != nil {
		return "", err
	}
	n, err := q.SetCheckoutPayURL(ctx, gen.SetCheckoutPayURLParams{
		MerchantID: session.MerchantID, ID: session.ID, CustomerID: session.CustomerID,
		SecretHash: hash, SuccessUrl: c.SuccessURL, CancelUrl: c.CancelURL,
		SavedPaymentMethods: c.SavedPaymentMethods, Embedded: c.Embedded, Now: now,
	})
	if err != nil || n != 1 {
		return "", err
	}
	if isMerchant {
		if err := q.SaveCheckoutPayURLReceipt(ctx, gen.SaveCheckoutPayURLReceiptParams{
			MerchantID: session.MerchantID, CheckoutSessionID: session.ID, Secret: secret, Now: now, ExpiresAt: session.ExpiresAt,
		}); err != nil {
			return "", err
		}
	}
	return documentURL(origin, id.String(), secret), nil
}

func (s *Store) resolveCheckout(ctx context.Context, mid billing.MerchantID, hash []byte, now time.Time) (PayURL, error) {
	row, err := s.db.Gen(ctx).GetCheckoutPayURL(ctx, gen.GetCheckoutPayURLParams{MerchantID: mid.UUID(), SecretHash: hash})
	if errors.Is(err, pgx.ErrNoRows) {
		return PayURL{}, ErrNotFound
	}
	if err != nil {
		return PayURL{}, err
	}
	if row.SavedPaymentMethods == nil || row.Embedded == nil {
		return PayURL{}, ErrNotFound
	}
	var custID billing.CustomerID
	if row.CustomerID != nil {
		custID = billing.CustomerID(*row.CustomerID)
	}
	return checkExpiry(PayURL{
		MerchantID: mid, CheckoutSessionID: billing.CheckoutSessionID(row.ID), CustomerID: custID,
		Embedded: *row.Embedded, ExpiresAt: row.ExpiresAt, SuccessURL: row.SuccessUrl, CancelURL: row.CancelUrl,
		SavedPaymentMethods: *row.SavedPaymentMethods,
	}, now)
}
