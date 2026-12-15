package handlers

import (
	"net/http"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/modules/commits"
)

// CreateCommit handles POST /v1/commits.
func CreateCommit(r *httprequest.Request) {
	var body billing.CreateCommitParams
	if !r.BindJSON(&body) {
		return
	}
	svc, ok := commitsService(r)
	if !ok {
		return
	}
	out, replayed, err := svc.CreateCommit(r.Request.Context(), r.Header("Idempotency-Key"), body)
	if err != nil {
		writeRefusal(r, err, "commit creation failed")
		return
	}
	status := http.StatusCreated
	if replayed {
		status = http.StatusOK
		r.SetHeader("Idempotent-Replayed", "true")
	}
	r.SetHeader("Cache-Control", "no-store")
	r.JSON(status, out)
}

// GetCommit handles GET /v1/commits/{id}.
func GetCommit(r *httprequest.Request) {
	id, ok := commitIDParam(r, "id")
	if !ok {
		return
	}
	svc, ok := commitsService(r)
	if !ok {
		return
	}
	out, err := svc.GetCommit(r.Request.Context(), id)
	if err != nil {
		writeRefusal(r, err, "commit read failed")
		return
	}
	r.SetHeader("Cache-Control", "no-store")
	r.SuccessJSON(out)
}

// ListCommits handles GET /v1/commits.
func ListCommits(r *httprequest.Request) {
	var params billing.CommitListParams
	if !bindList(r, &params, &params.PageRequest) {
		return
	}
	svc, ok := commitsService(r)
	if !ok {
		return
	}
	out, err := svc.ListCommits(r.Request.Context(), params)
	if err != nil {
		writeRefusal(r, err, "commit list failed")
		return
	}
	r.SetHeader("Cache-Control", "no-store")
	r.SuccessJSON(out)
}

// CancelCommit handles POST /v1/commits/{id}/cancel.
func CancelCommit(r *httprequest.Request) {
	id, ok := commitIDParam(r, "id")
	if !ok {
		return
	}
	var body billing.CancelCommitParams
	if !r.BindJSON(&body) {
		return
	}
	svc, ok := commitsService(r)
	if !ok {
		return
	}
	out, err := svc.CancelCommit(r.Request.Context(), id, body)
	if err != nil {
		writeRefusal(r, err, "commit cancellation failed")
		return
	}
	r.SetHeader("Cache-Control", "no-store")
	r.SuccessJSON(out)
}

func commitsService(r *httprequest.Request) (*commits.Service, bool) {
	if r.State == nil || r.State.Commits == nil {
		r.ErrorCode(billing.CodeServiceUnavailable, "commits unavailable")
		return nil, false
	}
	return r.State.Commits, true
}

func commitIDParam(r *httprequest.Request, name string) (billing.CommitID, bool) {
	id, err := billing.ParseCommitID(r.Param(name))
	if err != nil || id.IsZero() {
		r.APIError(api.Coded(billing.CodeResourceNotFound, "Commit not found.").WithParam(name))
		return billing.CommitID{}, false
	}
	return id, true
}
