package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/handlers"
)

// forecastRoutes are what OpenRails would do for the merchant were its
// controls open; a hold's incident releases or discards what waits
// (ActOnIncident).
var forecastRoutes = []Route{
	{Method: GET, Path: "/v1/merchant/forecast", Group: MerchantConfig, Auth: AuthMerchant, Name: "GetForecast", Level: LevelRead, Permission: needPendingActionsRead,
		Doc: "GetForecast is everything OpenRails would do for the merchant at params.At (now when none) were its writes full, " +
			"its rebills released and its destructive actions armed, computed from its current data without writing anything: " +
			"the charges, ends, provider writes, messages and changes the billing pass would decide and the provider operations " +
			"already queued, each with what would still hold it and the controls that hold it now, and totals per category and currency.",
		Query: billing.ForecastParams{}, Responses: []Reply{{200, billing.Forecast{}}}, Errors: codes("invalid_query", "service_unavailable"), Handler: h(handlers.GetForecast)},
}
