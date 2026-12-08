import * as React from "react"
import { HugeiconsIcon } from "@hugeicons/react"
import { Alert01Icon, AlertCircleIcon } from "@hugeicons/core-free-icons"
import { AdminMessage, useAdminUI } from "#orba/ui-context"
import { Link } from "#orba/router"
import type { PSPKnownThrough } from "#orba/lib/api/metrics"
import { formatNativeAmount } from "#orba/lib/format"
import { cn } from "#orba/lib/utils"
import { Button } from "#orba/components/ui/button"
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuTrigger,
} from "#orba/components/ui/dropdown-menu"

const PSP_SETTINGS_CAUSES = new Set([
  "not_configured",
  "credentials_refused",
  "webhooks_silent",
  "no_recent_updates",
])

// What a stale PSP's cause means, and what fixes it.
const CAUSES: Record<string, { what: string; fix: string }> = {
  not_configured: { what: "no credentials", fix: "Add its credentials." },
  credentials_refused: {
    what: "the provider refuses its credentials",
    fix: "Update its credentials.",
  },
  unreachable: {
    what: "the provider is not answering",
    fix: "Catch-up is automatic once it answers.",
  },
  catching_up: { what: "reading the gap now", fix: "" },
  webhooks_silent: {
    what: "webhooks silent while reads succeed",
    fix: "Register its webhook endpoint again.",
  },
  no_recent_updates: {
    what: "no successful updates in over 24 hours",
    fix: "Check its credentials and webhook delivery.",
  },
}

const TONES: Record<string, string> = {
  critical: "border-destructive/50 bg-destructive/5",
  warning: "border-amber-500/50 bg-amber-500/5",
  info: "border-border bg-muted/40",
}

const day = (iso: string) =>
  new Date(iso).toLocaleDateString(undefined, {
    month: "short",
    day: "numeric",
    year: "numeric",
  })

const daysOld = (iso: string, now: number) =>
  Math.max(0, Math.floor((now - Date.parse(iso)) / 86_400_000))

// FreshnessNote sits beside the range picker: it names each PSP whose data
// is behind or missing and, opened, what is known of each and since when,
// why, the fix and what awaits it. Every widget shows any range; what a PSP
// has not told is drawn as missing and a figure is its last known value.
export function FreshnessNote({ freshness }: { freshness: PSPKnownThrough[] }) {
  const { text } = useAdminUI()
  const [now] = React.useState(() => Date.now())
  const shown = freshness.filter(
    (f) =>
      f.has_data &&
      (!f.current ||
        f.cause === "webhooks_silent" ||
        f.cause === "no_recent_updates")
  )
  if (shown.length === 0) return null
  const worst = shown.some((f) => f.severity === "critical")
    ? "critical"
    : shown.some((f) => f.severity === "warning")
      ? "warning"
      : "info"
  const triggerIcon = worst === "warning" ? Alert01Icon : AlertCircleIcon
  const iconTone =
    worst === "critical"
      ? "text-destructive"
      : worst === "warning"
        ? "text-amber-600 dark:text-amber-400"
        : "text-muted-foreground"
  return (
    <DropdownMenu>
      <DropdownMenuTrigger
        render={
          <Button
            size="sm"
            variant="outline"
            className={cn("max-w-[320px] gap-1.5", TONES[worst])}
            data-freshness-note
            data-severity={worst}
          >
            <HugeiconsIcon
              icon={triggerIcon}
              className={cn("size-3.5 shrink-0", iconTone)}
              aria-hidden="true"
            />
            <span className="truncate">
              <AdminMessage id={"Out of date: "} />
              {shown.map((f) => f.key).join(", ")}
            </span>
          </Button>
        }
      />
      <DropdownMenuContent
        align="start"
        className="w-[420px] max-w-[calc(100vw-2rem)] p-2"
      >
        <div className="flex flex-col gap-2">
          {shown.map((f) => {
            const cause = CAUSES[f.cause] ?? { what: f.cause, fix: "" }
            const since =
              f.failing_since &&
              (f.cause === "credentials_refused" || f.cause === "unreachable")
                ? `${text(" since ")}${day(f.failing_since)}`
                : ""
            const age = f.known_through ? daysOld(f.known_through, now) : null
            const label =
              f.key.toLowerCase() === f.rail.toLowerCase()
                ? f.key
                : `${f.key} (${f.rail.toUpperCase()})`
            return (
              <div
                key={f.psp_id}
                className={cn(
                  "rounded-md border px-3 py-2 text-sm",
                  TONES[f.severity] ?? TONES.info
                )}
                data-psp={f.key}
                data-severity={f.severity}
              >
                <span className="font-medium">{label}</span>
                {f.current && f.cause !== "no_recent_updates" ? (
                  ": "
                ) : f.known_through && age !== null ? (
                  <>
                    <AdminMessage id={": data through "} />
                    {day(f.known_through)}, {age}
                    <AdminMessage
                      id={age === 1 ? " day old; " : " days old; "}
                    />
                  </>
                ) : (
                  <AdminMessage id={": data through an unknown date; "} />
                )}
                {text(cause.what)}
                {since}. {cause.fix ? text(cause.fix) : null}
                {f.awaiting.map((a) => (
                  <div key={a.currency} className="text-muted-foreground">
                    {a.subscriptions}
                    <AdminMessage id={" subscriptions, "} />
                    {formatNativeAmount(a.mrr, a.currency)}
                    <AdminMessage id={" MRR awaiting "} />
                    {f.key}
                  </div>
                ))}
                {PSP_SETTINGS_CAUSES.has(f.cause) ? (
                  <div className="mt-1">
                    <Link
                      to="/settings/psps"
                      className="text-xs text-muted-foreground underline underline-offset-2 hover:text-foreground"
                    >
                      <AdminMessage id={"Settings › Payment providers"} />
                    </Link>
                  </div>
                ) : null}
              </div>
            )
          })}
        </div>
      </DropdownMenuContent>
    </DropdownMenu>
  )
}
