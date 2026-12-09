import { StrictMode, type ReactNode } from "react"
import { createRoot } from "react-dom/client"
import { BrowserRouter } from "react-router-dom"
import "@openrails/billing-ui/admin/styles.css"
import "./style.css"
import { ConsoleErrorBoundary } from "./components/error-boundary"
import { bootstrapURL } from "./lib/mount"
import { installPreloadErrorRecovery } from "./lib/recovery"
import { ConsoleApp, ConsoleBoot } from "./app"
import type { BootstrapConfig } from "./config"

interface BootErrorPayload {
  error?: unknown
  hint?: unknown
  detail?: unknown
}

interface BootErrorInfo {
  message: string
  hint?: string
  detail?: string
}

class BootError extends Error {
  readonly hint?: string
  readonly detail?: string

  constructor(info: BootErrorInfo) {
    super(info.message)
    this.name = "BootError"
    this.hint = info.hint
    this.detail = info.detail
  }
}

async function readBootError(response: Response): Promise<BootErrorInfo> {
  const fallback = `Console configuration failed (${response.status})`
  try {
    const body = (await response.json()) as BootErrorPayload | null
    if (body && typeof body === "object") {
      const message =
        typeof body.error === "string" && body.error.trim()
          ? body.error.trim()
          : fallback
      const hint =
        typeof body.hint === "string" && body.hint.trim()
          ? body.hint.trim()
          : undefined
      const detail =
        typeof body.detail === "string" && body.detail.trim()
          ? body.detail.trimEnd()
          : undefined
      return { message, hint, detail }
    }
  } catch {
    // Non-JSON response (for example a plain-text reverse-proxy error).
  }
  return { message: fallback }
}

function toBootErrorInfo(error: unknown): BootErrorInfo {
  if (error instanceof BootError) {
    return {
      message: error.message,
      hint: error.hint,
      detail: error.detail,
    }
  }
  return {
    message: error instanceof Error ? error.message : String(error),
  }
}

function renderBootError(error: BootErrorInfo): ReactNode {
  return (
    <div role="alert" className="console-boot-error">
      <div className="console-boot-error-card">
        <h1 className="console-boot-error-title">
          Admin console failed to start:
        </h1>
        <p className="console-boot-error-message">{error.message}</p>
        {error.hint && <p className="console-boot-error-hint">{error.hint}</p>}
        {error.detail && (
          <pre className="console-boot-error-detail">{error.detail}</pre>
        )}
        <div className="console-boot-error-actions">
          <button
            type="button"
            className="console-boot-error-retry"
            onClick={() => window.location.reload()}
          >
            Retry
          </button>
        </div>
      </div>
    </div>
  )
}

installPreloadErrorRecovery()

const root = createRoot(document.getElementById("root")!)
const render = (page: ReactNode) =>
  root.render(
    <StrictMode>
      <ConsoleErrorBoundary>
        <BrowserRouter basename="/admin">{page}</BrowserRouter>
      </ConsoleErrorBoundary>
    </StrictMode>
  )
render(<ConsoleBoot />)
fetch(bootstrapURL(), { cache: "no-store" })
  .then(async (response) => {
    if (!response.ok) throw new BootError(await readBootError(response))
    const config = (await response.json()) as BootstrapConfig
    render(<ConsoleApp config={config} />)
  })
  .catch((error: unknown) =>
    root.render(renderBootError(toBootErrorInfo(error)))
  )
