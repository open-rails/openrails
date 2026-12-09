import { useEffect, type ReactNode } from "react"
import {
  DeploymentConfigError,
  formatLockSource,
  type DeploymentConfigLock,
} from "../../lib/deployment-config"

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

export function SectionCard({
  title,
  description,
  headerRight,
  lockKey,
  locks,
  shadowed,
  testId,
  children,
}: {
  title: string
  description: ReactNode
  headerRight?: ReactNode
  lockKey?: string
  locks?: Record<string, DeploymentConfigLock> | null
  shadowed?: Record<string, boolean>
  testId?: string
  children: ReactNode
}) {
  return (
    <article className="telemetry-panel deploy-section" data-testid={testId}>
      <div className="deploy-section-head">
        <div>
          <h2>{title}</h2>
          <p className="deploy-section-desc">{description}</p>
        </div>
        {headerRight}
      </div>
      {lockKey && (
        <LockIndicator lockKey={lockKey} locks={locks} shadowed={shadowed} />
      )}
      {children}
    </article>
  )
}

export function ChangeReasonField({
  label = "Change reason (optional)",
  ariaLabel,
  value,
  disabled,
  placeholder,
  onChange,
}: {
  label?: string
  ariaLabel?: string
  value: string
  disabled: boolean
  placeholder?: string
  onChange(value: string): void
}) {
  return (
    <label className="deploy-field">
      <span>{label}</span>
      <input
        type="text"
        aria-label={ariaLabel}
        value={value}
        disabled={disabled}
        placeholder={placeholder}
        onChange={(event) => onChange(event.target.value)}
      />
    </label>
  )
}

export function SectionSaveAction({
  testId,
  disabled,
  saving,
  label,
}: {
  testId: string
  disabled: boolean
  saving: boolean
  label: string
}) {
  return (
    <div className="deploy-form-actions">
      <button
        type="submit"
        className="deploy-btn-primary"
        data-testid={testId}
        disabled={disabled}
      >
        {saving ? "Saving…" : label}
      </button>
    </div>
  )
}

export function ConfirmDialog({
  titleId,
  title,
  testId,
  busy,
  onCancel,
  children,
}: {
  titleId: string
  title: string
  testId: string
  busy?: boolean
  onCancel(): void
  children: ReactNode
}) {
  useEffect(() => {
    const handleKeyDown = (event: KeyboardEvent) => {
      if (event.key === "Escape" && !busy) onCancel()
    }
    window.addEventListener("keydown", handleKeyDown)
    return () => window.removeEventListener("keydown", handleKeyDown)
  }, [busy, onCancel])

  return (
    <div
      className="deploy-modal-backdrop"
      role="dialog"
      aria-modal="true"
      aria-labelledby={titleId}
      data-testid={testId}
    >
      <div className="deploy-modal">
        <h2 id={titleId}>{title}</h2>
        {children}
      </div>
    </div>
  )
}
