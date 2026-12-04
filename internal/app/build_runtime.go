package app

import (
	"log/slog"
	"net/http"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/disputerules"
	"github.com/open-rails/openrails/internal/integrations/basistheory"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/disputes"
	"github.com/open-rails/openrails/internal/notificationinbox"

	"go.opentelemetry.io/otel/metric"

	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/identity"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/migrate"

	"context"
	"fmt"
	"reflect"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib" // database/sql driver "pgx"

	redis "github.com/redis/go-redis/v9"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/abusestate"
	"github.com/open-rails/openrails/internal/admissionstate"
	"github.com/open-rails/openrails/internal/captcha"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/fx"
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/integrations/pyth"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/abuse"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/dashboard"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/idempotency"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/modules/ledger"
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
	// The business clock every service reads: the host's test clock when it
	// passed one, else the real clock.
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
		mopts := migrate.Options{Schema: config.SchemaName(cfg), RiverSchema: config.RiverSchemaName(cfg), Chain: opts.Migrations, Logger: logger}
		if cfg.Database.SkipMigrations {
			err = migrate.Validate(ctx, migrationPool, mopts)
		} else {
			err = migrate.Apply(ctx, migrationPool, mopts)
		}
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
	database.SetNoticeDestinations(noticeChannels)

	if !nilRedis(opts.Redis) {
		redisClient = opts.Redis
	}

	// ONE rail resolution seam for the whole runtime. The
	// merchants service is wired after the services it arms, so every
	// resolver closes over the runtime pointer assigned below.
	var runtimeRef *Runtime
	merchantsFn := func() *merchants.Service {
		if runtimeRef == nil {
			return nil
		}
		return runtimeRef.Merchants
	}
	railConfigs := railresolve.NewMerchantsSource(merchantsFn)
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
	nmiClients := &railresolve.NMIFactory{Gateway: endpoints.NMIGatewayURL, Postures: postures, Log: logger}
	nmiClients.Transport = opts.NMITransport
	// The ONE store-armed per-merchant credential builder
	// (invoice collection adapters, manual-rebill + cancel NMI clients).
	var custodianTransports custodians.Transports
	if opts.BasisTheoryTransport != nil {
		custodianTransports = custodianTransports.
			With(models.CustodianBasisTheory, opts.BasisTheoryTransport).
			With(models.CustodianPlatform, opts.BasisTheoryTransport)
	}
	collectionResolver := &money.MerchantCollectionAdapterBuilder{
		CustodianTransports: custodianTransports,
		StripeClients:       stripeClients,
		Config:              cfg,
		DB:                  database,
		MerchantsFn:         merchantsFn,
		NMIClients:          nmiClients,
		Log:                 logger,
	}
	collectionResolver.BasisTheoryTransport = opts.BasisTheoryTransport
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
	// Usage holds and rate limits' counts: in Redis, shared by every
	// replica, or in this process's memory on one node.
	var admission *admissionstate.Store
	if nilRedis(redisClient) {
		admission = admissionstate.New(nil)
	} else {
		admission = admissionstate.New(redisClient)
	}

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

	runtime := &Runtime{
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
		TrustedProxies: iputil.ParseTrustedProxies(cfg.TrustedProxies),
		RailConfigs:    railConfigs,

		SolanaPriceProvider: solanaPriceProvider,
		FXProvider:          fxRates,

		CardAbuseGuard:    cardAbuseGuard,
		AbuseState:        abuseState,
		Admission:         admission,
		CaptchaStore:      captchaStore,
		CardFailureLedger: cardFailureLedger,
		MoneyCharger:      moneyCharger,
	}
	if err := runtime.initServices(collectionResolver, solanaRPCResolver, customers); err != nil {
		return nil, err
	}
	database.SetUsageLedger(runtime.LedgerService)
	runtime.LedgerService.SetAdmission(admission)
	// MRR and revenue-runoff reads are cached for metrics.CacheTTL (10
	// minutes): in Redis while it answers, in process memory otherwise.
	runtime.MetricsService.Cache(redisClient, clock.Now, func() bool { return abuseState.RedisErr() == nil })
	runtime.CollectionService.SetCardFailureLedger(cardFailureLedger)
	runtime.Invoices = invoices.New(database, runtime.SubscriptionLifecycleService, clock)

	var exported metric.Int64Counter
	if opts.Meter != nil {
		if exported, runtime.meterRegistration, err = signals.Export(opts.Meter.Meter("github.com/open-rails/openrails"), database); err != nil {
			return nil, fmt.Errorf("register the operator's metrics: %w", err)
		}
	}
	runtime.Signals = signals.NewCounter(database, clock, logger, exported)
	runtime.WebhookLiveness = &webhooks.Liveness{DB: database, Signals: runtime.Signals, Clock: clock, Log: logger}

	runtime.Checkouts = checkout.New(database, runtime.Invoices, clock, runtime.CollectionService.AbandonCollection)
	runtime.CollectionService.SetCheckouts(runtime.Checkouts)

	runtime.Disputes = disputes.New(database, clock)
	runtime.Disputes.Log = logger
	runtime.Disputes.Limits = runtime.disputeRatioLimit
	if runtime.WebhookDispatcher != nil {
		runtime.WebhookDispatcher.Disputes = runtime.Disputes
	}

	// Arm the late-bound resolvers built above: they close over
	// runtimeRef, so every post-boot Merchants bind is visible immediately.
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
	runtimeRef = runtime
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
			held.CustodianTransports = custodianTransports
			held.BasisTheoryTransport = opts.BasisTheoryTransport
		}
	}
	if runtime.CollectionService != nil {
		runtime.CollectionService.SetPSPPosture(runtime.PSPPostureDisarmed)
	}
	if runtime.RailPaymentMethodService != nil {
		runtime.RailPaymentMethodService.NMIClients = nmiClients
		runtime.RailPaymentMethodService.CustodianTransports = custodianTransports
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
	runtime.BasisTheoryWebhooks = &basistheory.WebhookVerifiers{Transport: custodianTransports.TransportFor(models.CustodianBasisTheory)}
	runtime.WireRails()
	collectionResolver.Custodians = runtime.Custodians
	if runtime.MoneyService != nil {
		runtime.MoneyService.SetCustodians(runtime.Custodians)
	}
	if runtime.PurchaseService != nil {
		runtime.PurchaseService.Custodians = runtime.Custodians
		if runtime.PurchaseService.NMISaleService != nil {
			runtime.PurchaseService.NMISaleService.Custodians = runtime.Custodians
		}
	}
	if runtime.CollectionService != nil {
		runtime.CollectionService.SetCustodians(runtime.Custodians)
	}
	if err := runtime.wireMerchantConfig(ctx, opts.Vault, custodianTransports); err != nil {
		return nil, fmt.Errorf("initialize merchant configuration: %w", err)
	}

	// Jobs queue in OpenRails' River schema from the start; Engine.Start
	// runs its client there.
	if err := runtime.BindRiverProducer(ctx); err != nil {
		return nil, err
	}

	// Wire the deferred NMI delete schedulers. Scheduling enqueues a durable
	// provider_cancel (rail = nmi) intent and its River job in one transaction; the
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

	// Fetch-and-converge wake-ups on OpenRails' bound River producer.
	runtime.WebhookDispatcher.ConvergeEnqueuer = riverjobs.NewSubscriptionConvergeEnqueuer(runtime.RiverProducer)
	runtime.WebhookDispatcher.ObserveEnqueuer = riverjobs.ProviderObjectObserveEnqueuer{Client: runtime.RiverProducer}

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
	runtime.Recipients = identity.Notifier{Host: opts.Contacts, Kept: kept}
	runtime.Messages = &messages.Service{DB: database, Email: sender, Destinations: noticeChannels, Recipients: runtime.Recipients,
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

// initServices builds the runtime's domain services over the fields
// buildRuntime set: its database, lease pool, config, clock, rails, Stripe
// clients, FX rates and Solana price provider.
func (rt *Runtime) initServices(collectionResolver *money.MerchantCollectionAdapterBuilder, solanaRPCResolver *solanamodule.MerchantRPCBuilder, usernameResolver *identity.Customers) error {
	database, leaseDB, cfg, clock := rt.DB, rt.leaseDB, rt.Config, rt.Clock
	railConfigs, stripeClients := rt.RailConfigs, rt.StripeClients
	productService := catalog.NewProductService(database)
	priceService := catalog.NewPriceService(database)
	paymentService := payments.NewPaymentService(database, clock)
	entitlementService := entitlements.NewEntitlementService(database, clock)
	productAccessService := productaccess.NewService(database, clock)
	ledgerService := ledger.NewService(database, clock)
	moneyService := money.NewMoneyService(database, clock)
	ledgerService.SetUsageCollectibility(moneyService.CanCollectUsage)
	if cfg.HyperSwitch != (billing.HyperSwitchConfig{}) {
		if err := moneyService.SetHyperSwitchDeployment(cfg.HyperSwitch.APIBaseURL); err != nil {
			rt.Refuse("hyperswitch", fmt.Errorf("%w; HyperSwitch collection is off", err))
		}
	}
	metricsService := metrics.NewService(database)
	dashboardService := dashboard.NewService(database)

	solanaTransactionService := solanamodule.NewSolanaTransactionService(database, nil, cfg, priceService, rt.FXProvider, clock)
	solanaTransactionService.SetMerchantRPC(solanaRPCResolver)

	subscriptionLifecycleService := subscriptions.NewSubscriptionLifecycleService(
		database,
		productService,
		priceService,
		entitlementService,
		paymentService, // For creating Payment records on renewal
		clock,
	)
	subscriptionLifecycleService.SetConfig(cfg)

	subscriptionRepo := subscriptions.NewSubscriptionRepo(database, clock)

	// Price migrations push to Stripe and to NMI gateway schedules through
	// the per-merchant client resolver.
	priceMigrationService := subscriptions.NewPriceMigrationService(database, priceService, subscriptionRepo, merchantconfig.NewStore(database),
		&subscriptions.StripeService{StripeClients: stripeClients, Rails: railConfigs}, subscriptions.NewNMIPlanPusher(collectionResolver), clock)

	railPMService := paymentmethods.NewRailPaymentMethodService(database, clock)
	idempotencyService, err := idempotency.NewStore(database.Log, database, leaseDB, payment.IdempotencyTTL, payment.IdempotencyLease)
	if err != nil {
		return err
	}
	webhookClaims, err := idempotency.NewStore(database.Log, database, leaseDB, webhooks.WebhookClaimTTL, webhooks.WebhookClaimLease)
	if err != nil {
		return err
	}

	postures := controls.View{DB: database}
	userSubscriptionService := subscriptions.NewCustomerSubscriptionService(database.Log,
		subscriptionRepo,
		productService,
		priceService,
		paymentService,
		entitlementService,
		collectionResolver,
		postures,
		clock,
	)

	adminSubscriptionService := subscriptions.NewAdminSubscriptionService(
		subscriptionRepo,
		productService,
		priceService,
		entitlementService,
		paymentService,
		postures,
		clock,
	)
	adminSubscriptionService.StripeService = &subscriptions.StripeService{StripeClients: stripeClients, Rails: railConfigs}

	// Deliveries are claimed in Postgres; webhook_events is the applied fact.
	deduplicationService, err := webhooks.NewDeduplicationService(database.Log, webhookClaims, database)
	if err != nil {
		return err
	}
	webhookDispatcher := &webhooks.WebhookDispatcher{
		StripeClients:                stripeClients,
		DB:                           database,
		Clock:                        clock,
		PriceService:                 priceService,
		ProductService:               productService,
		SubscriptionRepo:             subscriptionRepo,
		PaymentService:               paymentService,
		SubscriptionLifecycleService: subscriptionLifecycleService,
		ProfileRepo:                  usernameResolver,
		DeduplicationService:         deduplicationService,
		RailConfigs:                  railConfigs,
		NMIResolver:                  collectionResolver,
		MoneyService:                 moneyService,
		Log:                          database.Log,
	}

	// Create purchase service for unified purchase endpoint
	purchaseService := payment.NewPurchaseService(database.Log,
		subscriptionRepo,
		productService,
		priceService,
		paymentService,
		entitlementService,
		railPMService,
		cfg,
		railConfigs,
		clock,
	)
	purchaseService.StripeClients = stripeClients
	purchaseService.StripeService.StripeClients = stripeClients
	purchaseService.SetSubscriptionLifecycleService(subscriptionLifecycleService)
	collectionService := payment.NewCollectionService(
		database,
		priceService,
		productService,
		purchaseService,
		solanaTransactionService,
		rt.FXProvider,
		rt.SolanaPriceProvider,
		cfg,
		railConfigs,
		clock,
	)
	webhookDispatcher.CollectionService = collectionService
	subscriptionLifecycleService.SetPreferredPSPs(collectionService.RenewalPSPs)

	// The poller settles through the collection service, the one
	// crediting path for Solana Pay purchases.
	solanaPayPoller := solanamodule.NewSolanaPayPoller(database, collectionService, clock)

	rt.SubscriptionRepo = subscriptionRepo
	rt.ProductService = productService
	rt.PriceService = priceService
	rt.PaymentService = paymentService
	rt.EntitlementService = entitlementService
	rt.ProductAccessService = productAccessService
	rt.RailPaymentMethodService = railPMService
	rt.SolanaPayPoller = solanaPayPoller
	rt.SolanaTransactionService = solanaTransactionService
	rt.CustomerSubscriptionService = userSubscriptionService
	rt.AdminSubscriptionService = adminSubscriptionService
	rt.PriceMigrationService = priceMigrationService
	rt.SubscriptionLifecycleService = subscriptionLifecycleService
	rt.DeduplicationService = deduplicationService
	rt.WebhookDispatcher = webhookDispatcher
	rt.PurchaseService = purchaseService
	rt.CollectionService = collectionService
	rt.Idempotency = idempotencyService
	rt.LedgerService = ledgerService
	rt.MoneyService = moneyService
	rt.MetricsService = metricsService
	rt.DashboardService = dashboardService
	return nil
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
