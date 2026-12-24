// Package notificationinbox keeps the state of customers' ongoing notices on
// the merchant's event log (Update, Resolve) and resolves each merchant's
// publishing destination (Channels), where package messages publishes them.
// OpenRails keeps no state of the destination's.
package notificationinbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/open-rails/helpers/notify"
	"github.com/open-rails/helpers/notify/webhook"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/incidents"
)

// Channels are each merchant's publishing destinations: the endpoint its
// merchant document names for the customer's issuer, else its default
// endpoint (billing.NotificationsConfig), reached over HTTP and addressing
// every customer; else the embedded host's channel when it addresses the
// customer. A customer with neither completes as a no-op.
type Channels struct {
	host       config.NotificationChannels
	deployment *config.NotificationChannel
	config     func() db.MerchantConfig
	client     *http.Client

	mu     sync.Mutex
	remote map[remoteKey]remote
}

type remoteKey struct {
	merchant billing.MerchantID
	endpoint string
}

type remote struct {
	digest    string
	publisher notify.Publisher
}

// NewChannels resolves channels from the host's and from the merchant
// configuration bound at the time of each call; deployment is where the
// deployment's own incidents go (nil: nowhere).
func NewChannels(host config.NotificationChannels, deployment *config.NotificationChannel, merchantConfig func() db.MerchantConfig) *Channels {
	return &Channels{host: host, deployment: deployment, config: merchantConfig, client: endpointClient(), remote: map[remoteKey]remote{}}
}

// DefaultProducer is OpenRails' producer name at an endpoint whose document
// names none.
const DefaultProducer = "openrails"

// HostEndpoint names the host's channel among a merchant's destinations.
const HostEndpoint = "host"

// ErrMisconfigured is an endpoint a person must fix: its entry is invalid, it
// resolves to an address an endpoint may not reach, or it answers 403, 401
// invalid_signature, 404, 405, 415, or a 3xx redirect. Its notices wait like
// any failing endpoint's; only its incident is raised at once.
var ErrMisconfigured = errors.New("notice endpoint misconfigured")

// Channel is the destination of merchant's customers of issuer ("" for the
// host's own users); nil when it has none. A document endpoint whose entry
// is invalid is ErrMisconfigured, with its channel.
func (c *Channels) Channel(ctx context.Context, merchant billing.MerchantID, issuer string) (*config.NotificationChannel, error) {
	n, err := c.destination(ctx, merchant)
	if err != nil {
		return nil, err
	}
	if e, ok := endpointOf(n, issuer); ok {
		return c.endpoint(merchant, e, n.Operators)
	}
	if h := c.hosted(merchant); h != nil && h.Addresses(issuer) {
		return h, nil
	}
	return nil, nil
}

// Publishes reports whether merchant's customers of issuer have a publishing
// destination (db.NoticeDestinations), without reaching it.
func (c *Channels) Publishes(ctx context.Context, merchant billing.MerchantID, issuer string) (bool, error) {
	n, err := c.destination(ctx, merchant)
	if err != nil {
		return false, err
	}
	if _, ok := endpointOf(n, issuer); ok {
		return true, nil
	}
	h := c.hosted(merchant)
	return h != nil && h.Addresses(issuer), nil
}

// PublishesEndpoint reports whether merchant's document names a remote
// notifications endpoint for issuer's customers. Host-level Deps.Notifications
// channels (such as direct email) still rely on OpenRails' kept contacts when
// no external directory holds the customer.
func (c *Channels) PublishesEndpoint(ctx context.Context, merchant billing.MerchantID, issuer string) (bool, error) {
	n, err := c.destination(ctx, merchant)
	if err != nil {
		return false, err
	}
	_, ok := endpointOf(n, issuer)
	return ok, nil
}

// PublishesAnyEndpoint reports whether merchant's document names any remote
// notifications endpoint.
func (c *Channels) PublishesAnyEndpoint(ctx context.Context, merchant billing.MerchantID) (bool, error) {
	n, err := c.destination(ctx, merchant)
	if err != nil {
		return false, err
	}
	return n != nil && (n.URL != "" || len(n.Issuers) > 0), nil
}

// PublishesAny reports whether any of merchant's customers has a publishing
// destination: an endpoint its document names, or the host's channel.
func (c *Channels) PublishesAny(ctx context.Context, merchant billing.MerchantID) (bool, error) {
	n, err := c.destination(ctx, merchant)
	if err != nil {
		return false, err
	}
	return n != nil && (n.URL != "" || len(n.Issuers) > 0) || c.hosted(merchant) != nil, nil
}

// endpointEntry is one endpoint of a merchant document.
type endpointEntry struct {
	name                  string
	url, producer, secret string
}

// endpointOf is the endpoint n names for issuer's customers: its own, else
// the default.
func endpointOf(n *billing.NotificationsConfig, issuer string) (endpointEntry, bool) {
	if n == nil {
		return endpointEntry{}, false
	}
	for _, e := range n.Issuers {
		if e.Issuer == issuer && issuer != "" {
			return endpointEntry{name: "issuer:" + e.Issuer, url: e.URL, producer: e.Producer, secret: e.Secrets.SigningSecret}, true
		}
	}
	if n.URL == "" {
		return endpointEntry{}, false
	}
	return endpointEntry{name: "default", url: n.URL, producer: n.Producer, secret: n.Secrets.SigningSecret}, true
}

// digests are n's endpoints' configurations by name.
func digests(n *billing.NotificationsConfig) map[string]string {
	out := map[string]string{}
	if n == nil {
		return out
	}
	if e, ok := endpointOf(n, ""); ok {
		out[e.name] = e.digest()
	}
	for _, i := range n.Issuers {
		if e, ok := endpointOf(n, i.Issuer); ok && i.Issuer != "" {
			out[e.name] = e.digest()
		}
	}
	return out
}

// entryError is an endpoint entry that cannot be used: its own words name
// what to fix.
type entryError struct{ err error }

func (e *entryError) Error() string { return "invalid notice endpoint: " + e.err.Error() }

func (e *entryError) Unwrap() []error { return []error{ErrMisconfigured, e.err} }

func (e endpointEntry) digest() string {
	sum := sha256.Sum256([]byte(e.url + "\x00" + e.producer + "\x00" + e.secret))
	return hex.EncodeToString(sum[:8])
}

// endpoint is e's channel, its publisher built once per configuration.
func (c *Channels) endpoint(merchant billing.MerchantID, e endpointEntry, operators []string) (*config.NotificationChannel, error) {
	ch := &config.NotificationChannel{Addresses: func(string) bool { return true }, Endpoint: e.name, Digest: e.digest()}
	if e.name == "default" && len(operators) > 0 {
		ops := slices.Clone(operators)
		ch.Operators = func(context.Context) ([]string, error) { return ops, nil }
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	key := remoteKey{merchant, e.name}
	r, ok := c.remote[key]
	if !ok || r.digest != ch.Digest {
		if err := config.ValidateNotifications(&billing.NotificationsConfig{URL: e.url, Producer: e.producer,
			Secrets: billing.NotificationsSecrets{SigningSecret: e.secret}}); err != nil {
			return ch, &entryError{err}
		}
		producer := e.producer
		if producer == "" {
			producer = DefaultProducer
		}
		p, err := webhook.NewPublisher(webhook.Config{BaseURL: e.url, Producer: producer, Secret: e.secret, HTTPClient: c.client})
		if err != nil {
			return ch, &entryError{err}
		}
		r = remote{digest: ch.Digest, publisher: classified{p}}
		c.remote[key] = r
	}
	ch.Publisher = r.publisher
	return ch, nil
}

// Operators is where incident notices go: the destination merchant's own
// users would take (Channel with no issuer: the document's default endpoint
// and its operators, else the host's channel and its), or with merchant nil
// the deployment's (incidents.NoticeAudience). The endpoint is the
// destination's name and configuration: a changed URL, producer or secret is
// another destination.
func (c *Channels) Operators(ctx context.Context, merchant *billing.MerchantID) (incidents.Inbox, string, []string, error) {
	ch := c.deploymentChannel()
	if merchant != nil {
		var err error
		if ch, err = c.Channel(ctx, *merchant, ""); err != nil {
			return nil, "", nil, err
		}
	}
	if ch == nil || ch.Publisher == nil {
		return nil, "", nil, nil
	}
	var ops []string
	if ch.Operators != nil {
		raw, err := ch.Operators(ctx)
		if err != nil {
			return nil, "", nil, err
		}
		ops = normalizeOperators(raw)
	}
	return inbox{ch.Publisher}, ch.Endpoint + ":" + ch.Digest, ops, nil
}

// IncidentAudience names who n tells of its merchant's incidents: its default
// endpoint's configuration and operators. A change queues a redelivery of the
// merchant's open notices (incidents.Redeliver).
func IncidentAudience(n *billing.NotificationsConfig) string {
	e, _ := endpointOf(n, "")
	var ops []string
	if n != nil {
		ops = normalizeOperators(n.Operators)
	}
	sum := sha256.Sum256([]byte(e.digest() + "\x00" + strings.Join(ops, "\x00")))
	return hex.EncodeToString(sum[:8])
}

func normalizeOperators(ids []string) []string {
	if len(ids) == 0 {
		return nil
	}
	out := make([]string, 0, len(ids))
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		if id == "" || slices.Contains(out, id) {
			continue
		}
		out = append(out, id)
	}
	return out
}

func (c *Channels) deploymentChannel() *config.NotificationChannel {
	if c == nil {
		return nil
	}
	return c.deployment
}

// inbox sends incident notices through a notify.Publisher.
type inbox struct{ publisher notify.Publisher }

func (i inbox) Send(ctx context.Context, changes []incidents.Notice) error {
	var publish []notify.Publication
	var withdraw []notify.Withdrawal
	for _, c := range changes {
		if c.Withdrawn {
			withdraw = append(withdraw, notify.Withdrawal{RecipientID: c.Recipient, ID: c.ID, Sequence: c.Sequence})
			continue
		}
		publish = append(publish, notify.Publication{RecipientID: c.Recipient, ID: c.ID, Sequence: c.Sequence, Kind: c.Kind, Data: c.Data,
			CreatedAt: c.CreatedAt, ActionRequested: true, Severity: c.Severity})
	}
	err := errors.Join(batches(withdraw, func(b []notify.Withdrawal) error { return i.publisher.Withdraw(ctx, b) }),
		batches(publish, func(b []notify.Publication) error { return i.publisher.Publish(ctx, b) }))
	if errors.Is(err, notify.ErrInvalid) || errors.Is(err, notify.ErrConflict) {
		return fmt.Errorf("%w: %w", incidents.ErrRefused, err)
	}
	return err
}

// batches sends all in the inbox's batches.
func batches[T any](all []T, send func([]T) error) error {
	for len(all) > 0 {
		n := min(len(all), notify.MaxMutations)
		if err := send(all[:n]); err != nil {
			return err
		}
		all = all[n:]
	}
	return nil
}

func (c *Channels) hosted(merchant billing.MerchantID) *config.NotificationChannel {
	if c == nil || c.host == nil {
		return nil
	}
	return c.host.Channel(merchant)
}

func (c *Channels) destination(ctx context.Context, merchant billing.MerchantID) (*billing.NotificationsConfig, error) {
	if c == nil || c.config == nil {
		return nil, nil
	}
	mc := c.config()
	if mc == nil {
		return nil, nil
	}
	return mc.MerchantNotifications(ctx, merchant)
}

// HostChannel is the host's channel for one merchant: customers of the host
// (no issuer) and of the listed issuers, compared exactly (or "*" for every
// issuer), are addressed, and operators resolves who is told of its incidents.
func HostChannel(publisher notify.Publisher, issuers []string, operators func(context.Context) ([]string, error)) *config.NotificationChannel {
	allowed := slices.Clone(issuers)
	all := slices.Contains(allowed, "*")
	return &config.NotificationChannel{Publisher: publisher, Operators: operators, Endpoint: HostEndpoint, Addresses: func(issuer string) bool {
		return all || issuer == "" || slices.Contains(allowed, issuer)
	}}
}
