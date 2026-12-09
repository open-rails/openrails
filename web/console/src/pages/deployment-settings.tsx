import { useCallback, useEffect, useState } from "react"
import type { AuthClient } from "@openrails/auth-ui/client"
import type { DeploymentConfigAccess } from "../config"
import {
  DeploymentConfigError,
  draftsFromState,
  generateSolanaCranker,
  getDeploymentConfiguration,
  syncSectionDrafts,
  updateDeploymentConfiguration,
  type DeploymentConfigurationState,
  type DeploymentDrafts,
  type DeploymentMutationSection,
  type EffectiveSolanaCranker,
  type UpdateDeploymentConfigurationParams,
} from "../lib/deployment-config"
import { CaptchaSection } from "./deployment-settings/captcha-section"
import { DeploymentExportTab } from "./deployment-settings/export-tab"
import { DeploymentHistoryTab } from "./deployment-settings/history-tab"
import { OutboundIPsSection } from "./deployment-settings/outbound-ips-section"
import { PciComplianceSection } from "./deployment-settings/pci-section"
import {
  BootstrapOnlySection,
  CardVaultSection,
  HyperSwitchSection,
} from "./deployment-settings/platform-sections"
import { RateLimitsSection } from "./deployment-settings/rate-limits-section"
import { DeploymentErrorAlert } from "./deployment-settings/shared"
import { SolanaCrankersSection } from "./deployment-settings/solana-crankers-section"
import { formatTimestamp, type SettingsTab } from "./deployment-settings/utils"

export {
  DeploymentErrorAlert,
  LockIndicator,
} from "./deployment-settings/shared"
export { SaqDConfirmDialog } from "./deployment-settings/pci-section"
export { RemoveCrankerConfirmDialog } from "./deployment-settings/solana-crankers-section"

export interface DeploymentSettingsPageProps {
  auth: AuthClient
  apiBaseUrl: string
  access: DeploymentConfigAccess
}

const SETTINGS_TABS: readonly { id: SettingsTab; label: string }[] = [
  { id: "configuration", label: "Configuration" },
  { id: "history", label: "History" },
  { id: "export", label: "Export YAML" },
]

export function DeploymentSettingsPage({
  auth,
  apiBaseUrl,
  access,
}: DeploymentSettingsPageProps) {
  const canManage = access === "update"
  const [tab, setTab] = useState<SettingsTab>("configuration")
  const [state, setState] = useState<DeploymentConfigurationState>()
  const [configAttempt, setConfigAttempt] = useState(0)
  const [configDoneAttempt, setConfigDoneAttempt] = useState(-1)
  const [loadError, setLoadError] = useState<string>()
  const [saveError, setSaveError] = useState<DeploymentConfigError | Error>()
  const [saveNotice, setSaveNotice] = useState<string>()
  const [busySection, setBusySection] =
    useState<DeploymentMutationSection | null>(null)
  const [drafts, setDrafts] = useState<DeploymentDrafts>(() =>
    draftsFromState()
  )
  const [dialogOpen, setDialogOpen] = useState(false)

  const loading = configDoneAttempt !== configAttempt
  const canEdit = Boolean(state?.writable && canManage)
  const anyMutationBusy = busySection !== null
  const degradedEntries = Object.entries(state?.degraded ?? {})

  const reloadConfig = useCallback(() => {
    setConfigAttempt((n) => n + 1)
  }, [])

  const clearSaveError = useCallback(() => {
    setSaveError(undefined)
  }, [])

  useEffect(() => {
    const abort = new AbortController()
    void getDeploymentConfiguration(auth, apiBaseUrl, abort.signal)
      .then((next) => {
        if (abort.signal.aborted) return
        setState(next)
        setDrafts(draftsFromState(next))
        setLoadError(undefined)
        setSaveError(undefined)
        setConfigDoneAttempt(configAttempt)
      })
      .catch((err: unknown) => {
        if (abort.signal.aborted) return
        setLoadError(err instanceof Error ? err.message : String(err))
        setConfigDoneAttempt(configAttempt)
      })
    return () => abort.abort()
  }, [auth, apiBaseUrl, configAttempt])

  const runPatch = async (
    section: DeploymentMutationSection,
    params: UpdateDeploymentConfigurationParams,
    successMessage: string
  ): Promise<boolean> => {
    if (!state || !canEdit || busySection !== null) return false
    setBusySection(section)
    setSaveError(undefined)
    setSaveNotice(undefined)
    try {
      const updated = await updateDeploymentConfiguration(auth, apiBaseUrl, {
        ...params,
        expected_revision: state.revision,
      })
      setState(updated)
      setDrafts((prev) => syncSectionDrafts(prev, updated, section))
      setSaveNotice(successMessage)
      return true
    } catch (err) {
      setSaveError(
        err instanceof DeploymentConfigError || err instanceof Error
          ? err
          : new Error(String(err))
      )
      return false
    } finally {
      setBusySection(null)
    }
  }

  // Manual 1-click cranker generation — NEVER invoked on mount/render.
  const runGenerateCranker = async (params: {
    key_name?: string
    reason?: string
  }): Promise<{ ok: boolean; newest: EffectiveSolanaCranker | null }> => {
    if (!state || !canEdit || busySection !== null) {
      return { ok: false, newest: null }
    }
    setBusySection("solana_generate")
    setSaveError(undefined)
    setSaveNotice(undefined)
    const previousCount = state.effective.solana.crankers.length
    try {
      const updated = await generateSolanaCranker(auth, apiBaseUrl, {
        expected_revision: state.revision,
        ...params,
      })
      setState(updated)
      setDrafts((prev) => syncSectionDrafts(prev, updated, "solana_generate"))
      const list = updated.effective.solana.crankers
      const newest = list.length > previousCount ? list[list.length - 1] : null
      setSaveNotice(
        newest?.public_key
          ? `Generated Solana cranker key (${newest.public_key}). Fund this address with SOL for recurring renewal fees.`
          : "Generated Solana cranker key."
      )
      return { ok: true, newest }
    } catch (err) {
      setSaveError(
        err instanceof DeploymentConfigError || err instanceof Error
          ? err
          : new Error(String(err))
      )
      return { ok: false, newest: null }
    } finally {
      setBusySection(null)
    }
  }

  const sectionProps = state
    ? { state, canEdit, busySection, onRunPatch: runPatch }
    : null
  const draftSectionProps = sectionProps
    ? { ...sectionProps, drafts, setDrafts }
    : null

  return (
    <section
      className="console-section deploy-page"
      data-testid="deployment-settings-page"
    >
      <header className="telemetry-header">
        <div>
          <h1>Deployment settings</h1>
          <p className="console-description">
            Server-wide runtime configuration stored in Vault KV v2 and
            hot-reloaded across replicas. Settings pinned in{" "}
            <code>config.yaml</code>, secret files, or environment variables
            always take precedence over Vault.
          </p>
        </div>
        <div className="telemetry-controls">
          <button
            type="button"
            className="telemetry-btn"
            disabled={loading || anyMutationBusy}
            onClick={reloadConfig}
          >
            {loading ? "Refreshing…" : "Refresh"}
          </button>
        </div>
      </header>

      <div
        className="telemetry-tabs"
        role="tablist"
        aria-label="Deployment settings views"
      >
        {SETTINGS_TABS.map((item) => (
          <button
            key={item.id}
            type="button"
            role="tab"
            aria-selected={tab === item.id}
            className="telemetry-tab"
            onClick={() => setTab(item.id)}
          >
            {item.label}
          </button>
        ))}
      </div>

      {loadError && (
        <div role="alert" className="telemetry-alert">
          <p>{loadError}</p>
          <button
            type="button"
            className="telemetry-btn"
            onClick={reloadConfig}
          >
            Try again
          </button>
        </div>
      )}

      {saveError && !dialogOpen && (
        <DeploymentErrorAlert error={saveError} onReloadLatest={reloadConfig} />
      )}

      {saveNotice && (
        <div role="status" className="deploy-notice">
          <p>{saveNotice}</p>
        </div>
      )}

      {state && (
        <div className="deploy-meta-bar" data-testid="deployment-meta-bar">
          <span
            className={`deploy-badge ${
              state.writable ? "deploy-badge-ok" : "deploy-badge-muted"
            }`}
          >
            {state.writable
              ? "Vault KV v2 writable"
              : "Read-only (no Vault KV)"}
          </span>
          {!canManage && (
            <span className="deploy-badge deploy-badge-muted">
              Read-only access
            </span>
          )}
          <span className="deploy-meta-item">
            Revision <strong>v{state.revision}</strong>
          </span>
          {state.vault_path && (
            <span className="deploy-meta-item">
              Vault path <code>{state.vault_path}</code>
            </span>
          )}
          {state.updated_at && (
            <span className="deploy-meta-item">
              Updated {formatTimestamp(state.updated_at)}
            </span>
          )}
          {state.audit?.actor_label && (
            <span className="deploy-meta-item">
              Last edit by <strong>{state.audit.actor_label}</strong>
              {state.audit.reason ? ` — ${state.audit.reason}` : ""}
            </span>
          )}
        </div>
      )}

      {degradedEntries.length > 0 && (
        <div role="alert" className="telemetry-alert">
          <div>
            <strong>Degraded runtime configuration</strong>
            <ul className="deploy-list">
              {degradedEntries.map(([key, msg]) => (
                <li key={key}>
                  <code>{key}</code>: {msg}
                </li>
              ))}
            </ul>
          </div>
        </div>
      )}

      {state && !canEdit && (
        <div className="deploy-banner-muted" role="note">
          {!state.writable
            ? "Vault KV v2 is not writable on this deployment. Settings are shown read-only; edit config.yaml or environment variables and restart."
            : "Your role grants read-only deployment configuration access (root:deployment-config:read)."}
        </div>
      )}

      {loading && !state ? (
        <p role="status" className="console-empty">
          Loading deployment configuration…
        </p>
      ) : null}

      {tab === "configuration" && sectionProps && draftSectionProps && (
        <div className="deploy-sections">
          <PciComplianceSection
            {...draftSectionProps}
            saveError={saveError}
            onSaveNotice={setSaveNotice}
            onClearSaveError={clearSaveError}
            onReloadConfig={reloadConfig}
            onDialogOpenChange={setDialogOpen}
          />
          <OutboundIPsSection {...draftSectionProps} />
          <RateLimitsSection
            {...draftSectionProps}
            onValidationError={setSaveError}
            onSaveNotice={setSaveNotice}
          />
          <CaptchaSection {...draftSectionProps} />
          <CardVaultSection {...draftSectionProps} />
          <HyperSwitchSection {...draftSectionProps} />
          <SolanaCrankersSection
            {...sectionProps}
            saveError={saveError}
            onClearSaveError={clearSaveError}
            onReloadConfig={reloadConfig}
            onGenerateCranker={runGenerateCranker}
            onDialogOpenChange={setDialogOpen}
          />
          <BootstrapOnlySection />
        </div>
      )}

      {tab === "history" && (
        <DeploymentHistoryTab auth={auth} apiBaseUrl={apiBaseUrl} />
      )}

      {tab === "export" && (
        <DeploymentExportTab auth={auth} apiBaseUrl={apiBaseUrl} />
      )}
    </section>
  )
}
