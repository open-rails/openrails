package handlers

import (
	"fmt"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/pagination"
)

type batchID interface {
	comparable
	IsZero() bool
}

// batchItems refuses a batch that is empty or longer than limit.
func batchItems(r *httprequest.Request, n, limit int) bool {
	if n == 0 || n > limit {
		r.APIError(api.Coded(billing.CodeInvalidParam, fmt.Sprintf("items must hold 1 to %d items", limit)).WithParam("items"))
		return false
	}
	return true
}

// bindList reads a list route's query into params, and its page bounded
// (Request.Page) into page, a field of params.
func bindList[T any](r *httprequest.Request, params *T, page *billing.PageRequest) bool {
	if !r.BindQuery(params) {
		return false
	}
	var ok bool
	*page, ok = r.Page()
	return ok
}

// listIDs is a List's ids filter as the mount decoded and bounded it: the
// named ids without repeats, or nil when the request names none.
func listIDs[T batchID](r *httprequest.Request, ids []T) ([]T, bool) {
	return uniqueIDs(r, "ids", ids)
}

// uniqueIDs checks the id list of parameter name (pagination.IDs),
// answering its refusal.
func uniqueIDs[T batchID](r *httprequest.Request, name string, ids []T) ([]T, bool) {
	out, err := pagination.IDs(name, ids)
	if err != nil {
		writeRefusal(r, err, "invalid ids")
		return nil, false
	}
	return out, true
}

// pathID reads the {id} path parameter as a typed id: 400 invalid_param when
// it is not one.
func pathID[T interface{ IsZero() bool }](r *httprequest.Request, parse func(string) (T, error)) (T, bool) {
	id, err := parse(r.Param("id"))
	if err != nil || id.IsZero() {
		r.APIError(api.Coded(billing.CodeInvalidParam, "id is invalid").WithParam("id"))
		var zero T
		return zero, false
	}
	return id, true
}
