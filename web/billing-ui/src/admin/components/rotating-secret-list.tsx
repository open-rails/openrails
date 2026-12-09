import * as React from "react"
import { HugeiconsIcon } from "@hugeicons/react"
import { EyeIcon, EyeOffIcon } from "@hugeicons/core-free-icons"

import type { SecretEntry, SecretRing } from "#orck/wire"

import { Badge } from "#orba/components/ui/badge"
import { Button } from "#orba/components/ui/button"
import { formatDate } from "#orba/lib/format"
import { copyTextToClipboard } from "#orba/pages/settings/psp-webhook-setup"
import { AdminMessage, useAdminUI } from "#orba/ui-context"

export function activeRetiringSecrets(
  ring: SecretRing | undefined,
  now = Date.now()
): SecretEntry[] {
  return (ring?.retiring ?? []).filter(
    (entry) => !entry.expires_at || new Date(entry.expires_at).getTime() > now
  )
}

export function earliestRetiringExpiry(
  retiring: SecretEntry[]
): string | undefined {
  let earliest: string | undefined
  let earliestMs = Number.POSITIVE_INFINITY
  for (const entry of retiring) {
    if (!entry.expires_at) continue
    const ms = new Date(entry.expires_at).getTime()
    if (!Number.isNaN(ms) && ms < earliestMs) {
      earliestMs = ms
      earliest = entry.expires_at
    }
  }
  return earliest
}

export interface RotatingSecretListProps {
  ring?: SecretRing
  kind?: "token" | "secret"
  onRevoke?: (id: string) => void | Promise<void>
  revokingId?: string | null
  disabled?: boolean
}

export function RotatingSecretList({
  ring,
  kind = "secret",
  onRevoke,
  revokingId = null,
  disabled = false,
}: RotatingSecretListProps) {
  const { text } = useAdminUI()
  const [now] = React.useState(() => Date.now())
  const [revealedIds, setRevealedIds] = React.useState<Record<string, boolean>>(
    {}
  )
  const [copiedId, setCopiedId] = React.useState<string | null>(null)
  const resetTimer = React.useRef<ReturnType<typeof setTimeout> | null>(null)

  React.useEffect(() => {
    return () => {
      if (resetTimer.current !== null) {
        clearTimeout(resetTimer.current)
      }
    }
  }, [])

  const retiring = activeRetiringSecrets(ring, now)
  if (!ring?.current && retiring.length === 0) return null

  const toggleReveal = (id: string) => {
    setRevealedIds((prev) => ({ ...prev, [id]: !prev[id] }))
  }

  const handleCopy = async (id: string, value: string) => {
    const ok = await copyTextToClipboard(value)
    if (resetTimer.current !== null) {
      clearTimeout(resetTimer.current)
      resetTimer.current = null
    }
    if (ok) {
      setCopiedId(id)
      resetTimer.current = setTimeout(() => {
        setCopiedId((current) => (current === id ? null : current))
        resetTimer.current = null
      }, 2000)
    }
  }

  const currentValue = ring?.current?.value?.trim() || ""
  const currentRevealed = Boolean(
    ring?.current && currentValue && revealedIds[ring.current.id]
  )

  return (
    <div
      className="grid gap-2 rounded-md border bg-background/60 p-2.5 text-xs"
      data-testid="rotating-secret-list"
      data-secret-kind={kind}
    >
      {ring?.current && (
        <div
          className="flex flex-wrap items-center justify-between gap-2"
          data-testid="rotating-secret-current"
          data-secret-id={ring.current.id}
        >
          <div className="flex min-w-0 flex-wrap items-center gap-2">
            <code
              className={
                currentRevealed
                  ? "font-mono font-medium break-all select-all"
                  : "font-mono font-medium"
              }
              data-testid="rotating-secret-hint"
            >
              {currentRevealed ? currentValue : ring.current.hint}
            </code>
            {currentValue && (
              <button
                type="button"
                aria-label={
                  currentRevealed ? text("Hide value") : text("Show value")
                }
                aria-pressed={currentRevealed}
                data-testid="rotating-secret-toggle"
                onClick={() => toggleReveal(ring.current!.id)}
                className="inline-flex size-6 items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-muted hover:text-foreground focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"
              >
                <HugeiconsIcon
                  icon={currentRevealed ? EyeOffIcon : EyeIcon}
                  className="size-3.5"
                  aria-hidden="true"
                />
              </button>
            )}
            <Badge
              variant="secondary"
              className="bg-settled-surface text-settled"
            >
              <AdminMessage id={"Active"} />
            </Badge>
          </div>
          <div className="flex flex-wrap items-center gap-2">
            <span className="text-muted-foreground">
              <AdminMessage id={"Created "} />
              {formatDate(ring.current.created_at)}
            </span>
            {currentValue && (
              <Button
                type="button"
                size="sm"
                variant="outline"
                data-testid="rotating-secret-copy"
                onClick={() => void handleCopy(ring.current!.id, currentValue)}
              >
                {copiedId === ring.current.id ? text("Copied") : text("Copy")}
              </Button>
            )}
          </div>
        </div>
      )}
      {retiring.length > 0 && (
        <ul
          className="grid gap-1.5 border-t pt-2"
          data-testid="rotating-secret-retiring-list"
        >
          {retiring.map((entry) => {
            const isRevoking = revokingId === entry.id
            const value = entry.value?.trim() || ""
            const revealed = Boolean(value && revealedIds[entry.id])
            return (
              <li
                key={entry.id}
                className="flex flex-wrap items-center justify-between gap-2"
                data-testid="rotating-secret-retiring-item"
                data-secret-id={entry.id}
              >
                <div className="flex min-w-0 flex-wrap items-center gap-2">
                  <code
                    className={
                      revealed ? "font-mono break-all select-all" : "font-mono"
                    }
                    data-testid="rotating-secret-hint"
                  >
                    {revealed ? value : entry.hint}
                  </code>
                  {value && (
                    <button
                      type="button"
                      aria-label={
                        revealed ? text("Hide value") : text("Show value")
                      }
                      aria-pressed={revealed}
                      data-testid="rotating-secret-toggle"
                      onClick={() => toggleReveal(entry.id)}
                      className="inline-flex size-6 items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-muted hover:text-foreground focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"
                    >
                      <HugeiconsIcon
                        icon={revealed ? EyeOffIcon : EyeIcon}
                        className="size-3.5"
                        aria-hidden="true"
                      />
                    </button>
                  )}
                  <Badge variant="secondary">
                    <AdminMessage id={"Retiring"} />
                  </Badge>
                  {entry.expires_at && (
                    <span className="text-muted-foreground">
                      <AdminMessage id={"Expires "} />
                      {formatDate(entry.expires_at)}
                    </span>
                  )}
                </div>
                {(value || onRevoke) && (
                  <div className="flex flex-wrap items-center gap-2">
                    {value && (
                      <Button
                        type="button"
                        size="sm"
                        variant="outline"
                        data-testid="rotating-secret-copy"
                        onClick={() => void handleCopy(entry.id, value)}
                      >
                        {copiedId === entry.id ? text("Copied") : text("Copy")}
                      </Button>
                    )}
                    {onRevoke && (
                      <Button
                        type="button"
                        size="sm"
                        variant="outline"
                        data-testid="rotating-secret-revoke"
                        disabled={disabled || revokingId !== null}
                        onClick={() => void onRevoke(entry.id)}
                      >
                        {isRevoking ? text("Revoking…") : text("Revoke")}
                      </Button>
                    )}
                  </div>
                )}
              </li>
            )
          })}
        </ul>
      )}
    </div>
  )
}
