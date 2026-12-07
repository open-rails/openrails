// Package dashboard is the configurable merchant dashboard: a saved widget grid
// per merchant, each widget a metrics query validated before every save.
package dashboard

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/internal/modules/metrics"
)

// VizTypes are the supported widget visualizations. A kpi is a tile's value,
// its change and a sparkline of the same query by time; a forecast is its
// first measure's figure over its range ahead and the figures it is reached
// from, the query's other measures in order (expected_renewal_revenue from
// renewals_due);
// a breakdown is a count's total and its count at each value of one
// dimension of closed values (members by member_state);
// a cohort is a heatmap of cohort_retention by cohort and months_since_start;
// a matrix is its first measure by two dimensions, a row per value of the
// first and a column per value of the second (plan_move_rate by from_plan and
// to_plan), its other measures in each cell's title;
// a funnel is a count by one dimension whose values are ordered steps, each
// drawn with the rows that reached it or went further; a heading is a section
// title and programs each card PSP's dispute program standing in the range's
// last month, both with an empty query.
var VizTypes = []string{"kpi", "forecast", "breakdown", "stat", "line", "area", "bar", "donut", "table", "cohort", "matrix", "funnel", "heading", "programs"}

const (
	// Heading is the viz of a section title.
	Heading = "heading"
	// Funnel is the viz of a funnel.
	Funnel = "funnel"
	// Programs is the viz of the dispute program standings
	// (GET /v1/dispute-programs).
	Programs = "programs"
	// Cohort is the viz of a cohort heatmap.
	Cohort = "cohort"
	// Matrix is the viz of a measure by two dimensions.
	Matrix = "matrix"
	// Forecast is the viz of a figure and the chain that reaches it.
	Forecast = "forecast"
	// Breakdown is the viz of a count's total and its parts.
	Breakdown = "breakdown"
)

// Queryless reports whether a viz draws something other than a metrics
// query; its query must be empty.
func Queryless(viz string) bool { return viz == Heading || viz == Programs }

// Grid is a widget's react-grid-layout position ({i,x,y,w,h} minus the id,
// which lives on the widget).
type Grid = ops.DashboardGrid

// Widget is one dashboard tile: a metrics query, how to draw it, and where.
type Widget = ops.DashboardWidget

// Dashboard is the GET/PUT payload.
type Dashboard = ops.Dashboard

// MaxWidgets caps a layout; a dashboard is a page, not a database.
const MaxWidgets = 80

// DecodePut strictly decodes the PUT /v1/dashboard body
// {"widgets":[...]}: unknown keys anywhere (incl. inside widget queries) fail
// loudly with corrective errors, like the metrics endpoint itself.
func DecodePut(r io.Reader) ([]Widget, *metrics.ValidationError) {
	body, err := io.ReadAll(r)
	if err != nil {
		return nil, valErr(metrics.FieldError{Code: "invalid_body", Param: "body", Message: fmt.Sprintf("could not read request body: %v", err)})
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	var in struct {
		Widgets []Widget `json:"widgets"`
	}
	if err := dec.Decode(&in); err != nil {
		return nil, valErr(decodeFieldError(err))
	}
	if err := dec.Decode(new(json.RawMessage)); err != io.EOF {
		return nil, valErr(metrics.FieldError{Code: "invalid_body", Param: "body", Message: "request body must be a single JSON object"})
	}
	return in.Widgets, nil
}

func decodeFieldError(err error) metrics.FieldError {
	msg := err.Error()
	if strings.Contains(msg, "unknown field") {
		field := msg
		if i := strings.Index(msg, `"`); i >= 0 {
			field = strings.Trim(msg[i:], `"`)
		}
		return metrics.FieldError{
			Code:    "unknown_body_key",
			Param:   field,
			Message: fmt.Sprintf("unknown key %q in dashboard body; valid widget keys: id, title, viz, query, chart, grid, fixed_range — query keys follow the metrics schema", field),
		}
	}
	return metrics.FieldError{Code: "invalid_body", Param: "body", Message: fmt.Sprintf("malformed JSON body: %v", err)}
}

func valErr(fes ...metrics.FieldError) *metrics.ValidationError {
	return &metrics.ValidationError{Errors: fes}
}

// ValidateWidgets checks every widget (shape + its query through the metrics
// compiler) and returns ALL errors at once, widget-indexed, so one round trip
// fixes everything.
func ValidateWidgets(widgets []Widget, zone *time.Location) *metrics.ValidationError {
	_, verr := validateWidgetsAt(widgets, time.Now().UTC(), zone) //openrails:clock standalone default; services pass the time
	return verr
}

// ValidateWidgetsPlans validates every widget at now in zone and returns all
// validated metrics plans (from both each widget's Query and Chart).
func ValidateWidgetsPlans(widgets []Widget, now time.Time, zone *time.Location) ([]*metrics.Plan, *metrics.ValidationError) {
	return validateWidgetsAt(widgets, now, zone)
}

func validateWidgetsAt(widgets []Widget, now time.Time, zone *time.Location) ([]*metrics.Plan, *metrics.ValidationError) {
	var errs []metrics.FieldError
	var plans []*metrics.Plan
	if len(widgets) > MaxWidgets {
		errs = append(errs, metrics.FieldError{Code: "too_many_widgets", Param: "widgets",
			Message: fmt.Sprintf("%d widgets exceeds the maximum of %d", len(widgets), MaxWidgets)})
	}
	seenID := map[string]bool{}
	for i, w := range widgets {
		at := func(field string) string { return fmt.Sprintf("widgets[%d].%s", i, field) }
		if strings.TrimSpace(w.ID) == "" {
			errs = append(errs, metrics.FieldError{Code: "missing_widget_id", Param: at("id"), Message: "widget id is required"})
		} else if seenID[w.ID] {
			errs = append(errs, metrics.FieldError{Code: "duplicate_widget_id", Param: at("id"), Message: fmt.Sprintf("widget id %q used more than once", w.ID)})
		}
		seenID[w.ID] = true
		if strings.TrimSpace(w.Title) == "" {
			errs = append(errs, metrics.FieldError{Code: "missing_widget_title", Param: at("title"), Message: "widget title is required"})
		}
		if fe, ok := validateViz(w.Viz); !ok {
			fe.Param = at("viz")
			errs = append(errs, fe)
		}
		if w.Grid.W < 1 || w.Grid.H < 1 || w.Grid.X < 0 || w.Grid.Y < 0 {
			errs = append(errs, metrics.FieldError{Code: "invalid_grid", Param: at("grid"),
				Message: "grid needs x>=0, y>=0, w>=1, h>=1"})
		}
		if w.Chart != nil {
			chartPlan, chartErrs := validateChart(w, now, zone, at)
			errs = append(errs, chartErrs...)
			if chartPlan != nil {
				plans = append(plans, chartPlan)
			}
		}
		if Queryless(w.Viz) {
			if !emptyQuery(w.Query) {
				errs = append(errs, metrics.FieldError{Code: "widget_has_query", Param: at("query"),
					Message: fmt.Sprintf("a %s widget draws no metrics query: its query must be empty", w.Viz)})
			}
			continue
		}
		plan, verr := metrics.ValidateIn(&w.Query, now, zone)
		if verr != nil {
			for _, fe := range verr.Errors {
				fe.Param = at("query." + fe.Param)
				errs = append(errs, fe)
			}
			continue
		}
		plans = append(plans, plan)
		if w.Viz == Funnel && !funnelShaped(plan) {
			errs = append(errs, metrics.FieldError{Code: "funnel_shape", Param: at("query"),
				Message: "a funnel draws one count measure by one dimension of ordered values (checkouts by step), with no time grouping"})
		}
		if w.Viz == Breakdown && !funnelShaped(plan) {
			errs = append(errs, metrics.FieldError{Code: "invalid_widget_query", Param: at("query"),
				Message: "a breakdown draws one count measure by one dimension of closed values (members by member_state), with no time grouping"})
		}
		if w.Viz == Forecast && plan.HasTime {
			errs = append(errs, metrics.FieldError{Code: "invalid_widget_query", Param: at("query.by"),
				Message: "a forecast draws its figures over its range, with no time grouping"})
		}
		if w.Viz == Matrix && (plan.HasTime || len(w.Query.By) != 2) {
			errs = append(errs, metrics.FieldError{Code: "invalid_widget_query", Param: at("query.by"),
				Message: "a matrix draws its measures by two dimensions, rows then columns, with no time grouping"})
		}
		if w.Viz == Cohort && !(slices.Contains(w.Query.By, "cohort") && slices.Contains(w.Query.By, "months_since_start")) {
			errs = append(errs, metrics.FieldError{Code: "invalid_widget_query", Param: at("query.by"),
				Message: "a cohort widget groups by cohort and months_since_start", Valid: []string{"cohort", "months_since_start"}})
		}
	}
	if len(errs) > 0 {
		return nil, &metrics.ValidationError{Errors: errs}
	}
	return plans, nil
}

// validateChart checks a kpi's chart: a label and measures the metrics
// compiler takes by day over the widget's range.
func validateChart(w Widget, now time.Time, zone *time.Location, at func(string) string) (*metrics.Plan, []metrics.FieldError) {
	var errs []metrics.FieldError
	if w.Viz != "kpi" {
		errs = append(errs, metrics.FieldError{Code: "invalid_widget_chart", Param: at("chart"),
			Message: fmt.Sprintf("only a kpi draws a chart of its own; a %s draws its query", w.Viz)})
	}
	if strings.TrimSpace(w.Chart.Label) == "" {
		errs = append(errs, metrics.FieldError{Code: "invalid_widget_chart", Param: at("chart.label"),
			Message: "a chart says what it draws: its label is required"})
	}
	q := metrics.Query{Measures: w.Chart.Measures, Filters: w.Chart.Filters, By: append([]string{"time"}, w.Chart.By...), Grain: "day", Range: w.Query.Range}
	plan, verr := metrics.ValidateIn(&q, now, zone)
	if verr != nil {
		for _, fe := range verr.Errors {
			fe.Param = at("chart." + fe.Param)
			errs = append(errs, fe)
		}
	}
	return plan, errs
}

// funnelShaped is a query a funnel or a breakdown draws: one measure that is
// not money, by one dimension with a closed vocabulary, its order theirs.
func funnelShaped(plan *metrics.Plan) bool {
	return !plan.HasTime && len(plan.Measures) == 1 && !plan.Measures[0].Money &&
		len(plan.Dims) == 1 && len(plan.Measures[0].Values(plan.Dims[0])) > 1
}

func emptyQuery(q billing.QueryMetricsParams) bool {
	return len(q.Measures) == 0 && len(q.By) == 0 && q.Grain == "" && q.Range == nil &&
		len(q.Filters) == 0 && len(q.Order) == 0 && q.Limit == nil && q.Compare == ""
}

func validateViz(viz string) (metrics.FieldError, bool) {
	for _, v := range VizTypes {
		if viz == v {
			return metrics.FieldError{}, true
		}
	}
	return metrics.FieldError{Code: "invalid_viz",
		Message: fmt.Sprintf("unknown viz %q", viz), Valid: VizTypes}, false
}
