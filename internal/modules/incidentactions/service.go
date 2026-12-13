package incidentactions

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// Refunds exposes the refund admission and execution primitives used by
// incident actions without coupling this package to internal/service.
type Refunds interface {
	ExecuteRefund(ctx context.Context, paymentID uuid.UUID, req billing.RefundPaymentParams, idempotencyKey string) (*gen.BillingPayment, bool, error)
	RefundCommand(ctx context.Context, paymentID uuid.UUID, req billing.RefundPaymentParams, key string) (destructive.Command, error)
	RefundReplayed(ctx context.Context, paymentID uuid.UUID, key string) (bool, error)
	CCBillRefundable(ctx context.Context, paymentID uuid.UUID) error
}

// Deps holds the narrow runtime dependencies required to execute operator
// incident actions.
type Deps struct {
	DB                           *db.DB
	Clock                        clockwork.Clock
	Config                       *billing.Config
	DestructiveAdmissions        *destructive.Admissions
	SubscriptionRepo             *subscriptions.SubscriptionRepo
	PriceService                 *catalog.PriceService
	PaymentService               *payments.PaymentService
	AdminSubscriptionService     *subscriptions.AdminSubscriptionService
	EntitlementService           *entitlements.EntitlementService
	SubscriptionLifecycleService *subscriptions.SubscriptionLifecycleService
	PullClients                  func() reconcile.MerchantFetcherBuilder
	Refunds                      Refunds
	RefusalOf                    func(error) *api.APIError
	// Intents builds the runner whose operator resolution settles a sale.
	Intents func() *intents.Runner
	// CheckEngineTakeoverReady verifies an nmi_schedule subscription's vaulted
	// card and recurring mandate are ready for engine MIT billing before takeover.
	CheckEngineTakeoverReady func(ctx context.Context, sub *models.Subscription) error
}

// Service executes operator-approved actions against open incidents.
type Service struct {
	rt  Deps
	Log *slog.Logger
}

// New constructs an incident actions service from its narrow dependencies.
func New(logger *slog.Logger, deps Deps) *Service {
	return &Service{rt: deps, Log: logger}
}

func (s *Service) now() time.Time { return timeutil.FirstClock(s.rt.Clock).Now() }

func (s *Service) pin(ctx context.Context) (context.Context, func(), error) {
	if s == nil || s.rt.DB == nil {
		return ctx, func() {}, fmt.Errorf("incident actions service: not initialized")
	}
	return s.rt.DB.WithMerchantConn(ctx)
}

func (s *Service) productAccess() (*entitlements.EntitlementService, error) {
	if s == nil || s.rt.EntitlementService == nil {
		return nil, fmt.Errorf("entitlement service unavailable")
	}
	return s.rt.EntitlementService, nil
}

func (s *Service) refusalOf(err error) *api.APIError {
	if s == nil || s.rt.RefusalOf == nil {
		return nil
	}
	return s.rt.RefusalOf(err)
}
