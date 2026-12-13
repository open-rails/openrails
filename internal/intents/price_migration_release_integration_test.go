//go:build integration

package intents_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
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
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/rails"
	striperail "github.com/open-rails/openrails/internal/rails/stripe"
	"github.com/open-rails/openrails/internal/stripemock"
)

type stubRailConfigSource struct {
	psp *config.ResolvedPSP
}

func (s stubRailConfigSource) Armed(context.Context, string) (bool, error) { return true, nil }
func (s stubRailConfigSource) RailConfig(context.Context, string, string) (*config.ResolvedPSP, error) {
	return s.psp, nil
}
func (s stubRailConfigSource) CustodianConfig(context.Context, string, string) (*config.ResolvedCustodian, error) {
	return nil, nil
}

type noopRiverProducer struct {
	mu   sync.Mutex
	jobs []river.InsertManyParams
}

func (p *noopRiverProducer) InsertTx(_ context.Context, _ pgx.Tx, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.jobs = append(p.jobs, river.InsertManyParams{Args: args, InsertOpts: opts})
	return &rivertype.JobInsertResult{}, nil
}

func (p *noopRiverProducer) InsertManyTx(_ context.Context, _ pgx.Tx, params []river.InsertManyParams) ([]*rivertype.JobInsertResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.jobs = append(p.jobs, params...)
	return make([]*rivertype.JobInsertResult, len(params)), nil
}

func (*noopRiverProducer) JobListTx(context.Context, pgx.Tx, *river.JobListParams) (*river.JobListResult, error) {
	return &river.JobListResult{}, nil
}

func (*noopRiverProducer) JobRetryTx(context.Context, pgx.Tx, int64) (*rivertype.JobRow, error) {
	return &rivertype.JobRow{}, nil
}

func (*noopRiverProducer) JobDeleteTx(context.Context, pgx.Tx, int64) (*rivertype.JobRow, error) {
	return &rivertype.JobRow{}, nil
}

type migrationReleaseHarness struct {
	ctx        context.Context
	clock      *clockwork.FakeClock
	mock       *stripemock.Mock
	stripeRail *striperail.Rail
	target     rails.PSPTarget
	db         *db.DB
	store      *intents.Store
	svc        *subscriptions.PriceMigrationService
	handler    *intents.PriceMigrationReleaseHandler

	merchantID  uuid.UUID
	pspID       uuid.UUID
	productID   uuid.UUID
	fromPriceID uuid.UUID
	toPriceID   uuid.UUID
	migrationID uuid.UUID
	subID       uuid.UUID
	customerID  uuid.UUID
	start       time.Time
	end         time.Time
	remoteSub   string
	scheduleID  string
}

func newMigrationReleaseHarness(t *testing.T, writeMode controls.Mode) *migrationReleaseHarness {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	rawCtx := t.Context()
	rawPool, err := pgxpool.New(rawCtx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "intents_pmr_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(rawCtx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	database.SetRiverJobInserter(&noopRiverProducer{})

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	clock := clockwork.NewFakeClockAt(now)
	mock := stripemock.NewUnstarted(stripemock.Options{Clock: clock.Now})

	mid, pspID, prodID := uuid.New(), uuid.New(), uuid.New()
	fromPriceID, toPriceID := uuid.New(), uuid.New()
	migrationID, subID, customerID := uuid.New(), uuid.New(), uuid.New()

	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")
	acct := "acct_" + suffix
	key := "sk_test_acct_" + suffix

	// Seed the pushed Stripe schedule using a Full client first, then attach
	// the requested writeMode client for the release test.
	seedClients := stripeapi.NewWiredFactory(mock, controls.Fixed(controls.Full))
	seedClients.RegisterPosture("hosted/"+suffix, mid, pspID, acct, key)
	cfgSrc := stubRailConfigSource{psp: &config.ResolvedPSP{
		ID:        pspID,
		Rail:      models.RailStripe,
		AccountID: acct,
		Stripe:    &billing.StripePSP{SecretKey: key},
	}}
	seedRail := striperail.New(striperail.Deps{
		RailConfigsFn: func() railresolve.Source { return cfgSrc },
		StripeClients: seedClients,
	})

	mock.AddPrice(stripemock.Price{ID: "price_old", Product: "prod_1", Amount: 1000, Interval: "month"})
	mock.AddPrice(stripemock.Price{ID: "price_new", Product: "prod_1", Amount: 1500, Interval: "month"})
	cus := mock.AddCustomer("alice@example.com", "Alice", nil)
	pm := mock.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})
	remoteSub := mock.AddSubscription(cus, pm, "price_old", 1000, start, end)

	ctx := merchant.WithID(rawCtx, billing.MerchantID(mid))
	target := rails.PSPTarget{MerchantID: billing.MerchantID(mid), ID: pspID, Rail: models.RailStripe}
	months := 1
	require.NoError(t, seedRail.PushPriceMigration(ctx, target, rails.PriceMigrationPushRequest{
		Subscription: &models.Subscription{
			ID:                    subID,
			MerchantID:            mid,
			PspID:                 pspID,
			Rail:                  models.RailStripe,
			RailSubscriptionID:    remoteSub,
			CurrentPeriodStartsAt: &start,
			CurrentPeriodEndsAt:   &end,
		},
		SourceProviderRef:     "price_old",
		TargetProviderRef:     "price_new",
		BillingIntervalMonths: &months,
		IdempotencyKey:        migrationID.String() + ":" + subID.String(),
	}))
	scheduleID, _ := mock.Subscription(remoteSub)["schedule"].(string)
	require.NotEmpty(t, scheduleID)

	clients := stripeapi.NewWiredFactory(mock, controls.Fixed(writeMode))
	clients.RegisterPosture("hosted/"+suffix, mid, pspID, acct, key)
	stripeRail := striperail.New(striperail.Deps{
		RailConfigsFn: func() railresolve.Source { return cfgSrc },
		StripeClients: clients,
	})
	railReg := rails.NewRegistry(stripeRail)

	// Seed real Postgres rows.
	pool := database.DataPool()
	_, err = pool.Exec(rawCtx, `INSERT INTO billing.merchants (id, slug, status, writes, destructive_armed) VALUES ($1, $2, 'active', $3, true)`, mid, "pmr-"+mid.String()[:8], writeMode.String())
	require.NoError(t, err)
	_, err = pool.Exec(rawCtx, `
		INSERT INTO billing.psps (id, merchant_id, key, rail, environment, account_id)
		VALUES ($1, $2, 'stripe', 'stripe', 'test', $3)
	`, pspID, mid, acct)
	require.NoError(t, err)
	_, err = pool.Exec(rawCtx, `INSERT INTO billing.customers (id, merchant_id, key) VALUES ($1, $2, 'alice')`, customerID, mid)
	require.NoError(t, err)
	_, err = pool.Exec(rawCtx, `
		INSERT INTO billing.products (id, merchant_id, key, display_name, tier_rank, archived)
		VALUES ($1, $2, 'gold', 'Gold', 1, false)
	`, prodID, mid)
	require.NoError(t, err)

	snap := fmt.Sprintf(`{"psp_id":%q}`, pspID.String())
	for _, pr := range []struct {
		id     uuid.UUID
		pub    string
		key    string
		amount int64
		ref    string
	}{
		{fromPriceID, "prc_old", "monthly_v1", 10000000, "price_old"},
		{toPriceID, "prc_new", "monthly_v2", 15000000, "price_new"},
	} {
		_, err = pool.Exec(rawCtx, `
			INSERT INTO billing.prices (
				id, product_id, merchant_id, public_id, key, kind, amount, currency,
				billing_interval_months, archived, revision, edits, provider_owned,
				provider_psp_id, provider_snapshot, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, 'fixed', $6, 'USD', 1, false, 1, 0, true, $7, $8::jsonb, $9, $9)
		`, pr.id, prodID, mid, pr.pub, pr.key, pr.amount, pspID, snap, start)
		require.NoError(t, err)

		_, err = pool.Exec(rawCtx, `
			INSERT INTO billing.price_psp_bindings (
				merchant_id, price_id, psp_id, rail, price_ref, configuration
			) VALUES ($1, $2, $3, 'stripe', $4, '{}'::jsonb)
		`, mid, pr.id, pspID, pr.ref)
		require.NoError(t, err)
	}

	_, err = pool.Exec(rawCtx, `
		INSERT INTO billing.subscriptions (
			id, merchant_id, customer_id, product_id, price_id, psp_id, rail,
			collection_policy, card_subscription, status, rail_subscription_id,
			current_period_starts_at, current_period_ends_at, started_at, created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, 'stripe', 'provider', true, 'active', $7, $8, $9, $8, $8, $8)
	`, subID, mid, customerID, prodID, fromPriceID, pspID, remoteSub, start, end)
	require.NoError(t, err)

	_, err = pool.Exec(rawCtx, `
		INSERT INTO billing.price_migrations (
			merchant_id, id, from_price_id, to_price_id, unit_mrr, effective_at,
			acknowledged_short_notice, created_at
		) VALUES ($1, $2, $3, $4, 15000000, $5, true, $6)
	`, mid, migrationID, fromPriceID, toPriceID, end, now.Add(-time.Hour))
	require.NoError(t, err)

	h := &migrationReleaseHarness{
		ctx: ctx, clock: clock, mock: mock, stripeRail: stripeRail, target: target,
		db: database, store: intents.NewStore(database),
		merchantID: mid, pspID: pspID, productID: prodID,
		fromPriceID: fromPriceID, toPriceID: toPriceID,
		migrationID: migrationID, subID: subID, customerID: customerID,
		start: start, end: end, remoteSub: remoteSub, scheduleID: scheduleID,
	}
	h.svc = subscriptions.NewPriceMigrationService(
		database,
		catalog.NewPriceService(database),
		subscriptions.NewSubscriptionRepo(database),
		nil,
		railReg,
		clock,
	).WithPushes(intents.PriceMigrationPushes{})
	h.handler = intents.NewPriceMigrationReleaseHandler(database, h.svc, clock)

	// Default: a succeeded tagged price_migration_push row exists in Postgres.
	h.setPushAction(t, intents.StatusSucceeded, `{"push_sent_at":"2026-12-10T11:59:00Z","schedule_tagged":true}`)
	return h
}

func (h *migrationReleaseHarness) pushKey() string {
	return fmt.Sprintf("price_migration_push:%s:%s", h.migrationID, h.subID)
}

func (h *migrationReleaseHarness) releaseKey() string {
	return fmt.Sprintf("price_migration_release:%s:%s", h.migrationID, h.subID)
}

func (h *migrationReleaseHarness) setPushAction(t *testing.T, status string, evidenceJSON string) {
	t.Helper()
	var ev any
	if evidenceJSON != "" {
		ev = []byte(evidenceJSON)
	}
	var executedAt any
	if status == intents.StatusSucceeded {
		executedAt = h.clock.Now()
	}
	_, err := h.db.DataPool().Exec(t.Context(), `
		INSERT INTO billing.actions (
			merchant_id, rail, intent_type, subscription_id, price_id, psp_id,
			payload, idempotency_key, status, next_attempt_at, origin, result_evidence, executed_at
		) VALUES ($1, 'stripe', $2, $3, $4, $5, $6::jsonb, $7, $8, now(), 'admin', $9::jsonb, $10)
		ON CONFLICT (merchant_id, idempotency_key) DO UPDATE
		SET status = EXCLUDED.status, result_evidence = EXCLUDED.result_evidence, executed_at = EXCLUDED.executed_at
	`, h.merchantID, intents.TypePriceMigrationPush, h.subID, h.toPriceID, h.pspID,
		fmt.Sprintf(`{"price_migration_id":%q}`, h.migrationID.String()),
		h.pushKey(), status, ev, executedAt,
	)
	require.NoError(t, err)
}

func (h *migrationReleaseHarness) getReleaseAction(t *testing.T) (gen.BillingAction, bool) {
	t.Helper()
	row, err := h.store.GetByIdempotencyKey(h.ctx, h.releaseKey())
	if err == pgx.ErrNoRows {
		return gen.BillingAction{}, false
	}
	require.NoError(t, err)
	return row, true
}

func (h *migrationReleaseHarness) claimReleaseAction(t *testing.T) gen.BillingAction {
	t.Helper()
	row, ok := h.getReleaseAction(t)
	require.True(t, ok, "expected queued price_migration_release action")
	_, err := h.db.DataPool().Exec(t.Context(), `
		UPDATE billing.actions SET status = 'in_flight', claim_token = 1, blocked_by = NULL, lease_expires_at = now() + interval '5 minutes'
		WHERE merchant_id = $1 AND id = $2
	`, h.merchantID, row.ID)
	require.NoError(t, err)
	row, ok = h.getReleaseAction(t)
	require.True(t, ok)
	return row
}

func (h *migrationReleaseHarness) execute(row gen.BillingAction) intents.Outcome {
	return h.handler.Execute(intents.WithClaimForTest(h.ctx, row), row)
}

func (h *migrationReleaseHarness) persistedEvidence(t *testing.T, actionID uuid.UUID) map[string]any {
	t.Helper()
	var raw []byte
	require.NoError(t, h.db.DataPool().QueryRow(t.Context(),
		`SELECT COALESCE(result_evidence, '{}'::jsonb) FROM billing.actions WHERE merchant_id = $1 AND id = $2`,
		h.merchantID, actionID,
	).Scan(&raw))
	var out map[string]any
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

func TestPriceMigrationCancelQueuesReleaseAndReleasesStripeSchedule(t *testing.T) {
	h := newMigrationReleaseHarness(t, controls.Full)

	res, err := h.svc.Cancel(h.ctx, billing.PriceMigrationID(h.migrationID))
	require.NoError(t, err)
	require.Equal(t, 1, res.Canceled)
	require.Empty(t, res.RailReleaseRequired, "automatic release intent covers pushed Stripe subscriptions")
	require.NotNil(t, res.RailReleaseRequired, "wire field remains an empty slice, not null")
	require.NotNil(t, res.PriceMigration.CanceledAt)

	// Cancel enqueued the real price_migration_release action inside its DB transaction
	// with the deterministic idempotency key and admin origin.
	intentRow, ok := h.getReleaseAction(t)
	require.True(t, ok)
	require.Equal(t, intents.TypePriceMigrationRelease, intentRow.IntentType)
	require.Equal(t, h.releaseKey(), intentRow.IdempotencyKey)
	require.Equal(t, string(intents.OriginAdmin), intentRow.Origin)
	require.NotNil(t, intentRow.SubscriptionID)
	require.Equal(t, h.subID, *intentRow.SubscriptionID)
	require.NotNil(t, intentRow.PriceID)
	require.Equal(t, h.toPriceID, *intentRow.PriceID)

	// Relevance check passes for the canceled migration.
	rel, err := h.handler.CheckRelevance(h.ctx, intentRow)
	require.NoError(t, err)
	require.True(t, rel.Applicable)

	// Execute releases the schedule on Stripe and records schedule_id durably in Postgres.
	claimed := h.claimReleaseAction(t)
	out := h.execute(claimed)
	require.Equal(t, intents.OutcomeSucceeded, out.Class, "reason=%s", out.Reason)
	require.Equal(t, "released", out.Evidence["resolution"])
	require.Equal(t, h.scheduleID, out.Evidence["schedule_id"])
	require.Equal(t, "released", out.Evidence["status"])
	require.Equal(t, h.scheduleID, h.persistedEvidence(t, claimed.ID)["schedule_id"])

	// Stripe mock reflects the released schedule and detached subscription.
	require.Nil(t, h.mock.Subscription(h.remoteSub)["schedule"])
	require.Equal(t, "released", h.mock.Schedule(h.scheduleID)["status"])
	releaseCalls := h.mock.Submitted("/v1/subscription_schedules/" + h.scheduleID + "/release")
	require.Len(t, releaseCalls, 1)
	require.Equal(t, h.releaseKey(), releaseCalls[0].IdempotencyKey)

	// A second Cancel() stops nothing and queues no duplicate releases.
	again, err := h.svc.Cancel(h.ctx, billing.PriceMigrationID(h.migrationID))
	require.NoError(t, err)
	require.Zero(t, again.Canceled)
	require.Empty(t, again.RailReleaseRequired)
}

func TestPriceMigrationReleaseRespectsReadOnlyPosture(t *testing.T) {
	h := newMigrationReleaseHarness(t, controls.ReadOnly)

	_, err := h.svc.Cancel(h.ctx, billing.PriceMigrationID(h.migrationID))
	require.NoError(t, err)
	claimed := h.claimReleaseAction(t)

	// Defense in depth: direct Execute under a readonly stripeapi posture parks
	// cleanly and never sends a mutating release call to Stripe.
	out := h.execute(claimed)
	require.Equal(t, intents.OutcomeParked, out.Class, "reason=%s", out.Reason)
	require.Contains(t, out.Reason, "readonly")
	require.Empty(t, h.mock.Submitted("/v1/subscription_schedules/"+h.scheduleID+"/release"))
	require.Equal(t, h.scheduleID, h.mock.Subscription(h.remoteSub)["schedule"])
}

func TestPriceMigrationReleaseVerifyAndAmbiguousRecovery(t *testing.T) {
	h := newMigrationReleaseHarness(t, controls.Full)
	_, err := h.svc.Cancel(h.ctx, billing.PriceMigrationID(h.migrationID))
	require.NoError(t, err)
	intentRow := h.claimReleaseAction(t)

	// Simulate an ambiguous 500 on release POST: handler must return Ambiguous
	// with schedule_id captured in evidence so Verify can inspect it.
	failOnce := true
	h.mock.Intercept(func(req *http.Request) bool {
		return failOnce && req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/release")
	}, func(req *http.Request, _ func() *http.Response) (*http.Response, error) {
		failOnce = false
		return &http.Response{
			StatusCode: http.StatusInternalServerError,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Request:    req,
			Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"temporary upstream failure"}}`)),
		}, nil
	})

	out := h.execute(intentRow)
	require.Equal(t, intents.OutcomeAmbiguous, out.Class)
	require.Equal(t, h.scheduleID, out.Evidence["schedule_id"])

	ev, err := json.Marshal(out.Evidence)
	require.NoError(t, err)
	intentRow.ResultEvidence = ev

	// Verify reads GetScheduleState: schedule is still active & attached -> Retryable.
	verifyOut := h.handler.Verify(h.ctx, intentRow)
	require.Equal(t, intents.OutcomeRetryable, verifyOut.Class, "reason=%s", verifyOut.Reason)

	// Now Execute succeeds and releases the schedule.
	out = h.execute(intentRow)
	require.Equal(t, intents.OutcomeSucceeded, out.Class)

	// Verify reads GetScheduleState: schedule is released & detached -> Succeeded.
	verifyOut = h.handler.Verify(h.ctx, intentRow)
	require.Equal(t, intents.OutcomeSucceeded, verifyOut.Class)
	require.Equal(t, "released", verifyOut.Evidence["status"])

	// Verify also treats canceled and detached schedules as Succeeded.
	for _, tc := range []struct {
		name string
		body string
	}{
		{"canceled schedule", `{"id":"` + h.scheduleID + `","status":"canceled","subscription":"` + h.remoteSub + `"}`},
		{"detached schedule", `{"id":"` + h.scheduleID + `","status":"active","subscription":null}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			active := true
			h.mock.Intercept(func(req *http.Request) bool {
				return active && req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/subscription_schedules/"+h.scheduleID)
			}, func(req *http.Request, _ func() *http.Response) (*http.Response, error) {
				active = false
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Request:    req,
					Body:       io.NopCloser(strings.NewReader(tc.body)),
				}, nil
			})
			res := h.handler.Verify(h.ctx, intentRow)
			require.Equal(t, intents.OutcomeSucceeded, res.Class, "reason=%s", res.Reason)
		})
	}
}

func TestPriceMigrationReleaseSkipsOtherOperationsSchedule(t *testing.T) {
	h := newMigrationReleaseHarness(t, controls.Full)
	_, err := h.svc.Cancel(h.ctx, billing.PriceMigrationID(h.migrationID))
	require.NoError(t, err)
	intentRow := h.claimReleaseAction(t)

	// Re-tag the schedule as belonging to a tier change.
	_, err = h.stripeRail.SetSchedulePhases(h.ctx, h.target, rails.StripeSchedulePhasesParams{
		ScheduleID: h.scheduleID,
		Key:        "tier_change_other_op",
		Current: rails.StripeSchedulePhase{
			PriceID:   "price_old",
			StartDate: h.start.Unix(),
			EndDate:   h.end.Unix(),
			Quantity:  1,
		},
		NewPriceID: "price_new",
	})
	require.NoError(t, err)

	out := h.execute(intentRow)
	require.Equal(t, intents.OutcomeSucceeded, out.Class)
	require.Equal(t, "schedule_owned_by_other", out.Evidence["resolution"])
	require.Empty(t, h.mock.Submitted("/v1/subscription_schedules/"+h.scheduleID+"/release"))
	require.Equal(t, h.scheduleID, h.mock.Subscription(h.remoteSub)["schedule"])
}

func TestPriceMigrationCancelPopulatesRailReleaseRequiredWhenUnwired(t *testing.T) {
	h := newMigrationReleaseHarness(t, controls.Full)
	// Remove the rail registry so no automatic releaser is available.
	h.svc.SetRails(nil)

	res, err := h.svc.Cancel(h.ctx, billing.PriceMigrationID(h.migrationID))
	require.NoError(t, err)
	require.Equal(t, 1, res.Canceled)
	require.Equal(t, []billing.SubscriptionID{billing.SubscriptionID(h.subID)}, res.RailReleaseRequired)
	_, queued := h.getReleaseAction(t)
	require.False(t, queued)
}

// A schedule without the move's key may be the merchant's own, even one
// whose second phase bills the migration's price: the release leaves it.
func TestPriceMigrationReleaseLeavesAnUntaggedSchedule(t *testing.T) {
	h := newMigrationReleaseHarness(t, controls.Full)
	_, err := h.svc.Cancel(h.ctx, billing.PriceMigrationID(h.migrationID))
	require.NoError(t, err)
	intentRow := h.claimReleaseAction(t)

	start, end := h.start.Unix(), h.end.Unix()
	body := fmt.Sprintf(`{"id":%q,"status":"active","subscription":%q,"metadata":{},"phases":[{"start_date":%d,"end_date":%d,"items":[{"price":"price_old","quantity":1}]},{"start_date":%d,"end_date":%d,"items":[{"price":"price_new","quantity":1}]}]}`,
		h.scheduleID, h.remoteSub, start, end, end, end+2592000)
	h.mock.Intercept(func(req *http.Request) bool {
		return req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/subscription_schedules/"+h.scheduleID)
	}, func(req *http.Request, _ func() *http.Response) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Request:    req,
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	})

	out := h.execute(intentRow)
	require.Equal(t, intents.OutcomeSucceeded, out.Class, "reason=%s", out.Reason)
	require.Equal(t, "schedule_owned_by_other", out.Evidence["resolution"])
	require.Empty(t, h.mock.Submitted("/v1/subscription_schedules/"+h.scheduleID+"/release"))
	require.Equal(t, h.scheduleID, h.mock.Subscription(h.remoteSub)["schedule"])
}

// A schedule its push did not tag is the merchant's to release: the cancel
// lists it and queues nothing.
func TestPriceMigrationCancelListsAnUntaggedPush(t *testing.T) {
	h := newMigrationReleaseHarness(t, controls.Full)
	h.setPushAction(t, intents.StatusSucceeded, `{"push_sent_at":"2026-12-10T11:59:00Z"}`)

	res, err := h.svc.Cancel(h.ctx, billing.PriceMigrationID(h.migrationID))
	require.NoError(t, err)
	require.Equal(t, 1, res.Canceled)
	require.Equal(t, []billing.SubscriptionID{billing.SubscriptionID(h.subID)}, res.RailReleaseRequired)
	_, queued := h.getReleaseAction(t)
	require.False(t, queued)
}

func TestPriceMigrationReleaseSkipsOtherPriceMigrationSchedule(t *testing.T) {
	h := newMigrationReleaseHarness(t, controls.Full)
	_, err := h.svc.Cancel(h.ctx, billing.PriceMigrationID(h.migrationID))
	require.NoError(t, err)
	intentRow := h.claimReleaseAction(t)

	otherMigrationKey := uuid.NewString() + ":" + h.subID.String()
	start, end := h.start.Unix(), h.end.Unix()
	body := fmt.Sprintf(`{"id":%q,"status":"active","subscription":%q,"metadata":{"openrails_price_migration":%q},"phases":[{"start_date":%d,"end_date":%d,"items":[{"price":"price_old","quantity":1}]},{"start_date":%d,"end_date":%d,"items":[{"price":"price_new","quantity":1}]}]}`,
		h.scheduleID, h.remoteSub, otherMigrationKey, start, end, end, end+2592000)
	h.mock.Intercept(func(req *http.Request) bool {
		return req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/subscription_schedules/"+h.scheduleID)
	}, func(req *http.Request, _ func() *http.Response) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Request:    req,
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	})

	out := h.execute(intentRow)
	require.Equal(t, intents.OutcomeSucceeded, out.Class)
	require.Equal(t, "schedule_owned_by_other", out.Evidence["resolution"])
	require.Empty(t, h.mock.Submitted("/v1/subscription_schedules/"+h.scheduleID+"/release"))
	require.Equal(t, h.scheduleID, h.mock.Subscription(h.remoteSub)["schedule"])
}

func TestPriceMigrationCancelRaceAndCrashedPush(t *testing.T) {
	t.Run("a sending push queues a release that waits until the push finishes", func(t *testing.T) {
		h := newMigrationReleaseHarness(t, controls.Full)
		h.setPushAction(t, intents.StatusInFlight, `{"push_sent_at":"2026-12-10T11:59:00Z","schedule_tagged":true}`)

		res, err := h.svc.Cancel(h.ctx, billing.PriceMigrationID(h.migrationID))
		require.NoError(t, err)
		require.Empty(t, res.RailReleaseRequired)
		intentRow, ok := h.getReleaseAction(t)
		require.True(t, ok, "Cancel must queue release when paired push recorded that it is sending")

		rel, err := h.handler.CheckRelevance(h.ctx, intentRow)
		require.NoError(t, err)
		require.True(t, rel.Applicable)
		require.True(t, rel.Until.Equal(h.clock.Now().Add(5*time.Second)), "release must wait while paired push is in_flight (got %v)", rel.Until)
		require.Contains(t, rel.Reason, "in-flight")

		// Once the paired push finishes, CheckRelevance no longer waits.
		h.setPushAction(t, intents.StatusSucceeded, `{"push_sent_at":"2026-12-10T11:59:00Z","schedule_tagged":true}`)
		rel, err = h.handler.CheckRelevance(h.ctx, intentRow)
		require.NoError(t, err)
		require.True(t, rel.Applicable)
		require.True(t, rel.Until.IsZero())
	})

	t.Run("an in_flight push not yet sending queues nothing: it finds the cancel before it sends", func(t *testing.T) {
		h := newMigrationReleaseHarness(t, controls.Full)
		h.setPushAction(t, intents.StatusInFlight, "")

		res, err := h.svc.Cancel(h.ctx, billing.PriceMigrationID(h.migrationID))
		require.NoError(t, err)
		require.Empty(t, res.RailReleaseRequired)
		_, queued := h.getReleaseAction(t)
		require.False(t, queued)
	})

	t.Run("failed_retryable push with push_sent_at queues release and runs immediately", func(t *testing.T) {
		h := newMigrationReleaseHarness(t, controls.Full)
		h.setPushAction(t, intents.StatusFailedRetryable, `{"push_sent_at":"2026-12-10T11:59:00Z","schedule_tagged":true}`)

		res, err := h.svc.Cancel(h.ctx, billing.PriceMigrationID(h.migrationID))
		require.NoError(t, err)
		require.Empty(t, res.RailReleaseRequired)
		intentRow, ok := h.getReleaseAction(t)
		require.True(t, ok, "Cancel must queue release when paired push recorded push_sent_at")

		rel, err := h.handler.CheckRelevance(h.ctx, intentRow)
		require.NoError(t, err)
		require.True(t, rel.Applicable)
		require.True(t, rel.Until.IsZero())

		out := h.execute(h.claimReleaseAction(t))
		require.Equal(t, intents.OutcomeSucceeded, out.Class, "reason=%s", out.Reason)
		require.Nil(t, h.mock.Subscription(h.remoteSub)["schedule"])
	})

	t.Run("pending unsent push does not queue release", func(t *testing.T) {
		h := newMigrationReleaseHarness(t, controls.Full)
		h.setPushAction(t, intents.StatusPending, "")

		res, err := h.svc.Cancel(h.ctx, billing.PriceMigrationID(h.migrationID))
		require.NoError(t, err)
		require.Empty(t, res.RailReleaseRequired)
		_, queued := h.getReleaseAction(t)
		require.False(t, queued, "unsent pending push is superseded on its own and needs no release")
	})
}

func TestPriceMigrationReleaseTreats404OnReleaseAsAlreadyReleased(t *testing.T) {
	h := newMigrationReleaseHarness(t, controls.Full)
	_, err := h.svc.Cancel(h.ctx, billing.PriceMigrationID(h.migrationID))
	require.NoError(t, err)
	intentRow := h.claimReleaseAction(t)

	h.mock.Intercept(func(req *http.Request) bool {
		return req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/release")
	}, func(req *http.Request, _ func() *http.Response) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusNotFound,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Request:    req,
			Body:       io.NopCloser(strings.NewReader(`{"error":{"type":"invalid_request_error","code":"resource_missing","message":"No such subscription schedule"}}`)),
		}, nil
	})

	out := h.execute(intentRow)
	require.Equal(t, intents.OutcomeSucceeded, out.Class, "reason=%s", out.Reason)
	require.Equal(t, "already_released", out.Evidence["resolution"])
	require.Equal(t, h.scheduleID, out.Evidence["schedule_id"])
}
