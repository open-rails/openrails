package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/handlers"
	"github.com/open-rails/openrails/internal/http/middleware"
	"github.com/open-rails/openrails/internal/service"
)

// entitlementsRoutes is access: the products a customer holds, the keys those
// products grant them, and the products staff grant free.
var entitlementsRoutes = []Route{
	{Method: GET, Path: "/v1/customers/{customer_id}/access-tenure", Group: Admin, Auth: AuthMerchant, Name: "GetAccessTenure", Level: LevelRead,
		Doc: "GetAccessTenure returns the customer's elapsed access to the requested entitlement keys: the union " +
			"of their windows, past ones included, of the products granting each key now. params.At must not be " +
			"in the future; zero uses OpenRails' clock.",
		Query: billing.GetAccessTenureParams{}, Responses: []Reply{{200, billing.AccessTenure{}}}, Errors: codes("invalid_param"), Handler: h(handlers.GetAccessTenure)},
	{Method: GET, Path: "/v1/me/access-tenure", Group: Customer, Auth: AuthCustomer,
		Query: billing.GetAccessTenureParams{}, Responses: []Reply{{200, billing.AccessTenure{}}}, Errors: codes("authentication_required", "invalid_param"), Handler: h(handlers.SelfAccessTenure)},
	{Method: GET, Path: "/v1/entitlements", Group: Admin, Auth: AuthMerchant, Name: "ListEntitlements", Level: LevelRead,
		Doc: "ListEntitlements returns one page of the keys customers hold at params.At (zero: now), by customer " +
			"then key in byte order: of params.CustomerIDs (1 to billing.MaxBatchItems), only params.Entitlements " +
			"and keys under params.Prefix. A key absent from the answer is not held. Without customers, " +
			"params.Entitlements names one key and the page is its holders.",
		Query: billing.EntitlementListParams{}, Responses: []Reply{{200, billing.ListPage[billing.CustomerEntitlement]{}}}, Errors: codes("invalid_cursor", "invalid_param", "invalid_query"), Handler: h(handlers.ListEntitlements), Service: (*service.Service).ListEntitlements},
	{Method: POST, Path: "/v1/entitlements/check", Group: App, Auth: AuthApplication, Permission: needEntitlements, Name: "CheckEntitlements", Level: LevelRead,
		Doc: "CheckEntitlements is the programmatic content gate: which of params.Entitlements params.CustomerID " +
			"holds, and the keys they hold under each of params.Prefixes, at params.At (zero: now); every " +
			"requested key and prefix is in the answer. One call checks at most billing.MaxEntitlementChecks keys " +
			"and billing.MaxEntitlementPrefixes prefixes; more is refused with invalid_param, not split. It needs " +
			"an application holding billing.MerchantEntitlementsRead or RootEntitlementsRead " +
			"(RouteGroups.Programmatic). A remote client answers a current exact-key check from its entitlement " +
			"cache when every key is allowed there (EntitlementCheckCacheOptions), unless the handle is Uncached; " +
			"a denial always asks OpenRails.",
		Request: billing.CheckEntitlementsParams{}, Responses: []Reply{{200, billing.EntitlementCheck{}}}, Errors: codes("invalid_param"), Handler: h(handlers.AppCheckEntitlements), Service: (*service.Service).CheckEntitlements},
	{Method: GET, Path: "/v1/entitlement-grants", Group: Admin, Auth: AuthMerchant, Name: "ListEntitlementGrants", Level: LevelRead,
		Doc: "ListEntitlementGrants returns one page of entitlement grant windows, newest first: bought, subscribed and " +
			"granted, of params.CustomerIDs and params.ProductIDs (each 1 to billing.MaxBatchItems; none: any). " +
			"params.LiveOnly keeps those live now. params.IDs instead reads named windows.",
		Query: billing.EntitlementGrantListParams{}, Responses: []Reply{{200, billing.ListPage[billing.EntitlementGrant]{}}}, Errors: codes("invalid_cursor", "invalid_param", "invalid_query"), Handler: h(handlers.ListProductAccess), Service: (*service.Service).ListProductAccess},
	{Method: POST, Path: "/v1/entitlement-grants", Group: Admin, Auth: AuthMerchant, Name: "CreateEntitlementGrant", Level: LevelUpdate, Limit: middleware.AdminOperationGrant, IdempotencyKey: true,
		Doc: "CreateEntitlementGrant grants one product free to one customer. idempotencyKey is required: a retry with it " +
			"replays the first answer and grants nothing again; a retry with other terms is idempotency_key_reused.",
		Request: billing.CreateEntitlementGrantParams{}, Responses: []Reply{{201, billing.EntitlementGrant{}}}, Errors: codes("authentication_required", "idempotency_key_required", "idempotency_key_reused", "invalid_param", "resource_conflict", "resource_not_found"), Handler: h(handlers.CreateProductAccess), Service: (*service.Service).CreateProductAccess},
	{Method: POST, Path: "/v1/entitlement-grants/batch", Group: Admin, Auth: AuthMerchant, Name: "CreateEntitlementGrantBatch", Level: LevelUpdate, Limit: middleware.AdminOperationGrant, IdempotencyKey: true,
		Doc: "CreateEntitlementGrantBatch grants 1 to billing.MaxBatchItems products free, across any customers, all or " +
			"none; the answer is in request order. Each grant is a window of its product: the customer holds the " +
			"product's current keys while it is live. idempotencyKey is required: a retry with it replays the " +
			"first answer and grants nothing again; a retry with other items or terms is idempotency_key_reused. " +
			"A retry after staff removed a window it granted (revoked before it started) is resource_conflict; " +
			"grant again under a new key.",
		Request: billing.CreateEntitlementGrantBatchParams{}, Responses: []Reply{{201, billing.CreateEntitlementGrantBatchResult{}}}, Errors: codes("authentication_required", "idempotency_key_required", "idempotency_key_reused", "invalid_param", "resource_conflict", "resource_not_found"), Handler: h(handlers.CreateProductAccessBatch), Service: (*service.Service).GrantProductAccess},
	{Method: POST, Path: "/v1/entitlement-grants/request-renewal", Group: Admin, Auth: AuthMerchant, Name: "RequestAccessRenewal", Level: LevelUpdate, Limit: middleware.AdminOperationRenewal, IdempotencyKey: true,
		Doc: "RequestAccessRenewal asks 1 to billing.MaxBatchItems customers who hold params.ProductID free to subscribe: " +
			"their access ends at each item's GraceEndsAt (defaulting to params.GraceEndsAt), at least 24 hours ahead. " +
			"Comps and imported grants that would outlast it are returned in CutGrants and end in favour of one finite " +
			"grace grant; an active discount is attached when named; and an access_renewal_required notice is queued " +
			"(followed by an access_renewal_reminder 48 hours before the deadline; both are withdrawn when the customer " +
			"subscribes, purchases, is granted longer access or loses it). A customer who paid for the product or its " +
			"tier group, imported purchases included, is skipped_paid; one holding a staff grant skipped_staff; one " +
			"holding no live free grant of the product skipped_no_access. Grace an earlier request promised is never " +
			"shortened: an earlier deadline answers grace_kept with the later one, leaving access and discounts " +
			"unchanged and queuing a notice for the kept deadline only when Notify is true and none is open for it. " +
			"While the merchant's writes are readonly, which holds its email, a request that notifies is refused with " +
			"provider_writes_disabled. Set params.DryRun to preview the outcomes and cut grants without changing " +
			"anything. idempotencyKey is required when params.DryRun is false.",
		Request: billing.RequestAccessRenewalParams{}, Responses: []Reply{{200, billing.RequestAccessRenewalResult{}}}, Errors: codes("authentication_required", "discount_exhausted", "discount_expired", "discount_invalid", "discount_not_applicable", "idempotency_key_in_use", "idempotency_key_required", "idempotency_key_reused", "invalid_param", "provider_writes_disabled", "resource_conflict", "resource_not_found", "service_unavailable"), Handler: h(handlers.RequestAccessRenewal), Service: (*service.Service).RequestAccessRenewal},
	{Method: POST, Path: "/v1/entitlement-grants/{id}/revoke", Group: Admin, Auth: AuthMerchant, Name: "RevokeEntitlementGrant", Level: LevelUpdate,
		Doc: "RevokeEntitlementGrant takes back a product a customer holds, with params.Reason; a window not yet " +
			"started is removed. Revoking again changes nothing. A window of a subscription that still bills is " +
			"refused (resource_conflict): cancel the subscription with its access revoked instead.",
		Request: billing.RevokeEntitlementGrantParams{}, Responses: []Reply{{200, billing.DeleteResult{}}}, Errors: codes("invalid_param", "resource_conflict", "resource_not_found"), Handler: h(handlers.RevokeProductAccess), Service: (*service.Service).RevokeProductAccess},
	{Method: GET, Path: "/v1/me/entitlements", Group: Customer, Auth: AuthCustomer, MappedAllowed: true,
		Query: handlers.MyEntitlementListQuery{}, Responses: []Reply{{200, billing.ListPage[billing.CustomerEntitlement]{}}}, Errors: codes("authentication_required", "invalid_cursor", "invalid_param", "invalid_query"), Handler: h(handlers.SelfListEntitlements)},
}
