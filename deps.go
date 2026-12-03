package openrails

import (
	"context"
	"io/fs"
	"log/slog"
	"net/http"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	vaultapi "github.com/hashicorp/vault/api"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jonboulle/clockwork"
	"github.com/open-rails/authkit/userinfo"
	"github.com/open-rails/user-intelligence/notify"
	"github.com/redis/go-redis/v9"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/notificationinbox"
)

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
	// MerchantGroups reads live ownership metadata for explicit bound merchant
	// declarations. It authenticates no request and is never closed by the engine.
	// Required only when a declaration supplies Binding.
	MerchantGroups billing.MerchantGroupReader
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

	// Email delivers OpenRails' email: customers' billing messages
	// (receipts, payment problems, cancellations, price changes) and the
	// merchant's alerts. Nil sends none.
	Email EmailSender
	// MessageRenderer renders customer messages in the host's code. For each
	// message it returns true for, its content is sent instead of the
	// merchant's templates; an error is retried. Nil renders every message
	// from the templates.
	MessageRenderer func(context.Context, billing.MessageData) (billing.MessageContent, bool, error)

	// Logger receives everything OpenRails logs. Nil is slog.Default(), read
	// once by New; OpenRails never changes the default.
	Logger *slog.Logger

	// UserInfo is the host's directory (AuthKit's Client.UserInfo()): who
	// each customer is, asked whenever OpenRails emails a customer or shows
	// one, and never copied. Nil reads only the copy OpenRails keeps: what
	// imports declared and customers' verified token claims. A host without a
	// directory implements userinfo.Lookup or runs AuthKit's.
	UserInfo userinfo.Lookup

	// Notifications are the host's inbox channels: where each merchant's
	// customer notices go, in process. A notice is delivered by a job after
	// the fact that changed it commits; Notifications builds one merchant's
	// channel. A merchant without one sends its notices where its document's
	// notifications names, if anywhere.
	Notifications NotificationChannels

	// CheckoutAssets is the built payment page (web/pay) rooted at
	// index.html, served on Config.CheckoutOrigin. Nil serves no page:
	// invoices still get pay URLs, for another process serving that origin.
	CheckoutAssets fs.FS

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
	// CCBillWebhookSources are extra CCBill webhook source CIDRs, accepted
	// only for a webhook naming a CCBill account that moves no money.
	CCBillWebhookSources []string
}

// EmailSender is Deps.Email: it delivers OpenRails' rendered email (the
// customers' billing messages and the merchant's alerts) and reports whether
// it can.
type EmailSender interface {
	Send(context.Context, Email) error
	CheckHealth(context.Context) error
}

// Email is one rendered message an EmailSender delivers.
type Email struct {
	// From is empty for the deployment's own mail; the sender then uses its
	// own address. A field left empty is the sender's.
	From    EmailAddress
	To      string
	Subject string
	Text    string
	HTML    string
}

// EmailAddress is a mailbox and its display name.
type EmailAddress struct {
	Name    string
	Address string
}

// NotificationChannels are where merchants' customer notices go in process
// (Deps.Notifications).
type NotificationChannels interface {
	// Channel is merchant's channel; nil when the host takes none of its
	// notices.
	Channel(merchant billing.MerchantID) *NotificationChannel
}

// NotificationChannel is one merchant's customer notices into the host's
// inbox. Publisher is the inbox's producer for that merchant (such as
// inbox.Inbox.Publisher); OpenRails calls it from the notice's job, in no
// transaction, with each change's sequence. A customer's ID is its inbox user
// ID when it is one of the host's own users or comes from one of Issuers,
// compared exactly; any other customer receives none. Identity is never
// matched by email or name.
type NotificationChannel struct {
	Merchant  billing.MerchantID
	Publisher notify.Publisher
	Issuers   []string
}

// Channel is c when it is merchant's.
func (c *NotificationChannel) Channel(merchant billing.MerchantID) *NotificationChannel {
	if c == nil || c.Merchant.IsZero() || c.Merchant != merchant || c.Publisher == nil {
		return nil
	}
	return c
}

// hostNotices are the host's channels as the engine reads them.
type hostNotices struct{ NotificationChannels }

func (h hostNotices) Channel(merchant billing.MerchantID) *config.NotificationChannel {
	c := h.NotificationChannels.Channel(merchant)
	if c == nil || c.Publisher == nil {
		return nil
	}
	return notificationinbox.HostChannel(c.Publisher, c.Issuers)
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
			StripeTransport:      deps.StripeTransport,
			BasisTheoryTransport: deps.BasisTheoryTransport,
			NMITransport:         deps.NMITransport,
			FXTransport:          deps.FXTransport,
			Clock:                deps.Clock,
			ProviderEndpoints:    config.ProviderEndpoints(deps.ProviderEndpoints),
			MessageRenderer:      deps.MessageRenderer,
		},
		MerchantGroups: deps.MerchantGroups,
		CheckoutAssets: deps.CheckoutAssets,
	}
	if deps.Email != nil {
		out.EmailSender = hostEmail{deps.Email}
	}
	if deps.Notifications != nil {
		out.Notifications = hostNotices{deps.Notifications}
	}
	return out
}

// hostEmail is the host's EmailSender as the engine's.
type hostEmail struct{ EmailSender }

func (s hostEmail) Send(ctx context.Context, m config.Email) error {
	return s.EmailSender.Send(ctx, Email{From: EmailAddress(m.From), To: m.To, Subject: m.Subject, Text: m.Text, HTML: m.HTML})
}
