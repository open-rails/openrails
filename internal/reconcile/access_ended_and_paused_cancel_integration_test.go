//go:build integration

package reconcile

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
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/lifecycle"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/notice"
	"github.com/open-rails/openrails/internal/rails"
)

type noPubDestinations struct{}

func (noPubDestinations) Publishes(context.Context, billing.MerchantID, string) (bool, error) {
	return false, nil
}

func (noPubDestinations) PublishesEndpoint(context.Context, billing.MerchantID, string) (bool, error) {
	return false, nil
}

func setupReadOnlyRiverTestDB(t *testing.T) (context.Context, *db.DB, *pgxpool.Pool, string, string, billing.MerchantID) {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		dsn = strings.TrimSpace(os.Getenv("OPENRAILS_E2E_DSN"))
	}
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN and OPENRAILS_E2E_DSN are not set")
	}

	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "rec_ro_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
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

	mid := billing.MerchantID(uuid.New())
	_, err = rawPool.Exec(ctx,
		`INSERT INTO `+pgx.Identifier{schema, "merchants"}.Sanitize()+` (id, slug, status, writes, destructive_armed) VALUES ($1, $2, 'active', 'readonly', false)`,
		mid.UUID(), "rec-ro-"+mid.UUID().String()[:8],
	)
	require.NoError(t, err)

	return merchant.WithID(ctx, mid), database, rawPool, schema, riverSchema, mid
}

func TestApplyDecisionEmitsAccessEndedInReadOnlyAndSkipsRetainedAccessPG(t *testing.T) {
	ctx, database, pool, schema, riverSchema, mid := setupReadOnlyRiverTestDB(t)
	pspID := seedMirrorPSP(t, ctx, pool, schema, mid, "nmi-ro-end", "nmi", "live", "gw-ro-end")
	tbl := func(name string) string { return pgx.Identifier{schema, name}.Sanitize() }

	now := time.Date(2026, 12, 13, 2, 0, 0, 0, time.UTC)
	started := now.Add(-60 * 24 * time.Hour)
	readAt := now.Add(-10 * time.Minute)

	prodID := uuid.New()
	priceID := uuid.New()
	_, err := pool.Exec(ctx,
		`INSERT INTO `+tbl("products")+` (merchant_id, id, key, display_name, tier_rank, archived, entitlements) VALUES ($1, $2, 'vip', 'VIP', 1, false, ARRAY['vip:member'])`,
		mid.UUID(), prodID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		`INSERT INTO `+tbl("prices")+` (merchant_id, id, product_id, key, public_id, kind, archived, revision, edits, amount, currency, billing_interval_hours, provider_owned, provider_psp_id, provider_snapshot, provider_access_default)
		 VALUES ($1, $2, $3, 'vip-30d', 'price_vip_30d', 'fixed', false, 1, 0, 20000000, 'USD', 720, true, $4, jsonb_build_object('psp_id', ($4::uuid)::text), true)`,
		mid.UUID(), priceID, prodID, pspID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		`INSERT INTO `+tbl("psp_sync_state")+` (merchant_id, psp_id, read_at) VALUES ($1, $2, $3)`,
		mid.UUID(), pspID, now)
	require.NoError(t, err)

	importID := uuid.New()
	_, err = pool.Exec(ctx,
		`INSERT INTO `+tbl("imports")+` (merchant_id, id, kind, status, as_of, imported, updated, skipped, blocked) VALUES ($1, $2, 'book', 'landed', $3, 2, 0, 0, 0)`,
		mid.UUID(), importID, started)
	require.NoError(t, err)

	// Customer A: sole live imported NMI subscription with live derived book-bridge access.
	custA := uuid.New()
	subA := uuid.New()
	_, err = pool.Exec(ctx, `INSERT INTO `+tbl("customers")+` (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custA)
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		`INSERT INTO `+tbl("subscriptions")+` (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, provider_read_at, provider_access_default_snapshot)
		 VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, 'sched-paused-a', 'active', $7, $8, true)`,
		mid.UUID(), subA, custA, prodID, priceID, pspID, started, readAt)
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		`INSERT INTO `+tbl("subscription_items")+` (merchant_id, id, subscription_id, customer_id, position, is_primary, product_id, price_id, provider_access_default_snapshot)
		 VALUES ($1, $2, $3, $4, 0, true, $5, $6, true)`,
		mid.UUID(), uuid.New(), subA, custA, prodID, priceID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		`INSERT INTO `+tbl("import_records")+` (merchant_id, import_id, kind, source_id, customer_id, object_id, state, applied_as_of)
		 VALUES ($1, $2, 'subscription', 'sched-paused-a', $3, $4, 'landed', $5)`,
		mid.UUID(), importID, custA, subA, started)
	require.NoError(t, err)

	// Customer B: paused imported NMI subscription PLUS another live active subscription for the same product.
	custB := uuid.New()
	subBPaused := uuid.New()
	subBActive := uuid.New()
	_, err = pool.Exec(ctx, `INSERT INTO `+tbl("customers")+` (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custB)
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		`INSERT INTO `+tbl("subscriptions")+` (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, current_period_starts_at, current_period_ends_at, provider_read_at, provider_access_default_snapshot)
		 VALUES
		   ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, 'sched-paused-b', 'active', $7, NULL, NULL, $8, true),
		   ($1, $9, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, 'sched-live-b', 'active', $10, $10, $11, $8, true)`,
		mid.UUID(), subBPaused, custB, prodID, priceID, pspID, started, readAt,
		subBActive, now.Add(-5*24*time.Hour), now.Add(25*24*time.Hour))
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		`INSERT INTO `+tbl("subscription_items")+` (merchant_id, id, subscription_id, customer_id, position, is_primary, product_id, price_id, provider_access_default_snapshot)
		 VALUES
		   ($1, $2, $3, $4, 0, true, $5, $6, true),
		   ($1, $7, $8, $4, 0, true, $5, $6, true)`,
		mid.UUID(), uuid.New(), subBPaused, custB, prodID, priceID,
		uuid.New(), subBActive)
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		`INSERT INTO `+tbl("import_records")+` (merchant_id, import_id, kind, source_id, customer_id, object_id, state, applied_as_of)
		 VALUES ($1, $2, 'subscription', 'sched-paused-b', $3, $4, 'landed', $5)`,
		mid.UUID(), importID, custB, subBPaused, started)
	require.NoError(t, err)

	repo := subscriptions.NewSubscriptionRepo(database)
	lc := subscriptions.NewSubscriptionLifecycleService(database, nil, nil, nil, nil, clockwork.NewFakeClockAt(now))
	lc.SetProviderCancelScheduler(intents.NewProviderCancelScheduler(database, intents.OriginSystem, "paused schedule ended"))

	decisionFor := func(sub *models.Subscription) Decision {
		return Decision{
			Kind:             TransitionCancel,
			RemoteGone:       false,
			KeepsPaidTime:    false,
			ProviderReason:   lifecycle.EndProviderEnded,
			Certainty:        collection.CertaintyProviderPaused,
			EvidenceAt:       started,
			ReadAt:           readAt,
			DecidedStatus:    string(sub.Status),
			DecidedPeriodEnd: sub.CurrentPeriodEndsAt,
			Reason:           reasonProviderSchedulePausedExpired,
		}
	}

	// Apply for Customer A: transitions to ended, revokes access, emits and holds subscription_ended.
	loadedA, err := repo.GetByID(ctx, subA)
	require.NoError(t, err)
	appliedA, err := ApplyDecision(ctx, database, lc, loadedA, decisionFor(loadedA), now)
	require.NoError(t, err)
	require.True(t, appliedA)
	require.Equal(t, models.StatusEnded, loadedA.Status)

	hasAccessA, err := database.Gen(ctx).HasLiveProductAccess(ctx, gen.HasLiveProductAccessParams{
		MerchantID: mid.UUID(), CustomerID: custA, ProductID: prodID, AtTime: now,
	})
	require.NoError(t, err)
	require.False(t, hasAccessA, "Customer A must lose live access when paused schedule ends")

	var eventType string
	var rawData []byte
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT event_type, data FROM `+tbl("eventlog_events")+` WHERE merchant_id = $1 AND subject_id = $2 AND source = 'notification'`,
		mid.UUID(), custA.String()).Scan(&eventType, &rawData))
	require.Equal(t, string(models.NotificationSubscriptionEnded), eventType)
	var data models.NotificationData
	require.NoError(t, json.Unmarshal(rawData, &data))
	require.True(t, data.AccessEnded)
	require.Equal(t, string(subscriptions.SubscriptionEndReasonAccessEnded), data.Reason)
	require.Equal(t, billing.ProductID(prodID), data.ProductID)
	require.Equal(t, billing.SubscriptionID(subA), data.SubscriptionID)

	var jobCount int
	var jobReadOnly bool
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*), COALESCE(bool_or((args->>'readonly')::boolean), false) FROM `+pgx.Identifier{riverSchema, "river_job"}.Sanitize()+
			` WHERE kind = $1 AND args->>'merchant_id' = $2`,
		notice.JobKind, mid.UUID().String()).Scan(&jobCount, &jobReadOnly))
	require.Equal(t, 1, jobCount, "Customer A's subscription_ended notice must queue in openrails.customer_notice even in readonly")
	require.True(t, jobReadOnly)

	// RecordAccessEnded (converge NOTIFY dedupe) must not double-emit for Customer A.
	require.NoError(t, subscriptions.RecordAccessEnded(ctx, database, custA, billing.ProductID(prodID), billing.SubscriptionID(subA), now.Add(-time.Minute), now, "converge_notify", subscriptions.SubscriptionEndReasonAccessEnded))
	var totalNotifsA int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM `+tbl("eventlog_events")+` WHERE merchant_id = $1 AND subject_id = $2 AND source = 'notification' AND event_type = 'subscription_ended'`,
		mid.UUID(), custA.String()).Scan(&totalNotifsA))
	require.Equal(t, 1, totalNotifsA, "notify dedupe must prevent duplicate subscription_ended notices")

	// Apply for Customer B: transitions paused sub to ended, retains live access via subBActive, emits ZERO notices.
	loadedB, err := repo.GetByID(ctx, subBPaused)
	require.NoError(t, err)
	appliedB, err := ApplyDecision(ctx, database, lc, loadedB, decisionFor(loadedB), now)
	require.NoError(t, err)
	require.True(t, appliedB)
	require.Equal(t, models.StatusEnded, loadedB.Status)

	hasAccessB, err := database.Gen(ctx).HasLiveProductAccess(ctx, gen.HasLiveProductAccessParams{
		MerchantID: mid.UUID(), CustomerID: custB, ProductID: prodID, AtTime: now,
	})
	require.NoError(t, err)
	require.True(t, hasAccessB, "Customer B must keep live access from their other active subscription")

	var notifCountB int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM `+tbl("eventlog_events")+` WHERE merchant_id = $1 AND subject_id = $2 AND source = 'notification'`,
		mid.UUID(), custB.String()).Scan(&notifCountB))
	require.Zero(t, notifCountB, "Customer B must NOT receive subscription_ended when retaining live access")
}

type stubPausedReader struct {
	reads map[uuid.UUID]*PSPRead
}

func (stubPausedReader) Batch() int { return 50 }
func (r stubPausedReader) Read(_ context.Context, subs []*models.Subscription, _ time.Time) map[uuid.UUID]*PSPRead {
	out := make(map[uuid.UUID]*PSPRead, len(subs))
	for _, s := range subs {
		if rd, ok := r.reads[s.ID]; ok {
			out[s.ID] = rd
		}
	}
	return out
}
func (r stubPausedReader) Verify(ctx context.Context, subs []*models.Subscription, now time.Time) (map[uuid.UUID]*PSPRead, error) {
	return r.Read(ctx, subs, now), nil
}
func (stubPausedReader) ChargeSchedules(context.Context, []string) (map[string]string, error) {
	return nil, nil
}

func TestPausedEndedNMIScheduleStagesProviderCancelOnlyWhenPausedPG(t *testing.T) {
	ctx, database, pool, schema, _, mid := setupReadOnlyRiverTestDB(t)
	pspID := seedMirrorPSP(t, ctx, pool, schema, mid, "nmi-paused-ended", "nmi", "live", "gw-paused-ended")
	tbl := func(name string) string { return pgx.Identifier{schema, name}.Sanitize() }

	now := time.Date(2026, 12, 13, 3, 0, 0, 0, time.UTC)
	started := now.Add(-90 * 24 * time.Hour)
	endedAt := now.Add(-30 * 24 * time.Hour)

	prodID := uuid.New()
	priceID := uuid.New()
	_, err := pool.Exec(ctx,
		`INSERT INTO `+tbl("products")+` (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'vip', 'VIP', 1, false)`,
		mid.UUID(), prodID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		`INSERT INTO `+tbl("prices")+` (merchant_id, id, product_id, key, public_id, kind, archived, revision, edits, amount, currency, billing_interval_hours, provider_owned, provider_psp_id, provider_snapshot)
		 VALUES ($1, $2, $3, 'vip-30d', 'price_vip_30d', 'fixed', false, 1, 0, 20000000, 'USD', 720, true, $4, jsonb_build_object('psp_id', ($4::uuid)::text))`,
		mid.UUID(), priceID, prodID, pspID)
	require.NoError(t, err)

	seedEnded := func(ref string) uuid.UUID {
		t.Helper()
		custID := uuid.New()
		subID := uuid.New()
		_, err := pool.Exec(ctx, `INSERT INTO `+tbl("customers")+` (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID)
		require.NoError(t, err)
		_, err = pool.Exec(ctx,
			`INSERT INTO `+tbl("subscriptions")+` (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, end_reason, started_at, ended_at, canceled_at)
			 VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, $7, 'ended', 'unknown', $8, $9, $9)`,
			mid.UUID(), subID, custID, prodID, priceID, pspID, ref, started, endedAt)
		require.NoError(t, err)
		return subID
	}

	countCancelActions := func(subID uuid.UUID) int {
		t.Helper()
		var n int
		require.NoError(t, pool.QueryRow(ctx,
			`SELECT count(*) FROM `+tbl("actions")+` WHERE merchant_id = $1 AND subscription_id = $2 AND intent_type = 'provider_cancel'`,
			mid.UUID(), subID).Scan(&n))
		return n
	}
	hasDeletionMarker := func(subID uuid.UUID) bool {
		t.Helper()
		var at *time.Time
		require.NoError(t, pool.QueryRow(ctx,
			`SELECT deletion_scheduled_at FROM `+tbl("subscriptions")+` WHERE merchant_id = $1 AND id = $2`,
			mid.UUID(), subID).Scan(&at))
		return at != nil
	}

	// 1. ConvergeSubscriptionFromSnapshot: paused ended NMI -> stages provider_cancel; active ended NMI -> does NOT.
	subConvPaused := seedEnded("sched-conv-paused")
	subConvActive := seedEnded("sched-conv-active")
	repo := subscriptions.NewSubscriptionRepo(database)
	lc := subscriptions.NewSubscriptionLifecycleService(database, nil, nil, nil, nil, clockwork.NewFakeClockAt(now))

	loadedPaused, err := repo.GetByID(ctx, subConvPaused)
	require.NoError(t, err)
	_, err = ConvergeSubscriptionFromSnapshot(ctx, database.Log, database, lc, loadedPaused, &RemoteSnapshot{
		Provider:     ProviderNMI,
		FetchedAt:    now,
		Coverage:     SnapshotCoverage{SubscriptionsExhaustive: true},
		Capabilities: Capabilities{Subscriptions: true},
		Subscriptions: []RemoteSubscription{
			{RailSubscriptionID: "sched-conv-paused", Status: SubscriptionStatusActive, Paused: true},
		},
	}, now, 7*24*time.Hour)
	require.NoError(t, err)
	require.Equal(t, 1, countCancelActions(subConvPaused), "ended NMI sub observed paused via snapshot must stage provider_cancel")
	require.True(t, hasDeletionMarker(subConvPaused))

	// Repeat convergence is idempotent (no duplicate row).
	loadedPaused, err = repo.GetByID(ctx, subConvPaused)
	require.NoError(t, err)
	_, err = ConvergeSubscriptionFromSnapshot(ctx, database.Log, database, lc, loadedPaused, &RemoteSnapshot{
		Provider:     ProviderNMI,
		FetchedAt:    now,
		Coverage:     SnapshotCoverage{SubscriptionsExhaustive: true},
		Capabilities: Capabilities{Subscriptions: true},
		Subscriptions: []RemoteSubscription{
			{RailSubscriptionID: "sched-conv-paused", Status: SubscriptionStatusActive, Paused: true},
		},
	}, now, 7*24*time.Hour)
	require.NoError(t, err)
	require.Equal(t, 1, countCancelActions(subConvPaused))

	loadedActive, err := repo.GetByID(ctx, subConvActive)
	require.NoError(t, err)
	_, err = ConvergeSubscriptionFromSnapshot(ctx, database.Log, database, lc, loadedActive, &RemoteSnapshot{
		Provider:     ProviderNMI,
		FetchedAt:    now,
		Coverage:     SnapshotCoverage{SubscriptionsExhaustive: true},
		Capabilities: Capabilities{Subscriptions: true},
		Subscriptions: []RemoteSubscription{
			{RailSubscriptionID: "sched-conv-active", Status: SubscriptionStatusActive, Paused: false},
		},
	}, now, 7*24*time.Hour)
	require.NoError(t, err)
	require.Equal(t, 0, countCancelActions(subConvActive), "ended NMI sub observed ACTIVE must NEVER auto-stage provider_cancel")
	require.False(t, hasDeletionMarker(subConvActive))

	// 2. readBatch (psp_reads): paused ended NMI -> stages provider_cancel; active ended NMI -> does NOT.
	subReadPaused := seedEnded("sched-read-paused")
	subReadActive := seedEnded("sched-read-active")
	v := &Verifier{
		DB:      database,
		Clock:   clockwork.NewFakeClockAt(now),
		Log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		Builder: MerchantFetcherBuilder{Rails: rails.DefaultStatic()},
	}
	v.init()
	reader := stubPausedReader{reads: map[uuid.UUID]*PSPRead{
		subReadPaused: {Terms: &RemoteSubscription{RailSubscriptionID: "sched-read-paused", Status: SubscriptionStatusActive, RawStatus: "paused", Paused: true}},
		subReadActive: {Terms: &RemoteSubscription{RailSubscriptionID: "sched-read-active", Status: SubscriptionStatusActive, RawStatus: "active", Paused: false}},
	}}
	_, err = v.readBatch(ctx, lc, reader, ProviderNMI, pspID, []gen.ListDuePSPReadsRow{
		{SubscriptionID: subReadPaused, Preparatory: true, Ended: true},
		{SubscriptionID: subReadActive, Preparatory: true, Ended: true},
	}, now, readFull)
	require.NoError(t, err)
	require.Equal(t, 1, countCancelActions(subReadPaused), "readBatch must stage provider_cancel for already-ended paused NMI sub")
	require.True(t, hasDeletionMarker(subReadPaused))
	require.Equal(t, 0, countCancelActions(subReadActive), "readBatch must NOT stage provider_cancel for already-ended ACTIVE NMI sub")
	require.False(t, hasDeletionMarker(subReadActive))

	// 3. StagePausedEndedNMICancels (already-mirrored DB rows): stages paused, skips active, respects discarded.
	subMirrorPaused := seedEnded("sched-mirror-paused")
	subMirrorActive := seedEnded("sched-mirror-active")
	subMirrorDiscarded := seedEnded("sched-mirror-discarded")
	q := database.Gen(ctx)
	for _, ref := range []string{"sched-mirror-paused", "sched-mirror-discarded"} {
		require.NoError(t, MirrorProviderSchedule(ctx, q, mid.UUID(), pspID, ProviderNMI, RemoteSubscription{
			RailSubscriptionID: ref, Status: SubscriptionStatusActive, RawStatus: "paused", Paused: true,
		}, now, ObservationSourceProbe, nil))
	}
	require.NoError(t, MirrorProviderSchedule(ctx, q, mid.UUID(), pspID, ProviderNMI, RemoteSubscription{
		RailSubscriptionID: "sched-mirror-active", Status: SubscriptionStatusActive, RawStatus: "active", Paused: false,
	}, now, ObservationSourceProbe, nil))

	// Seed an explicitly discarded provider_cancel for subMirrorDiscarded.
	discardKey := intents.NMIDeleteIdempotencyKey(subMirrorDiscarded, pspID, "sched-mirror-discarded")
	_, err = pool.Exec(ctx,
		`INSERT INTO `+tbl("actions")+` (merchant_id, rail, intent_type, subscription_id, psp_id, payload, idempotency_key, status, next_attempt_at, origin)
		 VALUES ($1, 'nmi', 'provider_cancel', $2, $3, $4, $5, 'discarded', $6, 'system')`,
		mid.UUID(), subMirrorDiscarded, pspID, `{"rail_subscription_id":"sched-mirror-discarded"}`, discardKey, now)
	require.NoError(t, err)

	staged, err := StagePausedEndedNMICancels(ctx, database, mid.UUID(), now)
	require.NoError(t, err)
	require.Equal(t, 1, staged, "only the unhandled mirrored paused ended NMI sub should be staged")
	require.Equal(t, 1, countCancelActions(subMirrorPaused))
	require.True(t, hasDeletionMarker(subMirrorPaused))
	require.Equal(t, 0, countCancelActions(subMirrorActive))
	require.False(t, hasDeletionMarker(subMirrorActive))
	require.False(t, hasDeletionMarker(subMirrorDiscarded), "discarded provider_cancel must not re-stamp deletion_scheduled_at")

	// Running StagePausedEndedNMICancels again is a no-op.
	stagedAgain, err := StagePausedEndedNMICancels(ctx, database, mid.UUID(), now)
	require.NoError(t, err)
	require.Equal(t, 0, stagedAgain)
}
