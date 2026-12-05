package dashboard

import (
	"testing"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/modules/metrics"
)

func TestDefaultWidgetsValidateForEveryProfile(t *testing.T) {
	for bits := range 64 {
		p := Profile{Subscriptions: bits&1 != 0, CardPayments: bits&2 != 0, Usage: bits&4 != 0, Credits: bits&8 != 0, Checkouts: bits&16 != 0, Plans: bits&32 != 0}
		for _, basis := range []billing.AccountingBasis{billing.AccountingAccrual, billing.AccountingCash} {
			widgets := DefaultWidgets(p, basis)
			if verr := ValidateWidgets(widgets, time.UTC); verr != nil {
				t.Errorf("%+v %s: %v", p, basis, verr)
			}
			first := map[billing.AccountingBasis]string{billing.AccountingAccrual: "recognized_revenue", billing.AccountingCash: "cash"}[basis]
			lead := widgets[0]
			if p.Subscriptions || Empty(p) {
				first = "expected_renewal_revenue"
			} else {
				lead = widgets[1]
			}
			if len(lead.Query.Measures) == 0 || lead.Query.Measures[0] != first {
				t.Errorf("%+v %s: the overview leads with %s", p, basis, lead.ID)
			}
			for i, w := range widgets[1:] {
				if prev := widgets[i]; w.Grid.Y < prev.Grid.Y || (w.Grid.Y == prev.Grid.Y && w.Grid.X < prev.Grid.X+prev.Grid.W && prev.Viz != Heading) {
					t.Errorf("%+v %s: %s overlaps or precedes %s", p, basis, w.ID, prev.ID)
				}
			}
			// Every chart row spans the full 12-column grid with no orphan 6-col gap.
			chartWidthByRow := map[int]int{}
			for _, w := range widgets {
				if w.Viz != Heading && w.Viz != "kpi" && w.Viz != Forecast && w.Viz != "stat" {
					chartWidthByRow[w.Grid.Y] += w.Grid.W
				}
			}
			for y, width := range chartWidthByRow {
				if width != cols {
					t.Errorf("%+v %s: chart row at y=%d spans %d of %d cols", p, basis, y, width, cols)
				}
			}
		}
	}
}

func TestDefaultWidgetsTrimmedLayout(t *testing.T) {
	empty := DefaultWidgets(Profile{}, billing.AccountingAccrual)
	if len(empty) != 4 {
		t.Fatalf("empty merchant: got %d widgets, want 4", len(empty))
	}
	for i, wantID := range []string{"kpi-expected-renewals", "kpi-mrr", "kpi-members", "kpi-new-customers"} {
		if empty[i].ID != wantID {
			t.Errorf("empty[%d]: got %s, want %s", i, empty[i].ID, wantID)
		}
		if empty[i].Grid.Y != 0 || empty[i].Grid.W != tileW {
			t.Errorf("empty[%d] (%s): got grid %+v, want Y=0 W=%d", i, empty[i].ID, empty[i].Grid, tileW)
		}
	}

	subCard := DefaultWidgets(Profile{Subscriptions: true, CardPayments: true}, billing.AccountingAccrual)
	if subCard[0].ID != "kpi-expected-renewals" || subCard[0].Grid.W != tileW {
		t.Fatalf("expected renewals tile: got %s W=%d, want W=%d", subCard[0].ID, subCard[0].Grid.W, tileW)
	}
	var content int
	for _, w := range subCard {
		if w.Viz != Heading {
			content++
		}
	}
	if content != 20 {
		t.Errorf("subscriptions+cards default overview: got %d content widgets, want 20", content)
	}
}

// A funnel draws one count by one ordered dimension, never money or time.
func TestFunnelShape(t *testing.T) {
	funnel := func(q metrics.Query) Widget {
		q.Range = &metrics.QueryRange{Last: "30d"}
		return Widget{ID: "f", Title: "Funnel", Viz: Funnel, Query: q, Grid: Grid{W: 6, H: 4}}
	}
	if verr := ValidateWidgets([]Widget{funnel(metrics.Query{Measures: []string{"checkouts"}, By: []string{"step"}})}, time.UTC); verr != nil {
		t.Fatalf("checkouts by step: %v", verr)
	}
	for name, q := range map[string]metrics.Query{
		"money":       {Measures: []string{"cash"}, By: []string{"cash_kind"}},
		"over time":   {Measures: []string{"checkouts"}, By: []string{"time", "step"}, Grain: "day"},
		"open values": {Measures: []string{"checkouts"}, By: []string{"country"}},
		"two by":      {Measures: []string{"checkouts"}, By: []string{"step", "outcome"}},
	} {
		verr := ValidateWidgets([]Widget{funnel(q)}, time.UTC)
		if verr == nil || verr.Errors[0].Code != "funnel_shape" {
			t.Errorf("%s: %v", name, verr)
		}
	}
}
