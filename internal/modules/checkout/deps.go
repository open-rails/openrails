package checkout

import (
	"context"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/integrations/fx"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/abuse"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/modules/payments"
	solanamodule "github.com/open-rails/openrails/internal/modules/solana"
	"github.com/open-rails/openrails/internal/modules/solana/recurring"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/psphealth"
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// Deps configures the paired checkout facades (Service and Collector).
// Lightweight callers (such as CLI tools or eligibility checks) need only DB
// and, optionally, Clock.
type Deps struct {
	DB       *db.DB
	Clock    clockwork.Clock
	Config   *billing.Config
	ConfigFn func() *billing.Config
	Log      *slog.Logger

	Products      *catalog.ProductService
	Prices        *catalog.PriceService
	Subscriptions *subscriptions.SubscriptionRepo
	Lifecycle     *subscriptions.SubscriptionLifecycleService
	Payments      *payments.PaymentService
	Entitlements  *entitlements.EntitlementService
	RailMethods   *payments.RailPaymentMethodService
	Invoices      *invoices.Service

	Rails               railresolve.Source
	RailsRegistry       *rails.Registry
	Custodians          *custodians.Registry
	CustodianTransports custodians.Transports
	Merchants           func() *merchants.Service
	Posture             intents.ModeView
	PSPDisarmed         func(uuid.UUID) bool
	Breaker             *psphealth.Breaker

	CardFailures          *abuse.FailureLedger
	DestructiveAdmissions *destructive.Admissions
	CheckoutOrigin        func() string
	ReturnOrigins         func(context.Context, billing.MerchantID) ([]string, error)
	HyperSwitchDeployment string

	SolanaTransactions *solanamodule.SolanaTransactionService
	FX                 *fx.Rates
	TokenPrices        solanamodule.TokenPriceProvider
	SolanaMintDecimals solanamodule.MintDecimalsSource
	SolanaMintInfo     solanamodule.MintInfoSource
}

// checkoutDeps is the single shared dependency bag owned jointly by Service
// (drafts and frozen checkout sessions) and Collector (payment collection,
// direct/hosted/Solana sales, saved-card setup, subscription changes, and
// recurring/usage money movement).
type checkoutDeps struct {
	db       *db.DB
	clock    clockwork.Clock
	config   *billing.Config
	configFn func() *billing.Config
	log      *slog.Logger

	products      *catalog.ProductService
	prices        *catalog.PriceService
	subscriptions *subscriptions.SubscriptionRepo
	lifecycle     *subscriptions.SubscriptionLifecycleService
	payments      *payments.PaymentService
	entitlements  *entitlements.EntitlementService
	railMethods   *payments.RailPaymentMethodService
	invoices      *invoices.Service

	rails               railresolve.Source
	railsRegistry       *rails.Registry
	custodians          *custodians.Registry
	custodianTransports custodians.Transports
	merchantsFn         func() *merchants.Service
	posture             intents.ModeView
	pspDisarmed         func(uuid.UUID) bool
	breaker             *psphealth.Breaker

	cardFailures          *abuse.FailureLedger
	destructiveAdmissions *destructive.Admissions
	checkoutOrigin        func() string
	returnOrigins         func(context.Context, billing.MerchantID) ([]string, error)
	hyperSwitchDeployment string

	solanaTransactions *solanamodule.SolanaTransactionService
	fx                 *fx.Rates
	tokenPrices        solanamodule.TokenPriceProvider
	solanaMints        solanamodule.MintDecimalsSource
	solanaMintInfo     solanamodule.MintInfoSource

	// Genuine late-bound runtime wiring:
	// - intents is cyclic with intent handlers backed by Collector.
	// - solanaPrepareSubscribe and solanaEnroll are armed after Vault opens.
	intents                *intents.Runner
	solanaPlanService      *recurring.PlanService
	solanaPrepareSubscribe *recurring.PrepareSubscribeService
	solanaEnroll           *recurring.EnrollService
}

func newCheckoutDeps(deps Deps) *checkoutDeps {
	database := deps.DB
	if database == nil && deps.RailMethods != nil {
		database = deps.RailMethods.DB
	}
	if database == nil && deps.Subscriptions != nil {
		database = deps.Subscriptions.Database()
	}
	logger := deps.Log
	if logger == nil && database != nil {
		logger = database.Log
	}
	clock := timeutil.FirstClock(deps.Clock)
	breaker := deps.Breaker
	if breaker == nil {
		breaker = psphealth.NewBreaker(psphealth.WithClock(clock))
	}
	return &checkoutDeps{
		db:                    database,
		clock:                 clock,
		config:                deps.Config,
		configFn:              deps.ConfigFn,
		log:                   logger,
		products:              deps.Products,
		prices:                deps.Prices,
		subscriptions:         deps.Subscriptions,
		lifecycle:             deps.Lifecycle,
		payments:              deps.Payments,
		entitlements:          deps.Entitlements,
		railMethods:           deps.RailMethods,
		invoices:              deps.Invoices,
		rails:                 deps.Rails,
		railsRegistry:         deps.RailsRegistry,
		custodians:            deps.Custodians,
		custodianTransports:   deps.CustodianTransports,
		merchantsFn:           deps.Merchants,
		posture:               deps.Posture,
		pspDisarmed:           deps.PSPDisarmed,
		breaker:               breaker,
		cardFailures:          deps.CardFailures,
		destructiveAdmissions: deps.DestructiveAdmissions,
		checkoutOrigin:        deps.CheckoutOrigin,
		returnOrigins:         deps.ReturnOrigins,
		hyperSwitchDeployment: deps.HyperSwitchDeployment,
		solanaTransactions:    deps.SolanaTransactions,
		fx:                    deps.FX,
		tokenPrices:           deps.TokenPrices,
		solanaMints:           deps.SolanaMintDecimals,
		solanaMintInfo:        deps.SolanaMintInfo,
	}
}

func (d *checkoutDeps) effectiveConfig() *billing.Config {
	if d == nil {
		return nil
	}
	if d.configFn != nil {
		if cfg := d.configFn(); cfg != nil {
			return cfg
		}
	}
	return d.config
}

func (d *checkoutDeps) hyperSwitchDeploymentURL() string {
	if d == nil {
		return ""
	}
	if cfg := d.effectiveConfig(); cfg != nil {
		if cfg.HyperSwitch == (billing.HyperSwitchConfig{}) {
			return ""
		}
		if canonical, err := custodians.CanonicalDeploymentURL(cfg.HyperSwitch.APIBaseURL); err == nil {
			return canonical
		}
		return ""
	}
	return d.hyperSwitchDeployment
}

func (d *checkoutDeps) solanaRecurringArmed() bool {
	return d != nil && d.solanaPlanService != nil && d.solanaPrepareSubscribe != nil && d.solanaEnroll != nil && d.solanaPrepareSubscribe.HasCrankers()
}

// Collector executes collections, card/hosted/Solana payments, saved-card
// setup, subscription changes, and recurring/usage money movement.
type Collector struct {
	deps     *checkoutDeps
	sessions *Service
}

// New constructs the paired checkout sessions facade (Service) and collection
// facade (Collector) over one shared dependency set without circular setters.
func New(deps Deps) (*Service, *Collector) {
	d := newCheckoutDeps(deps)
	sessions := &Service{deps: d}
	collector := &Collector{deps: d, sessions: sessions}
	sessions.abandon = collector.AbandonCollection
	if d.invoices != nil {
		d.invoices.Abandon = collector.AbandonCollection
	}
	return sessions, collector
}

// NewCollector constructs a standalone Collector over deps for lightweight
// callers such as CLI tools, tests, or eligibility checks.
func NewCollector(deps Deps) *Collector {
	return &Collector{deps: newCheckoutDeps(deps)}
}

// SetIntents binds the durable intent runner once its registry has been built
// with handlers backed by this Collector.
func (s *Collector) SetIntents(runner *intents.Runner) {
	if s != nil && s.deps != nil {
		s.deps.intents = runner
	}
}

// SetSolanaRecurring binds the recurring-Solana plan, subscribe, and enroll
// services once the deployment's crankers are armed.
func (s *Collector) SetSolanaRecurring(plan *recurring.PlanService, prepare *recurring.PrepareSubscribeService, enroll *recurring.EnrollService) {
	if s != nil && s.deps != nil {
		s.deps.solanaPlanService = plan
		s.deps.solanaPrepareSubscribe = prepare
		s.deps.solanaEnroll = enroll
	}
}

func (s *Collector) Clock() clockwork.Clock {
	if s == nil || s.deps == nil {
		return timeutil.FirstClock(nil)
	}
	return s.deps.clock
}

// Breaker returns the shared per-PSP health circuit breaker used across
// checkout sales, renewals, and invoice collections.
func (s *Collector) Breaker() *psphealth.Breaker {
	if s == nil || s.deps == nil {
		return nil
	}
	return s.deps.breaker
}

func (s *Collector) now() time.Time { return s.Clock().Now() }

func (s *Collector) logger() *slog.Logger {
	if s != nil && s.deps != nil && s.deps.log != nil {
		return s.deps.log
	}
	return slog.New(slog.DiscardHandler)
}

func (s *Collector) merchants() *merchants.Service {
	if s == nil || s.deps == nil || s.deps.merchantsFn == nil {
		return nil
	}
	return s.deps.merchantsFn()
}

func (s *Collector) custodiansRegistry() *custodians.Registry {
	if s == nil || s.deps == nil {
		return nil
	}
	return s.deps.custodians
}

func derefStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
