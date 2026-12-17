package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/internal/archivewire"
	"github.com/open-rails/openrails/internal/billingimport"
	"github.com/open-rails/openrails/internal/http/handlers"
	"github.com/open-rails/openrails/internal/service"
)

// merchantRoutes is the merchant itself: its configuration, outbound
// webhooks, portable archive and bulk import.
var merchantRoutes = []Route{
	{Method: GET, Path: "/v1/configuration", Group: MerchantConfig, Level: LevelRead, Auth: AuthMerchant, Name: "GetMerchantConfiguration", NoConn: true,
		Doc: "GetMerchantConfiguration reads the merchant's configuration, never its credentials, and its " +
			"revision.",
		Responses: []Reply{{200, billing.MerchantConfigurationState{}}}, Handler: h(handlers.GetMerchantConfiguration), Service: (*service.Service).GetMerchantConfigurationState},
	// Merchant configuration changes only where Vault holds it: a file is
	// read-only.
	{Method: PATCH, Path: "/v1/configuration", Group: MerchantConfig, Level: LevelUpdate, Auth: AuthMerchant, Name: "UpdateMerchantConfiguration", When: FeatureMerchantConfigManages, NoConn: true,
		Doc: "UpdateMerchantConfiguration merges params into the merchant's configuration and returns it. An explicit null clears a profile field, and omission preserves it. It needs " +
			"merchant configuration held in Vault: a configuration read from a file is read-only.",
		Request: billing.UpdateMerchantConfigurationParams{}, Responses: []Reply{{200, billing.MerchantConfigurationState{}}}, Errors: codes("event_store_required", "invalid_param", "merchant_unit_unsupported", "resource_conflict", "revision_mismatch", "service_unavailable"), Handler: h(handlers.UpdateMerchantConfiguration), Service: (*service.Service).UpdateMerchantConfiguration},

	// The operator controls: provider writes and destructive arming. They live
	// in the database, so they change wherever the configuration is read from.
	{Method: GET, Path: "/v1/controls", Group: MerchantConfig, Level: LevelRead, Auth: AuthMerchant, Name: "GetMerchantControls",
		Doc: "GetMerchantControls reads the merchant's operator controls: its provider writes, whether its destructive " +
			"actions are armed, and the last change. A new merchant is readonly and disarmed.",
		Responses: []Reply{{200, ops.MerchantControls{}}}, Errors: codes("service_unavailable"), Handler: h(handlers.GetMerchantControls), Service: (*service.Service).MerchantControls},
	{Method: PATCH, Path: "/v1/controls", Group: MerchantConfig, Level: LevelUpdate, Auth: AuthMerchant, Name: "UpdateMerchantControls", Person: true,
		Doc: "UpdateMerchantControls changes the merchant's operator controls and records the change, with its reason, " +
			"in the configuration history; a control already at its value records nothing. Writes full lets OpenRails " +
			"charge, refund and cancel at the merchant's providers. Only a person signed in, or the in-process host, " +
			"changes them.",
		Request: ops.UpdateMerchantControlsParams{}, Responses: []Reply{{200, ops.MerchantControls{}}}, Errors: codes("invalid_param", "person_required", "service_unavailable"), Handler: h(handlers.UpdateMerchantControls), Service: (*service.Service).UpdateMerchantControls},

	// What changed in the catalog and the configuration, and who changed it.
	{Method: GET, Path: "/v1/changes", Group: MerchantConfig, Level: LevelRead, Auth: AuthMerchant, Name: "ListChanges",
		Doc: "ListChanges lists the merchant's configuration history, newest first: each change to a product, price, " +
			"meter or limit, to the merchant, messages, PSP, custodian, tax and shipping provider documents and to its operator controls, with who made it " +
			"and how. A credential " +
			"reads \"changed\", never its value. ObjectType and ObjectID narrow it to one object, Since and Until to a " +
			"time range.",
		Query: billing.LogListParams{}, Responses: []Reply{{200, billing.ListPage[billing.LogEntry]{}}}, Errors: codes("invalid_cursor", "invalid_param", "invalid_query", "service_unavailable"), Handler: h(handlers.ListChanges)},

	// The portable billing archive. Archives own their snapshot/restore
	// transaction and its merchant pin; no outer merchant connection is held
	// while transferring the artifact.
	{Method: GET, Path: "/v1/billing-archive", Group: MerchantConfig, Level: LevelUpdate, Auth: AuthMerchant, Name: "ExportBillingArchive", NoConn: true,
		Doc: "ExportBillingArchive writes the bound merchant's versioned billing archive. Stop source writers for " +
			"the final cutover export. Authentication identities, provider credentials and live jobs are not " +
			"portable billing records.\n\n" +
			"The writer may contain incomplete bytes when an error is returned; publish a file only after " +
			"success. The Client verifies the archive's integrity footer, and uses the same credential, merchant " +
			"binding and timeout as other methods.",
		Responses: []Reply{{200, Stream{ContentType: "application/x-ndjson"}}}, Errors: codes("billing_archive_platform_cards", "billing_archive_unavailable", "billing_archive_unsupported_state"), Handler: h(handlers.ExportBillingArchive)},
	{Method: POST, Path: "/v1/billing-archive", Group: MerchantConfig, Level: LevelUpdate, Auth: AuthMerchant, Name: "ImportBillingArchive", NoConn: true, MaxBodyBytes: archivewire.MaxBytes, StreamingBody: true,
		Doc: "ImportBillingArchive atomically restores an archive into an empty destination with the same merchant " +
			"UUID. Provision destination authority separately and keep destination workers stopped through " +
			"restoration and reconfiguration. No provider call is made. A lost response can be retried with the " +
			"same archive.",
		Request: Stream{ContentType: "application/x-ndjson"}, Responses: []Reply{{200, billing.BillingArchiveImport{}}},
		Errors: codes("billing_archive_integrity", "billing_archive_invalid_artifact", "billing_archive_merchant_mismatch", "billing_archive_not_empty", "billing_archive_platform_cards", "billing_archive_unavailable", "billing_archive_unsupported_state", "request_body_too_large"), Handler: h(handlers.ImportBillingArchive)},
	// The merchant's book: what its providers cannot state, posted in batches
	// as often as the host likes; the import pins its own merchant connection.
	{Method: POST, Path: "/v1/billing-import", Group: MerchantConfig, Level: LevelUpdate, Auth: AuthMerchant, Name: "ImportBilling", NoConn: true,
		Doc: "ImportBilling lands a batch of the bound merchant's book: customers, their card and customer links, " +
			"provider subscriptions and how they ended, comps and one-off sales' access. It is keyed by source ids: " +
			"what is new is created, what the book owns is updated, and a fact a read of the provider established is " +
			"never changed. It records no money and cancels nothing; new subscriptions are read from their provider.",
		Request: billingimport.DeclaredBilling{}, Responses: []Reply{{200, billingimport.Result{}}}, Errors: codes("as_of_required", "invalid_param", "invalid_psp_reference", "rate_limit_exceeded", "resource_conflict"), Handler: h(handlers.ImportDeclaredBilling), Service: (*service.Service).ImportBilling},
	{Method: POST, Path: "/v1/billing-import/preview", Group: MerchantConfig, Level: LevelUpdate, Auth: AuthMerchant, Name: "PreviewBillingImport", NoConn: true,
		Doc: "PreviewBillingImport evaluates a book with the normal import rules and rolls back the result. " +
			"It reports the source rows that would be created, updated, skipped or blocked. Apply rechecks the current billing state.",
		Request: billingimport.DeclaredBilling{}, Responses: []Reply{{200, billingimport.Result{}}}, Errors: codes("as_of_required", "invalid_param", "invalid_psp_reference", "rate_limit_exceeded", "resource_conflict"), Handler: h(handlers.PreviewDeclaredBilling)},

	// PSP imports: pull a PSP's subscribers read-only, link them to customers
	// by the merchant's rules, and land the linked ones through the book.
	{Method: POST, Path: "/v1/psp-imports", Group: MerchantConfig, Level: LevelUpdate, Auth: AuthMerchant, Name: "CreatePSPImport",
		Doc: "CreatePSPImport pulls a PSP: OpenRails pulls its customers, saved cards, live subscriptions and " +
			"transaction history (reads only), reads again each plan or price its provider prices bind, and links " +
			"what it pulled to customers by the import's rules. One import per PSP pulls or applies at a time. The " +
			"pull runs in the background; GetPSPImport reports it. ListPSPImportPlans then lists the plans to map.",
		Request: billing.CreatePSPImportParams{}, Responses: []Reply{{202, billing.PSPImport{}}}, Errors: codes("invalid_param", "psp_import_in_progress", "resource_not_found", "service_unavailable"), Handler: h(handlers.CreatePSPImport)},
	{Method: GET, Path: "/v1/psp-imports", Group: MerchantConfig, Level: LevelRead, Auth: AuthMerchant, Name: "ListPSPImports",
		Doc:   "ListPSPImports lists the merchant's PSP imports, newest first: one PSP's when set.",
		Query: billing.PSPImportListParams{}, Responses: []Reply{{200, billing.ListPage[billing.PSPImport]{}}}, Errors: codes("invalid_cursor", "invalid_param", "invalid_query", "resource_not_found", "service_unavailable"), Handler: h(handlers.ListPSPImports)},
	{Method: GET, Path: "/v1/psp-imports/{id}", Group: MerchantConfig, Level: LevelRead, Auth: AuthMerchant, Name: "GetPSPImport",
		Doc:       "GetPSPImport reads one PSP import with its records counted.",
		Responses: []Reply{{200, billing.PSPImport{}}}, Errors: codes("invalid_param", "resource_not_found", "service_unavailable"), Handler: h(handlers.GetPSPImport)},
	{Method: PATCH, Path: "/v1/psp-imports/{id}", Group: MerchantConfig, Level: LevelUpdate, Auth: AuthMerchant, Name: "UpdatePSPImport",
		Doc:     "UpdatePSPImport replaces the import's rules; LinkPSPImport applies them.",
		Request: billing.UpdatePSPImportParams{}, Responses: []Reply{{200, billing.PSPImport{}}}, Errors: codes("invalid_param", "resource_not_found", "service_unavailable"), Handler: h(handlers.UpdatePSPImport)},
	{Method: DELETE, Path: "/v1/psp-imports/{id}", Group: MerchantConfig, Level: LevelUpdate, Auth: AuthMerchant, Name: "DeletePSPImport",
		Doc:       "DeletePSPImport deletes an import and its staged records; what it landed stays.",
		Responses: []Reply{{200, billing.DeleteResult{}}}, Errors: codes("invalid_param", "resource_conflict", "resource_not_found", "service_unavailable"), Handler: h(handlers.DeletePSPImport)},
	{Method: GET, Path: "/v1/psp-imports/{id}/records", Group: MerchantConfig, Level: LevelRead, Auth: AuthMerchant, Name: "ListPSPImportRecords",
		Doc: "ListPSPImportRecords lists an import's staged provider objects, by state or kind: the unmatched ones " +
			"are what no rule linked.",
		Query: billing.PSPImportRecordListParams{}, Responses: []Reply{{200, billing.ListPage[billing.PSPImportRecord]{}}}, Errors: codes("invalid_cursor", "invalid_param", "invalid_query", "resource_not_found", "service_unavailable"), Handler: h(handlers.ListPSPImportRecords)},
	{Method: GET, Path: "/v1/psp-imports/{id}/plans", Group: MerchantConfig, Level: LevelRead, Auth: AuthMerchant, Name: "ListPSPImportPlans",
		Doc: "ListPSPImportPlans lists the plans an import's subscriptions name, from what it staged: each with the " +
			"terms they state, how many name it and the provider price mapping it. Map each unmapped one by creating " +
			"a provider price; a plan its provider no longer has maps on these terms.",
		Query: billing.PSPImportPlanListParams{}, Responses: []Reply{{200, billing.ListPage[billing.PSPImportPlan]{}}}, Errors: codes("invalid_cursor", "invalid_param", "invalid_query", "resource_not_found", "service_unavailable"), Handler: h(handlers.ListPSPImportPlans)},
	{Method: POST, Path: "/v1/psp-imports/{id}/link", Group: MerchantConfig, Level: LevelUpdate, Auth: AuthMerchant, Name: "LinkPSPImport",
		Doc: "LinkPSPImport stores manual links and price picks, then relinks the import in the background: every " +
			"staged record not yet landed is linked again by the import's rules. The import is pulling until it has; " +
			"GetPSPImport reports it.",
		Request: billing.LinkPSPImportParams{}, Responses: []Reply{{202, billing.PSPImport{}}}, Errors: codes("invalid_param", "psp_import_in_progress", "resource_conflict", "resource_not_found", "service_unavailable"), Handler: h(handlers.LinkPSPImport)},
	{Method: POST, Path: "/v1/psp-imports/{id}/apply", Group: MerchantConfig, Level: LevelUpdate, Auth: AuthMerchant, Name: "ApplyPSPImport", Person: true,
		Doc: "ApplyPSPImport lands the import's linked records through the merchant's book: customers, their cards " +
			"and customer objects, and subscriptions, ended ones as the provider ended them; their history is read " +
			"from the provider afterwards. Only a person signed in, or the in-process host, applies. It runs in the " +
			"background. A subscription lands on the provider price mapping its plan; one whose plan is unmapped " +
			"stays blocked until it is mapped (CreateProviderPrice), linked and applied again.",
		Responses: []Reply{{202, billing.PSPImport{}}}, Errors: codes("invalid_param", "person_required", "psp_import_in_progress", "resource_conflict", "resource_not_found", "service_unavailable"), Handler: h(handlers.ApplyPSPImport)},
	// A PSP's own prices, read from the provider when asked, and which
	// provider price maps each.
	// A provider read pins no database connection while it waits.
	{Method: GET, Path: "/v1/provider-catalog", Group: MerchantConfig, Level: LevelRead, Auth: AuthMerchant, Name: "ListProviderCatalog", NoConn: true,
		Doc: "ListProviderCatalog reads one PSP's prices (Stripe prices, NMI plans) from the provider on each call, " +
			"each with the provider price mapping it: map one by creating a provider price. A provider that does not " +
			"answer is provider_price_unreadable; retry.",
		Query: billing.ProviderCatalogListParams{}, Responses: []Reply{{200, billing.ListPage[billing.ProviderCatalogPrice]{}}}, Errors: codes("invalid_cursor", "invalid_param", "invalid_query", "provider_price_unreadable", "resource_not_found", "service_unavailable"), Handler: h(handlers.ListProviderCatalog)},
}
