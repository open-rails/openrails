// Package notificationinbox delivers billing notices to the customer's
// account inbox from the merchant's event log, as messages deliver email: a
// fact that changes a notice queues its job with it (billingfact.Record), and
// the job publishes or withdraws the notice through the merchant's channel.
// Each change carries its fact's recorded_at in microseconds as its sequence,
// strictly increasing per merchant in commit order, so jobs may run in any
// order: the inbox ignores a change older than the one it holds. OpenRails
// keeps no state of the inbox's.
package notificationinbox

import (
	"context"
	"slices"
	"sync"

	"github.com/open-rails/user-intelligence/notify"
	"github.com/open-rails/user-intelligence/notify/webhook"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db"
)

// Channels are each merchant's notice channel: the embedded host's, else the
// inbox its merchant document names (billing.NotificationsConfig), reached
// over HTTP and addressing every customer.
type Channels struct {
	host   config.NotificationChannels
	config func() db.MerchantConfig

	mu     sync.Mutex
	remote map[billing.MerchantID]remote
}

type remote struct {
	config    billing.NotificationsConfig
	publisher notify.Publisher
}

// NewChannels resolves channels from the host's and from the merchant
// configuration bound at the time of each call.
func NewChannels(host config.NotificationChannels, merchantConfig func() db.MerchantConfig) *Channels {
	return &Channels{host: host, config: merchantConfig, remote: map[billing.MerchantID]remote{}}
}

// Has reports whether merchant's notices go anywhere (db.NoticeChannels).
func (c *Channels) Has(ctx context.Context, merchant billing.MerchantID) (bool, error) {
	if c.hosted(merchant) != nil {
		return true, nil
	}
	n, err := c.destination(ctx, merchant)
	return n != nil, err
}

// Channel is merchant's channel; nil when its notices go nowhere.
func (c *Channels) Channel(ctx context.Context, merchant billing.MerchantID) (*config.NotificationChannel, error) {
	if ch := c.hosted(merchant); ch != nil {
		return ch, nil
	}
	n, err := c.destination(ctx, merchant)
	if err != nil || n == nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	r, ok := c.remote[merchant]
	if !ok || r.config != *n {
		if err := config.ValidateNotifications(n); err != nil {
			return nil, err
		}
		p, err := webhook.NewPublisher(webhook.Config{BaseURL: n.URL, Producer: n.Producer, Secret: n.Secrets.SigningSecret})
		if err != nil {
			return nil, err
		}
		r = remote{config: *n, publisher: p}
		c.remote[merchant] = r
	}
	return &config.NotificationChannel{Publisher: r.publisher, Addresses: func(string) bool { return true }}, nil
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
// (no issuer) and of the listed issuers, compared exactly, are addressed.
func HostChannel(publisher notify.Publisher, issuers []string) *config.NotificationChannel {
	allowed := slices.Clone(issuers)
	return &config.NotificationChannel{Publisher: publisher, Addresses: func(issuer string) bool {
		return issuer == "" || slices.Contains(allowed, issuer)
	}}
}
