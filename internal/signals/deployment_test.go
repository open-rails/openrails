package signals

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/incidents"
)

func TestDeploymentIncidentTypesRegistered(t *testing.T) {
	for _, name := range []string{incidents.DeploymentPortalDegraded, incidents.DeploymentPaymentsFailing} {
		typ, ok := incidents.Lookup(name)
		if !ok {
			t.Fatalf("incident type %s is not registered", name)
		}
		if typ.Severity != incidents.Critical {
			t.Errorf("%s severity = %q, want %q", name, typ.Severity, incidents.Critical)
		}
		if typ.Audience != incidents.AudienceOps {
			t.Errorf("%s audience = %q, want %q", name, typ.Audience, incidents.AudienceOps)
		}
		if !typ.Deployment {
			t.Errorf("%s Deployment = false, want true", name)
		}
		if typ.Resolver != incidents.ByCondition {
			t.Errorf("%s resolver = %q, want %q", name, typ.Resolver, incidents.ByCondition)
		}
	}
}

func TestFastRulesSubset(t *testing.T) {
	got := map[string]bool{}
	for _, r := range FastRules() {
		got[r.Name] = true
	}
	for _, want := range []string{"system_errors", "portal_client_failures"} {
		if !got[want] {
			t.Errorf("FastRules missing %q", want)
		}
	}
	if len(got) != 2 {
		t.Errorf("FastRules has %d rules, want 2: %v", len(got), got)
	}
}

func TestDeploymentPortalThresholds(t *testing.T) {
	cases := []struct {
		name      string
		reading   deploymentPortalReading
		wantRaise bool
		wantClear bool
	}{
		{
			name:      "multi-merchant triggers even when each merchant below per-merchant threshold",
			reading:   deploymentPortalReading{Driver: "collect_js", Reason: "elements_mount_timeout", TotalFailures: 5, DistinctMerchants: 2},
			wantRaise: true,
			wantClear: false,
		},
		{
			name:      "multi-merchant below 5 total does not raise",
			reading:   deploymentPortalReading{Driver: "collect_js", Reason: "elements_mount_timeout", TotalFailures: 4, DistinctMerchants: 2},
			wantRaise: false,
			wantClear: false,
		},
		{
			name:      "single merchant below fallback threshold (14) does not raise",
			reading:   deploymentPortalReading{Driver: "stripe_elements", Reason: "elements_script_failed", TotalFailures: 14, DistinctMerchants: 1},
			wantRaise: false,
			wantClear: false,
		},
		{
			name:      "single merchant fallback threshold (15) raises",
			reading:   deploymentPortalReading{Driver: "stripe_elements", Reason: "elements_script_failed", TotalFailures: 15, DistinctMerchants: 1},
			wantRaise: true,
			wantClear: false,
		},
		{
			name:      "2 failures holds open incident",
			reading:   deploymentPortalReading{Driver: "iframe", Reason: "iframe_load_timeout", TotalFailures: 2, DistinctMerchants: 1},
			wantRaise: false,
			wantClear: false,
		},
		{
			name:      "1 failure clears open incident",
			reading:   deploymentPortalReading{Driver: "iframe", Reason: "iframe_load_timeout", TotalFailures: 1, DistinctMerchants: 1},
			wantRaise: false,
			wantClear: true,
		},
		{
			name:      "0 failures clears open incident",
			reading:   deploymentPortalReading{},
			wantRaise: false,
			wantClear: true,
		},
	}
	for _, tc := range cases {
		if got := tc.reading.shouldRaise(); got != tc.wantRaise {
			t.Errorf("%s: shouldRaise() = %v, want %v", tc.name, got, tc.wantRaise)
		}
		if got := tc.reading.shouldClear(); got != tc.wantClear {
			t.Errorf("%s: shouldClear() = %v, want %v", tc.name, got, tc.wantClear)
		}
	}
}

func TestDeploymentPaymentsThresholds(t *testing.T) {
	cases := []struct {
		name      string
		reading   deploymentRailReading
		wantRaise bool
		wantClear bool
	}{
		{
			name:      "multi-merchant triggers at >=20 total and >5% error rate even when each merchant <20",
			reading:   deploymentRailReading{Rail: "nmi", Total: 20, ErrorCount: 2, DistinctMerchants: 2},
			wantRaise: true,
			wantClear: false,
		},
		{
			name:      "below MinVolume 20 does not raise",
			reading:   deploymentRailReading{Rail: "nmi", Total: 19, ErrorCount: 10, DistinctMerchants: 3},
			wantRaise: false,
			wantClear: false,
		},
		{
			name:      "exact 5% boundary (1/20) does not raise",
			reading:   deploymentRailReading{Rail: "nmi", Total: 20, ErrorCount: 1, DistinctMerchants: 2},
			wantRaise: false,
			wantClear: true,
		},
		{
			name:      "single merchant at 15% boundary (3/20) does not raise",
			reading:   deploymentRailReading{Rail: "stripe", Total: 20, ErrorCount: 3, DistinctMerchants: 1},
			wantRaise: false,
			wantClear: false,
		},
		{
			name:      "single merchant fallback >15% (4/20) raises",
			reading:   deploymentRailReading{Rail: "stripe", Total: 20, ErrorCount: 4, DistinctMerchants: 1},
			wantRaise: true,
			wantClear: false,
		},
		{
			name:      "holds open incident at exact 2% with >=2 errors",
			reading:   deploymentRailReading{Rail: "nmi", Total: 100, ErrorCount: 2, DistinctMerchants: 2},
			wantRaise: false,
			wantClear: false,
		},
		{
			name:      "clears open incident when error_rate < 2%",
			reading:   deploymentRailReading{Rail: "nmi", Total: 200, ErrorCount: 3, DistinctMerchants: 2},
			wantRaise: false,
			wantClear: true,
		},
		{
			name:      "clears open incident when error_count < 2 even if rate >= 2%",
			reading:   deploymentRailReading{Rail: "nmi", Total: 25, ErrorCount: 1, DistinctMerchants: 1},
			wantRaise: false,
			wantClear: true,
		},
		{
			name:      "clears open incident when zero traffic",
			reading:   deploymentRailReading{},
			wantRaise: false,
			wantClear: true,
		},
	}
	for _, tc := range cases {
		if got := tc.reading.shouldRaise(); got != tc.wantRaise {
			t.Errorf("%s: shouldRaise() = %v, want %v", tc.name, got, tc.wantRaise)
		}
		if got := tc.reading.shouldClear(); got != tc.wantClear {
			t.Errorf("%s: shouldClear() = %v, want %v", tc.name, got, tc.wantClear)
		}
	}
}

func TestEvaluateDeploymentRaisesHoldsAndClears(t *testing.T) {
	now := time.Date(2026, time.December, 6, 15, 30, 0, 0, time.UTC)

	t.Run("multi-merchant and single-merchant raises", func(t *testing.T) {
		tx := &fakeDeploymentTx{
			portalRows: []deploymentPortalReading{
				// Multi-merchant trigger: 2 merchants, 5 total (each merchant < 5).
				{Driver: "collect_js", Reason: "elements_mount_timeout", TotalFailures: 5, DistinctMerchants: 2},
				// Single-merchant fallback trigger: 1 merchant, 15 total.
				{Driver: "iframe", Reason: "csp_blocked", TotalFailures: 15, DistinctMerchants: 1},
				// Below threshold: should not raise.
				{Driver: "stripe_elements", Reason: "elements_script_failed", TotalFailures: 4, DistinctMerchants: 2},
			},
			railRows: []deploymentRailReading{
				// Multi-merchant trigger: 20 attempts across 2 merchants, 2 errors (10% > 5%).
				{Rail: "nmi", Total: 20, ErrorCount: 2, DistinctMerchants: 2},
				// Single-merchant fallback trigger: 20 attempts, 4 errors (20% > 15%).
				{Rail: "stripe", Total: 20, ErrorCount: 4, DistinctMerchants: 1},
				// Below threshold: 100 attempts, 3 errors (3% <= 5%), 3 merchants.
				{Rail: "ccbill", Total: 100, ErrorCount: 3, DistinctMerchants: 3},
			},
		}
		if err := evaluateDeployment(context.Background(), gen.New(tx), now); err != nil {
			t.Fatalf("evaluateDeployment: %v", err)
		}

		wantRaised := map[string]bool{
			incidents.DeploymentPortalDegraded + "|collect_js:elements_mount_timeout": true,
			incidents.DeploymentPortalDegraded + "|iframe:csp_blocked":                true,
			incidents.DeploymentPaymentsFailing + "|nmi":                              true,
			incidents.DeploymentPaymentsFailing + "|stripe":                           true,
		}
		if len(tx.raised) != len(wantRaised) {
			t.Fatalf("raised = %v, want %v", tx.raised, wantRaised)
		}
		for k := range wantRaised {
			if !tx.raised[k] {
				t.Errorf("expected raise %q, got %v", k, tx.raised)
			}
		}
		if len(tx.resolved) != 0 {
			t.Errorf("unexpected resolves: %v", tx.resolved)
		}
	})

	t.Run("hysteresis holds open incidents and clears recovered ones", func(t *testing.T) {
		tx := &fakeDeploymentTx{
			portalRows: []deploymentPortalReading{
				// 3 failures: below raise (5), above clear (<2) -> holds open.
				{Driver: "collect_js", Reason: "elements_mount_timeout", TotalFailures: 3, DistinctMerchants: 2},
				// 1 failure: below clear (<2) -> resolves.
				{Driver: "iframe", Reason: "csp_blocked", TotalFailures: 1, DistinctMerchants: 1},
			},
			railRows: []deploymentRailReading{
				// 100 attempts, 3 errors (3% >= 2%, >=2 errors) -> holds open.
				{Rail: "nmi", Total: 100, ErrorCount: 3, DistinctMerchants: 2},
				// 200 attempts, 3 errors (1.5% < 2%) -> resolves.
				{Rail: "stripe", Total: 200, ErrorCount: 3, DistinctMerchants: 2},
			},
			openSubjects: map[string][]string{
				incidents.DeploymentPortalDegraded:  {"collect_js:elements_mount_timeout", "iframe:csp_blocked", "page:page_boot_failed"},
				incidents.DeploymentPaymentsFailing: {"nmi", "stripe", "solana_pay"},
			},
		}
		if err := evaluateDeployment(context.Background(), gen.New(tx), now); err != nil {
			t.Fatalf("evaluateDeployment: %v", err)
		}
		if len(tx.raised) != 0 {
			t.Errorf("unexpected raises: %v", tx.raised)
		}
		wantResolved := map[string]bool{
			incidents.DeploymentPortalDegraded + "|iframe:csp_blocked":    true,
			incidents.DeploymentPortalDegraded + "|page:page_boot_failed": true,
			incidents.DeploymentPaymentsFailing + "|stripe":               true,
			incidents.DeploymentPaymentsFailing + "|solana_pay":           true,
		}
		if len(tx.resolved) != len(wantResolved) {
			t.Fatalf("resolved = %v, want %v", tx.resolved, wantResolved)
		}
		for k := range wantResolved {
			if !tx.resolved[k] {
				t.Errorf("expected resolve %q, got %v", k, tx.resolved)
			}
		}
	})
}

func TestParseDeploymentHealthWindow(t *testing.T) {
	for _, tc := range []struct {
		in       string
		wantLbl  string
		wantDur  time.Duration
		wantFail bool
	}{
		{"", "24h", 24 * time.Hour, false},
		{"24h", "24h", 24 * time.Hour, false},
		{"1h", "1h", time.Hour, false},
		{"7d", "7d", 7 * 24 * time.Hour, false},
		{"30d", "", 0, true},
		{"invalid", "", 0, true},
	} {
		lbl, dur, err := ParseDeploymentHealthWindow(tc.in)
		if tc.wantFail {
			if err == nil {
				t.Errorf("ParseDeploymentHealthWindow(%q) succeeded, want error", tc.in)
			}
			continue
		}
		if err != nil || lbl != tc.wantLbl || dur != tc.wantDur {
			t.Errorf("ParseDeploymentHealthWindow(%q) = (%q, %s, %v), want (%q, %s, nil)", tc.in, lbl, dur, err, tc.wantLbl, tc.wantDur)
		}
	}
}

func TestDeploymentPaymentHealthRollup(t *testing.T) {
	now := time.Date(2026, time.December, 6, 15, 0, 0, 0, time.UTC)
	mid := uuid.New()
	tx := &fakeDeploymentTx{
		healthRails: []billing.DeploymentRailHealth{
			{Rail: billing.RailNMI, Attempts: 40, Approved: 30, Declined: 5, Refused: 1, Errors: 4, AffectedMerchants: 2},
		},
		healthPortal: []billing.DeploymentPortalFailureSummary{
			{Driver: billing.PortalFailureDriverCollectJS, Reason: billing.PortalFailureElementsMountTimeout, Failures: 9, AffectedMerchants: 3},
		},
		healthFunnel: []billing.DeploymentSurfaceFunnel{
			{Surface: billing.PortalFailureSurfaceEmbedded, Created: 100, Opened: 80, Submitted: 60, Paid: 50},
		},
		healthMerchants: []billing.DeploymentDegradedMerchant{
			{MerchantID: billing.MerchantID(mid), MerchantSlug: "acme", Attempts: 20, Errors: 4, PortalFailures: 5},
		},
	}
	res, err := DeploymentPaymentHealthWithQueries(context.Background(), gen.New(tx), now, "1h")
	if err != nil {
		t.Fatalf("DeploymentPaymentHealthWithQueries: %v", err)
	}
	if res.Window.Last != "1h" || !res.Window.To.Equal(now) || !res.Window.From.Equal(now.Add(-time.Hour)) {
		t.Fatalf("unexpected window: %+v", res.Window)
	}
	if len(res.Rails) != 1 || res.Rails[0].ErrorRate != 0.1 || res.Rails[0].AffectedMerchants != 2 {
		t.Fatalf("unexpected rails: %+v", res.Rails)
	}
	if len(res.PortalFailures) != 1 || res.PortalFailures[0].Failures != 9 {
		t.Fatalf("unexpected portal failures: %+v", res.PortalFailures)
	}
	if len(res.CheckoutFunnel) != 1 || res.CheckoutFunnel[0].SubmissionRate != 0.75 {
		t.Fatalf("unexpected checkout funnel: %+v", res.CheckoutFunnel)
	}
	if len(res.DegradedMerchants) != 1 || res.DegradedMerchants[0].ErrorRate != 0.2 || res.DegradedMerchants[0].MerchantSlug != "acme" {
		t.Fatalf("unexpected degraded merchants: %+v", res.DegradedMerchants)
	}
}

// fakeDeploymentTx implements pgx.Tx for database-free deployment signal and
// health query unit tests.
type fakeDeploymentTx struct {
	portalRows      []deploymentPortalReading
	railRows        []deploymentRailReading
	openSubjects    map[string][]string
	healthRails     []billing.DeploymentRailHealth
	healthPortal    []billing.DeploymentPortalFailureSummary
	healthFunnel    []billing.DeploymentSurfaceFunnel
	healthMerchants []billing.DeploymentDegradedMerchant

	raised   map[string]bool
	resolved map[string]bool
}

func (f *fakeDeploymentTx) Begin(context.Context) (pgx.Tx, error) { return f, nil }
func (f *fakeDeploymentTx) Commit(context.Context) error          { return nil }
func (f *fakeDeploymentTx) Rollback(context.Context) error        { return nil }
func (f *fakeDeploymentTx) Conn() *pgx.Conn                       { return nil }
func (f *fakeDeploymentTx) LargeObjects() pgx.LargeObjects        { return pgx.LargeObjects{} }
func (f *fakeDeploymentTx) SendBatch(context.Context, *pgx.Batch) pgx.BatchResults {
	return nil
}
func (f *fakeDeploymentTx) Prepare(context.Context, string, string) (*pgconn.StatementDescription, error) {
	return nil, nil
}
func (f *fakeDeploymentTx) CopyFrom(context.Context, pgx.Identifier, []string, pgx.CopyFromSource) (int64, error) {
	return 0, nil
}
func (f *fakeDeploymentTx) Exec(_ context.Context, _ string, _ ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}

func (f *fakeDeploymentTx) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	switch {
	case strings.Contains(sql, "FROM billing.signal_counts") && strings.Contains(sql, "total_failures"):
		rows := make([][]any, 0, len(f.portalRows))
		for _, r := range f.portalRows {
			rows = append(rows, []any{r.Driver, r.Reason, r.TotalFailures, r.DistinctMerchants})
		}
		return &sliceRows{rows: rows}, nil
	case strings.Contains(sql, "FROM billing.payment_attempts") && strings.Contains(sql, "error_count"):
		rows := make([][]any, 0, len(f.railRows))
		for _, r := range f.railRows {
			rows = append(rows, []any{r.Rail, r.Total, r.ErrorCount, r.DistinctMerchants})
		}
		return &sliceRows{rows: rows}, nil
	case strings.Contains(sql, "FROM billing.incidents") && strings.Contains(sql, "merchant_id IS NULL"):
		typ, _ := args[0].(string)
		rows := make([][]any, 0, len(f.openSubjects[typ]))
		for _, s := range f.openSubjects[typ] {
			rows = append(rows, []any{s})
		}
		return &sliceRows{rows: rows}, nil
	case strings.Contains(sql, "ResolveIncidentOf"):
		if f.resolved == nil {
			f.resolved = map[string]bool{}
		}
		typ, _ := args[0].(string)
		subj, _ := args[1].(string)
		f.resolved[typ+"|"+subj] = true
		return &sliceRows{}, nil
	case strings.Contains(sql, "FROM billing.payment_attempts") && strings.Contains(sql, "AS approved"):
		rows := make([][]any, 0, len(f.healthRails))
		for _, r := range f.healthRails {
			rows = append(rows, []any{string(r.Rail), r.Attempts, r.Approved, r.Declined, r.Refused, r.Errors, r.AffectedMerchants})
		}
		return &sliceRows{rows: rows}, nil
	case strings.Contains(sql, "FROM billing.signal_counts") && strings.Contains(sql, "AS failures"):
		rows := make([][]any, 0, len(f.healthPortal))
		for _, r := range f.healthPortal {
			rows = append(rows, []any{string(r.Driver), string(r.Reason), r.Failures, r.AffectedMerchants})
		}
		return &sliceRows{rows: rows}, nil
	case strings.Contains(sql, "FROM billing.checkout_sessions"):
		rows := make([][]any, 0, len(f.healthFunnel))
		for _, r := range f.healthFunnel {
			rows = append(rows, []any{string(r.Surface), r.Created, r.Opened, r.Submitted, r.Paid})
		}
		return &sliceRows{rows: rows}, nil
	case strings.Contains(sql, "FROM billing.merchants m"):
		rows := make([][]any, 0, len(f.healthMerchants))
		for _, r := range f.healthMerchants {
			rows = append(rows, []any{r.MerchantID.UUID(), r.MerchantSlug, r.Attempts, r.Errors, r.PortalFailures})
		}
		return &sliceRows{rows: rows}, nil
	default:
		return &sliceRows{}, nil
	}
}

func (f *fakeDeploymentTx) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	switch {
	case strings.Contains(sql, "GetIncidentByIdentity"):
		return errScanRow{err: pgx.ErrNoRows}
	case strings.Contains(sql, "InsertIncident"):
		if f.raised == nil {
			f.raised = map[string]bool{}
		}
		// InsertIncident args: 0=merchant_id, 1=type, 2=psp_id, 3=subject, 4=severity, 5=needs_person, ...
		if args[0] != nil {
			if ptr, ok := args[0].(*uuid.UUID); !ok || ptr != nil {
				panic("expected deployment incident with nil merchant_id")
			}
		}
		typ, _ := args[1].(string)
		subj, _ := args[3].(string)
		sev, _ := args[4].(string)
		f.raised[typ+"|"+subj] = true
		return incidentRow{
			inc: gen.BillingIncident{
				ID:          uuid.New(),
				Type:        typ,
				Subject:     subj,
				Severity:    sev,
				State:       incidents.StateOpen,
				NeedsPerson: true,
				Episode:     1,
			},
		}
	case strings.Contains(sql, "CountOpenIncidentItems"):
		return singleInt32Row{v: 0}
	default:
		return errScanRow{err: pgx.ErrNoRows}
	}
}

type errScanRow struct{ err error }

func (r errScanRow) Scan(...any) error { return r.err }

type singleInt32Row struct{ v int32 }

func (r singleInt32Row) Scan(dest ...any) error {
	*(dest[0].(*int32)) = r.v
	return nil
}

type incidentRow struct{ inc gen.BillingIncident }

func (r incidentRow) Scan(dest ...any) error {
	// BillingIncident columns in InsertIncident RETURNING *:
	// 0:ID, 1:MerchantID, 2:Type, 3:Rail, 4:PspID, 5:Subject, 6:Severity, 7:State,
	// 8:NeedsPerson, 9:Episode, 10:Action, 11:Evidence, 12:ItemsDropped, 13:OpenedAt,
	// 14:LastSeenAt, 15:ResolvedAt, 16:ResolvedBy, 17:Reason, 18:ExpiresAt,
	// 19:AcknowledgedAt, 20:AcknowledgedBy, 21:SnoozedUntil, 22:SnoozedBy,
	// 23:LastSeenRun, 24:ImportID, 25:CreatedAt, 26:UpdatedAt
	*(dest[0].(*uuid.UUID)) = r.inc.ID
	*(dest[1].(**uuid.UUID)) = r.inc.MerchantID
	*(dest[2].(*string)) = r.inc.Type
	*(dest[5].(*string)) = r.inc.Subject
	*(dest[6].(*string)) = r.inc.Severity
	*(dest[7].(*string)) = r.inc.State
	*(dest[8].(*bool)) = r.inc.NeedsPerson
	*(dest[9].(*int32)) = r.inc.Episode
	return nil
}

type sliceRows struct {
	pgx.Rows
	rows [][]any
	idx  int
}

func (s *sliceRows) Close()                                       {}
func (s *sliceRows) Err() error                                   { return nil }
func (s *sliceRows) CommandTag() pgconn.CommandTag                { return pgconn.CommandTag{} }
func (s *sliceRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (s *sliceRows) Next() bool {
	if s.idx >= len(s.rows) {
		return false
	}
	s.idx++
	return true
}
func (s *sliceRows) Scan(dest ...any) error {
	row := s.rows[s.idx-1]
	for i, d := range dest {
		switch ptr := d.(type) {
		case *string:
			*ptr = row[i].(string)
		case *int64:
			*ptr = row[i].(int64)
		case *uuid.UUID:
			*ptr = row[i].(uuid.UUID)
		}
	}
	return nil
}
