import * as React from "react"
import { AdminMessage, useAdminUI } from "#orck/admin/ui-context"
import type { PSPKnownThrough } from "#orck/admin/lib/api/metrics"
import { formatNativeAmount } from "#orck/admin/lib/format"
import { cn } from "#orck/admin/lib/utils"
import { Button } from "#orck/admin/components/ui/button"
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuTrigger,
} from "#orck/admin/components/ui/dropdown-menu"

// What a stale PSP's cause means, and what fixes it.
const CAUSES: Record<string, { what: string; fix: string }> = {
  imported: {
    what: "imported, not connected",
    fix: "Connect it to bring the data up to date.",
  },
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
    (f) => f.has_data && (!f.current || f.cause === "webhooks_silent")
  )
  if (shown.length === 0) return null
  const worst = shown.some((f) => f.severity === "critical")
    ? "critical"
    : shown.some((f) => f.severity === "warning")
      ? "warning"
      : "info"
  return (
    <DropdownMenu>
      <DropdownMenuTrigger
        render={
          <Button
            size="sm"
            variant="outline"
            className={cn("max-w-[320px] truncate", TONES[worst])}
            data-freshness-note
            data-severity={worst}
          >
            <AdminMessage id={"Out of date: "} />
            {shown.map((f) => f.key).join(", ")}
          </Button>
        }
      />
      <DropdownMenuContent align="end" className="w-[420px] p-2">
        <div className="flex flex-col gap-2">
          {shown.map((f) => {
            const cause = CAUSES[f.cause] ?? { what: f.cause, fix: "" }
            const since =
              f.failing_since &&
              (f.cause === "credentials_refused" || f.cause === "unreachable")
                ? `${text(" since ")}${day(f.failing_since)}`
                : ""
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
                <span className="font-medium">
                  {f.key} ({f.rail.toUpperCase()})
                </span>
                {f.current ? (
                  ": "
                ) : f.known_through ? (
                  <>
                    <AdminMessage id={": data through "} />
                    {day(f.known_through)}
                    {f.source === "import_records" ? (
                      <AdminMessage id={" (latest imported record)"} />
                    ) : null}
                    , {daysOld(f.known_through, now)}
                    <AdminMessage id={" days old; "} />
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
              </div>
            )
          })}
        </div>
      </DropdownMenuContent>
    </DropdownMenu>
  )
}
