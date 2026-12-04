package checkout

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// ErrPurchaseProcessing is returned when the provider write's outcome is not
// yet final (transport-ambiguous charge being verified, parked on an
// offline/misconfigured provider, or racing executor). The durable intent
// finishes the work out-of-band; the client may retry with the SAME
// idempotency key to observe the final result. It is never a decline.
var ErrPurchaseProcessing = errors.New("payment is processing; retry with the same idempotency key to check the result")

type NMISaleService struct {
	clock                    clockwork.Clock
	RailPaymentMethodService *payments.RailPaymentMethodService
	// RailsRegistry dispatches direct card-gateway sales and arming checks.
	RailsRegistry *rails.Registry
	// Config arms the Stripe sale clients.
	Config *billing.Config
	// Posture gates provider writes per merchant; nil parks them.
	Posture intents.ModeView
	// Intents executes the durable write-ahead sale intent. Every card charge
	// in this flow goes through it; there is no direct provider call here.
	Intents *intents.Runner
	// Invoices settles an invoice sale in its completion transaction.
	Invoices  *invoices.Service
	Checkouts *Service
	// Custody charges cards a neutral custodian holds.
	Custody *CustodianSaleService
	// Custodians is the runtime custodian capability registry.
	Custodians *custodians.Registry
}

func NewNMISaleService(clock clockwork.Clock, railPMService *payments.RailPaymentMethodService) *NMISaleService {
	return &NMISaleService{clock: timeutil.FirstClock(clock), RailPaymentMethodService: railPMService}
}

func (s *NMISaleService) now() time.Time { return s.clock.Now() }

func (s *NMISaleService) requireArmed(ctx context.Context, target railTarget) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	checker, ok := rails.As[rails.WriteReadinessChecker](s.RailsRegistry, models.Rail(target.Rail))
	if !ok || target.Scope == nil {
		if target.Rail == string(models.RailStripe) {
			return errors.New("Stripe card sales are not configured")
		}
		return fmt.Errorf("NMI provider '%s' is not configured", target.PSP)
	}
	pspTarget := pspTargetFromScope(mid, *target.Scope)
	armed, err := checker.CheckArmed(ctx, pspTarget)
	if err != nil {
		if target.Rail == string(models.RailStripe) {
			return fmt.Errorf("Stripe provider '%s' is not configured", target.PSP)
		}
		return fmt.Errorf("NMI provider '%s' is not configured: %w", target.PSP, err)
	}
	if !armed {
		if target.Rail == string(models.RailStripe) {
			return fmt.Errorf("Stripe provider '%s' is not configured", target.PSP)
		}
		return fmt.Errorf("NMI provider '%s' is not configured", target.PSP)
	}
	return nil
}
