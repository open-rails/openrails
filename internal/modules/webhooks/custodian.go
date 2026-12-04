package webhooks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// CardGone is the card.missing subject of cards their vault reported it no
// longer holds.
const CardGone = "card_gone"

// DispatchSignatureVerified reports whether HTTP ingestion verified the
// webhook delivery signature before queueing dispatch.
func DispatchSignatureVerified(msg rails.WebhookDispatchMessage) bool {
	return dispatchSignatureVerified(msg)
}

// Now returns the dispatcher's current clock time.
func (d *WebhookDispatcher) Now() time.Time {
	return timeutil.FirstClock(d.Clock).Now()
}

// MarkCustodianCardsGone removes the cards a vault reports deleted or expired:
// the vault no longer holds the card, so nothing can charge it again. Each
// card's mandates end and the subscriptions it pays ask for another card; none
// is canceled, and a finding tells the merchant.
func (d *WebhookDispatcher) MarkCustodianCardsGone(ctx context.Context, merchantID, custodianID uuid.UUID, methodRef, eventType string, at time.Time) error {
	methods, err := d.DB.Gen(ctx).ListPaymentMethodsByCustodianRef(ctx, gen.ListPaymentMethodsByCustodianRefParams{
		MerchantID:    merchantID,
		CustodianID:   custodianID,
		RailMethodRef: methodRef,
	})
	if err != nil {
		return fmt.Errorf("find cards: %w", err)
	}
	life := d.SubscriptionLifecycleService
	if len(methods) > 0 && life == nil {
		return errors.New("card lifecycle: no lifecycle service wired")
	}
	action := "the card vault no longer holds this card; its customer is asked for another, and nothing was canceled"
	for _, id := range methods {
		err := d.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			txdb := d.DB.NewWithPgxTx(tx)
			applied, _, err := life.ApplyCardLifecycle(ctx, txdb, payments.CardEvent{
				MerchantID:      merchantID,
				PaymentMethodID: id,
				Source:          payments.SourceProviderRead,
				Advice:          payments.AdviceGone,
				At:              at,
			})
			if err != nil || applied.Change != payments.CardGone {
				return err
			}
			evidence, _ := json.Marshal(map[string]any{"payment_method_id": id, "custodian_id": custodianID, "event": eventType})
			_, err = incidents.Raise(ctx, txdb.Gen(ctx), incidents.Incident{
				Merchant: merchantID,
				Type:     incidents.CardMissing,
				Subject:  CardGone,
				Action:   action,
				Evidence: evidence,
			}, incidents.Item{Key: id.String(), Body: evidence})
			return err
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// RefreshCustodianCardMethods applies updated display/fingerprint facts from a
// custodian token read to every payment method referencing methodRef.
func (d *WebhookDispatcher) RefreshCustodianCardMethods(ctx context.Context, merchantID, custodianID uuid.UUID, methodRef string, card payments.Card, at time.Time) error {
	methods, err := d.DB.Gen(ctx).ListPaymentMethodsByCustodianRef(ctx, gen.ListPaymentMethodsByCustodianRefParams{
		MerchantID:    merchantID,
		CustodianID:   custodianID,
		RailMethodRef: methodRef,
	})
	if err != nil {
		return fmt.Errorf("find instruments: %w", err)
	}
	for _, id := range methods {
		if _, err := d.ApplyCardEvent(ctx, payments.CardEvent{
			MerchantID:      merchantID,
			PaymentMethodID: id,
			Source:          payments.SourceProviderRead,
			Card:            card,
			At:              at,
		}); err != nil {
			return err
		}
	}
	return nil
}

// FoldCustodianNetworkTokenStatus records a network token's status change as a
// card version on every payment method holding networkTokenID.
func (d *WebhookDispatcher) FoldCustodianNetworkTokenStatus(ctx context.Context, merchantID, custodianID uuid.UUID, networkTokenID, status string, at time.Time) error {
	methods, err := d.DB.Gen(ctx).ListPaymentMethodsByNetworkToken(ctx, gen.ListPaymentMethodsByNetworkTokenParams{
		MerchantID:     merchantID,
		CustodianID:    custodianID,
		NetworkTokenID: networkTokenID,
	})
	if err != nil {
		return fmt.Errorf("find instruments: %w", err)
	}
	for _, id := range methods {
		if _, err := d.ApplyCardEvent(ctx, payments.CardEvent{
			MerchantID:      merchantID,
			PaymentMethodID: id,
			Source:          payments.SourceNetworkToken,
			Card:            payments.Card{NetworkTokenStatus: status},
			At:              at,
		}); err != nil {
			return err
		}
	}
	return nil
}

// HasCustodianMethod reports whether a payment method row exists for methodRef
// under custodianID.
func (d *WebhookDispatcher) HasCustodianMethod(ctx context.Context, merchantID, custodianID uuid.UUID, methodRef string) (bool, error) {
	_, err := d.DB.Gen(ctx).GetPaymentMethodForCustodianToken(ctx, gen.GetPaymentMethodForCustodianTokenParams{
		MerchantID:    merchantID,
		CustodianID:   custodianID,
		RailMethodRef: methodRef,
	})
	if err == nil {
		return true, nil
	}
	if db.IsNotFound(err) {
		return false, nil
	}
	return false, err
}

// ApplyCardEvent applies one card event in its own transaction.
func (d *WebhookDispatcher) ApplyCardEvent(ctx context.Context, ev payments.CardEvent) (payments.CardLifecycle, error) {
	life := d.SubscriptionLifecycleService
	if life == nil {
		return payments.CardLifecycle{}, errors.New("card lifecycle: no lifecycle service wired")
	}
	var applied payments.CardLifecycle
	err := d.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		applied, _, err = life.ApplyCardLifecycle(ctx, d.DB.NewWithPgxTx(tx), ev)
		return err
	})
	return applied, err
}
