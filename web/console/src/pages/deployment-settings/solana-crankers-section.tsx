import { useState, type FormEvent } from "react"
import { ConsoleSecretInput } from "../../components/secret-input"
import {
  crankersToInputs,
  DeploymentConfigError,
  type EffectiveSolanaCranker,
} from "../../lib/deployment-config"
import {
  ChangeReasonField,
  ConfirmDialog,
  DeploymentErrorAlert,
  SectionCard,
} from "./shared"
import {
  useCopyFeedback,
  type PatchRunner,
  type SharedSectionProps,
} from "./utils"

export type ManualCrankerMode = "vault_transit" | "local_keypair"

export function ManualCrankerCredentialField({
  mode,
  keyName,
  privateKey,
  onKeyNameChange,
  onPrivateKeyChange,
}: {
  mode: ManualCrankerMode
  keyName: string
  privateKey: string
  onKeyNameChange(value: string): void
  onPrivateKeyChange(value: string): void
}) {
  if (mode === "vault_transit") {
    return (
      <label className="deploy-field">
        <span>Existing Vault Transit key name</span>
        <input
          type="text"
          required
          value={keyName}
          onChange={(event) => onKeyNameChange(event.target.value)}
        />
      </label>
    )
  }
  return (
    <label className="deploy-field">
      <span>Base58 private key (write-only)</span>
      <ConsoleSecretInput
        aria-label="Base58 private key"
        required
        value={privateKey}
        onChange={(event) => onPrivateKeyChange(event.target.value)}
      />
    </label>
  )
}

export interface SolanaCrankersSectionProps extends SharedSectionProps {
  saveError?: DeploymentConfigError | Error
  onClearSaveError(): void
  onReloadConfig(): void
  onRunPatch: PatchRunner
  onGenerateCranker(params: {
    key_name?: string
    reason?: string
  }): Promise<{ ok: boolean; newest: EffectiveSolanaCranker | null }>
  onDialogOpenChange(open: boolean): void
}

export function SolanaCrankersSection({
  state,
  canEdit,
  busySection,
  saveError,
  onClearSaveError,
  onReloadConfig,
  onRunPatch,
  onGenerateCranker,
  onDialogOpenChange,
}: SolanaCrankersSectionProps) {
  const { copiedKey, copyText } = useCopyFeedback()
  const [crankerKeyName, setCrankerKeyName] = useState("")
  const [crankerReason, setCrankerReason] = useState("")
  const [manualCrankerMode, setManualCrankerMode] =
    useState<ManualCrankerMode>("vault_transit")
  const [manualCrankerKey, setManualCrankerKey] = useState("")
  const [manualCrankerPrivateKey, setManualCrankerPrivateKey] = useState("")
  const [newlyGeneratedCranker, setNewlyGeneratedCranker] =
    useState<EffectiveSolanaCranker | null>(null)
  const [pendingCrankerRemoval, setPendingCrankerRemoval] = useState<{
    index: number
    cranker: EffectiveSolanaCranker
  } | null>(null)

  const locks = state.locks ?? {}
  const locked = Boolean(locks["solana.crankers"])
  const anyMutationBusy = busySection !== null

  const openRemovalDialog = (
    index: number,
    cranker: EffectiveSolanaCranker
  ) => {
    onClearSaveError()
    setPendingCrankerRemoval({ index, cranker })
    onDialogOpenChange(true)
  }

  const closeRemovalDialog = () => {
    setPendingCrankerRemoval(null)
    onDialogOpenChange(false)
  }

  // Manual 1-click cranker generation — NEVER invoked on mount/render.
  const handleGenerate = async () => {
    if (!canEdit || anyMutationBusy) return
    const result = await onGenerateCranker({
      key_name: crankerKeyName.trim() || undefined,
      reason: crankerReason.trim() || undefined,
    })
    if (result.ok) {
      setNewlyGeneratedCranker(result.newest)
      setCrankerKeyName("")
      setCrankerReason("")
    }
  }

  const handleConfirmRemove = async () => {
    if (!pendingCrankerRemoval) return
    const { index } = pendingCrankerRemoval
    const remaining = state.effective.solana.crankers.filter(
      (_, i) => i !== index
    )
    const ok = await onRunPatch(
      "solana_crankers",
      {
        solana: { crankers: crankersToInputs(remaining) },
        reason: crankerReason.trim() || "Removed Solana cranker",
      },
      "Solana cranker removed."
    )
    if (ok) {
      setNewlyGeneratedCranker(null)
      closeRemovalDialog()
    }
  }

  const handleAddManual = async (event: FormEvent) => {
    event.preventDefault()
    if (!canEdit || anyMutationBusy) return
    const existing = crankersToInputs(state.effective.solana.crankers)
    const nextEntry =
      manualCrankerMode === "vault_transit"
        ? { mode: "vault_transit", key: manualCrankerKey.trim() }
        : {
            mode: "local_keypair",
            private_key: manualCrankerPrivateKey.trim(),
          }
    const ok = await onRunPatch(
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

  return (
    <>
      <SectionCard
        testId="solana-crankers-section"
        title="Solana crankers"
        description="Fee-payer signing keys for recurring Solana subscription renewals. Cranker keys are never auto-generated on boot or page load; generate one explicitly when you are ready to fund gas SOL and enable Solana rebilling."
        headerRight={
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
        }
        lockKey="solana.crankers"
        locks={locks}
        shadowed={state.vault_shadowed}
      >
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
                  disabled={!canEdit || locked}
                  placeholder="openrails-solana-cranker-..."
                  onChange={(event) => setCrankerKeyName(event.target.value)}
                />
              </label>
            )}
            <ChangeReasonField
              ariaLabel="Cranker change reason"
              value={crankerReason}
              disabled={!canEdit || locked}
              placeholder="e.g. Arm recurring Solana cranker"
              onChange={setCrankerReason}
            />
          </div>
          <div className="deploy-form-actions">
            <button
              type="button"
              className="deploy-btn-primary"
              data-testid="generate-cranker-btn"
              disabled={!canEdit || locked || anyMutationBusy}
              onClick={() => void handleGenerate()}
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
              Send gas SOL to this public Solana address and verify its on-chain
              SOL balance before expecting recurring Solana renewals to execute.
            </p>
          </div>
        )}

        {state.effective.solana.crankers.length === 0 ? (
          <p className="deploy-hint">
            No Solana crankers configured. Merchants can still accept one-time
            Solana payments; recurring Solana subscriptions require at least one
            funded cranker key.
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
                  {canEdit && !locked && <th>Action</th>}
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
                      Fund this address with gas SOL and monitor its SOL balance
                      for renewal transactions.
                    </td>
                    {canEdit && !locked && (
                      <td>
                        <button
                          type="button"
                          className="telemetry-btn"
                          data-testid={`remove-cranker-btn-${index}`}
                          disabled={anyMutationBusy}
                          onClick={() => openRemovalDialog(index, cranker)}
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

        {canEdit && !locked && (
          <details className="deploy-details">
            <summary>Add an existing cranker key manually</summary>
            <form
              className="deploy-form"
              onSubmit={(event) => void handleAddManual(event)}
            >
              <div className="deploy-field-row">
                <label className="deploy-field">
                  <span>Mode</span>
                  <select
                    value={manualCrankerMode}
                    onChange={(event) =>
                      setManualCrankerMode(
                        event.target.value as ManualCrankerMode
                      )
                    }
                  >
                    <option value="vault_transit">vault_transit</option>
                    <option value="local_keypair">local_keypair</option>
                  </select>
                </label>
                <ManualCrankerCredentialField
                  mode={manualCrankerMode}
                  keyName={manualCrankerKey}
                  privateKey={manualCrankerPrivateKey}
                  onKeyNameChange={setManualCrankerKey}
                  onPrivateKeyChange={setManualCrankerPrivateKey}
                />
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
      </SectionCard>

      {pendingCrankerRemoval && (
        <RemoveCrankerConfirmDialog
          cranker={pendingCrankerRemoval.cranker}
          isLastCranker={state.effective.solana.crankers.length === 1}
          busy={anyMutationBusy}
          error={saveError}
          onReloadLatest={() => {
            closeRemovalDialog()
            onClearSaveError()
            onReloadConfig()
          }}
          onConfirm={() => void handleConfirmRemove()}
          onCancel={() => {
            closeRemovalDialog()
            onClearSaveError()
          }}
        />
      )}
    </>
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
    <ConfirmDialog
      titleId="remove-cranker-dialog-title"
      title="Remove Solana cranker?"
      testId="remove-cranker-confirm-dialog"
      busy={busy}
      onCancel={onCancel}
    >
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
          recurring Solana subscription renewals across the deployment (one-time
          Solana payments continue to work).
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
    </ConfirmDialog>
  )
}
