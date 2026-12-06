package handlers

import (
	"bytes"
	"cmp"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/deploymentdocs"
	"github.com/open-rails/openrails/internal/history"
	httprequest "github.com/open-rails/openrails/internal/http/request"
)

// GetDeploymentConfiguration handles GET /v1/deployment/configuration.
func GetDeploymentConfiguration(r *httprequest.Request) {
	if r.State == nil || r.State.DeploymentConfig == nil {
		r.ErrorCode(billing.CodeServiceUnavailable, "deployment configuration is unavailable")
		return
	}
	state, err := r.State.DeploymentConfig.State(r.Request.Context())
	if err != nil {
		writeDeploymentConfigError(r, err, "read deployment configuration failed")
		return
	}
	r.SetHeader("Cache-Control", "no-store")
	r.SuccessJSON(state)
}

// UpdateDeploymentConfiguration handles PATCH /v1/deployment/configuration.
func UpdateDeploymentConfiguration(r *httprequest.Request) {
	var params billing.UpdateDeploymentConfigurationParams
	if !r.BindJSON(&params) {
		return
	}
	if r.State == nil || r.State.DeploymentConfig == nil {
		r.ErrorCode(billing.CodeServiceUnavailable, "deployment configuration is unavailable")
		return
	}
	state, err := r.State.DeploymentConfig.Update(r.Request.Context(), params, deploymentConfigAudit(r, params.Reason))
	if err != nil {
		writeDeploymentConfigError(r, err, "update deployment configuration failed")
		return
	}
	r.SetHeader("Cache-Control", "no-store")
	r.SuccessJSON(state)
}

// GenerateSolanaCranker handles POST /v1/deployment/configuration/solana-cranker/generate.
func GenerateSolanaCranker(r *httprequest.Request) {
	var params billing.GenerateSolanaCrankerParams
	if !r.BindOptionalJSON(&params) {
		return
	}
	if r.State == nil || r.State.DeploymentConfig == nil {
		r.ErrorCode(billing.CodeServiceUnavailable, "deployment configuration is unavailable")
		return
	}
	state, err := r.State.DeploymentConfig.GenerateSolanaCranker(r.Request.Context(), params, deploymentConfigAudit(r, params.Reason))
	if err != nil {
		writeDeploymentConfigError(r, err, "generate Solana cranker key failed")
		return
	}
	r.SetHeader("Cache-Control", "no-store")
	r.SuccessJSON(state)
}

// ListDeploymentConfigurationHistory handles GET /v1/deployment/configuration/history.
func ListDeploymentConfigurationHistory(r *httprequest.Request) {
	var params billing.DeploymentConfigHistoryParams
	if !r.BindQuery(&params) {
		return
	}
	if r.State == nil || r.State.DeploymentConfig == nil {
		r.ErrorCode(billing.CodeServiceUnavailable, "deployment configuration is unavailable")
		return
	}
	page, err := r.State.DeploymentConfig.History(r.Request.Context(), params.Limit)
	if err != nil {
		writeDeploymentConfigError(r, err, "read deployment configuration history failed")
		return
	}
	r.SetHeader("Cache-Control", "no-store")
	r.SuccessJSON(page)
}

// ExportDeploymentConfiguration handles GET /v1/deployment/configuration/export.
func ExportDeploymentConfiguration(r *httprequest.Request) {
	var params billing.DeploymentConfigExportParams
	if !r.BindQuery(&params) {
		return
	}
	if r.State == nil || r.State.DeploymentConfig == nil {
		r.ErrorCode(billing.CodeServiceUnavailable, "deployment configuration is unavailable")
		return
	}
	raw, err := r.State.DeploymentConfig.ExportYAML(r.Request.Context(), params.Clean)
	if err != nil {
		var val *deploymentdocs.ValidationError
		if errors.As(err, &val) {
			r.ErrorCode(billing.CodeServiceUnavailable, "deployment configuration in Vault is invalid: "+val.Message)
			return
		}
		writeDeploymentConfigError(r, err, "export deployment configuration failed")
		return
	}
	r.SetHeader("Cache-Control", "no-store")
	r.SetHeader("Content-Type", "text/yaml; charset=utf-8")
	_ = r.Stream(http.StatusOK, bytes.NewReader(raw))
}

func deploymentConfigAudit(r *httprequest.Request, reason string) billing.DeploymentConfigAudit {
	ctx := r.Request.Context()
	var actor, label string
	if rootCaller, ok := billingauth.RootFromContext(ctx); ok {
		actor = strings.TrimSpace(rootCaller.Identity.Subject)
		label = cmp.Or(strings.TrimSpace(rootCaller.Identity.Email), strings.TrimSpace(rootCaller.Identity.Username), actor)
	} else if staff, ok := billingauth.StaffFromContext(ctx); ok {
		actor = strings.TrimSpace(staff.Identity.Subject)
		label = cmp.Or(strings.TrimSpace(staff.Identity.Email), strings.TrimSpace(staff.Identity.Username), actor)
	}
	prov := history.ProvenanceAt(ctx, time.Time{})
	source := string(prov.Source)
	if source == "" {
		source = "api"
	}
	return billing.DeploymentConfigAudit{
		Actor:      actor,
		ActorLabel: label,
		Source:     source,
		Reason:     strings.TrimSpace(reason),
		RequestID:  r.RequestID(),
	}
}

func writeDeploymentConfigError(r *httprequest.Request, err error, fallback string) {
	var locked *deploymentdocs.LockedError
	var cas *deploymentdocs.CASMismatchError
	var val *deploymentdocs.ValidationError
	switch {
	case errors.Is(err, deploymentdocs.ErrReadOnly):
		r.APIError(api.Coded(billing.CodeDeploymentConfigReadOnly, err.Error()))
	case errors.As(err, &locked):
		r.APIError(api.Coded(billing.CodeConfigFieldLocked, locked.Error()).WithMetadata(map[string]any{
			"locked_fields": locked.Fields,
		}))
	case errors.As(err, &cas):
		r.APIError(api.Coded(billing.CodeRevisionMismatch, cas.Error()).WithMetadata(map[string]any{
			"revision": cas.Current,
		}))
	case errors.As(err, &val):
		apiErr := api.Coded(billing.CodeInvalidParam, val.Message)
		if val.Param != "" {
			apiErr = apiErr.WithParam(val.Param)
		}
		r.APIError(apiErr)
	case errors.Is(err, deploymentdocs.ErrUnavailable):
		r.APIError(api.Coded(billing.CodeServiceUnavailable, err.Error()))
	default:
		r.InternalError(fallback, err)
	}
}
