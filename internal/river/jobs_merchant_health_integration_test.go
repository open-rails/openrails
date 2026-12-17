//go:build integration

package riverjobs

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
	"github.com/jonboulle/clockwork"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/notice"
)

type noPubDestinations struct{}

func (noPubDestinations) Publishes(context.Context, billing.MerchantID, string) (bool, error) {
	return false, nil
}

func (noPubDestinations) PublishesEndpoint(context.Context, billing.MerchantID, string) (bool, error) {
	return false, nil
}

func TestObserveStillBillingSurfacesDuplicateSubscriptionsWhenReadOnlyPG(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "river_dup_ro_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, RiverSchema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	now := time.Date(2026, 12, 13, 1, 0, 0, 0, time.UTC)
	mid := uuid.New()
	pspID := uuid.New()
	custID := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()

	// Merchant in readonly posture with two active duplicate subscriptions and
	// zero provider_schedules rows (not matched by ListDriftObserveMerchants).
	_, err = rawPool.Exec(ctx, `INSERT INTO `+schema+`.merchants (id, slug, status, writes) VALUES ($1, $2, 'active', 'readonly')`, mid, "ro-"+uuid.NewString()[:8])
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `INSERT INTO `+schema+`.psps (merchant_id, id, key, rail, environment, account_id) VALUES ($1, $2, 'nmi-1', 'nmi', 'test', 'gw-1')`, mid, pspID)
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid, custID)
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'vip', 'VIP', 0, false)`, mid, prodID)
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `
		INSERT INTO `+schema+`.prices (merchant_id, id, key, revision, edits, public_id, product_id, kind, archived, provider_owned, amount, currency, billing_interval_hours, access_duration_hours, provider_access_default, created_at, updated_at)
		VALUES ($1, $2, 'm1', 1, 0, 'vip_m', $3, 'fixed', false, false, 10000000, 'USD', 720, 720, false, $4, $4)
	`, mid, priceID, prodID, now)
	require.NoError(t, err)

	sub1, sub2 := uuid.New(), uuid.New()
	_, err = rawPool.Exec(ctx, `
		INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, current_period_starts_at, current_period_ends_at, provider_read_at)
		VALUES
		  ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, 'sched-ro-1', 'active', $7, $7, $8, $9),
		  ($1, $10, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, 'sched-ro-2', 'active', $11, $11, $8, $9)
	`, mid, sub1, custID, prodID, priceID, pspID, now.Add(-20*24*time.Hour), now.Add(10*24*time.Hour), now, sub2, now.Add(-5*24*time.Hour))
	require.NoError(t, err)

	err = observeStillBilling(ctx, database, clockwork.NewFakeClockAt(now))
	require.NoError(t, err)

	var openCount, itemCount int
	require.NoError(t, rawPool.QueryRow(ctx, `
		SELECT count(*) FROM `+schema+`.incidents
		WHERE merchant_id = $1 AND type = $2 AND subject = 'subscription' AND state = 'open'
	`, mid, incidents.DriftDuplicateBilling).Scan(&openCount))
	require.NoError(t, rawPool.QueryRow(ctx, `
		SELECT count(*) FROM `+schema+`.incident_items ii
		JOIN `+schema+`.incidents i ON i.id = ii.incident_id
		WHERE i.merchant_id = $1 AND i.type = $2 AND i.subject = 'subscription' AND ii.cleared_at IS NULL
	`, mid, incidents.DriftDuplicateBilling).Scan(&itemCount))
	require.Equal(t, 1, openCount)
	require.Equal(t, 1, itemCount)
}

func TestMerchantHealthObserveAccessEndedAndPausedEndedCancelInReadOnlyPG(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "river_mh_ro_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	riverSchema := schema + "_river"
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, RiverSchema: riverSchema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{riverSchema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	rc, err := river.NewClient(riverpgxv5.New(rawPool), &river.Config{Schema: riverSchema})
	require.NoError(t, err)
	database.SetRiverJobInserter(rc)
	database.SetNoticeDestinations(noPubDestinations{})

	now := time.Date(2026, 12, 13, 4, 0, 0, 0, time.UTC)
	closedFiveDaysAgo := now.Add(-5 * 24 * time.Hour)
	started := now.Add(-40 * 24 * time.Hour)

	mid := uuid.New()
	pspID := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()
	custLost := uuid.New()
	custRetained := uuid.New()
	subPausedEnded := uuid.New()
	subActiveEnded := uuid.New()

	_, err = rawPool.Exec(ctx, `INSERT INTO `+schema+`.merchants (id, slug, status, writes, destructive_armed) VALUES ($1, $2, 'active', 'readonly', false)`, mid, "ro-mh-"+uuid.NewString()[:8])
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `INSERT INTO `+schema+`.psps (merchant_id, id, key, rail, environment, account_id) VALUES ($1, $2, 'nmi-1', 'nmi', 'live', 'gw-1')`, mid, pspID)
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'vip', 'VIP', 0, false)`, mid, prodID)
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `
		INSERT INTO `+schema+`.prices (merchant_id, id, key, revision, edits, public_id, product_id, kind, archived, provider_owned, provider_psp_id, provider_snapshot, amount, currency, billing_interval_hours, provider_access_default, created_at, updated_at)
		VALUES ($1, $2, 'm1', 1, 0, 'vip_m', $3, 'fixed', false, true, $4, jsonb_build_object('psp_id', ($4::uuid)::text), 10000000, 'USD', 720, true, $5, $5)
	`, mid, priceID, prodID, pspID, now)
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2), ($1, $3)`, mid, custLost, custRetained)
	require.NoError(t, err)

	// Ended NMI subscriptions: one mirrored as paused, one mirrored as active.
	_, err = rawPool.Exec(ctx, `
		INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, end_reason, started_at, ended_at, canceled_at)
		VALUES
		  ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, 'sched-mh-paused', 'ended', 'unknown', $7, $8, $8),
		  ($1, $9, $10, $4, $5, $6, 'nmi', 'nmi_schedule', true, 'sched-mh-active', 'ended', 'unknown', $7, $8, $8)
	`, mid, subPausedEnded, custLost, prodID, priceID, pspID, started, closedFiveDaysAgo, subActiveEnded, custRetained)
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `
		INSERT INTO `+schema+`.provider_schedules (merchant_id, psp_id, rail, rail_subscription_id, status, raw_status, observed_at, observation_source)
		VALUES
		  ($1, $2, 'nmi', 'sched-mh-paused', 'paused', 'paused', $3, 'probe'),
		  ($1, $2, 'nmi', 'sched-mh-active', 'active', 'active', $3, 'probe')
	`, mid, pspID, now)
	require.NoError(t, err)

	// Seed subscription_items so derived subscription access windows close at ended_at
	// (5 days ago: outside 25h healthActiveWindow, inside 30d AccessEndedLookback);
	// custRetained also holds a live independent comp grant in product_access.
	_, err = rawPool.Exec(ctx, `
		INSERT INTO `+schema+`.subscription_items (merchant_id, id, subscription_id, customer_id, position, is_primary, product_id, price_id, provider_access_default_snapshot)
		VALUES
		  ($1, $2, $3, $4, 0, true, $5, $6, true),
		  ($1, $7, $8, $9, 0, true, $5, $6, true)
	`, mid, uuid.New(), subPausedEnded, custLost, prodID, priceID,
		uuid.New(), subActiveEnded, custRetained)
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `
		INSERT INTO `+schema+`.product_access (merchant_id, id, customer_id, product_id, source_type, source_id, starts_at, ends_at, revoked_at, revoke_reason, grant_reason, actor, created_at)
		VALUES ($1, $2, $3, $4, 'grant', 'comp-active', $5, $6, NULL, NULL, 'comp', 'staff:test', $5)
	`, mid, uuid.New(), custRetained, prodID, started, now.Add(15*24*time.Hour))
	require.NoError(t, err)

	worker := MerchantHealthWorker{DB: database, Clock: clockwork.NewFakeClockAt(now)}
	require.NoError(t, worker.Work(ctx, nil))

	// 1. custLost received ONE subscription_ended (AccessEnded=true, reason=access_ended) held in openrails.customer_notice.
	var rawData []byte
	require.NoError(t, rawPool.QueryRow(ctx, `
		SELECT data FROM `+schema+`.eventlog_events
		WHERE merchant_id = $1 AND subject_id = $2 AND source = 'notification' AND event_type = 'subscription_ended'
	`, mid, custLost.String()).Scan(&rawData))
	var data models.NotificationData
	require.NoError(t, json.Unmarshal(rawData, &data))
	require.True(t, data.AccessEnded)
	require.Equal(t, "access_ended", data.Reason)

	var retainedNotifs int
	require.NoError(t, rawPool.QueryRow(ctx, `
		SELECT count(*) FROM `+schema+`.eventlog_events
		WHERE merchant_id = $1 AND subject_id = $2 AND source = 'notification'
	`, mid, custRetained.String()).Scan(&retainedNotifs))
	require.Zero(t, retainedNotifs, "customer with live grant must not get subscription_ended")

	var noticeJobs int
	require.NoError(t, rawPool.QueryRow(ctx, `
		SELECT count(*) FROM `+pgx.Identifier{riverSchema, "river_job"}.Sanitize()+`
		WHERE kind = $1 AND args->>'merchant_id' = $2
	`, notice.JobKind, mid.String()).Scan(&noticeJobs))
	require.Equal(t, 1, noticeJobs)

	// 2. Paused ended NMI sub got provider_cancel staged; active ended NMI sub did NOT.
	var pausedCancels, activeCancels int
	require.NoError(t, rawPool.QueryRow(ctx, `
		SELECT count(*) FROM `+schema+`.actions WHERE merchant_id = $1 AND subscription_id = $2 AND intent_type = 'provider_cancel'
	`, mid, subPausedEnded).Scan(&pausedCancels))
	require.NoError(t, rawPool.QueryRow(ctx, `
		SELECT count(*) FROM `+schema+`.actions WHERE merchant_id = $1 AND subscription_id = $2 AND intent_type = 'provider_cancel'
	`, mid, subActiveEnded).Scan(&activeCancels))
	require.Equal(t, 1, pausedCancels)
	require.Equal(t, 0, activeCancels)

	// 3. Re-running MerchantHealthWorker.Work is completely idempotent.
	require.NoError(t, worker.Work(ctx, nil))
	require.NoError(t, rawPool.QueryRow(ctx, `
		SELECT count(*) FROM `+pgx.Identifier{riverSchema, "river_job"}.Sanitize()+`
		WHERE kind = $1 AND args->>'merchant_id' = $2
	`, notice.JobKind, mid.String()).Scan(&noticeJobs))
	require.Equal(t, 1, noticeJobs)
	require.NoError(t, rawPool.QueryRow(ctx, `
		SELECT count(*) FROM `+schema+`.actions WHERE merchant_id = $1 AND subscription_id = $2 AND intent_type = 'provider_cancel'
	`, mid, subPausedEnded).Scan(&pausedCancels))
	require.Equal(t, 1, pausedCancels)
}
