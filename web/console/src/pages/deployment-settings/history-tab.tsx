import { useCallback, useEffect, useState } from "react"
import type { AuthClient } from "@openrails/auth-ui/client"
import {
  formatDiffValue,
  listDeploymentConfigurationHistory,
  type DeploymentConfigHistoryPage,
} from "../../lib/deployment-config"
import { SectionCard } from "./shared"
import { formatTimestamp } from "./utils"

export interface DeploymentHistoryPanelProps {
  history?: DeploymentConfigHistoryPage
  loading: boolean
  error?: string
  onReload(): void
}

export function DeploymentHistoryPanel({
  history,
  loading,
  error,
  onReload,
}: DeploymentHistoryPanelProps) {
  return (
    <SectionCard
      testId="deployment-history-panel"
      title="Configuration version history"
      description="Vault KV v2 revisions with redacted field diffs and per-version audit provenance. Secret values are never exposed."
      headerRight={
        <button
          type="button"
          className="telemetry-btn"
          disabled={loading}
          onClick={onReload}
        >
          {loading ? "Loading…" : "Reload history"}
        </button>
      }
    >
      {error && (
        <div role="alert" className="telemetry-alert">
          <p>{error}</p>
        </div>
      )}
      {history?.metadata_degraded && (
        <div role="note" className="deploy-banner-muted">
          Vault token cannot read KV v2 metadata; showing the current revision
          only.
        </div>
      )}
      {loading && !history ? (
        <p role="status" className="deploy-hint">
          Loading revision history…
        </p>
      ) : !error && !history?.data.length ? (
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
    </SectionCard>
  )
}

export function DeploymentHistoryTab({
  auth,
  apiBaseUrl,
}: {
  auth: AuthClient
  apiBaseUrl: string
}) {
  const [history, setHistory] = useState<DeploymentConfigHistoryPage>()
  const [attempt, setAttempt] = useState(0)
  const [doneAttempt, setDoneAttempt] = useState(-1)
  const [error, setError] = useState<string>()

  const reload = useCallback(() => {
    setAttempt((n) => n + 1)
  }, [])

  useEffect(() => {
    const abort = new AbortController()
    void listDeploymentConfigurationHistory(auth, apiBaseUrl, 20, abort.signal)
      .then((page) => {
        if (abort.signal.aborted) return
        setHistory(page)
        setError(undefined)
        setDoneAttempt(attempt)
      })
      .catch((err: unknown) => {
        if (abort.signal.aborted) return
        setError(err instanceof Error ? err.message : String(err))
        setDoneAttempt(attempt)
      })
    return () => abort.abort()
  }, [auth, apiBaseUrl, attempt])

  return (
    <DeploymentHistoryPanel
      history={history}
      loading={doneAttempt !== attempt}
      error={error}
      onReload={reload}
    />
  )
}
