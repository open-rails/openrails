//go:build integration

package intents

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
)

type recordingRiverProducer struct {
	mu   sync.Mutex
	jobs []river.InsertManyParams
}

func (p *recordingRiverProducer) InsertTx(_ context.Context, _ pgx.Tx, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.jobs = append(p.jobs, river.InsertManyParams{Args: args, InsertOpts: opts})
	return &rivertype.JobInsertResult{}, nil
}

func (p *recordingRiverProducer) InsertManyTx(_ context.Context, _ pgx.Tx, params []river.InsertManyParams) ([]*rivertype.JobInsertResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.jobs = append(p.jobs, params...)
	return make([]*rivertype.JobInsertResult, len(params)), nil
}

func (*recordingRiverProducer) JobListTx(context.Context, pgx.Tx, *river.JobListParams) (*river.JobListResult, error) {
	return &river.JobListResult{}, nil
}

func (*recordingRiverProducer) JobRetryTx(context.Context, pgx.Tx, int64) (*rivertype.JobRow, error) {
	return &rivertype.JobRow{}, nil
}

func (*recordingRiverProducer) JobDeleteTx(context.Context, pgx.Tx, int64) (*rivertype.JobRow, error) {
	return &rivertype.JobRow{}, nil
}

type discardStagePG struct {
	pool   *pgxpool.Pool
	db     *db.DB
	store  *Store
	river  *recordingRiverProducer
	mid    uuid.UUID
	pspNMI uuid.UUID
	pspStr uuid.UUID
	custID uuid.UUID
	prodID uuid.UUID
	ctx    context.Context
}

func newDiscardStagePG(t *testing.T) *discardStagePG {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "intents_disc_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	recorder := &recordingRiverProducer{}
	database.SetRiverJobInserter(recorder)

	mid := uuid.New()
	pspNMI := uuid.New()
	pspStr := uuid.New()
	custID := uuid.New()
	prodID := uuid.New()

	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid, "disc-"+mid.String()[:8])
	require.NoError(t, err)
	for _, p := range []struct {
		id   uuid.UUID
		key  string
		rail string
	}{
		{pspNMI, "nmi", "nmi"},
		{pspStr, "stripe", "stripe"},
	} {
		_, err = database.DataPool().Exec(ctx, `
			INSERT INTO billing.psps (id, merchant_id, key, rail, environment, account_id)
			VALUES ($1, $2, $3, $4, 'test', $5)
		`, p.id, mid, p.key, p.rail, "acct-"+p.key+"-"+mid.String()[:6])
		require.NoError(t, err)
	}
	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.customers (id, merchant_id, key) VALUES ($1, $2, $3)`, custID, mid, "cust-1")
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.products (id, merchant_id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 1, false)`, prodID, mid)
	require.NoError(t, err)

	mctx := merchant.WithID(ctx, billing.MerchantID(mid))
	return &discardStagePG{
		pool:   rawPool,
		db:     database,
		store:  NewStore(database),
		river:  recorder,
		mid:    mid,
		pspNMI: pspNMI,
		pspStr: pspStr,
		custID: custID,
		prodID: prodID,
		ctx:    mctx,
	}
}

func (f *discardStagePG) openHold(t *testing.T, subject string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := f.db.DataPool().Exec(t.Context(), `
		INSERT INTO billing.incidents (id, merchant_id, type, subject, severity, state, needs_person, episode)
		VALUES ($1, $2, $3, $4, 'high', 'open', true, 1)
	`, id, f.mid, incidents.HoldControls, subject)
	require.NoError(t, err)
	return id
}

func (f *discardStagePG) resolveAllHolds(t *testing.T) {
	t.Helper()
	_, err := f.db.DataPool().Exec(t.Context(), `
		UPDATE billing.incidents SET state = 'resolved', resolved_at = now()
		WHERE merchant_id = $1 AND type = $2 AND state = 'open'
	`, f.mid, incidents.HoldControls)
	require.NoError(t, err)
}

func (f *discardStagePG) seedSubscription(t *testing.T, pspID uuid.UUID, rail string) uuid.UUID {
	t.Helper()
	subID := uuid.New()
	policy := "provider"
	if rail == "nmi" {
		policy = "nmi_schedule"
	}
	_, err := f.db.DataPool().Exec(t.Context(), `
		INSERT INTO billing.subscriptions (
			id, merchant_id, customer_id, product_id, psp_id, rail,
			collection_policy, card_subscription, status
		) VALUES ($1, $2, $3, $4, $5, $6, $7, true, 'active')
	`, subID, f.mid, f.custID, f.prodID, pspID, rail, policy)
	require.NoError(t, err)
	return subID
}

func TestStoreDiscardAndNoReviveOnReenqueue(t *testing.T) {
	pg := newDiscardStagePG(t)

	// 1. Enqueue an unsubmitted action (held at stage time).
	holdID := pg.openHold(t, incidents.ControlReadonly)
	row, err := pg.store.Enqueue(pg.ctx, EnqueueParams{
		MerchantID:     pg.mid,
		Provider:       "nmi",
		IntentType:     TypeProviderCancel,
		PspID:          pg.pspNMI,
		IdempotencyKey: "discard-test-1",
		NextAttemptAt:  time.Now().UTC(),
		Origin:         OriginSystem,
		OriginReason:   "staged cancel",
	})
	require.NoError(t, err)
	require.Equal(t, StatusPending, row.Status)
	require.NotNil(t, row.BlockedBy)
	require.Equal(t, holdID, *row.BlockedBy)
	require.NotNil(t, row.LastFailureReason, "stage-time blocked action must record hold reason")
	require.Contains(t, *row.LastFailureReason, "held by incident")
	require.Empty(t, pg.river.jobs, "stage-time blocked action must not churn River")

	// 2. Discard succeeds: sets status='discarded', clears blocked_by, records who/why.
	res, err := pg.store.Discard(pg.ctx, DiscardRequest{
		Filter: CancelFilter{IDs: []uuid.UUID{row.ID}},
		By:     "alice",
		Reason: "no longer wanted",
	})
	require.NoError(t, err)
	require.Len(t, res.Discarded, 1)
	require.Empty(t, res.Skipped)
	got := res.Discarded[0].Action
	require.Equal(t, StatusDiscarded, got.Status)
	require.Nil(t, got.BlockedBy)
	require.NotNil(t, got.CanceledAt)
	require.Equal(t, "staff:alice", *got.CanceledBy)
	require.Equal(t, "no longer wanted", *got.CancelReason)

	// 3. Re-enqueuing the same idempotency_key must NEVER revive 'discarded' and must queue no River job.
	pg.resolveAllHolds(t)
	again, err := pg.store.Enqueue(pg.ctx, EnqueueParams{
		MerchantID:     pg.mid,
		Provider:       "nmi",
		IntentType:     TypeProviderCancel,
		PspID:          pg.pspNMI,
		IdempotencyKey: "discard-test-1",
		NextAttemptAt:  time.Now().UTC(),
		Origin:         OriginSystem,
		OriginReason:   "retry stage",
	})
	require.NoError(t, err)
	require.Equal(t, row.ID, again.ID)
	require.Equal(t, StatusDiscarded, again.Status, "discarded action must never be revived on conflict")
	require.Empty(t, pg.river.jobs, "re-enqueuing a discarded action must not enqueue a River job")

	// 4. Discard refuses an action with sent_attempt != nil.
	sentRow, err := pg.store.Enqueue(pg.ctx, EnqueueParams{
		MerchantID:     pg.mid,
		Provider:       "nmi",
		IntentType:     TypeProviderCancel,
		PspID:          pg.pspNMI,
		IdempotencyKey: "discard-test-sent",
		NextAttemptAt:  time.Now().UTC(),
		Origin:         OriginSystem,
	})
	require.NoError(t, err)
	require.Len(t, pg.river.jobs, 1, "unblocked action queues an immediate River wakeup")
	_, err = pg.db.DataPool().Exec(t.Context(),
		`UPDATE billing.actions SET sent_attempt = 1 WHERE merchant_id = $1 AND id = $2`,
		pg.mid, sentRow.ID,
	)
	require.NoError(t, err)

	refused, err := pg.store.Discard(pg.ctx, DiscardRequest{
		Filter: CancelFilter{IDs: []uuid.UUID{sentRow.ID}},
		By:     "alice",
		Reason: "too late",
	})
	require.NoError(t, err)
	require.Empty(t, refused.Discarded)
	require.Len(t, refused.Skipped, 1)

	var persistedStatus string
	require.NoError(t, pg.db.DataPool().QueryRow(t.Context(),
		`SELECT status FROM billing.actions WHERE merchant_id = $1 AND id = $2`,
		pg.mid, sentRow.ID,
	).Scan(&persistedStatus))
	require.Equal(t, StatusPending, persistedStatus)
}

func TestStageTimeBlockedByControlMatchingAndDisallowedLocalRail(t *testing.T) {
	pg := newDiscardStagePG(t)

	limitedID := pg.openHold(t, incidents.ControlLimited)
	_ = pg.openHold(t, incidents.ControlDisarmed)

	// Unaddressed / rail='local' actions are refused by Store.Enqueue and by
	// Postgres actions_addressed_check — Provider Outbox accepts only external
	// PSP or card-vault actions.
	_, err := pg.store.Enqueue(pg.ctx, EnqueueParams{
		MerchantID:     pg.mid,
		Provider:       "local",
		IntentType:     "subscription_end",
		IdempotencyKey: "local-end-1",
		NextAttemptAt:  time.Now().UTC(),
		Origin:         OriginSystem,
	})
	require.Error(t, err, "rail=local without PSP or custodian must be refused")
	_, dbErr := pg.db.DataPool().Exec(t.Context(), `
		INSERT INTO billing.actions (
			merchant_id, rail, intent_type, idempotency_key, status, next_attempt_at, origin
		) VALUES ($1, 'local', 'subscription_end', 'local-raw-1', 'pending', now(), 'system')
	`, pg.mid)
	require.Error(t, dbErr, "actions_addressed_check must forbid rail='local'")
	_, dbErr2 := pg.db.DataPool().Exec(t.Context(), `
		INSERT INTO billing.actions (
			merchant_id, rail, psp_id, intent_type, idempotency_key, status, next_attempt_at, origin
		) VALUES ($1, 'nmi', $2, 'period_end_cancel', 'local-raw-2', 'pending', now(), 'system')
	`, pg.mid, pg.pspNMI)
	require.Error(t, dbErr2, "actions_addressed_check must forbid period_end_cancel")
	require.Empty(t, pg.river.jobs)

	// External system-origin PSP write matches limited hold -> blocked at stage time, zero new River jobs.
	sysRow, err := pg.store.Enqueue(pg.ctx, EnqueueParams{
		MerchantID:     pg.mid,
		Provider:       "nmi",
		IntentType:     TypeProviderCancel,
		PspID:          pg.pspNMI,
		IdempotencyKey: "nmi-cancel-1",
		NextAttemptAt:  time.Now().UTC(),
		Origin:         OriginSystem,
	})
	require.NoError(t, err)
	require.NotNil(t, sysRow.BlockedBy)
	require.Equal(t, limitedID, *sysRow.BlockedBy)
	require.Empty(t, pg.river.jobs)

	// User-origin non-destructive action does NOT match limited or disarmed -> unblocked + River job queued.
	userRow, err := pg.store.Enqueue(pg.ctx, EnqueueParams{
		MerchantID:     pg.mid,
		Provider:       "stripe",
		IntentType:     TypeStripeResumeSubscription,
		PspID:          pg.pspStr,
		IdempotencyKey: "user-resume-1",
		NextAttemptAt:  time.Now().UTC(),
		Origin:         OriginUser,
	})
	require.NoError(t, err)
	require.Nil(t, userRow.BlockedBy)
	require.Len(t, pg.river.jobs, 1)

	// Bounded expiry external action held at stage time schedules ONLY an expiry wake at ExpiresAt (not immediate).
	exp := time.Now().UTC().Add(6 * time.Hour).Truncate(time.Microsecond)
	expRow, err := pg.store.Enqueue(pg.ctx, EnqueueParams{
		MerchantID:     pg.mid,
		Provider:       "nmi",
		IntentType:     TypeProviderCancel,
		PspID:          pg.pspNMI,
		IdempotencyKey: "nmi-cancel-exp-1",
		NextAttemptAt:  time.Now().UTC(),
		ExpiresAt:      &exp,
		Origin:         OriginSystem,
	})
	require.NoError(t, err)
	require.NotNil(t, expRow.BlockedBy)
	require.Len(t, pg.river.jobs, 2)
	require.True(t, pg.river.jobs[1].InsertOpts.ScheduledAt.Equal(exp))
}

func TestStageTimeDisarmedDoesNotParkCustomerCancelOrChargebackStop(t *testing.T) {
	pg := newDiscardStagePG(t)
	subID := pg.seedSubscription(t, pg.pspNMI, "nmi")
	customerActor := uuid.New().String()

	disarmedID := pg.openHold(t, incidents.ControlDisarmed)

	// 1. Customer self-service cancel (OriginUser + valid actor UUID + subscription + PSP)
	// must NOT be parked on ControlDisarmed.
	custCancel, err := pg.store.Enqueue(pg.ctx, EnqueueParams{
		MerchantID:     pg.mid,
		Provider:       "nmi",
		IntentType:     TypeProviderCancel,
		SubscriptionID: &subID,
		PspID:          pg.pspNMI,
		Actor:          customerActor,
		IdempotencyKey: "cust-cancel-1",
		NextAttemptAt:  time.Now().UTC(),
		Origin:         OriginUser,
		OriginReason:   "customer requested cancellation",
	})
	require.NoError(t, err)
	require.Nil(t, custCancel.BlockedBy, "customer self-service cancel must not be parked on disarmed")
	require.Len(t, pg.river.jobs, 1)

	// 2. NMI chargeback stop (OriginProvider + NMIDeletePayload.Chargeback)
	// must NOT be parked on ControlDisarmed.
	cbStop, err := pg.store.Enqueue(pg.ctx, EnqueueParams{
		MerchantID:     pg.mid,
		Provider:       "nmi",
		IntentType:     TypeProviderCancel,
		SubscriptionID: &subID,
		PspID:          pg.pspNMI,
		Payload:        NMIDeletePayload{RailSubscriptionID: "sub_nmi_1", Chargeback: "cb_12345"},
		IdempotencyKey: "cb-stop-1",
		NextAttemptAt:  time.Now().UTC(),
		Origin:         OriginProvider,
		OriginReason:   "nmi chargeback",
	})
	require.NoError(t, err)
	require.Nil(t, cbStop.BlockedBy, "NMI chargeback stop must not be parked on disarmed")
	require.Len(t, pg.river.jobs, 2)

	// 3. System-initiated provider_cancel IS parked on ControlDisarmed with a hold reason.
	sysCancel, err := pg.store.Enqueue(pg.ctx, EnqueueParams{
		MerchantID:     pg.mid,
		Provider:       "nmi",
		IntentType:     TypeProviderCancel,
		SubscriptionID: &subID,
		PspID:          pg.pspNMI,
		IdempotencyKey: "sys-cancel-1",
		NextAttemptAt:  time.Now().UTC(),
		Origin:         OriginSystem,
		OriginReason:   "dunning expiry",
	})
	require.NoError(t, err)
	require.NotNil(t, sysCancel.BlockedBy, "system provider_cancel must be parked on disarmed")
	require.Equal(t, disarmedID, *sysCancel.BlockedBy)
	require.NotNil(t, sysCancel.LastFailureReason)
	require.Len(t, pg.river.jobs, 2, "parked system cancel must not enqueue a River job")
}
