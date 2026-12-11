import { useState, type FormEvent } from "react"
import {
  parseOutboundIPsInput,
  type DeploymentDrafts,
} from "../../lib/deployment-config"
import { ChangeReasonField, SectionCard, SectionSaveAction } from "./shared"
import type { DraftsSetter, PatchRunner, SharedSectionProps } from "./utils"

export interface OutboundIPsSectionProps extends SharedSectionProps {
  drafts: DeploymentDrafts
  setDrafts: DraftsSetter
  onRunPatch: PatchRunner
}

export function OutboundIPsSection({
  state,
  drafts,
  setDrafts,
  canEdit,
  busySection,
  onRunPatch,
}: OutboundIPsSectionProps) {
  const [reason, setReason] = useState("")
  const locks = state.locks ?? {}
  const locked = Boolean(locks.outbound_ips)
  const anyMutationBusy = busySection !== null
  const currentIPs = state.effective.outbound_ips ?? []
  const configuredCount = currentIPs.length
  const nextIPs = parseOutboundIPsInput(drafts.outboundIPs)
  const isDirty =
    nextIPs.length !== currentIPs.length ||
    nextIPs.some((ip, i) => ip !== currentIPs[i])

  const handleSave = async (event: FormEvent) => {
    event.preventDefault()
    if (!canEdit || anyMutationBusy) return
    const nextIPs = parseOutboundIPsInput(drafts.outboundIPs)
    const ok = await onRunPatch(
      "outbound_ips",
      {
        outbound_ips: nextIPs,
        reason: reason.trim() || undefined,
      },
      nextIPs.length > 0
        ? "Outbound IPs saved and broadcast to replicas."
        : "Outbound IPs cleared."
    )
    if (ok) setReason("")
  }

  return (
    <SectionCard
      testId="outbound-ips-section"
      title="Outbound IPs"
      description="Static egress IP addresses or CIDRs displayed to operators and merchants configuring provider IP allowlists (for example, CCBill DataLink). Enter one IP address or CIDR per line (or comma-separated)."
      headerRight={
        <span
          className={`deploy-badge ${
            configuredCount > 0 ? "deploy-badge-ok" : "deploy-badge-muted"
          }`}
          data-testid="outbound-ips-status"
        >
          {configuredCount > 0
            ? `${configuredCount} configured`
            : "Not configured"}
        </span>
      }
      lockKey="outbound_ips"
      locks={locks}
      shadowed={state.vault_shadowed}
    >
      <form
        className="deploy-form"
        onSubmit={(event) => void handleSave(event)}
      >
        <label className="deploy-field">
          <span>Outbound IP addresses / CIDRs</span>
          <textarea
            aria-label="Outbound IPs"
            rows={3}
            value={drafts.outboundIPs}
            disabled={!canEdit || locked}
            placeholder={"203.0.113.10\n198.51.100.0/24"}
            onChange={(event) =>
              setDrafts((prev) => ({
                ...prev,
                outboundIPs: event.target.value,
              }))
            }
          />
        </label>
        <ChangeReasonField
          ariaLabel="Outbound IPs change reason"
          value={reason}
          disabled={!canEdit || locked}
          placeholder="e.g. Add NAT gateway static egress IP"
          onChange={setReason}
        />
        <SectionSaveAction
          testId="save-outbound-ips-btn"
          disabled={!canEdit || locked || anyMutationBusy || !isDirty}
          saving={busySection === "outbound_ips"}
          label="Save outbound IPs"
        />
      </form>
    </SectionCard>
  )
}
