package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/handlers"
	"github.com/open-rails/openrails/internal/http/middleware"
)

// customerErrors are the codes of a route addressed to one customer.
var customerErrors = []billing.ErrorCode{billing.CodeInvalidCustomerID, billing.CodeServiceCredentialCustomerScopeDenied}

func withCustomer(list ...billing.ErrorCode) []billing.ErrorCode {
	return codes(append(list, customerErrors...)...)
}

// creditsRoutes is a customer's prepaid money: wallet grants, its wallet and
// what moved it.
var creditsRoutes = []Route{
	{Method: POST, Path: "/v1/wallet-grants", Group: Admin, Auth: AuthMerchant, Name: "CreateWalletGrant", Level: LevelUpdate, Limit: middleware.AdminOperationGrant,
		Doc: "CreateWalletGrant grants prepaid credit to one customer. SourceID makes it idempotent per customer: an " +
			"identical retry answers the existing grant with Replayed set; one with a different amount, currency, expiry " +
			"or funding source is refused with billing.ErrIdempotencyKeyReused.",
		Request: billing.CreateWalletGrantParams{}, Responses: []Reply{{201, billing.WalletGrant{}}, {200, billing.WalletGrant{}}},
		Errors: codes("currency_unsupported", "idempotency_key_reused", "invalid_param", billing.CodeServiceCredentialCustomerScopeDenied), Handler: h(handlers.CreateWalletGrant)},
	{Method: POST, Path: "/v1/wallet-grants/batch", Group: Admin, Auth: AuthMerchant, Name: "CreateWalletGrants", Level: LevelUpdate, Limit: middleware.AdminOperationGrant,
		Doc: "CreateWalletGrants grants 1 to billing.MaxBatchItems credits, across any customers, all or none; the " +
			"answer is in request order. Each item's SourceID makes it idempotent per customer: an identical " +
			"retry answers the existing grant with Replayed set, one with a different amount, currency, expiry or funding source " +
			"refuses the batch with billing.ErrIdempotencyKeyReused.",
		Request: billing.CreateWalletGrantBatchParams{}, Responses: []Reply{{201, billing.CreateWalletGrantBatchResult{}}, {200, billing.CreateWalletGrantBatchResult{}}},
		Errors: codes("currency_unsupported", "idempotency_key_reused", "invalid_param", billing.CodeServiceCredentialCustomerScopeDenied), Handler: h(handlers.CreateWalletGrants)},
	{Method: GET, Path: "/v1/wallet-grants", Group: Admin, Auth: AuthMerchant, Name: "ListWalletGrants", Level: LevelRead,
		Doc: "ListWalletGrants lists params.CustomerID's wallet grants, newest first, or the grants params.IDs " +
			"names.",
		Query: billing.WalletGrantListParams{}, Responses: []Reply{{200, billing.ListPage[billing.WalletGrant]{}}},
		Errors: withCustomer("invalid_cursor"), Handler: h(handlers.ListWalletGrants)},
	{Method: GET, Path: "/v1/wallet-grants/{id}", Group: Admin, Auth: AuthMerchant, Name: "GetWalletGrant", Level: LevelRead,
		Doc:       "GetWalletGrant reads one wallet grant.",
		Responses: []Reply{{200, billing.WalletGrant{}}}, Errors: codes("resource_not_found", "invalid_param"), Handler: h(handlers.GetWalletGrant)},
	{Method: GET, Path: "/v1/customers/{customer_id}/wallet/transactions", Group: Admin, Auth: AuthMerchant, Name: "ListWalletTransactions", Level: LevelRead,
		Doc: "ListWalletTransactions lists a customer's wallet transactions in one currency, newest first, each with " +
			"the wallet's balance after it, or the transactions params.IDs names.",
		Query: billing.WalletTransactionListParams{}, Responses: []Reply{{200, billing.ListPage[billing.WalletTransaction]{}}},
		Errors: withCustomer("currency_unsupported", "invalid_cursor"), Handler: h(handlers.ListWalletTransactions)},
	{Method: GET, Path: "/v1/customers/{customer_id}/wallet", Group: Admin, Auth: AuthMerchant, Name: "GetWallet", Level: LevelRead,
		Doc:   "GetWallet reads a customer's wallet in params.Currency: its balance, what is pending against it, and what the customer owes there (its receivable).",
		Query: billing.GetWalletParams{}, Responses: []Reply{{200, billing.Wallet{}}}, Errors: withCustomer("currency_unsupported"), Handler: h(handlers.GetWallet)},
	{Method: GET, Path: "/v1/me", Group: Customer, Auth: AuthCustomer,
		Responses: []Reply{{200, billing.CustomerAccount{}}}, Handler: h(handlers.GetMe)},
	{Method: PUT, Path: "/v1/me/low-balance-lines/{currency}", Group: Customer, Auth: AuthCustomer,
		Request: billing.SetLowBalanceLineParams{}, Responses: []Reply{{200, billing.EffectiveLowBalanceLine{}}},
		Errors: codes("currency_unsupported", "invalid_param"), Handler: h(handlers.SetMyLowBalanceLine)},
	{Method: GET, Path: "/v1/me/wallet/transactions", Group: Customer, Auth: AuthCustomer,
		Query: handlers.MyWalletTransactionListQuery{}, Responses: []Reply{{200, billing.ListPage[billing.WalletTransaction]{}}},
		Errors: codes("currency_unsupported", "invalid_cursor"), Handler: h(handlers.ListMyWalletTransactions)},
}
