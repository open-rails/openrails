package app

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/deploymentdocs"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/integrations/vault"
	"github.com/open-rails/openrails/internal/logx"
)

const deploymentConfigIncidentSubject = "deployment.configuration"

// EffectiveConfig returns the live merged deployment runtime configuration,
// falling back to the boot-time Config when DeploymentConfig is not wired.
func (r *Runtime) EffectiveConfig() *billing.Config {
	if r == nil {
		return nil
	}
	if r.DeploymentConfig != nil {
		if eff := r.DeploymentConfig.Effective(); eff != nil {
			return eff
		}
	}
	return r.Config
}

// DeploymentConfigManageable reports whether deployment runtime configuration
// can be edited at runtime (Vault KV v2 is configured).
func (r *Runtime) DeploymentConfigManageable() bool {
	return r != nil && r.DeploymentConfig != nil && r.DeploymentConfig.Writable()
}

// SolanaRebillingArmed reports whether at least one Solana cranker is currently
// armed for recurring Solana plans and renewals.
func (r *Runtime) SolanaRebillingArmed() bool {
	return r != nil && r.SolanaCrankers.Len() > 0
}

// wireDeploymentConfig initializes the Vault-backed (or read-only) deployment
// runtime configuration cache and connects its hot-reload hooks. Login and the
// initial Vault load run later in readyDeploymentConfig: nothing here waits on
// Vault.
func (r *Runtime) wireDeploymentConfig(ctx context.Context, pins map[string]config.LockSource) {
	var source deploymentdocs.Source = deploymentdocs.ReadOnlySource{}
	if r.Vault != nil && r.Vault.KV != nil {
		if vs, err := deploymentdocs.NewVaultSource(r.Vault.KV, r.Config.Vault.ScopePrefix); err == nil {
			source = vs
		} else {
			r.Log.WarnContext(ctx, "deployment config: invalid vault scope prefix; falling back to read-only", logx.Err(err))
		}
	}
	cache := deploymentdocs.NewCache(r.Log, *r.Config, pins, source)
	if r.Vault != nil && r.Vault.Transit != nil && r.Vault.Err == nil {
		cache.SetTransit(r.Vault.Transit)
	}
	cache.SetAnnounce(deploymentdocs.Announcer(r.DB))
	cache.SetIncidentReporter(r.reportDeploymentConfigIncident)
	cache.SetSolanaArmedFunc(r.SolanaRebillingArmed)
	cache.OnChange(func(ctx context.Context, eff *billing.Config) {
		r.applyDeploymentConfigChange(ctx, eff)
	})
	r.DeploymentConfig = cache
}

// readyDeploymentConfig refreshes deployment configuration from Vault and
// starts the Postgres LISTEN/NOTIFY invalidation subscriber once.
func (r *Runtime) readyDeploymentConfig(ctx context.Context) {
	if r == nil || r.DeploymentConfig == nil || !r.DeploymentConfig.Writable() {
		return
	}
	if err := r.DeploymentConfig.Reload(ctx); err != nil && ctx.Err() == nil {
		r.Log.WarnContext(ctx, "deployment config: reload failed; serving last known good configuration", logx.Err(err))
	}
	if r.DB != nil && r.DB.Pool() != nil {
		r.deploymentConfigListen.Do(func() {
			r.Go("deployment config notifications", func(ctx context.Context) {
				r.DeploymentConfig.Listen(ctx, r.DB, r.DB.DataPool().Schema())
			})
		})
	}
}

func (r *Runtime) applyDeploymentConfigChange(ctx context.Context, eff *billing.Config) {
	if r == nil || eff == nil {
		return
	}
	if r.Merchants != nil {
		var pv *billing.CardVaultConfig
		var pkv *vault.KVv2Adapter
		if eff.CardVault != (billing.CardVaultConfig{}) {
			v := eff.CardVault
			pv = &v
			if mount, err := config.CardVaultKVMount(eff); err == nil && mount != "" && r.Vault != nil {
				pkv = r.Vault.KVAdapter(mount)
			}
		}
		r.Merchants.UpdatePlatformVault(pv, pkv)
	}
	r.ReloadSolanaCrankers(eff.Solana.Crankers)
}

func (r *Runtime) reportDeploymentConfigIncident(ctx context.Context, reason string) {
	if r == nil || r.DB == nil || r.DB.Pool() == nil {
		return
	}
	q := r.DB.GenDirectory()
	if reason == "" {
		if _, err := incidents.Resolve(ctx, q, uuid.Nil, incidents.ConfigInvalid, nil, deploymentConfigIncidentSubject); err != nil && ctx.Err() == nil {
			r.Log.WarnContext(ctx, "deployment config: resolving config.invalid incident failed", logx.Err(err))
		}
		return
	}
	evidence, err := json.Marshal(map[string]string{
		"subject": deploymentConfigIncidentSubject,
		"reason":  reason,
	})
	if err != nil {
		return
	}
	action := fmt.Sprintf("Deployment configuration in Vault is invalid (%s); keeping the last known good configuration until fixed.", reason)
	if _, err := incidents.Raise(ctx, q, incidents.Incident{
		Type:     incidents.ConfigInvalid,
		Subject:  deploymentConfigIncidentSubject,
		Severity: incidents.High,
		Action:   action,
		Evidence: evidence,
	}); err != nil && ctx.Err() == nil {
		r.Log.WarnContext(ctx, "deployment config: raising config.invalid incident failed", logx.Err(err))
	}
}
