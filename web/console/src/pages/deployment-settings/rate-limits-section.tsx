import { useState, type FormEvent } from "react"
import {
  buildRateLimitsPatch,
  RATE_LIMIT_BUCKETS,
  type DeploymentDrafts,
} from "../../lib/deployment-config"
import {
  ChangeReasonField,
  LockIndicator,
  SectionCard,
  SectionSaveAction,
} from "./shared"
import type { DraftsSetter, PatchRunner, SharedSectionProps } from "./utils"

export interface RateLimitsSectionProps extends SharedSectionProps {
  drafts: DeploymentDrafts
  setDrafts: DraftsSetter
  onValidationError(error: Error): void
  onSaveNotice(message: string): void
  onRunPatch: PatchRunner
}

export function RateLimitsSection({
  state,
  drafts,
  setDrafts,
  canEdit,
  busySection,
  onValidationError,
  onSaveNotice,
  onRunPatch,
}: RateLimitsSectionProps) {
  const [reason, setReason] = useState("")
  const locks = state.locks ?? {}
  const shadowed = state.vault_shadowed
  const anyMutationBusy = busySection !== null
  const allLocked = RATE_LIMIT_BUCKETS.every((b) => Boolean(locks[b.lockKey]))
  const previewPatch = buildRateLimitsPatch(
    state.effective.rate_limits,
    drafts.rateLimits,
    state.locks
  )
  const isDirty = Boolean(previewPatch.patch || previewPatch.error)

  const handleSave = async (event: FormEvent) => {
    event.preventDefault()
    if (!canEdit || anyMutationBusy) return
    const built = buildRateLimitsPatch(
      state.effective.rate_limits,
      drafts.rateLimits,
      state.locks
    )
    if (built.error) {
      onValidationError(new Error(built.error))
      return
    }
    if (!built.patch) {
      onSaveNotice("No unlocked rate limit changes to save.")
      return
    }
    const ok = await onRunPatch(
      "rate_limits",
      {
        rate_limits: built.patch,
        reason: reason.trim() || undefined,
      },
      "Rate limits saved and broadcast to replicas."
    )
    if (ok) setReason("")
  }

  return (
    <SectionCard
      title="Rate limits"
      description={
        <>
          Per-bucket requests per minute across customer and webhook routes (
          <code>0</code> disables rate limiting for that bucket). Each bucket
          can be locked independently.
        </>
      }
    >
      <form
        className="deploy-form"
        onSubmit={(event) => void handleSave(event)}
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
                <small className="deploy-hint">{bucket.description}</small>
                <LockIndicator
                  lockKey={bucket.lockKey}
                  locks={locks}
                  shadowed={shadowed}
                />
              </div>
            )
          })}
        </div>
        <ChangeReasonField
          ariaLabel="Rate limits change reason"
          value={reason}
          disabled={!canEdit || allLocked}
          placeholder="e.g. Raise checkout throughput for launch"
          onChange={setReason}
        />
        <SectionSaveAction
          testId="save-rate-limits-btn"
          disabled={!canEdit || allLocked || anyMutationBusy || !isDirty}
          saving={busySection === "rate_limits"}
          label="Save rate limits"
        />
      </form>
    </SectionCard>
  )
}
