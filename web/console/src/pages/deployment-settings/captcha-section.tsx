import { useState, type FormEvent } from "react"
import { SecretInput } from "@openrails/billing-ui/admin"
import {
  CAPTCHA_PROVIDERS,
  type DeploymentDrafts,
} from "../../lib/deployment-config"
import { ChangeReasonField, SectionCard, SectionSaveAction } from "./shared"
import type { DraftsSetter, PatchRunner, SharedSectionProps } from "./utils"

const KNOWN_CAPTCHA_PROVIDERS = new Set(CAPTCHA_PROVIDERS.map((p) => p.value))

export interface CaptchaSectionProps extends SharedSectionProps {
  drafts: DeploymentDrafts
  setDrafts: DraftsSetter
  onRunPatch: PatchRunner
}

export function CaptchaSection({
  state,
  drafts,
  setDrafts,
  canEdit,
  busySection,
  onRunPatch,
}: CaptchaSectionProps) {
  const [reason, setReason] = useState("")
  const locks = state.locks ?? {}
  const locked = Boolean(locks.captcha)
  const anyMutationBusy = busySection !== null
  const isDirty =
    drafts.captchaProvider.trim() !== (state.effective.captcha.provider || "") ||
    drafts.captchaSiteKey.trim() !== (state.effective.captcha.site_key || "") ||
    drafts.captchaSecretKey.trim() !== "" ||
    drafts.captchaClearSecret
  const hasUnknownProvider =
    drafts.captchaProvider !== "" &&
    !KNOWN_CAPTCHA_PROVIDERS.has(drafts.captchaProvider)

  const handleSave = async (event: FormEvent) => {
    event.preventDefault()
    if (!canEdit || anyMutationBusy) return
    const secretPatch = drafts.captchaClearSecret
      ? ""
      : drafts.captchaSecretKey.trim()
        ? drafts.captchaSecretKey.trim()
        : undefined
    const ok = await onRunPatch(
      "captcha",
      {
        captcha: {
          provider: drafts.captchaProvider.trim(),
          site_key: drafts.captchaSiteKey.trim(),
          ...(secretPatch !== undefined ? { secret_key: secretPatch } : {}),
        },
        reason: reason.trim() || undefined,
      },
      "Captcha settings saved."
    )
    if (ok) setReason("")
  }

  return (
    <SectionCard
      title="Captcha"
      description="Bot verification for checkout and card-abuse defense. The secret key is write-only and never displayed back."
      headerRight={
        <span
          className={`deploy-badge ${
            state.effective.captcha.enabled
              ? "deploy-badge-ok"
              : "deploy-badge-muted"
          }`}
        >
          {state.effective.captcha.enabled ? "Enabled" : "Disabled"}
        </span>
      }
      lockKey="captcha"
      locks={locks}
      shadowed={state.vault_shadowed}
    >
      <form
        className="deploy-form"
        onSubmit={(event) => void handleSave(event)}
      >
        <div className="deploy-field-row">
          <label className="deploy-field">
            <span>Provider</span>
            <select
              aria-label="Captcha provider"
              value={drafts.captchaProvider}
              disabled={!canEdit || locked}
              onChange={(event) =>
                setDrafts((prev) => ({
                  ...prev,
                  captchaProvider: event.target.value,
                }))
              }
            >
              {CAPTCHA_PROVIDERS.map((option) => (
                <option key={option.value || "default"} value={option.value}>
                  {option.label}
                </option>
              ))}
              {hasUnknownProvider && (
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
              disabled={!canEdit || locked}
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
                {state.effective.captcha.secret_key_set ? "Set" : "Not set"}
              </span>
            </span>
            <SecretInput
              aria-label="Captcha secret key"
              value={drafts.captchaSecretKey}
              disabled={!canEdit || locked || drafts.captchaClearSecret}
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
          <ChangeReasonField
            value={reason}
            disabled={!canEdit || locked}
            onChange={setReason}
          />
        </div>
        {state.effective.captcha.secret_key_set && (
          <label className="deploy-checkbox">
            <input
              type="checkbox"
              checked={drafts.captchaClearSecret}
              disabled={!canEdit || locked}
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
        <SectionSaveAction
          testId="save-captcha-btn"
          disabled={!canEdit || locked || anyMutationBusy || !isDirty}
          saving={busySection === "captcha"}
          label="Save captcha"
        />
      </form>
    </SectionCard>
  )
}
