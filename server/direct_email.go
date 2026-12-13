package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/helpers/message"
	hnotify "github.com/open-rails/helpers/notify"
	"github.com/open-rails/user-intelligence/inbox"
	"github.com/open-rails/user-intelligence/outbox"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/notice"
)

const (
	directEmailRateCapMax    = 6
	directEmailRateCapWindow = 24 * time.Hour
	directEmailMaxQueueAge   = 72 * time.Hour
)

func directEmailSchema(cfg *embedded.Config) string {
	return config.SchemaName(cfg) + "_messages"
}

func directEmailGreeting(name, _ string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	return "Hi " + name + ","
}

func (s *Server) initDirectEmail(ctx context.Context, pool, readPool *pgxpool.Pool, sender message.Sender) error {
	if sender == nil {
		return nil
	}
	schema := directEmailSchema(&s.cfg.Engine)
	de, err := inbox.NewDirectEmail(inbox.DirectEmailConfig{
		Pool:             pool,
		ReadPool:         readPool,
		Schema:           schema,
		ProcessAllScopes: true,
		System:           "openrails",
		Email:            sender,
		Contacts:         customerContacts{s},
		Greeting:         directEmailGreeting,
		Renderer:         directEmailRenderer{s: s},
		DeliveryModeOf:   s.directEmailDeliveryMode,
		TransactionalRateCap: &outbox.FrequencyCap{
			MaxSends: directEmailRateCapMax,
			Window:   directEmailRateCapWindow,
		},
		MaxQueueAge: directEmailMaxQueueAge,
		Logger:      s.log,
		Now:         s.graph.Runtime.Clock.Now,
	})
	if err != nil {
		return err
	}
	if s.cfg.Engine.Database.SkipMigrations {
		if err := de.Validate(ctx); err != nil {
			return err
		}
	} else {
		if err := de.Migrate(ctx); err != nil {
			return err
		}
	}
	s.directEmail = de
	return nil
}

func (s *Server) startDirectEmail() {
	if s.directEmail == nil {
		return
	}
	s.directEmailMu.Lock()
	defer s.directEmailMu.Unlock()
	if s.directEmailStop != nil {
		return
	}
	runCtx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	s.directEmailStop = stop
	s.directEmailDone = done
	go func() {
		defer close(done)
		if err := s.directEmail.Run(runCtx); err != nil && !errors.Is(err, context.Canceled) {
			s.log.Error("server: direct email outbox stopped", logx.Err(err))
		}
	}()
}

func (s *Server) stopDirectEmail(ctx context.Context) {
	s.directEmailMu.Lock()
	stop := s.directEmailStop
	done := s.directEmailDone
	s.directEmailStop = nil
	s.directEmailDone = nil
	s.directEmailMu.Unlock()
	if stop == nil {
		return
	}
	stop()
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func (s *Server) directEmailDeliveryMode(ctx context.Context, scope string) (outbox.DeliveryMode, error) {
	mid, err := billing.ParseMerchantID(scope)
	if err != nil {
		return outbox.DeliveryModeHold, fmt.Errorf("server: invalid merchant scope %q: %w", scope, err)
	}
	posture, err := (controls.View{DB: s.graph.Runtime.DB}).Read(ctx, mid.UUID())
	if err != nil {
		return outbox.DeliveryModeHold, err
	}
	if posture.ReadOnly() {
		return outbox.DeliveryModeHold, nil
	}
	return outbox.DeliveryModeLive, nil
}

// directEmailRenderer preserves OpenRails' composed billing notice copy and
// fills From from the merchant's profile document when not set by BrandFrom.
type directEmailRenderer struct{ s *Server }

func (r directEmailRenderer) Render(ctx context.Context, req inbox.RenderRequest) (message.Message, bool, error) {
	m := req.Message
	if m.From == nil && r.s.graph != nil {
		if mid, err := merchant.Require(ctx); err == nil && !mid.IsZero() {
			cfg, ok, err := merchantconfig.NewStore(r.s.graph.Runtime.DB).Get(ctx)
			if err == nil && ok && strings.TrimSpace(cfg.Profile.FromEmail) != "" {
				m.From = &message.Address{
					Name:  strings.TrimSpace(cfg.Profile.DisplayName),
					Email: strings.TrimSpace(cfg.Profile.FromEmail),
				}
			}
		}
	}
	return m, true, nil
}

// serverNotifications delegates to any host-supplied NotificationChannels
// first, falling back to the server's built-in User Intelligence direct email
// channel when Deps.Email is configured.
type serverNotifications struct {
	s    *Server
	host embedded.NotificationChannels

	mu         sync.Mutex
	publishers map[billing.MerchantID]hnotify.Publisher
}

func (n *serverNotifications) Channel(mid billing.MerchantID) *embedded.NotificationChannel {
	if n.host != nil {
		if ch := n.host.Channel(mid); ch != nil {
			return ch
		}
	}
	de := n.s.directEmail
	if de == nil {
		return nil
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.publishers == nil {
		n.publishers = map[billing.MerchantID]hnotify.Publisher{}
	}
	pub, ok := n.publishers[mid]
	if !ok {
		raw, err := de.Publisher(mid.String())
		if err != nil {
			n.s.log.Error("server: direct email publisher", "merchant_id", mid, logx.Err(err))
			return nil
		}
		pub = directEmailPublisher{Publisher: raw}
		n.publishers[mid] = pub
	}
	return &embedded.NotificationChannel{
		Merchant:  mid,
		Publisher: pub,
		Issuers:   []string{"*"},
	}
}

// directEmailPublisher filters out inbox-only notice updates and disabled
// facts (notice.Delivery.Send == false) before handing publications to User
// Intelligence's DirectEmail outbox.
type directEmailPublisher struct {
	hnotify.Publisher
}

func (p directEmailPublisher) Publish(ctx context.Context, batch []hnotify.Publication, tx ...pgx.Tx) error {
	if del, ok := notice.DeliveryOf(ctx); ok && !del.Send {
		return nil
	}
	return p.Publisher.Publish(ctx, batch, tx...)
}
