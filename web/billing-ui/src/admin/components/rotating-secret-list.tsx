import * as React from "react"

import type { SecretEntry, SecretRing } from "#orck/wire"

import { Badge } from "#orba/components/ui/badge"
import { Button } from "#orba/components/ui/button"
import { formatDate } from "#orba/lib/format"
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
  const retiring = activeRetiringSecrets(ring, now)
  if (!ring?.current && retiring.length === 0) return null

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
          <div className="flex flex-wrap items-center gap-2">
            <code
              className="font-mono font-medium"
              data-testid="rotating-secret-hint"
            >
              {ring.current.hint}
            </code>
            <Badge
              variant="secondary"
              className="bg-settled-surface text-settled"
            >
              <AdminMessage id={"Active"} />
            </Badge>
          </div>
          <span className="text-muted-foreground">
            <AdminMessage id={"Created "} />
            {formatDate(ring.current.created_at)}
          </span>
        </div>
      )}
      {retiring.length > 0 && (
        <ul
          className="grid gap-1.5 border-t pt-2"
          data-testid="rotating-secret-retiring-list"
        >
          {retiring.map((entry) => {
            const isRevoking = revokingId === entry.id
            return (
              <li
                key={entry.id}
                className="flex flex-wrap items-center justify-between gap-2"
                data-testid="rotating-secret-retiring-item"
                data-secret-id={entry.id}
              >
                <div className="flex flex-wrap items-center gap-2">
                  <code
                    className="font-mono"
                    data-testid="rotating-secret-hint"
                  >
                    {entry.hint}
                  </code>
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
              </li>
            )
          })}
        </ul>
      )}
    </div>
  )
}
