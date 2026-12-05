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
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/open-rails/helpers/notify"
	"github.com/open-rails/helpers/notify/webhook"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/notice"
)

type circuitKey struct {
	merchant uuid.UUID
	endpoint string
}

type circuitState struct {
	digest    *string
	failures  int32
	openedAt  time.Time
	nextCall  time.Time
	lastProbe string
}

// routerTestTx simulates billing.notice_circuits and incidents item clearing
// in memory for unit tests without requiring Postgres.
type routerTestTx struct {
	pgx.Tx

	mu           sync.Mutex
	circuits     map[circuitKey]circuitState
	clearedItems []clearedItemCall
}

type clearedItemCall struct {
	merchant *uuid.UUID
	typ      string
	keys     []string
}

func newRouterTestTx() *routerTestTx {
	return &routerTestTx{circuits: map[circuitKey]circuitState{}}
}

func (tx *routerTestTx) setCircuit(merchantID uuid.UUID, endpoint string, digest *string, nextCall time.Time) {
	tx.mu.Lock()
	defer tx.mu.Unlock()
	var d *string
	if digest != nil {
		cp := *digest
		d = &cp
	}
	tx.circuits[circuitKey{merchant: merchantID, endpoint: endpoint}] = circuitState{
		digest:    d,
		failures:  1,
		openedAt:  time.Now().Add(-time.Minute),
		nextCall:  nextCall,
		lastProbe: "ntf_prior",
	}
}

func (tx *routerTestTx) hasCircuit(merchantID uuid.UUID, endpoint string) bool {
	tx.mu.Lock()
	defer tx.mu.Unlock()
	_, ok := tx.circuits[circuitKey{merchant: merchantID, endpoint: endpoint}]
	return ok
}

func (tx *routerTestTx) clearedSnapshot() []clearedItemCall {
	tx.mu.Lock()
	defer tx.mu.Unlock()
	return slices.Clone(tx.clearedItems)
}

func (tx *routerTestTx) Begin(context.Context) (pgx.Tx, error) { return tx, nil }
func (tx *routerTestTx) Commit(context.Context) error          { return nil }
func (tx *routerTestTx) Rollback(context.Context) error        { return nil }

func sameDigest(a, b *string) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func (tx *routerTestTx) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	tx.mu.Lock()
	defer tx.mu.Unlock()
	switch {
	case strings.Contains(sql, "-- name: CloseNoticeCircuit :execrows"),
		strings.Contains(sql, "-- name: DeleteNoticeCircuit :execrows"):
		mid := args[0].(uuid.UUID)
		endpoint := args[1].(string)
		digest, _ := args[2].(*string)
		key := circuitKey{merchant: mid, endpoint: endpoint}
		st, ok := tx.circuits[key]
		if !ok || !sameDigest(st.digest, digest) {
			return pgconn.NewCommandTag("DELETE 0"), nil
		}
		delete(tx.circuits, key)
		return pgconn.NewCommandTag("DELETE 1"), nil
	default:
		return pgconn.CommandTag{}, nil
	}
}

func (tx *routerTestTx) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	tx.mu.Lock()
	defer tx.mu.Unlock()
	switch {
	case strings.Contains(sql, "-- name: ListNoticeCircuits :many"):
		mid := args[0].(uuid.UUID)
		var rows []gen.BillingNoticeCircuit
		for k, st := range tx.circuits {
			if k.merchant != mid {
				continue
			}
			var d *string
			if st.digest != nil {
				cp := *st.digest
				d = &cp
			}
			rows = append(rows, gen.BillingNoticeCircuit{
				MerchantID:       k.merchant,
				Endpoint:         k.endpoint,
				Digest:           d,
				OpenedAt:         st.openedAt,
				Failures:         st.failures,
				NextCallAt:       st.nextCall,
				LastProbeEventID: st.lastProbe,
			})
		}
		slices.SortFunc(rows, func(a, b gen.BillingNoticeCircuit) int {
			return strings.Compare(a.Endpoint, b.Endpoint)
		})
		return &circuitRows{rows: rows}, nil
	case strings.Contains(sql, "-- name: ListOpenItemsToClear :many"):
		typ := args[0].(string)
		keys := slices.Clone(args[1].([]string))
		var mid *uuid.UUID
		if m, ok := args[2].(*uuid.UUID); ok && m != nil {
			cp := *m
			mid = &cp
		}
		tx.clearedItems = append(tx.clearedItems, clearedItemCall{merchant: mid, typ: typ, keys: keys})
		return &emptyRows{}, nil
	default:
		return &emptyRows{}, nil
	}
}

func (tx *routerTestTx) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	tx.mu.Lock()
	defer tx.mu.Unlock()
	switch {
	case strings.Contains(sql, "-- name: SetConfig :one"):
		return scanRow(func(dest ...any) error {
			*dest[0].(*string) = ""
			return nil
		})
	case strings.Contains(sql, "-- name: AdmitNoticeCall :one"):
		probe := args[0].(string)
		yieldSeconds := args[1].(float64)
		mid := args[2].(uuid.UUID)
		endpoint := args[3].(string)
		digest, _ := args[4].(*string)
		leaseSeconds := args[5].(float64)
		key := circuitKey{merchant: mid, endpoint: endpoint}
		st, ok := tx.circuits[key]
		if !ok || !sameDigest(st.digest, digest) {
			return scanRow(func(dest ...any) error {
				*dest[0].(*bool) = true
				*dest[1].(*float64) = 0
				return nil
			})
		}
		now := time.Now()
		due := st.nextCall
		if st.lastProbe == probe {
			due = due.Add(time.Duration(yieldSeconds * float64(time.Second)))
		}
		if !due.After(now) {
			st.nextCall = now.Add(time.Duration(leaseSeconds * float64(time.Second)))
			st.lastProbe = probe
			tx.circuits[key] = st
			return scanRow(func(dest ...any) error {
				*dest[0].(*bool) = true
				*dest[1].(*float64) = 0
				return nil
			})
		}
		wait := due.Sub(now).Seconds()
		return scanRow(func(dest ...any) error {
			*dest[0].(*bool) = false
			*dest[1].(*float64) = wait
			return nil
		})
	case strings.Contains(sql, "-- name: OpenNoticeCircuit :one"):
		mid := args[0].(uuid.UUID)
		endpoint := args[1].(string)
		digest, _ := args[2].(*string)
		firstSeconds := args[3].(float64)
		probe := args[4].(string)
		key := circuitKey{merchant: mid, endpoint: endpoint}
		var d *string
		if digest != nil {
			cp := *digest
			d = &cp
		}
		now := time.Now()
		st, ok := tx.circuits[key]
		if !ok || !sameDigest(st.digest, d) {
			st = circuitState{
				digest:    d,
				failures:  1,
				openedAt:  now,
				nextCall:  now.Add(time.Duration(firstSeconds * float64(time.Second))),
				lastProbe: probe,
			}
		} else {
			st.failures++
			st.nextCall = now.Add(time.Duration(firstSeconds * float64(time.Second)))
			st.lastProbe = probe
		}
		tx.circuits[key] = st
		return scanRow(func(dest ...any) error {
			*dest[0].(*bool) = false
			*dest[1].(*float64) = firstSeconds
			return nil
		})
	default:
		return scanRow(func(...any) error {
			return fmt.Errorf("unexpected query in router test: %s", sql)
		})
	}
}

type scanRow func(dest ...any) error

func (f scanRow) Scan(dest ...any) error { return f(dest...) }

type emptyRows struct{ pgx.Rows }

func (*emptyRows) Close()                        {}
func (*emptyRows) Err() error                    { return nil }
func (*emptyRows) CommandTag() pgconn.CommandTag { return pgconn.CommandTag{} }
func (*emptyRows) Next() bool                    { return false }

type circuitRows struct {
	pgx.Rows
	rows []gen.BillingNoticeCircuit
	idx  int
}

func (*circuitRows) Close()                        {}
func (*circuitRows) Err() error                    { return nil }
func (*circuitRows) CommandTag() pgconn.CommandTag { return pgconn.CommandTag{} }
func (r *circuitRows) Next() bool {
	if r.idx >= len(r.rows) {
		return false
	}
	r.idx++
	return true
}
func (r *circuitRows) Scan(dest ...any) error {
	row := r.rows[r.idx-1]
	*dest[0].(*uuid.UUID) = row.MerchantID
	*dest[1].(*string) = row.Endpoint
	*dest[2].(**string) = row.Digest
	*dest[3].(*time.Time) = row.OpenedAt
	*dest[4].(*int32) = row.Failures
	*dest[5].(*time.Time) = row.NextCallAt
	*dest[6].(*string) = row.LastProbeEventID
	return nil
}

// fakeRiverInserter simulates River's JobListTx and JobRetryTx in memory and
// evaluates the exact merchant_id and metadata->'output'->>'endpoint' filter
// predicates built by wakeParams.
type fakeRiverInserter struct {
	mu        sync.Mutex
	jobs      map[int64]*rivertype.JobRow
	listCalls int
	retried   []int64
	lastSQL   string
	lastArgs  map[string]any
}

func newFakeRiverInserter(jobs ...*rivertype.JobRow) *fakeRiverInserter {
	m := make(map[int64]*rivertype.JobRow, len(jobs))
	for _, j := range jobs {
		cp := *j
		m[j.ID] = &cp
	}
	return &fakeRiverInserter{jobs: m}
}

func (*fakeRiverInserter) InsertTx(context.Context, pgx.Tx, river.JobArgs, *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	return nil, errors.New("unexpected InsertTx")
}

func (*fakeRiverInserter) InsertManyTx(context.Context, pgx.Tx, []river.InsertManyParams) ([]*rivertype.JobInsertResult, error) {
	return nil, errors.New("unexpected InsertManyTx")
}

func (*fakeRiverInserter) JobDeleteTx(context.Context, pgx.Tx, int64) (*rivertype.JobRow, error) {
	return nil, errors.New("unexpected JobDeleteTx")
}

func (f *fakeRiverInserter) JobListTx(_ context.Context, _ pgx.Tx, params *river.JobListParams) (*river.JobListResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listCalls++
	kinds, states, whereSQL, namedArgs := inspectJobListParams(params)
	f.lastSQL = whereSQL
	f.lastArgs = namedArgs

	wantMerchant, _ := namedArgs["merchant_id"].(string)
	wantEndpoints, hasEndpoints := namedArgs["endpoints"].([]string)

	var matched []*rivertype.JobRow
	for _, job := range f.jobs {
		if len(kinds) > 0 && !slices.Contains(kinds, job.Kind) {
			continue
		}
		if len(states) > 0 && !slices.Contains(states, job.State) {
			continue
		}
		if whereSQL != "" {
			var args struct {
				MerchantID string `json:"merchant_id"`
			}
			_ = json.Unmarshal(job.EncodedArgs, &args)
			if args.MerchantID != wantMerchant {
				continue
			}
			if hasEndpoints {
				if !strings.Contains(whereSQL, "metadata->'output'->>'endpoint' = ANY(@endpoints::text[])") {
					return nil, fmt.Errorf("unexpected where SQL: %s", whereSQL)
				}
				var meta struct {
					Output *WaitState `json:"output"`
				}
				_ = json.Unmarshal(job.Metadata, &meta)
				if meta.Output == nil || meta.Output.Endpoint == "" || !slices.Contains(wantEndpoints, meta.Output.Endpoint) {
					continue
				}
			}
		}
		cp := *job
		matched = append(matched, &cp)
	}
	slices.SortFunc(matched, func(a, b *rivertype.JobRow) int {
		if a.ID < b.ID {
			return -1
		}
		if a.ID > b.ID {
			return 1
		}
		return 0
	})
	return &river.JobListResult{Jobs: matched}, nil
}

func (f *fakeRiverInserter) JobRetryTx(_ context.Context, _ pgx.Tx, id int64) (*rivertype.JobRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	job, ok := f.jobs[id]
	if !ok {
		return nil, rivertype.ErrNotFound
	}
	if job.State != rivertype.JobStateRunning {
		job.State = rivertype.JobStateAvailable
	}
	f.retried = append(f.retried, id)
	cp := *job
	return &cp, nil
}

func (f *fakeRiverInserter) retriedIDs() []int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := slices.Clone(f.retried)
	slices.Sort(out)
	return out
}

func (f *fakeRiverInserter) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.listCalls
}

func (f *fakeRiverInserter) stateOf(id int64) rivertype.JobState {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.jobs[id].State
}

// inspectJobListParams reads river.JobListParams' unexported filter fields for
// in-memory test evaluation.
func inspectJobListParams(params *river.JobListParams) (kinds []string, states []rivertype.JobState, whereSQL string, namedArgs map[string]any) {
	v := reflect.ValueOf(params).Elem()
	readField := func(name string) any {
		f := v.FieldByName(name)
		return reflect.NewAt(f.Type(), unsafe.Pointer(f.UnsafeAddr())).Elem().Interface()
	}
	kinds = readField("kinds").([]string)
	states = readField("states").([]rivertype.JobState)
	whereField := v.FieldByName("where")
	whereVal := reflect.NewAt(whereField.Type(), unsafe.Pointer(whereField.UnsafeAddr())).Elem()
	namedArgs = map[string]any{}
	var sqlParts []string
	for i := range whereVal.Len() {
		pred := whereVal.Index(i)
		sqlParts = append(sqlParts, pred.FieldByName("SQL").String())
		argsVal := pred.FieldByName("NamedArgs")
		for _, k := range argsVal.MapKeys() {
			namedArgs[k.String()] = argsVal.MapIndex(k).Interface()
		}
	}
	return kinds, states, strings.Join(sqlParts, " AND "), namedArgs
}

func scheduledNoticeJob(id int64, merchantID uuid.UUID, meta any) *rivertype.JobRow {
	return noticeJob(id, notice.JobKind, rivertype.JobStateScheduled, merchantID, meta)
}

func noticeJob(id int64, kind string, state rivertype.JobState, merchantID uuid.UUID, meta any) *rivertype.JobRow {
	args, _ := json.Marshal(notice.Args{MerchantID: merchantID, EventID: fmt.Sprintf("ntf_%d", id), Livemode: true})
	var rawMeta []byte
	if meta == nil {
		rawMeta = []byte(`{}`)
	} else {
		rawMeta, _ = json.Marshal(meta)
	}
	return &rivertype.JobRow{
		ID:          id,
		Kind:        kind,
		State:       state,
		EncodedArgs: args,
		Metadata:    rawMeta,
	}
}

func waitMeta(endpoint string) map[string]any {
	return map[string]any{"snoozes": 1, rivertype.MetadataKeyOutput: WaitState{Endpoint: endpoint}}
}

func newTestDB(tx *routerTestTx, inserter db.RiverJobInserter) *db.DB {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	base := db.NewWithPgxTx(logger, tx)
	if inserter != nil {
		base.SetRiverJobInserter(inserter)
	}
	return base.NewWithPgxTx(tx)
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

// wake only wakes scheduled customer notice jobs belonging to the target
// merchant and waiting on the specified endpoint(s), leaving other endpoints,
// other merchants, non-endpoint snoozes (readonly / rate-capped / directory),
// and non-scheduled jobs untouched.
func TestWakeScopesToMerchantAndEndpoints(t *testing.T) {
	merchantA := uuid.New()
	merchantB := uuid.New()
	const (
		epOne = "issuer:https://one.example"
		epTwo = "issuer:https://two.example"
	)

	inserter := newFakeRiverInserter(
		scheduledNoticeJob(1, merchantA, waitMeta(epOne)),
		scheduledNoticeJob(2, merchantA, waitMeta(epOne)),
		scheduledNoticeJob(3, merchantA, waitMeta(epTwo)),                                             // other issuer endpoint
		scheduledNoticeJob(4, merchantA, waitMeta("default")),                                         // default endpoint
		scheduledNoticeJob(5, merchantA, waitMeta(HostEndpoint)),                                      // host endpoint
		scheduledNoticeJob(6, merchantA, map[string]any{"snoozes": 2}),                                // no output (e.g. readonly/rate-capped)
		scheduledNoticeJob(7, merchantA, map[string]any{"snoozes": 3, "output": WaitState{}}),         // cleared output
		scheduledNoticeJob(8, merchantB, waitMeta(epOne)),                                             // other merchant, same endpoint
		noticeJob(9, notice.JobKind, rivertype.JobStateRunning, merchantA, waitMeta(epOne)),           // running, not scheduled
		noticeJob(10, "openrails.other_job", rivertype.JobStateScheduled, merchantA, waitMeta(epOne)), // other kind
	)
	tx := newRouterTestTx()
	d := newTestDB(tx, inserter)
	ctx := merchant.WithID(context.Background(), billing.MerchantID(merchantA))

	// Empty / blank endpoints and nil merchant are no-ops without hitting River.
	if err := wakeIn(ctx, d); err != nil {
		t.Fatalf("wakeIn with no endpoints: %v", err)
	}
	if err := wakeIn(ctx, d, "", ""); err != nil {
		t.Fatalf("wakeIn with blank endpoints: %v", err)
	}
	if _, ok := wakeParams(uuid.Nil, epOne); ok {
		t.Fatal("wakeParams with nil merchant must return false")
	}
	if inserter.calls() != 0 {
		t.Fatalf("expected 0 River calls for empty wake, got %d", inserter.calls())
	}

	// Wake only merchantA's epOne jobs (deduplicating duplicate/empty entries).
	if err := wakeIn(ctx, d, epOne, "", epOne); err != nil {
		t.Fatalf("wakeIn epOne: %v", err)
	}
	if got := inserter.retriedIDs(); !slices.Equal(got, []int64{1, 2}) {
		t.Fatalf("retried jobs = %v, want [1 2]", got)
	}
	for _, asleep := range []int64{3, 4, 5, 6, 7, 8} {
		if got := inserter.stateOf(asleep); got != rivertype.JobStateScheduled {
			t.Errorf("job %d state = %s, want scheduled", asleep, got)
		}
	}
	if got := inserter.stateOf(9); got != rivertype.JobStateRunning {
		t.Errorf("job 9 state = %s, want running", got)
	}
	if got := inserter.stateOf(10); got != rivertype.JobStateScheduled {
		t.Errorf("job 10 state = %s, want scheduled", got)
	}
}

// Recovering one issuer's endpoint closes only that endpoint's circuit and
// wakes only jobs waiting on that endpoint, never clearing or poking another
// issuer's misconfigured/open circuit, another merchant's circuit, or
// non-endpoint snoozed jobs.
func TestRouterRecoveryWakesOnlyRecoveredEndpoint(t *testing.T) {
	merchantA := billing.MerchantID(uuid.New())
	merchantB := billing.MerchantID(uuid.New())
	const (
		issuerOne = "https://one.example"
		issuerTwo = "https://two.example"
		epOne     = "issuer:" + issuerOne
		epTwo     = "issuer:" + issuerTwo
	)

	var oneStatus, twoStatus int
	oneStatus = http.StatusNoContent
	twoStatus = http.StatusForbidden // misconfigured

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

	tx := newRouterTestTx()
	due := time.Now().Add(-time.Minute)
	tx.setCircuit(merchantA.UUID(), epOne, &dOne, due)
	tx.setCircuit(merchantA.UUID(), epTwo, &dTwo, due)
	tx.setCircuit(merchantA.UUID(), "default", &dDef, time.Now().Add(time.Hour))
	tx.setCircuit(merchantB.UUID(), epOne, &dOne, time.Now().Add(time.Hour))

	inserter := newFakeRiverInserter(
		scheduledNoticeJob(11, merchantA.UUID(), waitMeta(epOne)),
		scheduledNoticeJob(12, merchantA.UUID(), waitMeta(epOne)),
		scheduledNoticeJob(21, merchantA.UUID(), waitMeta(epTwo)),
		scheduledNoticeJob(31, merchantA.UUID(), waitMeta("default")),
		scheduledNoticeJob(41, merchantA.UUID(), map[string]any{"snoozes": 1, "output": WaitState{}}),
		scheduledNoticeJob(51, merchantB.UUID(), waitMeta(epOne)),
	)
	d := newTestDB(tx, inserter)
	pub := channels.Publisher(d, merchantA, nil)

	// 1. Misconfigured endpoint (epTwo -> 403) fails and wakes nothing.
	ctxTwo := notice.WithDelivery(merchant.WithID(context.Background(), merchantA), notice.Delivery{
		EventID: "ntf_probe_two",
		Issuer:  issuerTwo,
	})
	err := pub.Publish(ctxTwo, []notify.Publication{{RecipientID: uuid.NewString(), ID: "m:event:two", Sequence: 1, Kind: "openrails.receipt", CreatedAt: time.Now()}})
	var epErr *EndpointError
	if !errors.As(err, &epErr) || !epErr.Misconfigured || epErr.Endpoint != epTwo {
		t.Fatalf("expected misconfigured EndpointError for %s, got %v", epTwo, err)
	}
	if inserter.calls() != 0 {
		t.Fatalf("failed misconfigured probe must not wake jobs, got %d River calls", inserter.calls())
	}

	// 2. Recovering epOne (204) closes only epOne's circuit and wakes only merchantA's epOne jobs.
	ctxOne := notice.WithDelivery(merchant.WithID(context.Background(), merchantA), notice.Delivery{
		EventID: "ntf_probe_one",
		Issuer:  issuerOne,
	})
	if err := pub.Publish(ctxOne, []notify.Publication{{RecipientID: uuid.NewString(), ID: "m:event:one", Sequence: 2, Kind: "openrails.receipt", CreatedAt: time.Now()}}); err != nil {
		t.Fatalf("Publish on recovered epOne: %v", err)
	}
	if tx.hasCircuit(merchantA.UUID(), epOne) {
		t.Fatal("expected merchantA epOne circuit to close on recovery")
	}
	if !tx.hasCircuit(merchantA.UUID(), epTwo) {
		t.Fatal("expected merchantA misconfigured epTwo circuit to stay open")
	}
	if !tx.hasCircuit(merchantA.UUID(), "default") {
		t.Fatal("expected merchantA default circuit to stay open")
	}
	if !tx.hasCircuit(merchantB.UUID(), epOne) {
		t.Fatal("expected merchantB epOne circuit to stay open")
	}
	if got := inserter.retriedIDs(); !slices.Equal(got, []int64{11, 12}) {
		t.Fatalf("retried jobs = %v, want [11 12]", got)
	}
	for _, asleep := range []int64{21, 31, 41, 51} {
		if got := inserter.stateOf(asleep); got != rivertype.JobStateScheduled {
			t.Errorf("unrelated job %d state = %s, want scheduled", asleep, got)
		}
	}
	cleared := tx.clearedSnapshot()
	if len(cleared) != 1 || !slices.Equal(cleared[0].keys, []string{epOne}) {
		t.Fatalf("incident clear calls = %+v, want single clear for %q", cleared, epOne)
	}

	// 3. Subsequent healthy call when no circuit is open does not call wake again.
	callsBefore := inserter.calls()
	if err := pub.Publish(ctxOne, []notify.Publication{{RecipientID: uuid.NewString(), ID: "m:event:one2", Sequence: 3, Kind: "openrails.receipt", CreatedAt: time.Now()}}); err != nil {
		t.Fatalf("second Publish on healthy epOne: %v", err)
	}
	if inserter.calls() != callsBefore {
		t.Fatalf("healthy call with closed circuit must not call wake; calls %d -> %d", callsBefore, inserter.calls())
	}

	// 4. A payload refusal (notify.ErrInvalid) on an open circuit still proves the
	// endpoint is reachable: it closes only that circuit and wakes only its jobs.
	tx.setCircuit(merchantA.UUID(), epOne, &dOne, due)
	inserter.mu.Lock()
	inserter.jobs[11].State = rivertype.JobStateScheduled
	inserter.retried = nil
	inserter.mu.Unlock()
	oneStatus = http.StatusBadRequest
	err = pub.Publish(ctxOne, []notify.Publication{{RecipientID: uuid.NewString(), ID: "m:event:bad", Sequence: 4, Kind: "openrails.receipt", CreatedAt: time.Now()}})
	if !errors.Is(err, notify.ErrInvalid) {
		t.Fatalf("expected notify.ErrInvalid, got %v", err)
	}
	if tx.hasCircuit(merchantA.UUID(), epOne) {
		t.Fatal("expected epOne circuit to close on refusal")
	}
	if got := inserter.retriedIDs(); !slices.Equal(got, []int64{11}) {
		t.Fatalf("refusal recovery retried jobs = %v, want [11]", got)
	}
	if !tx.hasCircuit(merchantA.UUID(), epTwo) || inserter.stateOf(21) != rivertype.JobStateScheduled {
		t.Fatal("refusal recovery on epOne must not disturb epTwo circuit or jobs")
	}
}

// Reconfigured deletes and wakes only the endpoints whose configuration
// changed or was removed, leaving unchanged circuits, misconfigured endpoints,
// host circuits, non-endpoint snoozed jobs, and other merchants isolated.
func TestReconfiguredWakesOnlyChangedOrRemovedEndpoints(t *testing.T) {
	merchantA := billing.MerchantID(uuid.New())
	merchantB := billing.MerchantID(uuid.New())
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
	// New config: epOne secret rotated, epTwo removed, default and epThree unchanged.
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

	tx := newRouterTestTx()
	later := time.Now().Add(time.Hour)
	tx.setCircuit(merchantA.UUID(), "default", &dDef, later)
	tx.setCircuit(merchantA.UUID(), epOne, &dOne, later)
	tx.setCircuit(merchantA.UUID(), epTwo, &dTwo, later)
	tx.setCircuit(merchantA.UUID(), epThree, &dThree, later)
	tx.setCircuit(merchantA.UUID(), HostEndpoint, nil, later)
	tx.setCircuit(merchantB.UUID(), epOne, &dOne, later)

	inserter := newFakeRiverInserter(
		scheduledNoticeJob(1, merchantA.UUID(), waitMeta("default")),
		scheduledNoticeJob(2, merchantA.UUID(), waitMeta(epOne)),
		scheduledNoticeJob(3, merchantA.UUID(), waitMeta(epTwo)),
		scheduledNoticeJob(4, merchantA.UUID(), waitMeta(epThree)),
		scheduledNoticeJob(5, merchantA.UUID(), waitMeta(HostEndpoint)),
		scheduledNoticeJob(6, merchantA.UUID(), map[string]any{"snoozes": 2}),
		scheduledNoticeJob(7, merchantB.UUID(), waitMeta(epOne)),
	)
	d := newTestDB(tx, inserter)
	ctxA := merchant.WithID(context.Background(), merchantA)

	// Unchanged config does nothing.
	if err := Reconfigured(ctxA, d, oldCfg); err != nil {
		t.Fatalf("Reconfigured unchanged: %v", err)
	}
	if inserter.calls() != 0 {
		t.Fatalf("unchanged config must not query River, got %d calls", inserter.calls())
	}

	// Reconfigured with epOne rotated and epTwo removed.
	if err := Reconfigured(ctxA, d, newCfg); err != nil {
		t.Fatalf("Reconfigured changed: %v", err)
	}
	if tx.hasCircuit(merchantA.UUID(), epOne) || tx.hasCircuit(merchantA.UUID(), epTwo) {
		t.Fatal("expected changed/removed endpoint circuits to be deleted")
	}
	for _, kept := range []string{"default", epThree, HostEndpoint} {
		if !tx.hasCircuit(merchantA.UUID(), kept) {
			t.Errorf("expected unchanged/host circuit %q to remain open", kept)
		}
	}
	if !tx.hasCircuit(merchantB.UUID(), epOne) {
		t.Fatal("expected merchantB circuit to remain open")
	}
	if got := inserter.retriedIDs(); !slices.Equal(got, []int64{2, 3}) {
		t.Fatalf("retried jobs = %v, want [2 3]", got)
	}
	for _, asleep := range []int64{1, 4, 5, 6, 7} {
		if got := inserter.stateOf(asleep); got != rivertype.JobStateScheduled {
			t.Errorf("unrelated job %d state = %s, want scheduled", asleep, got)
		}
	}

	// Without a River producer, Reconfigured returns nil without error.
	dNoRiver := newTestDB(tx, nil)
	tx.setCircuit(merchantA.UUID(), epOne, &dOne, later)
	if err := Reconfigured(ctxA, dNoRiver, newCfg); err != nil {
		t.Fatalf("Reconfigured without River producer: %v", err)
	}
}

// Concurrent recoveries across independent merchants and endpoints stay
// race-free and strictly isolated under -race.
func TestRouterConcurrentRecoveryIsRaceFreeAndIsolated(t *testing.T) {
	const workers = 6
	merchants := make([]billing.MerchantID, workers)
	cfgByMerchant := make(map[billing.MerchantID]*billing.NotificationsConfig, workers)
	tx := newRouterTestTx()
	var jobs []*rivertype.JobRow
	var wantRetried []int64

	okSrv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		rw.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(okSrv.Close)
	badSrv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		rw.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(badSrv.Close)

	due := time.Now().Add(-time.Minute)
	nextID := int64(1)
	for i := range workers {
		mid := billing.MerchantID(uuid.New())
		merchants[i] = mid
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
		tx.setCircuit(mid.UUID(), "issuer:"+issuerGood, &dGood, due)
		tx.setCircuit(mid.UUID(), "issuer:"+issuerBad, &dBad, due)

		goodJobID := nextID
		nextID++
		badJobID := nextID
		nextID++
		jobs = append(jobs,
			scheduledNoticeJob(goodJobID, mid.UUID(), waitMeta("issuer:"+issuerGood)),
			scheduledNoticeJob(badJobID, mid.UUID(), waitMeta("issuer:"+issuerBad)),
		)
		wantRetried = append(wantRetried, goodJobID)
	}

	mc := &stubMerchantConfig{byID: cfgByMerchant}
	channels := NewChannels(nil, nil, func() db.MerchantConfig { return mc })
	inserter := newFakeRiverInserter(jobs...)
	d := newTestDB(tx, inserter)

	var wg sync.WaitGroup
	errs := make(chan error, workers*2)
	for i := range workers {
		mid := merchants[i]
		issuerGood := fmt.Sprintf("https://good-%d.example", i)
		issuerBad := fmt.Sprintf("https://bad-%d.example", i)
		pub := channels.Publisher(d, mid, nil)

		wg.Add(2)
		go func(idx int) {
			defer wg.Done()
			ctx := notice.WithDelivery(merchant.WithID(context.Background(), mid), notice.Delivery{
				EventID: fmt.Sprintf("ntf_good_%d", idx),
				Issuer:  issuerGood,
			})
			if err := pub.Publish(ctx, []notify.Publication{{RecipientID: uuid.NewString(), ID: fmt.Sprintf("m:good:%d", idx), Sequence: 1, Kind: "openrails.receipt", CreatedAt: time.Now()}}); err != nil {
				errs <- fmt.Errorf("good %d: %w", idx, err)
			}
		}(i)
		go func(idx int) {
			defer wg.Done()
			ctx := notice.WithDelivery(merchant.WithID(context.Background(), mid), notice.Delivery{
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

	slices.Sort(wantRetried)
	if got := inserter.retriedIDs(); !slices.Equal(got, wantRetried) {
		t.Fatalf("concurrent retried jobs = %v, want %v", got, wantRetried)
	}
	for i, mid := range merchants {
		epGood := fmt.Sprintf("issuer:https://good-%d.example", i)
		epBad := fmt.Sprintf("issuer:https://bad-%d.example", i)
		if tx.hasCircuit(mid.UUID(), epGood) {
			t.Errorf("merchant %d good circuit should be closed", i)
		}
		if !tx.hasCircuit(mid.UUID(), epBad) {
			t.Errorf("merchant %d bad circuit should remain open", i)
		}
	}
}
