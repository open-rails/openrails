package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/handlers"
	"github.com/open-rails/openrails/internal/service"
)

var (
	duplicateResolutionReadErrors = codes(
		billing.CodeInvalidCursor,
		billing.CodeInvalidParam,
		billing.CodeInvalidQuery,
		billing.CodeResourceNotFound,
		billing.CodeServiceUnavailable,
	)
	duplicateResolutionConvertErrors = codes(
		billing.CodeInvalidParam,
		billing.CodeIdempotencyKeyRequired,
		billing.CodeIdempotencyKeyReused,
		billing.CodePaymentNotRefundable,
		billing.CodeRefundFailed,
		billing.CodeRefundRailUnavailable,
		billing.CodeRefundUnsupported,
		billing.CodeResourceConflict,
		billing.CodeResourceNotFound,
		billing.CodeServiceUnavailable,
	)
)

// duplicateResolutionsRoutes lists duplicate-billing credit resolutions and
// lets operators convert remaining unspent credit into cash refunds.
var duplicateResolutionsRoutes = []Route{
	{Method: GET, Path: "/v1/duplicate-resolutions", Group: Admin, Auth: AuthMerchant, Level: LevelRead, Name: "ListDuplicateResolutions",
		Doc:   "ListDuplicateResolutions lists duplicate-billing credit resolutions newest first, with live remaining credit and 180-day refundable amounts.",
		Query: billing.DuplicateResolutionListParams{}, Responses: []Reply{{200, billing.ListPage[billing.DuplicateResolution]{}}},
		Errors: duplicateResolutionReadErrors, Handler: h(handlers.ListDuplicateResolutions), Service: (*service.Service).ListDuplicateResolutions},
	{Method: GET, Path: "/v1/duplicate-resolutions/{id}", Group: Admin, Auth: AuthMerchant, Level: LevelRead, Name: "GetDuplicateResolution",
		Doc:       "GetDuplicateResolution reads one duplicate-billing credit resolution with live remaining credit and 180-day refundable preview.",
		Responses: []Reply{{200, billing.DuplicateResolution{}}},
		Errors:    duplicateResolutionReadErrors, Handler: h(handlers.GetDuplicateResolution), Service: (*service.Service).GetDuplicateResolution},
	{Method: POST, Path: "/v1/duplicate-resolutions/{id}/convert-to-refund", Group: Admin, Auth: AuthMerchant, Level: LevelUpdate, Name: "ConvertDuplicateResolutionToRefund", IdempotencyKey: true,
		Doc:     "ConvertDuplicateResolutionToRefund reserves remaining credit for cash refunds of eligible duplicate charges within 180 days. Requires an Idempotency-Key for each confirmation. Replay it to read the original refunds’ current outcomes.",
		Request: billing.ConvertDuplicateResolutionToRefundParams{}, Responses: []Reply{{200, billing.DuplicateResolutionRefundResult{}}},
		Errors: duplicateResolutionConvertErrors, Handler: h(handlers.ConvertDuplicateResolutionToRefund), Service: (*service.Service).ConvertDuplicateResolutionToRefund},
}
