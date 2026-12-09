//go:build integration

package notificationinbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/helpers/notify"
	"github.com/open-rails/helpers/notify/webhook"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/notice"
)

// countingRiver delegates every River call to a real *river.Client[pgx.Tx]
// against PostgreSQL while counting JobListTx invocations.
type countingRiver struct {
	*river.Client[pgx.Tx]
	listCalls atomic.Int64
}

func (c *countingRiver) JobListTx(ctx context.Context, tx pgx.Tx, params *river.JobListParams) (*river.JobListResult, error) {
	c.listCalls.Add(1)
	return c.Client.JobListTx(ctx, tx, params)
}

type stubMerchantConfig struct {
	db.MerchantConfig
	mu   sync.RWMutex
	byID map[billing.MerchantID]*billing.NotificationsConfig
}

func (s *stubMerchantConfig) MerchantNotifications(_ context.Context, id billing.MerchantID) (*billing.NotificationsConfig, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.byID[id], nil
}

type routerPG struct {
	pool        *pgxpool.Pool
	db          *db.DB
	dbNoRiver   *db.DB
	river       *countingRiver
	schema      string
	riverSchema string
}

func newRouterPG(t *testing.T) *routerPG {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:18]
	schema := "ni_router_" + suffix
	riverSchema := schema + "_river"
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{
		Schema:      schema,
		RiverSchema: riverSchema,
		Logger:      logger,
	}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{riverSchema}.Sanitize()))
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	dbNoRiver, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	rc, err := river.NewClient(riverpgxv5.New(rawPool), &river.Config{
		Schema:              riverSchema,
		SkipUnknownJobCheck: true,
		Logger:              logger,
	})
	require.NoError(t, err)
	wrapped := &countingRiver{Client: rc}
	database.SetRiverJobInserter(wrapped)

	return &routerPG{
		pool:        rawPool,
		db:          database,
		dbNoRiver:   dbNoRiver,
		river:       wrapped,
		schema:      schema,
		riverSchema: riverSchema,
	}
}

func (p *routerPG) seedMerchant(t *testing.T, mid billing.MerchantID) {
	t.Helper()
	_, err := p.db.DataPool().Exec(t.Context(),
		`INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`,
		mid.UUID(), "ni-"+mid.UUID().String()[:8],
	)
	require.NoError(t, err)
}

func (p *routerPG) setCircuit(t *testing.T, merchantID uuid.UUID, endpoint string, digest *string, nextCall time.Time) {
	t.Helper()
	_, err := p.db.DataPool().Exec(t.Context(), `
		INSERT INTO billing.notice_circuits (merchant_id, endpoint, digest, opened_at, failures, next_call_at, last_probe_event_id)
		VALUES ($1, $2, $3, now() - interval '1 minute', 1, $4, 'ntf_prior')
		ON CONFLICT (merchant_id, endpoint) DO UPDATE
		SET digest = EXCLUDED.digest, failures = 1, next_call_at = EXCLUDED.next_call_at, last_probe_event_id = 'ntf_prior'
	`, merchantID, endpoint, digest, nextCall)
	require.NoError(t, err)
}

func (p *routerPG) hasCircuit(t *testing.T, merchantID uuid.UUID, endpoint string) bool {
	t.Helper()
	var exists bool
	err := p.db.DataPool().QueryRow(t.Context(),
		`SELECT EXISTS (SELECT 1 FROM billing.notice_circuits WHERE merchant_id = $1 AND endpoint = $2)`,
		merchantID, endpoint,
	).Scan(&exists)
	require.NoError(t, err)
	return exists
}

func (p *routerPG) seedJob(t *testing.T, kind string, state rivertype.JobState, merchantID uuid.UUID, meta any) int64 {
	t.Helper()
	args, err := json.Marshal(notice.Args{MerchantID: merchantID, EventID: "ntf_" + uuid.NewString()[:8], Livemode: true})
	require.NoError(t, err)
	rawMeta := []byte(`{}`)
	if meta != nil {
		rawMeta, err = json.Marshal(meta)
		require.NoError(t, err)
	}
	var id int64
	scheduledAt := time.Now().UTC().Add(time.Hour)
	err = p.pool.QueryRow(t.Context(), fmt.Sprintf(`
		INSERT INTO %s (kind, args, metadata, state, scheduled_at, max_attempts, queue, priority)
		VALUES ($1, $2::jsonb, $3::jsonb, $4, $5, 25, 'default', 1)
		RETURNING id
	`, pgx.Identifier{p.riverSchema, "river_job"}.Sanitize()),
		kind, args, rawMeta, string(state), scheduledAt,
	).Scan(&id)
	require.NoError(t, err)
	return id
}

func (p *routerPG) seedScheduledNoticeJob(t *testing.T, merchantID uuid.UUID, meta any) int64 {
	t.Helper()
	return p.seedJob(t, notice.JobKind, rivertype.JobStateScheduled, merchantID, meta)
}

func (p *routerPG) jobState(t *testing.T, id int64) rivertype.JobState {
	t.Helper()
	var state string
	err := p.pool.QueryRow(t.Context(), fmt.Sprintf(`
		SELECT state::text FROM %s WHERE id = $1
	`, pgx.Identifier{p.riverSchema, "river_job"}.Sanitize()), id).Scan(&state)
	require.NoError(t, err)
	return rivertype.JobState(state)
}

func (p *routerPG) setJobState(t *testing.T, id int64, state rivertype.JobState) {
	t.Helper()
	_, err := p.pool.Exec(t.Context(), fmt.Sprintf(`
		UPDATE %s SET state = $2, scheduled_at = now() + interval '1 hour' WHERE id = $1
	`, pgx.Identifier{p.riverSchema, "river_job"}.Sanitize()), id, string(state))
	require.NoError(t, err)
}

func waitMeta(endpoint string) map[string]any {
	return map[string]any{"snoozes": 1, rivertype.MetadataKeyOutput: WaitState{Endpoint: endpoint}}
}

// wake only wakes scheduled customer notice jobs belonging to the target
// merchant and waiting on the specified endpoint(s), leaving other endpoints,
// other merchants, non-endpoint snoozes (readonly / rate-capped / directory),
// and non-scheduled jobs untouched.
func TestWakeScopesToMerchantAndEndpoints(t *testing.T) {
	pg := newRouterPG(t)
	merchantA := billing.MerchantID(uuid.New())
	merchantB := billing.MerchantID(uuid.New())
	pg.seedMerchant(t, merchantA)
	pg.seedMerchant(t, merchantB)
	const (
		epOne = "issuer:https://one.example"
		epTwo = "issuer:https://two.example"
	)

	j1 := pg.seedScheduledNoticeJob(t, merchantA.UUID(), waitMeta(epOne))
	j2 := pg.seedScheduledNoticeJob(t, merchantA.UUID(), waitMeta(epOne))
	j3 := pg.seedScheduledNoticeJob(t, merchantA.UUID(), waitMeta(epTwo))                                       // other issuer endpoint
	j4 := pg.seedScheduledNoticeJob(t, merchantA.UUID(), waitMeta("default"))                                   // default endpoint
	j5 := pg.seedScheduledNoticeJob(t, merchantA.UUID(), waitMeta(HostEndpoint))                                // host endpoint
	j6 := pg.seedScheduledNoticeJob(t, merchantA.UUID(), map[string]any{"snoozes": 2})                          // no output (e.g. readonly/rate-capped)
	j7 := pg.seedScheduledNoticeJob(t, merchantA.UUID(), map[string]any{"snoozes": 3, "output": WaitState{}})   // cleared output
	j8 := pg.seedScheduledNoticeJob(t, merchantB.UUID(), waitMeta(epOne))                                       // other merchant, same endpoint
	j9 := pg.seedJob(t, notice.JobKind, rivertype.JobStateRunning, merchantA.UUID(), waitMeta(epOne))           // running, not scheduled
	j10 := pg.seedJob(t, "openrails.other_job", rivertype.JobStateScheduled, merchantA.UUID(), waitMeta(epOne)) // other kind

	ctx := merchant.WithID(t.Context(), merchantA)

	// Empty / blank endpoints are no-ops without hitting River.
	require.NoError(t, wakeIn(ctx, pg.db))
	require.NoError(t, wakeIn(ctx, pg.db, "", ""))
	require.Zero(t, pg.river.listCalls.Load())

	// Wake only merchantA's epOne jobs (deduplicating duplicate/empty entries).
	require.NoError(t, wakeIn(ctx, pg.db, epOne, "", epOne))
	for _, woken := range []int64{j1, j2} {
		require.Equal(t, rivertype.JobStateAvailable, pg.jobState(t, woken), "job %d should be woken", woken)
	}
	for _, asleep := range []int64{j3, j4, j5, j6, j7, j8, j10} {
		require.Equal(t, rivertype.JobStateScheduled, pg.jobState(t, asleep), "job %d should stay scheduled", asleep)
	}
	require.Equal(t, rivertype.JobStateRunning, pg.jobState(t, j9))
}

// Recovering one issuer's endpoint closes only that endpoint's circuit, clears
// only its notices.endpoint incident item, and wakes only jobs waiting on that
// endpoint, never clearing or poking another issuer's misconfigured/open circuit,
// another merchant's circuit, or non-endpoint snoozed jobs.
func TestRouterRecoveryWakesOnlyRecoveredEndpoint(t *testing.T) {
	pg := newRouterPG(t)
	merchantA := billing.MerchantID(uuid.New())
	merchantB := billing.MerchantID(uuid.New())
	pg.seedMerchant(t, merchantA)
	pg.seedMerchant(t, merchantB)
	const (
		issuerOne = "https://one.example"
		issuerTwo = "https://two.example"
		epOne     = "issuer:" + issuerOne
		epTwo     = "issuer:" + issuerTwo
	)

	oneStatus := http.StatusNoContent
	twoStatus := http.StatusForbidden // misconfigured

	srvOne := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(oneStatus)
		if oneStatus == http.StatusBadRequest {
			_, _ = rw.Write([]byte(`{"error":{"code":"invalid_request","message":"bad payload"}}`))
		}
	}))
	t.Cleanup(srvOne.Close)
	srvTwo := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(twoStatus)
		_, _ = rw.Write([]byte(`{"error":{"code":"forbidden"}}`))
	}))
	t.Cleanup(srvTwo.Close)

	secOne, secTwo, secDef := webhook.NewSecret(), webhook.NewSecret(), webhook.NewSecret()
	cfgA := &billing.NotificationsConfig{
		URL:     "https://default.example/inbox",
		Secrets: billing.NotificationsSecrets{SigningSecret: secDef},
		Issuers: []billing.NotificationsIssuer{
			{Issuer: issuerOne, URL: srvOne.URL + "/inbox", Secrets: billing.NotificationsSecrets{SigningSecret: secOne}},
			{Issuer: issuerTwo, URL: srvTwo.URL + "/inbox", Secrets: billing.NotificationsSecrets{SigningSecret: secTwo}},
		},
	}
	mc := &stubMerchantConfig{byID: map[billing.MerchantID]*billing.NotificationsConfig{merchantA: cfgA}}
	channels := NewChannels(nil, nil, func() db.MerchantConfig { return mc })

	dMap := digests(cfgA)
	dOne, dTwo, dDef := dMap[epOne], dMap[epTwo], dMap["default"]

	due := time.Now().UTC().Add(-time.Minute)
	later := time.Now().UTC().Add(time.Hour)
	pg.setCircuit(t, merchantA.UUID(), epOne, &dOne, due)
	pg.setCircuit(t, merchantA.UUID(), epTwo, &dTwo, due)
	pg.setCircuit(t, merchantA.UUID(), "default", &dDef, later)
	pg.setCircuit(t, merchantB.UUID(), epOne, &dOne, later)

	// Seed an open notices.endpoint incident with items for both epOne and epTwo.
	mctxA := merchant.WithID(t.Context(), merchantA)
	for _, ep := range []string{epOne, epTwo} {
		require.NoError(t, incidents.RaiseOn(mctxA, pg.db, incidents.Incident{
			Type:   incidents.NoticesEndpoint,
			Action: "fix endpoint",
		}, incidents.Item{Key: ep}))
	}

	j11 := pg.seedScheduledNoticeJob(t, merchantA.UUID(), waitMeta(epOne))
	j12 := pg.seedScheduledNoticeJob(t, merchantA.UUID(), waitMeta(epOne))
	j21 := pg.seedScheduledNoticeJob(t, merchantA.UUID(), waitMeta(epTwo))
	j31 := pg.seedScheduledNoticeJob(t, merchantA.UUID(), waitMeta("default"))
	j41 := pg.seedScheduledNoticeJob(t, merchantA.UUID(), map[string]any{"snoozes": 1, "output": WaitState{}})
	j51 := pg.seedScheduledNoticeJob(t, merchantB.UUID(), waitMeta(epOne))

	pub := channels.Publisher(pg.db, merchantA, nil)

	// 1. Misconfigured endpoint (epTwo -> 403) fails and wakes nothing.
	ctxTwo := notice.WithDelivery(mctxA, notice.Delivery{EventID: "ntf_probe_two", Issuer: issuerTwo})
	err := pub.Publish(ctxTwo, []notify.Publication{{RecipientID: uuid.NewString(), ID: "m:event:two", Sequence: 1, Kind: "openrails.receipt", CreatedAt: time.Now()}})
	var epErr *EndpointError
	require.ErrorAs(t, err, &epErr)
	require.True(t, epErr.Misconfigured)
	require.Equal(t, epTwo, epErr.Endpoint)
	require.Zero(t, pg.river.listCalls.Load(), "failed misconfigured probe must not wake jobs")

	// 2. Recovering epOne (204) closes only epOne's circuit, clears only epOne's incident item,
	// and wakes only merchantA's epOne jobs.
	ctxOne := notice.WithDelivery(mctxA, notice.Delivery{EventID: "ntf_probe_one", Issuer: issuerOne})
	require.NoError(t, pub.Publish(ctxOne, []notify.Publication{{RecipientID: uuid.NewString(), ID: "m:event:one", Sequence: 2, Kind: "openrails.receipt", CreatedAt: time.Now()}}))

	require.False(t, pg.hasCircuit(t, merchantA.UUID(), epOne))
	require.True(t, pg.hasCircuit(t, merchantA.UUID(), epTwo))
	require.True(t, pg.hasCircuit(t, merchantA.UUID(), "default"))
	require.True(t, pg.hasCircuit(t, merchantB.UUID(), epOne))
	for _, woken := range []int64{j11, j12} {
		require.Equal(t, rivertype.JobStateAvailable, pg.jobState(t, woken))
	}
	for _, asleep := range []int64{j21, j31, j41, j51} {
		require.Equal(t, rivertype.JobStateScheduled, pg.jobState(t, asleep))
	}

	var openKeys []string
	rows, err := pg.db.DataPool().Query(t.Context(), `
		SELECT key FROM billing.incident_items
		WHERE merchant_id = $1 AND type = $2 AND cleared_at IS NULL
		ORDER BY key
	`, merchantA.UUID(), incidents.NoticesEndpoint)
	require.NoError(t, err)
	for rows.Next() {
		var k string
		require.NoError(t, rows.Scan(&k))
		openKeys = append(openKeys, k)
	}
	rows.Close()
	require.Equal(t, []string{epTwo}, openKeys, "only epOne incident item should be cleared")

	// 3. Subsequent healthy call when no circuit is open does not call wake again.
	callsBefore := pg.river.listCalls.Load()
	require.NoError(t, pub.Publish(ctxOne, []notify.Publication{{RecipientID: uuid.NewString(), ID: "m:event:one2", Sequence: 3, Kind: "openrails.receipt", CreatedAt: time.Now()}}))
	require.Equal(t, callsBefore, pg.river.listCalls.Load(), "healthy call with closed circuit must not call wake")

	// 4. A payload refusal (notify.ErrInvalid) on an open circuit still proves the
	// endpoint is reachable: it closes only that circuit and wakes only its jobs.
	pg.setCircuit(t, merchantA.UUID(), epOne, &dOne, due)
	pg.setJobState(t, j11, rivertype.JobStateScheduled)
	oneStatus = http.StatusBadRequest
	err = pub.Publish(ctxOne, []notify.Publication{{RecipientID: uuid.NewString(), ID: "m:event:bad", Sequence: 4, Kind: "openrails.receipt", CreatedAt: time.Now()}})
	require.ErrorIs(t, err, notify.ErrInvalid)
	require.False(t, pg.hasCircuit(t, merchantA.UUID(), epOne))
	require.Equal(t, rivertype.JobStateAvailable, pg.jobState(t, j11))
	require.True(t, pg.hasCircuit(t, merchantA.UUID(), epTwo))
	require.Equal(t, rivertype.JobStateScheduled, pg.jobState(t, j21))
}

// Reconfigured deletes and wakes only the endpoints whose configuration
// changed or was removed, leaving unchanged circuits, misconfigured endpoints,
// host circuits, non-endpoint snoozed jobs, and other merchants isolated.
func TestReconfiguredWakesOnlyChangedOrRemovedEndpoints(t *testing.T) {
	pg := newRouterPG(t)
	merchantA := billing.MerchantID(uuid.New())
	merchantB := billing.MerchantID(uuid.New())
	pg.seedMerchant(t, merchantA)
	pg.seedMerchant(t, merchantB)
	const (
		epOne   = "issuer:https://one.example"
		epTwo   = "issuer:https://two.example"
		epThree = "issuer:https://three.example"
	)

	secDef, secOneOld, secOneNew, secTwo, secThree := webhook.NewSecret(), webhook.NewSecret(), webhook.NewSecret(), webhook.NewSecret(), webhook.NewSecret()
	oldCfg := &billing.NotificationsConfig{
		URL:     "https://default.example/inbox",
		Secrets: billing.NotificationsSecrets{SigningSecret: secDef},
		Issuers: []billing.NotificationsIssuer{
			{Issuer: "https://one.example", URL: "https://one.example/inbox", Secrets: billing.NotificationsSecrets{SigningSecret: secOneOld}},
			{Issuer: "https://two.example", URL: "https://two.example/inbox", Secrets: billing.NotificationsSecrets{SigningSecret: secTwo}},
			{Issuer: "https://three.example", URL: "https://three.example/inbox", Secrets: billing.NotificationsSecrets{SigningSecret: secThree}},
		},
	}
	newCfg := &billing.NotificationsConfig{
		URL:     "https://default.example/inbox",
		Secrets: billing.NotificationsSecrets{SigningSecret: secDef},
		Issuers: []billing.NotificationsIssuer{
			{Issuer: "https://one.example", URL: "https://one.example/inbox", Secrets: billing.NotificationsSecrets{SigningSecret: secOneNew}},
			{Issuer: "https://three.example", URL: "https://three.example/inbox", Secrets: billing.NotificationsSecrets{SigningSecret: secThree}},
		},
	}

	oldDigests := digests(oldCfg)
	dDef, dOne, dTwo, dThree := oldDigests["default"], oldDigests[epOne], oldDigests[epTwo], oldDigests[epThree]

	later := time.Now().UTC().Add(time.Hour)
	pg.setCircuit(t, merchantA.UUID(), "default", &dDef, later)
	pg.setCircuit(t, merchantA.UUID(), epOne, &dOne, later)
	pg.setCircuit(t, merchantA.UUID(), epTwo, &dTwo, later)
	pg.setCircuit(t, merchantA.UUID(), epThree, &dThree, later)
	pg.setCircuit(t, merchantA.UUID(), HostEndpoint, nil, later)
	pg.setCircuit(t, merchantB.UUID(), epOne, &dOne, later)

	jDef := pg.seedScheduledNoticeJob(t, merchantA.UUID(), waitMeta("default"))
	jOne := pg.seedScheduledNoticeJob(t, merchantA.UUID(), waitMeta(epOne))
	jTwo := pg.seedScheduledNoticeJob(t, merchantA.UUID(), waitMeta(epTwo))
	jThree := pg.seedScheduledNoticeJob(t, merchantA.UUID(), waitMeta(epThree))
	jHost := pg.seedScheduledNoticeJob(t, merchantA.UUID(), waitMeta(HostEndpoint))
	jNoOut := pg.seedScheduledNoticeJob(t, merchantA.UUID(), map[string]any{"snoozes": 2})
	jOtherM := pg.seedScheduledNoticeJob(t, merchantB.UUID(), waitMeta(epOne))

	ctxA := merchant.WithID(t.Context(), merchantA)

	// Unchanged config does nothing.
	require.NoError(t, Reconfigured(ctxA, pg.db, oldCfg))
	require.Zero(t, pg.river.listCalls.Load())

	// Reconfigured with epOne rotated and epTwo removed.
	require.NoError(t, Reconfigured(ctxA, pg.db, newCfg))
	require.False(t, pg.hasCircuit(t, merchantA.UUID(), epOne))
	require.False(t, pg.hasCircuit(t, merchantA.UUID(), epTwo))
	for _, kept := range []string{"default", epThree, HostEndpoint} {
		require.True(t, pg.hasCircuit(t, merchantA.UUID(), kept), "unchanged/host circuit %q should stay open", kept)
	}
	require.True(t, pg.hasCircuit(t, merchantB.UUID(), epOne))
	for _, woken := range []int64{jOne, jTwo} {
		require.Equal(t, rivertype.JobStateAvailable, pg.jobState(t, woken))
	}
	for _, asleep := range []int64{jDef, jThree, jHost, jNoOut, jOtherM} {
		require.Equal(t, rivertype.JobStateScheduled, pg.jobState(t, asleep))
	}

	// Without a River producer, Reconfigured returns nil without error and leaves circuits open.
	pg.setCircuit(t, merchantA.UUID(), epOne, &dOne, later)
	require.NoError(t, Reconfigured(ctxA, pg.dbNoRiver, newCfg))
	require.True(t, pg.hasCircuit(t, merchantA.UUID(), epOne))
}

// Concurrent recoveries across independent merchants and endpoints stay
// race-free and strictly isolated under -race.
func TestRouterConcurrentRecoveryIsRaceFreeAndIsolated(t *testing.T) {
	pg := newRouterPG(t)
	const workers = 6
	merchants := make([]billing.MerchantID, workers)
	cfgByMerchant := make(map[billing.MerchantID]*billing.NotificationsConfig, workers)
	goodJobs := make([]int64, workers)
	badJobs := make([]int64, workers)

	okSrv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		rw.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(okSrv.Close)
	badSrv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		rw.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(badSrv.Close)

	due := time.Now().UTC().Add(-time.Minute)
	for i := range workers {
		mid := billing.MerchantID(uuid.New())
		merchants[i] = mid
		pg.seedMerchant(t, mid)
		issuerGood := fmt.Sprintf("https://good-%d.example", i)
		issuerBad := fmt.Sprintf("https://bad-%d.example", i)
		cfg := &billing.NotificationsConfig{
			Issuers: []billing.NotificationsIssuer{
				{Issuer: issuerGood, URL: okSrv.URL + "/inbox", Secrets: billing.NotificationsSecrets{SigningSecret: webhook.NewSecret()}},
				{Issuer: issuerBad, URL: badSrv.URL + "/inbox", Secrets: billing.NotificationsSecrets{SigningSecret: webhook.NewSecret()}},
			},
		}
		cfgByMerchant[mid] = cfg
		dig := digests(cfg)
		dGood, dBad := dig["issuer:"+issuerGood], dig["issuer:"+issuerBad]
		pg.setCircuit(t, mid.UUID(), "issuer:"+issuerGood, &dGood, due)
		pg.setCircuit(t, mid.UUID(), "issuer:"+issuerBad, &dBad, due)

		goodJobs[i] = pg.seedScheduledNoticeJob(t, mid.UUID(), waitMeta("issuer:"+issuerGood))
		badJobs[i] = pg.seedScheduledNoticeJob(t, mid.UUID(), waitMeta("issuer:"+issuerBad))
	}

	mc := &stubMerchantConfig{byID: cfgByMerchant}
	channels := NewChannels(nil, nil, func() db.MerchantConfig { return mc })

	var wg sync.WaitGroup
	errs := make(chan error, workers*2)
	for i := range workers {
		mid := merchants[i]
		issuerGood := fmt.Sprintf("https://good-%d.example", i)
		issuerBad := fmt.Sprintf("https://bad-%d.example", i)
		pub := channels.Publisher(pg.db, mid, nil)

		wg.Add(2)
		go func(idx int) {
			defer wg.Done()
			ctx := notice.WithDelivery(merchant.WithID(t.Context(), mid), notice.Delivery{
				EventID: fmt.Sprintf("ntf_good_%d", idx),
				Issuer:  issuerGood,
			})
			if err := pub.Publish(ctx, []notify.Publication{{RecipientID: uuid.NewString(), ID: fmt.Sprintf("m:good:%d", idx), Sequence: 1, Kind: "openrails.receipt", CreatedAt: time.Now()}}); err != nil {
				errs <- fmt.Errorf("good %d: %w", idx, err)
			}
		}(i)
		go func(idx int) {
			defer wg.Done()
			ctx := notice.WithDelivery(merchant.WithID(t.Context(), mid), notice.Delivery{
				EventID: fmt.Sprintf("ntf_bad_%d", idx),
				Issuer:  issuerBad,
			})
			err := pub.Publish(ctx, []notify.Publication{{RecipientID: uuid.NewString(), ID: fmt.Sprintf("m:bad:%d", idx), Sequence: 1, Kind: "openrails.receipt", CreatedAt: time.Now()}})
			var epErr *EndpointError
			if !errors.As(err, &epErr) || !epErr.Misconfigured {
				errs <- fmt.Errorf("bad %d: expected misconfigured EndpointError, got %v", idx, err)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	for i, mid := range merchants {
		epGood := fmt.Sprintf("issuer:https://good-%d.example", i)
		epBad := fmt.Sprintf("issuer:https://bad-%d.example", i)
		require.False(t, pg.hasCircuit(t, mid.UUID(), epGood), "merchant %d good circuit should be closed", i)
		require.True(t, pg.hasCircuit(t, mid.UUID(), epBad), "merchant %d bad circuit should remain open", i)
		require.Equal(t, rivertype.JobStateAvailable, pg.jobState(t, goodJobs[i]))
		require.Equal(t, rivertype.JobStateScheduled, pg.jobState(t, badJobs[i]))
	}
}
