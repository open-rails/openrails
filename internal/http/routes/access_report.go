package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/handlers"
)

// accessReportRoutes are the merchant's access reconcile report: every
// subscription holding access, its provider read and sorted by the evidence.
// Its ends and access changes are proposals the pending actions approve.
var accessReportRoutes = []Route{
	{Method: POST, Path: "/v1/merchant/access-report", Group: MerchantConfig, Auth: AuthMerchant, Name: "StartAccessReport", Level: LevelUpdate, Permission: needPendingActions,
		Doc: "StartAccessReport replaces the merchant's access report with a new one, read in the background: every subscription live, " +
			"unverified or canceled with access ahead, its provider read by id with the verifier's paced reads (an NMI schedule and its " +
			"payments, a CCBill status read, a Stripe subscription; a Solana or OpenRails-charged one from the payments on chain or recorded). " +
			"It writes nothing to a provider and changes no subscription: each end, and each access its provider's record does not cover, " +
			"becomes a proposal the pending actions approve or deny.",
		Responses: []Reply{{202, billing.AccessReport{}}}, Errors: codes("service_unavailable"), Handler: h(handlers.StartAccessReport)},
	{Method: GET, Path: "/v1/merchant/access-report", Group: MerchantConfig, Auth: AuthMerchant, Name: "GetAccessReport", Level: LevelRead, Permission: needPendingActionsRead,
		Doc: "GetAccessReport is the merchant's access report as far as it has read: its status, each PSP's subscriptions and why a PSP " +
			"went unread, and totals per verdict, the MRR its providers confirm and the MRR they do not, and the ends and access changes " +
			"its proposals would make.",
		Responses: []Reply{{200, billing.AccessReport{}}}, Errors: codes("resource_not_found", "service_unavailable"), Handler: h(handlers.GetAccessReport)},
	{Method: GET, Path: "/v1/merchant/access-report/lines", Group: MerchantConfig, Auth: AuthMerchant, Name: "ListAccessReportLines", Level: LevelRead, Permission: needPendingActionsRead,
		Doc: "ListAccessReportLines pages the report's subscriptions in id order, each with what OpenRails records, what its provider " +
			"says, the verdict and why, and the change its proposal would make; params narrow them to a verdict or a PSP.",
		Query: billing.AccessReportLineListParams{}, Responses: []Reply{{200, billing.ListPage[billing.AccessReportLine]{}}},
		Errors: codes("invalid_cursor", "invalid_param", "invalid_query", "resource_not_found", "service_unavailable"), Handler: h(handlers.ListAccessReportLines)},
}
