import { useState, type FormEvent } from "react"
import {
  canConfirmSaqD,
  DeploymentConfigError,
  needsSaqDAttestation,
  type DeploymentDrafts,
  type PCICompliance,
} from "../../lib/deployment-config"
import {
  ChangeReasonField,
  ConfirmDialog,
  DeploymentErrorAlert,
  SectionCard,
  SectionSaveAction,
} from "./shared"
import type { DraftsSetter, PatchRunner, SharedSectionProps } from "./utils"

export interface PciComplianceSectionProps extends SharedSectionProps {
  drafts: DeploymentDrafts
  setDrafts: DraftsSetter
  saveError?: DeploymentConfigError | Error
  onSaveNotice(message: string): void
  onClearSaveError(): void
  onReloadConfig(): void
  onRunPatch: PatchRunner
  onDialogOpenChange(open: boolean): void
}

export function PciComplianceSection({
  state,
  drafts,
  setDrafts,
  canEdit,
  busySection,
  saveError,
  onSaveNotice,
  onClearSaveError,
  onReloadConfig,
  onRunPatch,
  onDialogOpenChange,
}: PciComplianceSectionProps) {
  const [pciReason, setPciReason] = useState("")
  const [saqDDialogOpen, setSaqDDialogOpen] = useState(false)
  const [saqDAttested, setSaqDAttested] = useState(false)
  const [saqDReason, setSaqDReason] = useState("")

  const locks = state.locks ?? {}
  const locked = Boolean(locks.pci_compliance)
  const anyMutationBusy = busySection !== null
  const isDirty = drafts.pciCompliance !== state.effective.pci_compliance

  const setDialogOpen = (open: boolean) => {
    setSaqDDialogOpen(open)
    onDialogOpenChange(open)
  }

  const handleSavePci = async (event: FormEvent) => {
    event.preventDefault()
    if (!canEdit || anyMutationBusy) return
    if (drafts.pciCompliance === state.effective.pci_compliance) {
      onSaveNotice("PCI compliance mode is already up to date.")
      return
    }
    if (
      needsSaqDAttestation(state.effective.pci_compliance, drafts.pciCompliance)
    ) {
      onClearSaveError()
      setSaqDAttested(false)
      setSaqDReason(pciReason.trim())
      setDialogOpen(true)
      return
    }
    const ok = await onRunPatch(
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
    const ok = await onRunPatch(
      "pci",
      {
        pci_compliance: "saq_d",
        attest_saq_d: true,
        reason: saqDReason.trim(),
      },
      "PCI compliance updated to saq_d (SAQ D attestation recorded)."
    )
    if (ok) {
      setDialogOpen(false)
      setSaqDAttested(false)
      setSaqDReason("")
      setPciReason("")
    }
  }

  return (
    <>
      <SectionCard
        title="PCI compliance"
        description={
          <>
            Controls whether this deployment stays in hosted/tokenized card
            capture (<code>saq_a</code>) or enables raw-PAN card processing (
            <code>saq_d</code>).
          </>
        }
        headerRight={
          <span
            className={`deploy-badge ${
              state.effective.pci_compliance === "saq_d"
                ? "deploy-badge-locked"
                : "deploy-badge-ok"
            }`}
          >
            Effective: {state.effective.pci_compliance}
          </span>
        }
        lockKey="pci_compliance"
        locks={locks}
        shadowed={state.vault_shadowed}
      >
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
                disabled={!canEdit || locked}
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
            <ChangeReasonField
              label="Change reason (optional for saq_a; required for saq_d)"
              value={pciReason}
              disabled={!canEdit || locked}
              placeholder="Why is this posture changing?"
              onChange={setPciReason}
            />
          </div>
          <SectionSaveAction
            testId="save-pci-btn"
            disabled={!canEdit || locked || anyMutationBusy || !isDirty}
            saving={busySection === "pci"}
            label="Save PCI compliance"
          />
        </form>
      </SectionCard>

      {saqDDialogOpen && (
        <SaqDConfirmDialog
          attested={saqDAttested}
          reason={saqDReason}
          busy={anyMutationBusy}
          error={saveError}
          onReloadLatest={() => {
            setDialogOpen(false)
            onClearSaveError()
            onReloadConfig()
          }}
          onAttestedChange={setSaqDAttested}
          onReasonChange={setSaqDReason}
          onConfirm={(event) => void handleConfirmSaqD(event)}
          onCancel={() => {
            setDialogOpen(false)
            onClearSaveError()
          }}
        />
      )}
    </>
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
    <ConfirmDialog
      titleId="saq-d-dialog-title"
      title="Confirm transition to PCI SAQ D"
      testId="saq-d-confirm-dialog"
      busy={busy}
      onCancel={onCancel}
    >
      <p className="console-description">
        Switching <code>pci_compliance</code> from <code>saq_a</code> to{" "}
        <code>saq_d</code> brings this OpenRails deployment into raw-PAN PCI DSS
        SAQ D scope. Both an explicit attestation and a recorded change reason
        are required.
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
    </ConfirmDialog>
  )
}
