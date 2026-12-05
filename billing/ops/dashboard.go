package ops

import (
	"time"

	"github.com/open-rails/openrails/billing"
)

// Dashboard is the merchant's widget layout.
type Dashboard struct {
	Widgets []DashboardWidget `json:"widgets"`
	// IsDefault marks the starting layout of a merchant that saved none;
	// Profile is what that layout was built for, nil on a saved one.
	IsDefault bool              `json:"is_default"`
	Profile   *DashboardProfile `json:"profile"`
	UpdatedAt *time.Time        `json:"updated_at"`
	UpdatedBy *string           `json:"updated_by"`
}

// DashboardProfile is what the merchant's data shows it sells: subscriptions,
// card payments, metered usage and prepaid credits. All false is a merchant
// with no activity yet.
type DashboardProfile struct {
	Subscriptions bool `json:"subscriptions"`
	CardPayments  bool `json:"card_payments"`
	Usage         bool `json:"usage"`
	Credits       bool `json:"credits"`
	// Checkouts: the merchant's customers pay checkouts OpenRails records.
	Checkouts bool `json:"checkouts"`
	// Plans: the merchant sells more than one recurring plan (a product's
	// recurring price; its revisions are one plan), so customers can move
	// between them.
	Plans bool `json:"plans"`
}

// DashboardWidget is one tile: a metrics query, how to draw it, and where.
// A dashboard shows every widget over the range its viewer picks; a
// FixedRange widget keeps its query's own range. A heading widget is a
// section title with an empty query. A kpi draws its query by day unless
// Chart names what it draws instead.
type DashboardWidget struct {
	ID         string                     `json:"id"`
	Title      string                     `json:"title"`
	Viz        string                     `json:"viz"`
	Query      billing.QueryMetricsParams `json:"query"`
	Chart      *DashboardChart            `json:"chart"`
	Grid       DashboardGrid              `json:"grid"`
	FixedRange bool                       `json:"fixed_range"`
}

// DashboardChart is what a kpi tile draws over its range, by day (a rate by
// week), when that is not its own figure: a count beside a rate
// (cancellations each day beside voluntary churn), its figure apart by a
// dimension (at-risk MRR by reason) or beside a related measure. Opened
// large the tile draws it; its sparkline draws it when it is one series.
type DashboardChart struct {
	Measures []string `json:"measures"`
	// By are the dimensions it draws apart, besides time.
	By      []string            `json:"by"`
	Filters map[string][]string `json:"filters"`
	// Label says what it draws.
	Label string `json:"label"`
}

// DashboardGrid places a widget on the dashboard's grid.
type DashboardGrid struct {
	X int `json:"x"`
	Y int `json:"y"`
	W int `json:"w"`
	H int `json:"h"`
}

// SetDashboardParams replaces the merchant's layout.
type SetDashboardParams struct {
	Widgets []DashboardWidget `json:"widgets"`
}
