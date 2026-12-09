import { useCallback, useEffect, useState, type FormEvent } from "react"
import type { AuthClient } from "@openrails/auth-ui/client"
import { ConsoleSecretInput } from "../components/secret-input"
import type { DeploymentConfigAccess } from "../config"
import {
  BOOTSTRAP_ONLY_GROUPS,
  buildRateLimitsPatch,
  canConfirmSaqD,
  CAPTCHA_PROVIDERS,
  crankersToInputs,
  DeploymentConfigError,
  draftsFromState,
  exportDeploymentConfigurationYAML,
  formatDiffValue,
  formatLockSource,
  generateSolanaCranker,
  getDeploymentConfiguration,
  listDeploymentConfigurationHistory,
  needsSaqDAttestation,
  parseOutboundIPsInput,
  RATE_LIMIT_BUCKETS,
  syncSectionDrafts,
  updateDeploymentConfiguration,
  type DeploymentConfigHistoryPage,
  type DeploymentConfigLock,
  type DeploymentConfigurationState,
  type DeploymentDrafts,
  type DeploymentMutationSection,
  type EffectiveSolanaCranker,
  type PCICompliance,
  type UpdateDeploymentConfigurationParams,
} from "../lib/deployment-config"

type SettingsTab = "configuration" | "history" | "export"

export interface DeploymentSettingsPageProps {
  auth: AuthClient
  apiBaseUrl: string
  access: DeploymentConfigAccess
  /** Optional preloaded state (used in tests and static previews). */
  initialState?: DeploymentConfigurationState
  /** Optional preloaded history page (used in tests). */
  initialHistory?: DeploymentConfigHistoryPage
  /** Optional preloaded history error (used in tests). */
  initialHistoryError?: string
  /** Optional preloaded YAML export (used in tests). */
  initialExportYaml?: string
  /** Optional preloaded YAML export error (used in tests). */
  initialExportError?: string
  /** Optional preloaded export-loading override (used in tests). */
  initialExportLoading?: boolean
  /** Optional preloaded in-flight mutation section (used in tests). */
  initialBusySection?: DeploymentMutationSection | null
  /** Optional initial active tab (used in tests). */
  initialTab?: SettingsTab
  /** Optional initial manual cranker mode (used in tests). */
  initialManualCrankerMode?: "vault_transit" | "local_keypair"
}

function formatTimestamp(iso?: string): string {
  if (!iso) return "—"
  const parsed = new Date(iso)
  if (Number.isNaN(parsed.getTime())) return iso
  return parsed.toLocaleString()
}

function downloadYamlFile(content: string, clean: boolean) {
  const blob = new Blob([content], { type: "text/yaml;charset=utf-8" })
  const url = URL.createObjectURL(blob)
  const link = document.createElement("a")
  link.href = url
  link.download = clean
    ? "deployment-config-clean.yaml"
    : "deployment-config.yaml"
  document.body.appendChild(link)
  link.click()
  link.remove()
  window.setTimeout(() => URL.revokeObjectURL(url), 1000)
}

export function LockIndicator({
  lockKey,
  locks,
  shadowed,
}: {
  lockKey: string
  locks: Record<string, DeploymentConfigLock> | null | undefined
  shadowed: Record<string, boolean> | undefined
}) {
  const lock = locks?.[lockKey]
  const isShadowed = Boolean(shadowed?.[lockKey])
  if (!lock && !isShadowed) return null
  return (
    <div className="deploy-lock-row" data-lock-key={lockKey}>
      {lock && (
        <span
          className="deploy-badge deploy-badge-locked"
          data-testid={`lock-badge-${lockKey}`}
          title={lock.hint}
        >
          Locked by {formatLockSource(lock.source)}
        </span>
      )}
      {isShadowed && (
        <span
          className="deploy-badge deploy-badge-shadowed"
          data-testid={`shadowed-badge-${lockKey}`}
        >
          Vault value shadowed
        </span>
      )}
      {lock?.hint && <span className="deploy-lock-hint">{lock.hint}</span>}
    </div>
  )
}

export function DeploymentErrorAlert({
  error,
  onReloadLatest,
}: {
  error: DeploymentConfigError | Error
  onReloadLatest?: () => void
}) {
  const isConfigErr = error instanceof DeploymentConfigError
  const isRevisionMismatch = isConfigErr && error.code === "revision_mismatch"
  const isLockedErr = isConfigErr && error.code === "config_field_locked"
  const lockedEntries = isLockedErr
    ? Object.entries(error.lockedFields ?? {})
    : []

  return (
    <div role="alert" className="telemetry-alert">
      <div>
        <p>
          {error.message}
          {isRevisionMismatch && error.currentRevision !== undefined && (
            <> (Current revision is v{error.currentRevision}.)</>
          )}
        </p>
        {lockedEntries.length > 0 && (
          <ul className="deploy-list">
            {lockedEntries.map(([field, lock]) => (
              <li key={field}>
                <code>{field}</code> — locked by{" "}
                <strong>{formatLockSource(lock.source)}</strong>
                {lock.hint ? ` (${lock.hint})` : ""}
              </li>
            ))}
          </ul>
        )}
      </div>
      {(isRevisionMismatch || isLockedErr) && onReloadLatest && (
        <button
          type="button"
          className="telemetry-btn"
          onClick={onReloadLatest}
        >
          Reload latest
        </button>
      )}
    </div>
  )
}

export function DeploymentSettingsPage({
  auth,
  apiBaseUrl,
  access,
  initialState,
  initialHistory,
  initialHistoryError,
  initialExportYaml,
  initialExportError,
  initialExportLoading = false,
  initialBusySection = null,
  initialTab = "configuration",
  initialManualCrankerMode = "vault_transit",
}: DeploymentSettingsPageProps) {
  const canManage = access === "update"
  const [tab, setTab] = useState<SettingsTab>(initialTab)
  const [state, setState] = useState<DeploymentConfigurationState | undefined>(
    initialState
  )
  const [configAttempt, setConfigAttempt] = useState(0)
  const [configDoneAttempt, setConfigDoneAttempt] = useState(
    initialState ? 0 : -1
  )
  const [loadError, setLoadError] = useState<string>()
  const [saveError, setSaveError] = useState<DeploymentConfigError | Error>()
  const [saveNotice, setSaveNotice] = useState<string>()
  const [busySection, setBusySection] =
    useState<DeploymentMutationSection | null>(initialBusySection)

  const [history, setHistory] = useState<
    DeploymentConfigHistoryPage | undefined
  >(initialHistory)
  const [historyAttempt, setHistoryAttempt] = useState(0)
  const [historyDoneAttempt, setHistoryDoneAttempt] = useState(
    initialHistory || initialHistoryError ? 0 : -1
  )
  const [historyError, setHistoryError] = useState<string | undefined>(
    initialHistoryError
  )

  const [exportClean, setExportClean] = useState(false)
  const [exportYaml, setExportYaml] = useState<string | undefined>(
    initialExportYaml
  )
  const [exportAttempt, setExportAttempt] = useState(0)
  const [exportDoneKey, setExportDoneKey] = useState<string | null>(
    !initialExportLoading &&
      (initialExportYaml !== undefined || initialExportError !== undefined)
      ? "0:false"
      : null
  )
  const [exportError, setExportError] = useState<string | undefined>(
    initialExportError
  )
  const [copiedKey, setCopiedKey] = useState<string | null>(null)

  const [newlyGeneratedCranker, setNewlyGeneratedCranker] =
    useState<EffectiveSolanaCranker | null>(null)
  const [pendingCrankerRemoval, setPendingCrankerRemoval] = useState<{
    index: number
    cranker: EffectiveSolanaCranker
  } | null>(null)

  const [drafts, setDrafts] = useState<DeploymentDrafts>(() =>
    draftsFromState(initialState)
  )
  const [pciReason, setPciReason] = useState("")
  const [outboundIPsReason, setOutboundIPsReason] = useState("")
  const [saqDDialogOpen, setSaqDDialogOpen] = useState(false)
  const [saqDAttested, setSaqDAttested] = useState(false)
  const [saqDReason, setSaqDReason] = useState("")

  const [rateReason, setRateReason] = useState("")
  const [captchaReason, setCaptchaReason] = useState("")
  const [cardVaultReason, setCardVaultReason] = useState("")
  const [hsReason, setHsReason] = useState("")

  const [crankerKeyName, setCrankerKeyName] = useState("")
  const [crankerReason, setCrankerReason] = useState("")
  const [manualCrankerMode, setManualCrankerMode] = useState<
    "vault_transit" | "local_keypair"
  >(initialManualCrankerMode)
  const [manualCrankerKey, setManualCrankerKey] = useState("")
  const [manualCrankerPrivateKey, setManualCrankerPrivateKey] = useState("")

  const loading = configDoneAttempt !== configAttempt
  const historyLoading =
    tab === "history" && historyDoneAttempt !== historyAttempt
  const exportRequestKey = `${exportAttempt}:${exportClean}`
  const exportLoading = tab === "export" && exportDoneKey !== exportRequestKey

  const reloadConfig = useCallback(() => {
    setConfigAttempt((n) => n + 1)
  }, [])

  const reloadHistory = useCallback(() => {
    setHistoryAttempt((n) => n + 1)
  }, [])

  const reloadExport = useCallback(() => {
    setExportAttempt((n) => n + 1)
  }, [])

  useEffect(() => {
    if (initialState && configAttempt === 0) return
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
  }, [auth, apiBaseUrl, initialState, configAttempt])

  useEffect(() => {
    if (tab !== "history") return
    if ((initialHistory || initialHistoryError) && historyAttempt === 0) return
    const abort = new AbortController()
    void listDeploymentConfigurationHistory(auth, apiBaseUrl, 20, abort.signal)
      .then((page) => {
        if (abort.signal.aborted) return
        setHistory(page)
        setHistoryError(undefined)
        setHistoryDoneAttempt(historyAttempt)
      })
      .catch((err: unknown) => {
        if (abort.signal.aborted) return
        setHistoryError(err instanceof Error ? err.message : String(err))
        setHistoryDoneAttempt(historyAttempt)
      })
    return () => abort.abort()
  }, [
    tab,
    auth,
    apiBaseUrl,
    initialHistory,
    initialHistoryError,
    historyAttempt,
  ])

  useEffect(() => {
    if (tab !== "export") return
    if (
      (initialExportYaml !== undefined ||
        initialExportError !== undefined ||
        initialExportLoading) &&
      exportRequestKey === "0:false"
    )
      return
    const abort = new AbortController()
    void exportDeploymentConfigurationYAML(
      auth,
      apiBaseUrl,
      exportClean,
      abort.signal
    )
      .then((yaml) => {
        if (abort.signal.aborted) return
        setExportYaml(yaml)
        setExportError(undefined)
        setExportDoneKey(exportRequestKey)
      })
      .catch((err: unknown) => {
        if (abort.signal.aborted) return
        setExportError(err instanceof Error ? err.message : String(err))
        setExportDoneKey(exportRequestKey)
      })
    return () => abort.abort()
  }, [
    tab,
    auth,
    apiBaseUrl,
    exportClean,
    exportRequestKey,
    initialExportYaml,
    initialExportError,
    initialExportLoading,
  ])

  const copyText = async (key: string, text: string) => {
    if (!text) return
    try {
      await navigator.clipboard.writeText(text)
      setCopiedKey(key)
      window.setTimeout(() => {
        setCopiedKey((current) => (current === key ? null : current))
      }, 2000)
    } catch {
      // Clipboard may be unavailable in restricted contexts.
    }
  }

  const locks = state?.locks ?? {}
  const shadowed = state?.vault_shadowed
  const canEdit = Boolean(state?.writable && canManage)
  const anyMutationBusy = busySection !== null
  const allRateLimitsLocked = RATE_LIMIT_BUCKETS.every((b) =>
    Boolean(locks[b.lockKey])
  )
  const degradedEntries = Object.entries(state?.degraded ?? {})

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
      setHistory(undefined)
      setHistoryAttempt((n) => n + 1)
      setExportYaml(undefined)
      setExportAttempt((n) => n + 1)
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

  const handleSavePci = async (event: FormEvent) => {
    event.preventDefault()
    if (!state || !canEdit || anyMutationBusy) return
    if (drafts.pciCompliance === state.effective.pci_compliance) {
      setSaveNotice("PCI compliance mode is already up to date.")
      return
    }
    if (
      needsSaqDAttestation(state.effective.pci_compliance, drafts.pciCompliance)
    ) {
      setSaveError(undefined)
      setSaqDAttested(false)
      setSaqDReason(pciReason.trim())
      setSaqDDialogOpen(true)
      return
    }
    const ok = await runPatch(
      "pci",
      {
        pci_compliance: drafts.pciCompliance,
        reason: pciReason.trim() || undefined,
      },
      `PCI compliance updated to ${drafts.pciCompliance}.`
    )
    if (ok) setPciReason("")
  }

  const handleConfirmSaqD = async (event: FormEvent) => {
    event.preventDefault()
    if (!canConfirmSaqD(saqDAttested, saqDReason)) return
    const ok = await runPatch(
      "pci",
      {
        pci_compliance: "saq_d",
        attest_saq_d: true,
        reason: saqDReason.trim(),
      },
      "PCI compliance updated to saq_d (SAQ D attestation recorded)."
    )
    if (ok) {
      setSaqDDialogOpen(false)
      setSaqDAttested(false)
      setSaqDReason("")
      setPciReason("")
    }
  }

  const handleSaveOutboundIPs = async (event: FormEvent) => {
    event.preventDefault()
    if (!state || !canEdit || anyMutationBusy) return
    const nextIPs = parseOutboundIPsInput(drafts.outboundIPs)
    const ok = await runPatch(
      "outbound_ips",
      {
        outbound_ips: nextIPs,
        reason: outboundIPsReason.trim() || undefined,
      },
      nextIPs.length > 0
        ? "Outbound IPs saved and broadcast to replicas."
        : "Outbound IPs cleared."
    )
    if (ok) setOutboundIPsReason("")
  }

  const handleSaveRateLimits = async (event: FormEvent) => {
    event.preventDefault()
    if (!state || !canEdit || anyMutationBusy) return
    const built = buildRateLimitsPatch(
      state.effective.rate_limits,
      drafts.rateLimits,
      state.locks
    )
    if (built.error) {
      setSaveError(new Error(built.error))
      return
    }
    if (!built.patch) {
      setSaveNotice("No unlocked rate limit changes to save.")
      return
    }
    const ok = await runPatch(
      "rate_limits",
      {
        rate_limits: built.patch,
        reason: rateReason.trim() || undefined,
      },
      "Rate limits saved and broadcast to replicas."
    )
    if (ok) setRateReason("")
  }

  const handleSaveCaptcha = async (event: FormEvent) => {
    event.preventDefault()
    if (!state || !canEdit || anyMutationBusy) return
    const secretPatch = drafts.captchaClearSecret
      ? ""
      : drafts.captchaSecretKey.trim()
        ? drafts.captchaSecretKey.trim()
        : undefined
    const ok = await runPatch(
      "captcha",
      {
        captcha: {
          provider: drafts.captchaProvider.trim(),
          site_key: drafts.captchaSiteKey.trim(),
          ...(secretPatch !== undefined ? { secret_key: secretPatch } : {}),
        },
        reason: captchaReason.trim() || undefined,
      },
      "Captcha settings saved."
    )
    if (ok) setCaptchaReason("")
  }

  const handleSaveCardVault = async (event: FormEvent) => {
    event.preventDefault()
    if (!state || !canEdit || anyMutationBusy) return
    const ok = await runPatch(
      "card_vault",
      {
        card_vault: {
          tenant_id: drafts.cardVaultTenantId.trim(),
          kv_mount: drafts.cardVaultKvMount.trim(),
        },
        reason: cardVaultReason.trim() || undefined,
      },
      "Hosted card vault settings saved."
    )
    if (ok) setCardVaultReason("")
  }

  const handleSaveHyperSwitch = async (event: FormEvent) => {
    event.preventDefault()
    if (!state || !canEdit || anyMutationBusy) return
    const ok = await runPatch(
      "hyperswitch",
      {
        hyperswitch: {
          api_base_url: drafts.hsApiBaseUrl.trim(),
          sdk_url: drafts.hsSdkUrl.trim(),
        },
        reason: hsReason.trim() || undefined,
      },
      "HyperSwitch endpoints saved."
    )
    if (ok) setHsReason("")
  }

  // Manual 1-click cranker generation — NEVER invoked on mount/render.
  const handleGenerateCranker = async () => {
    if (!state || !canEdit || busySection !== null) return
    setBusySection("solana_generate")
    setSaveError(undefined)
    setSaveNotice(undefined)
    const previousCount = state.effective.solana.crankers.length
    try {
      const updated = await generateSolanaCranker(auth, apiBaseUrl, {
        expected_revision: state.revision,
        reason: crankerReason.trim() || undefined,
        key_name: crankerKeyName.trim() || undefined,
      })
      setState(updated)
      setDrafts((prev) => syncSectionDrafts(prev, updated, "solana_generate"))
      const list = updated.effective.solana.crankers
      const newest = list.length > previousCount ? list[list.length - 1] : null
      setNewlyGeneratedCranker(newest)
      setCrankerKeyName("")
      setCrankerReason("")
      setHistory(undefined)
      setHistoryAttempt((n) => n + 1)
      setExportYaml(undefined)
      setExportAttempt((n) => n + 1)
      setSaveNotice(
        newest?.public_key
          ? `Generated Solana cranker key (${newest.public_key}). Fund this address with SOL for recurring renewal fees.`
          : "Generated Solana cranker key."
      )
    } catch (err) {
      setSaveError(
        err instanceof DeploymentConfigError || err instanceof Error
          ? err
          : new Error(String(err))
      )
    } finally {
      setBusySection(null)
    }
  }

  const handleConfirmRemoveCranker = async () => {
    if (!state || !pendingCrankerRemoval) return
    const { index } = pendingCrankerRemoval
    const remaining = state.effective.solana.crankers.filter(
      (_, i) => i !== index
    )
    const ok = await runPatch(
      "solana_crankers",
      {
        solana: { crankers: crankersToInputs(remaining) },
        reason: crankerReason.trim() || "Removed Solana cranker",
      },
      "Solana cranker removed."
    )
    if (ok) {
      setNewlyGeneratedCranker(null)
      setPendingCrankerRemoval(null)
    }
  }

  const handleAddManualCranker = async (event: FormEvent) => {
    event.preventDefault()
    if (!state || !canEdit || anyMutationBusy) return
    const existing = crankersToInputs(state.effective.solana.crankers)
    const nextEntry =
      manualCrankerMode === "vault_transit"
        ? { mode: "vault_transit", key: manualCrankerKey.trim() }
        : {
            mode: "local_keypair",
            private_key: manualCrankerPrivateKey.trim(),
          }
    const ok = await runPatch(
      "solana_crankers",
      {
        solana: { crankers: [...existing, nextEntry] },
        reason: crankerReason.trim() || "Added Solana cranker",
      },
      "Solana cranker added."
    )
    if (ok) {
      setManualCrankerKey("")
      setManualCrankerPrivateKey("")
      setCrankerReason("")
    }
  }

  const knownCaptchaProviders = new Set(CAPTCHA_PROVIDERS.map((p) => p.value))
  const hasUnknownCaptchaProvider =
    drafts.captchaProvider !== "" &&
    !knownCaptchaProviders.has(drafts.captchaProvider)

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
        {(
          [
            { id: "configuration", label: "Configuration" },
            { id: "history", label: "History" },
            { id: "export", label: "Export YAML" },
          ] as const
        ).map((item) => (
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

      {saveError && !saqDDialogOpen && !pendingCrankerRemoval && (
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

      {tab === "configuration" && state && (
        <div className="deploy-sections">
          {/* 1. PCI Compliance */}
          <article className="telemetry-panel deploy-section">
            <div className="deploy-section-head">
              <div>
                <h2>PCI compliance</h2>
                <p className="deploy-section-desc">
                  Controls whether this deployment stays in hosted/tokenized
                  card capture (<code>saq_a</code>) or enables raw-PAN card
                  processing (<code>saq_d</code>).
                </p>
              </div>
              <span
                className={`deploy-badge ${
                  state.effective.pci_compliance === "saq_d"
                    ? "deploy-badge-locked"
                    : "deploy-badge-ok"
                }`}
              >
                Effective: {state.effective.pci_compliance}
              </span>
            </div>
            <LockIndicator
              lockKey="pci_compliance"
              locks={locks}
              shadowed={shadowed}
            />
            <form
              className="deploy-form"
              onSubmit={(event) => void handleSavePci(event)}
            >
              <div className="deploy-field-row">
                <label className="deploy-field">
                  <span>Compliance posture</span>
                  <select
                    aria-label="PCI compliance posture"
                    value={drafts.pciCompliance}
                    disabled={!canEdit || Boolean(locks.pci_compliance)}
                    onChange={(event) =>
                      setDrafts((prev) => ({
                        ...prev,
                        pciCompliance: event.target.value as PCICompliance,
                      }))
                    }
                  >
                    <option value="saq_a">
                      saq_a — Hosted / tokenized card capture (default)
                    </option>
                    <option value="saq_d">
                      saq_d — Raw-PAN processing (PCI DSS SAQ D scope)
                    </option>
                  </select>
                </label>
                <label className="deploy-field">
                  <span>
                    Change reason (optional for saq_a; required for saq_d)
                  </span>
                  <input
                    type="text"
                    value={pciReason}
                    disabled={!canEdit || Boolean(locks.pci_compliance)}
                    placeholder="Why is this posture changing?"
                    onChange={(event) => setPciReason(event.target.value)}
                  />
                </label>
              </div>
              <div className="deploy-form-actions">
                <button
                  type="submit"
                  className="deploy-btn-primary"
                  data-testid="save-pci-btn"
                  disabled={
                    !canEdit || Boolean(locks.pci_compliance) || anyMutationBusy
                  }
                >
                  {busySection === "pci" ? "Saving…" : "Save PCI compliance"}
                </button>
              </div>
            </form>
          </article>

          {/* 2. Outbound IPs */}
          <article
            className="telemetry-panel deploy-section"
            data-testid="outbound-ips-section"
          >
            <div className="deploy-section-head">
              <div>
                <h2>Outbound IPs</h2>
                <p className="deploy-section-desc">
                  Static egress IP addresses or CIDRs displayed to operators and
                  merchants configuring provider IP allowlists (for example,
                  CCBill DataLink). Enter one IP address or CIDR per line (or
                  comma-separated).
                </p>
              </div>
              <span
                className={`deploy-badge ${
                  (state.effective.outbound_ips?.length ?? 0) > 0
                    ? "deploy-badge-ok"
                    : "deploy-badge-muted"
                }`}
                data-testid="outbound-ips-status"
              >
                {(state.effective.outbound_ips?.length ?? 0) > 0
                  ? `${state.effective.outbound_ips?.length} configured`
                  : "Not configured"}
              </span>
            </div>
            <LockIndicator
              lockKey="outbound_ips"
              locks={locks}
              shadowed={shadowed}
            />
            <form
              className="deploy-form"
              onSubmit={(event) => void handleSaveOutboundIPs(event)}
            >
              <label className="deploy-field">
                <span>Outbound IP addresses / CIDRs</span>
                <textarea
                  aria-label="Outbound IPs"
                  rows={3}
                  value={drafts.outboundIPs}
                  disabled={!canEdit || Boolean(locks.outbound_ips)}
                  placeholder={"203.0.113.10\n198.51.100.0/24"}
                  onChange={(event) =>
                    setDrafts((prev) => ({
                      ...prev,
                      outboundIPs: event.target.value,
                    }))
                  }
                />
              </label>
              <label className="deploy-field">
                <span>Change reason (optional)</span>
                <input
                  type="text"
                  aria-label="Outbound IPs change reason"
                  value={outboundIPsReason}
                  disabled={!canEdit || Boolean(locks.outbound_ips)}
                  placeholder="e.g. Add NAT gateway static egress IP"
                  onChange={(event) => setOutboundIPsReason(event.target.value)}
                />
              </label>
              <div className="deploy-form-actions">
                <button
                  type="submit"
                  className="deploy-btn-primary"
                  data-testid="save-outbound-ips-btn"
                  disabled={
                    !canEdit || Boolean(locks.outbound_ips) || anyMutationBusy
                  }
                >
                  {busySection === "outbound_ips"
                    ? "Saving…"
                    : "Save outbound IPs"}
                </button>
              </div>
            </form>
          </article>

          {/* 3. Rate Limits */}
          <article className="telemetry-panel deploy-section">
            <div className="deploy-section-head">
              <div>
                <h2>Rate limits</h2>
                <p className="deploy-section-desc">
                  Per-bucket requests per minute across customer and webhook
                  routes (<code>0</code> disables rate limiting for that
                  bucket). Each bucket can be locked independently.
                </p>
              </div>
            </div>
            <form
              className="deploy-form"
              onSubmit={(event) => void handleSaveRateLimits(event)}
            >
              <div className="deploy-bucket-grid">
                {RATE_LIMIT_BUCKETS.map((bucket) => {
                  const locked = Boolean(locks[bucket.lockKey])
                  return (
                    <div key={bucket.key} className="deploy-bucket-card">
                      <label className="deploy-field">
                        <span>
                          {bucket.label} (<code>requests_per_minute</code>)
                        </span>
                        <input
                          type="number"
                          min={0}
                          step={1}
                          aria-label={`${bucket.label} requests per minute`}
                          value={drafts.rateLimits[bucket.key]}
                          disabled={!canEdit || locked}
                          onChange={(event) =>
                            setDrafts((prev) => ({
                              ...prev,
                              rateLimits: {
                                ...prev.rateLimits,
                                [bucket.key]: event.target.value,
                              },
                            }))
                          }
                        />
                      </label>
                      <small className="deploy-hint">
                        {bucket.description}
                      </small>
                      <LockIndicator
                        lockKey={bucket.lockKey}
                        locks={locks}
                        shadowed={shadowed}
                      />
                    </div>
                  )
                })}
              </div>
              <label className="deploy-field">
                <span>Change reason (optional)</span>
                <input
                  type="text"
                  aria-label="Rate limits change reason"
                  value={rateReason}
                  disabled={!canEdit || allRateLimitsLocked}
                  placeholder="e.g. Raise checkout throughput for launch"
                  onChange={(event) => setRateReason(event.target.value)}
                />
              </label>
              <div className="deploy-form-actions">
                <button
                  type="submit"
                  className="deploy-btn-primary"
                  data-testid="save-rate-limits-btn"
                  disabled={!canEdit || allRateLimitsLocked || anyMutationBusy}
                >
                  {busySection === "rate_limits"
                    ? "Saving…"
                    : "Save rate limits"}
                </button>
              </div>
            </form>
          </article>

          {/* 4. Captcha */}
          <article className="telemetry-panel deploy-section">
            <div className="deploy-section-head">
              <div>
                <h2>Captcha</h2>
                <p className="deploy-section-desc">
                  Bot verification for checkout and card-abuse defense. The
                  secret key is write-only and never displayed back.
                </p>
              </div>
              <span
                className={`deploy-badge ${
                  state.effective.captcha.enabled
                    ? "deploy-badge-ok"
                    : "deploy-badge-muted"
                }`}
              >
                {state.effective.captcha.enabled ? "Enabled" : "Disabled"}
              </span>
            </div>
            <LockIndicator
              lockKey="captcha"
              locks={locks}
              shadowed={shadowed}
            />
            <form
              className="deploy-form"
              onSubmit={(event) => void handleSaveCaptcha(event)}
            >
              <div className="deploy-field-row">
                <label className="deploy-field">
                  <span>Provider</span>
                  <select
                    aria-label="Captcha provider"
                    value={drafts.captchaProvider}
                    disabled={!canEdit || Boolean(locks.captcha)}
                    onChange={(event) =>
                      setDrafts((prev) => ({
                        ...prev,
                        captchaProvider: event.target.value,
                      }))
                    }
                  >
                    {CAPTCHA_PROVIDERS.map((option) => (
                      <option
                        key={option.value || "default"}
                        value={option.value}
                      >
                        {option.label}
                      </option>
                    ))}
                    {hasUnknownCaptchaProvider && (
                      <option value={drafts.captchaProvider}>
                        {drafts.captchaProvider}
                      </option>
                    )}
                  </select>
                </label>
                <label className="deploy-field">
                  <span>Site key</span>
                  <input
                    type="text"
                    aria-label="Captcha site key"
                    value={drafts.captchaSiteKey}
                    disabled={!canEdit || Boolean(locks.captcha)}
                    onChange={(event) =>
                      setDrafts((prev) => ({
                        ...prev,
                        captchaSiteKey: event.target.value,
                      }))
                    }
                  />
                </label>
              </div>
              <div className="deploy-field-row">
                <label className="deploy-field">
                  <span>
                    Secret key{" "}
                    <span className="deploy-badge deploy-badge-muted">
                      {state.effective.captcha.secret_key_set
                        ? "Set"
                        : "Not set"}
                    </span>
                  </span>
                  <ConsoleSecretInput
                    aria-label="Captcha secret key"
                    value={drafts.captchaSecretKey}
                    disabled={
                      !canEdit ||
                      Boolean(locks.captcha) ||
                      drafts.captchaClearSecret
                    }
                    placeholder={
                      state.effective.captcha.secret_key_set
                        ? "Leave blank to keep stored secret"
                        : "Enter secret key"
                    }
                    onChange={(event) =>
                      setDrafts((prev) => ({
                        ...prev,
                        captchaSecretKey: event.target.value,
                      }))
                    }
                  />
                </label>
                <label className="deploy-field">
                  <span>Change reason (optional)</span>
                  <input
                    type="text"
                    value={captchaReason}
                    disabled={!canEdit || Boolean(locks.captcha)}
                    onChange={(event) => setCaptchaReason(event.target.value)}
                  />
                </label>
              </div>
              {state.effective.captcha.secret_key_set && (
                <label className="deploy-checkbox">
                  <input
                    type="checkbox"
                    checked={drafts.captchaClearSecret}
                    disabled={!canEdit || Boolean(locks.captcha)}
                    onChange={(event) => {
                      const clear = event.target.checked
                      setDrafts((prev) => ({
                        ...prev,
                        captchaClearSecret: clear,
                        captchaSecretKey: clear ? "" : prev.captchaSecretKey,
                      }))
                    }}
                  />
                  <span>Clear stored captcha secret key on save</span>
                </label>
              )}
              <div className="deploy-form-actions">
                <button
                  type="submit"
                  className="deploy-btn-primary"
                  data-testid="save-captcha-btn"
                  disabled={
                    !canEdit || Boolean(locks.captcha) || anyMutationBusy
                  }
                >
                  {busySection === "captcha" ? "Saving…" : "Save captcha"}
                </button>
              </div>
            </form>
          </article>

          {/* 5. Card Vault */}
          <article className="telemetry-panel deploy-section">
            <div className="deploy-section-head">
              <div>
                <h2>Hosted card vault</h2>
                <p className="deploy-section-desc">
                  Platform card vault tenant and KV mount shared across
                  merchants using platform card custody.
                </p>
              </div>
            </div>
            <LockIndicator
              lockKey="card_vault"
              locks={locks}
              shadowed={shadowed}
            />
            <form
              className="deploy-form"
              onSubmit={(event) => void handleSaveCardVault(event)}
            >
              <div className="deploy-field-row">
                <label className="deploy-field">
                  <span>Tenant ID</span>
                  <input
                    type="text"
                    aria-label="Card vault tenant ID"
                    value={drafts.cardVaultTenantId}
                    disabled={!canEdit || Boolean(locks.card_vault)}
                    onChange={(event) =>
                      setDrafts((prev) => ({
                        ...prev,
                        cardVaultTenantId: event.target.value,
                      }))
                    }
                  />
                </label>
                <label className="deploy-field">
                  <span>KV mount</span>
                  <input
                    type="text"
                    aria-label="Card vault KV mount"
                    value={drafts.cardVaultKvMount}
                    disabled={!canEdit || Boolean(locks.card_vault)}
                    onChange={(event) =>
                      setDrafts((prev) => ({
                        ...prev,
                        cardVaultKvMount: event.target.value,
                      }))
                    }
                  />
                </label>
              </div>
              <label className="deploy-field">
                <span>Change reason (optional)</span>
                <input
                  type="text"
                  value={cardVaultReason}
                  disabled={!canEdit || Boolean(locks.card_vault)}
                  onChange={(event) => setCardVaultReason(event.target.value)}
                />
              </label>
              <div className="deploy-form-actions">
                <button
                  type="submit"
                  className="deploy-btn-primary"
                  data-testid="save-card-vault-btn"
                  disabled={
                    !canEdit || Boolean(locks.card_vault) || anyMutationBusy
                  }
                >
                  {busySection === "card_vault" ? "Saving…" : "Save card vault"}
                </button>
              </div>
            </form>
          </article>

          {/* 6. HyperSwitch */}
          <article className="telemetry-panel deploy-section">
            <div className="deploy-section-head">
              <div>
                <h2>HyperSwitch</h2>
                <p className="deploy-section-desc">
                  Deployment-level HyperSwitch API and browser SDK URLs.
                </p>
              </div>
            </div>
            <LockIndicator
              lockKey="hyperswitch"
              locks={locks}
              shadowed={shadowed}
            />
            <form
              className="deploy-form"
              onSubmit={(event) => void handleSaveHyperSwitch(event)}
            >
              <div className="deploy-field-row">
                <label className="deploy-field">
                  <span>API base URL</span>
                  <input
                    type="url"
                    aria-label="HyperSwitch API base URL"
                    value={drafts.hsApiBaseUrl}
                    disabled={!canEdit || Boolean(locks.hyperswitch)}
                    placeholder="https://hyperswitch.example.com"
                    onChange={(event) =>
                      setDrafts((prev) => ({
                        ...prev,
                        hsApiBaseUrl: event.target.value,
                      }))
                    }
                  />
                </label>
                <label className="deploy-field">
                  <span>SDK URL</span>
                  <input
                    type="url"
                    aria-label="HyperSwitch SDK URL"
                    value={drafts.hsSdkUrl}
                    disabled={!canEdit || Boolean(locks.hyperswitch)}
                    placeholder="https://hyperswitch.example.com/v1/HyperLoader.js"
                    onChange={(event) =>
                      setDrafts((prev) => ({
                        ...prev,
                        hsSdkUrl: event.target.value,
                      }))
                    }
                  />
                </label>
              </div>
              <label className="deploy-field">
                <span>Change reason (optional)</span>
                <input
                  type="text"
                  value={hsReason}
                  disabled={!canEdit || Boolean(locks.hyperswitch)}
                  onChange={(event) => setHsReason(event.target.value)}
                />
              </label>
              <div className="deploy-form-actions">
                <button
                  type="submit"
                  className="deploy-btn-primary"
                  data-testid="save-hyperswitch-btn"
                  disabled={
                    !canEdit || Boolean(locks.hyperswitch) || anyMutationBusy
                  }
                >
                  {busySection === "hyperswitch"
                    ? "Saving…"
                    : "Save HyperSwitch"}
                </button>
              </div>
            </form>
          </article>

          {/* 7. Solana Crankers */}
          <article
            className="telemetry-panel deploy-section"
            data-testid="solana-crankers-section"
          >
            <div className="deploy-section-head">
              <div>
                <h2>Solana crankers</h2>
                <p className="deploy-section-desc">
                  Fee-payer signing keys for recurring Solana subscription
                  renewals. Cranker keys are never auto-generated on boot or
                  page load; generate one explicitly when you are ready to fund
                  gas SOL and enable Solana rebilling.
                </p>
              </div>
              <span
                className={`deploy-badge ${
                  state.effective.solana_rebilling_armed
                    ? "deploy-badge-ok"
                    : "deploy-badge-muted"
                }`}
                data-testid="solana-rebilling-status"
              >
                {state.effective.solana_rebilling_armed
                  ? "Recurring rebilling armed"
                  : "One-time only · recurring off"}
              </span>
            </div>
            <LockIndicator
              lockKey="solana.crankers"
              locks={locks}
              shadowed={shadowed}
            />

            <div className="deploy-cranker-generator">
              <div className="deploy-cranker-generator-info">
                <strong>Manual cranker key generation</strong>
                <p className="deploy-hint">
                  {state.effective.vault_transit_available
                    ? "Vault Transit is available: clicking Generate creates an Ed25519 key in Vault Transit so private key material never leaves Vault."
                    : "Vault Transit is not mounted: clicking Generate creates an Ed25519 keypair stored directly in Vault KV v2 (never Postgres and never echoed back)."}
                </p>
              </div>
              <div className="deploy-field-row">
                {state.effective.vault_transit_available && (
                  <label className="deploy-field">
                    <span>Transit key name (optional)</span>
                    <input
                      type="text"
                      aria-label="Transit key name"
                      value={crankerKeyName}
                      disabled={!canEdit || Boolean(locks["solana.crankers"])}
                      placeholder="openrails-solana-cranker-..."
                      onChange={(event) =>
                        setCrankerKeyName(event.target.value)
                      }
                    />
                  </label>
                )}
                <label className="deploy-field">
                  <span>Change reason (optional)</span>
                  <input
                    type="text"
                    aria-label="Cranker change reason"
                    value={crankerReason}
                    disabled={!canEdit || Boolean(locks["solana.crankers"])}
                    placeholder="e.g. Arm recurring Solana cranker"
                    onChange={(event) => setCrankerReason(event.target.value)}
                  />
                </label>
              </div>
              <div className="deploy-form-actions">
                <button
                  type="button"
                  className="deploy-btn-primary"
                  data-testid="generate-cranker-btn"
                  disabled={
                    !canEdit ||
                    Boolean(locks["solana.crankers"]) ||
                    anyMutationBusy
                  }
                  onClick={() => void handleGenerateCranker()}
                >
                  {busySection === "solana_generate"
                    ? "Generating…"
                    : "Generate cranker key"}
                </button>
              </div>
            </div>

            {newlyGeneratedCranker && (
              <div
                className="deploy-notice"
                role="status"
                data-testid="generated-cranker-callout"
              >
                <p>
                  <strong>New cranker key generated</strong> (
                  <code>{newlyGeneratedCranker.mode}</code>
                  {newlyGeneratedCranker.key
                    ? ` · ${newlyGeneratedCranker.key}`
                    : ""}
                  )
                </p>
                {newlyGeneratedCranker.public_key && (
                  <div className="deploy-address-row">
                    <code data-testid="generated-cranker-address">
                      {newlyGeneratedCranker.public_key}
                    </code>
                    <button
                      type="button"
                      className="telemetry-btn"
                      onClick={() =>
                        void copyText(
                          "generated",
                          newlyGeneratedCranker.public_key ?? ""
                        )
                      }
                    >
                      {copiedKey === "generated" ? "Copied" : "Copy address"}
                    </button>
                  </div>
                )}
                <p className="deploy-hint">
                  Send gas SOL to this public Solana address and verify its
                  on-chain SOL balance before expecting recurring Solana
                  renewals to execute.
                </p>
              </div>
            )}

            {state.effective.solana.crankers.length === 0 ? (
              <p className="deploy-hint">
                No Solana crankers configured. Merchants can still accept
                one-time Solana payments; recurring Solana subscriptions require
                at least one funded cranker key.
              </p>
            ) : (
              <div className="telemetry-table-wrap">
                <table className="telemetry-table">
                  <thead>
                    <tr>
                      <th>Mode</th>
                      <th>Key / Storage</th>
                      <th>Public Solana address</th>
                      <th>Gas balance & funding</th>
                      {canEdit && !locks["solana.crankers"] && <th>Action</th>}
                    </tr>
                  </thead>
                  <tbody>
                    {state.effective.solana.crankers.map((cranker, index) => (
                      <tr
                        key={`${cranker.mode}-${cranker.key || cranker.public_key || index}`}
                        data-testid="cranker-row"
                      >
                        <td>
                          <code>{cranker.mode}</code>
                        </td>
                        <td>
                          {cranker.mode === "vault_transit" ? (
                            <code>{cranker.key || "—"}</code>
                          ) : cranker.private_key_set ? (
                            "Vault KV v2 (private key redacted)"
                          ) : (
                            "Not set"
                          )}
                        </td>
                        <td>
                          {cranker.public_key ? (
                            <div className="deploy-address-row">
                              <code>{cranker.public_key}</code>
                              <button
                                type="button"
                                className="telemetry-btn"
                                onClick={() =>
                                  void copyText(
                                    `cranker-${index}`,
                                    cranker.public_key ?? ""
                                  )
                                }
                              >
                                {copiedKey === `cranker-${index}`
                                  ? "Copied"
                                  : "Copy"}
                              </button>
                            </div>
                          ) : (
                            "—"
                          )}
                        </td>
                        <td className="deploy-wrap-cell">
                          Fund this address with gas SOL and monitor its SOL
                          balance for renewal transactions.
                        </td>
                        {canEdit && !locks["solana.crankers"] && (
                          <td>
                            <button
                              type="button"
                              className="telemetry-btn"
                              data-testid={`remove-cranker-btn-${index}`}
                              disabled={anyMutationBusy}
                              onClick={() => {
                                setSaveError(undefined)
                                setPendingCrankerRemoval({ index, cranker })
                              }}
                            >
                              Remove
                            </button>
                          </td>
                        )}
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            )}

            {canEdit && !locks["solana.crankers"] && (
              <details className="deploy-details">
                <summary>Add an existing cranker key manually</summary>
                <form
                  className="deploy-form"
                  onSubmit={(event) => void handleAddManualCranker(event)}
                >
                  <div className="deploy-field-row">
                    <label className="deploy-field">
                      <span>Mode</span>
                      <select
                        value={manualCrankerMode}
                        onChange={(event) =>
                          setManualCrankerMode(
                            event.target.value as
                              "vault_transit" | "local_keypair"
                          )
                        }
                      >
                        <option value="vault_transit">vault_transit</option>
                        <option value="local_keypair">local_keypair</option>
                      </select>
                    </label>
                    {manualCrankerMode === "vault_transit" ? (
                      <label className="deploy-field">
                        <span>Existing Vault Transit key name</span>
                        <input
                          type="text"
                          required
                          value={manualCrankerKey}
                          onChange={(event) =>
                            setManualCrankerKey(event.target.value)
                          }
                        />
                      </label>
                    ) : (
                      <label className="deploy-field">
                        <span>Base58 private key (write-only)</span>
                        <ConsoleSecretInput
                          aria-label="Base58 private key"
                          required
                          value={manualCrankerPrivateKey}
                          onChange={(event) =>
                            setManualCrankerPrivateKey(event.target.value)
                          }
                        />
                      </label>
                    )}
                  </div>
                  <div className="deploy-form-actions">
                    <button
                      type="submit"
                      className="telemetry-btn"
                      data-testid="add-manual-cranker-btn"
                      disabled={anyMutationBusy}
                    >
                      {busySection === "solana_crankers"
                        ? "Saving…"
                        : "Add cranker"}
                    </button>
                  </div>
                </form>
              </details>
            )}
          </article>

          {/* 8. Bootstrap-only (read-only) */}
          <article
            className="telemetry-panel deploy-section"
            data-testid="bootstrap-only-section"
          >
            <div className="deploy-section-head">
              <div>
                <h2>Bootstrap-only settings</h2>
                <p className="deploy-section-desc">
                  These settings are wired into network listeners, database
                  pools, Vault, SMTP, and AuthKit at process startup. Edit them
                  in <code>config.yaml</code> or environment variables and
                  restart the server.
                </p>
              </div>
              <span className="deploy-badge deploy-badge-muted">
                Bootstrap-only (read-only)
              </span>
            </div>
            <div className="deploy-bootstrap-grid">
              {BOOTSTRAP_ONLY_GROUPS.map((group) => (
                <div key={group.title} className="deploy-bucket-card">
                  <strong>{group.title}</strong>
                  <p className="deploy-hint">{group.description}</p>
                  <div className="deploy-key-chips">
                    {group.keys.map((key) => (
                      <code key={key} className="deploy-key-chip">
                        {key}
                      </code>
                    ))}
                  </div>
                </div>
              ))}
            </div>
          </article>
        </div>
      )}

      {tab === "history" && (
        <article
          className="telemetry-panel deploy-section"
          data-testid="deployment-history-panel"
        >
          <div className="deploy-section-head">
            <div>
              <h2>Configuration version history</h2>
              <p className="deploy-section-desc">
                Vault KV v2 revisions with redacted field diffs and per-version
                audit provenance. Secret values are never exposed.
              </p>
            </div>
            <button
              type="button"
              className="telemetry-btn"
              disabled={historyLoading}
              onClick={reloadHistory}
            >
              {historyLoading ? "Loading…" : "Reload history"}
            </button>
          </div>
          {historyError && (
            <div role="alert" className="telemetry-alert">
              <p>{historyError}</p>
            </div>
          )}
          {history?.metadata_degraded && (
            <div role="note" className="deploy-banner-muted">
              Vault token cannot read KV v2 metadata; showing the current
              revision only.
            </div>
          )}
          {historyLoading && !history ? (
            <p role="status" className="deploy-hint">
              Loading revision history…
            </p>
          ) : !historyError && !history?.data.length ? (
            <p className="deploy-hint">
              No Vault configuration revisions recorded yet.
            </p>
          ) : history?.data.length ? (
            <div className="deploy-history-list">
              {history.data.map((rev) => (
                <div
                  key={rev.revision}
                  className="deploy-history-card"
                  data-testid={`history-rev-${rev.revision}`}
                >
                  <div className="deploy-history-head">
                    <span className="deploy-badge deploy-badge-muted">
                      v{rev.revision}
                    </span>
                    <span>{formatTimestamp(rev.created_at)}</span>
                    {rev.deleted && (
                      <span className="deploy-badge deploy-badge-locked">
                        Deleted
                      </span>
                    )}
                    {rev.destroyed && (
                      <span className="deploy-badge deploy-badge-locked">
                        Destroyed
                      </span>
                    )}
                    {rev.audit?.actor_label && (
                      <span>
                        Actor: <strong>{rev.audit.actor_label}</strong>
                      </span>
                    )}
                    {rev.audit?.source && (
                      <span>
                        Source: <code>{rev.audit.source}</code>
                      </span>
                    )}
                  </div>
                  {rev.audit?.reason && (
                    <p className="deploy-history-reason">
                      Reason: {rev.audit.reason}
                    </p>
                  )}
                  {rev.changes && rev.changes.length > 0 ? (
                    <div className="telemetry-table-wrap">
                      <table className="telemetry-table">
                        <thead>
                          <tr>
                            <th>Field</th>
                            <th>Before</th>
                            <th>After / Status</th>
                          </tr>
                        </thead>
                        <tbody>
                          {rev.changes.map((change, idx) => (
                            <tr key={`${change.field}-${idx}`}>
                              <td>
                                <code>{change.field}</code>
                              </td>
                              <td className="deploy-wrap-cell">
                                {change.status
                                  ? "Redacted"
                                  : formatDiffValue(change.before)}
                              </td>
                              <td className="deploy-wrap-cell">
                                {change.status ? (
                                  <span className="deploy-badge deploy-badge-muted">
                                    {change.status}
                                  </span>
                                ) : (
                                  formatDiffValue(change.after)
                                )}
                              </td>
                            </tr>
                          ))}
                        </tbody>
                      </table>
                    </div>
                  ) : (
                    <p className="deploy-hint">No field changes recorded.</p>
                  )}
                </div>
              ))}
            </div>
          ) : null}
        </article>
      )}

      {tab === "export" && (
        <article
          className="telemetry-panel deploy-section"
          data-testid="deployment-export-panel"
        >
          <div className="deploy-section-head">
            <div>
              <h2>Export YAML</h2>
              <p className="deploy-section-desc">
                Valid <code>config.yaml</code> snippet representing the
                effective deployment runtime configuration. Secrets are stripped
                and annotated with their Vault path.
              </p>
            </div>
            <div className="telemetry-controls">
              <label className="deploy-checkbox">
                <input
                  type="checkbox"
                  checked={exportClean}
                  onChange={(event) => {
                    setExportClean(event.target.checked)
                  }}
                />
                <span>Clean YAML (omit source comments)</span>
              </label>
              <button
                type="button"
                className="telemetry-btn"
                disabled={exportLoading || !exportYaml}
                onClick={() => void copyText("export", exportYaml ?? "")}
              >
                {copiedKey === "export" ? "Copied YAML" : "Copy YAML"}
              </button>
              <button
                type="button"
                className="telemetry-btn"
                disabled={exportLoading || !exportYaml}
                onClick={() =>
                  exportYaml && downloadYamlFile(exportYaml, exportClean)
                }
              >
                Download YAML
              </button>
            </div>
          </div>
          {exportError && (
            <div role="alert" className="telemetry-alert">
              <p>{exportError}</p>
              <button
                type="button"
                className="telemetry-btn"
                onClick={reloadExport}
              >
                Retry export
              </button>
            </div>
          )}
          {exportLoading && exportYaml !== undefined && (
            <p role="status" className="deploy-hint">
              Updating YAML…
            </p>
          )}
          {exportLoading && exportYaml === undefined ? (
            <p role="status" className="deploy-hint">
              Exporting YAML…
            </p>
          ) : exportError && exportYaml === undefined ? null : (
            <pre
              className="deploy-yaml-preview"
              data-testid="deployment-export-yaml"
            >
              <code>{exportYaml ?? ""}</code>
            </pre>
          )}
        </article>
      )}

      {saqDDialogOpen && (
        <SaqDConfirmDialog
          attested={saqDAttested}
          reason={saqDReason}
          busy={anyMutationBusy}
          error={saveError}
          onReloadLatest={() => {
            setSaqDDialogOpen(false)
            setSaveError(undefined)
            reloadConfig()
          }}
          onAttestedChange={setSaqDAttested}
          onReasonChange={setSaqDReason}
          onConfirm={(event) => void handleConfirmSaqD(event)}
          onCancel={() => {
            setSaqDDialogOpen(false)
            setSaveError(undefined)
          }}
        />
      )}

      {pendingCrankerRemoval && state && (
        <RemoveCrankerConfirmDialog
          cranker={pendingCrankerRemoval.cranker}
          isLastCranker={state.effective.solana.crankers.length === 1}
          busy={anyMutationBusy}
          error={saveError}
          onReloadLatest={() => {
            setPendingCrankerRemoval(null)
            setSaveError(undefined)
            reloadConfig()
          }}
          onConfirm={() => void handleConfirmRemoveCranker()}
          onCancel={() => {
            setPendingCrankerRemoval(null)
            setSaveError(undefined)
          }}
        />
      )}
    </section>
  )
}

export function SaqDConfirmDialog({
  attested,
  reason,
  busy,
  error,
  onReloadLatest,
  onAttestedChange,
  onReasonChange,
  onConfirm,
  onCancel,
}: {
  attested: boolean
  reason: string
  busy?: boolean
  error?: DeploymentConfigError | Error
  onReloadLatest?: () => void
  onAttestedChange(checked: boolean): void
  onReasonChange(value: string): void
  onConfirm(event: FormEvent): void
  onCancel(): void
}) {
  return (
    <div
      className="deploy-modal-backdrop"
      role="dialog"
      aria-modal="true"
      aria-labelledby="saq-d-dialog-title"
      data-testid="saq-d-confirm-dialog"
    >
      <div className="deploy-modal">
        <h2 id="saq-d-dialog-title">Confirm transition to PCI SAQ D</h2>
        <p className="console-description">
          Switching <code>pci_compliance</code> from <code>saq_a</code> to{" "}
          <code>saq_d</code> brings this OpenRails deployment into raw-PAN PCI
          DSS SAQ D scope. Both an explicit attestation and a recorded change
          reason are required.
        </p>
        {error && (
          <DeploymentErrorAlert error={error} onReloadLatest={onReloadLatest} />
        )}
        <form className="deploy-form" onSubmit={onConfirm}>
          <label className="deploy-checkbox">
            <input
              type="checkbox"
              checked={attested}
              onChange={(event) => onAttestedChange(event.target.checked)}
            />
            <span>
              I attest that this deployment meets PCI DSS SAQ D requirements for
              raw-PAN card handling.
            </span>
          </label>
          <label className="deploy-field">
            <span>Reason (required)</span>
            <textarea
              rows={3}
              required
              value={reason}
              placeholder="Document approval ticket or compliance justification"
              onChange={(event) => onReasonChange(event.target.value)}
            />
          </label>
          <div className="deploy-form-actions">
            <button
              type="submit"
              className="deploy-btn-danger"
              disabled={!canConfirmSaqD(attested, reason) || busy}
            >
              {busy ? "Confirming…" : "Confirm SAQ D transition"}
            </button>
            <button
              type="button"
              className="telemetry-btn"
              disabled={busy}
              onClick={onCancel}
            >
              Cancel
            </button>
          </div>
        </form>
      </div>
    </div>
  )
}

export function RemoveCrankerConfirmDialog({
  cranker,
  isLastCranker,
  busy,
  error,
  onReloadLatest,
  onConfirm,
  onCancel,
}: {
  cranker: EffectiveSolanaCranker
  isLastCranker: boolean
  busy?: boolean
  error?: DeploymentConfigError | Error
  onReloadLatest?: () => void
  onConfirm(): void
  onCancel(): void
}) {
  return (
    <div
      className="deploy-modal-backdrop"
      role="dialog"
      aria-modal="true"
      aria-labelledby="remove-cranker-dialog-title"
      data-testid="remove-cranker-confirm-dialog"
    >
      <div className="deploy-modal">
        <h2 id="remove-cranker-dialog-title">Remove Solana cranker?</h2>
        <p className="console-description">
          Removing <code>{cranker.mode}</code>
          {cranker.key ? (
            <>
              {" "}
              (<code>{cranker.key}</code>)
            </>
          ) : cranker.public_key ? (
            <>
              {" "}
              (<code>{cranker.public_key}</code>)
            </>
          ) : null}{" "}
          stops this deployment from signing recurring Solana renewals with this
          key.
        </p>
        {isLastCranker && (
          <div role="note" className="deploy-banner-muted">
            This is the last configured Solana cranker. Removing it disarms
            recurring Solana subscription renewals across the deployment
            (one-time Solana payments continue to work).
          </div>
        )}
        {error && (
          <DeploymentErrorAlert error={error} onReloadLatest={onReloadLatest} />
        )}
        <div className="deploy-form-actions">
          <button
            type="button"
            className="deploy-btn-danger"
            disabled={busy}
            onClick={onConfirm}
          >
            {busy ? "Removing…" : "Remove cranker"}
          </button>
          <button
            type="button"
            className="telemetry-btn"
            disabled={busy}
            onClick={onCancel}
          >
            Cancel
          </button>
        </div>
      </div>
    </div>
  )
}
