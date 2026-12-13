//go:build integration

package messages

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
	"github.com/open-rails/helpers/notify"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/abusestate"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/eventlog"
	"github.com/open-rails/openrails/internal/identity"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/notice"
	"github.com/open-rails/openrails/internal/notificationinbox"
)

type capturingPublisher struct {
	published []notify.Publication
}

func (p *capturingPublisher) Publish(_ context.Context, batch []notify.Publication, _ ...pgx.Tx) error {
	p.published = append(p.published, batch...)
	return nil
}

func (p *capturingPublisher) Withdraw(context.Context, []notify.Withdrawal, ...pgx.Tx) error {
	return nil
}

type staticChannels struct {
	ch *config.NotificationChannel
}

func (s staticChannels) Channel(billing.MerchantID) *config.NotificationChannel { return s.ch }

type capturingSender struct {
	sent []message.Message
}

func (s *capturingSender) Send(_ context.Context, m message.Message) error {
	s.sent = append(s.sent, m)
	return nil
}

func (s *capturingSender) CheckHealth(context.Context) error { return nil }

type staticMerchantMessages struct {
	messages billing.MessageSettings
}

func (s staticMerchantMessages) MerchantSettings(context.Context, billing.MerchantID) (string, billing.MerchantSettings, error) {
	return "Alpha", billing.MerchantSettings{}, nil
}

func (s staticMerchantMessages) MerchantMessages(context.Context, billing.MerchantID) (billing.MessageSettings, error) {
	return s.messages, nil
}

func (s staticMerchantMessages) StoredCurrencies(context.Context, billing.MerchantID) ([]billing.PricingUnit, error) {
	return nil, nil
}

func (s staticMerchantMessages) MerchantNotifications(context.Context, billing.MerchantID) (*billing.NotificationsConfig, error) {
	return nil, nil
}

func (s staticMerchantMessages) MerchantEventNotices(context.Context, billing.MerchantID) (*billing.EventNoticesConfig, error) {
	return nil, nil
}

func (s staticMerchantMessages) LoadMerchantConfig(context.Context, billing.MerchantID) error {
	return nil
}

type deliverTestPG struct {
	pool   *pgxpool.Pool
	db     *db.DB
	schema string
	logger *slog.Logger
	mid    uuid.UUID
}

func newDeliverTestPG(t *testing.T) *deliverTestPG {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "messages_deliv_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	mid := uuid.New()
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.merchants (id, slug, status, writes, destructive_armed) VALUES ($1, $2, 'active', 'full', true)`,
		mid, "alpha-"+mid.String()[:8])
	require.NoError(t, err)

	return &deliverTestPG{
		pool:   rawPool,
		db:     database,
		schema: schema,
		logger: logger,
		mid:    mid,
	}
}

func (f *deliverTestPG) seedCustomerAndFact(t *testing.T, eventID, eventType string, payload []byte, backdateBy time.Duration) uuid.UUID {
	t.Helper()
	ctx := t.Context()
	cid := uuid.New()
	_, err := f.db.DataPool().Exec(ctx,
		`INSERT INTO billing.customers (id, merchant_id, key) VALUES ($1, $2, $3)`,
		cid, f.mid, "cus-"+cid.String()[:8])
	require.NoError(t, err)

	occurredAt := time.Now().UTC().Add(-backdateBy)
	err = f.db.MerchantTx(merchant.WithID(ctx, billing.MerchantID(f.mid)), func(ctx context.Context, tx pgx.Tx) error {
		return eventlog.Append(ctx, gen.New(tx), eventlog.Event{
			MerchantID:  f.mid,
			ID:          eventID,
			Source:      "notification",
			Type:        eventType,
			OccurredAt:  occurredAt,
			SubjectType: "customer",
			SubjectID:   cid.String(),
			Data:        payload,
		})
	})
	require.NoError(t, err)

	if backdateBy > 0 {
		eventsTbl := pgx.Identifier{f.schema, "eventlog_events"}.Sanitize()
		_, err = f.pool.Exec(ctx, "ALTER TABLE "+eventsTbl+" DISABLE TRIGGER eventlog_immutable")
		require.NoError(t, err)
		t.Cleanup(func() {
			_, _ = f.pool.Exec(context.Background(), "ALTER TABLE "+eventsTbl+" ENABLE TRIGGER eventlog_immutable")
		})
		_, err = f.pool.Exec(ctx,
			"UPDATE "+eventsTbl+" SET recorded_at = now() - $3::interval WHERE merchant_id = $1 AND id = $2",
			f.mid, eventID, fmt.Sprintf("%d seconds", int64(backdateBy/time.Second)))
		require.NoError(t, err)
		_, err = f.pool.Exec(ctx, "ALTER TABLE "+eventsTbl+" ENABLE TRIGGER eventlog_immutable")
		require.NoError(t, err)
	}
	return cid
}

// A one-time notice past MaxWait (50 hours old) is still published to a
// notify.Publisher destination (never dropped during a >48h destination
// outage), while Direct still drops it at MaxWait.
func TestOneTimeNoticePastMaxWaitPublishesToPublisherAndDropsOnDirect(t *testing.T) {
	pg := newDeliverTestPG(t)
	payload, err := json.Marshal(models.NotificationData{
		Currency:    "USD",
		Amount:      amount(10_000_000),
		ProductName: "Pass",
	})
	require.NoError(t, err)

	eventID := "ntf_" + uuid.NewString()
	customerID := pg.seedCustomerAndFact(t, eventID, string(models.NotificationOneOffPurchaseCompleted), payload, MaxWait+2*time.Hour)
	clock := clockwork.NewFakeClockAt(time.Now().UTC())
	args := notice.Args{
		MerchantID: pg.mid,
		EventID:    eventID,
		Livemode:   true,
	}

	t.Run("publishing_destination", func(t *testing.T) {
		pub := &capturingPublisher{}
		channels := notificationinbox.NewChannels(staticChannels{ch: &config.NotificationChannel{
			Publisher: pub,
			Addresses: func(string) bool { return true },
			Endpoint:  notificationinbox.HostEndpoint,
		}}, nil, nil)
		svc := &Service{
			DB:           pg.db,
			Destinations: channels,
			Profiles:     merchantconfig.NewStore(pg.db),
			Clock:        clock,
			Log:          pg.logger,
		}
		require.NoError(t, svc.Deliver(t.Context(), args))
		require.Len(t, pub.published, 1, "expected 1 publication past MaxWait")
		got := pub.published[0]
		require.Equal(t, customerID.String(), got.RecipientID)
		require.Equal(t, Category(string(models.NotificationOneOffPurchaseCompleted)), got.Kind)
	})

	t.Run("direct_destination", func(t *testing.T) {
		sender := &capturingSender{}
		channels := notificationinbox.NewChannels(staticChannels{ch: nil}, nil, nil)
		svc := &Service{
			DB:           pg.db,
			Email:        sender,
			Destinations: channels,
			Profiles:     merchantconfig.NewStore(pg.db),
			Clock:        clock,
			Log:          pg.logger,
		}
		require.NoError(t, svc.Deliver(t.Context(), args))
		require.Empty(t, sender.sent, "expected direct message past MaxWait to be dropped")
	})
}

func TestDeliverPropagatesCustomerAndMerchantLocale(t *testing.T) {
	pg := newDeliverTestPG(t)
	now := time.Now().UTC().Truncate(time.Second)
	months := 12
	renewalAt := now.Add(20 * 24 * time.Hour)
	payload, err := json.Marshal(models.NotificationData{
		Currency:              "USD",
		Amount:                amount(99_000_000),
		ProductName:           "Pro Annual",
		PeriodEndsAt:          &renewalAt,
		BillingIntervalMonths: &months,
		Reason:                "annual",
	})
	require.NoError(t, err)
	clock := clockwork.NewFakeClockAt(now)

	run := func(customerLocale, defaultLocale string) content {
		t.Helper()
		eventID := "ntf_" + uuid.NewString()
		cid := pg.seedCustomerAndFact(t, eventID, string(models.NotificationSubscriptionRenewalUpcoming), payload, 0)
		if customerLocale != "" {
			_, err := pg.db.DataPool().Exec(t.Context(),
				`INSERT INTO billing.checkout_sessions (merchant_id, customer_id, origin, status, draft_lines, payment_status, expires_at, language)
				 VALUES ($1, $2, 'customer', 'draft', '[]'::jsonb, 'requires_payment_method', now() + interval '1 hour', $3)`,
				pg.mid, cid, customerLocale)
			require.NoError(t, err)
		}
		pg.db.SetMerchantConfig(staticMerchantMessages{
			messages: billing.MessageSettings{DefaultLocale: defaultLocale},
		})
		pub := &capturingPublisher{}
		channels := notificationinbox.NewChannels(staticChannels{ch: &config.NotificationChannel{
			Publisher: pub,
			Addresses: func(string) bool { return true },
			Endpoint:  notificationinbox.HostEndpoint,
		}}, nil, nil)
		svc := &Service{
			DB:           pg.db,
			Destinations: channels,
			Profiles:     merchantconfig.NewStore(pg.db),
			Clock:        clock,
			Log:          pg.logger,
		}
		require.NoError(t, svc.Deliver(t.Context(), notice.Args{
			MerchantID: pg.mid,
			EventID:    eventID,
			Livemode:   true,
		}))
		require.Len(t, pub.published, 1)
		c, err := contentFromData(pub.published[0])
		require.NoError(t, err)
		return c
	}

	require.Equal(t, "ja", run("ja", "es").Locale, "customer locale should take precedence")
	require.Equal(t, "es", run("", "es").Locale, "merchant default locale should apply when customer locale is absent")
	require.Equal(t, "en", run("", "").Locale, "fallback locale should be en")
}

type staticContacts struct {
	email string
}

func (c staticContacts) Recipients(_ context.Context, _ message.Scope, subjects []string) (map[string]message.Recipient, error) {
	out := make(map[string]message.Recipient, len(subjects))
	for _, s := range subjects {
		out[s] = message.Recipient{UserID: s, Email: c.email}
	}
	return out, nil
}

type hookSender struct {
	onSend func(message.Message) error
}

func (s *hookSender) Send(_ context.Context, m message.Message) error { return s.onSend(m) }
func (s *hookSender) CheckHealth(context.Context) error               { return nil }

func TestDirectRollbackAcrossHourBoundaryDoesNotPolluteNextHour(t *testing.T) {
	pg := newDeliverTestPG(t)
	t0 := time.Date(2026, 12, 7, 12, 59, 59, 0, time.UTC)
	clock := clockwork.NewFakeClockAt(t0)
	abuse := abusestate.New(pg.logger, nil)
	abuse.SetClock(clock.Now)

	mid := billing.MerchantID(pg.mid)
	customerID := uuid.New()
	_, err := pg.db.DataPool().Exec(t.Context(),
		`INSERT INTO billing.customers (id, merchant_id, key) VALUES ($1, $2, $3)`,
		customerID, pg.mid, "cus-direct-"+customerID.String()[:8])
	require.NoError(t, err)

	sender := &hookSender{
		onSend: func(message.Message) error {
			// Send takes 2 seconds, crossing into 13:00:01 UTC, then fails.
			clock.Advance(2 * time.Second)
			return errors.New("smtp timeout")
		},
	}

	svc := &Service{
		Email: sender,
		Recipients: identity.Notifier{
			Host: staticContacts{email: "alice@example.com"},
			Kept: identity.Kept{DB: pg.db},
		},
		Abuse: abuse,
		Clock: clock,
		Log:   pg.logger,
	}

	rawData, err := json.Marshal(content{Title: "Receipt", Body: "Thanks", Livemode: true})
	require.NoError(t, err)
	pub := notify.Publication{
		ID:          "pub_1",
		Kind:        "openrails.one_off_purchase_completed",
		RecipientID: customerID.String(),
		Data:        rawData,
	}

	ctx := merchant.WithID(t.Context(), mid)
	ctx = notice.WithDelivery(ctx, notice.Delivery{Send: true, EventID: "evt_1", Age: time.Second})

	err = svc.Direct().Publish(ctx, []notify.Publication{pub})
	require.ErrorIs(t, err, ErrSendFailed)

	// Now in the 13:00 hour: the failed 12:59 send must NOT have written -1 into
	// the 13:00 hour window (which would allow RateCap+1 sends in 13:00).
	sent := 0
	sender.onSend = func(message.Message) error {
		sent++
		return nil
	}
	for range RateCap {
		require.NoError(t, svc.Direct().Publish(ctx, []notify.Publication{pub}))
	}
	require.Equal(t, RateCap, sent)

	// The (RateCap+1)th send in the 13:00 hour MUST hit the cap (count == RateCap+1).
	key := "customer_message:" + mid.String() + ":" + customerID.String()
	nextCount, _ := abuse.Count(ctx, key, 1, RateWindow)
	require.EqualValues(t, RateCap+1, nextCount, "13:00 window must have exactly RateCap sends, not RateCap-1")
}

func TestReadOnlyAccessEndedHeldThenDeliveredPastMaxWaitToPublisher(t *testing.T) {
	pg := newDeliverTestPG(t)
	now := time.Now().UTC().Truncate(time.Second)
	subID := billing.SubscriptionID(uuid.New())
	prodID := billing.ProductID(uuid.New())
	endedAt := now.Add(-(MaxWait + 2*time.Hour))
	payload, err := json.Marshal(models.NotificationData{
		SubscriptionID: subID,
		ProductID:      prodID,
		ProductName:    "VIP",
		Reason:         "access_ended",
		AccessEnded:    true,
		EndedAt:        &endedAt,
	})
	require.NoError(t, err)

	eventID := "ntf_" + uuid.NewString()
	customerID := pg.seedCustomerAndFact(t, eventID, string(models.NotificationSubscriptionEnded), payload, MaxWait+2*time.Hour)
	clock := clockwork.NewFakeClockAt(now)
	args := notice.Args{
		MerchantID: pg.mid,
		EventID:    eventID,
		ReadOnly:   true,
		Livemode:   true,
	}

	// Put merchant into writes = readonly.
	_, err = pg.db.DataPool().Exec(t.Context(), `UPDATE billing.merchants SET writes = 'readonly' WHERE id = $1`, pg.mid)
	require.NoError(t, err)

	pub := &capturingPublisher{}
	pubSvc := &Service{
		DB: pg.db,
		Destinations: notificationinbox.NewChannels(staticChannels{ch: &config.NotificationChannel{
			Publisher: pub,
			Addresses: func(string) bool { return true },
			Endpoint:  notificationinbox.HostEndpoint,
		}}, nil, nil),
		Profiles: merchantconfig.NewStore(pg.db),
		Clock:    clock,
		Log:      pg.logger,
	}
	sender := &capturingSender{}
	directSvc := &Service{
		DB:           pg.db,
		Email:        sender,
		Destinations: notificationinbox.NewChannels(staticChannels{ch: nil}, nil, nil),
		Recipients: identity.Notifier{
			Host: staticContacts{email: "alice@example.com"},
			Kept: identity.Kept{DB: pg.db},
		},
		Profiles: merchantconfig.NewStore(pg.db),
		Clock:    clock,
		Log:      pg.logger,
	}

	// While readonly, both publisher and direct hold the ongoing access-ended notice via ErrHeld.
	require.ErrorIs(t, pubSvc.Deliver(t.Context(), args), ErrHeld)
	require.Empty(t, pub.published)
	require.ErrorIs(t, directSvc.Deliver(t.Context(), args), ErrHeld)
	require.Empty(t, sender.sent)

	// Flip writes -> full: publishing destination delivers even past MaxWait, while Direct
	// completes cleanly without sending unsolicited direct email for a readonly-recorded fact.
	_, err = pg.db.DataPool().Exec(t.Context(), `UPDATE billing.merchants SET writes = 'full' WHERE id = $1`, pg.mid)
	require.NoError(t, err)

	require.NoError(t, pubSvc.Deliver(t.Context(), args))
	require.Len(t, pub.published, 1)
	require.Equal(t, customerID.String(), pub.published[0].RecipientID)
	require.Equal(t, Category(string(models.NotificationSubscriptionEnded)), pub.published[0].Kind)

	require.NoError(t, directSvc.Deliver(t.Context(), args))
	require.Empty(t, sender.sent)
}
