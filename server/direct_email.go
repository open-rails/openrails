package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/authkit/iam"
	"github.com/open-rails/helpers/message"
	hnotify "github.com/open-rails/helpers/notify"
	"github.com/open-rails/user-intelligence/inbox"
	uinotify "github.com/open-rails/user-intelligence/notify"
	notifypg "github.com/open-rails/user-intelligence/notify/postgres"
	"github.com/open-rails/user-intelligence/outbox"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/notice"
)

const (
	directEmailRateCapMax    = 6
	directEmailRateCapWindow = 24 * time.Hour
	directEmailMaxQueueAge   = 72 * time.Hour
	deploymentEmailScope     = "deployment"
	deploymentProducer       = "openrails-deployment"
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

func (s *Server) initDirectEmail(ctx context.Context, pool, readPool *pgxpool.Pool, sender message.Sender, consoleURL string) error {
	schema := directEmailSchema(&s.cfg.Engine)
	if sender == nil {
		if pool == nil {
			return nil
		}
		var now func() time.Time
		if s.graph != nil && s.graph.Runtime != nil && s.graph.Runtime.Clock != nil {
			now = s.graph.Runtime.Clock.Now
		}
		ob, err := outbox.New(outbox.Config{
			Pool:     pool,
			ReadPool: readPool,
			Schema:   schema,
			Logger:   s.log,
			Now:      now,
		})
		if err != nil {
			return err
		}
		s.directEmailOutbox = ob
		s.directEmailPool = pool
		s.directEmailReadPool = readPool
		return nil
	}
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
	s.directEmailOutbox = de.Outbox()
	s.directEmailPool = pool
	s.directEmailReadPool = readPool
	deployInbox, err := inbox.New(inbox.Config{
		Pool:     pool,
		ReadPool: readPool,
		Schema:   schema,
		Outbox:   s.directEmailOutbox,
		Contacts: deploymentContacts{s},
		Greeting: directEmailGreeting,
		Logger:   s.log,
		Producers: []inbox.Producer{{
			Name:       deploymentProducer,
			Origin:     uinotify.OriginScope{System: deploymentProducer, Scope: "root"},
			Visibility: uinotify.VisibilityTenant,
			Contacts:   message.Scope{Tenant: deploymentEmailScope},
			Rules: map[string]inbox.Rule{
				incidents.NoticeKindOf: {Email: true, Severity: "critical", LinkBaseURL: consoleURL},
			},
		}},
	})
	if err != nil {
		return err
	}
	pub, err := deployInbox.Publisher(deploymentEmailScope, deploymentProducer)
	if err != nil {
		return err
	}
	s.deploymentPub = pub
	return nil
}

// eraseDirectEmailCustomer atomically deletes every direct-email notification
// and outbox record (queued, held, sent, failed, and suppressions) for
// (mid, customerID) in <schema>_messages and stamps
// notification_recipients.erased_at to fence late publications. Never calls
// Inbox.EraseUserTx because DirectEmail.Migrate does not create feedback.
// When Deps.Email is nil, it still erases historical rows in any table that
// exists from an earlier configuration.
func (s *Server) eraseDirectEmailCustomer(ctx context.Context, mid billing.MerchantID, customerID billing.CustomerID) error {
	if s == nil || s.directEmailPool == nil || mid.IsZero() || customerID.IsZero() {
		return nil
	}
	schema := directEmailSchema(&s.cfg.Engine)
	hasOutbox := s.directEmailOutbox != nil
	hasNotifications := s.directEmail != nil
	if s.directEmail == nil {
		var err error
		if hasOutbox {
			hasOutbox, err = directEmailTableExists(ctx, s.directEmailPool, schema, "outbox")
			if err != nil {
				return fmt.Errorf("server: check direct email outbox: %w", err)
			}
		}
		hasNotifications, err = directEmailTableExists(ctx, s.directEmailPool, schema, "notifications")
		if err != nil {
			return fmt.Errorf("server: check direct email notifications: %w", err)
		}
		if !hasOutbox && !hasNotifications {
			return nil
		}
	}
	var notifyStore *notifypg.Store
	if hasNotifications {
		var err error
		notifyStore, err = notifypg.New(s.directEmailPool, notifypg.Config{
			Schema: schema,
			Scope:  mid.String(),
		})
		if err != nil {
			return fmt.Errorf("server: init direct email notification store: %w", err)
		}
	}
	return pgx.BeginFunc(ctx, s.directEmailPool, func(tx pgx.Tx) error {
		if notifyStore != nil {
			if err := notifyStore.EraseRecipientTx(ctx, tx, uinotify.User(customerID.String())); err != nil {
				return fmt.Errorf("server: erase direct email notifications: %w", err)
			}
		}
		if hasOutbox && s.directEmailOutbox != nil {
			if err := s.directEmailOutbox.EraseUserTx(ctx, tx, mid.String(), customerID.String()); err != nil {
				return fmt.Errorf("server: erase direct email outbox: %w", err)
			}
		}
		return nil
	})
}

func directEmailTableExists(ctx context.Context, pool *pgxpool.Pool, schema, table string) (bool, error) {
	var exists bool
	qualified := pgx.Identifier{schema, table}.Sanitize()
	if err := pool.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, qualified).Scan(&exists); err != nil {
		return false, err
	}
	return exists, nil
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
	if scope == deploymentEmailScope {
		return outbox.DeliveryModeLive, nil
	}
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

type deploymentContacts struct{ s *Server }

func (c deploymentContacts) Recipients(ctx context.Context, scope message.Scope, ids []string) (map[string]message.Recipient, error) {
	if c.s == nil || c.s.cp == nil {
		return map[string]message.Recipient{}, nil
	}
	return c.s.cp.Core().Contacts().Recipients(ctx, message.Scope{Tenant: scope.Tenant}, ids)
}

type serverDeploymentPublisher struct{ s *Server }

func (p serverDeploymentPublisher) Publish(ctx context.Context, batch []hnotify.Publication, tx ...pgx.Tx) error {
	if p.s == nil || p.s.deploymentPub == nil {
		return nil
	}
	return p.s.deploymentPub.Publish(ctx, batch, tx...)
}

func (p serverDeploymentPublisher) Withdraw(ctx context.Context, batch []hnotify.Withdrawal, tx ...pgx.Tx) error {
	if p.s == nil || p.s.deploymentPub == nil {
		return nil
	}
	return p.s.deploymentPub.Withdraw(ctx, batch, tx...)
}

// deploymentOperators resolves live AuthKit root-group users holding
// billing.RootConfigRead on each delivery so operator roster changes take
// effect without static configuration or restarts.
func (s *Server) deploymentOperators(ctx context.Context) ([]string, error) {
	if s == nil || s.cp == nil {
		return nil, nil
	}
	ak := s.cp.Core()
	perm, err := ak.Permission(string(billing.RootConfigRead))
	if err != nil {
		return nil, err
	}
	var out []string
	for member, err := range iam.All(func(p iam.PageRequest) (iam.ListPage[iam.GroupMember], error) {
		return ak.Groups().Members(ctx, iam.RootGroup(), iam.MemberQuery{
			Kinds:    []iam.SubjectKind{iam.SubjectKindUser},
			LiveOnly: true,
			Page:     p,
		})
	}) {
		if err != nil {
			return nil, err
		}
		if member.Subject.Kind != iam.SubjectKindUser {
			continue
		}
		id := strings.TrimSpace(member.Subject.ID)
		if id == "" || slices.Contains(out, id) {
			continue
		}
		ok, err := ak.Can(ctx, iam.UserIdentity(id), iam.RootGroup(), perm)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, id)
		}
	}
	return out, nil
}
