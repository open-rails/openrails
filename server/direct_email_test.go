package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jonboulle/clockwork"
	"github.com/open-rails/helpers/message"
	hnotify "github.com/open-rails/helpers/notify"
	uinotify "github.com/open-rails/user-intelligence/notify"
	notifypg "github.com/open-rails/user-intelligence/notify/postgres"
	"github.com/open-rails/user-intelligence/outbox"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/app"
)

func TestDirectEmailSchema(t *testing.T) {
	if got := directEmailSchema(&embedded.Config{}); got != "billing_messages" {
		t.Fatalf("directEmailSchema(default) = %q, want %q", got, "billing_messages")
	}
	cfg := &embedded.Config{Database: billing.DatabaseConfig{Schema: "acme"}}
	if got := directEmailSchema(cfg); got != "acme_messages" {
		t.Fatalf("directEmailSchema(acme) = %q, want %q", got, "acme_messages")
	}
}

func TestDirectEmailGreeting(t *testing.T) {
	if got := directEmailGreeting("", "en"); got != "" {
		t.Fatalf("directEmailGreeting(empty) = %q, want empty", got)
	}
	if got := directEmailGreeting("   ", "en"); got != "" {
		t.Fatalf("directEmailGreeting(spaces) = %q, want empty", got)
	}
	if got := directEmailGreeting("  Ada ", "en"); got != "Hi Ada," {
		t.Fatalf("directEmailGreeting(Ada) = %q, want %q", got, "Hi Ada,")
	}
}

func TestInitDirectEmailNilSender(t *testing.T) {
	s := &Server{}
	if err := s.initDirectEmail(context.Background(), nil, nil, nil, ""); err != nil {
		t.Fatalf("initDirectEmail(nil) = %v, want nil", err)
	}
	if s.DirectEmail() != nil {
		t.Fatal("DirectEmail() != nil when sender is nil")
	}
	if err := s.eraseDirectEmailCustomer(context.Background(), billing.MerchantID(uuid.New()), billing.CustomerID(uuid.New())); err != nil {
		t.Fatalf("eraseDirectEmailCustomer with nil outbox = %v, want nil", err)
	}
}

func TestDirectEmailDeliveryModeInvalidScopeFailsClosed(t *testing.T) {
	s := &Server{}
	mode, err := s.directEmailDeliveryMode(context.Background(), "not-a-merchant-id")
	if err == nil {
		t.Fatal("directEmailDeliveryMode(invalid) err = nil, want error")
	}
	if mode != outbox.DeliveryModeHold {
		t.Fatalf("directEmailDeliveryMode(invalid) = %q, want %q", mode, outbox.DeliveryModeHold)
	}
	mode, err = s.directEmailDeliveryMode(context.Background(), deploymentEmailScope)
	if err != nil {
		t.Fatalf("directEmailDeliveryMode(deployment) err = %v, want nil", err)
	}
	if mode != outbox.DeliveryModeLive {
		t.Fatalf("directEmailDeliveryMode(deployment) = %q, want %q", mode, outbox.DeliveryModeLive)
	}
}

func TestServerDeploymentOperatorsNilControlPlane(t *testing.T) {
	s := &Server{}
	ops, err := s.deploymentOperators(context.Background())
	if err != nil || len(ops) != 0 {
		t.Fatalf("deploymentOperators(nil cp) = (%v, %v), want (nil, nil)", ops, err)
	}
	pub := serverDeploymentPublisher{s: s}
	if err := pub.Publish(context.Background(), nil); err != nil {
		t.Fatalf("Publish(nil pub) = %v, want nil", err)
	}
	if err := pub.Withdraw(context.Background(), nil); err != nil {
		t.Fatalf("Withdraw(nil pub) = %v, want nil", err)
	}
}

func TestServerNotificationsFallbackAndPrecedence(t *testing.T) {
	mid := billing.MerchantID(uuid.New())
	s := &Server{}

	// Without host channels or DirectEmail, Channel returns nil cleanly.
	n := &serverNotifications{s: s}
	if ch := n.Channel(mid); ch != nil {
		t.Fatalf("Channel without host or DirectEmail = %v, want nil", ch)
	}

	// Host channels take precedence when present.
	hostCh := &embedded.NotificationChannel{Merchant: mid, Issuers: []string{"https://app.example"}}
	n = &serverNotifications{
		s: s,
		host: stubNotificationChannels(func(id billing.MerchantID) *embedded.NotificationChannel {
			if id == mid {
				return hostCh
			}
			return nil
		}),
	}
	if got := n.Channel(mid); got != hostCh {
		t.Fatalf("Channel with host = %v, want host channel", got)
	}
}

func TestDirectEmailRuntimeCustomerErasedHook(t *testing.T) {
	rt := &app.Runtime{}
	var gotMerchant billing.MerchantID
	var gotCustomer billing.CustomerID
	calls := 0
	rt.AddCustomerErasedHook(func(_ context.Context, mid billing.MerchantID, cid billing.CustomerID) error {
		calls++
		gotMerchant = mid
		gotCustomer = cid
		return nil
	})

	// Zero IDs are ignored.
	if err := rt.OnCustomerErased(context.Background(), billing.MerchantID{}, billing.CustomerID(uuid.New())); err != nil {
		t.Fatalf("OnCustomerErased(zero merchant) = %v, want nil", err)
	}
	if calls != 0 {
		t.Fatalf("hook called %d times for zero merchant, want 0", calls)
	}

	mid := billing.MerchantID(uuid.New())
	cid := billing.CustomerID(uuid.New())
	if err := rt.OnCustomerErased(context.Background(), mid, cid); err != nil {
		t.Fatalf("OnCustomerErased = %v, want nil", err)
	}
	if calls != 1 || gotMerchant != mid || gotCustomer != cid {
		t.Fatalf("hook called %d times with (%v, %v), want 1 with (%v, %v)", calls, gotMerchant, gotCustomer, mid, cid)
	}

	// Hook errors propagate.
	boom := errors.New("outbox unavailable")
	rt.AddCustomerErasedHook(func(context.Context, billing.MerchantID, billing.CustomerID) error { return boom })
	if err := rt.OnCustomerErased(context.Background(), mid, cid); !errors.Is(err, boom) {
		t.Fatalf("OnCustomerErased error = %v, want %v", err, boom)
	}
}

func TestRuntimeHeldMailCounter(t *testing.T) {
	rt := &app.Runtime{}
	mid := billing.MerchantID(uuid.New())

	if n, err := rt.HeldMailCount(context.Background(), mid); err != nil || n != 0 {
		t.Fatalf("HeldMailCount(unset) = (%d, %v), want (0, nil)", n, err)
	}
	rt.SetHeldMailCounter(func(_ context.Context, got billing.MerchantID) (int64, error) {
		if got != mid {
			return 0, fmt.Errorf("unexpected merchant %v", got)
		}
		return 7, nil
	})
	if n, err := rt.HeldMailCount(context.Background(), billing.MerchantID{}); err != nil || n != 0 {
		t.Fatalf("HeldMailCount(zero) = (%d, %v), want (0, nil)", n, err)
	}
	if n, err := rt.HeldMailCount(context.Background(), mid); err != nil || n != 7 {
		t.Fatalf("HeldMailCount = (%d, %v), want (7, nil)", n, err)
	}
}

func TestDirectEmailEraseCustomerHistoricalRows(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_TEST_DB_URL"))
	if dsn == "" {
		dsn = strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	}
	if dsn == "" {
		dsn = strings.TrimSpace(os.Getenv("OPENRAILS_E2E_DSN"))
	}
	if dsn == "" {
		t.Skip("OPENRAILS_TEST_DB_URL / OPENRAILS_CRITICAL_DSN / OPENRAILS_E2E_DSN is not set")
	}

	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	t.Cleanup(pool.Close)

	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	baseSchema := "de_erase_" + suffix
	msgSchema := baseSchema + "_messages"
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{msgSchema}.Sanitize()))
	})

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	merchantA := billing.MerchantID(uuid.New())
	merchantB := billing.MerchantID(uuid.New())
	sharedCust := billing.CustomerID(uuid.New())

	// 1. Fresh deployment with Deps.Email == nil (table never migrated): erasure is a clean no-op.
	freshSrv := &Server{
		cfg: Config{Engine: embedded.Config{Database: billing.DatabaseConfig{Schema: baseSchema}}},
		log: logger,
	}
	if err := freshSrv.initDirectEmail(ctx, pool, nil, nil, ""); err != nil {
		t.Fatalf("initDirectEmail(nil sender, fresh schema): %v", err)
	}
	if freshSrv.DirectEmail() != nil {
		t.Fatal("DirectEmail() != nil when sender is nil")
	}
	if err := freshSrv.eraseDirectEmailCustomer(ctx, merchantA, sharedCust); err != nil {
		t.Fatalf("eraseDirectEmailCustomer on unmigrated schema: %v", err)
	}

	// 2. Enabled sender migrates <schema>_messages and sends/fails rows for two merchants sharing customer UUID.
	rt := &app.Runtime{Clock: clockwork.NewFakeClock()}
	srv := &Server{
		cfg:   Config{Engine: embedded.Config{Database: billing.DatabaseConfig{Schema: baseSchema}}},
		graph: &app.App{Runtime: rt},
		log:   logger,
	}
	if err := srv.initDirectEmail(ctx, pool, nil, stubEmailSender{}, ""); err != nil {
		t.Fatalf("initDirectEmail(enabled): %v", err)
	}
	rt.AddCustomerErasedHook(srv.eraseDirectEmailCustomer)

	seeder, err := outbox.New(outbox.Config{
		Pool:   pool,
		Schema: msgSchema,
		Email:  stubEmailSender{},
		Logger: logger,
	})
	if err != nil {
		t.Fatalf("outbox.New(seeder): %v", err)
	}
	queueAndSetStatus := func(mid billing.MerchantID, id, status string) {
		t.Helper()
		scoped, err := seeder.ForScope(mid.String())
		if err != nil {
			t.Fatalf("ForScope: %v", err)
		}
		if err := scoped.Email().Send(ctx, message.Message{
			ID:       id,
			To:       message.Recipient{UserID: sharedCust.String(), Email: "alice@example.test"},
			Category: "openrails.one_off_purchase_completed",
			Title:    "Receipt",
		}); err != nil {
			t.Fatalf("Send(%s): %v", id, err)
		}
		if status != "" {
			tbl := pgx.Identifier{msgSchema, "outbox"}.Sanitize()
			query := `UPDATE ` + tbl + ` SET status=$1, due_at=NULL WHERE scope=$2 AND message_id=$3`
			if status == "sent" {
				query = `UPDATE ` + tbl + ` SET status=$1, due_at=NULL, sent_at=now() WHERE scope=$2 AND message_id=$3`
			}
			if _, err := pool.Exec(ctx, query, status, mid.String(), id); err != nil {
				t.Fatalf("mark status %s: %v", status, err)
			}
		}
	}
	countRows := func(mid billing.MerchantID) int {
		t.Helper()
		tbl := pgx.Identifier{msgSchema, "outbox"}.Sanitize()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM `+tbl+` WHERE scope=$1 AND user_id=$2`, mid.String(), sharedCust.String()).Scan(&n); err != nil {
			t.Fatalf("count outbox rows: %v", err)
		}
		return n
	}
	countNotifications := func(mid billing.MerchantID) int {
		t.Helper()
		tbl := pgx.Identifier{msgSchema, "notifications"}.Sanitize()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM `+tbl+` WHERE scope=$1 AND audience='user' AND recipient=$2`, mid.String(), sharedCust.String()).Scan(&n); err != nil {
			t.Fatalf("count notifications rows: %v", err)
		}
		return n
	}
	recipientErased := func(mid billing.MerchantID) bool {
		t.Helper()
		tbl := pgx.Identifier{msgSchema, "notification_recipients"}.Sanitize()
		var erased bool
		err := pool.QueryRow(ctx, `SELECT erased_at IS NOT NULL FROM `+tbl+` WHERE scope=$1 AND audience='user' AND recipient=$2`, mid.String(), sharedCust.String()).Scan(&erased)
		if errors.Is(err, pgx.ErrNoRows) {
			return false
		}
		if err != nil {
			t.Fatalf("check recipient erased_at: %v", err)
		}
		return erased
	}
	publishNotice := func(mid billing.MerchantID, id string, seq int64) {
		t.Helper()
		store, err := notifypg.New(pool, notifypg.Config{Schema: msgSchema, Scope: mid.String()})
		if err != nil {
			t.Fatalf("notifypg.New: %v", err)
		}
		pub, err := store.Publisher(uinotify.Producer{
			Origin:     uinotify.OriginScope{System: "openrails", Scope: mid.String()},
			Visibility: uinotify.VisibilityTenant,
		})
		if err != nil {
			t.Fatalf("store.Publisher: %v", err)
		}
		if err := pub.Publish(ctx, []hnotify.Publication{{
			RecipientID: sharedCust.String(),
			ID:          mid.String() + ":" + id,
			Sequence:    seq,
			Kind:        "openrails.one_off_purchase_completed",
			Data:        json.RawMessage(`{"title":"Receipt","body":"Paid"}`),
			CreatedAt:   time.Now().UTC(),
		}}); err != nil {
			t.Fatalf("Publish(%s): %v", id, err)
		}
	}

	queueAndSetStatus(merchantA, "a-sent", "sent")
	queueAndSetStatus(merchantA, "a-failed", "failed")
	queueAndSetStatus(merchantB, "b-sent", "sent")
	queueAndSetStatus(merchantB, "b-failed", "failed")
	publishNotice(merchantA, "event:old-a", 100)
	publishNotice(merchantB, "event:old-b", 100)

	if got := countRows(merchantA); got != 2 {
		t.Fatalf("merchantA outbox rows = %d, want 2", got)
	}
	if got := countRows(merchantB); got != 2 {
		t.Fatalf("merchantB outbox rows = %d, want 2", got)
	}
	if got := countNotifications(merchantA); got != 1 {
		t.Fatalf("merchantA notifications rows = %d, want 1", got)
	}
	if got := countNotifications(merchantB); got != 1 {
		t.Fatalf("merchantB notifications rows = %d, want 1", got)
	}

	// Erasure on merchantA via Runtime.OnCustomerErased deletes merchantA's outbox and
	// notifications rows, stamps erased_at to fence late publishes, and spares merchantB.
	if err := rt.OnCustomerErased(ctx, merchantA, sharedCust); err != nil {
		t.Fatalf("OnCustomerErased(merchantA): %v", err)
	}
	if got := countRows(merchantA); got != 0 {
		t.Fatalf("merchantA outbox rows after erasure = %d, want 0", got)
	}
	if got := countNotifications(merchantA); got != 0 {
		t.Fatalf("merchantA notifications rows after erasure = %d, want 0", got)
	}
	if !recipientErased(merchantA) {
		t.Fatal("merchantA notification_recipients.erased_at not stamped")
	}
	// Late publication for erased customer on merchantA is fenced and drops cleanly.
	publishNotice(merchantA, "event:late-a", 200)
	if got := countNotifications(merchantA); got != 0 {
		t.Fatalf("merchantA notifications rows after fenced late publish = %d, want 0", got)
	}
	if got := countRows(merchantB); got != 2 {
		t.Fatalf("merchantB outbox rows after merchantA erasure = %d, want 2", got)
	}
	if got := countNotifications(merchantB); got != 1 {
		t.Fatalf("merchantB notifications rows after merchantA erasure = %d, want 1", got)
	}
	if recipientErased(merchantB) {
		t.Fatal("merchantB notification_recipients.erased_at must stay NULL")
	}

	// 3. After SMTP sender is removed (Deps.Email == nil), erasure-only handle still cleans
	// merchantB's historical outbox and notifications rows and stamps erased_at.
	rtNoMail := &app.Runtime{Clock: clockwork.NewFakeClock()}
	srvNoMail := &Server{
		cfg:   Config{Engine: embedded.Config{Database: billing.DatabaseConfig{Schema: baseSchema}}},
		graph: &app.App{Runtime: rtNoMail},
		log:   logger,
	}
	if err := srvNoMail.initDirectEmail(ctx, pool, nil, nil, ""); err != nil {
		t.Fatalf("initDirectEmail(nil sender, existing schema): %v", err)
	}
	if srvNoMail.DirectEmail() != nil {
		t.Fatal("DirectEmail() != nil when sender is nil")
	}
	rtNoMail.AddCustomerErasedHook(srvNoMail.eraseDirectEmailCustomer)

	if err := rtNoMail.OnCustomerErased(ctx, merchantB, sharedCust); err != nil {
		t.Fatalf("OnCustomerErased(merchantB, nil sender): %v", err)
	}
	if got := countRows(merchantB); got != 0 {
		t.Fatalf("merchantB outbox rows after nil-sender erasure = %d, want 0", got)
	}
	if got := countNotifications(merchantB); got != 0 {
		t.Fatalf("merchantB notifications rows after nil-sender erasure = %d, want 0", got)
	}
	if !recipientErased(merchantB) {
		t.Fatal("merchantB notification_recipients.erased_at not stamped after nil-sender erasure")
	}
}

type stubEmailSender struct{}

func (stubEmailSender) Send(context.Context, message.Message) error { return nil }
func (stubEmailSender) CheckHealth(context.Context) error           { return nil }

type stubNotificationChannels func(billing.MerchantID) *embedded.NotificationChannel

func (f stubNotificationChannels) Channel(mid billing.MerchantID) *embedded.NotificationChannel {
	return f(mid)
}
