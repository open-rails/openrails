//go:build integration

package critical_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/helpers/message"
	hnotify "github.com/open-rails/helpers/notify"
	"github.com/open-rails/user-intelligence/inbox"
	"github.com/open-rails/user-intelligence/outbox"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/controls"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/notice"
)

type directEmailOption func(*directEmailOpts)

type directEmailOpts struct {
	out           **inbox.DirectEmail
	manual        bool
	rateCap       *outbox.FrequencyCap
	maxQueueAge   time.Duration
	contacts      message.Contacts
	overrideScope bool
}

func captureDirectEmail(dst **inbox.DirectEmail) directEmailOption {
	return func(o *directEmailOpts) { o.out = dst }
}

func manualDirectEmail() directEmailOption {
	return func(o *directEmailOpts) { o.manual = true }
}

func withDirectEmailRateCap(maxSends int, window time.Duration) directEmailOption {
	return func(o *directEmailOpts) {
		o.rateCap = &outbox.FrequencyCap{MaxSends: maxSends, Window: window}
	}
}

func withDirectEmailMaxQueueAge(d time.Duration) directEmailOption {
	return func(o *directEmailOpts) { o.maxQueueAge = d }
}

func withDirectEmailContacts(c message.Contacts) directEmailOption {
	return func(o *directEmailOpts) { o.contacts = c }
}

// withDirectEmail wires User Intelligence's inbox.NewDirectEmail into a
// critical world's Deps.Notifications, with DeliveryModeOf mapping merchant
// writes==readonly (or disarmed book) to outbox.DeliveryModeHold, dynamic
// merchant profile From resolution, greeting, and background outbox delivery.
func withDirectEmail(t *testing.T, sender message.Sender, opts ...directEmailOption) func(*world) {
	t.Helper()
	var cfg directEmailOpts
	for _, fn := range opts {
		fn(&cfg)
	}
	return func(w *world) {
		schema := w.schema + "_direct_email"
		_, err := w.pool.Exec(t.Context(), "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize())
		require.NoError(t, err)
		t.Cleanup(func() {
			_, _ = w.pool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
		})

		contacts := cfg.contacts
		if contacts == nil {
			contacts = message.ContactsFunc(func(ctx context.Context, scope message.Scope, ids []string) (map[string]message.Recipient, error) {
				out := map[string]message.Recipient{}
				mid, err := billing.ParseMerchantID(scope.Tenant)
				if err != nil {
					return out, nil
				}
				rt := internalengine.Graph(w.engine).Runtime
				customers := make([]uuid.UUID, 0, len(ids))
				for _, id := range ids {
					if u, err := uuid.Parse(id); err == nil {
						customers = append(customers, u)
					}
				}
				found, err := rt.Contacts.Contacts(ctx, mid, customers)
				if err != nil {
					return nil, err
				}
				for id, c := range found {
					name := c.Name
					if name == "" {
						name = c.Username
					}
					out[id.String()] = message.Recipient{UserID: id.String(), Name: name, Email: c.Email}
				}
				return out, nil
			})
		}

		de, err := inbox.NewDirectEmail(inbox.DirectEmailConfig{
			Pool:             w.pool,
			Schema:           schema,
			ProcessAllScopes: true,
			System:           "openrails",
			Email:            sender,
			Contacts:         contacts,
			Greeting: func(name, _ string) string {
				name = strings.TrimSpace(name)
				if name == "" {
					return ""
				}
				return "Hi " + name + ","
			},
			Renderer: inbox.RendererFunc(func(ctx context.Context, req inbox.RenderRequest) (message.Message, bool, error) {
				m := req.Message
				if m.From == nil && w.engine != nil {
					if mid, err := merchant.Require(ctx); err == nil && !mid.IsZero() {
						rt := internalengine.Graph(w.engine).Runtime
						mcfg, ok, err := merchantconfig.NewStore(rt.DB).Get(ctx)
						if err == nil && ok && strings.TrimSpace(mcfg.Profile.FromEmail) != "" {
							m.From = &message.Address{
								Name:  strings.TrimSpace(mcfg.Profile.DisplayName),
								Email: strings.TrimSpace(mcfg.Profile.FromEmail),
							}
						}
					}
				}
				return m, true, nil
			}),
			DeliveryModeOf: func(ctx context.Context, scope string) (outbox.DeliveryMode, error) {
				mid, err := billing.ParseMerchantID(scope)
				if err != nil {
					return outbox.DeliveryModeHold, fmt.Errorf("direct email: invalid scope %q: %w", scope, err)
				}
				rt := internalengine.Graph(w.engine).Runtime
				posture, err := (controls.View{DB: rt.DB}).Read(ctx, mid.UUID())
				if err != nil {
					return outbox.DeliveryModeHold, err
				}
				if posture.ReadOnly() {
					return outbox.DeliveryModeHold, nil
				}
				return outbox.DeliveryModeLive, nil
			},
			TransactionalRateCap: cfg.rateCap,
			MaxQueueAge:          cfg.maxQueueAge,
			Poll:                 20 * time.Millisecond,
			Now:                  w.clock.Now,
		})
		require.NoError(t, err)
		require.NoError(t, de.Migrate(t.Context()))

		if !cfg.manual {
			runCtx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				defer close(done)
				_ = de.Run(runCtx)
			}()
			t.Cleanup(func() {
				cancel()
				<-done
			})
		}
		if cfg.out != nil {
			*cfg.out = de
		}
		w.deps.Notifications = &directEmailChannels{de: de}
	}
}

type directEmailChannels struct {
	de *inbox.DirectEmail

	mu         sync.Mutex
	publishers map[billing.MerchantID]hnotify.Publisher
}

func (c *directEmailChannels) Channel(mid billing.MerchantID) *embedded.NotificationChannel {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.publishers == nil {
		c.publishers = map[billing.MerchantID]hnotify.Publisher{}
	}
	pub, ok := c.publishers[mid]
	if !ok {
		raw, err := c.de.Publisher(mid.String())
		if err != nil {
			return nil
		}
		pub = directEmailFilterPublisher{Publisher: raw}
		c.publishers[mid] = pub
	}
	return &embedded.NotificationChannel{
		Merchant:  mid,
		Publisher: pub,
		Issuers:   []string{"*"},
	}
}

type directEmailFilterPublisher struct {
	hnotify.Publisher
}

func (p directEmailFilterPublisher) Publish(ctx context.Context, batch []hnotify.Publication, tx ...pgx.Tx) error {
	if del, ok := notice.DeliveryOf(ctx); ok && !del.Send {
		return nil
	}
	return p.Publisher.Publish(ctx, batch, tx...)
}
