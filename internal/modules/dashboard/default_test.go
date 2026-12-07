package dashboard

import (
	"slices"
	"strings"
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
	byID := map[string]Widget{}
	for _, w := range subCard {
		byID[w.ID] = w
		if w.Viz != Heading {
			content++
		}
	}
	if content != 13 {
		t.Errorf("subscriptions+cards default overview: got %d content widgets, want 13", content)
	}
	for _, want := range []string{"section-payment-health", "kpi-authorization-rate", "kpi-chargeback-ratio"} {
		if _, ok := byID[want]; !ok {
			t.Errorf("subscriptions+cards default overview missing %s", want)
		}
	}
	for _, gone := range []string{"kpi-first-try-rebill", "kpi-refund-rate", "rebills-by-outcome", "dunning-recovery", "failed-first-payments", "authorization-by-psp", "dispute-programs"} {
		if _, ok := byID[gone]; ok {
			t.Errorf("subscriptions+cards default overview should not include %s", gone)
		}
	}

	subOnly := DefaultWidgets(Profile{Subscriptions: true}, billing.AccountingAccrual)
	subOnlyIDs := map[string]Widget{}
	for _, w := range subOnly {
		subOnlyIDs[w.ID] = w
	}
	if w, ok := subOnlyIDs["kpi-first-try-rebill"]; !ok || w.Chart == nil {
		t.Errorf("subscriptions-only default overview should include charted kpi-first-try-rebill, got %+v", w)
	}
	for _, gone := range []string{"rebills-by-outcome", "dunning-recovery", "kpi-authorization-rate", "kpi-chargeback-ratio"} {
		if _, ok := subOnlyIDs[gone]; ok {
			t.Errorf("subscriptions-only default overview should not include %s", gone)
		}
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

func TestDefaultWidgetsPerProductMembers(t *testing.T) {
	sub := Profile{Subscriptions: true, CardPayments: true}
	memberTiles := func(widgets []Widget) []Widget {
		var out []Widget
		for _, w := range widgets {
			if w.ID == "kpi-members" || strings.HasPrefix(w.ID, "kpi-members:") {
				out = append(out, w)
			}
		}
		return out
	}
	checkLayout := func(t *testing.T, widgets []Widget) {
		t.Helper()
		if verr := ValidateWidgets(widgets, time.UTC); verr != nil {
			t.Fatalf("ValidateWidgets: %v", verr)
		}
		for i, w := range widgets[1:] {
			if prev := widgets[i]; w.Grid.Y < prev.Grid.Y || (w.Grid.Y == prev.Grid.Y && w.Grid.X < prev.Grid.X+prev.Grid.W && prev.Viz != Heading) {
				t.Errorf("%s (%+v) overlaps or precedes %s (%+v)", w.ID, w.Grid, prev.ID, prev.Grid)
			}
			if w.Grid.X+w.Grid.W > cols {
				t.Errorf("%s exceeds %d columns: %+v", w.ID, cols, w.Grid)
			}
		}
	}

	t.Run("zero products", func(t *testing.T) {
		widgets := DefaultWidgets(sub, billing.AccountingAccrual)
		checkLayout(t, widgets)
		got := memberTiles(widgets)
		if len(got) != 1 {
			t.Fatalf("got %d member tiles, want 1: %+v", len(got), got)
		}
		if got[0].ID != "kpi-members" || got[0].Title != "Members" || got[0].Query.Filters != nil {
			t.Errorf("got %+v, want kpi-members / Members / nil filters", got[0])
		}
	})

	t.Run("one product", func(t *testing.T) {
		prod := billing.MetricsPageProduct{ID: "prod_00000000-0000-0000-0000-000000000001", Name: "Pro"}
		widgets := DefaultWidgets(sub, billing.AccountingAccrual, prod)
		checkLayout(t, widgets)
		got := memberTiles(widgets)
		if len(got) != 1 {
			t.Fatalf("got %d member tiles, want 1", len(got))
		}
		if got[0].ID != "kpi-members:"+prod.ID || got[0].Title != "Members · Pro" {
			t.Errorf("got id=%q title=%q", got[0].ID, got[0].Title)
		}
		if !slices.Equal(got[0].Query.Filters["product_group"], []string{prod.ID}) {
			t.Errorf("filters = %v, want product_group=[%s]", got[0].Query.Filters, prod.ID)
		}
	})

	t.Run("tier group standalone and archived", func(t *testing.T) {
		products := []billing.MetricsPageProduct{
			{ID: "tier_group:membership", Name: "membership"},
			{ID: "prod_00000000-0000-0000-0000-000000000002", Name: "Add-on"},
			{ID: "prod_00000000-0000-0000-0000-000000000003", Name: "Legacy", Archived: true},
		}
		widgets := DefaultWidgets(sub, billing.AccountingAccrual, products...)
		checkLayout(t, widgets)
		got := memberTiles(widgets)
		if len(got) != 2 {
			t.Fatalf("got %d member tiles, want 2 (non-archived only)", len(got))
		}
		for i, want := range products[:2] {
			if got[i].ID != "kpi-members:"+want.ID || got[i].Title != "Members · "+want.Name {
				t.Errorf("[%d] got id=%q title=%q", i, got[i].ID, got[i].Title)
			}
			if !slices.Equal(got[i].Query.Filters["product_group"], []string{want.ID}) {
				t.Errorf("[%d] filters = %v", i, got[i].Query.Filters)
			}
		}
	})

	t.Run("all archived falls back to all", func(t *testing.T) {
		products := []billing.MetricsPageProduct{
			{ID: "prod_00000000-0000-0000-0000-000000000003", Name: "Legacy A", Archived: true},
			{ID: "prod_00000000-0000-0000-0000-000000000004", Name: "Legacy B", Archived: true},
		}
		widgets := DefaultWidgets(sub, billing.AccountingAccrual, products...)
		checkLayout(t, widgets)
		got := memberTiles(widgets)
		if len(got) != 2 {
			t.Fatalf("got %d member tiles, want 2", len(got))
		}
		for i, want := range products {
			if got[i].ID != "kpi-members:"+want.ID || got[i].Title != "Members · "+want.Name {
				t.Errorf("[%d] got id=%q title=%q", i, got[i].ID, got[i].Title)
			}
		}
	})
}
