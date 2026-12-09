import { Component, type ReactNode } from "react"
import { isChunkLoadError, tryReloadOnce } from "../lib/recovery"

export interface ConsoleErrorBoundaryProps {
  children: ReactNode
  onReload?: () => void
  tryAutoReload?: () => boolean
}

interface ConsoleErrorBoundaryState {
  error: Error | null
}

function toError(value: unknown): Error {
  if (value instanceof Error) return value
  return new Error(typeof value === "string" ? value : String(value))
}

export class ConsoleErrorBoundary extends Component<
  ConsoleErrorBoundaryProps,
  ConsoleErrorBoundaryState
> {
  override state: ConsoleErrorBoundaryState = { error: null }

  static getDerivedStateFromError(error: unknown): ConsoleErrorBoundaryState {
    return { error: toError(error) }
  }

  override componentDidCatch(error: Error): void {
    if (isChunkLoadError(error)) {
      const autoReload = this.props.tryAutoReload ?? (() => tryReloadOnce())
      autoReload()
    }
  }

  private handleReload = (): void => {
    if (this.props.onReload) {
      this.props.onReload()
    } else {
      window.location.reload()
    }
  }

  override render(): ReactNode {
    const { error } = this.state
    if (!error) return this.props.children

    const isChunk = isChunkLoadError(error)
    const message = error.message.trim() || "An unexpected error occurred."

    return (
      <div role="alert" className="console-boot-error">
        <div className="console-boot-error-card">
          <h1 className="console-boot-error-title">
            {isChunk
              ? "Admin console updated"
              : "Admin console encountered an error"}
          </h1>
          <p className="console-boot-error-message">{message}</p>
          {isChunk && (
            <p className="console-boot-error-hint">
              A newer bundle was built while this tab was open. Reload to load
              the latest assets.
            </p>
          )}
          <div className="console-boot-error-actions">
            <button
              type="button"
              className="console-boot-error-retry"
              onClick={this.handleReload}
            >
              Reload
            </button>
          </div>
        </div>
      </div>
    )
  }
}
