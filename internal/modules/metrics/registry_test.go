package metrics

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/incidents"
)

func TestRegistry(t *testing.T) {
	var ops []string
	for _, m := range Measures {
		if !m.Internal && m.Group == GroupOps {
			ops = append(ops, m.Name)
		}
	}
	slices.Sort(ops)
	want := []string{"unconfirmed_mrr", "verification_pressure",
		"verification_pressure_age_seconds", "webhook_drift_events", "webhook_rejects", "webhook_silence_age_seconds"}
	if !slices.Equal(ops, want) {
		t.Fatalf("ops measures = %v, want %v", ops, want)
	}
	if inc := measureByName["open_incidents"]; inc == nil || inc.Internal || inc.Group != GroupBusiness {
		t.Fatalf("open_incidents = %+v, want public GroupBusiness", inc)
	}
	if em := measureByName["entry_mrr"]; em == nil || !em.Internal {
		t.Fatalf("entry_mrr = %+v, want Internal=true", em)
	}
	if ea := measureByName["entry_arpa"]; ea == nil || ea.Internal || ea.Group != GroupBusiness {
		t.Fatalf("entry_arpa = %+v, want public GroupBusiness", ea)
	}
	removed := []string{
		"entitled_customers", "repeat_topup_rate", "checkout_customers", "customer_conversion_rate",
		"checkout_submission_rate", "checkout_value", "repeat_purchase_rate", "dispute_win_rate",
		"net_expansion_rate", "plan_holders", "first_upgrade_days", "at_risk_recovery_rate",
		"card_test_attempts", "card_trying_customers", "card_trying_attempts", "purchases",
	}
	for _, name := range removed {
		if measureByName[name] != nil {
			t.Errorf("removed measure %q is still in registry", name)
		}
	}
	for _, name := range Deferred {
		if measureByName[name] != nil {
			t.Errorf("%s is deferred and live", name)
		}
	}
	rate := measureByName["rebill_rate"]
	if num := measureByName[rate.Num]; !num.Internal || !strings.Contains(num.Expr, "'approved', 'recovered'") {
		t.Errorf("rebill_rate's numerator is %q", num.Expr)
	}
	if slices.Contains(rate.Dims, "outcome") {
		t.Errorf("rebill_rate is groupable by the outcome it slices")
	}
}

// A name the registry does not serve is refused; a planned one says so.
func TestUnknownNames(t *testing.T) {
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	_, verr := ValidateAt(&Query{Measures: []string{"net_revenue", "revenue_nrr"}, Range: &QueryRange{Last: "30d"},
		Filters: map[string][]string{"attempt_kind": {"renewal"}}}, now)
	if verr == nil {
		t.Fatal("unknown names were accepted")
	}
	got := map[string]FieldError{}
	for _, fe := range verr.Errors {
		got[fe.Param] = fe
	}
	if fe := got["measures[0]"]; fe.Code != "unknown_measure" {
		t.Errorf("net_revenue: %+v", fe)
	}
	if fe := got["measures[1]"]; !strings.Contains(fe.Message, "planned") {
		t.Errorf("revenue_nrr: %+v", fe)
	}
	if fe := got["filters.attempt_kind"]; fe.Code != "unknown_filter_dimension" {
		t.Errorf("attempt_kind: %+v", fe)
	}
}

func TestQueryShape(t *testing.T) {
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct{ last, grain string }{{"45d", "day"}, {"46d", "week"}, {"26w", "week"}, {"27w", "month"}, {"1y", "month"}} {
		plan, verr := ValidateAt(&Query{Measures: []string{"rebills"}, By: []string{"time"}, Grain: "auto", Range: &QueryRange{Last: c.last}, Compare: "previous_year"}, now)
		if verr != nil {
			t.Fatalf("%s: %v", c.last, verr)
		}
		if plan.Grain != c.grain || plan.Compare != "previous_year" {
			t.Errorf("%s: grain %s compare %s, want %s", c.last, plan.Grain, plan.Compare, c.grain)
		}
	}
	if _, verr := ValidateAt(&Query{Measures: []string{"rebills", "attempts"}, Range: &QueryRange{Last: "7d"},
		Filters: map[string][]string{"outcome": {"lost"}}}, now); verr == nil || !strings.Contains(verr.Error(), `"attempts"`) {
		t.Errorf("an outcome only rebills has passed on attempts: %v", verr)
	}
	for _, e := range Schema().Examples {
		if _, verr := ValidateAt(&e.Query, now); verr != nil {
			t.Errorf("example %q: %v", e.Intent, verr)
		}
	}
}

func TestRangeYears(t *testing.T) {
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name    string
		rangeIn QueryRange
		compare string
		invalid bool
	}{
		{"last years", QueryRange{Last: "300000y"}, "", true},
		{"inclusive end", QueryRange{From: "0001-01-01", To: "9999-12-31"}, "", true},
		{"last hours", QueryRange{Last: "9999999999h"}, "", true},
		{"next hours", QueryRange{Next: "9999999999h"}, "", true},
		{"overflow last hours", QueryRange{Last: "9223372036854775807h"}, "", true},
		{"overflow next hours", QueryRange{Next: "9223372036854775807h"}, "", true},
		{"overflow last years", QueryRange{Last: "9223372036854775807y"}, "", true},
		{"overflow next days", QueryRange{Next: "9223372036854775807d"}, "", true},
		{"previous year", QueryRange{From: "0001-01-02", To: "0001-01-03"}, "previous_year", true},
		{"previous period", QueryRange{From: "0001-01-02", To: "0001-01-04"}, "previous_period", true},
		{"UTC start", QueryRange{From: "0001-01-01T00:00:00+01:00", To: "0001-01-02T00:00:00+01:00"}, "", true},
		{"UTC end", QueryRange{From: "9999-12-30T00:00:00-01:00", To: "9999-12-31T23:59:59-01:00"}, "", true},
		{"last days", QueryRange{Last: "30d"}, "", false},
		{"explicit year", QueryRange{From: "2000-01-01", To: "2000-12-31"}, "", false},
		{"first year", QueryRange{From: "0001-01-01", To: "0001-01-02"}, "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, verr := ValidateAt(&Query{Measures: []string{"cash"}, Range: &c.rangeIn, Compare: c.compare}, now)
			if !c.invalid {
				if verr != nil {
					t.Fatal(verr)
				}
				return
			}
			if verr == nil {
				t.Fatal("range outside years 1 to 9999 was accepted")
			}
			if len(verr.Errors) != 1 {
				t.Fatalf("errors = %+v", verr.Errors)
			}
			fe := verr.Errors[0]
			if fe.Code != "invalid_range" || (fe.Param != "range" && fe.Param != "range.last" && fe.Param != "range.next") || fe.Message != "range must fall within years 1 to 9999" {
				t.Fatalf("field error = %+v", fe)
			}
		})
	}
}

func TestRangeBucketLimits(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	days := strconv.Itoa(MaxBuckets) + "d"
	extraDay := strconv.Itoa(MaxBuckets+1) + "d"
	for _, c := range []struct {
		name, measure, last, grain string
		by                         []string
		invalid                    bool
	}{
		{"ungrouped boundary", "cash", days, "", nil, false},
		{"non-time grouping", "cash", extraDay, "year", []string{"currency"}, true},
		{"ungrouped long hours", "cash", "3000000h", "", nil, true},
		{"renewal recent history", "renewals_due", extraDay, "", nil, true},
		{"grouped daily boundary", "cash", days, "day", []string{"time"}, false},
		{"grouped daily overflow", "cash", extraDay, "day", []string{"time"}, true},
		{"grouped yearly long hours", "cash", "3000000h", "year", []string{"time"}, false},
		{"cohort boundary", "cohort_members", strconv.Itoa(MaxBuckets) + "m", "", nil, false},
		{"cohort overflow", "cohort_members", strconv.Itoa(MaxBuckets+1) + "m", "", nil, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			window := QueryRange{Last: c.last}
			if c.measure == "cohort_members" {
				window = QueryRange{Next: c.last}
			}
			plan, verr := ValidateAt(&Query{Measures: []string{c.measure}, By: c.by, Grain: c.grain,
				Range: &window}, now)
			if c.invalid {
				if verr == nil || len(verr.Errors) != 1 || verr.Errors[0].Code != "range_too_many_buckets" || verr.Errors[0].Param != "range" {
					t.Fatalf("want range_too_many_buckets on range, got %+v", verr)
				}
				return
			}
			if verr != nil {
				t.Fatal(verr)
			}
			if len(c.by) == 0 && len(plan.Buckets) != 0 {
				t.Fatal("ungrouped plan has output buckets")
			}
			if c.last == "3000000h" && plan.To.Unix()-plan.From.Unix() != 3000000*3600 {
				t.Fatalf("wrong resolved hourly window: %v to %v", plan.From, plan.To)
			}
		})
	}
}

// One name is one dimension: a second definition would shadow the first.
func TestDimensionNamesAreUnique(t *testing.T) {
	seen := map[string]bool{}
	for _, d := range Dimensions {
		if seen[d.Name] {
			t.Errorf("dimension %q is defined twice", d.Name)
		}
		seen[d.Name] = true
	}
}

// Every family a statement reads names its merchant: the predicate is the
// merchant scope. The event store's and the runoff read the context's
// merchant.
func TestEveryFamilyNamesItsMerchant(t *testing.T) {
	for fam, spec := range families {
		if spec.Kind != "depletion" && spec.Kind != "store" && spec.Kind != "revenue" && merchantCols[fam] == "" {
			t.Errorf("family %s names no merchant column", fam)
		}
	}
}

// Every public measure compiles, over the range and by time, each statement
// scoped to the merchant and naming every argument it binds: PostgreSQL
// cannot type one it never reads.
func TestEveryMeasureCompiles(t *testing.T) {
	now := time.Date(2026, time.November, 15, 12, 0, 0, 0, time.UTC)
	for _, m := range Measures {
		if m.Internal {
			continue
		}
		var per []string
		if m.Per != "" {
			per = []string{m.Per}
		}
		for i, q := range []Query{
			{Measures: []string{m.Name}, By: per, Range: &QueryRange{Last: "7d"}},
			{Measures: []string{m.Name}, By: append([]string{"time"}, per...), Grain: "auto", Range: &QueryRange{Last: "30d"}},
		} {
			plan, verr := ValidateAt(&q, now)
			if verr != nil {
				if i == 0 { // a measure may have no time series
					t.Errorf("%s: %v", m.Name, verr)
				}
				continue
			}
			stmts, err := compile(plan, uuid.New(), nil, delinquentSet{})
			if err != nil {
				t.Errorf("%s by %v: %v", m.Name, q.By, err)
				continue
			}
			for _, st := range stmts {
				if !regexp.MustCompile(`[a-z]+\.merchant_id = \$\d`).MatchString(st.sql) {
					t.Errorf("%s: statement over %s is not scoped to its merchant:\n%s", m.Name, st.family, st.sql)
				}
				for n := range st.args {
					if !regexp.MustCompile(`\$` + strconv.Itoa(n+1) + `\b`).MatchString(st.sql) {
						t.Errorf("%s by %v: statement over %s binds $%d and never reads it:\n%s", m.Name, q.By, st.family, n+1, st.sql)
					}
				}
			}
		}
	}
}

func TestOpenIncidentsExcludesOpsAudience(t *testing.T) {
	now := time.Date(2026, time.November, 15, 12, 0, 0, 0, time.UTC)
	plan, verr := ValidateAt(&Query{Measures: []string{"open_incidents"}, By: []string{"incident_group"}, Range: &QueryRange{Last: "1d"}}, now)
	if verr != nil {
		t.Fatal(verr)
	}
	stmts, err := Statements(plan, uuid.New())
	if err != nil {
		t.Fatal(err)
	}
	if len(stmts) != 1 {
		t.Fatalf("got %d statements, want 1", len(stmts))
	}
	sql := stmts[0].SQL
	if !strings.Contains(sql, "f.type NOT IN (") {
		t.Fatalf("open_incidents SQL does not exclude ops types:\n%s", sql)
	}
	for _, opsType := range incidents.OpsTypes() {
		if !strings.Contains(sql, "'"+opsType+"'") {
			t.Errorf("open_incidents SQL missing excluded ops type %q:\n%s", opsType, sql)
		}
	}
}

func TestOpenIncidentsGroupClassification(t *testing.T) {
	now := time.Date(2026, time.November, 15, 12, 0, 0, 0, time.UTC)
	plan, verr := ValidateAt(&Query{Measures: []string{"open_incidents"}, By: []string{"incident_group"}, Range: &QueryRange{Last: "1d"}}, now)
	if verr != nil {
		t.Fatal(verr)
	}
	stmts, err := Statements(plan, uuid.New())
	if err != nil {
		t.Fatal(err)
	}
	sql := stmts[0].SQL
	for _, want := range []string{
		incidents.AccessMissing,
		incidents.DriftStillBillingCanceled,
		incidents.DriftUnlinkedSchedule,
		incidents.AccessUnjustified,
		incidents.AccessRefunded,
		incidents.DriftProviderEnded,
		incidents.DriftDuplicateBilling,
	} {
		if !strings.Contains(sql, "'"+want+"'") {
			t.Errorf("incident_group SQL missing %q:\n%s", want, sql)
		}
	}
}

func TestSchemaForOpsFilteringAndReadsOps(t *testing.T) {
	now := time.Date(2026, time.November, 15, 12, 0, 0, 0, time.UTC)
	full := SchemaFor(true)
	biz := SchemaFor(false)

	wantOps := map[string]bool{
		"unconfirmed_mrr":                   true,
		"verification_pressure":             true,
		"verification_pressure_age_seconds": true,
		"webhook_drift_events":              true,
		"webhook_rejects":                   true,
		"webhook_silence_age_seconds":       true,
	}

	fullOps := map[string]bool{}
	for _, m := range full.Measures {
		if m.Group == GroupOps {
			fullOps[m.Name] = true
		}
	}
	if len(fullOps) != len(wantOps) {
		t.Fatalf("SchemaFor(true) ops measures = %v, want %v", fullOps, wantOps)
	}
	for name := range wantOps {
		if !fullOps[name] {
			t.Errorf("SchemaFor(true) missing ops measure %q", name)
		}
	}

	var bizHasOpenIncidents bool
	for _, m := range biz.Measures {
		if m.Group == GroupOps || wantOps[m.Name] {
			t.Errorf("SchemaFor(false) leaked ops measure %q", m.Name)
		}
		if m.Name == "open_incidents" {
			bizHasOpenIncidents = true
		}
	}
	if !bizHasOpenIncidents {
		t.Errorf("SchemaFor(false) missing merchant-audience open_incidents")
	}
	if len(full.Measures)-len(biz.Measures) != len(wantOps) {
		t.Errorf("SchemaFor(true) has %d measures, SchemaFor(false) has %d, want diff %d", len(full.Measures), len(biz.Measures), len(wantOps))
	}

	// Shared dimensions (currency, rail, psp) and time must remain in SchemaFor(false).
	bizDims := map[string]bool{}
	for _, d := range biz.Dimensions {
		bizDims[d.Name] = true
	}
	for _, wantDim := range []string{"time", "currency", "rail", "psp", "incident_group"} {
		if !bizDims[wantDim] {
			t.Errorf("SchemaFor(false) dropped business/shared dimension %q", wantDim)
		}
	}
	if bizDims["entitlement"] {
		t.Errorf("SchemaFor(false) still exposes removed entitlement dimension")
	}
	for _, ex := range biz.Examples {
		if exampleReadsOps(ex) {
			t.Errorf("SchemaFor(false) leaked ops example %q", ex.Intent)
		}
	}

	// Plan.ReadsOps()
	for name := range wantOps {
		plan, verr := ValidateAt(&Query{Measures: []string{name}, Range: &QueryRange{Last: "7d"}}, now)
		if verr != nil {
			t.Fatalf("ValidateAt(%s): %v", name, verr)
		}
		if !plan.ReadsOps() {
			t.Errorf("plan for %q: ReadsOps() = false, want true", name)
		}
	}
	mixed, verr := ValidateAt(&Query{Measures: []string{"mrr", "unconfirmed_mrr"}, Range: &QueryRange{Last: "7d"}}, now)
	if verr != nil {
		t.Fatalf("ValidateAt(mixed): %v", verr)
	}
	if !mixed.ReadsOps() {
		t.Errorf("mixed business+ops plan: ReadsOps() = false, want true")
	}
	for _, name := range []string{"mrr", "open_incidents", "entry_arpa", "card_testers", "buyers", "checkout_loss_rate", "failed_first_payments", "processing_error_rate", "merchant_refusal_rate"} {
		plan, verr := ValidateAt(&Query{Measures: []string{name}, Range: &QueryRange{Last: "7d"}}, now)
		if verr != nil {
			t.Fatalf("ValidateAt(%s): %v", name, verr)
		}
		if plan.ReadsOps() {
			t.Errorf("plan for business measure %q: ReadsOps() = true, want false", name)
		}
	}
	// Internalized entry_mrr is rejected as unknown_measure.
	if _, verr := ValidateAt(&Query{Measures: []string{"entry_mrr"}, Range: &QueryRange{Last: "7d"}}, now); verr == nil {
		t.Errorf("internalized entry_mrr was accepted by ValidateAt")
	}
}

func TestProcessingErrorAndMerchantRefusalRates(t *testing.T) {
	now := time.Date(2026, time.December, 6, 15, 30, 0, 0, time.UTC)

	for _, tc := range []struct {
		name    string
		outcome string
	}{
		{name: "processing_error_rate", outcome: "'error'"},
		{name: "merchant_refusal_rate", outcome: "'refused'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := measureByName[tc.name]
			if m == nil {
				t.Fatalf("%s missing from registry", tc.name)
			}
			if m.Internal || m.Group != GroupBusiness || m.Class != ClassRatio || m.Unit != "ratio" || m.Direction != DownIsGood {
				t.Fatalf("%s metadata = %+v, want public GroupBusiness ClassRatio ratio DownIsGood", tc.name, m)
			}
			num := measureByName[m.Num]
			den := measureByName[m.Den]
			if num == nil || !num.Internal || !strings.Contains(num.Expr, tc.outcome) {
				t.Fatalf("%s numerator = %+v, want internal measure filtering %s", tc.name, num, tc.outcome)
			}
			if den == nil || !den.Internal || !strings.Contains(den.Expr, "'approved', 'declined', 'refused', 'error'") {
				t.Fatalf("%s denominator = %+v, want internal measure covering all four outcomes", tc.name, den)
			}
			if slices.Contains(m.Dims, "outcome") {
				t.Errorf("%s should not be groupable by sliced dimension outcome", tc.name)
			}
			for _, dim := range []string{"psp", "rail", "kind"} {
				if !slices.Contains(m.Dims, dim) {
					t.Errorf("%s missing expected dimension %q", tc.name, dim)
				}
			}

			plan, verr := ValidateAt(&Query{
				Measures: []string{tc.name},
				By:       []string{"time", "psp", "rail", "kind"},
				Grain:    "hour",
				Range:    &QueryRange{Last: "24h"},
				Compare:  "previous_period",
			}, now)
			if verr != nil {
				t.Fatalf("ValidateAt(%s hourly 24h): %v", tc.name, verr)
			}
			if plan.Grain != "hour" {
				t.Errorf("plan.Grain = %q, want hour", plan.Grain)
			}
			if len(plan.Buckets) < 24 || len(plan.Buckets) > 25 {
				t.Errorf("len(plan.Buckets) = %d, want 24 or 25 for trailing 24h", len(plan.Buckets))
			}
			stmts, err := compile(plan, uuid.New(), nil, delinquentSet{})
			if err != nil {
				t.Fatalf("compile(%s): %v", tc.name, err)
			}
			if len(stmts) != 1 || stmts[0].family != FamAttempts {
				t.Fatalf("compile(%s): got %d stmts, want 1 over %s", tc.name, len(stmts), FamAttempts)
			}
			if !strings.Contains(stmts[0].sql, "date_trunc(") {
				t.Errorf("compile(%s) missing date_trunc:\n%s", tc.name, stmts[0].sql)
			}
			if !regexp.MustCompile(`a\.merchant_id = \$\d`).MatchString(stmts[0].sql) {
				t.Errorf("compile(%s) missing merchant scope:\n%s", tc.name, stmts[0].sql)
			}
			for n := range stmts[0].args {
				if !regexp.MustCompile(`\$` + strconv.Itoa(n+1) + `\b`).MatchString(stmts[0].sql) {
					t.Errorf("compile(%s) binds unused $%d:\n%s", tc.name, n+1, stmts[0].sql)
				}
			}
		})
	}

	// Alert query shape: processing_error_rate + attempts together over last 24h compiles into one FamAttempts statement.
	alertPlan, verr := ValidateAt(&Query{
		Measures: []string{"processing_error_rate", "attempts"},
		Range:    &QueryRange{Last: "24h"},
	}, now)
	if verr != nil {
		t.Fatalf("ValidateAt(alert query): %v", verr)
	}
	alertStmts, err := compile(alertPlan, uuid.New(), nil, delinquentSet{})
	if err != nil {
		t.Fatalf("compile(alert query): %v", err)
	}
	if len(alertStmts) != 1 || alertStmts[0].family != FamAttempts {
		t.Fatalf("compile(alert query): got %d stmts, want 1 over %s", len(alertStmts), FamAttempts)
	}
}

func TestRebillNumberDimension(t *testing.T) {
	now := time.Date(2026, time.December, 8, 12, 0, 0, 0, time.UTC)

	wantValues := []string{"1", "2", "3", "4", "5+"}
	for _, includeOps := range []bool{false, true} {
		sc := SchemaFor(includeOps)
		var found bool
		for _, d := range sc.Dimensions {
			if d.Name == "rebill_number" {
				found = true
				if !slices.Equal(d.Values, wantValues) {
					t.Errorf("SchemaFor(%v) rebill_number values = %v, want %v", includeOps, d.Values, wantValues)
				}
			}
		}
		if !found {
			t.Errorf("SchemaFor(%v) missing rebill_number dimension", includeOps)
		}
	}

	for _, name := range []string{"rebills", "rebill_rate", "first_try_rebill_approval_rate", "dunning_recovery_rate"} {
		m := measureByName[name]
		if m == nil {
			t.Fatalf("measure %q missing", name)
		}
		if !slices.Contains(m.Dims, "rebill_number") {
			t.Errorf("measure %q missing rebill_number dimension", name)
		}
		plan, verr := ValidateAt(&Query{
			Measures: []string{name},
			By:       []string{"rebill_number"},
			Filters:  map[string][]string{"rebill_number": {"1", "2", "5+"}},
			Range:    &QueryRange{Last: "90d"},
		}, now)
		if verr != nil {
			t.Fatalf("ValidateAt(%s by/filter rebill_number): %v", name, verr)
		}
		stmts, err := compile(plan, uuid.New(), nil, delinquentSet{})
		if err != nil {
			t.Fatalf("compile(%s): %v", name, err)
		}
		if len(stmts) != 1 || stmts[0].family != FamRebillCycles {
			t.Fatalf("compile(%s): got %d stmts, want 1 over %s", name, len(stmts), FamRebillCycles)
		}
		for n := range stmts[0].args {
			if !regexp.MustCompile(`\$` + strconv.Itoa(n+1) + `\b`).MatchString(stmts[0].sql) {
				t.Errorf("compile(%s) binds unused $%d:\n%s", name, n+1, stmts[0].sql)
			}
		}
	}

	// Non-rebill measures reject rebill_number.
	for _, name := range []string{"cash", "attempts"} {
		if _, verr := ValidateAt(&Query{
			Measures: []string{name},
			By:       []string{"rebill_number"},
			Range:    &QueryRange{Last: "30d"},
		}, now); verr == nil {
			t.Errorf("measure %q accepted rebill_number", name)
		}
	}

	// Out-of-vocabulary filter values are rejected.
	for _, bad := range []string{"0", "6", "first"} {
		if _, verr := ValidateAt(&Query{
			Measures: []string{"rebill_rate"},
			Filters:  map[string][]string{"rebill_number": {bad}},
			Range:    &QueryRange{Last: "30d"},
		}, now); verr == nil {
			t.Errorf("rebill_number filter %q was accepted", bad)
		}
	}
}

func TestRebillAndDunningRatesIncludeOpenCycles(t *testing.T) {
	for _, tc := range []struct {
		name    string
		wantNum string
		wantDen string
	}{
		{name: "rebill_rate", wantNum: "'approved', 'recovered'", wantDen: "'approved', 'recovered', 'lost', 'open'"},
		{name: "expected_rebill_rate", wantNum: "'approved', 'recovered'", wantDen: "'approved', 'recovered', 'lost', 'open'"},
		{name: "dunning_recovery_rate", wantNum: "'recovered'", wantDen: "'recovered', 'lost', 'open'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := measureByName[tc.name]
			if m == nil {
				t.Fatalf("measure %q missing", tc.name)
			}
			num := measureByName[m.Num]
			den := measureByName[m.Den]
			if num == nil || !strings.Contains(num.Expr, tc.wantNum) {
				t.Errorf("%s numerator expr = %q, want %s", tc.name, num.Expr, tc.wantNum)
			}
			if den == nil || !strings.Contains(den.Expr, tc.wantDen) {
				t.Errorf("%s denominator expr = %q, want %s (must include open to avoid right-censoring bias)", tc.name, den.Expr, tc.wantDen)
			}
		})
	}
}

func TestDunningRecoveryROIMeasures(t *testing.T) {
	now := time.Date(2026, time.December, 10, 12, 0, 0, 0, time.UTC)

	rev := measureByName["recovered_revenue"]
	if rev == nil || rev.Internal || rev.Group != GroupBusiness || rev.Class != ClassAdditive || !rev.Money || rev.Unit != UnitMoney || rev.Direction != UpIsGood {
		t.Fatalf("recovered_revenue metadata = %+v", rev)
	}
	subs := measureByName["recovered_subscriptions"]
	if subs == nil || subs.Internal || subs.Group != GroupBusiness || subs.Class != ClassDistinct || subs.Money || subs.Unit != "count" || subs.Direction != UpIsGood {
		t.Fatalf("recovered_subscriptions metadata = %+v", subs)
	}

	for _, name := range []string{"recovered_revenue", "recovered_subscriptions"} {
		m := measureByName[name]
		for _, dim := range []string{"currency", "rail", "psp", "owner", "recovered_by", "rebill_number"} {
			if !slices.Contains(m.Dims, dim) {
				t.Errorf("%s missing dimension %q", name, dim)
			}
		}
		plan, verr := ValidateAt(&Query{
			Measures: []string{name},
			By:       []string{"recovered_by"},
			Filters:  map[string][]string{"recovered_by": {"dunning_retry", "customer_retry", "updated_card", "late_provider_charge"}},
			Range:    &QueryRange{Last: "30d"},
			Compare:  "previous_period",
		}, now)
		if verr != nil {
			t.Fatalf("ValidateAt(%s): %v", name, verr)
		}
		if plan.ReadsOps() {
			t.Errorf("%s ReadsOps() = true, want false", name)
		}
		if name == "recovered_revenue" && !plan.ImplicitCurrency {
			t.Errorf("recovered_revenue without currency filter must add implicit currency grouping")
		}
		stmts, err := compile(plan, uuid.New(), nil, delinquentSet{})
		if err != nil {
			t.Fatalf("compile(%s): %v", name, err)
		}
		if len(stmts) != 1 || stmts[0].family != FamRebillCycles {
			t.Fatalf("compile(%s): got %d stmts, want 1 over %s", name, len(stmts), FamRebillCycles)
		}
		if !strings.Contains(stmts[0].sql, "cy.won_at <=") || !strings.Contains(stmts[0].sql, "cy.first_failed") {
			t.Errorf("compile(%s) missing recovered predicate:\n%s", name, stmts[0].sql)
		}
		if name == "recovered_revenue" && !strings.Contains(stmts[0].sql, "cy.won_amount") {
			t.Errorf("compile(%s) missing cy.won_amount:\n%s", name, stmts[0].sql)
		}
		if name == "recovered_subscriptions" && !strings.Contains(stmts[0].sql, "COUNT(DISTINCT cy.subscription_id)") {
			t.Errorf("compile(%s) missing COUNT(DISTINCT cy.subscription_id):\n%s", name, stmts[0].sql)
		}
	}

	// Both ROI measures compile together into a single FamRebillCycles query.
	combined, verr := ValidateAt(&Query{
		Measures: []string{"dunning_recovery_rate", "recovered_subscriptions", "recovered_revenue"},
		By:       []string{"recovered_by"},
		Range:    &QueryRange{Last: "30d"},
	}, now)
	if verr != nil {
		t.Fatalf("ValidateAt(combined ROI): %v", verr)
	}
	stmts, err := compile(combined, uuid.New(), nil, delinquentSet{})
	if err != nil {
		t.Fatalf("compile(combined ROI): %v", err)
	}
	if len(stmts) != 1 || stmts[0].family != FamRebillCycles {
		t.Fatalf("compile(combined ROI): got %d stmts, want 1 over %s", len(stmts), FamRebillCycles)
	}
}

func TestRenewalsDueFallbackAndScheduledLoss(t *testing.T) {
	now := time.Date(2026, time.December, 10, 12, 0, 0, 0, time.UTC)
	plan, verr := ValidateAt(&Query{
		Measures: []string{"renewals_due", "scheduled_renewal_loss"},
		Range:    &QueryRange{Next: "30d"},
		Filters:  map[string][]string{"currency": {"USD"}},
	}, now)
	if verr != nil {
		t.Fatalf("ValidateAt(renewals_due): %v", verr)
	}
	stmts, err := Statements(plan, uuid.New())
	if err != nil {
		t.Fatalf("Statements(renewals_due): %v", err)
	}
	if len(stmts) != 1 {
		t.Fatalf("got %d statements, want 1", len(stmts))
	}
	sql := stmts[0].SQL
	for _, want := range []string{
		"LEFT JOIN billing.provider_schedules ps",
		"s.current_period_ends_at >",
		"s.terms_due_at >",
		"ps.next_billing_at >",
		"sm.ends_at >",
		"nd.due_at >",
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("renewals_due SQL missing %q:\n%s", want, sql)
		}
	}
}

func TestPlanPricesDoesNotRelabelAcrossProviderPrices(t *testing.T) {
	sql := planPrices("$1")
	if !strings.Contains(sql, "p.provider_owned AND NOT o.provider_owned") {
		t.Fatalf("planPrices must collapse provider_owned prices only onto merchant-owned prices (NOT o.provider_owned), got:\n%s", sql)
	}
}

func TestRiskHasStateOnlyReasons(t *testing.T) {
	asOf := time.Date(2026, time.December, 10, 12, 0, 0, 0, time.UTC)
	past := asOf.Add(-24 * time.Hour)

	cases := []struct {
		name          string
		to            time.Time
		reasons       []string
		wantStateOnly bool
		wantHist      bool
	}{
		{name: "past window ignores live state", to: past, reasons: nil, wantStateOnly: false, wantHist: true},
		{name: "past window with card_expiring", to: past, reasons: []string{"card_expiring"}, wantStateOnly: false, wantHist: true},
		{name: "live unfiltered includes both", to: asOf, reasons: nil, wantStateOnly: true, wantHist: true},
		{name: "live overview filter includes both", to: asOf, reasons: []string{"past_due", "needs_payment_method", "card_expiring", "delinquent"}, wantStateOnly: true, wantHist: true},
		{name: "live status-only filter", to: asOf, reasons: []string{"past_due", "needs_payment_method"}, wantStateOnly: false, wantHist: true},
		{name: "live card_expiring only", to: asOf, reasons: []string{"card_expiring"}, wantStateOnly: true, wantHist: false},
		{name: "live delinquent only", to: asOf, reasons: []string{"delinquent"}, wantStateOnly: true, wantHist: false},
		{name: "live card_expiring and delinquent only", to: asOf, reasons: []string{"card_expiring", "delinquent"}, wantStateOnly: true, wantHist: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			filters := map[string][]string{}
			if tc.reasons != nil {
				filters["risk_reason"] = tc.reasons
			}
			gotStateOnly, gotHist := riskHasStateOnlyReasons(&Plan{To: tc.to, AsOf: asOf, Filters: filters})
			if gotStateOnly != tc.wantStateOnly || gotHist != tc.wantHist {
				t.Errorf("riskHasStateOnlyReasons = (%v, %v), want (%v, %v)", gotStateOnly, gotHist, tc.wantStateOnly, tc.wantHist)
			}
		})
	}
}

func TestPaymentHealthCardCheckDimsExcludeEmptyValues(t *testing.T) {
	now := time.Date(2026, time.December, 10, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name     string
		measures []string
		by       []string
		wantExpr string
	}{
		{"attempts by card_bin", []string{"attempts", "authorization_rate"}, []string{"card_bin"}, "NULLIF(a.card_bin, '') AS dim_card_bin"},
		{"attempts by avs_result", []string{"attempts"}, []string{"avs_result", "outcome"}, "NULLIF(a.avs_result, '') AS dim_avs_result"},
		{"attempts by cvv_result", []string{"attempts"}, []string{"cvv_result", "outcome"}, "NULLIF(a.cvv_result, '') AS dim_cvv_result"},
		{"rebills by card_bin", []string{"rebills"}, []string{"card_bin"}, "NULLIF(cy.first_card_bin, '') AS dim_card_bin"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan, verr := ValidateAt(&Query{
				Measures: tc.measures,
				By:       tc.by,
				Range:    &QueryRange{Last: "30d"},
			}, now)
			if verr != nil {
				t.Fatalf("ValidateAt(%s): %v", tc.name, verr)
			}
			stmts, err := compile(plan, uuid.New(), nil, delinquentSet{})
			if err != nil {
				t.Fatalf("compile(%s): %v", tc.name, err)
			}
			if len(stmts) != 1 {
				t.Fatalf("compile(%s): got %d stmts, want 1", tc.name, len(stmts))
			}
			if !strings.Contains(stmts[0].sql, tc.wantExpr) {
				t.Errorf("compile(%s) missing %q so NULL/empty rows are dropped:\n%s", tc.name, tc.wantExpr, stmts[0].sql)
			}
		})
	}
}

func TestBuyersAndCardTestersSupportPSP(t *testing.T) {
	now := time.Date(2026, time.December, 10, 12, 0, 0, 0, time.UTC)
	pspFilter := "psp_" + uuid.New().String()
	for _, tc := range []struct {
		name     string
		measures []string
		by       []string
	}{
		{"buyers", []string{"buyers"}, []string{"checkout_outcome", "psp"}},
		{"checkout_loss_rate", []string{"checkout_loss_rate"}, []string{"psp"}},
		{"card_testers", []string{"card_testers"}, []string{"psp"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, verr := ValidateAt(&Query{
				Measures: tc.measures,
				By:       tc.by,
				Filters:  map[string][]string{"psp": {pspFilter}},
				Range:    &QueryRange{Last: "30d"},
			}, now)
			if verr != nil {
				t.Fatalf("ValidateAt(%s with psp): %v", tc.name, verr)
			}
			stmts, err := compile(plan, uuid.New(), nil, delinquentSet{})
			if err != nil {
				t.Fatalf("compile(%s with psp): %v", tc.name, err)
			}
			if len(stmts) != 1 {
				t.Fatalf("compile(%s): got %d stmts, want 1", tc.name, len(stmts))
			}
			if !strings.Contains(stmts[0].sql, "COALESCE('psp_' || x.psp_id::text, '')") {
				t.Errorf("compile(%s) missing psp dim/filter expression:\n%s", tc.name, stmts[0].sql)
			}
		})
	}
}

func TestPerPSPSubscriberChurnUsesCustomerUnit(t *testing.T) {
	now := time.Date(2026, time.December, 11, 12, 0, 0, 0, time.UTC)
	pspFilter := "psp_" + uuid.New().String()
	plan, verr := ValidateAt(&Query{
		Measures: []string{"subscriber_churn_rate"},
		Filters:  map[string][]string{"psp": {pspFilter}, "currency": {"USD"}},
		Range:    &QueryRange{From: "2026-11-01", To: "2026-11-30"},
	}, now)
	if verr != nil {
		t.Fatalf("ValidateAt(subscriber_churn_rate with psp): %v", verr)
	}
	stmts, err := compile(plan, uuid.New(), nil, delinquentSet{})
	if err != nil {
		t.Fatalf("compile(subscriber_churn_rate with psp): %v", err)
	}
	var sawBase, sawSnap bool
	for _, st := range stmts {
		switch st.family {
		case FamMRRBase:
			sawBase = true
			if !strings.Contains(st.sql, "(l.customer_id, l.psp_id) AS unit") {
				t.Errorf("FamMRRBase by PSP must use customer+psp unit, not subscription_id:\n%s", st.sql)
			}
			if !strings.Contains(st.sql, "GROUP BY l.merchant_id, l.customer_id, l.currency, l.occurred_at, l.psp_id") {
				t.Errorf("pspUnitLines must collapse at customer+psp grain:\n%s", st.sql)
			}
		case FamMRR:
			sawSnap = true
			if !strings.Contains(st.sql, "GROUP BY l.merchant_id, l.customer_id, l.currency, l.occurred_at, l.psp_id") {
				t.Errorf("FamMRR by PSP must count opening customers per PSP:\n%s", st.sql)
			}
		}
	}
	if !sawBase || !sawSnap {
		t.Fatalf("expected both FamMRRBase and FamMRR statements, got base=%v snap=%v", sawBase, sawSnap)
	}
}

func TestToggleCountMeasuresCompile(t *testing.T) {
	now := time.Date(2026, time.December, 11, 12, 0, 0, 0, time.UTC)
	mid := uuid.New()

	// subscribers_at_risk compiles for both live/now and historical time-series edges.
	riskPlan, verr := ValidateAt(&Query{
		Measures: []string{"subscribers_at_risk"},
		By:       []string{"time"},
		Grain:    "day",
		Filters:  map[string][]string{"risk_reason": {"past_due", "card_expiring"}},
		Range:    &QueryRange{Last: "7d"},
	}, now)
	if verr != nil {
		t.Fatalf("ValidateAt(subscribers_at_risk): %v", verr)
	}
	riskStmts, err := compile(riskPlan, mid, nil, delinquentSet{})
	if err != nil {
		t.Fatalf("compile(subscribers_at_risk): %v", err)
	}
	if len(riskStmts) != 1 || !strings.Contains(riskStmts[0].sql, "COUNT(DISTINCT x.customer_id)::bigint AS m_subscribers_at_risk") ||
		!strings.Contains(riskStmts[0].sql, "COUNT(c.customer_id)::bigint AS m_subscribers_at_risk") {
		t.Errorf("subscribers_at_risk must count distinct customers on both past and now edges:\n%s", riskStmts[0].sql)
	}

	// expected_renewals compiles cleanly on FamForecast.
	renPlan, verr := ValidateAt(&Query{
		Measures: []string{"expected_renewals"},
		Range:    &QueryRange{Next: "30d"},
	}, now)
	if verr != nil {
		t.Fatalf("ValidateAt(expected_renewals): %v", verr)
	}
	renSt, err := compileFlow(renPlan, mid, FamForecast, families[FamForecast], []*Measure{measureByName["expected_renewals"]})
	if err != nil {
		t.Fatalf("compileFlow(expected_renewals): %v", err)
	}
	if !strings.Contains(renSt.sql, "si.is_primary") || !strings.Contains(renSt.sql, "m_expected_renewals") {
		t.Errorf("expected_renewals SQL missing expected projection:\n%s", renSt.sql)
	}

	// expected_new_sales_count validates cleanly for forward ranges.
	nsPlan, verr := ValidateAt(&Query{
		Measures: []string{"expected_new_sales_count"},
		Range:    &QueryRange{Next: "30d"},
	}, now)
	if verr != nil {
		t.Fatalf("ValidateAt(expected_new_sales_count): %v", verr)
	}
	if len(nsPlan.Measures) != 1 || nsPlan.Measures[0].Unit != "count" {
		t.Fatalf("expected_new_sales_count unexpected plan: %+v", nsPlan.Measures)
	}
}
