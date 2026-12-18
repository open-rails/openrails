package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/handlers"
)

// pspWriteErrors are the refusals of a PSP write, beside the route's own.
func pspWriteErrors(own ...billing.ErrorCode) []billing.ErrorCode {
	return codes(append(own, "invalid_param", "psp_credentials_rejected", "psp_probe_limited", "revision_mismatch", "service_unavailable", "stripe_raw_card_data_not_enabled")...)
}

// pspsRoutes is a merchant's PSPs (accounts on rails), the rails they can be
// armed on, and the callbacks providers send.
var pspsRoutes = []Route{
	{Method: PUT, Path: "/v1/card-vaults/{key}", Group: MerchantConfig, Level: LevelUpdate, Auth: AuthMerchant, Name: "SetCardVault", When: FeatureMerchantConfigManages,
		Doc:     "SetCardVault configures one merchant card vault at its explicit revision.",
		Request: billing.SetCardVaultParams{}, Responses: []Reply{{200, billing.CardVault{}}}, Errors: codes("invalid_param", "resource_conflict", "revision_mismatch", "service_unavailable"), Handler: h(handlers.SetCustodian)},
	{Method: GET, Path: "/v1/card-vaults", Group: MerchantConfig, Level: LevelRead, Auth: AuthMerchant, Name: "ListCardVaults",
		Doc:       "ListCardVaults reads the merchant's declared card vault accounts without secrets.",
		Responses: []Reply{{200, billing.ListPage[billing.CardVault]{}}}, Errors: codes("service_unavailable"), Handler: h(handlers.ListCustodians)},
	{Method: GET, Path: "/v1/card-vaults/stats", Group: MerchantConfig, Level: LevelRead, Auth: AuthMerchant, Name: "ListCardVaultStats",
		Doc: "ListCardVaultStats summarizes active vaulted cards and distinct customers for each merchant card vault, " +
			"including declared external vaults, the hosted platform vault when registered, and each direct-card PSP's built-in self-scoped vault.",
		Responses: []Reply{{200, billing.ListPage[billing.CardVaultStats]{}}}, Errors: codes("service_unavailable"), Handler: h(handlers.ListCardVaultStats)},
	{Method: GET, Path: "/v1/psps", Group: MerchantConfig, Level: LevelRead, Auth: AuthMerchant, Name: "ListPSPs",
		Doc:   "ListPSPs lists the merchant's PSPs, newest first. Credential values are never returned.",
		Query: billing.PSPListParams{}, Responses: []Reply{{200, billing.ListPage[billing.PSP]{}}}, Errors: codes("invalid_cursor", "invalid_param", "invalid_query", "service_unavailable"), Handler: h(handlers.ListPSPs)},
	{Method: GET, Path: "/v1/connections", Group: MerchantConfig, Level: LevelRead, Auth: AuthMerchant, Name: "ListConnections",
		Doc: "ListConnections is each PSP still carrying work and its link to the provider: the PSP with its status " +
			"and how far its record is complete, when its last webhook arrived and how many were refused or out of " +
			"step since the start of yesterday (UTC), and how many subscriptions wait for a read of it.",
		Responses: []Reply{{200, billing.ListPage[billing.Connection]{}}}, Errors: codes("service_unavailable"), Handler: h(handlers.ListConnections)},
	{Method: GET, Path: "/v1/provider-reads", Group: MerchantConfig, Level: LevelRead, Auth: AuthMerchant, Name: "ListProviderReads",
		Doc: "ListProviderReads is each PSP still carrying work and how far OpenRails has read it at its provider: " +
			"the catch-up of the subscriptions imports landed (read of total, what is queued, when it finishes at " +
			"the last hour's pace) and the daily read of its new transactions (read through, how many its latest " +
			"read answered). Only NMI is read today; other PSPs list as not readable.",
		Responses: []Reply{{200, billing.ListPage[billing.ProviderRead]{}}}, Errors: codes("service_unavailable"), Handler: h(handlers.ListProviderReads)},
	{Method: POST, Path: "/v1/provider-reads", Group: MerchantConfig, Level: LevelUpdate, Auth: AuthMerchant, Name: "CreateProviderRead",
		Doc: "CreateProviderRead reads a PSP's provider now: the subscriptions named, or the named customers' on that PSP " +
			"(at most MaxBatchItems ids), or its transactions in [from, to) again (at most 92 days). Reads run in " +
			"the background, write nothing to the provider, and record money facts; anything else they find is " +
			"proposed. CreatePSPImport reads the whole account.",
		Request: billing.CreateProviderReadParams{}, Responses: []Reply{{202, billing.ProviderReadRequest{}}}, Errors: codes("invalid_param", "resource_not_found", "service_unavailable"), Handler: h(handlers.CreateProviderRead)},
	{Method: POST, Path: "/v1/psps", Group: MerchantConfig, Level: LevelUpdate, Auth: AuthMerchant, Name: "CreatePSP", When: FeatureMerchantConfigManages,
		Doc: "CreatePSP arms a PSP. Credentials are write-only and are checked with the provider before anything " +
			"is stored. It needs merchant configuration held in Vault.",
		Request: billing.CreatePSPParams{}, Responses: []Reply{{201, billing.PSP{}}}, Errors: pspWriteErrors("platform_vault_mixed_class", "platform_vault_unavailable", "psp_claim_requires_proof", "psp_environment_refused", "psp_exists", "psp_key_taken", "resource_conflict"), Handler: h(handlers.CreatePSP)},
	{Method: GET, Path: "/v1/psps/{id}", Group: MerchantConfig, Level: LevelRead, Auth: AuthMerchant, Name: "GetPSP",
		Doc:       "GetPSP reads one PSP.",
		Responses: []Reply{{200, billing.PSP{}}}, Errors: codes("invalid_param", "resource_not_found", "service_unavailable"), Handler: h(handlers.GetPSP)},
	// Settings change, credentials rotate and the PSP archives or restores
	// here. Archiving and restoring never call the provider: a terminated
	// account archives too, and an archived account restores with
	// takes_new_payments off so credentials can be updated before routing new
	// checkouts.
	{Method: PATCH, Path: "/v1/psps/{id}", Group: MerchantConfig, Level: LevelUpdate, Auth: AuthMerchant, Name: "UpdatePSP", When: FeatureMerchantConfigManages,
		Doc: "UpdatePSP changes a PSP's settings, updates a Solana PSP's treasury wallet address, rotates its credentials " +
			"(checked with the provider first), clears stored credentials without archiving it, or archives/restores it. " +
			"It needs merchant configuration held in Vault.",
		Request: billing.UpdatePSPParams{}, Responses: []Reply{{200, billing.PSP{}}}, Errors: pspWriteErrors("platform_vault_mixed_class", "platform_vault_unavailable", "psp_environment_refused", "psp_exists", "psp_last_active", "resource_conflict", "resource_not_found"), Handler: h(handlers.UpdatePSP)},
	{Method: DELETE, Path: "/v1/psps/{id}", Group: MerchantConfig, Level: LevelUpdate, Auth: AuthMerchant, Name: "DeletePSP", When: FeatureMerchantConfigManages,
		Doc: "DeletePSP permanently deletes a PSP that has no tied subscriptions, payments, or other billing history, " +
			"removing both its Vault document and database row. A PSP with existing billing history is refused with " +
			"resource_conflict and must be archived instead. A PSP named by payment failover or checkout fallback settings also returns " +
			"resource_conflict and names the reference to remove first. Deletion needs merchant configuration held in Vault.",
		Responses: []Reply{{200, billing.DeleteResult{}}}, Errors: codes("invalid_param", "resource_conflict", "resource_not_found", "revision_mismatch", "service_unavailable"), Handler: h(handlers.DeletePSP)},
	// Which PSP a purchase would get, and why. A projection of the
	// PSP catalog, so it takes the same read.
	{Method: POST, Path: "/v1/psps/routing-preview", Group: MerchantConfig, Level: LevelRead, Auth: AuthMerchant, Name: "PreviewPSPRouting",
		Doc: "PreviewPSPRouting reports which PSP a purchase for a price would use, and why each other PSP was " +
			"passed over. Nothing is created.",
		Request: billing.PreviewPSPRoutingParams{}, Responses: []Reply{{200, billing.PSPRoutingPreview{}}}, Errors: codes("invalid_param"), Handler: h(handlers.PreviewPSPRouting)},

	// The provider callback surface. The provider's account identity resolves
	// its merchant; runtime bindings and signatures remain mandatory. The body
	// is the provider's own payload.
	{Method: POST, Path: "/v1/webhooks/{rail}/{account_id}", Group: Webhooks, Auth: AuthProvider, NoConn: true, Bucket: "webhook",
		Query: handlers.WebhookQuery{}, Request: Stream{ContentType: "application/json"}, Responses: []Reply{{200, handlers.WebhookReceipt{}}}, Errors: codes("authentication_required", "invalid_param", "resource_access_denied", "service_unavailable", "webhook_account_mismatch"), Handler: h(handlers.Webhook)},
	// A CCBill PSP's webhook URL ends in its secret webhook token; CCBill
	// appends its own query. Any other rail answers route_not_found.
	{Method: POST, Path: "/v1/webhooks/{rail}/{account_id}/{token}", Group: Webhooks, Auth: AuthProvider, NoConn: true, Bucket: "webhook",
		Query: handlers.WebhookQuery{}, Request: Stream{ContentType: "application/json"}, Responses: []Reply{{200, handlers.WebhookReceipt{}}}, Errors: codes("authentication_required", "invalid_param", "resource_access_denied", "route_not_found", "service_unavailable", "webhook_account_mismatch"), Handler: h(handlers.Webhook)},
}
