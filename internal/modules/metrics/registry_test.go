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
	want := []string{"entitled_customers", "open_incidents", "verification_pressure",
		"verification_pressure_age_seconds", "webhook_drift_events", "webhook_rejects", "webhook_silence_age_seconds"}
	if !slices.Equal(ops, want) {
		t.Fatalf("ops measures = %v, want %v", ops, want)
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
		{"long hours", QueryRange{Last: "3000000h"}, "", false},
		{"next long hours", QueryRange{Next: "3000000h"}, "", false},
		{"first year", QueryRange{From: "0001-01-01", To: "0001-01-02"}, "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			plan, verr := ValidateAt(&Query{Measures: []string{"cash"}, Range: &c.rangeIn, Compare: c.compare}, now)
			if !c.invalid {
				if verr != nil {
					t.Fatal(verr)
				}
				if c.rangeIn.Last == "3000000h" || c.rangeIn.Next == "3000000h" {
					if got := plan.To.Unix() - plan.From.Unix(); got != 3000000*3600 {
						t.Fatalf("window = %d seconds, want %d", got, 3000000*3600)
					}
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
