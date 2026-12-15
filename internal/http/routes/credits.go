package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/handlers"
	"github.com/open-rails/openrails/internal/http/middleware"
	"github.com/open-rails/openrails/internal/service"
)

// customerErrors are the codes of a route addressed to one customer.
var customerErrors = []billing.ErrorCode{billing.CodeInvalidCustomerID, billing.CodeServiceCredentialCustomerScopeDenied}

func withCustomer(list ...billing.ErrorCode) []billing.ErrorCode {
	return codes(append(list, customerErrors...)...)
}

// creditsRoutes is a customer's prepaid money: credit grants, its credit balance and
// what moved it.
var creditsRoutes = []Route{
	{Method: POST, Path: "/v1/credit-grants", Group: Admin, Auth: AuthMerchant, Name: "CreateCreditGrant", Level: LevelUpdate, Limit: middleware.AdminOperationGrant,
		Doc: "CreateCreditGrant grants prepaid credit to one customer, optionally scoped to specific products, meters or " +
			"invoice origins. SourceID makes it idempotent per customer: an identical retry answers the existing grant " +
			"with Replayed set; one with a different amount, currency, expiry, priority, scope or funding source is " +
			"refused with billing.ErrIdempotencyKeyReused.",
		Request: billing.CreateCreditGrantParams{}, Responses: []Reply{{201, billing.CreditGrant{}}, {200, billing.CreditGrant{}}},
		Errors: codes("currency_unsupported", "idempotency_key_reused", "invalid_param", billing.CodeServiceCredentialCustomerScopeDenied), Handler: h(handlers.CreateWalletGrant), Service: (*service.Service).CreateWalletGrant},
	{Method: POST, Path: "/v1/credit-grants/batch", Group: Admin, Auth: AuthMerchant, Name: "CreateCreditGrants", Level: LevelUpdate, Limit: middleware.AdminOperationGrant,
		Doc: "CreateCreditGrants grants 1 to billing.MaxBatchItems credits, across any customers, all or none; the " +
			"answer is in request order. Each grant may optionally be scoped to specific products, meters or invoice " +
			"origins. Each item's SourceID makes it idempotent per customer: an identical retry answers the existing " +
			"grant with Replayed set, one with a different amount, currency, expiry, priority, scope or funding source " +
			"refuses the batch with billing.ErrIdempotencyKeyReused.",
		Request: billing.CreateCreditGrantBatchParams{}, Responses: []Reply{{201, billing.CreateCreditGrantBatchResult{}}, {200, billing.CreateCreditGrantBatchResult{}}},
		Errors: codes("currency_unsupported", "idempotency_key_reused", "invalid_param", billing.CodeServiceCredentialCustomerScopeDenied), Handler: h(handlers.CreateWalletGrants), Service: (*service.Service).CreateWalletGrants},
	{Method: GET, Path: "/v1/credit-grants", Group: Admin, Auth: AuthMerchant, Name: "ListCreditGrants", Level: LevelRead,
		Doc: "ListCreditGrants lists params.CustomerID's credit grants, newest first, or the grants params.IDs " +
			"names.",
		Query: billing.CreditGrantListParams{}, Responses: []Reply{{200, billing.ListPage[billing.CreditGrant]{}}},
		Errors: withCustomer("invalid_cursor"), Handler: h(handlers.ListWalletGrants), Service: (*service.Service).ListWalletGrants},
	{Method: GET, Path: "/v1/credit-grants/{id}", Group: Admin, Auth: AuthMerchant, Name: "GetCreditGrant", Level: LevelRead,
		Doc:       "GetCreditGrant reads one credit grant.",
		Responses: []Reply{{200, billing.CreditGrant{}}}, Errors: codes("resource_not_found", "invalid_param"), Handler: h(handlers.GetWalletGrant), Service: (*service.Service).GetWalletGrant},
	{Method: GET, Path: "/v1/customers/{customer_id}/credit-transactions", Group: Admin, Auth: AuthMerchant, Name: "ListCreditTransactions", Level: LevelRead,
		Doc: "ListCreditTransactions lists a customer's credit transactions in one currency, newest first, each with " +
			"the balance after it, or the transactions params.IDs names.",
		Query: billing.CreditTransactionListParams{}, Responses: []Reply{{200, billing.ListPage[billing.CreditTransaction]{}}},
		Errors: withCustomer("currency_unsupported", "invalid_cursor"), Handler: h(handlers.ListWalletTransactions), Service: (*service.Service).ListWalletTransactions},
	{Method: GET, Path: "/v1/customers/{customer_id}/credit-balance", Group: Admin, Auth: AuthMerchant, Name: "GetCreditBalance", Level: LevelRead,
		Doc:   "GetCreditBalance reads a customer's credit balance in params.Currency: its balance, what is pending against it, and what the customer owes there (its receivable).",
		Query: billing.GetCreditBalanceParams{}, Responses: []Reply{{200, billing.CreditBalance{}}}, Errors: withCustomer("currency_unsupported"), Handler: h(handlers.GetWallet), Service: (*service.Service).GetWallet},
	{Method: GET, Path: "/v1/me", Group: Customer, Auth: AuthCustomer,
		Responses: []Reply{{200, billing.CustomerAccount{}}}, Handler: h(handlers.GetMe)},
	{Method: PUT, Path: "/v1/me/low-balance-lines/{currency}", Group: Customer, Auth: AuthCustomer,
		Request: billing.SetLowBalanceLineParams{}, Responses: []Reply{{200, billing.EffectiveLowBalanceLine{}}},
		Errors: codes("currency_unsupported", "invalid_param"), Handler: h(handlers.SetMyLowBalanceLine)},
	{Method: GET, Path: "/v1/me/credit-transactions", Group: Customer, Auth: AuthCustomer,
		Query: handlers.MyWalletTransactionListQuery{}, Responses: []Reply{{200, billing.ListPage[billing.CreditTransaction]{}}},
		Errors: codes("currency_unsupported", "invalid_cursor"), Handler: h(handlers.ListMyWalletTransactions)},
}
