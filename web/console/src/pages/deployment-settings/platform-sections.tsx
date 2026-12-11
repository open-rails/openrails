import { useState, type FormEvent } from "react"
import {
  BOOTSTRAP_ONLY_GROUPS,
  type DeploymentDrafts,
} from "../../lib/deployment-config"
import { ChangeReasonField, SectionCard, SectionSaveAction } from "./shared"
import type { DraftsSetter, PatchRunner, SharedSectionProps } from "./utils"

export interface EditableDraftSectionProps extends SharedSectionProps {
  drafts: DeploymentDrafts
  setDrafts: DraftsSetter
  onRunPatch: PatchRunner
}

export function CardVaultSection({
  state,
  drafts,
  setDrafts,
  canEdit,
  busySection,
  onRunPatch,
}: EditableDraftSectionProps) {
  const [reason, setReason] = useState("")
  const locks = state.locks ?? {}
  const locked = Boolean(locks.card_vault)
  const anyMutationBusy = busySection !== null
  const isDirty =
    drafts.cardVaultTenantId.trim() !==
      (state.effective.card_vault.tenant_id || "") ||
    drafts.cardVaultKvMount.trim() !==
      (state.effective.card_vault.kv_mount || "")

  const handleSave = async (event: FormEvent) => {
    event.preventDefault()
    if (!canEdit || anyMutationBusy) return
    const ok = await onRunPatch(
      "card_vault",
      {
        card_vault: {
          tenant_id: drafts.cardVaultTenantId.trim(),
          kv_mount: drafts.cardVaultKvMount.trim(),
        },
        reason: reason.trim() || undefined,
      },
      "Hosted card vault settings saved."
    )
    if (ok) setReason("")
  }

  return (
    <SectionCard
      title="Hosted card vault"
      description="Platform card vault tenant and KV mount shared across merchants using platform card custody."
      lockKey="card_vault"
      locks={locks}
      shadowed={state.vault_shadowed}
    >
      <form
        className="deploy-form"
        onSubmit={(event) => void handleSave(event)}
      >
        <div className="deploy-field-row">
          <label className="deploy-field">
            <span>Tenant ID</span>
            <input
              type="text"
              aria-label="Card vault tenant ID"
              value={drafts.cardVaultTenantId}
              disabled={!canEdit || locked}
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
              disabled={!canEdit || locked}
              onChange={(event) =>
                setDrafts((prev) => ({
                  ...prev,
                  cardVaultKvMount: event.target.value,
                }))
              }
            />
          </label>
        </div>
        <ChangeReasonField
          value={reason}
          disabled={!canEdit || locked}
          onChange={setReason}
        />
        <SectionSaveAction
          testId="save-card-vault-btn"
          disabled={!canEdit || locked || anyMutationBusy || !isDirty}
          saving={busySection === "card_vault"}
          label="Save card vault"
        />
      </form>
    </SectionCard>
  )
}

export function HyperSwitchSection({
  state,
  drafts,
  setDrafts,
  canEdit,
  busySection,
  onRunPatch,
}: EditableDraftSectionProps) {
  const [reason, setReason] = useState("")
  const locks = state.locks ?? {}
  const locked = Boolean(locks.hyperswitch)
  const anyMutationBusy = busySection !== null
  const isDirty =
    drafts.hsApiBaseUrl.trim() !==
      (state.effective.hyperswitch.api_base_url || "") ||
    drafts.hsSdkUrl.trim() !== (state.effective.hyperswitch.sdk_url || "")

  const handleSave = async (event: FormEvent) => {
    event.preventDefault()
    if (!canEdit || anyMutationBusy) return
    const ok = await onRunPatch(
      "hyperswitch",
      {
        hyperswitch: {
          api_base_url: drafts.hsApiBaseUrl.trim(),
          sdk_url: drafts.hsSdkUrl.trim(),
        },
        reason: reason.trim() || undefined,
      },
      "HyperSwitch endpoints saved."
    )
    if (ok) setReason("")
  }

  return (
    <SectionCard
      title="HyperSwitch"
      description="Deployment-level HyperSwitch API and browser SDK URLs."
      lockKey="hyperswitch"
      locks={locks}
      shadowed={state.vault_shadowed}
    >
      <form
        className="deploy-form"
        onSubmit={(event) => void handleSave(event)}
      >
        <div className="deploy-field-row">
          <label className="deploy-field">
            <span>API base URL</span>
            <input
              type="url"
              aria-label="HyperSwitch API base URL"
              value={drafts.hsApiBaseUrl}
              disabled={!canEdit || locked}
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
              disabled={!canEdit || locked}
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
        <ChangeReasonField
          value={reason}
          disabled={!canEdit || locked}
          onChange={setReason}
        />
        <SectionSaveAction
          testId="save-hyperswitch-btn"
          disabled={!canEdit || locked || anyMutationBusy || !isDirty}
          saving={busySection === "hyperswitch"}
          label="Save HyperSwitch"
        />
      </form>
    </SectionCard>
  )
}

export function BootstrapOnlySection() {
  return (
    <SectionCard
      testId="bootstrap-only-section"
      title="Bootstrap-only settings"
      description={
        <>
          These settings are wired into network listeners, database pools,
          Vault, SMTP, and AuthKit at process startup. Edit them in{" "}
          <code>config.yaml</code> or environment variables and restart the
          server.
        </>
      }
      headerRight={
        <span className="deploy-badge deploy-badge-muted">
          Bootstrap-only (read-only)
        </span>
      }
    >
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
    </SectionCard>
  )
}
