//go:build integration

package simulation_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jonboulle/clockwork"
	"github.com/open-rails/authkit/auth"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	openrailshttp "github.com/open-rails/openrails/adapters/http"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db/gen"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/invariants"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/reconcile"
	riverjobs "github.com/open-rails/openrails/internal/river"
)

const (
	simIssuer        = "https://auth.sim.test"
	simGatewayID     = "sim-gateway-90d"
	simWebhookSecret = "sim-nmi-webhook-secret"
	simQueueBilling  = "billing"
)

func boolPtr(v bool) *bool    { return &v }
func strPtr(v string) *string { return &v }
func intPtr(v int) *int       { return &v }

// simAuth is a vendor-neutral auth.Authenticator mapping Bearer tokens to synthetic customer identities.
type simAuth struct {
	mu     sync.RWMutex
	tokens map[string]auth.Identity
}

type simVerified struct{ id auth.Identity }

func (v simVerified) Identity() auth.Identity                               { return v.id }
func (v simVerified) Can(context.Context, auth.Scope, string) (bool, error) { return false, nil }
func (v simVerified) CheckRecentSignIn(context.Context) error               { return nil }

func newSimAuth() *simAuth { return &simAuth{tokens: map[string]auth.Identity{}} }

func (a *simAuth) registerCustomer(id billing.CustomerID, email string) string {
	tok := "tok-" + id.UUID().String()
	sub := id.UUID().String()
	a.mu.Lock()
	a.tokens[tok] = auth.Identity{
		Issuer:        simIssuer,
		Subject:       sub,
		SubjectKind:   auth.SubjectUser,
		Invoker:       auth.Invoker{Issuer: simIssuer, ID: sub},
		Credential:    auth.Credential{Kind: auth.CredentialSession, ID: "sess-" + sub},
		Email:         email,
		EmailVerified: true,
	}
	a.mu.Unlock()
	return tok
}

func (a *simAuth) Authenticate(r *http.Request) (auth.Verified, error) {
	tok, ok := strings.CutPrefix(strings.TrimSpace(r.Header.Get("Authorization")), "Bearer ")
	if !ok || tok == "" {
		return nil, auth.ErrUnauthenticated
	}
	a.mu.RLock()
	id, exists := a.tokens[tok]
	a.mu.RUnlock()
	if !exists {
		return nil, auth.ErrUnauthenticated
	}
	return simVerified{id: id}, nil
}

type loopbackTransport struct {
	target *url.URL
	base   http.RoundTripper
}

func (l loopbackTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	cp := r.Clone(r.Context())
	cp.URL.Scheme, cp.URL.Host, cp.Host = l.target.Scheme, l.target.Host, l.target.Host
	return l.base.RoundTrip(cp)
}

func fixedFXTransport(t *testing.T) http.RoundTripper {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		base := strings.TrimSuffix(r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:], ".json")
		rates := map[string]float64{}
		for _, c := range catalog.Currencies() {
			rates[strings.ToLower(string(c.Code))] = 1
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"date": "2026-10-01", base: rates})
	}))
	t.Cleanup(srv.Close)
	target, err := url.Parse(srv.URL)
	require.NoError(t, err)
	wire := http.DefaultTransport.(*http.Transport).Clone()
	t.Cleanup(wire.CloseIdleConnections)
	return loopbackTransport{target: target, base: wire}
}

type registeredJob struct {
	KindName string `json:"-"`
}

func (j registeredJob) Kind() string { return j.KindName }

type cohortKind string

const (
	cohortHealthy23       cohortKind = "healthy_23"
	cohortLegacy19        cohortKind = "legacy_19"
	cohortAnnual199       cohortKind = "annual_199"
	cohortACUExpired      cohortKind = "acu_expired"
	cohortNoACUExpired    cohortKind = "no_acu_expired"
	cohortResumedBacklog  cohortKind = "resumed_backlog"
	cohortLegacyPaused    cohortKind = "legacy_paused"
	cohortLegacyDuplicate cohortKind = "legacy_duplicate"
	cohortCancelAtPeriod  cohortKind = "cancel_at_period_end"
	cohortNewSignupEngine cohortKind = "new_signup_engine"
)

type simMember struct {
	Cohort          cohortKind
	CustomerID      billing.CustomerID
	Token           string
	Email           string
	VaultID         string
	ScheduleID      string
	SubID           billing.SubscriptionID
	LoserVaultID    string
	LoserScheduleID string
	LoserSubID      billing.SubscriptionID
	// Behavioral script flags.
	UpdateCardOnAwaiting bool
	CardUpdated          bool
	ClearSoftDeclineDay  int
	VoluntaryCanceled    bool
	VoluntaryResumed     bool
	Refunded             bool
	ChargedBack          bool
	HardDeclined         bool
	AnnualSoftDecline    bool
	CutoffResumed        bool
	ProtectHealthySched  bool
}

type simStats struct {
	DaysSimulated          int
	SeededCustomers        int
	SeededNMISchedules     int
	NewSignups             int
	ScheduledApprovals     int
	ScheduledSoftDeclines  int
	ScheduledHardDeclines  int
	ACUExpiredApprovals    int
	DunningRecoveries      int
	ManualRebillsSucceeded int
	PausedThenResumed      int
	PausedThenEnded        int
	VoluntaryCancels       int
	VoluntaryResumes       int
	CancelPeriodEndEnded   int
	DuplicateAttempts      int
	DuplicateRefused       int
	CutoffRetriesAttempted int
	CutoffRetriesRefused   int
	RefundsIssued          int
	ChargebacksDelivered   int
	Outage503Hits          int
	VisibilityLagChecks    int
	DailyAuditsPassed      int
}

type simHarness struct {
	t          *testing.T
	pool       *pgxpool.Pool
	ch         driver.Conn
	schema     string
	clock      *clockwork.FakeClock
	nmi        *nmimock.Mock
	engine     *embedded.Engine
	client     *openrails.Client
	mid        billing.MerchantID
	pspID      billing.PSPID
	fleet      *river.Client[pgx.Tx]
	riverClock rivertype.TimeGenerator
	auth       *simAuth
	apiServer  *httptest.Server
	productID  billing.ProductID
	priceNMI23 billing.PriceID
	priceNMI19 billing.PriceID
	priceNMIAn billing.PriceID
	priceEng23 billing.PriceID
	rng        *rand.Rand
	members    []*simMember
	byCustomer map[uuid.UUID]*simMember
	bySchedule map[string]*simMember
	byVault    map[string]uuid.UUID
	stats      simStats
}

func newSimHarness(t *testing.T, t0 time.Time) *simHarness {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}

	pc, err := pgxpool.ParseConfig(dsn)
	require.NoError(t, err)
	pc.MaxConns = 16
	pc.AfterConnect = func(_ context.Context, conn *pgx.Conn) error {
		conn.TypeMap().RegisterType(&pgtype.Type{
			Name:  "timestamptz",
			OID:   pgtype.TimestamptzOID,
			Codec: &pgtype.TimestamptzCodec{ScanLocation: time.UTC},
		})
		return nil
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), pc)
	require.NoError(t, err)
	require.NoError(t, pool.Ping(t.Context()))

	schema := "sim90_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:24]
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+", "+pgx.Identifier{schema + "_river"}.Sanitize()+" CASCADE")
		pool.Close()
	})

	var chConn driver.Conn
	if chAddr := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_CLICKHOUSE_ADDR")); chAddr != "" {
		chConn, err = clickhouse.Open(&clickhouse.Options{Addr: []string{chAddr}})
		require.NoError(t, err)
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_ = chConn.Exec(ctx, "DROP DATABASE IF EXISTS `"+schema+"` SYNC")
			_ = chConn.Close()
		})
	}

	clk := clockwork.NewFakeClockAt(t0)
	nmi := nmimock.NewUnstarted(nmimock.Options{
		Clock:                       clk.Now,
		AdvanceNextBillingOnDecline: boolPtr(true),
		RollNextBillingWhenPaused:   true,
		EnforceCardExpiry:           true,
		VisibilityLag:               6 * time.Hour,
	})
	nmiSrv := httptest.NewServer(nmi)
	t.Cleanup(nmiSrv.Close)
	nmiURL, err := url.Parse(nmiSrv.URL)
	require.NoError(t, err)
	nmiWire := http.DefaultTransport.(*http.Transport).Clone()
	t.Cleanup(nmiWire.CloseIdleConnections)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := embedded.Config{
		Database:       billing.DatabaseConfig{Schema: schema},
		ClickHouse:     billing.ClickHouseConfig{Database: schema},
		TrustedProxies: []string{"127.0.0.1/32"},
		Merchants: []billing.MerchantDeclaration{
			{
				Issuer: simIssuer,
				MerchantDocument: billing.MerchantDocument{
					Slug:        "sim-merchant",
					DisplayName: "Sim Merchant",
					Environment: billing.MerchantEnvironmentTest,
					PSPs: billing.PSPs{
						"nmi": billing.NMIPSP{
							GatewayID:            simGatewayID,
							Environment:          billing.EnvironmentTest,
							SecurityKey:          "sim-nmi-security-key",
							WebhookSigningSecret: simWebhookSecret,
							TokenizationKey:      "sim-nmi-collect-key",
						}.PSPConfig(),
					},
				},
			},
		},
	}
	deps := embedded.Deps{
		Postgres:     pool,
		ClickHouse:   chConn,
		Clock:        clk,
		Logger:       logger,
		FXTransport:  fixedFXTransport(t),
		NMITransport: loopbackTransport{target: nmiURL, base: nmiWire},
	}

	eng, err := embedded.New(t.Context(), cfg, deps)
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = eng.Close(ctx)
	})

	mid, err := eng.DeclaredMerchant("sim-merchant:test")
	require.NoError(t, err)
	client, err := eng.Merchant(mid)
	require.NoError(t, err)

	// Allow catalog edits via client API and keep writes=readonly during Phase 0 import.
	setMerchantControl(t, pool, eng, schema, mid, "catalog_source", "dashboard")
	setMerchantControl(t, pool, eng, schema, mid, "writes", "readonly")

	authStub := newSimAuth()
	mux := http.NewServeMux()
	require.NoError(t, openrailshttp.Mount(mux, eng, embedded.Routes{Auth: authStub}))
	apiSrv := httptest.NewServer(mux)
	t.Cleanup(apiSrv.Close)

	// Bind a quiet River fleet (no periodic jobs racing the virtual clock).
	// Started after Phase 0 settleImport (matching critical/ harness) so direct
	// settleImport calls never race live PSPReadsWorker goroutines.
	rt := internalengine.Graph(eng).Runtime
	var rClock rivertype.TimeGenerator
	require.NoError(t, rt.InitRiverWith(t.Context(), func(c *river.Config) {
		if c.Queues == nil {
			c.Queues = map[string]river.QueueConfig{}
		}
		c.Queues[simQueueBilling] = river.QueueConfig{MaxWorkers: 8}
		c.FetchCooldown = 20 * time.Millisecond
		c.FetchPollInterval = 25 * time.Millisecond
		rClock = c.Test.Time
	}))
	fleet := rt.Fleet()
	require.NotNil(t, fleet)
	fleet.PeriodicJobs().Clear()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = fleet.StopAndCancel(ctx)
	})

	// Look up the NMI PSP ID.
	var pspUUID uuid.UUID
	require.NoError(t, pool.QueryRow(t.Context(),
		"SELECT id FROM "+pgx.Identifier{schema, "psps"}.Sanitize()+" WHERE merchant_id = $1 AND key = 'nmi'",
		mid.UUID()).Scan(&pspUUID))

	h := &simHarness{
		t:          t,
		pool:       pool,
		ch:         chConn,
		schema:     schema,
		clock:      clk,
		nmi:        nmi,
		engine:     eng,
		client:     client,
		mid:        mid,
		pspID:      billing.PSPID(pspUUID),
		fleet:      fleet,
		riverClock: rClock,
		auth:       authStub,
		apiServer:  apiSrv,
		rng:        rand.New(rand.NewPCG(20261001, 1759)),
		byCustomer: map[uuid.UUID]*simMember{},
		bySchedule: map[string]*simMember{},
		byVault:    map[string]uuid.UUID{},
	}
	h.setupCatalog()
	return h
}

func setMerchantControl(t *testing.T, pool *pgxpool.Pool, eng *embedded.Engine, schema string, mid billing.MerchantID, column string, value any) {
	t.Helper()
	table := pgx.Identifier{schema, "merchants"}.Sanitize()
	tag, err := pool.Exec(t.Context(), "UPDATE "+table+" SET "+column+" = $2 WHERE id = $1", mid.UUID(), value)
	require.NoError(t, err)
	require.EqualValues(t, 1, tag.RowsAffected())

	var lifted []string
	switch {
	case column == "writes" && value == "limited":
		lifted = []string{incidents.ControlReadonly}
	case column == "writes" && value == "full":
		lifted = []string{incidents.ControlReadonly, incidents.ControlLimited}
	case column == "destructive_armed" && value == true:
		lifted = []string{incidents.ControlDisarmed}
	default:
		return
	}
	rt := internalengine.Graph(eng).Runtime
	require.NoError(t, rt.DB.MerchantTx(merchant.WithID(t.Context(), mid), func(ctx context.Context, tx pgx.Tx) error {
		q := rt.DB.NewWithPgxTx(tx).Gen(ctx)
		for _, control := range lifted {
			if _, err := incidents.Resolve(ctx, q, mid.UUID(), incidents.HoldControls, nil, control); err != nil {
				return err
			}
			if control == incidents.ControlReadonly {
				if err := controls.WakeNotices(ctx, q, mid.UUID()); err != nil {
					return err
				}
			}
		}
		return nil
	}))
}

func (h *simHarness) createProviderPrice(params billing.CreateProviderPriceParams) *billing.Price {
	h.t.Helper()
	var out billing.Price
	err := internalengine.Send(h.t.Context(), h.client, "POST /v1/provider-prices", nil, "", params, &out)
	require.NoError(h.t, err)
	return &out
}

func (h *simHarness) setupCatalog() {
	h.t.Helper()
	ctx := h.t.Context()

	// Seed NMI plans at nmimock before creating mirrored provider prices.
	h.nmi.AddPlan(nmimock.Plan{ID: "plan-monthly-23", Name: "Pro Monthly 23", Amount: "23.00", Months: 1})
	h.nmi.AddPlan(nmimock.Plan{ID: "plan-monthly-19", Name: "Pro Monthly Legacy 19", Amount: "19.00", Months: 1})
	h.nmi.AddPlan(nmimock.Plan{ID: "plan-annual-199", Name: "Pro Annual 199", Amount: "199.00", Months: 12})

	prod, err := h.client.Catalog().CreateProduct(ctx, billing.CreateProductParams{
		Key:          "pro",
		DisplayName:  "Pro Membership",
		TierGroup:    strPtr("membership"),
		TierRank:     1,
		Entitlements: []string{"pro:access"},
	})
	require.NoError(h.t, err)
	h.productID = prod.ID

	p23 := h.createProviderPrice(billing.CreateProviderPriceParams{
		ProductID: prod.ID,
		Key:       "nmi-monthly-23",
		PSP:       "nmi",
		PlanID:    "plan-monthly-23",
		Currency:  "USD",
	})
	h.priceNMI23 = p23.ID

	p19 := h.createProviderPrice(billing.CreateProviderPriceParams{
		ProductID: prod.ID,
		Key:       "nmi-monthly-19",
		PSP:       "nmi",
		PlanID:    "plan-monthly-19",
		Currency:  "USD",
	})
	h.priceNMI19 = p19.ID

	pAnn := h.createProviderPrice(billing.CreateProviderPriceParams{
		ProductID: prod.ID,
		Key:       "nmi-annual-199",
		PSP:       "nmi",
		PlanID:    "plan-annual-199",
		Currency:  "USD",
	})
	h.priceNMIAn = pAnn.ID

	pEng, err := h.client.Catalog().CreatePrice(ctx, billing.CreatePriceParams{
		ProductID: prod.ID,
		Key:       "pro-monthly-23",
		Currency:  "USD",
		Kind:      catalog.PriceKind("fixed"),
		FixedPriceTerms: &billing.FixedPriceTerms{
			UnitAmount:            catalog.Decimal("23.00"),
			BillingIntervalMonths: intPtr(1),
		},
	})
	require.NoError(h.t, err)
	h.priceEng23 = pEng.ID
}

func (h *simHarness) httpJSON(method, path, bearer string, body any, headers map[string]string) (int, []byte) {
	h.t.Helper()
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		require.NoError(h.t, err)
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(h.t.Context(), method, h.apiServer.URL+path, rdr)
	require.NoError(h.t, err)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
		// Give each synthetic customer+day a deterministic RFC 5737 TEST-NET client IP
		// so 90 virtual days compressed into ~3 wall minutes never trip the per-IP rate limiter.
		sum := sha256.Sum256([]byte(bearer + "|" + h.clock.Now().Format(time.DateOnly)))
		req.Header.Set("X-Forwarded-For", fmt.Sprintf("198.51.%d.%d", 100+(int(sum[0])%100), 1+(int(sum[1])%250)))
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := h.apiServer.Client().Do(req)
	require.NoError(h.t, err)
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	require.NoError(h.t, err)
	return res.StatusCode, raw
}

func (h *simHarness) verifier() *reconcile.Verifier {
	rt := internalengine.Graph(h.engine).Runtime
	if rt.Verifier != nil {
		return rt.Verifier
	}
	return &reconcile.Verifier{
		DB:          rt.DB,
		Clock:       h.clock,
		DeferDelete: rt.DeferredDeletes,
		Disputes:    rt.Disputes,
		Log:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		Builder:     rt.PullClients(),
	}
}

func (h *simHarness) jobWaits(job *rivertype.JobRow) bool {
	switch job.State {
	case rivertype.JobStateScheduled, rivertype.JobStateRetryable:
		return true
	case rivertype.JobStateAvailable:
		now := time.Now()
		if h.riverClock != nil {
			now = h.riverClock.Now()
		}
		return job.ScheduledAt.After(now)
	}
	return false
}

func (h *simHarness) wakeJobs(kinds ...string) {
	h.t.Helper()
	params := river.NewJobListParams().
		States(rivertype.JobStateScheduled, rivertype.JobStateRetryable, rivertype.JobStateAvailable).
		First(500)
	if len(kinds) > 0 {
		params = params.Kinds(kinds...)
	}
	res, err := h.fleet.JobList(h.t.Context(), params)
	require.NoError(h.t, err)
	for _, job := range res.Jobs {
		if h.jobWaits(job) {
			_, _ = h.fleet.JobRetry(h.t.Context(), job.ID)
		}
	}
}

func (h *simHarness) waitIdle(timeout time.Duration, kinds ...string) {
	h.t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		params := river.NewJobListParams().
			States(rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning, rivertype.JobStateScheduled, rivertype.JobStateRetryable).
			First(500)
		if len(kinds) > 0 {
			params = params.Kinds(kinds...)
		}
		res, err := h.fleet.JobList(h.t.Context(), params)
		require.NoError(h.t, err)

		active := 0
		for _, job := range res.Jobs {
			switch job.State {
			case rivertype.JobStateRunning, rivertype.JobStatePending:
				active++
			case rivertype.JobStateAvailable:
				if !h.jobWaits(job) {
					active++
				}
			}
		}
		if active == 0 {
			return
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("timed out waiting for River jobs %v to settle; %d still active", kinds, active)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func (h *simHarness) runBillingPass() {
	h.t.Helper()
	events, unsub := h.fleet.Subscribe(river.EventKindJobCompleted, river.EventKindJobFailed)
	defer unsub()

	ins, err := h.fleet.Insert(h.t.Context(), registeredJob{KindName: riverjobs.KindBillingPass}, &river.InsertOpts{Queue: simQueueBilling})
	require.NoError(h.t, err)
	targetID := ins.Job.ID

	timer := time.NewTimer(60 * time.Second)
	defer timer.Stop()
	for {
		select {
		case ev := <-events:
			if ev != nil && ev.Job.ID == targetID {
				require.Equal(h.t, river.EventKindJobCompleted, ev.Kind, "billing_pass failed: %+v", ev.Job.Errors)
				goto donePass
			}
		case <-timer.C:
			h.t.Fatalf("billing_pass job %d did not complete in 60s", targetID)
		}
	}
donePass:
	// Drain due merchant work and provider operations spawned by the pass.
	h.drainWork()
}

func (h *simHarness) dueActionIDs() map[string]bool {
	h.t.Helper()
	rows, err := h.pool.Query(h.t.Context(),
		`SELECT id::text FROM `+pgx.Identifier{h.schema, "actions"}.Sanitize()+`
		 WHERE merchant_id = $1
		   AND status IN ('pending', 'failed_retryable')
		   AND blocked_by IS NULL
		   AND next_attempt_at <= $2`,
		h.mid.UUID(), h.clock.Now())
	require.NoError(h.t, err)
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		require.NoError(h.t, rows.Scan(&id))
		out[id] = true
	}
	require.NoError(h.t, rows.Err())
	return out
}

func (h *simHarness) wakeDueProviderOperations(due map[string]bool) {
	h.t.Helper()
	if len(due) == 0 {
		return
	}
	res, err := h.fleet.JobList(h.t.Context(), river.NewJobListParams().
		Kinds(jobargs.KindProviderOperation).
		States(rivertype.JobStateScheduled, rivertype.JobStateRetryable, rivertype.JobStateAvailable).
		First(500))
	require.NoError(h.t, err)
	for _, job := range res.Jobs {
		if !h.jobWaits(job) {
			continue
		}
		var args struct {
			IntentID string `json:"intent_id"`
		}
		if json.Unmarshal(job.EncodedArgs, &args) == nil && due[args.IntentID] {
			_, _ = h.fleet.JobRetry(h.t.Context(), job.ID)
		}
	}
}

func (h *simHarness) hasDuePSPReads() bool {
	h.t.Helper()
	var n int
	require.NoError(h.t, h.pool.QueryRow(h.t.Context(),
		`SELECT count(*) FROM `+pgx.Identifier{h.schema, "psp_reads"}.Sanitize()+`
		 WHERE merchant_id = $1 AND due_at <= $2`,
		h.mid.UUID(), h.clock.Now()).Scan(&n))
	return n > 0
}

func (h *simHarness) drainWork() {
	h.t.Helper()
	// Wake and settle merchant_due, due provider_operation, due psp_reads, psp_catch_up, customer_converge, etc.
	workKinds := []string{
		"openrails.merchant_due",
		jobargs.KindProviderOperation,
		"openrails.psp_reads",
		reconcile.KindPSPCatchUp,
		jobargs.KindCustomerConverge,
		"openrails.subscription_converge",
	}
	for range 6 {
		due := h.dueActionIDs()
		wakeKinds := []string{"openrails.merchant_due", reconcile.KindPSPCatchUp, jobargs.KindCustomerConverge}
		if h.hasDuePSPReads() {
			wakeKinds = append(wakeKinds, "openrails.psp_reads")
		}
		h.wakeJobs(wakeKinds...)
		h.wakeDueProviderOperations(due)
		h.waitIdle(45*time.Second, workKinds...)

		if len(h.dueActionIDs()) == 0 {
			break
		}
	}
	h.waitIdle(30*time.Second, jobargs.KindCustomerConverge)
}

func (h *simHarness) drainReads() {
	h.t.Helper()
	v := h.verifier()
	for range 60 {
		wait, err := v.ReadQueued(h.t.Context(), h.mid, h.pspID.UUID())
		require.NoError(h.t, err)
		if wait == nil {
			return
		}
		if *wait > 0 {
			var dueNow int
			err := h.pool.QueryRow(h.t.Context(),
				`SELECT count(*) FROM `+pgx.Identifier{h.schema, "psp_reads"}.Sanitize()+`
				 WHERE merchant_id = $1 AND psp_id = $2 AND due_at <= $3`,
				h.mid.UUID(), h.pspID.UUID(), h.clock.Now()).Scan(&dueNow)
			require.NoError(h.t, err)
			if dueNow == 0 {
				return
			}
			time.Sleep(min(*wait, 250*time.Millisecond))
		}
	}
	h.t.Fatalf("PSP reads still have rows due after 60 runs")
}

func (h *simHarness) seedAndImportCohort(t0 time.Time) {
	h.t.Helper()
	ctx := h.t.Context()

	// Disable visibility lag during pre-T0 historical seeding so all historical
	// sales before T0 are visible at import time; re-enable right after import.
	h.nmi.SetVisibilityLag(0)

	book := billing.DeclaredBilling{
		AsOf:       t0,
		DefaultPSP: billing.PSPRef{Key: "nmi"},
	}

	var seq int
	nextMember := func(cohort cohortKind, tag string) *simMember {
		seq++
		cid := billing.CustomerID(uuid.New())
		email := fmt.Sprintf("sim-%03d-%s@example.invalid", seq, tag)
		tok := h.auth.registerCustomer(cid, email)
		m := &simMember{
			Cohort:     cohort,
			CustomerID: cid,
			Token:      tok,
			Email:      email,
		}
		h.members = append(h.members, m)
		h.byCustomer[cid.UUID()] = m
		book.Customers = append(book.Customers, billing.DeclaredCustomer{
			Customer: cid,
		})
		return m
	}

	addNMIActive := func(m *simMember, priceID billing.PriceID, planID, amount string, months int, card nmimock.Card, acu bool, nextBill time.Time, priorCycles int, includePM bool, orderTag string) string {
		vID := fmt.Sprintf("v-%s-%03d", orderTag, seq)
		bID := fmt.Sprintf("b-%s-%03d", orderTag, seq)
		created := nextBill.AddDate(0, -months*priorCycles, 0)
		h.nmi.PutVault(nmimock.Vault{
			ID:             vID,
			BillingID:      bID,
			Card:           card,
			AccountUpdater: acu,
			Email:          m.Email,
			Created:        created,
		})
		h.byVault[vID] = m.CustomerID.UUID()
		schedID := h.nmi.AddSchedule(nmimock.Schedule{
			Vault:          vID,
			Plan:           planID,
			Amount:         amount,
			Months:         months,
			CalendarAnchor: nextBill,
			NextBilling:    nextBill,
			Created:        created,
			Order:          fmt.Sprintf("ord-%s-%03d", orderTag, seq),
		})
		for k := priorCycles; k >= 1; k-- {
			saleAt := nextBill.AddDate(0, -months*k, 0)
			sale := h.nmi.AddScheduleSale(schedID, saleAt)
			h.nmi.Settle(sale.TransactionID)
		}
		if includePM {
			book.PaymentMethods = append(book.PaymentMethods, billing.DeclaredPaymentMethod{
				SourceID:        fmt.Sprintf("pm-%s-%03d", orderTag, seq),
				Customer:        m.CustomerID,
				Rail:            billing.RailNMI,
				RailCustomerRef: vID,
				RailMethodRef:   bID,
			})
		}
		book.Subscriptions = append(book.Subscriptions, billing.DeclaredSubscription{
			SourceID:           fmt.Sprintf("sub-%s-%03d", orderTag, seq),
			Customer:           m.CustomerID,
			Price:              priceID,
			Rail:               billing.RailNMI,
			RailSubscriptionID: schedID,
			StartedAt:          &created,
		})
		h.bySchedule[schedID] = m
		h.stats.SeededNMISchedules++
		return schedID
	}

	// 1a. Healthy monthly $23 active NMI subs (45 customers spread across billing days 1..28).
	for i := range 45 {
		m := nextMember(cohortHealthy23, "h23")
		dayOffset := (i % 28) + 1
		nextBill := time.Date(t0.Year(), t0.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, dayOffset)
		if !nextBill.After(t0) {
			nextBill = nextBill.AddDate(0, 1, 0)
		}
		card := nmimock.Card{Brand: "visa", Last4: fmt.Sprintf("%04d", 4000+i), Exp: "1230"}
		m.ScheduleID = addNMIActive(m, h.priceNMI23, "plan-monthly-23", "23.00", 1, card, false, nextBill, 2, true, "h23")
		m.VaultID = h.nmi.Schedule(m.ScheduleID).Vault
		m.ProtectHealthySched = true
	}

	// 1b. Legacy archived $19 monthly active NMI subs (10 customers).
	for i := range 10 {
		m := nextMember(cohortLegacy19, "leg19")
		nextBill := time.Date(t0.Year(), t0.Month(), 2+(i*2), 0, 0, 0, 0, time.UTC)
		card := nmimock.Card{Brand: "mastercard", Last4: fmt.Sprintf("%04d", 5100+i), Exp: "0829"}
		m.ScheduleID = addNMIActive(m, h.priceNMI19, "plan-monthly-19", "19.00", 1, card, false, nextBill, 2, true, "leg19")
		m.VaultID = h.nmi.Schedule(m.ScheduleID).Vault
		m.ProtectHealthySched = true
	}

	// 2. Annual (12-month) active NMI subs (4 customers).
	// Two renew during the 90d simulation (one suffers a soft NSF decline -> verifies A2!),
	// two renew in 2027 (outside the 90d window).
	annualDates := []time.Time{
		time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC), // soft decline on Oct 20, clears Oct 23 (A2!)
		time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC), // approves cleanly on Nov 10
		time.Date(2027, 3, 15, 0, 0, 0, 0, time.UTC),  // active beyond 90d
		time.Date(2027, 6, 1, 0, 0, 0, 0, time.UTC),   // active beyond 90d
	}
	for i, nb := range annualDates {
		m := nextMember(cohortAnnual199, "ann")
		card := nmimock.Card{Brand: "visa", Last4: fmt.Sprintf("%04d", 6200+i), Exp: "1231"}
		if i == 0 {
			m.AnnualSoftDecline = true
		}
		m.ScheduleID = addNMIActive(m, h.priceNMIAn, "plan-annual-199", "199.00", 12, card, false, nb, 1, true, "ann")
		m.VaultID = h.nmi.Schedule(m.ScheduleID).Vault
		m.ProtectHealthySched = true
	}

	// 3. Expiring cards WITH AccountUpdater: true (8 customers with Exp = "0926" < Oct 2026).
	for i := range 8 {
		m := nextMember(cohortACUExpired, "acu")
		nextBill := time.Date(2026, 10, 3+(i*3), 0, 0, 0, 0, time.UTC)
		card := nmimock.Card{Brand: "visa", Last4: fmt.Sprintf("%04d", 7100+i), Exp: "0926"}
		m.ScheduleID = addNMIActive(m, h.priceNMI23, "plan-monthly-23", "23.00", 1, card, true, nextBill, 2, true, "acu")
		m.VaultID = h.nmi.Schedule(m.ScheduleID).Vault
		m.ProtectHealthySched = true
	}

	// 4. Expiring cards WITHOUT AccountUpdater (6 customers with Exp = "0926" < Oct 2026).
	// Half update card within 10 days -> resume & recover; half don't -> dunning expires -> ended & NMI schedule deleted!
	for i := range 6 {
		m := nextMember(cohortNoACUExpired, "noacu")
		nextBill := time.Date(2026, 10, 4+(i*3), 0, 0, 0, 0, time.UTC)
		card := nmimock.Card{Brand: "mastercard", Last4: fmt.Sprintf("%04d", 7400+i), Exp: "0926"}
		m.ScheduleID = addNMIActive(m, h.priceNMI23, "plan-monthly-23", "23.00", 1, card, false, nextBill, 2, true, "noacu")
		m.VaultID = h.nmi.Schedule(m.ScheduleID).Vault
		m.UpdateCardOnAwaiting = i < 3
	}

	// 5. resumed_backlog imported past-due subs (12 customers).
	// Imported WITHOUT pre-seeded local mandates (Phase 2a/2b hydrates mandates via A1!).
	// 4 are inside the 72h cutoff window (NextBilling = Oct 2..3), 8 are outside (NextBilling = Oct 10..24).
	for i := range 12 {
		m := nextMember(cohortResumedBacklog, "rbl")
		var nextBill time.Time
		if i < 4 {
			// Inside 72h cutoff at T0 (2026-10-01 12:00Z): Oct 2, Oct 3, Oct 3, Oct 4 00:00Z.
			nextBill = time.Date(2026, 10, 2+(i/2), 0, 0, 0, 0, time.UTC)
			m.CutoffResumed = true
		} else {
			nextBill = time.Date(2026, 10, 10+((i-4)*2), 0, 0, 0, 0, time.UTC)
		}
		declinedAt := nextBill.AddDate(0, -1, 0)
		initialAt := declinedAt.AddDate(0, -1, 0)

		vID := fmt.Sprintf("v-rbl-%03d", seq)
		bID := fmt.Sprintf("b-rbl-%03d", seq)
		// Half recover once OpenRails dunning retries (card cleared right after T0); half stay NSF initially.
		cardDecl := "202"
		if i >= 4 && i < 8 {
			// Card still declined at T0, clears on Day 2 so dunning retries succeed!
			m.ClearSoftDeclineDay = 2
		}
		h.nmi.PutVault(nmimock.Vault{
			ID:        vID,
			BillingID: bID,
			Card:      nmimock.Card{Brand: "visa", Last4: fmt.Sprintf("%04d", 8100+i), Exp: "1230", Decline: cardDecl},
			Email:     m.Email,
			Created:   initialAt,
		})
		h.byVault[vID] = m.CustomerID.UUID()
		orderID := fmt.Sprintf("ord-rbl-%03d", seq)
		schedID := h.nmi.AddSchedule(nmimock.Schedule{
			Vault:          vID,
			Plan:           "plan-monthly-23",
			Amount:         "23.00",
			Months:         1,
			CalendarAnchor: nextBill,
			NextBilling:    nextBill,
			Created:        initialAt,
			Order:          orderID,
		})
		initSale := h.nmi.AddScheduleSale(schedID, initialAt)
		h.nmi.Settle(initSale.TransactionID)
		// Declined renewal at declinedAt (NMI already advanced NextBilling to nextBill).
		h.nmi.AddSale(nmimock.Sale{
			Vault:      vID,
			BillingID:  bID,
			Amount:     "23.00",
			Currency:   "USD",
			OrderID:    orderID,
			ScheduleID: schedID,
			Declined:   "202",
			IssuerCode: "51",
			At:         declinedAt,
			Scheduled:  true,
		})
		book.PaymentMethods = append(book.PaymentMethods, billing.DeclaredPaymentMethod{
			SourceID:        fmt.Sprintf("pm-rbl-%03d", seq),
			Customer:        m.CustomerID,
			Rail:            billing.RailNMI,
			RailCustomerRef: vID,
			RailMethodRef:   bID,
		})
		book.Subscriptions = append(book.Subscriptions, billing.DeclaredSubscription{
			SourceID:           fmt.Sprintf("sub-rbl-%03d", seq),
			Customer:           m.CustomerID,
			Price:              h.priceNMI23,
			Rail:               billing.RailNMI,
			RailSubscriptionID: schedID,
			StartedAt:          &initialAt,
		})
		m.VaultID = vID
		m.ScheduleID = schedID
		h.bySchedule[schedID] = m
		h.stats.SeededNMISchedules++
	}

	// 6. Legacy paused NMI schedules (4 customers with Paused: true, RollNextBillingWhenPaused: true).
	// Initial payment was 75 days ago (paid through 45 days before T0), never paid since,
	// while NMI keeps rolling NextBilling forward every month without charging!
	for i := range 4 {
		m := nextMember(cohortLegacyPaused, "paused")
		nextBill := time.Date(2026, 10, 5+(i*6), 0, 0, 0, 0, time.UTC)
		initialAt := nextBill.AddDate(0, -3, 0) // paid Jul -> ended Aug (< T0)
		vID := fmt.Sprintf("v-paused-%03d", seq)
		bID := fmt.Sprintf("b-paused-%03d", seq)
		h.nmi.PutVault(nmimock.Vault{
			ID:        vID,
			BillingID: bID,
			Card:      nmimock.Card{Brand: "visa", Last4: fmt.Sprintf("%04d", 8500+i), Exp: "1230"},
			Email:     m.Email,
			Created:   initialAt,
		})
		h.byVault[vID] = m.CustomerID.UUID()
		schedID := h.nmi.AddSchedule(nmimock.Schedule{
			Vault:                     vID,
			Plan:                      "plan-monthly-23",
			Amount:                    "23.00",
			Months:                    1,
			CalendarAnchor:            nextBill,
			NextBilling:               nextBill,
			Created:                   initialAt,
			Order:                     fmt.Sprintf("ord-paused-%03d", seq),
			Paused:                    true,
			RollNextBillingWhenPaused: true,
		})
		initSale := h.nmi.AddScheduleSale(schedID, initialAt)
		h.nmi.Settle(initSale.TransactionID)
		book.PaymentMethods = append(book.PaymentMethods, billing.DeclaredPaymentMethod{
			SourceID:        fmt.Sprintf("pm-paused-%03d", seq),
			Customer:        m.CustomerID,
			Rail:            billing.RailNMI,
			RailCustomerRef: vID,
			RailMethodRef:   bID,
		})
		book.Subscriptions = append(book.Subscriptions, billing.DeclaredSubscription{
			SourceID:           fmt.Sprintf("sub-paused-%03d", seq),
			Customer:           m.CustomerID,
			Price:              h.priceNMI23,
			Rail:               billing.RailNMI,
			RailSubscriptionID: schedID,
			StartedAt:          &initialAt,
		})
		m.VaultID = vID
		m.ScheduleID = schedID
		h.bySchedule[schedID] = m
		h.stats.SeededNMISchedules++
	}

	// 7. Legacy duplicate-billing customers (3 customers):
	// Each starts with 1 healthy active NMI sub (winner) + 1 past_due NMI sub (loser) on the same product.
	for i := range 3 {
		m := nextMember(cohortLegacyDuplicate, "dup")
		winNext := time.Date(2026, 10, 18+(i*3), 0, 0, 0, 0, time.UTC)
		winCard := nmimock.Card{Brand: "visa", Last4: fmt.Sprintf("%04d", 8800+i), Exp: "1230"}
		m.ScheduleID = addNMIActive(m, h.priceNMI23, "plan-monthly-23", "23.00", 1, winCard, false, winNext, 2, true, "dupwin")
		m.VaultID = h.nmi.Schedule(m.ScheduleID).Vault
		m.ProtectHealthySched = true

		// Loser schedule: declined 15 days before T0, card remains declined 202.
		loseNext := time.Date(2026, 10, 15+(i*2), 0, 0, 0, 0, time.UTC)
		loseDeclinedAt := loseNext.AddDate(0, -1, 0)
		loseInitAt := loseDeclinedAt.AddDate(0, -1, 0)
		lvID := fmt.Sprintf("v-duplose-%03d", seq)
		lbID := fmt.Sprintf("b-duplose-%03d", seq)
		h.nmi.PutVault(nmimock.Vault{
			ID:        lvID,
			BillingID: lbID,
			Card:      nmimock.Card{Brand: "visa", Last4: fmt.Sprintf("%04d", 8900+i), Exp: "1230", Decline: "202"},
			Email:     m.Email,
			Created:   loseInitAt,
		})
		h.byVault[lvID] = m.CustomerID.UUID()
		loseOrder := fmt.Sprintf("ord-duplose-%03d", seq)
		loseSched := h.nmi.AddSchedule(nmimock.Schedule{
			Vault:          lvID,
			Plan:           "plan-monthly-23",
			Amount:         "23.00",
			Months:         1,
			CalendarAnchor: loseNext,
			NextBilling:    loseNext,
			Created:        loseInitAt,
			Order:          loseOrder,
		})
		lsInit := h.nmi.AddScheduleSale(loseSched, loseInitAt)
		h.nmi.Settle(lsInit.TransactionID)
		h.nmi.AddSale(nmimock.Sale{
			Vault:      lvID,
			BillingID:  lbID,
			Amount:     "23.00",
			Currency:   "USD",
			OrderID:    loseOrder,
			ScheduleID: loseSched,
			Declined:   "202",
			IssuerCode: "51",
			At:         loseDeclinedAt,
			Scheduled:  true,
		})
		book.PaymentMethods = append(book.PaymentMethods, billing.DeclaredPaymentMethod{
			SourceID:        fmt.Sprintf("pm-duplose-%03d", seq),
			Customer:        m.CustomerID,
			Rail:            billing.RailNMI,
			RailCustomerRef: lvID,
			RailMethodRef:   lbID,
		})
		book.Subscriptions = append(book.Subscriptions, billing.DeclaredSubscription{
			SourceID:           fmt.Sprintf("sub-duplose-%03d", seq),
			Customer:           m.CustomerID,
			Price:              h.priceNMI23,
			Rail:               billing.RailNMI,
			RailSubscriptionID: loseSched,
			StartedAt:          &loseInitAt,
		})
		m.LoserVaultID = lvID
		m.LoserScheduleID = loseSched
		h.bySchedule[loseSched] = m
		h.stats.SeededNMISchedules++
	}

	// 8. cancel_at_period_end active subs (4 customers).
	for i := range 4 {
		m := nextMember(cohortCancelAtPeriod, "cape")
		nextBill := time.Date(2026, 10, 6+(i*5), 0, 0, 0, 0, time.UTC)
		card := nmimock.Card{Brand: "visa", Last4: fmt.Sprintf("%04d", 9100+i), Exp: "1230"}
		m.ScheduleID = addNMIActive(m, h.priceNMI23, "plan-monthly-23", "23.00", 1, card, false, nextBill, 2, true, "cape")
		m.VaultID = h.nmi.Schedule(m.ScheduleID).Vault
	}

	h.stats.SeededCustomers = len(h.members)

	// Run real billingimport.Import while writes = readonly!
	imported, err := h.client.Merchant().Import(ctx, book)
	require.NoError(h.t, err)
	require.Empty(h.t, imported.Blocked, "import blocked: %+v", imported.Reasons)

	// Run real NMI Phase 1 / Phase 2a / Phase 2b / Vault Hydration / CatchUp / ProviderRefresh!
	h.settleImport()

	// Populate local subscription IDs for every seeded member.
	h.resolveMemberSubIDs()

	// Archive the legacy $19 price (matching production where $19 is archived).
	_, err = h.client.Catalog().UpdatePrice(ctx, h.priceNMI19, billing.UpdatePriceParams{Archived: catalog.Value(true)})
	require.NoError(h.t, err)

	// Verify initial post-import cohort states before flipping writes = full.
	h.verifyPostImportState()

	// Re-enable real-world 6-hour VisibilityLag for the 90-day live run!
	h.nmi.SetVisibilityLag(6 * time.Hour)

	// Flip writes = full + destructive_armed = true!
	setMerchantControl(h.t, h.pool, h.engine, h.schema, h.mid, "writes", "full")
	setMerchantControl(h.t, h.pool, h.engine, h.schema, h.mid, "destructive_armed", true)

	// Immediately schedule cancel_at_period_end on Cohort 8 via real customer HTTP endpoint.
	for _, m := range h.members {
		if m.Cohort != cohortCancelAtPeriod {
			continue
		}
		st, raw := h.httpJSON(http.MethodPost, "/v1/me/subscriptions/"+m.SubID.String()+"/cancel", m.Token, map[string]any{"reason": "cohort_cancel_at_period_end"}, nil)
		require.Equal(h.t, http.StatusOK, st, "cohort 8 cancel failed: %s", string(raw))
		m.VoluntaryCanceled = true
	}
	h.drainWork()
}

func (h *simHarness) settleImport() {
	h.t.Helper()
	ctx := h.t.Context()
	rt := internalengine.Graph(h.engine).Runtime
	v := h.verifier()

	// Phase 1: Drain queued preparatory reads (no fleet running yet).
	h.drainReads()

	// Phase 2a + 2b: Step history all the way back (covers 35d hot window + 365d annual history).
	for i := range 200 {
		wait, err := v.ReadHistory(ctx, h.mid, h.pspID.UUID())
		require.NoError(h.t, err)
		if wait == 0 {
			break
		}
		if i == 199 {
			h.t.Fatal("ReadHistory did not finish within 200 steps")
		}
	}

	// Catch-up and pass.
	h.drainReads()
	require.NoError(h.t, v.CatchUp(ctx, h.mid, h.pspID.UUID()))
	require.NoError(h.t, v.Pass(ctx, h.mid))
	h.drainReads()
	require.NoError(h.t, v.CatchUp(ctx, h.mid, h.pspID.UUID()))

	// Run ProviderRefreshWorker until it no longer snoozes.
	refresh := &riverjobs.ProviderRefreshWorker{
		Rails:       rt.Rails,
		DB:          rt.DB,
		Config:      rt.Config,
		Clock:       h.clock,
		Merchants:   rt.Merchants,
		DeferDelete: rt.DeferredDeletes,
		Contacts:    rt.Contacts,
		Verifier:    v,
		Log:         slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	job := &river.Job[riverjobs.ProviderRefreshRequestArgs]{
		JobRow: &rivertype.JobRow{},
		Args:   riverjobs.ProviderRefreshRequestArgs{MerchantID: h.mid.UUID()},
	}
	for i := range 120 {
		err := refresh.Work(ctx, job)
		var snooze *rivertype.JobSnoozeError
		if !errors.As(err, &snooze) {
			require.NoError(h.t, err)
			break
		}
		if i == 119 {
			h.t.Fatal("ProviderRefreshWorker still snoozing after 120 iterations")
		}
	}
	h.drainReads()
	require.NoError(h.t, v.CatchUp(ctx, h.mid, h.pspID.UUID()))

	// Now start the engine and River worker fleet and drain any queued vault hydration / residual sweep / converge jobs.
	require.NoError(h.t, h.engine.Start(ctx))
	require.NoError(h.t, h.fleet.Start(ctx))
	h.wakeJobs(reconcile.KindPSPVaultHydration, reconcile.KindPSPResidualSweep, "openrails.psp_reads", reconcile.KindPSPCatchUp, reconcile.KindPSPHistory, jobargs.KindCustomerConverge)
	h.waitIdle(60*time.Second, reconcile.KindPSPVaultHydration, reconcile.KindPSPResidualSweep, "openrails.psp_reads", reconcile.KindPSPCatchUp, reconcile.KindPSPHistory, jobargs.KindCustomerConverge)
	h.drainWork()
}

func (h *simHarness) resolveMemberSubIDs() {
	h.t.Helper()
	rows, err := h.pool.Query(h.t.Context(),
		`SELECT id, rail_subscription_id FROM `+pgx.Identifier{h.schema, "subscriptions"}.Sanitize()+`
		 WHERE merchant_id = $1 AND rail_subscription_id IS NOT NULL`, h.mid.UUID())
	require.NoError(h.t, err)
	defer rows.Close()
	byRef := map[string]billing.SubscriptionID{}
	for rows.Next() {
		var id uuid.UUID
		var ref string
		require.NoError(h.t, rows.Scan(&id, &ref))
		byRef[ref] = billing.SubscriptionID(id)
	}
	require.NoError(h.t, rows.Err())

	for _, m := range h.members {
		if m.ScheduleID != "" {
			id, ok := byRef[m.ScheduleID]
			require.True(h.t, ok, "missing imported subscription for schedule %s (%s)", m.ScheduleID, m.Cohort)
			m.SubID = id
		}
		if m.LoserScheduleID != "" {
			id, ok := byRef[m.LoserScheduleID]
			require.True(h.t, ok, "missing imported loser subscription for schedule %s", m.LoserScheduleID)
			m.LoserSubID = id
		}
	}
}

func (h *simHarness) verifyPostImportState() {
	h.t.Helper()
	ctx := h.t.Context()

	// Verify A1: resumed_backlog subs hydrated their mandates!
	// The 8 outside the 72h cutoff must be past_due; the 4 inside the 72h cutoff
	// are either past_due or already cleanly passed over by PassOverNMIDunningNearNextBill.
	var rblNonCutoffPastDue, rblCutoffHandled, rblMandates int
	for _, m := range h.members {
		if m.Cohort != cohortResumedBacklog {
			continue
		}
		var status string
		require.NoError(h.t, h.pool.QueryRow(ctx,
			`SELECT status FROM `+pgx.Identifier{h.schema, "subscriptions"}.Sanitize()+` WHERE merchant_id = $1 AND id = $2`,
			h.mid.UUID(), m.SubID.UUID()).Scan(&status))
		if m.CutoffResumed {
			if status == "past_due" || status == "active" {
				rblCutoffHandled++
			}
		} else {
			require.Equal(h.t, "past_due", status, "non-cutoff resumed_backlog sub %s must settle into past_due", m.SubID)
			rblNonCutoffPastDue++
		}
		var mCount int
		require.NoError(h.t, h.pool.QueryRow(ctx,
			`SELECT count(*) FROM `+pgx.Identifier{h.schema, "mandates"}.Sanitize()+` WHERE merchant_id = $1 AND subscription_id = $2 AND status = 'active'`,
			h.mid.UUID(), m.SubID.UUID()).Scan(&mCount))
		if mCount > 0 {
			rblMandates++
		}
	}
	require.Equal(h.t, 8, rblNonCutoffPastDue, "all 8 non-cutoff resumed_backlog subs must settle into past_due after import catch-up")
	require.Equal(h.t, 4, rblCutoffHandled, "all 4 cutoff resumed_backlog subs must settle cleanly")
	require.Equal(h.t, 12, rblMandates, "A1: all 12 resumed_backlog subs must hydrate active mandates during Phase 2a/2b")

	// Verify A4: legacy paused unpaid schedules must NEVER adopt NMI's rolling
	// next_billing_at into current_period_ends_at or grant live subscription product_access.
	rtImport := internalengine.Graph(h.engine).Runtime
	entSvcImport := entitlements.NewEntitlementService(rtImport.DB, h.clock)
	mctxImport := merchant.WithID(ctx, h.mid)
	for _, m := range h.members {
		if m.Cohort != cohortLegacyPaused {
			continue
		}
		var endAt *time.Time
		require.NoError(h.t, h.pool.QueryRow(ctx,
			`SELECT current_period_ends_at FROM `+pgx.Identifier{h.schema, "subscriptions"}.Sanitize()+` WHERE merchant_id = $1 AND id = $2`,
			h.mid.UUID(), m.SubID.UUID()).Scan(&endAt))
		if endAt != nil {
			require.False(h.t, endAt.After(h.clock.Now()), "A4: paused unpaid sub %s must not have future current_period_ends_at=%v", m.SubID, endAt)
		}
		accessRows, _, err := entSvcImport.ListProductAccessPage(mctxImport, entitlements.ProductAccessFilter{
			Customers: []uuid.UUID{m.CustomerID.UUID()},
			LiveOnly:  true,
		}, nil, 50)
		require.NoError(h.t, err)
		var liveSubAccess int64
		for _, ar := range accessRows {
			if ar.SourceType == "subscription" {
				liveSubAccess++
			}
		}
		require.Zero(h.t, liveSubAccess, "A4: paused unpaid sub %s must not hold live subscription product_access", m.SubID)
	}

	// Verify Cohort 7 legacy duplicates: winner is active, loser is past_due.
	for _, m := range h.members {
		if m.Cohort != cohortLegacyDuplicate {
			continue
		}
		var winStatus, loseStatus string
		require.NoError(h.t, h.pool.QueryRow(ctx,
			`SELECT status FROM `+pgx.Identifier{h.schema, "subscriptions"}.Sanitize()+` WHERE merchant_id = $1 AND id = $2`,
			h.mid.UUID(), m.SubID.UUID()).Scan(&winStatus))
		require.NoError(h.t, h.pool.QueryRow(ctx,
			`SELECT status FROM `+pgx.Identifier{h.schema, "subscriptions"}.Sanitize()+` WHERE merchant_id = $1 AND id = $2`,
			h.mid.UUID(), m.LoserSubID.UUID()).Scan(&loseStatus))
		require.Equal(h.t, "active", winStatus, "B8: duplicate winner must be active")
		require.Equal(h.t, "past_due", loseStatus, "B1: duplicate loser must be past_due")
	}
}

func (h *simHarness) readNMITransactions(from, to time.Time) error {
	return h.verifier().ReadTransactionsWindow(h.t.Context(), h.mid, h.pspID.UUID(), from, to)
}

func (h *simHarness) simulateDueRenewals(day int, now time.Time) {
	h.t.Helper()

	// Clear scheduled soft-decline cards whose recovery day has arrived.
	for _, m := range h.members {
		if m.ClearSoftDeclineDay > 0 && day >= m.ClearSoftDeclineDay {
			h.nmi.EditVault(m.VaultID, func(v *nmimock.Vault) { v.Card.Decline = "" })
			m.ClearSoftDeclineDay = 0
		}
	}

	// Before running NMI due schedules, stochastically assign realistic outcomes
	// to healthy monthly $23/$19 schedules due right now (matching anonymized profile:
	// ~77% approve, ~16% soft NSF 202 that clears ~65% of the time in 2-5 days, ~6% hard decline).
	// Keep ACU expired (Cohort 3), No-ACU expired (Cohort 4), Legacy Paused (Cohort 6),
	// and Legacy Duplicate losers (Cohort 7) on their scripted card states.
	for _, m := range h.members {
		if m.ScheduleID == "" {
			continue
		}
		sc := h.nmi.Schedule(m.ScheduleID)
		if sc.Deleted || sc.Paused || sc.NextBilling.IsZero() || sc.NextBilling.After(now) {
			continue
		}
		switch m.Cohort {
		case cohortAnnual199:
			if m.AnnualSoftDecline {
				m.AnnualSoftDecline = false
				h.nmi.EditVault(m.VaultID, func(v *nmimock.Vault) { v.Card.Decline = "202" })
				m.ClearSoftDeclineDay = day + 3
			}
		case cohortHealthy23, cohortLegacy19:
			if m.VoluntaryCanceled || m.HardDeclined || m.Refunded || m.ChargedBack {
				continue
			}
			// Only roll stochastic declines on clean cards (not already mid-NSF).
			if h.nmi.Vault(m.VaultID).Card.Decline == "" {
				r := h.rng.Float64()
				switch {
				case r < 0.78:
					// Approve cleanly.
				case r < 0.94:
					// ~16% soft NSF 202 decline; ~70% clear within 2-5 days for dunning recovery;
					// the remaining ~30% stay declined through dunning exhaustion (no longer a healthy payer).
					h.nmi.EditVault(m.VaultID, func(v *nmimock.Vault) { v.Card.Decline = "202" })
					if h.rng.Float64() < 0.70 {
						m.ClearSoftDeclineDay = day + 2 + h.rng.IntN(4)
					} else {
						m.ProtectHealthySched = false
					}
				default:
					// ~6% hard decline (expired/invalid 223 or stolen/do-not-honor 253 -> awaiting_method / non-recoverable).
					m.HardDeclined = true
					m.ProtectHealthySched = false
					if h.rng.Float64() < 0.75 {
						h.nmi.EditVault(m.VaultID, func(v *nmimock.Vault) { v.Card.Decline = "223" })
						m.UpdateCardOnAwaiting = h.rng.Float64() < 0.50
					} else {
						h.nmi.EditVault(m.VaultID, func(v *nmimock.Vault) { v.Card.Decline = "253" })
					}
				}
			}
		}
	}

	sales := h.nmi.RunDueSchedules(now)
	for _, s := range sales {
		if s.Approved() {
			h.stats.ScheduledApprovals++
			if m, ok := h.bySchedule[s.ScheduleID]; ok && m.Cohort == cohortACUExpired {
				h.stats.ACUExpiredApprovals++
			}
		} else if s.Declined == "202" || s.Declined == "200" {
			h.stats.ScheduledSoftDeclines++
		} else {
			h.stats.ScheduledHardDeclines++
		}
	}
}

func (h *simHarness) runDailyCustomerActions(day int) {
	h.t.Helper()
	ctx := h.t.Context()
	now := h.clock.Now()

	// 1. New customer signup every 3 days via real /v1/me/checkout-sessions (OpenRails-owned $23 monthly).
	if day%3 == 0 {
		cid := billing.CustomerID(uuid.New())
		email := fmt.Sprintf("new-d%02d@example.invalid", day)
		tok := h.auth.registerCustomer(cid, email)
		cardTok := h.nmi.Tokenize(nmimock.Card{Brand: "visa", Last4: fmt.Sprintf("%04d", 3000+day), Exp: "1231"})
		req := billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: h.priceEng23}},
			ExpectedTotal: ptrDecimal("23.00"),
			Reusable:      boolPtr(true),
			Payment: &billing.PaymentParams{
				Token: cardTok,
				BillingDetails: &billing.BillingDetails{
					Name:    strPtr("Sim Customer"),
					Address: &billing.BillingAddress{Country: strPtr("US"), PostalCode: strPtr("10001")},
				},
			},
		}
		st, raw := h.httpJSON(http.MethodPost, "/v1/me/checkout-sessions", tok, req, map[string]string{
			"Idempotency-Key": fmt.Sprintf("sim-signup-d%02d", day),
		})
		require.Equal(h.t, http.StatusCreated, st, "day %d new signup checkout failed: %s", day, string(raw))
		var sess billing.CheckoutSession
		require.NoError(h.t, json.Unmarshal(raw, &sess))
		require.Equal(h.t, billing.CheckoutSessionComplete, sess.Status, "day %d signup did not complete", day)

		// Resolve new subscription ID.
		var subID uuid.UUID
		require.NoError(h.t, h.pool.QueryRow(ctx,
			`SELECT id FROM `+pgx.Identifier{h.schema, "subscriptions"}.Sanitize()+` WHERE merchant_id = $1 AND customer_id = $2 ORDER BY created_at DESC LIMIT 1`,
			h.mid.UUID(), cid.UUID()).Scan(&subID))
		m := &simMember{
			Cohort:     cohortNewSignupEngine,
			CustomerID: cid,
			Token:      tok,
			Email:      email,
			SubID:      billing.SubscriptionID(subID),
		}
		h.members = append(h.members, m)
		h.byCustomer[cid.UUID()] = m
		h.stats.NewSignups++
	}

	// 2. Adversarial duplicate re-subscribe attempts on active, past_due, and cancel_at_period_end customers.
	if day%2 == 0 {
		h.attemptDuplicateCheckout(day, "active", false)
		h.attemptDuplicateCheckout(day, "past_due", false)
		h.attemptDuplicateCheckout(day, "active", true)
	}

	// 3. Adversarial customer RetrySubscriptionNow inside 72h of next_billing_at (B5)!
	h.attemptCutoffCustomerRetries(day, now)

	// 4. Card updates for awaiting_method subs scripted to recover (Cohort 4 half + newly hard-declined).
	h.processAwaitingMethodCardUpdates(day, now)

	// 5. Voluntary cancels & occasional resumes before period end.
	if day == 12 || day == 28 || day == 46 || day == 68 {
		h.triggerVoluntaryCancel(day, day == 12 || day == 46)
	}
	if day == 14 || day == 48 {
		h.triggerVoluntaryResume(day)
	}

	// 6. Occasional refunds (Day 22 & Day 58) via real Client.Payments().Refund.
	if day == 22 || day == 58 {
		h.triggerRefund(day)
	}

	// 7. Occasional chargebacks (Day 40 & Day 72) via real signed NMI webhook.
	if day == 40 || day == 72 {
		h.triggerChargebackWebhook(day)
	}
}

func ptrDecimal(s string) *catalog.Decimal {
	d := catalog.Decimal(s)
	return &d
}

func (h *simHarness) attemptDuplicateCheckout(day int, wantStatus string, wantCancelAtEnd bool) {
	h.t.Helper()
	// Rotate across all matching customers by day so adversarial duplicate tests
	// exercise the whole cohort without tripping wall-clock per-user rate limits.
	rows, err := h.pool.Query(h.t.Context(),
		`SELECT DISTINCT s.customer_id
		 FROM `+pgx.Identifier{h.schema, "subscriptions"}.Sanitize()+` s
		 WHERE s.merchant_id = $1
		   AND s.deleted_at IS NULL
		   AND s.status = $2
		   AND s.cancel_at_period_end = $3
		   AND s.product_id = $4
		 ORDER BY s.customer_id`,
		h.mid.UUID(), wantStatus, wantCancelAtEnd, h.productID.UUID())
	require.NoError(h.t, err)
	var custIDs []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		require.NoError(h.t, rows.Scan(&id))
		if _, ok := h.byCustomer[id]; ok {
			custIDs = append(custIDs, id)
		}
	}
	rows.Close()
	require.NoError(h.t, rows.Err())
	if len(custIDs) == 0 {
		return
	}
	custID := custIDs[day%len(custIDs)]
	m := h.byCustomer[custID]

	h.stats.DuplicateAttempts++
	cardTok := h.nmi.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1231"})
	req := billing.CreateMyCheckoutSessionParams{
		Lines:         []billing.LineParams{{PriceID: h.priceEng23}},
		ExpectedTotal: ptrDecimal("23.00"),
		Reusable:      boolPtr(true),
		Payment: &billing.PaymentParams{
			Token: cardTok,
			BillingDetails: &billing.BillingDetails{
				Name:    strPtr("Dup Attacker"),
				Address: &billing.BillingAddress{Country: strPtr("US"), PostalCode: strPtr("10001")},
			},
		},
	}
	st, raw := h.httpJSON(http.MethodPost, "/v1/me/checkout-sessions", m.Token, req, map[string]string{
		"Idempotency-Key": fmt.Sprintf("dup-d%02d-%s-%v-%s", day, wantStatus, wantCancelAtEnd, custID.String()[:8]),
	})
	require.GreaterOrEqual(h.t, st, 400, "day %d duplicate checkout for %s (status=%s cancel_at_period_end=%v) MUST be refused, got HTTP %d: %s",
		day, custID, wantStatus, wantCancelAtEnd, st, string(raw))
	require.NotEqual(h.t, http.StatusUnauthorized, st, "duplicate checkout must be refused for ownership, not auth: %s", string(raw))
	require.NotEqual(h.t, http.StatusForbidden, st, "duplicate checkout must be refused for ownership, not auth: %s", string(raw))
	require.NotEqual(h.t, http.StatusTooManyRequests, st, "duplicate checkout must be refused for ownership, not rate limit: %s", string(raw))
	h.stats.DuplicateRefused++
}

func (h *simHarness) attemptCutoffCustomerRetries(day int, now time.Time) {
	h.t.Helper()
	// Find past_due NMI subscriptions whose next_billing_at (terms_due_at) is within 72h!
	rows, err := h.pool.Query(h.t.Context(),
		`SELECT s.id, s.customer_id
		 FROM `+pgx.Identifier{h.schema, "subscriptions"}.Sanitize()+` s
		 WHERE s.merchant_id = $1
		   AND s.deleted_at IS NULL
		   AND s.status = 'past_due'
		   AND s.collection_policy = 'nmi_schedule'
		   AND NOT EXISTS (
		       SELECT 1 FROM `+pgx.Identifier{h.schema, "invoices"}.Sanitize()+` i
		       WHERE i.merchant_id = s.merchant_id AND i.subscription_id = s.id
		         AND i.origin = 'subscription' AND i.subscription_bill_kind = 'renewal'
		         AND i.collection_owner = s.collection_policy AND i.period_starts_at = s.current_period_ends_at
		         AND i.status = 'open' AND i.dunning_wait = 'payment_method'
		   )
		   AND s.terms_due_at IS NOT NULL
		   AND s.terms_due_at <= $3
		   AND s.terms_due_at > $2
		 ORDER BY s.id
		 LIMIT 3`,
		h.mid.UUID(), now, now.Add(72*time.Hour))
	require.NoError(h.t, err)
	type target struct {
		subID  uuid.UUID
		custID uuid.UUID
	}
	var targets []target
	for rows.Next() {
		var tgt target
		require.NoError(h.t, rows.Scan(&tgt.subID, &tgt.custID))
		targets = append(targets, tgt)
	}
	rows.Close()
	require.NoError(h.t, rows.Err())

	for _, tgt := range targets {
		m, ok := h.byCustomer[tgt.custID]
		if !ok {
			continue
		}
		h.stats.CutoffRetriesAttempted++
		subID := billing.SubscriptionID(tgt.subID)
		st, raw := h.httpJSON(http.MethodPost, "/v1/me/subscriptions/"+subID.String()+"/retry", m.Token, billing.RetrySubscriptionNowParams{}, map[string]string{
			"Idempotency-Key": fmt.Sprintf("cutoff-retry-d%02d-%s", day, tgt.subID.String()[:8]),
		})
		require.GreaterOrEqual(h.t, st, 400, "B5: day %d customer RetrySubscriptionNow inside 72h cutoff MUST be refused for sub %s, got HTTP %d: %s",
			day, subID, st, string(raw))
		require.NotEqual(h.t, http.StatusUnauthorized, st, "B5 cutoff retry must be refused for cutoff, not auth: %s", string(raw))
		require.NotEqual(h.t, http.StatusForbidden, st, "B5 cutoff retry must be refused for cutoff, not auth: %s", string(raw))
		require.NotEqual(h.t, http.StatusTooManyRequests, st, "B5 cutoff retry must be refused for cutoff, not rate limit: %s", string(raw))
		h.stats.CutoffRetriesRefused++
	}
}

func (h *simHarness) processAwaitingMethodCardUpdates(day int, now time.Time) {
	h.t.Helper()
	for _, m := range h.members {
		if !m.UpdateCardOnAwaiting || m.CardUpdated || m.SubID.IsZero() {
			continue
		}
		var status string
		var dunningState *string
		var updatedAt time.Time
		err := h.pool.QueryRow(h.t.Context(),
			`SELECT s.status,
			        `+pgx.Identifier{h.schema, "derive_dunning_state"}.Sanitize()+`(s.status, s.collection_policy, dc.id IS NOT NULL, dc.dunning_wait, dc.dunning_resumed_at, dc.dunning_declines, dc.dunning_transient_declines),
			        s.updated_at
			 FROM `+pgx.Identifier{h.schema, "subscriptions"}.Sanitize()+` s
			 LEFT JOIN LATERAL (
			     SELECT i.id, i.dunning_wait, i.dunning_resumed_at, i.dunning_declines, i.dunning_transient_declines
			       FROM `+pgx.Identifier{h.schema, "invoices"}.Sanitize()+` i
			      WHERE s.status = 'past_due' AND i.merchant_id = s.merchant_id AND i.subscription_id = s.id
			        AND i.origin = 'subscription' AND i.subscription_bill_kind = 'renewal' AND i.collection_owner = s.collection_policy
			        AND i.period_starts_at = s.current_period_ends_at AND i.status = 'open'
			      ORDER BY i.created_at, i.id LIMIT 1
			 ) dc ON true
			 WHERE s.merchant_id = $1 AND s.id = $2`,
			h.mid.UUID(), m.SubID.UUID()).Scan(&status, &dunningState, &updatedAt)
		require.NoError(h.t, err)
		if status != "past_due" || dunningState == nil || *dunningState != "awaiting_method" {
			continue
		}
		// Wait until NMI schedule has actually been paused before updating the card!
		if m.ScheduleID != "" && !h.nmi.Schedule(m.ScheduleID).Paused {
			continue
		}
		// Customer replaces card via real /v1/me/payment-methods + PUT /v1/me/subscriptions/{id}/payment-method.
		newCardTok := h.nmi.Tokenize(nmimock.Card{Brand: "visa", Last4: fmt.Sprintf("%04d", 2000+day), Exp: "1231"})
		st, raw := h.httpJSON(http.MethodPost, "/v1/me/payment-methods", m.Token, billing.CreatePaymentMethodParams{
			PSPID: h.pspID,
			Token: newCardTok,
			BillingDetails: &billing.BillingDetails{
				Name:    strPtr("Updated Cardholder"),
				Address: &billing.BillingAddress{Country: strPtr("US"), PostalCode: strPtr("10001")},
			},
		}, nil)
		require.Equal(h.t, http.StatusCreated, st, "day %d save new payment method failed: %s", day, string(raw))
		var pm billing.PaymentMethod
		require.NoError(h.t, json.Unmarshal(raw, &pm))

		st, raw = h.httpJSON(http.MethodPut, "/v1/me/subscriptions/"+m.SubID.String()+"/payment-method", m.Token,
			billing.SetSubscriptionPaymentMethodParams{PaymentMethodID: &pm.ID}, nil)
		require.Equal(h.t, http.StatusOK, st, "day %d swap subscription payment method failed: %s", day, string(raw))

		m.CardUpdated = true
		if m.ScheduleID != "" {
			newVault := h.nmi.Schedule(m.ScheduleID).Vault
			m.VaultID = newVault
			h.byVault[newVault] = m.CustomerID.UUID()
		}
		h.stats.PausedThenResumed++
	}
}

func (h *simHarness) triggerVoluntaryCancel(day int, willResume bool) {
	h.t.Helper()
	for _, m := range h.members {
		if m.Cohort != cohortHealthy23 || m.VoluntaryCanceled || m.HardDeclined || m.Refunded || m.ChargedBack {
			continue
		}
		var status string
		var cape bool
		require.NoError(h.t, h.pool.QueryRow(h.t.Context(),
			`SELECT status, cancel_at_period_end FROM `+pgx.Identifier{h.schema, "subscriptions"}.Sanitize()+` WHERE merchant_id = $1 AND id = $2`,
			h.mid.UUID(), m.SubID.UUID()).Scan(&status, &cape))
		if status != "active" || cape {
			continue
		}
		st, raw := h.httpJSON(http.MethodPost, "/v1/me/subscriptions/"+m.SubID.String()+"/cancel", m.Token, map[string]any{"reason": "user_voluntary"}, nil)
		require.Equal(h.t, http.StatusOK, st, "day %d voluntary cancel failed: %s", day, string(raw))
		m.VoluntaryCanceled = true
		if !willResume {
			m.ProtectHealthySched = false
		}
		h.stats.VoluntaryCancels++
		return
	}
}

func (h *simHarness) triggerVoluntaryResume(day int) {
	h.t.Helper()
	for _, m := range h.members {
		if m.Cohort != cohortHealthy23 || !m.VoluntaryCanceled || m.VoluntaryResumed || !m.ProtectHealthySched {
			continue
		}
		var status string
		var cape bool
		require.NoError(h.t, h.pool.QueryRow(h.t.Context(),
			`SELECT status, cancel_at_period_end FROM `+pgx.Identifier{h.schema, "subscriptions"}.Sanitize()+` WHERE merchant_id = $1 AND id = $2`,
			h.mid.UUID(), m.SubID.UUID()).Scan(&status, &cape))
		if status != "active" || !cape {
			continue
		}
		st, raw := h.httpJSON(http.MethodPost, "/v1/me/subscriptions/"+m.SubID.String()+"/resume", m.Token, nil, nil)
		require.Equal(h.t, http.StatusOK, st, "day %d voluntary resume failed: %s", day, string(raw))
		m.VoluntaryCanceled = false
		m.VoluntaryResumed = true
		h.stats.VoluntaryResumes++
		return
	}
}

func (h *simHarness) triggerRefund(day int) {
	h.t.Helper()
	// Pick a settled recent payment on a healthy member who hasn't been refunded/charged back.
	for _, m := range h.members {
		if m.Cohort != cohortHealthy23 || m.Refunded || m.ChargedBack || m.VoluntaryCanceled || m.HardDeclined {
			continue
		}
		var payID uuid.UUID
		err := h.pool.QueryRow(h.t.Context(),
			`SELECT id FROM `+pgx.Identifier{h.schema, "payments"}.Sanitize()+`
			 WHERE merchant_id = $1 AND customer_id = $2 AND reversal_kind IS NULL AND amount > 0 AND deleted_at IS NULL
			 ORDER BY occurred_at DESC LIMIT 1`,
			h.mid.UUID(), m.CustomerID.UUID()).Scan(&payID)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		require.NoError(h.t, err)
		_, err = h.client.Payments().Refund(h.t.Context(), billing.PaymentID(payID), billing.RefundPaymentParams{
			Full:   true,
			Reason: "customer_requested_refund",
		}, openrails.WithIdempotencyKey(fmt.Sprintf("sim-refund-d%02d-%s", day, payID.String()[:8])))
		require.NoError(h.t, err)
		m.Refunded = true
		m.ProtectHealthySched = false
		h.stats.RefundsIssued++
		return
	}
}

func (h *simHarness) triggerChargebackWebhook(day int) {
	h.t.Helper()
	for _, m := range h.members {
		if m.Cohort != cohortHealthy23 || m.Refunded || m.ChargedBack || m.VoluntaryCanceled || m.HardDeclined {
			continue
		}
		var txID string
		var amountMicros int64
		err := h.pool.QueryRow(h.t.Context(),
			`SELECT transaction_id, amount FROM `+pgx.Identifier{h.schema, "payments"}.Sanitize()+`
			 WHERE merchant_id = $1 AND customer_id = $2 AND reversal_kind IS NULL AND amount > 0 AND deleted_at IS NULL AND transaction_id <> ''
			 ORDER BY occurred_at DESC LIMIT 1`,
			h.mid.UUID(), m.CustomerID.UUID()).Scan(&txID, &amountMicros)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		require.NoError(h.t, err)

		payload := map[string]any{
			"event_id":   fmt.Sprintf("evt-cb-d%02d-%s", day, txID),
			"event_type": "chargeback.batch.complete",
			"event_body": map[string]any{
				"merchant": map[string]any{
					"id": simGatewayID,
				},
				"count": 1,
				"chargebacks": []map[string]any{
					{
						"id":             fmt.Sprintf("cb-d%02d-%s", day, txID),
						"transaction_id": txID,
						"date":           h.clock.Now().UTC().Format(time.DateOnly),
						"amount":         fmt.Sprintf("%.2f", float64(amountMicros)/1_000_000.0),
						"reason_code":    "10.4",
						"reason":         "Fraud",
					},
				},
			},
		}
		rawBody, err := json.Marshal(payload)
		require.NoError(h.t, err)
		nonce := fmt.Sprintf("%d", h.clock.Now().Unix())
		mac := hmac.New(sha256.New, []byte(simWebhookSecret))
		mac.Write([]byte(nonce + "."))
		mac.Write(rawBody)
		sig := "t=" + nonce + ",s=" + hex.EncodeToString(mac.Sum(nil))

		req, err := http.NewRequestWithContext(h.t.Context(), http.MethodPost,
			h.apiServer.URL+"/v1/webhooks/nmi/"+simGatewayID, bytes.NewReader(rawBody))
		require.NoError(h.t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Webhook-Signature", sig)
		res, err := h.apiServer.Client().Do(req)
		require.NoError(h.t, err)
		resBody, _ := io.ReadAll(res.Body)
		res.Body.Close()
		require.Equal(h.t, http.StatusOK, res.StatusCode, "day %d chargeback webhook failed: %s", day, string(resBody))

		m.ChargedBack = true
		m.ProtectHealthySched = false
		h.stats.ChargebacksDelivered++
		return
	}
}

func (h *simHarness) assertDailyInvariants(day int, inOutage bool) {
	h.t.Helper()
	ctx := h.t.Context()
	now := h.clock.Now()
	rt := internalengine.Graph(h.engine).Runtime

	// === INVARIANT 1: invariants.Auditor (all 8 production checks) ===
	auditor := invariants.NewAuditor(rt.DB)
	results, err := auditor.AuditMerchant(ctx, h.mid.UUID(), now)
	require.NoError(h.t, err, "day %d AuditMerchant error", day)
	for _, r := range results {
		if inOutage && r.Name == invariants.CheckDeclinedActiveSubscription {
			// During an active 503 outage, transaction reads haven't settled yet.
			continue
		}
		if r.ViolationCount > 0 {
			for _, sid := range r.SampleIDs {
				var status string
				var dunningState, ref *string
				var pStart, pEnd, termsDue *time.Time
				_ = h.pool.QueryRow(ctx,
					`SELECT s.status,
					        `+pgx.Identifier{h.schema, "derive_dunning_state"}.Sanitize()+`(s.status, s.collection_policy, dc.id IS NOT NULL, dc.dunning_wait, dc.dunning_resumed_at, dc.dunning_declines, dc.dunning_transient_declines),
					        s.rail_subscription_id, s.current_period_starts_at, s.current_period_ends_at, s.terms_due_at
					 FROM `+pgx.Identifier{h.schema, "subscriptions"}.Sanitize()+` s
					 LEFT JOIN LATERAL (
					     SELECT i.id, i.dunning_wait, i.dunning_resumed_at, i.dunning_declines, i.dunning_transient_declines
					       FROM `+pgx.Identifier{h.schema, "invoices"}.Sanitize()+` i
					      WHERE s.status = 'past_due' AND i.merchant_id = s.merchant_id AND i.subscription_id = s.id
					        AND i.origin = 'subscription' AND i.subscription_bill_kind = 'renewal' AND i.collection_owner = s.collection_policy
					        AND i.period_starts_at = s.current_period_ends_at AND i.status = 'open'
					      ORDER BY i.created_at, i.id LIMIT 1
					 ) dc ON true
					 WHERE s.merchant_id = $1 AND s.id = $2::uuid`,
					h.mid.UUID(), sid).Scan(&status, &dunningState, &ref, &pStart, &pEnd, &termsDue)
				var cohort cohortKind
				if ref != nil {
					if m, ok := h.bySchedule[*ref]; ok {
						cohort = m.Cohort
					}
				}
				var lastAttOutcome, lastAttKind, lastAttCode string
				var lastAttAt *time.Time
				_ = h.pool.QueryRow(ctx,
					`SELECT outcome, kind, COALESCE(failure_code, ''), attempted_at
					 FROM `+pgx.Identifier{h.schema, "payment_attempts"}.Sanitize()+`
					 WHERE merchant_id = $1 AND subscription_id = $2::uuid ORDER BY attempted_at DESC LIMIT 1`,
					h.mid.UUID(), sid).Scan(&lastAttOutcome, &lastAttKind, &lastAttCode, &lastAttAt)
				var lastPayAt *time.Time
				_ = h.pool.QueryRow(ctx,
					`SELECT max(occurred_at) FROM `+pgx.Identifier{h.schema, "payments"}.Sanitize()+`
					 WHERE merchant_id = $1 AND subscription_id = $2::uuid AND reversal_kind IS NULL AND amount > 0`,
					h.mid.UUID(), sid).Scan(&lastPayAt)
				var openInv int
				_ = h.pool.QueryRow(ctx,
					`SELECT count(*) FROM `+pgx.Identifier{h.schema, "invoices"}.Sanitize()+`
					 WHERE merchant_id = $1 AND subscription_id = $2::uuid AND status = 'open'`,
					h.mid.UUID(), sid).Scan(&openInv)
				var incRows []string
				ir, _ := h.pool.Query(ctx,
					`SELECT type, subject, COALESCE(summary, '') FROM `+pgx.Identifier{h.schema, "incidents"}.Sanitize()+`
					 WHERE merchant_id = $1 AND status = 'open' LIMIT 10`, h.mid.UUID())
				if ir != nil {
					for ir.Next() {
						var tp, sj, sm string
						_ = ir.Scan(&tp, &sj, &sm)
						incRows = append(incRows, tp+"|"+sj+"|"+sm)
					}
					ir.Close()
				}
				h.t.Logf("DIAG day=%d check=%s sub=%s cohort=%s ref=%v status=%s dunningState=%v pStart=%v pEnd=%v termsDue=%v lastAtt=(%s,%s,%s,%v) lastPay=%v openInv=%d openIncidents=%v",
					day, r.Name, sid, cohort, ref, status, dunningState, pStart, pEnd, termsDue, lastAttOutcome, lastAttKind, lastAttCode, lastAttAt, lastPayAt, openInv, incRows)
			}
		}
		require.Zero(h.t, r.ViolationCount,
			"day %d (%s): INVARIANT 1 FAILED — check=%s severity=%s count=%d samples=%v (%s)",
			day, now.Format(time.RFC3339), r.Name, r.Severity, r.ViolationCount, r.SampleIDs, r.Description)
	}

	// === INVARIANT 2: Zero missing access for verified, non-paused active payers ===
	mctxDaily := merchant.WithID(ctx, h.mid)
	entSvcDaily := entitlements.NewEntitlementService(rt.DB, h.clock)
	type activeSubCheck struct {
		subID, custID, prodID uuid.UUID
		endsAt                time.Time
	}
	var activeSubs []activeSubCheck
	rows, err := h.pool.Query(ctx,
		`SELECT s.id, s.customer_id, s.product_id, s.current_period_ends_at
		 FROM `+pgx.Identifier{h.schema, "subscriptions"}.Sanitize()+` s
		 LEFT JOIN `+pgx.Identifier{h.schema, "provider_schedules"}.Sanitize()+` ps
		   ON ps.merchant_id = s.merchant_id
		  AND ps.psp_id = s.psp_id
		  AND ps.rail_subscription_key = s.rail_subscription_key
		 WHERE s.merchant_id = $1
		   AND s.deleted_at IS NULL
		   AND s.status = 'active'
		   AND s.current_period_ends_at IS NOT NULL
		   AND s.current_period_ends_at > $2
		   AND COALESCE(ps.status, '') <> 'paused'
		   AND NOT EXISTS (
		       SELECT 1 FROM `+pgx.Identifier{h.schema, "payments"}.Sanitize()+` rp
		       WHERE rp.merchant_id = s.merchant_id
		         AND rp.subscription_id = s.id
		         AND rp.deleted_at IS NULL
		         AND rp.access_revoked_at IS NOT NULL
		         AND rp.access_revoked_at <= $2
		         AND NOT EXISTS (
		             SELECT 1 FROM `+pgx.Identifier{h.schema, "payments"}.Sanitize()+` np
		             WHERE np.merchant_id = s.merchant_id
		               AND np.subscription_id = s.id
		               AND np.deleted_at IS NULL
		               AND np.reversal_kind IS NULL
		               AND np.amount > 0
		               AND np.occurred_at > rp.occurred_at
		         )
		   )
		 ORDER BY s.id`,
		h.mid.UUID(), now)
	require.NoError(h.t, err)
	for rows.Next() {
		var item activeSubCheck
		require.NoError(h.t, rows.Scan(&item.subID, &item.custID, &item.prodID, &item.endsAt))
		activeSubs = append(activeSubs, item)
	}
	rows.Close()
	require.NoError(h.t, rows.Err())
	var missingAccess []string
	require.NoError(h.t, rt.DB.RunInMerchantConn(mctxDaily, func(connCtx context.Context) error {
		q := rt.DB.Gen(connCtx)
		for _, item := range activeSubs {
			live, err := q.HasLiveProductAccess(connCtx, gen.HasLiveProductAccessParams{
				MerchantID: h.mid.UUID(),
				CustomerID: item.custID,
				ProductID:  item.prodID,
				AtTime:     now,
			})
			if err != nil {
				return err
			}
			if !live {
				missingAccess = append(missingAccess, fmt.Sprintf("sub=%s cust=%s period_end=%s", item.subID, item.custID, item.endsAt.Format(time.RFC3339)))
				if len(missingAccess) >= 20 {
					break
				}
			}
		}
		return nil
	}))
	require.Empty(h.t, missingAccess, "day %d (%s): INVARIANT 2 FAILED — verified active paying subscriptions missing live product_access", day, now.Format(time.RFC3339))

	// === INVARIANT 3: Zero unauthorized access (ended subs & legacy paused unpaid schedules) ===
	endedRows, err := h.pool.Query(ctx,
		`SELECT s.id, s.customer_id
		 FROM `+pgx.Identifier{h.schema, "subscriptions"}.Sanitize()+` s
		 WHERE s.merchant_id = $1
		   AND s.deleted_at IS NULL
		   AND s.status = 'ended'`,
		h.mid.UUID())
	require.NoError(h.t, err)
	endedSubIDs := map[string]bool{}
	endedCustSeen := map[uuid.UUID]bool{}
	var endedCustIDs []uuid.UUID
	for endedRows.Next() {
		var sid, cid uuid.UUID
		require.NoError(h.t, endedRows.Scan(&sid, &cid))
		endedSubIDs[sid.String()] = true
		if !endedCustSeen[cid] {
			endedCustSeen[cid] = true
			endedCustIDs = append(endedCustIDs, cid)
		}
	}
	endedRows.Close()
	require.NoError(h.t, endedRows.Err())
	var endedLiveAccess int64
	if len(endedCustIDs) > 0 {
		accessRows, _, err := entSvcDaily.ListProductAccessPage(mctxDaily, entitlements.ProductAccessFilter{
			Customers: endedCustIDs,
			LiveOnly:  true,
		}, nil, 500)
		require.NoError(h.t, err)
		for _, ar := range accessRows {
			if ar.SourceType == "subscription" && endedSubIDs[ar.SourceID] {
				endedLiveAccess++
			}
		}
	}
	require.Zero(h.t, endedLiveAccess, "day %d: INVARIANT 3 FAILED — ended subscriptions holding live subscription product_access", day)

	for _, m := range h.members {
		if m.Cohort != cohortLegacyPaused {
			continue
		}
		var endAt *time.Time
		require.NoError(h.t, h.pool.QueryRow(ctx,
			`SELECT current_period_ends_at FROM `+pgx.Identifier{h.schema, "subscriptions"}.Sanitize()+` WHERE merchant_id = $1 AND id = $2`,
			h.mid.UUID(), m.SubID.UUID()).Scan(&endAt))
		if endAt != nil {
			require.False(h.t, endAt.After(now), "day %d: INVARIANT 3 (A4) FAILED — legacy paused unpaid sub %s got future current_period_ends_at=%s", day, m.SubID, endAt.Format(time.RFC3339))
		}
		accessRows, _, err := entSvcDaily.ListProductAccessPage(mctxDaily, entitlements.ProductAccessFilter{
			Customers: []uuid.UUID{m.CustomerID.UUID()},
			LiveOnly:  true,
		}, nil, 50)
		require.NoError(h.t, err)
		var livePausedAccess int64
		for _, ar := range accessRows {
			if ar.SourceType == "subscription" {
				livePausedAccess++
			}
		}
		require.Zero(h.t, livePausedAccess, "day %d: INVARIANT 3 (A4) FAILED — legacy paused unpaid customer %s holds live subscription product_access", day, m.CustomerID)
	}

	// === INVARIANT 4: ZERO DOUBLE-CHARGES ===
	// 4a. Inspect ALL approved non-voided non-refunded sales in nmimock.Sales() per customer.
	salesByCust := map[uuid.UUID][]nmimock.Sale{}
	for _, s := range h.nmi.Sales() {
		if !s.Approved() || s.Voided || s.RefundedCents > 0 {
			continue
		}
		cid, ok := h.byVault[s.Vault]
		if !ok {
			// Check if this vault belongs to a newly signed-up engine customer via payment_methods.
			var found uuid.UUID
			err := h.pool.QueryRow(ctx,
				`SELECT customer_id FROM `+pgx.Identifier{h.schema, "payment_methods"}.Sanitize()+`
				 WHERE merchant_id = $1 AND rail_customer_ref = $2 LIMIT 1`,
				h.mid.UUID(), s.Vault).Scan(&found)
			if err == nil {
				cid = found
				h.byVault[s.Vault] = found
				ok = true
			}
		}
		if !ok {
			continue
		}
		salesByCust[cid] = append(salesByCust[cid], s)
	}
	for cid, list := range salesByCust {
		slices.SortFunc(list, func(a, b nmimock.Sale) int {
			if a.At.Before(b.At) {
				return -1
			}
			if a.At.After(b.At) {
				return 1
			}
			return strings.Compare(a.TransactionID, b.TransactionID)
		})
		for i := 1; i < len(list); i++ {
			prev, cur := list[i-1], list[i]
			// Only evaluate charges occurring during or after T0 (ignore pre-seeded legacy dup initial charges on two distinct schedules).
			if cur.At.Before(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)) {
				continue
			}
			gap := cur.At.Sub(prev.At)
			if gap >= 20*24*time.Hour {
				continue
			}
			// A late manual_rebill recovery (prev.Scheduled == false) paying cycle N may
			// legitimately precede NMI's on-time scheduled renewal (cur.Scheduled == true)
			// for cycle N+1 on the SAME schedule, PROVIDED the 72h cutoff held (gap >= 72h)
			// AND the two charges pay strictly distinct, non-overlapping periods!
			isLateRecoveryThenNextCycle := !prev.Scheduled && cur.Scheduled &&
				prev.ScheduleID != "" && prev.ScheduleID == cur.ScheduleID &&
				gap >= 72*time.Hour
			if isLateRecoveryThenNextCycle {
				// Verify in Postgres that prev paid a prior cycle whose period_ends_at <= cur.At (no overlap).
				var prevPeriodEnd time.Time
				err := h.pool.QueryRow(ctx,
					`SELECT i.period_ends_at
					 FROM `+pgx.Identifier{h.schema, "payments"}.Sanitize()+` p
					 JOIN `+pgx.Identifier{h.schema, "invoices"}.Sanitize()+` i
					   ON i.merchant_id = p.merchant_id AND i.id = p.invoice_id
					 WHERE p.merchant_id = $1 AND p.transaction_id = $2`,
					h.mid.UUID(), prev.TransactionID).Scan(&prevPeriodEnd)
				require.NoError(h.t, err, "day %d: INVARIANT 4 — manual_rebill tx %s must have a recorded invoice period", day, prev.TransactionID)
				require.False(h.t, prevPeriodEnd.After(cur.At.Add(24*time.Hour)),
					"day %d: INVARIANT 4 FAILED — DOUBLE CHARGE on overlapping period! customer=%s prev=(tx=%s period_end=%s at=%s) cur=(tx=%s at=%s)",
					day, cid, prev.TransactionID, prevPeriodEnd.Format(time.RFC3339), prev.At.Format(time.RFC3339), cur.TransactionID, cur.At.Format(time.RFC3339))
				continue
			}
			require.Failf(h.t, "DOUBLE CHARGE",
				"day %d: INVARIANT 4 FAILED — DOUBLE CHARGE on customer %s! prev=(tx=%s sched=%s scheduled=%t ord=%s at=%s amt=%s) cur=(tx=%s sched=%s scheduled=%t ord=%s at=%s amt=%s) gap=%v",
				day, cid, prev.TransactionID, prev.ScheduleID, prev.Scheduled, prev.OrderID, prev.At.Format(time.RFC3339), prev.Amount,
				cur.TransactionID, cur.ScheduleID, cur.Scheduled, cur.OrderID, cur.At.Format(time.RFC3339), cur.Amount, gap)
		}
	}

	// 4b. Assert invoices paid more than once = 0, and zero overlapping paid subscription invoices for the same subscription.
	var multiPaidInvoices int64
	require.NoError(h.t, h.pool.QueryRow(ctx,
		`SELECT count(*) FROM (
		   SELECT invoice_id
		   FROM `+pgx.Identifier{h.schema, "payments"}.Sanitize()+`
		   WHERE merchant_id = $1
		     AND invoice_id IS NOT NULL
		     AND reversal_kind IS NULL
		     AND amount > 0
		     AND deleted_at IS NULL
		   GROUP BY invoice_id
		   HAVING count(*) > 1
		 ) dup_inv`,
		h.mid.UUID()).Scan(&multiPaidInvoices))
	require.Zero(h.t, multiPaidInvoices, "day %d: INVARIANT 4 FAILED — invoices paid more than once = %d", day, multiPaidInvoices)

	var overlappingPaidPeriods int64
	require.NoError(h.t, h.pool.QueryRow(ctx,
		`SELECT count(*)
		 FROM `+pgx.Identifier{h.schema, "invoices"}.Sanitize()+` a
		 JOIN `+pgx.Identifier{h.schema, "invoices"}.Sanitize()+` b
		   ON a.merchant_id = b.merchant_id
		  AND a.subscription_id = b.subscription_id
		  AND a.id < b.id
		 WHERE a.merchant_id = $1
		   AND a.subscription_id IS NOT NULL
		   AND a.status = 'paid' AND b.status = 'paid'
		   AND a.period_starts_at IS NOT NULL AND a.period_ends_at IS NOT NULL
		   AND b.period_starts_at IS NOT NULL AND b.period_ends_at IS NOT NULL
		   AND a.period_starts_at < b.period_ends_at
		   AND b.period_starts_at < a.period_ends_at`,
		h.mid.UUID()).Scan(&overlappingPaidPeriods))
	require.Zero(h.t, overlappingPaidPeriods, "day %d: INVARIANT 4 FAILED — overlapping paid subscription invoice periods = %d", day, overlappingPaidPeriods)

	// === INVARIANT 5: ZERO NEW DUPLICATE SUBSCRIPTIONS & B1 loser manual_rebill suppression ===
	seededDupCusts := map[uuid.UUID]bool{}
	for _, m := range h.members {
		if m.Cohort == cohortLegacyDuplicate {
			seededDupCusts[m.CustomerID.UUID()] = true
		}
	}
	dupRows, err := h.pool.Query(ctx,
		`SELECT customer_id, product_id, count(*)
		 FROM `+pgx.Identifier{h.schema, "subscriptions"}.Sanitize()+`
		 WHERE merchant_id = $1
		   AND deleted_at IS NULL
		   AND status IN ('active', 'past_due')
		 GROUP BY customer_id, product_id
		 HAVING count(*) > 1`,
		h.mid.UUID())
	require.NoError(h.t, err)
	for dupRows.Next() {
		var cid, pid uuid.UUID
		var cnt int64
		require.NoError(h.t, dupRows.Scan(&cid, &pid, &cnt))
		if seededDupCusts[cid] {
			require.LessOrEqual(h.t, cnt, int64(2), "day %d: seeded legacy duplicate customer %s gained extra duplicate sub (count=%d)", day, cid, cnt)
		} else {
			h.t.Fatalf("day %d: INVARIANT 5 FAILED — non-legacy customer %s has %d live subscriptions on product %s", day, cid, cnt, pid)
		}
	}
	dupRows.Close()
	require.NoError(h.t, dupRows.Err())

	// Assert the 3 seeded legacy duplicate losers NEVER had a manual_rebill submitted to NMI!
	for _, m := range h.members {
		if m.Cohort != cohortLegacyDuplicate {
			continue
		}
		var submittedLoserRebills int64
		require.NoError(h.t, h.pool.QueryRow(ctx,
			`SELECT count(*) FROM `+pgx.Identifier{h.schema, "actions"}.Sanitize()+`
			 WHERE merchant_id = $1
			   AND subscription_id = $2
			   AND intent_type = 'manual_rebill'
			   AND status IN ('in_flight', 'succeeded', 'failed_terminal', 'unknown_needs_verify')`,
			h.mid.UUID(), m.LoserSubID.UUID()).Scan(&submittedLoserRebills))
		require.Zero(h.t, submittedLoserRebills, "day %d: INVARIANT 5 (B1) FAILED — legacy duplicate loser %s received %d submitted manual_rebill(s)", day, m.LoserSubID, submittedLoserRebills)
	}

	// === INVARIANT 6: ZERO HEALTHY PAYING NMI SCHEDULES DELETED OR PAUSED ===
	for _, m := range h.members {
		if !m.ProtectHealthySched || m.ScheduleID == "" {
			continue
		}
		sc := h.nmi.Schedule(m.ScheduleID)
		require.False(h.t, sc.Deleted, "day %d: INVARIANT 6 FAILED — healthy paying NMI schedule %s (cohort=%s sub=%s) was DELETED!", day, m.ScheduleID, m.Cohort, m.SubID)
		require.False(h.t, sc.Paused, "day %d: INVARIANT 6 FAILED — healthy paying NMI schedule %s (cohort=%s sub=%s) was PAUSED!", day, m.ScheduleID, m.Cohort, m.SubID)
	}

	h.stats.DailyAuditsPassed++
}

func TestLiveSimulation90DayNMIFullWrites(t *testing.T) {
	startedWall := time.Now()
	t0 := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	h := newSimHarness(t, t0)

	// Phase 0: Seed ~96 anonymized cohort customers, import while writes=readonly,
	// run Phase 1/2a/2b catch-up, verify initial state, then flip writes=full + destructive_armed=true!
	h.seedAndImportCohort(t0)

	// Initial Day 0 baseline audit.
	h.assertDailyInvariants(0, false)
	t.Logf("Phase 0 import + catch-up + Day 0 audit complete in %s (seeded=%d customers, %d NMI schedules)",
		time.Since(startedWall).Round(time.Millisecond), h.stats.SeededCustomers, h.stats.SeededNMISchedules)

	// Run 90 simulated days (2026-10-01 -> 2026-12-30) in 2x 12-hour ticks per day.
	lastReadTo := t0
	for day := 1; day <= 90; day++ {
		// === TICK 1 (Morning: +12h -> 00:00Z of next calendar day) ===
		h.clock.Advance(12 * time.Hour)
		morning := h.clock.Now()

		// Execute NMI recurring renewals due at 00:00Z (with 6h VisibilityLag active!).
		h.simulateDueRenewals(day, morning)

		// Stress-test A7 (VisibilityLag): on selected days (every 10th day), run a
		// transaction read + billing_pass DURING the 6h lag window (at +2h, before
		// scheduled renewals appear in query.php, while /v5/subscriptions already advanced).
		if day%10 == 0 && day != 35 {
			h.clock.Advance(2 * time.Hour)
			require.NoError(t, h.readNMITransactions(lastReadTo.Add(-1*time.Hour), h.clock.Now()))
			h.runBillingPass()
			h.stats.VisibilityLagChecks++
			// Advance remaining 10h to reach evening (+12h from morning).
			h.clock.Advance(10 * time.Hour)
		} else {
			// === DAY 35: Simulated transient 6-hour HTTP 503 NMI outage ===
			if day == 35 {
				outageStart := morning.Add(6 * time.Hour)   // 06:00Z
				outageEnd := outageStart.Add(6 * time.Hour) // 12:00Z
				h.clock.Advance(6 * time.Hour)
				h.nmi.SetOutage(outageEnd)
				require.True(t, h.nmi.InOutage())

				// Attempt NMI transaction read during the 503 outage -> must return an error, NOT falsely downgrade anyone!
				readErr := h.readNMITransactions(lastReadTo.Add(-2*time.Hour), h.clock.Now())
				require.Error(t, readErr, "day 35: NMI transaction read during 503 outage must fail")
				h.stats.Outage503Hits++

				// Run billing pass during outage -> must NOT falsely downgrade or cancel any healthy sub!
				h.runBillingPass()
				h.assertDailyInvariants(day, true)

				// Advance to outageEnd (12:00Z) -> NMI recovers cleanly!
				h.clock.Advance(6 * time.Hour)
				require.False(t, h.nmi.InOutage())
			} else {
				// === TICK 2 (Evening: +12h -> 12:00Z, safely past 6h VisibilityLag) ===
				h.clock.Advance(12 * time.Hour)
			}
		}

		evening := h.clock.Now()

		// Read NMI transactions window (overlap 12h so VisibilityLag-delayed renewals from morning are always ingested!).
		readFrom := lastReadTo.Add(-12 * time.Hour)
		require.NoError(t, h.readNMITransactions(readFrom, evening), "day %d ReadTransactionsWindow failed", day)
		lastReadTo = evening

		// Run customer daily actions (new signups, duplicate attempts, cutoff retries, card updates, cancels/resumes, refunds, chargebacks).
		salesBeforeActions := len(h.nmi.Sales())
		h.runDailyCustomerActions(day)

		// Drive OpenRails background work (billing_pass -> dunning, cancel_at_period_end, provider_operation outbox, customer_converge).
		h.runBillingPass()

		// Second read pass whenever a manual_rebill / card swap / webhook settled new NMI transactions.
		if len(h.nmi.Sales()) > salesBeforeActions {
			require.NoError(t, h.readNMITransactions(evening.Add(-2*time.Hour), evening), "day %d evening ReadTransactionsWindow failed", day)
			h.drainWork()
		}

		// Run STRICT daily invariants on EVERY SINGLE SIMULATED DAY (Day 1..90)!
		h.assertDailyInvariants(day, false)
		h.stats.DaysSimulated = day
		if day%15 == 0 {
			t.Logf("Day %d/90 (%s) passed in %s | approvals=%d soft=%d hard=%d dup_blocked=%d cutoff_blocked=%d",
				day, evening.Format(time.DateOnly), time.Since(startedWall).Round(time.Millisecond),
				h.stats.ScheduledApprovals, h.stats.ScheduledSoftDeclines, h.stats.ScheduledHardDeclines,
				h.stats.DuplicateRefused, h.stats.CutoffRetriesRefused)
		}
	}

	// === END-OF-SIMULATION COHORT OUTCOME ASSERTIONS ===
	ctx := t.Context()

	// 1. Cohort 2 (Annual soft decline): verify A2 — recovered active without CertaintyResumeCutoff!
	for _, m := range h.members {
		if m.Cohort != cohortAnnual199 {
			continue
		}
		var status string
		var endsAt *time.Time
		require.NoError(t, h.pool.QueryRow(ctx,
			`SELECT status, current_period_ends_at FROM `+pgx.Identifier{h.schema, "subscriptions"}.Sanitize()+` WHERE merchant_id = $1 AND id = $2`,
			h.mid.UUID(), m.SubID.UUID()).Scan(&status, &endsAt))
		require.Equal(t, "active", status, "A2: annual sub %s must remain active (no CertaintyResumeCutoff cancel)", m.SubID)
		require.NotNil(t, endsAt)
		require.True(t, endsAt.After(h.clock.Now()), "A2: annual sub %s must have future current_period_ends_at", m.SubID)
	}

	// 2. Cohort 3 (AccountUpdater expired cards): ALL 8 must still be active with live access and unpaused/undeleted schedules!
	require.GreaterOrEqual(t, h.stats.ACUExpiredApprovals, 16, "AccountUpdater cohort must have processed multiple monthly renewals across 90 days")
	for _, m := range h.members {
		if m.Cohort != cohortACUExpired {
			continue
		}
		var status string
		require.NoError(t, h.pool.QueryRow(ctx,
			`SELECT status FROM `+pgx.Identifier{h.schema, "subscriptions"}.Sanitize()+` WHERE merchant_id = $1 AND id = $2`,
			h.mid.UUID(), m.SubID.UUID()).Scan(&status))
		require.Equal(t, "active", status, "AccountUpdater sub %s must never be falsely downgraded", m.SubID)
	}

	// 3. Cohort 4 (Expired cards WITHOUT AccountUpdater):
	//    - 3 who updated cards must be active & resumed at NMI
	//    - 3 who didn't must be ended & have their NMI schedule deleted!
	for _, m := range h.members {
		if m.Cohort != cohortNoACUExpired {
			continue
		}
		var status string
		require.NoError(t, h.pool.QueryRow(ctx,
			`SELECT status FROM `+pgx.Identifier{h.schema, "subscriptions"}.Sanitize()+` WHERE merchant_id = $1 AND id = $2`,
			h.mid.UUID(), m.SubID.UUID()).Scan(&status))
		sc := h.nmi.Schedule(m.ScheduleID)
		if m.UpdateCardOnAwaiting {
			require.True(t, m.CardUpdated, "no-ACU scripted updater %s must have triggered card update", m.SubID)
			require.Equal(t, "active", status, "no-ACU card updater %s must recover to active", m.SubID)
			require.False(t, sc.Paused, "no-ACU card updater %s NMI schedule must be resumed", m.ScheduleID)
			require.False(t, sc.Deleted, "no-ACU card updater %s NMI schedule must not be deleted", m.ScheduleID)
		} else {
			require.Equal(t, "ended", status, "no-ACU non-updater %s must end after dunning expiry", m.SubID)
			require.True(t, sc.Deleted, "no-ACU non-updater %s NMI schedule must be deleted after ending", m.ScheduleID)
			h.stats.PausedThenEnded++
		}
	}

	// 4. Cohort 5 (resumed_backlog): verify recoveries occurred!
	for _, m := range h.members {
		if m.Cohort != cohortResumedBacklog {
			continue
		}
		var status string
		require.NoError(t, h.pool.QueryRow(ctx,
			`SELECT status FROM `+pgx.Identifier{h.schema, "subscriptions"}.Sanitize()+` WHERE merchant_id = $1 AND id = $2`,
			h.mid.UUID(), m.SubID.UUID()).Scan(&status))
		if status == "active" {
			h.stats.DunningRecoveries++
		}
	}
	require.GreaterOrEqual(t, h.stats.DunningRecoveries, 4, "resumed_backlog cohort must record dunning recoveries")

	// 5. Cohort 8 (cancel_at_period_end): ALL 4 must have ended cleanly!
	for _, m := range h.members {
		if m.Cohort != cohortCancelAtPeriod {
			continue
		}
		var status string
		require.NoError(t, h.pool.QueryRow(ctx,
			`SELECT status FROM `+pgx.Identifier{h.schema, "subscriptions"}.Sanitize()+` WHERE merchant_id = $1 AND id = $2`,
			h.mid.UUID(), m.SubID.UUID()).Scan(&status))
		require.Equal(t, "ended", status, "cancel_at_period_end sub %s must transition to ended on expiry", m.SubID)
		h.stats.CancelPeriodEndEnded++
	}

	// Verify OpenRails' own dunning manual_rebill actions actually executed & succeeded on NMI schedules!
	require.NoError(t, h.pool.QueryRow(ctx,
		`SELECT count(*) FROM `+pgx.Identifier{h.schema, "actions"}.Sanitize()+`
		 WHERE merchant_id = $1 AND intent_type = 'manual_rebill' AND status = 'succeeded'`,
		h.mid.UUID()).Scan(&h.stats.ManualRebillsSucceeded))
	require.Positive(t, h.stats.ManualRebillsSucceeded, "OpenRails dunning must actively execute and succeed manual_rebill recoveries on month-based NMI schedules")

	// 6. Verify adversarial defenses actually fired!
	require.Positive(t, h.stats.DuplicateAttempts, "must have executed duplicate checkout attempts")
	require.Equal(t, h.stats.DuplicateAttempts, h.stats.DuplicateRefused, "100% of duplicate checkout attempts must be refused")
	require.Positive(t, h.stats.CutoffRetriesAttempted, "must have executed customer retry attempts inside 72h cutoff")
	require.Equal(t, h.stats.CutoffRetriesAttempted, h.stats.CutoffRetriesRefused, "100% of 72h cutoff retries must be refused")
	require.Equal(t, 1, h.stats.Outage503Hits, "Day 35 503 outage must have been exercised")
	require.GreaterOrEqual(t, h.stats.VisibilityLagChecks, 8, "VisibilityLag checks must have been exercised")
	require.Empty(t, h.nmi.Unexpected(), "nmimock must have zero unmodeled requests")

	elapsed := time.Since(startedWall)
	t.Logf("=== 90-DAY NMI LIVE SIMULATION COMPLETE (0 VIOLATIONS) ===")
	t.Logf("Runtime: %s | Days: %d | Daily Audits Passed: %d", elapsed.Round(time.Millisecond), h.stats.DaysSimulated, h.stats.DailyAuditsPassed)
	t.Logf("Seeded Customers: %d | Seeded NMI Schedules: %d | New Signups (Engine): %d", h.stats.SeededCustomers, h.stats.SeededNMISchedules, h.stats.NewSignups)
	t.Logf("Scheduled Renewals: approved=%d (ACU expired=%d) soft_declines=%d hard_declines=%d",
		h.stats.ScheduledApprovals, h.stats.ACUExpiredApprovals, h.stats.ScheduledSoftDeclines, h.stats.ScheduledHardDeclines)
	t.Logf("Dunning & Lifecycle: manual_rebills_succeeded=%d resumed_backlog_recoveries=%d paused_then_resumed=%d paused_then_ended=%d cape_ended=%d vol_cancels=%d vol_resumes=%d",
		h.stats.ManualRebillsSucceeded, h.stats.DunningRecoveries, h.stats.PausedThenResumed, h.stats.PausedThenEnded, h.stats.CancelPeriodEndEnded, h.stats.VoluntaryCancels, h.stats.VoluntaryResumes)
	t.Logf("Adversarial & Resilience: dup_blocked=%d/%d cutoff_retries_blocked=%d/%d refunds=%d chargebacks=%d outage_503=%d visibility_lag_checks=%d",
		h.stats.DuplicateRefused, h.stats.DuplicateAttempts, h.stats.CutoffRetriesRefused, h.stats.CutoffRetriesAttempted,
		h.stats.RefundsIssued, h.stats.ChargebacksDelivered, h.stats.Outage503Hits, h.stats.VisibilityLagChecks)
}
