package app

import (
	"log/slog"
	"net/http"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/disputerules"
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
	"github.com/open-rails/openrails/internal/gatewaybackoff"
	"github.com/open-rails/openrails/internal/integrations/fx"
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/integrations/pyth"
	solanarpc "github.com/open-rails/openrails/internal/integrations/solana"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/abuse"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/commits"
	"github.com/open-rails/openrails/internal/modules/customersessions"
	"github.com/open-rails/openrails/internal/modules/dashboard"
	"github.com/open-rails/openrails/internal/modules/discounts"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/idempotency"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/modules/invoices/fulfil"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/modules/messages"
	"github.com/open-rails/openrails/internal/modules/metrics"
	"github.com/open-rails/openrails/internal/modules/payments"
	solanamodule "github.com/open-rails/openrails/internal/modules/solana"
	solanatokens "github.com/open-rails/openrails/internal/modules/solana/tokens"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/modules/tax"
	"github.com/open-rails/openrails/internal/modules/usagestreams"
	"github.com/open-rails/openrails/internal/modules/webhooks"
	"github.com/open-rails/openrails/internal/psphealth"
	"github.com/open-rails/openrails/internal/railresolve"
	nmirail "github.com/open-rails/openrails/internal/rails/nmi"
	riverjobs "github.com/open-rails/openrails/internal/river"
	"github.com/open-rails/openrails/internal/shared/iputil"
	"github.com/open-rails/openrails/internal/shared/timeutil"
	"github.com/open-rails/openrails/internal/shippingproviders"
	"github.com/open-rails/openrails/internal/signals"
	"github.com/open-rails/openrails/internal/taxproviders"
	"github.com/open-rails/openrails/network"
	netpostgres "github.com/open-rails/openrails/network/postgres"
)

const (
	riverDefaultQueueMaxWorkers = 10
	riverBillingQueueMaxWorkers = 20
	// riverConvergeQueueMaxWorkers bounds per-subscription and per-customer
	// converge jobs independently of billing work so roster-gap or import bursts
	// never starve billing workers or saturate provider rate limiters.
	riverConvergeQueueMaxWorkers = 4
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

func createPythClients(logger *slog.Logger, network func(context.Context) string) (solanamodule.TokenPriceProvider, *pyth.Client, error) {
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
		return nil, nil, fmt.Errorf("parse pyth max price age: %w", err)
	}
	client, err := pyth.NewClient(pyth.Config{
		HermesURL:        hermesURL,
		MaxPriceAge:      maxPriceAge,
		MaxConfidenceBPS: maxConfidenceBPS,
		PriceFeeds:       priceFeeds,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("create pyth client: %w", err)
	}
	return devnetParityPriceProvider{inner: client, network: network, Log: logger}, client, nil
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
	// The sibling <schema>_network schema is migrated ONLY when Network.Enabled is true.
	migrationPool, releaseMigrationPool, err := database.MigrationPool(ctx)
	if err == nil {
		mopts := migrate.Options{Schema: config.SchemaName(cfg), RiverSchema: config.RiverSchemaName(cfg), Chain: opts.Migrations, Logger: logger}
		if cfg.Database.SkipMigrations {
			err = migrate.Validate(ctx, migrationPool, mopts)
		} else {
			err = migrate.Apply(ctx, migrationPool, mopts)
		}
		if err == nil && cfg.Network.Enabled {
			netSchema := config.NetworkSchemaName(cfg)
			if cfg.Database.SkipMigrations {
				err = netpostgres.Validate(ctx, migrationPool, netSchema)
			} else {
				err = netpostgres.Migrate(ctx, migrationPool, netSchema)
			}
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
	nmiTransport := opts.NMITransport
	if nmiTransport == nil {
		nmiTransport = nmi.NewTransport()
	}
	nmiClients := &nmirail.NMIFactory{Gateway: endpoints.NMIGatewayURL, Postures: postures, Proofs: nmirail.NewPostureProofs(database), Transport: nmiTransport, Log: logger}
	// The ONE store-armed per-merchant credential builder
	// (invoice collection adapters, manual-rebill + cancel NMI clients).
	var custodianTransports custodians.Transports
	if opts.BasisTheoryTransport != nil {
		custodianTransports = custodianTransports.
			With(models.CustodianBasisTheory, opts.BasisTheoryTransport).
			With(models.CustodianPlatform, opts.BasisTheoryTransport)
	}
	collectionResolver := &checkout.MerchantCollectionAdapterBuilder{
		CustodianTransports: custodianTransports,
		Config:              cfg,
		DB:                  database,
		MerchantsFn:         merchantsFn,
		Log:                 logger,
	}
	// Per-merchant Solana RPC (poller, crank, intent verify legs,
	// request-plane transaction builds).
	solanaRPCResolver := &solanamodule.MerchantRPCBuilder{
		MerchantsFn: merchantsFn,
		Endpoint:    endpoints.SolanaRPCURL,
		Postures:    postures,
		Log:         logger,
	}
	solanaPriceProvider, pythClient, err := createPythClients(logger, solanaRPCResolver.Network)
	if err != nil {
		return nil, err
	}
	taxValuator := tax.PythValuator{
		Client:  pythClient,
		Network: solanaRPCResolver.Network,
	}
	taxRegistry := taxproviders.DefaultRegistry()
	taxEndpoints := map[string]string{}
	if endpoints.SphereAPIURL != "" {
		taxEndpoints[string(billing.TaxProviderSphere)] = endpoints.SphereAPIURL
	}
	if endpoints.AnrokAPIURL != "" {
		taxEndpoints[string(billing.TaxProviderAnrok)] = endpoints.AnrokAPIURL
	}
	if endpoints.NumeralAPIURL != "" {
		taxEndpoints[string(billing.TaxProviderNumeral)] = endpoints.NumeralAPIURL
	}
	if endpoints.AvalaraAPIURL != "" {
		taxEndpoints[string(billing.TaxProviderAvalara)] = endpoints.AvalaraAPIURL
	}
	if len(taxEndpoints) == 0 {
		taxEndpoints = nil
	}
	taxRouter := taxproviders.NewRouter(taxproviders.RouterOptions{
		Registry:  taxRegistry,
		Endpoints: taxEndpoints,
		Config: func(ctx context.Context, mid billing.MerchantID) (map[string]taxproviders.ProviderDoc, error) {
			if m := merchantsFn(); m != nil {
				return m.TaxProviderDocs(ctx, mid)
			}
			return nil, nil
		},
		Fallback: opts.TaxCalculator,
		Log:      logger,
	})
	shippingRegistry := shippingproviders.DefaultRegistry()
	shippingEndpoints := map[string]string{}
	if endpoints.EasyPostAPIURL != "" {
		shippingEndpoints[string(billing.ShippingProviderEasyPost)] = endpoints.EasyPostAPIURL
	}
	if len(shippingEndpoints) == 0 {
		shippingEndpoints = nil
	}
	shippingRouter := shippingproviders.NewRouter(shippingproviders.RouterOptions{
		Registry:  shippingRegistry,
		Endpoints: shippingEndpoints,
		Config: func(ctx context.Context, mid billing.MerchantID) (map[string]shippingproviders.ProviderDoc, error) {
			if m := merchantsFn(); m != nil {
				return m.ShippingProviderDocs(ctx, mid)
			}
			return nil, nil
		},
		Fallback: opts.ShippingCalculator,
		Log:      logger,
	})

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
	readinessDB, err := database.SeparatePool(ctx, 1)
	if err != nil {
		return nil, fmt.Errorf("readiness pool: %w", err)
	}
	defer func() {
		if buildErr != nil {
			_ = readinessDB.Close()
		}
	}()
	fxRates := fx.NewRates(logger, fx.NewSource(opts.FXTransport), clock.Now)
	// Usage holds and rate allowances' counts: in Redis, shared by every
	// replica, or in this process's memory on one node.
	var admission *admissionstate.Store
	if nilRedis(redisClient) {
		admission = admissionstate.New(nil)
	} else {
		admission = admissionstate.New(redisClient)
	}

	// Card-abuse guard: the captcha accelerator over the ledger below.
	// Always constructed and gated dynamically on live Captcha configuration
	// so enabling captcha via Vault takes effect immediately without restart.
	abuseState := abusestate.New(logger, redisClient)
	captchaStore := captcha.NewChallengeStore(logger, abuseState)
	cardAbuseGuard := abuse.NewCardAbuseGuard(logger, abuseState, captchaStore, abuse.DefaultCardAbuseConfig())

	// SEC-30: the card-testing ledger, in the abuse state.
	cardFailureLedger := abuse.NewFailureLedger(abuseState, clock, abuse.DefaultCardAbuseConfig())

	// Collection adapters arm PER MERCHANT from the armed rail
	// state at charge time — no boot adapter map exists anymore.
	moneyCharger := checkout.NewScopedCharger(database, nil)

	maxConns := 0
	if pool := database.Pool(); pool != nil && pool.Config() != nil {
		maxConns = int(pool.Config().MaxConns)
	}
	usageSyncGate := usagestreams.NewFairGate(maxConns)

	runtime := &Runtime{
		NoticeChannels: noticeChannels,
		Log:            logger,
		EventStore:     events,
		StripeClients:  stripeClients,
		// A loopback NMI gateway (Deps.ProviderEndpoints) reaches every NMI
		// client through the shared factory.
		NMIClients:  nmiClients,
		DB:          database,
		leaseDB:     leaseDB,
		readinessDB: readinessDB,
		RedisClient: redisClient,
		Config:      cfg,
		Clock:       clock,
		riverTime:   riverTime(opts.Clock),

		ProviderEndpoints: endpoints,
		// One proxy-aware client-IP resolver, built once from config
		// and Cloudflare's ranges.
		TrustedProxies:      iputil.ParseTrustedProxies(cfg.TrustedProxies),
		OutboundIPDetector:  opts.OutboundIPDetector,
		RailConfigs:         railConfigs,
		CustodianTransports: custodianTransports,
		CollectionResolver:  collectionResolver,
		SolanaRPCResolver:   solanaRPCResolver,
		// Decimals come from the SPL mint on-chain, read through the same
		// per-merchant chain reader and cached (mint decimals are immutable).
		SolanaMintDecimals:  solanamodule.NewMintDecimals(solanaRPCResolver.ChainReader()),
		SolanaPriceProvider: solanaPriceProvider,
		FXProvider:          fxRates,

		CardAbuseGuard:     cardAbuseGuard,
		AbuseState:         abuseState,
		Admission:          admission,
		UsageSyncGate:      usageSyncGate,
		CaptchaStore:       captchaStore,
		CardFailureLedger:  cardFailureLedger,
		MoneyCharger:       moneyCharger,
		TaxProviders:       taxRegistry,
		TaxCalculator:      taxRouter,
		TaxValuator:        taxValuator,
		ShippingProviders:  shippingRegistry,
		ShippingCalculator: shippingRouter,
	}
	database.SetTaxCalculator(taxRouter)
	database.SetTaxValuator(taxValuator)
	database.SetShippingCalculator(shippingRouter)
	// Arm the late-bound resolvers built above: they close over
	// runtimeRef, so every post-boot Merchants bind is visible immediately.
	runtimeRef = runtime
	collectionResolver.ConfigFn = runtime.EffectiveConfig
	cardAbuseGuard.SetEnabled(func() bool {
		eff := runtime.EffectiveConfig()
		return eff != nil && config.CaptchaEnabled(eff.Captcha)
	})
	moneyCharger.SetAdapterResolver(collectionResolver)
	runtime.DestructiveAdmissions = runtime.NewDestructiveAdmissions(clock)
	runtime.WireRails()
	collectionResolver.Rails = runtime.Rails
	collectionResolver.Custodians = runtime.Custodians
	if err := runtime.initServices(solanaRPCResolver, customers); err != nil {
		return nil, err
	}
	database.SetUsageLedger(runtime.LedgerService)
	runtime.LedgerService.SetAdmission(admission)
	// MRR and revenue-runoff reads are cached for metrics.CacheTTL (10
	// minutes): in Redis while it answers, in process memory otherwise.
	runtime.MetricsService.Cache(redisClient, clock.Now, func() bool { return abuseState.RedisErr() == nil }, abuseState.ReportRedisErr)

	var exported metric.Int64Counter
	if opts.Meter != nil {
		if exported, runtime.incidentDeliveryFailures, runtime.meterRegistration, err = signals.Export(opts.Meter.Meter("github.com/open-rails/openrails"), database); err != nil {
			return nil, fmt.Errorf("register the operator's metrics: %w", err)
		}
	}
	runtime.Signals = signals.NewCounter(database, clock, logger, exported)
	runtime.WebhookLiveness = &webhooks.Liveness{DB: database, Signals: runtime.Signals, Clock: clock, Log: logger}

	runtime.Disputes = disputes.New(database, clock)
	runtime.Disputes.Log = logger
	runtime.Disputes.Limits = runtime.disputeRatioLimit
	if runtime.WebhookDispatcher != nil {
		runtime.WebhookDispatcher.Disputes = runtime.Disputes
	}
	runtime.Disputes.Admissions, runtime.Disputes.Postures = runtime.DestructiveAdmissions, runtime.Posture()
	runtime.Disputes.Lifecycle = runtime.SubscriptionLifecycleService
	runtime.AdminSubscriptionService.SetDestructiveAdmissions(runtime.DestructiveAdmissions)
	runtime.PriceMigrationService.WithPushes(intents.PriceMigrationPushes{})
	runtime.EntitlementService.SetDestructiveAdmissions(runtime.DestructiveAdmissions)
	runtime.EntitlementService.SetOnAccessEnded(func(ctx context.Context, txDB *db.DB, customer uuid.UUID, product billing.ProductID, subscription billing.SubscriptionID, closedAt, now time.Time, reason models.AccessRevokeReason) error {
		return subscriptions.RecordAccessEnded(ctx, txDB, customer, product, subscription, closedAt, now, "admin_manual", subscriptions.EndReasonForAccessRevoke(reason))
	})
	runtime.Invoices.RegisterFulfilment(fulfil.KindAccess, entitlements.AccessFulfilmentHandler())
	runtime.Invoices.RegisterFulfilment(fulfil.KindCredit, ledger.CreditFulfilmentHandler())
	runtime.Invoices.RegisterFulfilment(fulfil.KindInstallment, commits.InstallmentFulfilmentHandler())
	runtime.Invoices.RegisterFulfilment(fulfil.KindTrueup, commits.TrueupFulfilmentHandler())
	runtime.Invoices.RegisterFulfilment(fulfil.KindRecurring, subscriptions.RecurringFulfilmentHandler(runtime.SubscriptionLifecycleService))
	runtime.Invoices.RegisterRenewalFulfilment(entitlements.RenewalFulfilmentHandler())
	if runtime.RailPaymentMethodService != nil {
		runtime.RailPaymentMethodService.CustodianTransports = custodianTransports
		runtime.RailPaymentMethodService.Rails = runtime.Rails
	}
	if runtime.PriceMigrationService != nil {
		runtime.PriceMigrationService.SetRails(runtime.Rails)
	}
	if err := runtime.wireMerchantConfig(ctx, opts.Vault, custodianTransports, opts.DeploymentConfigPins); err != nil {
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
	convergeEnqueuer := riverjobs.NewSubscriptionConvergeEnqueuer(runtime.RiverProducer)
	convergeEnqueuer.Now = runtime.riverNow()
	runtime.WebhookDispatcher.ConvergeEnqueuer = convergeEnqueuer
	runtime.WebhookDispatcher.ObserveEnqueuer = riverjobs.ProviderObjectObserveEnqueuer{Client: runtime.RiverProducer, Now: runtime.riverNow()}

	// Write-through provider intents. Producers post a durable intent and
	// execute it inline through the SAME registry/runner the scheduled
	// executor/verifier drains — one primitive, identical semantics.
	intentRunner := runtime.IntentRunner()
	runtime.Collector.SetIntents(intentRunner)
	// Card erasures route through the unified batch-first DeleteIntents producer:
	// owner/staff DELETE runs inline, while retention sweeps and merchant purge
	// enqueue durable background work finished by the worker runner.
	if runtime.RailPaymentMethodService != nil {
		runtime.RailPaymentMethodService.DeleteIntents = &intents.PaymentMethodDeleteThrough{Runner: intentRunner}
		runtime.RailPaymentMethodService.CardVaults = &nmirail.CardVaultThrough{Runner: intentRunner}
	}
	if runtime.Merchants != nil {
		runtime.Merchants.WithPlatformCredentialEraser(runtime.PlatformCredentialEraser())
	}
	// User/admin payment-method swaps route through the durable
	// nmi_payment_source_update intent (ambiguity ⇒ pending_verify, never a
	// silent local↔remote split).
	runtime.PaymentSourceUpdateIntents = &intents.PaymentSourceUpdateThrough{Runner: intentRunner, DB: database}
	runtime.Invoices.Swaps = runtime.PaymentSourceUpdateIntents
	runtime.Contacts = directory
	runtime.Messages = &messages.Service{DB: database, Destinations: noticeChannels,
		Profiles: merchantconfig.NewStore(database), Clock: clock, Log: logger}

	// Initialize the opt-in deployment-global network service ONLY when enabled.
	if cfg.Network.Enabled {
		netStore, err := netpostgres.NewStore(opts.PGXPool, netpostgres.Options{
			Schema: config.NetworkSchemaName(cfg),
			Vault:  opts.Network.Vault,
			Now:    clock.Now,
		})
		if err != nil {
			return nil, fmt.Errorf("initialise network store: %w", err)
		}
		netSvc, err := network.NewService(network.ServiceOptions{
			Store: netStore,
			Vault: opts.Network.Vault,
			Terms: opts.Network.Terms,
			Now:   clock.Now,
		})
		if err != nil {
			return nil, fmt.Errorf("initialise network service: %w", err)
		}
		runtime.Network = netSvc
		runtime.NetworkAuth = opts.Network.Auth
	}

	// Every instance paces each NMI account on one schedule in Redis, and
	// shares NMI/Stripe/Solana 429/301 backoff windows (plus NMI bulk throttle
	// cooldowns) across replicas without per-request Redis I/O on Stripe/Solana.
	if abuseState.UsesRedis() {
		runtime.unshareNMIPacing = nmi.SharePacing(abuseState)
		sharedBackoff := gatewaybackoff.NewCached(gatewaybackoff.NewSlotStore(abuseState), gatewaybackoff.DefaultPollInterval)
		runtime.unshareNMIBackoff = nmi.ShareBackoff(sharedBackoff)
		runtime.unshareStripeBackoff = stripeapi.ShareBackoff(sharedBackoff)
		runtime.unshareSolanaBackoff = solanarpc.ShareBackoff(sharedBackoff)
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
func (rt *Runtime) initServices(solanaRPCResolver *solanamodule.MerchantRPCBuilder, usernameResolver *identity.Customers) error {
	database, leaseDB, cfg, clock := rt.DB, rt.leaseDB, rt.Config, rt.Clock
	railConfigs := rt.RailConfigs
	productService := catalog.NewProductService(database)
	priceService := catalog.NewPriceService(database)
	paymentService := payments.NewPaymentService(database, clock)
	entitlementService := entitlements.NewEntitlementService(database, clock)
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
	subscriptionLifecycleService.SetConfigFunc(rt.EffectiveConfig)

	subscriptionRepo := subscriptions.NewSubscriptionRepo(database, clock)

	// Price migrations push to Stripe and to NMI gateway schedules through
	// the rail registry (bound by WireRails).
	priceMigrationService := subscriptions.NewPriceMigrationService(database, priceService, subscriptionRepo, merchantconfig.NewStore(database), nil, clock)

	railPMService := payments.NewRailPaymentMethodService(database, clock)
	railPMService.DirectCard = config.DirectCardEnabled(cfg)
	railPMService.DirectCardFn = func() bool { return config.DirectCardEnabled(rt.EffectiveConfig()) }
	invoicesService := invoices.New(database, subscriptionLifecycleService, clock)
	idempotencyService, err := idempotency.NewStore(database.Log, database, leaseDB, checkout.IdempotencyTTL, checkout.IdempotencyLease)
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

	var hyperSwitchDeployment string
	if cfg.HyperSwitch != (billing.HyperSwitchConfig{}) {
		if canonical, err := custodians.CanonicalDeploymentURL(cfg.HyperSwitch.APIBaseURL); err != nil {
			rt.Refuse("hyperswitch", fmt.Errorf("%w; HyperSwitch collection is off", err))
		} else {
			hyperSwitchDeployment = canonical
		}
	}

	breakerOpts := []psphealth.BreakerOption{psphealth.WithClock(clock)}
	if rt.AbuseState != nil {
		breakerOpts = append(breakerOpts, psphealth.WithSharedStore(rt.AbuseState))
	}
	pspBreaker := psphealth.NewBreaker(breakerOpts...)

	checkouts, collector := checkout.New(checkout.Deps{
		DB:                    database,
		Clock:                 clock,
		Config:                cfg,
		ConfigFn:              rt.EffectiveConfig,
		Log:                   database.Log,
		Products:              productService,
		Prices:                priceService,
		Subscriptions:         subscriptionRepo,
		Lifecycle:             subscriptionLifecycleService,
		Payments:              paymentService,
		Entitlements:          entitlementService,
		RailMethods:           railPMService,
		Invoices:              invoicesService,
		Rails:                 railConfigs,
		RailsRegistry:         rt.Rails,
		Custodians:            rt.Custodians,
		CustodianTransports:   rt.CustodianTransports,
		Merchants:             func() *merchants.Service { return rt.Merchants },
		Posture:               rt.Posture(),
		PSPDisarmed:           rt.PSPPostureDisarmed,
		Breaker:               pspBreaker,
		CardFailures:          rt.CardFailureLedger,
		DestructiveAdmissions: rt.DestructiveAdmissions,
		// Redirect PSPs and bank challenges come back to the payment page itself.
		CheckoutOrigin:        rt.CheckoutOrigin,
		ReturnOrigins:         rt.ReturnOrigins,
		HyperSwitchDeployment: hyperSwitchDeployment,
		SolanaTransactions:    solanaTransactionService,
		FX:                    rt.FXProvider,
		TokenPrices:           rt.SolanaPriceProvider,
		SolanaMintDecimals:    rt.SolanaMintDecimals,
		SolanaMintInfo:        solanaRPCResolver.ChainReader(),
	})

	ledgerService := ledger.NewService(database, collector.CanCollectUsage, clock)
	ledgerService.SetDraftConsolidator(func(ctx context.Context, q *gen.Queries, in ledger.ConsolidateDraftInput) (ledger.ConsolidateDraftResult, error) {
		txDB := database.InTx(q)
		res, err := subscriptions.ConsolidateSubscriptionsTx(
			ctx, txDB, in.MerchantID, in.CustomerID, in.Currency, in.InvoiceID, in.PeriodEndsAt, in.Now,
		)
		if err != nil {
			return ledger.ConsolidateDraftResult{}, err
		}
		commitTotal, commitAllocs, err := commits.ConsolidatePostpaidInstallmentsTx(
			ctx, q, in.MerchantID, in.CustomerID, in.Currency, in.InvoiceID, in.PeriodEndsAt, in.Now,
		)
		if err != nil {
			return ledger.ConsolidateDraftResult{}, err
		}
		res.AddedTotal += commitTotal
		res.Allocations = append(res.Allocations, commitAllocs...)
		return res, nil
	})
	ledgerService.SetConsolidatedTaxPrecomputer(func(ctx context.Context, subscriptionID uuid.UUID, at time.Time) (*tax.Precomputed, error) {
		sub, err := subscriptions.NewSubscriptionRepo(database).GetByID(ctx, subscriptionID)
		if err != nil {
			return nil, err
		}
		return subscriptions.PrecomputeRenewalExternalTax(ctx, database, sub, at)
	})

	// Deliveries are claimed in Postgres; webhook_events is the applied fact.
	deduplicationService, err := webhooks.NewDeduplicationService(database.Log, webhookClaims, database)
	if err != nil {
		return err
	}
	webhookDispatcher := &webhooks.WebhookDispatcher{
		Rails:                        rt.Rails,
		Custodians:                   rt.Custodians,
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
		Collector:                    collector,
		Log:                          database.Log,
	}

	subscriptionLifecycleService.SetPreferredPSPs(collector.RenewalPSPs)

	// The poller settles through the collector, the one crediting path for
	// Solana Pay purchases.
	solanaPayPoller := solanamodule.NewSolanaPayPoller(database, collector, clock)
	solanaPayPoller.SetMerchantRPC(solanaRPCResolver)

	rt.SubscriptionRepo = subscriptionRepo
	rt.ProductService = productService
	rt.PriceService = priceService
	rt.CustomerPriceOverrides = catalog.NewCustomerPriceOverrideService(database, clock)
	rt.PaymentService = paymentService
	rt.EntitlementService = entitlementService
	rt.RailPaymentMethodService = railPMService
	rt.SolanaPayPoller = solanaPayPoller
	rt.SolanaTransactionService = solanaTransactionService
	rt.CustomerSubscriptionService = userSubscriptionService
	rt.AdminSubscriptionService = adminSubscriptionService
	rt.PriceMigrationService = priceMigrationService
	rt.SubscriptionLifecycleService = subscriptionLifecycleService
	rt.DeduplicationService = deduplicationService
	rt.WebhookDispatcher = webhookDispatcher
	rt.Invoices = invoicesService
	rt.Checkouts = checkouts
	rt.Collector = collector
	rt.Idempotency = idempotencyService
	rt.LedgerService = ledgerService
	rt.MetricsService = metricsService
	rt.DashboardService = dashboardService
	rt.CustomerSessions = customersessions.NewService(rt.Log, database, clock)
	rt.Discounts = discounts.NewService(database, clock)
	rt.Commits = commits.NewService(database, clock)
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
