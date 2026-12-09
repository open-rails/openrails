package embedded

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"slices"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	vaultapi "github.com/hashicorp/vault/api"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jonboulle/clockwork"
	"github.com/open-rails/authkit/auth"
	"github.com/open-rails/authkit/userinfo"
	"github.com/open-rails/helpers/message"
	"github.com/open-rails/helpers/notify"
	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel/metric"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/notificationinbox"
	"github.com/open-rails/openrails/network"
)

// NetworkDeps supplies the vendor-neutral ports required when
// Config.Network.Enabled is true. All fields are ignored when Network is
// disabled.
type NetworkDeps struct {
	// Auth authenticates network profile callers on /v1/network/* routes.
	// Required when Config.Network.Enabled is true.
	Auth auth.Authenticator
	// Vault abstracts cross-merchant payment-method custody and merchant-scoped
	// checkout authorization. Required to save or charge network payment methods.
	Vault network.VaultProvider
	// Terms optionally verifies terms acceptance before linking a profile or
	// saving a network payment method.
	Terms network.TermsGate
}

// Deps is everything an embedded engine reaches outside its own process:
// connections, credentials and test seams. Config is plain data. The host
// opens and closes every connection; the engine closes none. Auth is not
// here: it is supplied where routes are mounted (Routes.Auth); the engine
// itself authenticates nobody.
type Deps struct {
	// Postgres is the host's pool, required; its role owns OpenRails'
	// tables, which New creates or upgrades. Nothing OpenRails runs on it
	// outlives its transaction, so it may be a transaction pooler.
	Postgres *pgxpool.Pool
	// PostgresSession is the direct connection configuration of the same
	// database and role when Postgres is a transaction pooler (PgBouncer in
	// transaction mode). Migrations, listeners (River's too) and session locks
	// (usage policy writes, billing imports) connect through it, and Postgres's
	// DefaultQueryExecMode must then be cache_describe, exec or
	// simple_protocol. Nil dials them with Postgres's configuration.
	PostgresSession *pgxpool.Config
	// Redis is optional shared storage for rate limits and abuse statistics:
	// a single-node, failover (Sentinel) or cluster client. The host owns it;
	// OpenRails never closes it.
	Redis redis.UniversalClient
	// Vault is an authenticated client (helpers/vault's Session.Client);
	// Config.Vault names its mounts. The host keeps it logged in; until its
	// first login sets the token, OpenRails' Vault calls wait for it, up to
	// 30 seconds after New.
	Vault *vaultapi.Client
	// ClickHouse is the event store usage needs, Config.ClickHouse naming
	// its database, which New creates or upgrades. Nil turns usage off:
	// usage reporting, admissions and the Gate, meters, limits, usage rate
	// cards, spend windows and usage history answer event_store_required.
	ClickHouse driver.Conn

	// Email is the direct notice destination: a customer no endpoint or
	// Notifications channel takes is sent each notice OpenRails words as a
	// message (receipts, payment problems, cancellations, price changes), as
	// a message.Message to their email address, once per case. A direct
	// sender (helpers/message/email) or the host's own. OpenRails keeps no
	// record of what it sent. Nil sends none.
	Email message.Sender

	// Contacts is where Email reaches a customer: the host's directory
	// (AuthKit's Client.Contacts()), asked with message.Scope{Tenant: the
	// merchant's id, Issuer: the customer's issuer} each time a message is
	// sent, and never copied. Host-supplied directory emails (including SCIM
	// and UserInfo-backed directories) are trusted as given. A customer it
	// does not hold is sent to the contact OpenRails keeps for customers no
	// publishing destination takes (what imports declared, and verified token
	// claims where there is no UserInfo); a customer with neither is held
	// until one appears, or the message is too old to send. Nil reads only
	// those: a host with a directory passes it, or New refuses Email
	// (ErrContactsRequired). User Intelligence takes the same value.
	Contacts message.Contacts

	// Logger receives everything OpenRails logs. Nil is slog.Default(), read
	// once by New; OpenRails never changes the default.
	Logger *slog.Logger

	// Meter is where OpenRails reports its own operation for the
	// deployment's operator: openrails.signals, each counted signal's
	// occurrences by signal (webhooks refused, accepted or naming no known
	// account, changes only a provider read found), and
	// openrails.incidents.open, the open incidents by type and severity. No
	// instrument names a merchant, PSP or customer. Nil reports nothing.
	Meter metric.MeterProvider

	// UserInfo is the host's directory (AuthKit's Client.UserInfo()): who
	// each customer is, asked whenever OpenRails shows, searches or matches
	// one, and never copied (Email reaches them through Contacts). OpenRails
	// trusts host-supplied directory emails (including AuthKit SCIM
	// provisioning) as given, while credential token claims require
	// email_verified; a PSP import links a provider's cards and subscriptions
	// to whoever holds the email, so supply only addresses your directory
	// trusts for messaging and linking. Nil reads only the copy OpenRails
	// keeps: what imports declared and customers' verified token claims. A
	// host without a directory implements userinfo.Lookup or runs AuthKit's.
	UserInfo userinfo.Lookup

	// Notifications are the host's in-process notice destinations: a
	// merchant's customer notices are published to its channel's Publisher
	// (the host's User Intelligence) for each customer it addresses (its own
	// users and listed issuers'), and its incidents told to its Operators, by
	// a job after the change that made them commits. The merchant document's
	// notifications endpoints come first, by the customer's issuer; a
	// customer neither takes is sent direct through Email. A merchant several
	// hosts share names each host's receiver in its document, by issuer,
	// rather than here: any host's process may run a notice's job.
	Notifications NotificationChannels

	// DeploymentNotifications is where the deployment's own incidents, and
	// merchants' incidents only the deployment can fix, are told. Nil tells no
	// one.
	DeploymentNotifications *DeploymentNotifications

	// CheckoutAssets is the built payment page (web/pay) rooted at
	// index.html, served on Config.CheckoutOrigin. Nil serves no page:
	// invoices still get pay URLs, for another process serving that origin.
	CheckoutAssets fs.FS

	// TaxCalculator is the host-supplied external tax engine invoked when a
	// merchant configures tax.mode = "external". Nil disables external tax
	// calculation (fail_closed merchants return tax_calculation_failed).
	TaxCalculator billing.TaxCalculator

	// DeploymentConfigPins records runtime deployment config keys pinned by
	// higher-precedence sources ("config_file", "secret_file", "env", "code")
	// so Vault deployment configuration cannot override them.
	DeploymentConfigPins map[string]string

	// ShippingCalculator is the host-supplied external shipping-cost and
	// delivery-time engine invoked when a merchant configures
	// shipping.mode = "external". Nil falls back to ShippingSettings.Webhook
	// when configured, or disables external shipping calculation otherwise.
	ShippingCalculator billing.ShippingCalculator

	// Network supplies the vendor-neutral auth, vault, and terms ports used
	// when Config.Network.Enabled is true. Ignored when Network is disabled.
	Network NetworkDeps

	// Test seams, refused beside a live PSP. StripeTransport and
	// NMITransport replace the provider wires; FXTransport replaces the FX
	// source's, which each process reads its rates from into memory; Clock
	// drives renewal dates, retries, entitlement windows, FX rate freshness
	// and the River jobs scheduled on it, and reads in UTC at microseconds;
	// ProviderEndpoints sends the provider clients to loopback fakes.
	StripeTransport http.RoundTripper
	// BasisTheoryTransport substitutes the Basis Theory wire; test custody only.
	BasisTheoryTransport http.RoundTripper
	NMITransport         http.RoundTripper
	FXTransport          http.RoundTripper
	Clock                clockwork.Clock
	ProviderEndpoints    ProviderEndpoints
}

// ErrContactsRequired is New refusing a host that passes Email and
// UserInfo but no Contacts: its built-in notifier would read only the
// contacts OpenRails keeps, and send nothing to the host's own users.
var ErrContactsRequired = errors.New("openrails: Deps.Email reaches customers through Deps.Contacts: pass your directory's message.Contacts (AuthKit's Client.Contacts()) beside Deps.UserInfo")

// ProviderEndpoints are loopback fakes the provider clients reach instead
// of the providers (Deps.ProviderEndpoints). Each URL is absolute http(s)
// with a loopback IP literal for its host; New refuses anything else.
type ProviderEndpoints struct {
	// NMIGatewayURL replaces NMI's endpoints.
	NMIGatewayURL string
	// StripeAPIURL replaces the Stripe API root; the readonly guard and the
	// pinned API version still apply.
	StripeAPIURL string
	// SolanaRPCURL replaces every merchant's Solana RPC endpoint.
	SolanaRPCURL string
	// CCBillDataLinkURL replaces CCBill's DataLink endpoint.
	CCBillDataLinkURL string
	// SphereAPIURL replaces Sphere's Tax API base URL for non-live tax providers.
	SphereAPIURL string
	// AnrokAPIURL replaces Anrok's Seller Transactions API endpoint for non-live tax providers.
	AnrokAPIURL string
	// NumeralAPIURL replaces Numeral's tax API endpoint for non-live tax providers.
	NumeralAPIURL string
	// AvalaraAPIURL replaces Avalara AvaTax's non-live (sandbox) API root.
	AvalaraAPIURL string
	// EasyPostAPIURL replaces EasyPost's API root for non-live (test) shipping providers.
	EasyPostAPIURL string
	// CCBillWebhookSources are extra CCBill webhook source CIDRs, accepted
	// only for a webhook naming a CCBill account that moves no money.
	CCBillWebhookSources []string
}

// NotificationChannels are where merchants' customer notices go in process
// (Deps.Notifications).
type NotificationChannels interface {
	// Channel is merchant's channel; nil when the host takes none of its
	// notices.
	Channel(merchant billing.MerchantID) *NotificationChannel
}

// NotificationChannel is one merchant's notices into the host's inbox.
// Publisher is the inbox's producer for that merchant (such as
// inbox.Inbox.Publisher); OpenRails calls it from the notice's job, in no
// transaction, with each change's sequence. A customer's ID is its inbox user
// ID when it is one of the host's own users or comes from one of Issuers,
// compared exactly; any other customer receives none. Identity is never
// matched by email or name. Operators are the inbox user IDs told of the
// merchant's incidents; none tells no one.
type NotificationChannel struct {
	Merchant  billing.MerchantID
	Publisher notify.Publisher
	Issuers   []string
	Operators []string
}

// DeploymentNotifications are the deployment's incident notices into the
// host's inbox: Publisher is its producer, Operators the inbox user IDs told.
type DeploymentNotifications struct {
	Publisher notify.Publisher
	Operators []string
}

// Channel is c when it is merchant's.
func (c *NotificationChannel) Channel(merchant billing.MerchantID) *NotificationChannel {
	if c == nil || c.Merchant.IsZero() || c.Merchant != merchant || c.Publisher == nil {
		return nil
	}
	return c
}

// Notifications is merchant's NotificationChannel: publisher is the inbox's
// producer bound to that merchant, and a customer's ID is its inbox user ID
// when it is one of the host's own users or comes from one of issuers,
// compared exactly. Other merchants publish nothing through it.
func Notifications(publisher notify.Publisher, merchant billing.MerchantID, issuers ...string) *NotificationChannel {
	return &NotificationChannel{Merchant: merchant, Publisher: publisher, Issuers: slices.Clone(issuers)}
}

// RedisEntitlementStore adapts a go-redis client to
// openrails.EntitlementCheckStore for sharing remote entitlement check cache
// entries across replicas. Supply trusted Redis 6.2+ with synchronized node
// clocks, short client I/O timeouts, and ContextTimeoutEnabled. OpenRails does
// not close client. Returns nil when client is nil.
func RedisEntitlementStore(client redis.UniversalClient) openrails.EntitlementCheckStore {
	if client == nil {
		return nil
	}
	return redisEntitlementStore{client: client}
}

type redisEntitlementStore struct {
	client redis.UniversalClient
}

func (s redisEntitlementStore) Eval(ctx context.Context, script string, keys []string, args ...any) (any, error) {
	return s.client.Eval(ctx, script, keys, args...).Result()
}

func (s redisEntitlementStore) EvalSha(ctx context.Context, sha1 string, keys []string, args ...any) (any, error) {
	return s.client.EvalSha(ctx, sha1, keys, args...).Result()
}

// hostNotices are the host's channels as the engine reads them.
type hostNotices struct{ NotificationChannels }

func (h hostNotices) Channel(merchant billing.MerchantID) *config.NotificationChannel {
	c := h.NotificationChannels.Channel(merchant)
	if c == nil || c.Publisher == nil {
		return nil
	}
	return notificationinbox.HostChannel(c.Publisher, c.Issuers, c.Operators)
}

// engineDeps is deps as the engine reads them.
func engineDeps(deps Deps) engine.Deps {
	out := engine.Deps{
		BootstrapOptions: app.BootstrapOptions{
			Logger:               deps.Logger,
			PGXPool:              deps.Postgres,
			PostgresSession:      deps.PostgresSession,
			Redis:                deps.Redis,
			Vault:                deps.Vault,
			ClickHouse:           deps.ClickHouse,
			UserInfo:             deps.UserInfo,
			Contacts:             deps.Contacts,
			StripeTransport:      deps.StripeTransport,
			BasisTheoryTransport: deps.BasisTheoryTransport,
			NMITransport:         deps.NMITransport,
			FXTransport:          deps.FXTransport,
			Clock:                deps.Clock,
			ProviderEndpoints:    config.ProviderEndpoints(deps.ProviderEndpoints),
			Email:                deps.Email,
			Meter:                deps.Meter,
			TaxCalculator:        deps.TaxCalculator,
			DeploymentConfigPins: config.ParsePins(deps.DeploymentConfigPins),
			ShippingCalculator:   deps.ShippingCalculator,
			Network: app.NetworkOptions{
				Auth:  deps.Network.Auth,
				Vault: deps.Network.Vault,
				Terms: deps.Network.Terms,
			},
		},
		CheckoutAssets: deps.CheckoutAssets,
	}
	if deps.Notifications != nil {
		out.Notifications = hostNotices{deps.Notifications}
	}
	if d := deps.DeploymentNotifications; d != nil && d.Publisher != nil {
		out.DeploymentNotifications = notificationinbox.HostChannel(d.Publisher, nil, d.Operators)
	}
	return out
}
