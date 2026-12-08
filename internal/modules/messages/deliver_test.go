package messages

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jonboulle/clockwork"
	"github.com/open-rails/helpers/message"
	"github.com/open-rails/helpers/notify"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/notice"
	"github.com/open-rails/openrails/internal/notificationinbox"
)

type deliverTestTx struct {
	pgx.Tx
	merchantID uuid.UUID
	customerID uuid.UUID
	eventType  string
	recordedAt time.Time
	readAt     time.Time
	payload    []byte
	locale     string
}

func (tx *deliverTestTx) Begin(context.Context) (pgx.Tx, error) { return tx, nil }
func (tx *deliverTestTx) Commit(context.Context) error          { return nil }
func (tx *deliverTestTx) Rollback(context.Context) error        { return nil }

func (tx *deliverTestTx) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}

func (tx *deliverTestTx) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return emptyRows{}, nil
}

func (tx *deliverTestTx) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	switch {
	case strings.Contains(sql, "-- name: GetNoticeFact :one"):
		return scanRow(func(dest ...any) error {
			*dest[0].(*string) = tx.eventType
			*dest[1].(*time.Time) = tx.recordedAt
			*dest[2].(*time.Time) = tx.recordedAt
			*dest[3].(*time.Time) = tx.readAt
			*dest[4].(*string) = tx.customerID.String()
			*dest[5].(*[]byte) = tx.payload
			*dest[6].(*bool) = false
			return nil
		})
	case strings.Contains(sql, "-- name: GetCustomer :one"):
		return scanRow(func(dest ...any) error {
			*dest[0].(*uuid.UUID) = tx.customerID
			*dest[1].(*uuid.UUID) = tx.merchantID
			return nil
		})
	case strings.Contains(sql, "-- name: GetMerchantControls :one"):
		return scanRow(func(dest ...any) error {
			*dest[0].(*string) = "full"
			*dest[1].(*bool) = true
			*dest[6].(*bool) = true
			*dest[7].(*string) = ""
			return nil
		})
	case strings.Contains(sql, "-- name: GetCatalogSource :one"):
		return scanRow(func(dest ...any) error {
			*dest[0].(*string) = "file"
			return nil
		})
	case strings.Contains(sql, "-- name: GetLiveMerchant :one"):
		return scanRow(func(dest ...any) error {
			*dest[0].(*uuid.UUID) = tx.merchantID
			*dest[1].(*string) = "alpha"
			*dest[2].(*string) = "active"
			return nil
		})
	case strings.Contains(sql, "-- name: CustomerMessageCard :one"):
		return scanRow(func(dest ...any) error {
			*dest[0].(*string) = ""
			return nil
		})
	case strings.Contains(sql, "-- name: CustomerMessageLocale :one"):
		return scanRow(func(dest ...any) error {
			*dest[0].(*string) = tx.locale
			return nil
		})
	case strings.Contains(sql, "-- name: AdmitNoticeCall :one"):
		return scanRow(func(dest ...any) error {
			*dest[0].(*bool) = true
			*dest[1].(*float64) = 0
			return nil
		})
	default:
		return scanRow(func(...any) error {
			return fmt.Errorf("unexpected query in deliver test: %s", sql)
		})
	}
}

type scanRow func(dest ...any) error

func (f scanRow) Scan(dest ...any) error { return f(dest...) }

type emptyRows struct{ pgx.Rows }

func (emptyRows) Close()                        {}
func (emptyRows) Err() error                    { return nil }
func (emptyRows) CommandTag() pgconn.CommandTag { return pgconn.CommandTag{} }
func (emptyRows) Next() bool                    { return false }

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

// A one-time notice past MaxWait (50 hours old) is still published to a
// notify.Publisher destination (never dropped during a >48h destination
// outage), while Direct still drops it at MaxWait.
func TestOneTimeNoticePastMaxWaitPublishesToPublisherAndDropsOnDirect(t *testing.T) {
	merchantID := uuid.New()
	customerID := uuid.New()
	eventID := "ntf_" + uuid.NewString()
	recordedAt := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	readAt := recordedAt.Add(MaxWait + 2*time.Hour) // 50 hours old
	payload, err := json.Marshal(models.NotificationData{
		Currency:    "USD",
		Amount:      amount(10_000_000),
		ProductName: "Pass",
	})
	if err != nil {
		t.Fatal(err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	clock := clockwork.NewFakeClockAt(readAt)
	args := notice.Args{
		MerchantID: merchantID,
		EventID:    eventID,
		Livemode:   true,
	}

	newDB := func() *db.DB {
		return db.NewWithPgxTx(logger, &deliverTestTx{
			merchantID: merchantID,
			customerID: customerID,
			eventType:  string(models.NotificationOneOffPurchaseCompleted),
			recordedAt: recordedAt,
			readAt:     readAt,
			payload:    payload,
		})
	}

	t.Run("publishing_destination", func(t *testing.T) {
		database := newDB()
		pub := &capturingPublisher{}
		channels := notificationinbox.NewChannels(staticChannels{ch: &config.NotificationChannel{
			Publisher: pub,
			Addresses: func(string) bool { return true },
			Endpoint:  notificationinbox.HostEndpoint,
		}}, nil, nil)
		svc := &Service{
			DB:           database,
			Destinations: channels,
			Profiles:     merchantconfig.NewStore(database),
			Clock:        clock,
			Log:          logger,
		}
		if err := svc.Deliver(context.Background(), args); err != nil {
			t.Fatalf("Deliver failed: %v", err)
		}
		if len(pub.published) != 1 {
			t.Fatalf("expected 1 publication past MaxWait, got %d", len(pub.published))
		}
		got := pub.published[0]
		if got.RecipientID != customerID.String() || got.Kind != Category(string(models.NotificationOneOffPurchaseCompleted)) {
			t.Fatalf("unexpected publication: %+v", got)
		}
	})

	t.Run("direct_destination", func(t *testing.T) {
		database := newDB()
		sender := &capturingSender{}
		channels := notificationinbox.NewChannels(staticChannels{ch: nil}, nil, nil)
		svc := &Service{
			DB:           database,
			Email:        sender,
			Destinations: channels,
			Profiles:     merchantconfig.NewStore(database),
			Clock:        clock,
			Log:          logger,
		}
		if err := svc.Deliver(context.Background(), args); err != nil {
			t.Fatalf("Deliver failed: %v", err)
		}
		if len(sender.sent) != 0 {
			t.Fatalf("expected direct message past MaxWait to be dropped, sent %d", len(sender.sent))
		}
	})
}

func TestFailedEndpointCarriesEndpointNameInWaiting(t *testing.T) {
	svc := &Service{
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	err := svc.failed(
		context.Background(),
		notice.Args{MerchantID: uuid.New(), EventID: "ntf_1"},
		notice.Change{Kind: "one_off_purchase_completed"},
		uuid.New(),
		&notificationinbox.EndpointError{
			Endpoint: "issuer:https://one.example",
			Digest:   "abc123",
			Wait:     2 * time.Minute,
			Err:      errors.New("not due"),
		},
	)
	var waiting *Waiting
	if !errors.As(err, &waiting) {
		t.Fatalf("expected *Waiting, got %v", err)
	}
	if waiting.Endpoint != "issuer:https://one.example" {
		t.Fatalf("Waiting.Endpoint = %q, want %q", waiting.Endpoint, "issuer:https://one.example")
	}
	if waiting.For != 2*time.Minute {
		t.Fatalf("Waiting.For = %v, want 2m", waiting.For)
	}
}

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

func TestDeliverPropagatesCustomerAndMerchantLocale(t *testing.T) {
	merchantID := uuid.New()
	customerID := uuid.New()
	recordedAt := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	months := 12
	renewalAt := recordedAt.Add(20 * 24 * time.Hour)
	payload, err := json.Marshal(models.NotificationData{
		Currency:              "USD",
		Amount:                amount(99_000_000),
		ProductName:           "Pro Annual",
		PeriodEndsAt:          &renewalAt,
		BillingIntervalMonths: &months,
		Reason:                "annual",
	})
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	clock := clockwork.NewFakeClockAt(recordedAt)

	run := func(customerLocale, defaultLocale string) content {
		t.Helper()
		tx := &deliverTestTx{
			merchantID: merchantID,
			customerID: customerID,
			eventType:  string(models.NotificationSubscriptionRenewalUpcoming),
			recordedAt: recordedAt,
			readAt:     recordedAt,
			payload:    payload,
			locale:     customerLocale,
		}
		database := db.NewWithPgxTx(logger, tx)
		database.SetMerchantConfig(staticMerchantMessages{
			messages: billing.MessageSettings{DefaultLocale: defaultLocale},
		})
		pub := &capturingPublisher{}
		channels := notificationinbox.NewChannels(staticChannels{ch: &config.NotificationChannel{
			Publisher: pub,
			Addresses: func(string) bool { return true },
			Endpoint:  notificationinbox.HostEndpoint,
		}}, nil, nil)
		svc := &Service{
			DB:           database,
			Destinations: channels,
			Profiles:     merchantconfig.NewStore(database),
			Clock:        clock,
			Log:          logger,
		}
		if err := svc.Deliver(context.Background(), notice.Args{
			MerchantID: merchantID,
			EventID:    "ntf_" + uuid.NewString(),
			Livemode:   true,
		}); err != nil {
			t.Fatalf("Deliver failed: %v", err)
		}
		if len(pub.published) != 1 {
			t.Fatalf("expected 1 publication, got %d", len(pub.published))
		}
		c, err := contentFromData(pub.published[0])
		if err != nil {
			t.Fatal(err)
		}
		return c
	}

	if got := run("ja", "es").Locale; got != "ja" {
		t.Fatalf("customer locale should take precedence: got %q, want ja", got)
	}
	if got := run("", "es").Locale; got != "es" {
		t.Fatalf("merchant default locale should apply when customer locale is absent: got %q, want es", got)
	}
	if got := run("", "").Locale; got != "en" {
		t.Fatalf("fallback locale should be en: got %q, want en", got)
	}
}
