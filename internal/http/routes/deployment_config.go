package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/handlers"
	"github.com/open-rails/openrails/internal/http/middleware"
)

var deploymentConfigRoutes = []Route{
	{Method: GET, Path: "/v1/deployment/configuration", Group: MerchantConfig, Auth: AuthRoot, UnboundRoot: true, Level: LevelRead, Permission: needDeploymentConfigRead, NoConn: true, Name: "GetDeploymentConfiguration",
		Doc:       "Read the deployment's effective runtime configuration, Vault revision, config/env locks, shadowed keys and audit metadata (secrets redacted).",
		Responses: []Reply{{200, billing.DeploymentConfigurationState{}}},
		Errors:    codes("service_unavailable"),
		Handler:   h(handlers.GetDeploymentConfiguration)},
	{Method: PATCH, Path: "/v1/deployment/configuration", Group: MerchantConfig, Auth: AuthRoot, UnboundRoot: true, Level: LevelUpdate, Permission: needDeploymentConfigManage, Person: true, Limit: middleware.AdminOperationDeploymentConfig, NoConn: true, Name: "UpdateDeploymentConfiguration",
		Doc:       "Merge unlocked deployment runtime configuration fields into Vault KV v2 with check-and-set and hot-reload across replicas.",
		Request:   billing.UpdateDeploymentConfigurationParams{},
		Responses: []Reply{{200, billing.DeploymentConfigurationState{}}},
		Errors:    codes("invalid_param", "config_field_locked", "deployment_config_read_only", "revision_mismatch", "service_unavailable", "person_required", "rate_limit_exceeded"),
		ErrorMetadata: map[string]any{
			"locked_fields": map[string]billing.DeploymentConfigLock{},
			"revision":      int64(0),
		},
		Handler: h(handlers.UpdateDeploymentConfiguration)},
	{Method: POST, Path: "/v1/deployment/configuration/solana-cranker/generate", Group: MerchantConfig, Auth: AuthRoot, UnboundRoot: true, Level: LevelUpdate, Permission: needDeploymentConfigManage, Person: true, Limit: middleware.AdminOperationDeploymentConfig, NoConn: true, Name: "GenerateSolanaCranker",
		Doc:       "Explicitly generate a new Solana cranker Ed25519 key in Vault Transit (when available) or Vault KV v2 and append it to solana.crankers.",
		Request:   billing.GenerateSolanaCrankerParams{},
		Responses: []Reply{{200, billing.DeploymentConfigurationState{}}},
		Errors:    codes("invalid_param", "config_field_locked", "deployment_config_read_only", "revision_mismatch", "service_unavailable", "person_required", "rate_limit_exceeded"),
		ErrorMetadata: map[string]any{
			"locked_fields": map[string]billing.DeploymentConfigLock{},
			"revision":      int64(0),
		},
		Handler: h(handlers.GenerateSolanaCranker)},
	{Method: GET, Path: "/v1/deployment/configuration/history", Group: MerchantConfig, Auth: AuthRoot, UnboundRoot: true, Level: LevelRead, Permission: needDeploymentConfigRead, NoConn: true, Name: "ListDeploymentConfigurationHistory",
		Doc:       "List Vault KV v2 deployment configuration revisions with redacted field diffs and per-version audit provenance.",
		Query:     billing.DeploymentConfigHistoryParams{},
		Responses: []Reply{{200, billing.DeploymentConfigHistoryPage{}}},
		Errors:    codes("service_unavailable"),
		Handler:   h(handlers.ListDeploymentConfigurationHistory)},
	{Method: GET, Path: "/v1/deployment/configuration/export", Group: MerchantConfig, Auth: AuthRoot, UnboundRoot: true, Level: LevelRead, Permission: needDeploymentConfigRead, NoConn: true, Name: "ExportDeploymentConfiguration",
		Doc:       "Export the deployment's effective runtime configuration as valid YAML with secrets stripped.",
		Query:     billing.DeploymentConfigExportParams{},
		Responses: []Reply{{200, Stream{ContentType: "text/yaml"}}},
		Errors:    codes("service_unavailable"),
		Handler:   h(handlers.ExportDeploymentConfiguration)},
}
