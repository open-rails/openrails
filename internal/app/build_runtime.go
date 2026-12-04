package app

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"time"

	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib" // database/sql driver "pgx"
	redis "github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel/metric"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/abusestate"
	"github.com/open-rails/openrails/internal/captcha"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/disputerules"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/identity"
	"github.com/open-rails/openrails/internal/integrations/basistheory"
	"github.com/open-rails/openrails/internal/integrations/fx"
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/integrations/pyth"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/modules/abuse"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/dashboard"
	"github.com/open-rails/openrails/internal/modules/disputes"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/idempotency"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/modules/messages"
	"github.com/open-rails/openrails/internal/modules/metrics"
	"github.com/open-rails/openrails/internal/modules/money"
	"github.com/open-rails/openrails/internal/modules/payment"
	"github.com/open-rails/openrails/internal/modules/paymentmethods"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/productaccess"
	solanamodule "github.com/open-rails/openrails/internal/modules/solana"
	solanatokens "github.com/open-rails/openrails/internal/modules/solana/tokens"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/modules/webhooks"
	"github.com/open-rails/openrails/internal/notificationinbox"
	"github.com/open-rails/openrails/internal/railresolve"
	riverjobs "github.com/open-rails/openrails/internal/river"
	"github.com/open-rails/openrails/internal/shared/iputil"
	"github.com/open-rails/openrails/internal/shared/timeutil"
	"github.com/open-rails/openrails/internal/signals"
)

const (
	riverDefaultQueueMaxWorkers = 10
	riverBillingQueueMaxWorkers = 20
	// The global cap on concurrent per-merchant provider refresh jobs —
	// the simple, honest per-provider rate limit (thousands of merchants share
	// each provider's API budget; a small worker cap is the brake).
	riverProviderRefreshQueueMaxWorkers = 4
	// riverPSPImportQueueMaxWorkers bounds the PSP pulls one process runs at
	// once: after an upgrade every PSP of every merchant pulls.
	riverPSPImportQueueMaxWorkers = 2
	// leaseConns sizes the separate pool that renews claims, copied from
	// Deps.Postgres's configuration: count it in max_connections.
	leaseConns = 4
)

// devnetParityPriceProvider wraps the Pyth client for a merchant whose
// Solana PSP is on devnet. Devnet money is fake and a sandbox PSP must never
// require Hermes: feed-backed symbols are still priced via Hermes when it is
// reachable (realistic SOL quotes), but ANY failure — missing feed, network
// error, staleness — degrades to $1.00 parity instead of erroring.
type devnetParityPriceProvider struct {
	inner   solanamodule.TokenPriceProvider
	network func(context.Context) string
	Log     *slog.Logger
}

func (p devnetParityPriceProvider) PriceUSD(ctx context.Context, symbol string) (float64, error) {
	if p.network == nil || p.network(ctx) == config.EnvironmentMainnet {
		return p.inner.PriceUSD(ctx, symbol)
	}
	if p.inner != nil {
		if price, err := p.inner.PriceUSD(ctx, symbol); err == nil && price > 0 {
			return price, nil
		} else if err != nil {
			p.Log.DebugContext(ctx, "solana devnet/testnet: pyth price unavailable; using $1.00 parity (fake money)", logx.Err(err), "token", symbol)
		}
	}
	return 1.0, nil
}

func createPythPriceProvider(logger *slog.Logger, network func(context.Context) string) (solanamodule.TokenPriceProvider, error) {
	// Always constructed: whether a merchant's Solana rail is armed is
	// per-merchant runtime state, not boot config; the client is a cheap
	// lazily-used HTTP wrapper.
	// Pyth is not configurable: Hermes URL, freshness bounds and the
	// price-feed map are protocol constants.
	hermesURL := solanatokens.DefaultPythHermesURL
	maxPriceAgeText := solanatokens.DefaultPythMaxPriceAge
	maxConfidenceBPS := solanatokens.DefaultPythMaxConfidenceBPS
	priceFeeds := solanatokens.DefaultPythPriceFeeds()
	maxPriceAge, err := time.ParseDuration(strings.TrimSpace(maxPriceAgeText))
	if err != nil {
		return nil, fmt.Errorf("parse pyth max price age: %w", err)
	}
	client, err := pyth.NewClient(pyth.Config{
		HermesURL:        hermesURL,
		MaxPriceAge:      maxPriceAge,
		MaxConfidenceBPS: maxConfidenceBPS,
		PriceFeeds:       priceFeeds,
	})
	if err != nil {
		return nil, fmt.Errorf("create pyth client: %w", err)
	}
	return devnetParityPriceProvider{inner: client, network: network, Log: logger}, nil
}

func buildRuntime(ctx context.Context, cfg *billing.Config, database *db.DB, opts *BootstrapOptions) (_ *Runtime, buildErr error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if opts == nil {
		opts = &BootstrapOptions{}
	}
	logger := opts.Logger
	// Create clock early so it can be passed to services.
	clock := timeutil.FirstClock(opts.Clock)

	var (
		redisClient redis.UniversalClient
		err         error
	)
	if database == nil {
		return nil, fmt.Errorf("the database is required")
	}
	database.WarnUnlessUTC(ctx, logger)
	database.SetBusinessClock(clock.Now)
	// OpenRails' and River's tables, before anything else touches the database.
	migrationPool, releaseMigrationPool, err := database.MigrationPool(ctx)
	if err == nil {
		err = migrate.Apply(ctx, migrationPool, migrate.Options{Schema: config.SchemaName(cfg), RiverSchema: config.RiverSchemaName(cfg), Chain: opts.Migrations, Logger: logger})
		releaseMigrationPool()
	}
	if err != nil {
		return nil, err
	}
	var events *eventstore.Store
	if opts.ClickHouse != nil {
		if events, err = attachEventStore(ctx, cfg, database, opts.ClickHouse, logger); err != nil {
			return nil, err
		}
		database.SetEventStore(events)
	}
	noticeChannels := notificationinbox.NewChannels(opts.Notifications, opts.DeploymentNotifications, database.MerchantConfig)
	database.SetNoticeChannels(noticeChannels)

	if !nilRedis(opts.Redis) {
		redisClient = opts.Redis
	}

	// ONE rail resolution seam for the whole runtime. The
	// merchants service is wired after the services it arms, so every
	// resolver closes over the runtime pointer assigned below.
	runtime := &Runtime{}
	merchantsFn := func() *merchants.Service {
		return runtime.Merchants
	}
	railConfigs := railresolve.NewMerchantsSource(cfg, merchantsFn)
	endpoints := opts.ProviderEndpoints
	var stripeTransport http.RoundTripper
	if api := endpoints.StripeAPIURL; api != "" {
		stripeTransport = stripeapi.HostRewriteTransport(api)
	}
	if opts.StripeTransport != nil {
		stripeTransport = opts.StripeTransport
	}
	// Every provider write waits on its merchant's write posture.
	postures := controls.View{DB: database}
	stripeClients := stripeapi.NewFactory(stripeTransport, postures)
	// The ONE PSP-scoped NMI client factory every consumer shares.
	nmiClients := &railresolve.NMIFactory{
		Gateway:   endpoints.NMIGatewayURL,
		Postures:  postures,
		Transport: opts.NMITransport,
		Log:       logger,
	}
	// The ONE store-armed per-merchant credential builder
	// (invoice collection adapters, manual-rebill + cancel NMI clients).
	collectionResolver := &money.MerchantCollectionAdapterBuilder{
		StripeClients:        stripeClients,
		Config:               cfg,
		DB:                   database,
		MerchantsFn:          merchantsFn,
		NMIClients:           nmiClients,
		BasisTheoryTransport: opts.BasisTheoryTransport,
		Log:                  logger,
	}
	// Per-merchant Solana RPC (poller, crank, intent verify legs,
	// request-plane transaction builds).
	solanaRPCResolver := &solanamodule.MerchantRPCBuilder{
		MerchantsFn: merchantsFn,
		Endpoint:    endpoints.SolanaRPCURL,
		Postures:    postures,
		Log:         logger,
	}
	solanaPriceProvider, err := createPythPriceProvider(logger, solanaRPCResolver.Network)
	if err != nil {
		return nil, err
	}

	// Who customers are: the host's directory in process, with the kept copy
	// behind it for the customers it does not name; else the kept copy alone.
	kept := identity.Kept{DB: database}
	var directory identity.Directory = kept
	if opts.UserInfo != nil {
		directory = identity.Layered{Live: identity.Live{Lookup: opts.UserInfo, DB: database}, Kept: kept}
	}
	customers := &identity.Customers{Directory: directory}
	// Claims renew on their own connections (idempotency and webhook
	// claims), so a pool their holders saturate never starves a renewal.
	leaseDB, err := database.SeparatePool(ctx, leaseConns)
	if err != nil {
		return nil, fmt.Errorf("lease pool: %w", err)
	}
	defer func() {
		if buildErr != nil {
			_ = leaseDB.Close()
		}
	}()
	fxRates := fx.NewRates(logger, fx.NewSource(opts.FXTransport), clock.Now)

	// One sender for all of OpenRails' messages: the host's.
	sender := opts.Email

	// Card-abuse guard: the captcha accelerator over the ledger below.
	// It needs a captcha to solve; nil (safe no-op) otherwise, and the
	// ledger's blocks are the whole policy.
	abuseState := abusestate.New(logger, redisClient)
	captchaStore := captcha.NewChallengeStore(logger, abuseState)
	var cardAbuseGuard *abuse.CardAbuseGuard
	if config.CaptchaEnabled(cfg.Captcha) {
		cardAbuseGuard = abuse.NewCardAbuseGuard(logger, abuseState, captchaStore, abuse.DefaultCardAbuseConfig())
	}

	// SEC-30: the card-testing ledger, in the abuse state.
	cardFailureLedger := abuse.NewFailureLedger(abuseState, clock, abuse.DefaultCardAbuseConfig())

	// Collection adapters arm PER MERCHANT from the armed rail
	// state at charge time — no boot adapter map exists anymore.
	moneyCharger := money.NewScopedCharger(database, nil)

	*runtime = Runtime{
		NoticeChannels: noticeChannels,
		Log:            logger,
		EventStore:     events,
		StripeClients:  stripeClients,
		DB:             database,
		leaseDB:        leaseDB,
		RedisClient:    redisClient,
		Config:         cfg,
		Clock:          clock,
		riverTime:      riverTime(opts.Clock),

		ProviderEndpoints: endpoints,
		// One proxy-aware client-IP resolver, built once from config
		// and Cloudflare's ranges.
		TrustedProxies:      iputil.ParseTrustedProxies(cfg.TrustedProxies),
		RailConfigs:         railConfigs,
		SolanaPriceProvider: solanaPriceProvider,
		FXProvider:          fxRates,
		FXRates:             fxRates,

		CardAbuseGuard:    cardAbuseGuard,
		AbuseState:        abuseState,
		CaptchaStore:      captchaStore,
		CardFailureLedger: cardFailureLedger,
		MoneyCharger:      moneyCharger,
	}

	if err := initServices(runtime, collectionResolver, solanaRPCResolver, customers); err != nil {
		return nil, err
	}

	var exported metric.Int64Counter
	if opts.Meter != nil {
		if exported, runtime.meterRegistration, err = signals.Export(opts.Meter.Meter("github.com/open-rails/openrails"), database); err != nil {
			return nil, fmt.Errorf("register the operator's metrics: %w", err)
		}
	}
	runtime.Signals = signals.NewCounter(database, clock, logger, exported)
	runtime.WebhookLiveness = &webhooks.Liveness{DB: database, Signals: runtime.Signals, Clock: clock, Log: logger}

	// MRR and revenue-runoff reads are cached for metrics.CacheTTL (10
	// minutes): in Redis while it answers, in process memory otherwise.
	runtime.MetricsService.Cache(redisClient, clock.Now, func() bool { return abuseState.RedisErr() == nil })
	database.SetUsageLedger(runtime.MoneyService)
	runtime.CollectionService.SetCardFailureLedger(cardFailureLedger)

	runtime.Invoices = invoices.New(database, runtime.SubscriptionLifecycleService, clock)
	runtime.Checkouts = checkout.New(database, runtime.Invoices, clock, runtime.CollectionService.AbandonCollection)
	runtime.CollectionService.SetCheckouts(runtime.Checkouts)

	runtime.Disputes = disputes.New(database, clock)
	runtime.Disputes.Log = logger
	runtime.Disputes.Limits = runtime.disputeRatioLimit
	if runtime.WebhookDispatcher != nil {
		runtime.WebhookDispatcher.Disputes = runtime.Disputes
	}

	// Arm the late-bound resolvers built above: they close over
	// runtime, so every post-boot Merchants bind is visible immediately.
	runtime.DestructiveAdmissions = runtime.NewDestructiveAdmissions(clock)
	runtime.Disputes.Admissions, runtime.Disputes.Postures = runtime.DestructiveAdmissions, runtime.Posture()
	runtime.Disputes.Lifecycle = runtime.SubscriptionLifecycleService
	// Redirect PSPs and bank challenges come back to the payment page itself.
	runtime.CollectionService.SetCheckoutOrigin(runtime.CheckoutOrigin)
	runtime.CollectionService.SetReturnOrigins(runtime.ReturnOrigins)
	runtime.AdminSubscriptionService.SetDestructiveAdmissions(runtime.DestructiveAdmissions)
	runtime.PriceMigrationService.WithPushes(intents.PriceMigrationPushes{})
	runtime.MoneyService.SetDestructiveAdmissions(runtime.DestructiveAdmissions)
	runtime.ProductAccessService.SetDestructiveAdmissions(runtime.DestructiveAdmissions)
	runtime.CollectionResolver = collectionResolver
	runtime.MoneyService.SetUsageRecoveryResolver(collectionResolver)
	moneyCharger.SetAdapterResolver(collectionResolver)
	// A loopback NMI gateway (Deps.ProviderEndpoints) reaches every NMI
	// client through the shared factory.
	runtime.NMIClients = nmiClients
	if runtime.PurchaseService != nil {
		runtime.PurchaseService.NMIClients = nmiClients
		if held := runtime.PurchaseService.CustodianSaleService; held != nil {
			held.NMIClients = nmiClients
			held.BasisTheoryTransport = opts.BasisTheoryTransport
		}
	}
	if runtime.CollectionService != nil {
		runtime.CollectionService.SetPSPPosture(runtime.PSPPostureDisarmed)
	}
	if runtime.RailPaymentMethodService != nil {
		runtime.RailPaymentMethodService.NMIClients = nmiClients
		runtime.RailPaymentMethodService.BasisTheoryTransport = opts.BasisTheoryTransport
	}
	runtime.SolanaRPCResolver = solanaRPCResolver
	// Decimals come from the SPL mint on-chain, read through the same
	// per-merchant chain reader and cached (mint decimals are immutable).
	runtime.SolanaMintDecimals = solanamodule.NewMintDecimals(solanaRPCResolver.ChainReader())
	if runtime.CollectionService != nil {
		runtime.CollectionService.SetSolanaMintDecimals(runtime.SolanaMintDecimals)
		runtime.CollectionService.SetSolanaMintInfo(solanaRPCResolver.ChainReader())
	}
	if runtime.SolanaPayPoller != nil {
		runtime.SolanaPayPoller.SetMerchantRPC(solanaRPCResolver)
	}
	runtime.BasisTheoryWebhooks = &basistheory.WebhookVerifiers{Transport: opts.BasisTheoryTransport}
	if err := runtime.wireMerchantConfig(ctx, opts.Vault, opts.BasisTheoryTransport); err != nil {
		return nil, fmt.Errorf("initialize merchant configuration: %w", err)
	}

	// Jobs queue in OpenRails' River schema from the start; Engine.Start
	// runs its client there.
	if err := runtime.BindRiverProducer(ctx); err != nil {
		return nil, err
	}

	// Wire the deferred NMI delete schedulers. Scheduling enqueues a durable
	// nmi_delete_subscription intent and its River job in one transaction; the
	// job runs it. Two instances of the one mechanism, differing only in
	// origin:
	//   - user-origin for user-asked cancellations (CustomerSubscriptionService):
	//     reactive completion, executes under a limited write posture;
	//   - system-origin for dunning exhaustion (the lifecycle service shared
	//     by the webhook handlers, and Runtime.DeferredDeletes threaded into
	//     the dunning worker's per-run lifecycle): proactive, requires a
	//     full write posture. The window-expiry path no longer deletes inline — every
	//     terminal cancellation funnels through the one ledger, so no
	//     double-delete is possible.
	// Every irreversible provider write passes the destructive-action breaker
	// at execution.
	userDeferredDeletes := newProviderCancelScheduler(database, intents.OriginUser,
		"user cancellation; the provider schedule must stop billing")
	systemDeferredDeletes := newProviderCancelScheduler(database, intents.OriginSystem,
		"terminal lifecycle outcome; the provider schedule must stop billing")
	runtime.DeferredDeletes = systemDeferredDeletes
	if runtime.CustomerSubscriptionService != nil {
		runtime.CustomerSubscriptionService.SetProviderCancelScheduler(userDeferredDeletes)
		runtime.CustomerSubscriptionService.Breaker = runtime.DestructiveAdmissions
	}
	if runtime.SubscriptionLifecycleService != nil {
		runtime.SubscriptionLifecycleService.SetProviderCancelScheduler(systemDeferredDeletes)
	}
	// A merchant-initiated cancel goes through the same durable intents as the
	// user path, admin-origin: a human asked for it, so it executes under a
	// limited write posture like the user cancel.
	if runtime.AdminSubscriptionService != nil {
		runtime.AdminSubscriptionService.SetProviderCancelScheduler(newProviderCancelScheduler(database, intents.OriginAdmin,
			"merchant-initiated cancellation; the provider schedule must stop billing"))
	}

	// Fetch-and-converge wake-ups. Late-bound to the runtime so it works
	// whether the producer came from config or an embedded host's external
	// River client (shared River composition).
	runtime.WebhookDispatcher.ConvergeEnqueuer = &runtimeConvergeEnqueuer{runtime: runtime}
	runtime.WebhookDispatcher.ObserveEnqueuer = &runtimeObserveEnqueuer{runtime: runtime}

	// Write-through provider intents. Producers post a durable intent and
	// execute it inline through the SAME registry/runner the scheduled
	// executor/verifier drains — one primitive, identical semantics.
	intentRunner := runtime.IntentRunner()
	if runtime.PurchaseService != nil {
		runtime.PurchaseService.Intents = intentRunner
		runtime.PurchaseService.Posture = runtime.Posture()
		if runtime.PurchaseService.NMISaleService != nil {
			runtime.PurchaseService.NMISaleService.Intents = intentRunner
			runtime.PurchaseService.NMISaleService.Config = runtime.Config
			runtime.PurchaseService.NMISaleService.Posture = runtime.Posture()
			runtime.PurchaseService.NMISaleService.StripeEngines = runtime.CollectionResolver
		}
		runtime.PurchaseService.StripeEngines = runtime.CollectionResolver
	}
	if runtime.CollectionService != nil {
		runtime.CollectionService.SetInvoices(runtime.Invoices)
	}
	// User card removals execute only in the explicit request. The retained
	// operation supplies idempotency and fences, without a background retry.
	if runtime.RailPaymentMethodService != nil {
		runtime.RailPaymentMethodService.DeleteIntents = &intents.PaymentMethodDeleteThrough{Runner: intentRunner}
		runtime.RailPaymentMethodService.CardVaults = &intents.CardVaultThrough{Runner: intentRunner}
	}
	// User/admin payment-method swaps route through the durable
	// nmi_payment_source_update intent (ambiguity ⇒ pending_verify, never a
	// silent local↔remote split).
	runtime.PaymentSourceUpdateIntents = &intents.PaymentSourceUpdateThrough{Runner: intentRunner, DB: database}
	runtime.Invoices.Swaps = runtime.PaymentSourceUpdateIntents
	runtime.Contacts = directory
	runtime.Messages = &messages.Service{DB: database, Email: sender, Contacts: directory,
		Profiles: merchantconfig.NewStore(database), Abuse: abuseState, Clock: clock, Log: logger}

	// Every instance paces each NMI account on one schedule, in Redis.
	if abuseState.UsesRedis() {
		runtime.unshareNMIPacing = nmi.SharePacing(abuseState)
	}
	// Counted signals reach signal_counts every few seconds, and once more
	// at Close.
	runtime.Go("signal counts", runtime.Signals.Run)

	return runtime, nil
}

// nilRedis reports a missing client, including a nil pointer a host passed
// as Deps.Redis.
func nilRedis(c redis.UniversalClient) bool {
	if c == nil {
		return true
	}
	v := reflect.ValueOf(c)
	return v.Kind() == reflect.Pointer && v.IsNil()
}

func initServices(rt *Runtime, collectionResolver *money.MerchantCollectionAdapterBuilder, solanaRPCResolver *solanamodule.MerchantRPCBuilder, usernameResolver *identity.Customers) error {
	database, leaseDB, cfg, clock := rt.DB, rt.leaseDB, rt.Config, rt.Clock
	railConfigs, stripeClients := rt.RailConfigs, rt.StripeClients

	rt.ProductService = catalog.NewProductService(database)
	rt.PriceService = catalog.NewPriceService(database)
	rt.PaymentService = payments.NewPaymentService(database, clock)
	rt.EntitlementService = entitlements.NewEntitlementService(database, clock)
	rt.ProductAccessService = productaccess.NewService(database, clock)
	rt.MoneyService = money.NewMoneyService(database, clock)
	if cfg.HyperSwitch != (billing.HyperSwitchConfig{}) {
		if err := rt.MoneyService.SetHyperSwitchDeployment(cfg.HyperSwitch.APIBaseURL); err != nil {
			rt.Refuse("hyperswitch", fmt.Errorf("%w; HyperSwitch collection is off", err))
		}
	}
	rt.MetricsService = metrics.NewService(database)
	rt.DashboardService = dashboard.NewService(database)

	rt.SolanaTransactionService = solanamodule.NewSolanaTransactionService(database, nil, cfg, rt.PriceService, rt.FXRates, clock)
	rt.SolanaTransactionService.SetMerchantRPC(solanaRPCResolver)

	rt.SubscriptionLifecycleService = subscriptions.NewSubscriptionLifecycleService(
		database,
		rt.ProductService,
		rt.PriceService,
		rt.EntitlementService,
		rt.PaymentService, // For creating Payment records on renewal
		clock,
	)
	rt.SubscriptionLifecycleService.SetConfig(cfg)

	rt.SubscriptionRepo = subscriptions.NewSubscriptionRepo(database, clock)

	// Price migrations push to Stripe and to NMI gateway schedules through
	// the per-merchant client resolver.
	rt.PriceMigrationService = subscriptions.NewPriceMigrationService(database, rt.PriceService, rt.SubscriptionRepo, merchantconfig.NewStore(database),
		&subscriptions.StripeService{StripeClients: stripeClients, Config: cfg, Rails: railConfigs}, subscriptions.NewNMIPlanPusher(collectionResolver), clock)

	rt.RailPaymentMethodService = paymentmethods.NewRailPaymentMethodService(rt.SubscriptionRepo, database, cfg, clock)
	idempotencyService, err := idempotency.NewStore(database.Log, database, leaseDB, payment.IdempotencyTTL, payment.IdempotencyLease)
	if err != nil {
		return err
	}
	rt.Idempotency = idempotencyService
	webhookClaims, err := idempotency.NewStore(database.Log, database, leaseDB, webhooks.WebhookClaimTTL, webhooks.WebhookClaimLease)
	if err != nil {
		return err
	}

	postures := controls.View{DB: database}
	rt.CustomerSubscriptionService = subscriptions.NewCustomerSubscriptionService(database.Log,
		rt.SubscriptionRepo,
		rt.ProductService,
		rt.PriceService,
		rt.PaymentService,
		rt.EntitlementService,
		collectionResolver,
		postures,
		clock,
	)

	rt.AdminSubscriptionService = subscriptions.NewAdminSubscriptionService(
		rt.SubscriptionRepo,
		rt.ProductService,
		rt.PriceService,
		rt.EntitlementService,
		rt.PaymentService,
		postures,
		clock,
	)
	rt.AdminSubscriptionService.StripeService = &subscriptions.StripeService{StripeClients: stripeClients, Config: cfg, Rails: railConfigs}

	// Deliveries are claimed in Postgres; webhook_events is the applied fact.
	deduplicationService, err := webhooks.NewDeduplicationService(database.Log, webhookClaims, database)
	if err != nil {
		return err
	}
	rt.DeduplicationService = deduplicationService
	rt.WebhookDispatcher = &webhooks.WebhookDispatcher{
		StripeClients:                stripeClients,
		Config:                       cfg,
		DB:                           database,
		Clock:                        clock,
		PriceService:                 rt.PriceService,
		ProductService:               rt.ProductService,
		SubscriptionRepo:             rt.SubscriptionRepo,
		PaymentService:               rt.PaymentService,
		SubscriptionLifecycleService: rt.SubscriptionLifecycleService,
		ProfileRepo:                  usernameResolver,
		DeduplicationService:         deduplicationService,
		RailConfigs:                  railConfigs,
		NMIResolver:                  collectionResolver,
		MoneyService:                 rt.MoneyService,
		Log:                          database.Log,
	}

	// Create purchase service for unified purchase endpoint
	rt.PurchaseService = payment.NewPurchaseService(database.Log,
		rt.SubscriptionRepo,
		rt.ProductService,
		rt.PriceService,
		rt.PaymentService,
		rt.EntitlementService,
		rt.RailPaymentMethodService,
		cfg,
		railConfigs,
		clock,
	)
	rt.PurchaseService.StripeClients = stripeClients
	rt.PurchaseService.StripeService.StripeClients = stripeClients
	rt.PurchaseService.SetSubscriptionLifecycleService(rt.SubscriptionLifecycleService)
	rt.CollectionService = payment.NewCollectionService(
		database,
		rt.PriceService,
		rt.ProductService,
		rt.PurchaseService,
		rt.SolanaTransactionService,
		rt.FXRates,
		rt.SolanaPriceProvider,
		cfg,
		railConfigs,
		clock,
	)
	rt.WebhookDispatcher.CollectionService = rt.CollectionService
	rt.SubscriptionLifecycleService.SetPreferredPSPs(rt.CollectionService.RenewalPSPs)

	// The poller settles through the collection service, the one
	// crediting path for Solana Pay purchases.
	rt.SolanaPayPoller = solanamodule.NewSolanaPayPoller(database, rt.CollectionService, clock)
	return nil
}

// runtimeConvergeEnqueuer adapts the runtime's enqueue-only River producer to
// webhooks.SubscriptionConvergeEnqueuer, resolved at call time so a
// producer injected after runtime construction (embedded hosts) still works.
type runtimeConvergeEnqueuer struct {
	runtime *Runtime
}

func (e *runtimeConvergeEnqueuer) EnqueueSubscriptionConverge(ctx context.Context, req webhooks.ConvergeRequest) error {
	if e == nil || e.runtime == nil || e.runtime.RiverProducer == nil {
		return fmt.Errorf("subscription converge enqueuer: river producer unavailable")
	}
	return riverjobs.NewSubscriptionConvergeEnqueuer(e.runtime.RiverProducer).EnqueueSubscriptionConverge(ctx, req)
}

// runtimeObserveEnqueuer is runtimeConvergeEnqueuer for catalog observe jobs.
type runtimeObserveEnqueuer struct {
	runtime *Runtime
}

func (e *runtimeObserveEnqueuer) EnqueueProviderObjectObserve(ctx context.Context, req webhooks.ObserveRequest) error {
	if e == nil || e.runtime == nil || e.runtime.RiverProducer == nil {
		return fmt.Errorf("provider object observe enqueuer: river producer unavailable")
	}
	return riverjobs.ProviderObjectObserveEnqueuer{Client: e.runtime.RiverProducer}.EnqueueProviderObjectObserve(ctx, req)
}

// disputeRatioLimit is the PSP's declared dispute_ratio_limit, in basis
// points.
func (r *Runtime) disputeRatioLimit(ctx context.Context, psp uuid.UUID) (int64, bool) {
	if r.MerchantConfig == nil {
		return 0, false
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return 0, false
	}
	row, err := r.DB.Gen(ctx).GetPSP(ctx, gen.GetPSPParams{ID: psp, MerchantID: mid.UUID()})
	if err != nil {
		return 0, false
	}
	set, err := r.MerchantConfig.Get(ctx, mid)
	if err != nil {
		return 0, false
	}
	doc, ok := set.PSPs[row.Key]
	if !ok {
		return 0, false
	}
	limit, ok := doc.Value.Settings["dispute_ratio_limit"]
	if !ok {
		return 0, false
	}
	bps, err := disputerules.ParseRatioLimit(limit)
	return bps, err == nil
}
