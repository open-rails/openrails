package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/handlers"
	"github.com/open-rails/openrails/internal/modules/commits"
)

var (
	commitCreateErrors = codes(
		billing.CodeCurrencyUnsupported,
		billing.CodeIdempotencyKeyReused,
		billing.CodeInvalidParam,
		billing.CodeResourceConflict,
		billing.CodeResourceNotFound,
		billing.CodeServiceUnavailable,
	)
	commitReadErrors = codes(
		billing.CodeInvalidCursor,
		billing.CodeInvalidParam,
		billing.CodeInvalidQuery,
		billing.CodeResourceNotFound,
		billing.CodeServiceUnavailable,
	)
	commitCancelErrors = codes(
		billing.CodeInvalidParam,
		billing.CodeResourceConflict,
		billing.CodeResourceNotFound,
		billing.CodeServiceUnavailable,
	)
)

// commitsRoutes manages first-class prepaid credit commitments and postpaid
// minimum spend commitments (MARCs).
var commitsRoutes = []Route{
	{Method: POST, Path: "/v1/commits", Group: Admin, Auth: AuthMerchant, Level: LevelUpdate, IdempotencyKey: true, Name: "CreateCommit",
		Doc: "CreateCommit creates a prepaid or postpaid commit with an explicit or evenly split installment schedule, " +
			"immediately processing any tranche already due.",
		Request: billing.CreateCommitParams{}, Responses: []Reply{{200, billing.Commit{}}, {201, billing.Commit{}}},
		Errors: commitCreateErrors, Handler: h(handlers.CreateCommit), Service: (*commits.Service).CreateCommit},
	{Method: GET, Path: "/v1/commits/{id}", Group: Admin, Auth: AuthMerchant, Level: LevelRead, Name: "GetCommit",
		Doc:       "GetCommit reads one commit and its ordered installment tranches.",
		Responses: []Reply{{200, billing.Commit{}}},
		Errors:    commitReadErrors, Handler: h(handlers.GetCommit), Service: (*commits.Service).GetCommit},
	{Method: GET, Path: "/v1/commits", Group: Admin, Auth: AuthMerchant, Level: LevelRead, Name: "ListCommits",
		Doc:   "ListCommits lists the merchant's commits, newest first, optionally filtered by customer_id, kind, or status.",
		Query: billing.CommitListParams{}, Responses: []Reply{{200, billing.ListPage[billing.Commit]{}}},
		Errors: commitReadErrors, Handler: h(handlers.ListCommits), Service: (*commits.Service).ListCommits},
	{Method: POST, Path: "/v1/commits/{id}/cancel", Group: Admin, Auth: AuthMerchant, Level: LevelUpdate, Name: "CancelCommit",
		Doc:     "CancelCommit cancels future scheduled installments of a commit while keeping already issued invoices and minted grants intact.",
		Request: billing.CancelCommitParams{}, Responses: []Reply{{200, billing.Commit{}}},
		Errors: commitCancelErrors, Handler: h(handlers.CancelCommit), Service: (*commits.Service).CancelCommit},
}
