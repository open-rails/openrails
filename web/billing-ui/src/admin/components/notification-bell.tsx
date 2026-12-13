import { useAdminContext, useAdminServices } from "#orba/context"
import { HugeiconsIcon } from "@hugeicons/react"
import {
  Alert01Icon,
  AlertCircleIcon,
  Notification01Icon,
} from "@hugeicons/core-free-icons"
import * as React from "react"
import { useLocation, useNavigate } from "#orba/router"
import { useQuery, useQueryClient } from "@tanstack/react-query"

import { Button } from "#orba/components/ui/button"
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuTrigger,
} from "#orba/components/ui/dropdown-menu"
import type { Incident } from "#orck/wire"
import { timeAgo } from "#orba/lib/format"
import { useMerchantConfig, useMetrics } from "#orba/lib/capabilities"
import { parseIncidentTriage } from "#orba/pages/incidents/model"
import {
  humanizeIncidentText,
  incidentListSubtitle,
} from "#orba/pages/incidents/summary"

// BELL_ITEMS is how many entries the open bell lists.
const BELL_ITEMS = 10

const RAW_UUID_RE =
  /\b(?:sub|cus|pay|in|psp|inc|prd|prc|ent|grt)_[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b|\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b/gi

// bellSubtitle produces a clean, human-readable one-line summary for a
// notification bell row without raw UUIDs or internal action verbs.
export function bellSubtitle(incident: Incident): string {
  const structured = incidentListSubtitle(incident)
  const fallback = incident.subject
    ? `${incident.type} · ${incident.subject}`
    : incident.type
  if (structured && structured !== fallback) {
    return structured
  }
  const raw = humanizeIncidentText(incident.action ?? incident.fix)
  return raw
    .replace(/\bapprove\s+(Grant access|Revoke access|Refund the charge)\b/gi, "$1")
    .replace(/\s*\(\s*\)/g, "")
    .replace(RAW_UUID_RE, "")
    .replace(/\s{2,}/g, " ")
    .replace(/\s+([.,;:])/g, "$1")
    .trim()
}

export interface BellEntry {
  key: string
  kind: "single" | "group"
  incident: Incident
  count: number
  href: string
  subtitle: string
}

// buildBellEntries groups repeated incident types so a high-volume type (such
// as 100 identical "Paid without access" rows) never drowns out other open
// types like hold.controls or drift.duplicate_billing.
export function buildBellEntries(
  incidents: Incident[],
  maxItems = BELL_ITEMS
): BellEntry[] {
  const groups = new Map<string, Incident[]>()
  for (const inc of incidents) {
    const bucket = groups.get(inc.type)
    if (bucket) bucket.push(inc)
    else groups.set(inc.type, [inc])
  }
  const entries: BellEntry[] = []
  for (const [type, list] of groups) {
    if (entries.length >= maxItems) break
    const head = list[0]
    if (list.length === 1) {
      entries.push({
        key: head.id,
        kind: "single",
        incident: head,
        count: head.open_items > 1 ? head.open_items : 1,
        href: `/ops/incidents/${encodeURIComponent(head.id)}`,
        subtitle: bellSubtitle(head),
      })
    } else {
      entries.push({
        key: `group:${type}`,
        kind: "group",
        incident: head,
        count: list.length,
        href: `/ops/incidents?type=${encodeURIComponent(type)}&needs_person=1&acknowledged=0`,
        subtitle: `${list.length.toLocaleString()} open incidents · ${bellSubtitle(head)}`,
      })
    }
  }
  return entries
}

/** The incidents bell, for the host shell's top bar. */
export function BillingNotifications() {
  const { activeMerchant } = useAdminContext()
  const merchantConfig = useMerchantConfig()
  return merchantConfig ? (
    <NotificationBell key={activeMerchant.id || activeMerchant.slug} />
  ) : null
}

// The bell is the open incidents that need a person, neither acknowledged nor
// snoozed, as the server filters them. One leaves it when it closes, by an
// operator or by itself, or is acknowledged or snoozed. It is read when the
// bell opens, on return to the page and on navigation, never on a timer.
export function NotificationBell() {
  const { adminQueries, queryKeys } = useAdminServices()
  const queryClient = useQueryClient()

  const navigate = useNavigate()
  const { pathname } = useLocation()
  const [open, setOpen] = React.useState(false)
  const merchantConfig = useMerchantConfig()
  const metrics = useMetrics()
  const { data, isPending: loading } = useQuery(
    adminQueries.notifications(merchantConfig)
  )
  const { data: triageResult } = useQuery({
    ...adminQueries.incidentTriage(),
    enabled: merchantConfig && metrics,
  })
  const triage = React.useMemo(
    () => parseIncidentTriage(triageResult),
    [triageResult]
  )
  const incidents = React.useMemo(() => data?.data ?? [], [data?.data])
  const count = incidents.length
  const more = Boolean(data?.next_cursor)
  const totalCount =
    more && triage && triage.needsPerson > count ? triage.needsPerson : count
  const showPlus = more && !(triage && triage.needsPerson > count)
  const reread = React.useCallback(() => {
    void queryClient.invalidateQueries({
      queryKey: queryKeys.notifications(),
    })
    void queryClient.invalidateQueries({
      queryKey: [...queryKeys.ops(), "incidents", "triage"],
    })
  }, [queryClient, queryKeys])
  const rereadRef = React.useRef(reread)
  React.useEffect(() => {
    rereadRef.current = reread
  }, [reread])
  // The page it mounted on read it already. Defer navigation refreshes briefly
  // so the target page's own requests win the initial paint/network slot and
  // rapid multi-click navigation coalesces into one background refresh.
  const read = React.useRef(pathname)
  React.useEffect(() => {
    if (read.current === pathname) return
    const timer = window.setTimeout(() => {
      read.current = pathname
      rereadRef.current()
    }, 150)
    return () => window.clearTimeout(timer)
  }, [pathname])
  const entries = React.useMemo(
    () => buildBellEntries(incidents, BELL_ITEMS),
    [incidents]
  )
  if (!merchantConfig) return null

  const onEntryClick = (entry: BellEntry) => {
    setOpen(false)
    navigate(entry.href)
  }

  return (
    <DropdownMenu
      open={open}
      onOpenChange={(next) => {
        if (next) reread()
        setOpen(next)
      }}
    >
      <DropdownMenuTrigger
        render={
          <Button
            variant="ghost"
            size="icon"
            aria-label="Notifications"
            className="relative"
          >
            <HugeiconsIcon icon={Notification01Icon} className="size-4" />
            {totalCount > 0 && (
              <span className="absolute -top-0.5 -right-0.5 flex h-4 min-w-4 items-center justify-center rounded-full bg-destructive px-1 text-[10px] font-medium text-white">
                {totalCount > 9 || showPlus ? "9+" : totalCount}
              </span>
            )}
          </Button>
        }
      />
      <DropdownMenuContent align="end" className="w-80 p-0 sm:w-96">
        <div className="flex items-center justify-between border-b px-3 py-2">
          <span className="text-sm font-medium">Needs attention</span>
          {(totalCount > entries.length || more) && (
            <Button
              variant="ghost"
              size="sm"
              className="h-6 px-2 text-xs"
              onClick={() => {
                setOpen(false)
                navigate("/ops/incidents?needs_person=1&acknowledged=0")
              }}
            >
              View all {totalCount.toLocaleString()}
              {showPlus ? "+" : ""}
            </Button>
          )}
        </div>
        <div className="max-h-96 overflow-y-auto">
          {loading ? (
            <p className="px-3 py-6 text-center text-sm text-muted-foreground">
              Loading…
            </p>
          ) : entries.length === 0 ? (
            <div className="flex flex-col items-center gap-1 px-3 py-8 text-center">
              <HugeiconsIcon
                icon={Notification01Icon}
                className="size-5 text-muted-foreground"
              />
              <p className="text-sm text-muted-foreground">
                You're all caught up.
              </p>
            </div>
          ) : (
            entries.map((entry) => {
              const f = entry.incident
              return (
                <button
                  key={entry.key}
                  type="button"
                  onClick={() => onEntryClick(entry)}
                  className="flex w-full items-start gap-2 border-b px-3 py-2 text-left last:border-b-0 hover:bg-muted/50"
                >
                  <span className="mt-0.5 shrink-0">
                    {f.severity === "critical" || f.severity === "high" ? (
                      <HugeiconsIcon
                        icon={AlertCircleIcon}
                        className="text-failed size-4"
                      />
                    ) : (
                      <HugeiconsIcon
                        icon={Alert01Icon}
                        className="text-held size-4"
                      />
                    )}
                  </span>
                  <span className="min-w-0 flex-1">
                    <span className="flex items-center justify-between gap-2">
                      <span className="truncate text-sm font-medium">
                        {f.label}
                        {entry.count > 1
                          ? ` (${entry.count.toLocaleString()})`
                          : ""}
                      </span>
                      <span className="shrink-0 text-[11px] text-muted-foreground">
                        {timeAgo(f.opened_at)}
                      </span>
                    </span>
                    <span className="mt-0.5 line-clamp-2 block text-xs text-muted-foreground">
                      {entry.subtitle}
                    </span>
                  </span>
                </button>
              )
            })
          )}
        </div>
      </DropdownMenuContent>
    </DropdownMenu>
  )
}
