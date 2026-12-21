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
	"github.com/jonboulle/clockwork"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/jobargs"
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

	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status, writes, destructive_armed) VALUES ($1, $2, 'active', 'full', true)`, mid, "disc-"+mid.String()[:8])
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
	}, time.Now().UTC())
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
	}, time.Now().UTC())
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

func TestStageTimeOpensAndBlocksOnMerchantControlsWithoutPreexistingIncident(t *testing.T) {
	pg := newDiscardStagePG(t)
	now := time.Date(2026, time.December, 13, 0, 37, 7, 0, time.UTC)
	providerOpJobs := func() []river.InsertManyParams {
		var out []river.InsertManyParams
		for _, j := range pg.river.jobs {
			if _, ok := j.Args.(jobargs.ProviderOperationArgs); ok {
				out = append(out, j)
			}
		}
		return out
	}

	seedNMISub := func(railSubID string) *models.Subscription {
		t.Helper()
		subID := uuid.New()
		_, err := pg.db.DataPool().Exec(t.Context(), `
			INSERT INTO billing.subscriptions (
				id, merchant_id, customer_id, product_id, psp_id, rail,
				collection_policy, card_subscription, rail_subscription_id, status, ended_at, end_reason
			) VALUES ($1, $2, $3, $4, $5, 'nmi', 'nmi_schedule', true, $6, 'ended', $7, 'dunning_exhausted')
		`, subID, pg.mid, pg.custID, pg.prodID, pg.pspNMI, railSubID, now)
		require.NoError(t, err)
		due := now.Add(24 * time.Hour)
		return &models.Subscription{
			ID:                  subID,
			MerchantID:          pg.mid,
			CustomerID:          pg.custID,
			ProductID:           pg.prodID,
			PspID:               pg.pspNMI,
			Rail:                models.RailNMI,
			CollectionPolicy:    models.CollectionPolicyNMISchedule,
			RailSubscriptionID:  railSubID,
			Status:              models.StatusEnded,
			DeletionScheduledAt: &due,
		}
	}

	// 1. Merchant starts readonly with ZERO pre-existing hold.controls incidents.
	// The very first future-scheduled provider_cancel MUST open hold.controls/readonly
	// and stamp blocked_by immediately instead of leaving blocked_by NULL.
	_, err := pg.db.DataPool().Exec(t.Context(),
		`UPDATE billing.merchants SET writes = 'readonly', destructive_armed = false WHERE id = $1`, pg.mid)
	require.NoError(t, err)

	sub1 := seedNMISub("11341831539")
	sched := NewProviderCancelScheduler(pg.db, OriginSystem, "terminal lifecycle outcome; the provider schedule must stop billing")
	require.NoError(t, sched.ScheduleProviderCancel(pg.ctx, sub1, now))

	act1, err := pg.store.GetByIdempotencyKey(pg.ctx, NMIDeleteIdempotencyKey(sub1.ID, pg.pspNMI, sub1.RailSubscriptionID))
	require.NoError(t, err)
	require.Equal(t, StatusPending, act1.Status)
	require.NotNil(t, act1.BlockedBy, "first provider_cancel under writes=readonly must be stamped with blocked_by even when no hold incident existed yet")
	require.NotNil(t, act1.LastFailureReason)
	require.Contains(t, *act1.LastFailureReason, "write posture readonly")
	require.Empty(t, providerOpJobs(), "stage-time readonly-blocked provider_cancel must not queue a River wakeup")

	var incType, incSubject, incState string
	require.NoError(t, pg.db.DataPool().QueryRow(t.Context(),
		`SELECT type, subject, state FROM billing.incidents WHERE id = $1`, *act1.BlockedBy,
	).Scan(&incType, &incSubject, &incState))
	require.Equal(t, incidents.HoldControls, incType)
	require.Equal(t, incidents.ControlReadonly, incSubject)
	require.Equal(t, incidents.StateOpen, incState)

	// A second provider_cancel reuses the exact same hold.controls/readonly incident.
	sub2 := seedNMISub("11341831540")
	require.NoError(t, sched.ScheduleProviderCancel(pg.ctx, sub2, now.Add(time.Second)))
	act2, err := pg.store.GetByIdempotencyKey(pg.ctx, NMIDeleteIdempotencyKey(sub2.ID, pg.pspNMI, sub2.RailSubscriptionID))
	require.NoError(t, err)
	require.NotNil(t, act2.BlockedBy)
	require.Equal(t, *act1.BlockedBy, *act2.BlockedBy)
	require.Empty(t, providerOpJobs())

	// 2. Under writes=limited with no open hold incident, system provider_cancel opens
	// hold.controls/limited while user non-destructive writes stay unblocked.
	pg.resolveAllHolds(t)
	_, err = pg.db.DataPool().Exec(t.Context(),
		`UPDATE billing.merchants SET writes = 'limited', destructive_armed = true WHERE id = $1`, pg.mid)
	require.NoError(t, err)

	sub3 := seedNMISub("11341831541")
	require.NoError(t, sched.ScheduleProviderCancel(pg.ctx, sub3, now.Add(2*time.Second)))
	act3, err := pg.store.GetByIdempotencyKey(pg.ctx, NMIDeleteIdempotencyKey(sub3.ID, pg.pspNMI, sub3.RailSubscriptionID))
	require.NoError(t, err)
	require.NotNil(t, act3.BlockedBy)
	require.NoError(t, pg.db.DataPool().QueryRow(t.Context(),
		`SELECT subject FROM billing.incidents WHERE id = $1`, *act3.BlockedBy,
	).Scan(&incSubject))
	require.Equal(t, incidents.ControlLimited, incSubject)
	require.Empty(t, providerOpJobs())

	userResume, err := pg.store.Enqueue(pg.ctx, EnqueueParams{
		MerchantID:     pg.mid,
		Provider:       "stripe",
		IntentType:     TypeStripeResumeSubscription,
		PspID:          pg.pspStr,
		IdempotencyKey: "user-resume-limited-1",
		NextAttemptAt:  now,
		Origin:         OriginUser,
	})
	require.NoError(t, err)
	require.Nil(t, userResume.BlockedBy)
	require.Len(t, providerOpJobs(), 1)

	// 3. Under writes=full + destructive_armed=false with NO open hold incident,
	// enqueue defers hold.controls/disarmed to worker execution (preserving the
	// River provider_operation job and clean last_failure_reason on insert).
	pg.resolveAllHolds(t)
	_, err = pg.db.DataPool().Exec(t.Context(),
		`UPDATE billing.merchants SET writes = 'full', destructive_armed = false WHERE id = $1`, pg.mid)
	require.NoError(t, err)

	sub4 := seedNMISub("11341831542")
	require.NoError(t, sched.ScheduleProviderCancel(pg.ctx, sub4, now.Add(3*time.Second)))
	act4, err := pg.store.GetByIdempotencyKey(pg.ctx, NMIDeleteIdempotencyKey(sub4.ID, pg.pspNMI, sub4.RailSubscriptionID))
	require.NoError(t, err)
	require.Nil(t, act4.BlockedBy)
	require.Nil(t, act4.LastFailureReason)
	require.Len(t, providerOpJobs(), 2)

	custSub := pg.seedSubscription(t, pg.pspNMI, "nmi")
	custCancel, err := pg.store.Enqueue(pg.ctx, EnqueueParams{
		MerchantID:     pg.mid,
		Provider:       "nmi",
		IntentType:     TypeProviderCancel,
		SubscriptionID: &custSub,
		PspID:          pg.pspNMI,
		Actor:          uuid.New().String(),
		IdempotencyKey: "cust-cancel-disarmed-1",
		NextAttemptAt:  now,
		Origin:         OriginUser,
		OriginReason:   "customer requested cancellation",
	})
	require.NoError(t, err)
	require.Nil(t, custCancel.BlockedBy)
	require.Len(t, providerOpJobs(), 3)
}

func TestApproveDisarmedRefundWhileReadOnly(t *testing.T) {
	pg := newDiscardStagePG(t)
	clk := clockwork.NewFakeClock()
	require.NoError(t, controls.ArmBook(pg.ctx, pg.db, "operator", clk.Now()))
	setWrites := func(mode controls.Mode) {
		t.Helper()
		require.NoError(t, pg.db.MerchantTx(pg.ctx, func(ctx context.Context, tx pgx.Tx) error {
			disarmed := false
			_, _, err := controls.Set(ctx, gen.New(tx), pg.mid, controls.Change{
				Writes: &mode, DestructiveArmed: &disarmed,
			}, "operator", "test write controls", clk.Now())
			return err
		}))
	}
	setWrites(controls.Full)
	disarmedHold := pg.openHold(t, incidents.ControlDisarmed)
	admissions := destructive.NewAdmissions(pg.db, clk, BreakerOperations())
	admission, err := admissions.Admit(pg.ctx, destructive.Command{
		MerchantID: pg.mid, Kind: destructive.Refund, Target: "refund-test",
		Key: "refund-test", Digest: destructive.Digest("refund-test"), Units: 1,
		Actor: destructive.Actor{Issuer: destructive.UnqualifiedActorIssuer, ID: "operator"},
	})
	require.NoError(t, err)
	row, err := pg.store.InsertAction(destructive.BindAction(pg.ctx, admission), EnqueueParams{
		MerchantID: pg.mid, PspID: pg.pspNMI, Provider: "nmi", IntentType: TypeRefund,
		IdempotencyKey: "refund-test", Origin: OriginAdmin, NextAttemptAt: clk.Now(),
	})
	require.NoError(t, err)
	require.NotNil(t, row.BlockedBy)
	require.Equal(t, disarmedHold, *row.BlockedBy)

	setWrites(controls.ReadOnly)
	pg.river.jobs = nil
	result, err := pg.store.Approve(pg.ctx, ApproveRequest{
		IDs: []uuid.UUID{row.ID}, By: "operator", Reason: "confirm held refund", At: clk.Now(),
		DestructiveConfirmed: true, Admissions: admissions,
	})
	require.NoError(t, err)
	require.Len(t, result.Approved, 1)
	approved := result.Approved[0]
	require.NotNil(t, approved.ApprovedAt)
	require.Equal(t, &admission.ID, approved.DestructiveActionID)
	require.NotNil(t, approved.BlockedBy)
	hold, err := pg.db.Gen(pg.ctx).GetIncident(pg.ctx, gen.GetIncidentParams{
		MerchantID: &pg.mid, ID: *approved.BlockedBy,
	})
	require.NoError(t, err)
	require.Equal(t, incidents.ControlReadonly, hold.Subject)
	for _, job := range pg.river.jobs {
		require.NotEqual(t, jobargs.KindProviderOperation, job.Args.Kind())
	}

	setWrites(controls.Limited)
	released, err := pg.db.Gen(pg.ctx).GetAction(pg.ctx, gen.GetActionParams{MerchantID: pg.mid, ID: row.ID})
	require.NoError(t, err)
	require.Nil(t, released.BlockedBy)
	current, err := controls.Load(pg.ctx, pg.db.Gen(pg.ctx), pg.mid)
	require.NoError(t, err)
	require.False(t, current.DestructiveArmed)
	require.Empty(t, MerchantHolds(pg.ctx, released, current))
	var woke bool
	for _, job := range pg.river.jobs {
		if args, ok := job.Args.(jobargs.ProviderOperationArgs); ok && args.IntentID == row.ID && args.Released {
			woke = true
		}
	}
	require.True(t, woke)
}
