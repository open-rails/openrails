// Package notificationinbox keeps the state of customers' ongoing notices on
// the merchant's event log (Update, Resolve) and resolves each merchant's
// publishing destination (Channels), where package messages publishes them.
// OpenRails keeps no state of the destination's.
package notificationinbox

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/open-rails/helpers/notify"
	"github.com/open-rails/helpers/notify/webhook"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/incidents"
)

// Channels are each merchant's publishing destination: the endpoint its
// merchant document names (billing.NotificationsConfig), reached over HTTP
// and addressing every customer, else the embedded host's channel. A
// merchant with neither is sent direct.
type Channels struct {
	host       config.NotificationChannels
	deployment *config.NotificationChannel
	config     func() db.MerchantConfig

	mu     sync.Mutex
	remote map[billing.MerchantID]remote
}

type remote struct {
	config    billing.NotificationsConfig
	publisher notify.Publisher
}

// NewChannels resolves channels from the host's and from the merchant
// configuration bound at the time of each call; deployment is where the
// deployment's own incidents go (nil: nowhere).
func NewChannels(host config.NotificationChannels, deployment *config.NotificationChannel, merchantConfig func() db.MerchantConfig) *Channels {
	return &Channels{host: host, deployment: deployment, config: merchantConfig, remote: map[billing.MerchantID]remote{}}
}

// DefaultProducer is OpenRails' producer name at an endpoint whose document
// names none.
const DefaultProducer = "openrails"

// Channel is merchant's publishing destination; nil when it has none.
func (c *Channels) Channel(ctx context.Context, merchant billing.MerchantID) (*config.NotificationChannel, error) {
	n, err := c.destination(ctx, merchant)
	if err != nil {
		return nil, err
	}
	if n == nil {
		return c.hosted(merchant), nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	r, ok := c.remote[merchant]
	if !ok || !sameDestination(r.config, *n) {
		if err := config.ValidateNotifications(n); err != nil {
			return nil, err
		}
		producer := n.Producer
		if producer == "" {
			producer = DefaultProducer
		}
		p, err := webhook.NewPublisher(webhook.Config{BaseURL: n.URL, Producer: producer, Secret: n.Secrets.SigningSecret})
		if err != nil {
			return nil, err
		}
		r = remote{config: *n, publisher: p}
		c.remote[merchant] = r
	}
	return &config.NotificationChannel{Publisher: r.publisher, Addresses: func(string) bool { return true }, Operators: slices.Clone(n.Operators)}, nil
}

// Operators is where incident notices go: merchant's channel and its
// operators, or with merchant nil the deployment's (incidents.Audience).
func (c *Channels) Operators(ctx context.Context, merchant *billing.MerchantID) (incidents.Inbox, []string, error) {
	ch := c.deploymentChannel()
	if merchant != nil {
		var err error
		if ch, err = c.Channel(ctx, *merchant); err != nil {
			return nil, nil, err
		}
	}
	if ch == nil || ch.Publisher == nil || len(ch.Operators) == 0 {
		return nil, nil, nil
	}
	return inbox{ch.Publisher}, ch.Operators, nil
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

// sameDestination reports a and b the same destination and audience.
func sameDestination(a, b billing.NotificationsConfig) bool {
	return a.URL == b.URL && a.Producer == b.Producer && a.Secrets == b.Secrets && slices.Equal(a.Operators, b.Operators)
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
// (no issuer) and of the listed issuers, compared exactly, are addressed, and
// operators are told of its incidents.
func HostChannel(publisher notify.Publisher, issuers, operators []string) *config.NotificationChannel {
	allowed := slices.Clone(issuers)
	return &config.NotificationChannel{Publisher: publisher, Operators: slices.Clone(operators), Addresses: func(issuer string) bool {
		return issuer == "" || slices.Contains(allowed, issuer)
	}}
}
