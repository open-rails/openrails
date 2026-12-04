package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// RecurringVerifier runs the NMI verification a card move needs when the
// card has no recurring lineage: a decline is the card's refusal.
func (rt *Runtime) RecurringVerifier(merchantID uuid.UUID, origin intents.Origin) subscriptions.RecurringVerifier {
	return func(ctx context.Context, psp uuid.UUID, method gen.BillingPaymentMethod, invoice string) (string, error) {
		if blocked, reason := intents.GateExecution(ctx, controls.View{DB: rt.DB}, merchantID, origin); blocked {
			return "", apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "the recurring verification cannot be sent: "+reason)
		}
		if err := payments.MayCharge(ctx, rt.DB.Gen(ctx), method, psp); err != nil {
			return "", err
		}
		var ref string
		var err error
		if desc, ok := custodians.DescriptorOf(method.Custodian); ok && !desc.Bound {
			if rt.CollectionResolver == nil {
				return "", errors.New("platform card verification is unavailable")
			}
			ref, err = rt.CollectionResolver.VerifyCustodianRecurring(ctx, method, psp, invoice)
		} else {
			vault, ok := rails.As[rails.CardVaultAdapter](rt.Rails, models.RailNMI)
			if !ok {
				return "", errors.New("resolve the card's NMI account: NMI rail adapter is not wired")
			}
			target := rails.PSPTarget{MerchantID: billing.MerchantID(merchantID), ID: psp, Rail: models.RailNMI}
			ref, err = vault.VerifyStoredCredential(ctx, target, models.DerefStr(method.RailCustomerRef), models.DerefStr(method.RailMethodRef), invoice, true)
			if errors.Is(err, rails.ErrAccountNotArmed) {
				return "", fmt.Errorf("resolve the card's NMI account: %w", err)
			}
		}
		var refusal *rails.CardRefusal
		if errors.As(err, &refusal) && refusal.HardDecline {
			return "", &payments.PaymentMethodError{Err: err, LocalizationID: refusal.Code, Rail: "nmi"}
		}
		return ref, err
	}
}
