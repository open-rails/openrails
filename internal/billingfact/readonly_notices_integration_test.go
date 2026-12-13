//go:build integration

package billingfact

import (
	"context"
	"encoding/json"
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
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/notice"
)

type noPublishingDestinations struct{}

func (noPublishingDestinations) Publishes(context.Context, billing.MerchantID, string) (bool, error) {
	return false, nil
}

func (noPublishingDestinations) PublishesEndpoint(context.Context, billing.MerchantID, string) (bool, error) {
	return false, nil
}

func TestReadOnlyQueuesOngoingNoticesWithoutDestinationAndDropsOneTimeReceipts(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "bf_ro_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, RiverSchema: schema + "_river", Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema + "_river"}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	rc, err := river.NewClient(riverpgxv5.New(rawPool), &river.Config{Schema: schema + "_river"})
	require.NoError(t, err)
	database.SetRiverJobInserter(rc)
	database.SetNoticeDestinations(noPublishingDestinations{})

	mid := uuid.New()
	custID := uuid.New()
	subID := billing.SubscriptionID(uuid.New())
	invID := billing.InvoiceID(uuid.New())
	now := time.Date(2026, time.December, 12, 12, 0, 0, 0, time.UTC)

	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO `+schema+`.merchants (id, slug, status, writes, destructive_armed) VALUES ($1, $2, 'active', 'readonly', false)`,
		mid, "bf-ro-"+mid.String()[:8])
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO `+schema+`.customers (id, merchant_id, key) VALUES ($1, $2, 'cus-ro')`,
		custID, mid)
	require.NoError(t, err)

	mctx := merchant.WithID(ctx, billing.MerchantID(mid))
	recordFact := func(eventType string, data models.NotificationData) int {
		t.Helper()
		raw, merr := json.Marshal(data)
		require.NoError(t, merr)
		factID := uuid.New()
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			_, rerr := Record(ctx, database.NewWithPgxTx(tx).Gen(ctx), Fact{
				ID:         factID,
				MerchantID: mid,
				CustomerID: custID,
				EventType:  eventType,
				Data:       raw,
				CreatedAt:  now,
			})
			return rerr
		}))
		var count int
		require.NoError(t, rawPool.QueryRow(ctx,
			`SELECT count(*) FROM `+pgx.Identifier{schema + "_river", "river_job"}.Sanitize()+
				` WHERE kind = $1 AND args->>'event_id' = $2`,
			notice.JobKind, EventID(factID)).Scan(&count))
		return count
	}

	// Ongoing actionable notices MUST queue even under writes=readonly with no publishing destination.
	require.Equal(t, 1, recordFact(notice.PaymentFailed, models.NotificationData{SubscriptionID: subID}))
	require.Equal(t, 1, recordFact(notice.UpdateMethod, models.NotificationData{SubscriptionID: subID}))
	require.Equal(t, 1, recordFact(notice.AuthenticationNeeded, models.NotificationData{InvoiceID: invID}))
	require.Equal(t, 1, recordFact(notice.CollectionStopped, models.NotificationData{InvoiceID: invID}))
	require.Equal(t, 1, recordFact(notice.AccessEnded, models.NotificationData{SubscriptionID: subID, AccessEnded: true}))
	require.Equal(t, 1, recordFact("subscription_renewed", models.NotificationData{SubscriptionID: subID, DowngradeApplied: true}))

	// One-time historical receipts MUST STILL be dropped in readonly.
	require.Equal(t, 0, recordFact(string(models.NotificationOneOffPurchaseCompleted), models.NotificationData{}))
	require.Equal(t, 0, recordFact("subscription_renewed", models.NotificationData{SubscriptionID: subID, DowngradeApplied: false}))
	require.Equal(t, 0, recordFact(notice.AccessEnded, models.NotificationData{SubscriptionID: subID, AccessEnded: false}))

	// notice_updated / notice_resolved without a publishing destination stay unqueued.
	require.Equal(t, 0, recordFact(notice.Updated, models.NotificationData{SubscriptionID: subID, NoticeKind: notice.UpdateMethod}))
	require.Equal(t, 0, recordFact(notice.Resolved, models.NotificationData{SubscriptionID: subID, NoticeKind: notice.UpdateMethod}))
}
