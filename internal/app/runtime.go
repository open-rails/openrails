package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/metric"

	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/disputes"
	"github.com/open-rails/openrails/internal/notificationinbox"
	"github.com/open-rails/openrails/internal/replicaset"

	"github.com/open-rails/openrails/internal/abusestate"
	"github.com/open-rails/openrails/internal/admissionstate"
	"github.com/open-rails/openrails/internal/captcha"
	"github.com/open-rails/openrails/internal/deploymentdocs"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/identity"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/vaultconn"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit/auth"
	riverhelpers "github.com/open-rails/helpers/river"
	redis "github.com/redis/go-redis/v9"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivertype"

	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/integrations/fx"
	solanaint "github.com/open-rails/openrails/internal/integrations/solana"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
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
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/modules/messages"
	"github.com/open-rails/openrails/internal/modules/metrics"
	"github.com/open-rails/openrails/internal/modules/payments"
	solanamodule "github.com/open-rails/openrails/internal/modules/solana"
	"github.com/open-rails/openrails/internal/modules/solana/recurring"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/modules/tax"
	"github.com/open-rails/openrails/internal/modules/usagestreams"
	"github.com/open-rails/openrails/internal/modules/webhooks"
	"github.com/open-rails/openrails/internal/providerposture"
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/rails"
	nmirail "github.com/open-rails/openrails/internal/rails/nmi"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/iputil"
	"github.com/open-rails/openrails/internal/shippingproviders"
	"github.com/open-rails/openrails/internal/signals"
	"github.com/open-rails/openrails/internal/taxproviders"
	"github.com/open-rails/openrails/network"
)

// Runtime aggregates infrastructure clients and application services.
type Runtime struct {
	// Log receives everything the graph logs.
	Log              *slog.Logger
	billingServiceMu sync.Mutex
	billingService   atomic.Pointer[any]
	solanaBalances   solanaint.BalanceCache
	// DestructiveAdmissions owns logical command limits and persistent incidents.
	DestructiveAdmissions *destructive.Admissions
	// providerPosture holds the PSP credentials verified at load; Ready
	// reports any that are disarmed or still unknown.
	providerPosture providerposture.Tracked
	// background owns goroutines that reconnect optional providers; Close
	// stops them first.
	background backgroundTasks
	// refusals are what the engine serves without (Refuse).
	refusals refusals
	// heldWatch starts the held PSP watch once (WatchHeldPSPs).
	heldWatch sync.Once
	// postureWait is what StartProviderPosture's last pass left unknown; Ready
	// counts a waiting PSP only while the registry holds no verdict for it.
	postureWait atomic.Pointer[postureWait]
	// Rails and Custodians are the unified runtime capability registries.
	Rails      *rails.Registry
	Custodians *custodians.Registry

	// NMIClients is the single PSP-scoped NMI client factory.
	NMIClients *nmirail.NMIFactory

	StripeClients *stripeapi.Factory
	DB            *db.DB
	// EventStore is the ClickHouse event store (Deps.ClickHouse); nil turns
	// usage, allowances and admissions off (RequireEventStore).
	EventStore *eventstore.Store
	// leaseDB is the small pool claim renewals use: idempotency and webhook
	// claims.
	leaseDB *db.DB
	// readinessDB lets health probes reach PostgreSQL while the request pool is busy.
	readinessDB *db.DB
	RedisClient redis.UniversalClient
	Config      *billing.Config
	// ProviderEndpoints are the loopback fakes the provider clients reach
	// (Deps.ProviderEndpoints); zero, the providers.
	ProviderEndpoints billing.ProviderEndpoints

	// declared are the merchants Config declares (DeclareMerchants).
	declared atomic.Pointer[declaredMerchants]

	// TrustedProxies is the boot-configured proxy-aware client-IP resolver,
	// built once from billing.Config.TrustedProxies. A nil/empty
	// resolver trusts nothing (raw socket peer only). Every consumer that
	// needs "the request's real client IP" — rate-limit subject keys, abuse
	// tracking, webhook IPAddress recording, the CCBill IP allowlist —
	// resolves through this ONE instance instead of reading
	// RemoteAddr/X-Forwarded-For itself.
	TrustedProxies *iputil.TrustedProxies
	// OutboundIPDetector lazily infers this server's public IPv4 egress when
	// outbound_ips is unset; nil disables external lookups (such as in tests).
	OutboundIPDetector *iputil.OutboundIPDetector

	Clock clockwork.Clock
	// riverTime is River's clock beside a host's test clock; nil, River's own.
	riverTime rivertype.TimeGenerator
	// Contacts is who customers are: the host's directory (embedded
	// Deps.UserInfo) with the kept copy behind it, else the kept copy that
	// imports and verified token claims fill.
	Contacts identity.Directory
	// RiverProducer inserts jobs: OpenRails' own client once bound, else the
	// insert-only client New binds in the same schema.
	RiverProducer  *river.Client[pgx.Tx]
	insertProducer *river.Client[pgx.Tx]
	RiverClient    *river.Client[pgx.Tx]

	SubscriptionRepo         *subscriptions.SubscriptionRepo
	ProductService           *catalog.ProductService
	PriceService             *catalog.PriceService
	CustomerPriceOverrides   *catalog.CustomerPriceOverrideService
	PaymentService           *payments.PaymentService
	RailPaymentMethodService *payments.RailPaymentMethodService
	// PriceMigrationService moves subscribers to another price at their
	// renewal.
	PriceMigrationService *subscriptions.PriceMigrationService
	// PaymentSourceUpdateIntents routes NMI payment-method swaps through the
	// durable nmi_payment_source_update intent (write-through). Set by the
	// composition root alongside the other write-through producers.
	PaymentSourceUpdateIntents *intents.PaymentSourceUpdateThrough

	CustomerSubscriptionService *subscriptions.CustomerSubscriptionService
	AdminSubscriptionService    *subscriptions.AdminSubscriptionService
	// Messages sends customers their billing messages.
	Messages *messages.Service
	// NoticeChannels are where each merchant's customer notices go.
	NoticeChannels *notificationinbox.Channels

	EntitlementService *entitlements.EntitlementService
	LedgerService      *ledger.Service
	// MetricsService is the merchant analytics query engine.
	MetricsService *metrics.Service
	// Disputes records disputes and fraud warnings and evaluates the card
	// networks' monitoring programs.
	Disputes *disputes.Service
	// DashboardService is the merchant's saved dashboard layout.
	DashboardService *dashboard.Service
	// CheckoutOrigin is where a server serving the payment page
	// serves it; merchant invoices take a purchase only when it is set.
	checkoutOrigin atomic.Pointer[string]
	// paymentDomains are the (PSP, host) registrations known queued.
	paymentDomains sync.Map
	// consoleURL prefixes the links incident notices carry; unset, a link
	// is a path the console resolves.
	consoleURL atomic.Pointer[string]
	// Signals sums this process's counted signals and adds them every few
	// seconds.
	Signals *signals.Counter
	// incidentDeliveryFailures counts critical delivery outcomes on Deps.Meter.
	incidentDeliveryFailures metric.Int64Counter
	// meterRegistration is the open-incidents callback on Deps.Meter,
	// unregistered at Close.
	meterRegistration metric.Registration
	// WebhookLiveness records what verifying each webhook found about its
	// source. Nil-safe: recording never fails a webhook.
	WebhookLiveness *webhooks.Liveness
	// CustomerSessions manages short-lived opaque browser customer sessions
	// (csess_) stored as SHA-256 hashes in PostgreSQL.
	CustomerSessions *customersessions.Service
	// Discounts manages reusable discounts and customer-facing promo codes.
	Discounts *discounts.Service
	// Commits manages prepaid credit and postpaid minimum spend commitments.
	Commits *commits.Service
	// TaxProviders is the registry of external tax provider drivers.
	TaxProviders *taxproviders.Registry
	// TaxCalculator is the runtime external tax engine (MerchantTaxRouter
	// delegating to per-merchant Vault tax_providers/<key> with fallback to
	// Deps.TaxCalculator).
	TaxCalculator billing.TaxCalculator
	// TaxValuator converts non-fiat settlement currencies (e.g. SOL) to USD at
	// sale time for external tax calculation.
	TaxValuator tax.AssetValuator
	// ShippingProviders is the registry of external shipping provider drivers.
	ShippingProviders *shippingproviders.Registry
	// ShippingCalculator is the runtime external shipping engine
	// (MerchantShippingRouter delegating to per-merchant Vault
	// shipping_providers/<key> with fallback to Deps.ShippingCalculator and
	// ShippingSettings.Webhook).
	ShippingCalculator billing.ShippingCalculator
	// Network is the opt-in deployment-global customer profile service; nil
	// whenever Config.Network.Enabled is false.
	Network *network.Service
	// NetworkAuth authenticates callers on /v1/network/* routes when
	// Config.Network.Enabled is true; nil when disabled.
	NetworkAuth auth.Authenticator
	// CustodianTransports holds optional test HTTP transports for custodian
	// adapters wired by the composition root.
	CustodianTransports custodians.Transports

	MoneyCharger *checkout.ScopedCharger
	Merchants    *merchants.Service
	// Vault is the runtime's Vault connection: the merchant configuration
	// mount when one is named, and Transit signing.
	Vault *vaultconn.Connection
	// MerchantConfig is every merchant's configuration, from a file or
	// Vault, cached in memory.
	MerchantConfig *merchantdocs.Cache
	// DeploymentConfig is the deployment's runtime configuration, from Vault
	// KV v2 merged under config/env pins, hot-reloaded across replicas.
	DeploymentConfig       *deploymentdocs.Cache
	deploymentConfigListen sync.Once
	// hostDeps are the dependencies the host supervises (ReportDependency).
	hostDepsMu sync.Mutex
	hostDeps   []hostDependency

	// configMu guards configReady and configServing (EnsureMerchantsService).
	configMu      sync.Mutex
	configReady   bool
	configServing bool
	// CollectionResolver is the ONE store-armed per-merchant
	// credential resolver (invoice collection adapters + NMI clients for rebills,
	// cancels, refunds and admin actions).
	CollectionResolver *checkout.MerchantCollectionAdapterBuilder
	// RailConfigs is the ONE rail resolution seam: every
	// decision-time rail credential/armed-state read resolves the ctx
	// merchant's psps row + scoped secrets through it.
	RailConfigs railresolve.Source

	SolanaPayPoller          *solanamodule.SolanaPayPoller
	SolanaTransactionService *solanamodule.SolanaTransactionService
	// SolanaRPCResolver is the store-armed per-merchant RPC builder
	// for the process-wide Solana services (poller, crank, intent verify legs,
	// request-plane chain reads): merchant rail-account settings are the ONLY
	// credential plane.
	SolanaRPCResolver *solanamodule.MerchantRPCBuilder
	// SolanaMintDecimals reads SPL mint decimals from the chain and caches them.
	// The chain is the source of truth for decimals — merchants do not
	// declare them — so every micros->base-units conversion sources its shift
	// here. Armed over SolanaRPCResolver's merchant-scoped chain reader.
	SolanaMintDecimals  *solanamodule.MintDecimals
	SolanaPriceProvider solanamodule.TokenPriceProvider
	// FXProvider holds live FX rates in memory, refreshed from the process's
	// first cross-currency quote until Close.
	FXProvider *fx.Rates
	// SolanaCrankers are the deployment's listed crankers; nil with none.
	SolanaCrankers *recurring.Crankers
	// SolanaCranker drives recurring Solana pulls. Injected by the
	// composition root once the merchant secret store is available; nil -> the
	// cranker worker log-and-skips.
	SolanaCranker *recurring.CrankService
	// SolanaPlanService publishes on-chain recurring plans. Injected by
	// the composition root alongside the cranker; nil -> recurring is not
	// configured.
	SolanaPlanService *recurring.PlanService
	// SolanaPrepareCancelService builds the unsigned on-chain cancel transaction a
	// subscriber signs to trustlessly revoke a recurring Solana subscription.
	// Injected alongside the other recurring services; nil -> the handler
	// returns 503 (recurring not configured).
	SolanaPrepareCancelService *recurring.PrepareCancelService
	// SolanaPrepareTierChangeService builds the SINGLE ATOMIC co-signed tier-change
	// transaction (cancel-old + subscribe-new [+ prorated transfer for an upgrade])
	// a subscriber signs to change tier on an existing Solana subscription.
	// Injected alongside the other recurring services; nil -> the prepare handler
	// returns 503 (recurring not configured).
	SolanaPrepareTierChangeService *recurring.PrepareTierChangeService

	SubscriptionLifecycleService *subscriptions.SubscriptionLifecycleService
	WebhookDispatcher            *webhooks.WebhookDispatcher
	DeduplicationService         *webhooks.DeduplicationService

	Collector *checkout.Collector
	// Invoices are purchases.
	Invoices  *invoices.Service
	Checkouts *checkout.Service
	// Idempotency claims request keys.
	Idempotency *idempotency.Store

	// CardAbuseGuard escalates repeated card-charge failures to a captcha, and
	// to a captcha for everyone while the ledger reports an attack. Nil
	// without a captcha (safe no-op).
	CardAbuseGuard *abuse.CardAbuseGuard
	// AbuseState is the process's one store of rate-limit windows, admin
	// lockouts, captcha challenges, card-testing declines and provider pacing
	// slots: in Redis, else in memory.
	AbuseState *abusestate.Store
	// Admission keeps usage holds and rate limits' counts: in Redis, else in
	// memory.
	Admission *admissionstate.Store
	// UsageSyncGate provides work-conserving multi-tenant concurrency isolation
	// for usage stream syncs, sized from the PostgreSQL pool.
	UsageSyncGate *usagestreams.FairGate
	// CaptchaStore is the process's one captcha challenge store, shared by the
	// card-abuse guard and every HTTP surface so a solve clears it everywhere.
	CaptchaStore *captcha.ChallengeStore
	// CardFailureLedger is the card-testing ledger (SEC-30), counted in
	// AbuseState.
	CardFailureLedger *abuse.FailureLedger
	// unshareNMIPacing detaches AbuseState from NMI's pacing at Close.
	unshareNMIPacing func()
	// unshareNMIBackoff, unshareStripeBackoff, and unshareSolanaBackoff detach
	// AbuseState from shared gateway 429 backoff coordination at Close.
	unshareNMIBackoff    func()
	unshareStripeBackoff func()
	unshareSolanaBackoff func()

	riverCompositionMu sync.Mutex
	riverClosed        atomic.Bool
	// replica is this process in the database's replica set (JoinReplicaSet).
	replica *replicaset.Member
	// riverWorkers are the workers the composition registered.
	riverWorkers           []any
	riverCompositionFailed bool
	riverStarted           bool
	workerConsumerRunning  atomic.Bool
	// DeferredDeletes is the SYSTEM-origin deferred NMI-delete scheduler: it
	// enqueues a durable provider_cancel intent, which its own River
	// job runs. The dunning worker threads it into its per-run lifecycle so terminal
	// cancellations schedule the rail-side delete through the ONE
	// mechanism (no inline deletes). User-asked cancellations use a separate
	// user-origin instance wired into CustomerSubscriptionService.
	DeferredDeletes subscriptions.ProviderCancelScheduler
	// Verifier reads unverified subscriptions from their provider as soon as
	// they become unverified; started with the billing workers.
	Verifier *reconcile.Verifier
	// changes are the watchers of committed merchant changes.
	changes merchantChanges
	// customerErasureHooks run after a merchant customer is erased.
	customerErasureMu    sync.RWMutex
	customerErasureHooks []func(context.Context, billing.MerchantID, billing.CustomerID) error
	// heldMailCounter reports how many customer emails remain held for a merchant.
	heldMailCounterMu sync.RWMutex
	heldMailCounter   func(context.Context, billing.MerchantID) (int64, error)
}

// MerchantConfigManageable reports whether merchant configuration can change at
// runtime: Vault holds it. A file is read-only.
func (r *Runtime) MerchantConfigManageable() bool {
	return r != nil && r.Config != nil && config.MerchantConfigKVMount(r.Config) != ""
}

// declaredMerchants are the merchants Config declares: their ids, and the
// one each declared issuer (and tenant) binds.
type declaredMerchants struct {
	ids     []billing.MerchantID
	issuers map[IssuerTenant]billing.MerchantID
}

// IssuerTenant is a declared merchant's Issuer and one of its Tenants;
// Tenant is empty for a merchant that takes every user of its issuer.
type IssuerTenant struct{ Issuer, Tenant string }

// DeclareMerchants records the merchants Config declares, before routes or
// workers run: ids in declaration order, and for each MerchantDeclaration's
// Issuer and each of its Tenants the merchant its credentials are bound to.
// Nothing else binds a request to a merchant by default.
func (r *Runtime) DeclareMerchants(ids []billing.MerchantID, issuers map[IssuerTenant]billing.MerchantID) {
	r.declared.Store(&declaredMerchants{ids: slices.Clone(ids), issuers: maps.Clone(issuers)})
}

// DeclaredMerchants are the merchants Config declares; none on a standalone
// server, whose merchants are provisioned at run time.
func (r *Runtime) DeclaredMerchants() []billing.MerchantID {
	if r == nil {
		return nil
	}
	if d := r.declared.Load(); d != nil {
		return slices.Clone(d.ids)
	}
	return nil
}

// IssuerMerchant is the merchant that declares issuer as its own, naming
// tenant or no tenants: every credential of that issuer and tenant bound to
// no scope acts at it. New refuses a set where two could match.
func (r *Runtime) IssuerMerchant(issuer, tenant string) (billing.MerchantID, bool) {
	if r == nil || issuer == "" {
		return billing.MerchantID{}, false
	}
	d := r.declared.Load()
	if d == nil {
		return billing.MerchantID{}, false
	}
	id, ok := d.issuers[IssuerTenant{issuer, tenant}]
	if !ok {
		id, ok = d.issuers[IssuerTenant{Issuer: issuer}]
	}
	return id, ok && !id.IsZero()
}

// MerchantIssuer is the Issuer the merchant declares, "" without one.
func (r *Runtime) MerchantIssuer(mid billing.MerchantID) string {
	if r == nil {
		return ""
	}
	if d := r.declared.Load(); d != nil {
		for key, id := range d.issuers {
			if id == mid {
				return key.Issuer
			}
		}
	}
	return ""
}

// EmbedOrigins are merchant mid's checkout.embed_origins, its own sites.
func (r *Runtime) EmbedOrigins(ctx context.Context, mid billing.MerchantID) ([]string, error) {
	if r == nil || r.Merchants == nil {
		return nil, nil
	}
	_, settings, err := r.Merchants.MerchantSettings(merchant.WithID(ctx, mid), mid)
	if err != nil {
		return nil, err
	}
	return merchantconfig.EmbedOrigins(settings), nil
}

// ReturnOrigins are the exact origins merchant mid's return URLs may name
// (config.ReturnOrigins): the billing origin, its declared Issuer's and its
// checkout.embed_origins.
func (r *Runtime) ReturnOrigins(ctx context.Context, mid billing.MerchantID) ([]string, error) {
	embed, err := r.EmbedOrigins(ctx, mid)
	if err != nil {
		return nil, err
	}
	var cfg *billing.Config
	if r != nil {
		cfg = r.Config
	}
	return config.ReturnOrigins(cfg, r.MerchantIssuer(mid), embed), nil
}

// Close gracefully shuts down runtime resources.
func (r *Runtime) Close(ctx context.Context) error {
	if r == nil {
		return nil
	}
	r.riverCompositionMu.Lock()
	if r.riverClosed.Load() {
		r.riverCompositionMu.Unlock()
		return nil
	}
	r.riverClosed.Store(true)
	r.riverCompositionMu.Unlock()

	r.background.stop()
	if r.LedgerService != nil {
		r.LedgerService.CloseViews()
	}
	if r.meterRegistration != nil {
		_ = r.meterRegistration.Unregister()
	}
	r.leaveReplicaSet()
	var errs []error
	if r.Vault != nil {
		defer r.Vault.Close()
	}
	if r.MerchantConfig != nil {
		defer r.MerchantConfig.Close()
	}
	if r.DeploymentConfig != nil {
		defer r.DeploymentConfig.Close()
	}

	if r.Verifier != nil {
		r.Verifier.Close()
	}

	if r.FXProvider != nil {
		r.FXProvider.Close()
	}

	// Stop Solana Pay poller
	if r.SolanaPayPoller != nil {
		r.Log.DebugContext(ctx, "Stopping Solana Pay poller...")
		r.SolanaPayPoller.Stop()
	}

	if r.RiverClient != nil && r.riverStarted {
		r.workerConsumerRunning.Store(false)
		r.Log.InfoContext(ctx, "Stopping River background workers...")
		if err := r.RiverClient.Stop(ctx); err != nil {
			// Stop may return before workers finish when ctx is canceled.
			// Join cancellation before closing worker pools or attached services.
			if stopErr := r.RiverClient.StopAndCancel(context.Background()); stopErr != nil {
				errs = append(errs, fmt.Errorf("cancel River workers: %w", stopErr))
			}
			// During shutdown, Stop can surface context cancellation if the passed ctx is canceled.
			// Treat this as an expected shutdown condition.
			if !errors.Is(err, context.Canceled) {
				errs = append(errs, fmt.Errorf("failed to stop River client: %w", err))
			}
		}
		r.riverStarted = false
	}
	if r.unshareNMIPacing != nil {
		r.unshareNMIPacing()
	}
	if r.unshareNMIBackoff != nil {
		r.unshareNMIBackoff()
	}
	if r.unshareStripeBackoff != nil {
		r.unshareStripeBackoff()
	}
	if r.unshareSolanaBackoff != nil {
		r.unshareSolanaBackoff()
	}
	if r.leaseDB != nil {
		_ = r.leaseDB.Close()
		r.leaseDB = nil
	}
	if r.readinessDB != nil {
		_ = r.readinessDB.Close()
	}
	if r.DB != nil {
		if err := r.DB.Close(); err != nil {
			errs = append(errs, fmt.Errorf("failed to close db: %w", err))
		}
	}
	if len(errs) == 0 {
		return nil
	}
	return fmt.Errorf("failed to close some resources: %v", errs)
}

// InitRiver binds OpenRails' own River client, without starting it, in its
// River schema, which runtime construction migrated; it runs no DDL. A
// process that only serves HTTP queues through the insert-only producer New
// bound; StartWorkers starts the client.
func (r *Runtime) InitRiver(ctx context.Context) error { return r.InitRiverWith(ctx, nil) }

// InitRiverWith is InitRiver with adjust applied to the client's config
// first; OpenRails fills only what adjust left unset. Tests tune it here.
func (r *Runtime) InitRiverWith(ctx context.Context, adjust func(*river.Config)) error {
	r.riverCompositionMu.Lock()
	switch {
	case r.riverClosed.Load():
		r.riverCompositionMu.Unlock()
		return fmt.Errorf("client is closed")
	case r.riverCompositionFailed:
		r.riverCompositionMu.Unlock()
		return fmt.Errorf("River composition failed; recreate the client")
	case r.RiverClient != nil:
		r.riverCompositionMu.Unlock()
		return nil
	}
	r.riverCompositionMu.Unlock()
	if r.DB == nil || r.DB.Pool() == nil {
		return fmt.Errorf("River requires the runtime PostgreSQL pool")
	}
	// Behind a transaction pooler River works through the pool and listens
	// on a direct session.
	cfg := &river.Config{
		Logger:                      logx.River(r.Log),
		CompletedJobRetentionPeriod: 4 * time.Hour,
		Test:                        river.TestConfig{Time: r.riverTime},
	}
	if adjust != nil {
		adjust(cfg)
	}
	cfg.Schema = r.riverSchema()
	_, err := riverhelpers.NewWithSession(ctx, r.DB.Pool(), r.DB.SessionConfig(), cfg, r.riverJobs())
	return err
}

// RunWorkers runs StartWorkers until ctx is done.
func (r *Runtime) RunWorkers(ctx context.Context) error {
	stop, err := r.StartWorkers(ctx)
	if err != nil {
		return err
	}
	<-ctx.Done()
	stop()
	return ctx.Err()
}

// StartWorkers starts OpenRails' work and returns once it runs: its own
// River client and the non-River loops (the Solana Pay poller, payment
// protection's wake). ctx bounds the workers' lifetime; stop joins the loops.
func (r *Runtime) StartWorkers(ctx context.Context) (stop func(), err error) {
	if r == nil {
		return nil, fmt.Errorf("runtime is nil")
	}
	if r.riverClosed.Load() {
		return nil, fmt.Errorf("runtime is closed")
	}
	if err := r.InitRiver(ctx); err != nil {
		return nil, err
	}
	loopCtx, stopLoops := context.WithCancel(ctx)
	var pollerDone chan struct{}
	if r.SolanaPayPoller != nil {
		pollerDone = make(chan struct{})
		go func() { defer close(pollerDone); r.SolanaPayPoller.Start(loopCtx) }()
	}
	var wakeDone chan struct{}
	if r.Disputes != nil {
		wakeDone = make(chan struct{})
		go func() { defer close(wakeDone); r.Disputes.Run(loopCtx) }()
	}
	joinLoops := func() {
		stopLoops()
		for _, done := range []chan struct{}{pollerDone, wakeDone} {
			if done != nil {
				<-done
			}
		}
	}
	if r.RiverClient == nil {
		joinLoops()
		return nil, fmt.Errorf("river client not initialized")
	}
	r.riverStarted = true
	r.Log.DebugContext(ctx, "Starting River background workers")
	if err := r.RiverClient.Start(cancelOnly(ctx)); err != nil {
		r.riverStarted = false
		joinLoops()
		return nil, err
	}
	r.workerConsumerRunning.Store(true)
	return func() {
		r.workerConsumerRunning.Store(false)
		joinLoops()
	}, nil
}

// cancelOnly is ctx that ends only by cancellation: River's notifier spins
// on a context that ended by deadline, so River never sees one.
func cancelOnly(ctx context.Context) context.Context {
	run, cancel := context.WithCancel(context.WithoutCancel(ctx))
	context.AfterFunc(ctx, cancel)
	return run
}

// riverSchema is the schema OpenRails' River queue keeps its tables in.
func (r *Runtime) riverSchema() string { return config.RiverSchemaName(r.Config) }

// RiverBound reports whether OpenRails' own River client is bound
// (InitRiver).
func (r *Runtime) RiverBound() bool {
	if r == nil {
		return false
	}
	r.riverCompositionMu.Lock()
	defer r.riverCompositionMu.Unlock()
	return r.RiverClient != nil
}

// Fleet is OpenRails' own River client; nil before InitRiver binds it.
func (r *Runtime) Fleet() *river.Client[pgx.Tx] {
	if r == nil {
		return nil
	}
	r.riverCompositionMu.Lock()
	defer r.riverCompositionMu.Unlock()
	return r.RiverClient
}

// BindRiverProducer binds an insert-only River client in OpenRails' River
// schema, so jobs queued before Start, or by a process that runs no workers,
// wait there for the replicas that do. Runtime construction created River's
// tables there.
func (r *Runtime) BindRiverProducer(ctx context.Context) error {
	schema := r.riverSchema()
	producer, err := river.NewClient(riverpgxv5.New(r.DB.Pool()), &river.Config{Schema: schema, SkipUnknownJobCheck: true, Logger: logx.River(r.Log), Test: river.TestConfig{Time: r.riverTime}})
	if err != nil {
		return fmt.Errorf("River producer: %w", err)
	}
	if err := r.DB.ValidateRiverJobBinding(ctx, r.DB.Pool(), schema); err != nil {
		return fmt.Errorf("River producer: %w", err)
	}
	r.riverCompositionMu.Lock()
	defer r.riverCompositionMu.Unlock()
	r.insertProducer, r.RiverProducer = producer, producer
	r.DB.SetRiverJobInserter(producer)
	r.DB.SetRiverClock(r.riverNow())
	return nil
}

// riverNow returns the clock injected into River's clients, or nil in
// production where River uses real time.
func (r *Runtime) riverNow() func() time.Time {
	if r == nil || r.riverTime == nil {
		return nil
	}
	return r.riverTime.Now
}

// CheckoutOrigin is safe to read from provider posture hooks started
// during New, while the host composes its payment page surface before Start.
func (r *Runtime) CheckoutOrigin() string {
	if value := r.checkoutOrigin.Load(); value != nil {
		return *value
	}
	return ""
}
func (r *Runtime) SetCheckoutOrigin(origin string) { r.checkoutOrigin.Store(&origin) }

// SetConsoleURL prefixes the links incident notices carry with the URL the
// console is mounted at. Set it before the workers start.
func (r *Runtime) SetConsoleURL(url string) {
	url = strings.TrimRight(url, "/")
	r.consoleURL.Store(&url)
}

// ConsoleURL is the console mount URL. When empty, notice links are paths under that mount.
func (r *Runtime) ConsoleURL() string {
	if u := r.consoleURL.Load(); u != nil {
		return *u
	}
	return ""
}

// CachedBillingService returns the runtime's singleton billing service,
// initializing it lazily via init on first call. Initialization errors are not
// cached so callers see recovery if dependencies are wired later.
func (r *Runtime) CachedBillingService(init func() (any, error)) (any, error) {
	if r == nil {
		return nil, fmt.Errorf("billing service: runtime is nil")
	}
	if cached := r.billingService.Load(); cached != nil {
		return *cached, nil
	}
	r.billingServiceMu.Lock()
	defer r.billingServiceMu.Unlock()
	if cached := r.billingService.Load(); cached != nil {
		return *cached, nil
	}
	svc, err := init()
	if err != nil {
		return nil, err
	}
	r.billingService.Store(&svc)
	return svc, nil
}
