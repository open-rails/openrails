import { useCallback, useEffect, useState } from "react"
import type { AuthClient } from "@openrails/auth-ui/client"
import { exportDeploymentConfigurationYAML } from "../../lib/deployment-config"
import { SectionCard } from "./shared"
import { downloadYamlFile, useCopyFeedback } from "./utils"

export interface DeploymentExportPanelProps {
  yaml?: string
  clean: boolean
  loading: boolean
  error?: string
  copied: boolean
  onCleanChange(clean: boolean): void
  onCopy(): void
  onDownload(): void
  onRetry(): void
}

export function DeploymentExportPanel({
  yaml,
  clean,
  loading,
  error,
  copied,
  onCleanChange,
  onCopy,
  onDownload,
  onRetry,
}: DeploymentExportPanelProps) {
  return (
    <SectionCard
      testId="deployment-export-panel"
      title="Export YAML"
      description={
        <>
          Valid <code>config.yaml</code> snippet representing the effective
          deployment runtime configuration. Secrets are stripped and annotated
          with their Vault path.
        </>
      }
      headerRight={
        <div className="telemetry-controls">
          <label className="deploy-checkbox">
            <input
              type="checkbox"
              checked={clean}
              onChange={(event) => onCleanChange(event.target.checked)}
            />
            <span>Clean YAML (omit source comments)</span>
          </label>
          <button
            type="button"
            className="telemetry-btn"
            disabled={loading || !yaml}
            onClick={onCopy}
          >
            {copied ? "Copied YAML" : "Copy YAML"}
          </button>
          <button
            type="button"
            className="telemetry-btn"
            disabled={loading || !yaml}
            onClick={onDownload}
          >
            Download YAML
          </button>
        </div>
      }
    >
      {error && (
        <div role="alert" className="telemetry-alert">
          <p>{error}</p>
          <button type="button" className="telemetry-btn" onClick={onRetry}>
            Retry export
          </button>
        </div>
      )}
      {loading && yaml !== undefined && (
        <p role="status" className="deploy-hint">
          Updating YAML…
        </p>
      )}
      {loading && yaml === undefined ? (
        <p role="status" className="deploy-hint">
          Exporting YAML…
        </p>
      ) : error && yaml === undefined ? null : (
        <pre
          className="deploy-yaml-preview"
          data-testid="deployment-export-yaml"
        >
          <code>{yaml ?? ""}</code>
        </pre>
      )}
    </SectionCard>
  )
}

export function DeploymentExportTab({
  auth,
  apiBaseUrl,
}: {
  auth: AuthClient
  apiBaseUrl: string
}) {
  const { copiedKey, copyText } = useCopyFeedback()
  const [clean, setClean] = useState(false)
  const [yaml, setYaml] = useState<string>()
  const [attempt, setAttempt] = useState(0)
  const [doneKey, setDoneKey] = useState<string | null>(null)
  const [error, setError] = useState<string>()

  const requestKey = `${attempt}:${clean}`
  const reload = useCallback(() => {
    setAttempt((n) => n + 1)
  }, [])

  useEffect(() => {
    const abort = new AbortController()
    void exportDeploymentConfigurationYAML(
      auth,
      apiBaseUrl,
      clean,
      abort.signal
    )
      .then((content) => {
        if (abort.signal.aborted) return
        setYaml(content)
        setError(undefined)
        setDoneKey(requestKey)
      })
      .catch((err: unknown) => {
        if (abort.signal.aborted) return
        setError(err instanceof Error ? err.message : String(err))
        setDoneKey(requestKey)
      })
    return () => abort.abort()
  }, [auth, apiBaseUrl, clean, requestKey])

  return (
    <DeploymentExportPanel
      yaml={yaml}
      clean={clean}
      loading={doneKey !== requestKey}
      error={error}
      copied={copiedKey === "export"}
      onCleanChange={setClean}
      onCopy={() => void copyText("export", yaml ?? "")}
      onDownload={() => {
        if (yaml) downloadYamlFile(yaml, clean)
      }}
      onRetry={reload}
    />
  )
}
