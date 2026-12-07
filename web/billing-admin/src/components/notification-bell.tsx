import { AdminMessage, useAdminUI } from "#orba/ui-context"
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
import type { Incident } from "@openrails/billing-ui/wire"
import { timeAgo } from "#orba/lib/format"
import { useMerchantConfig } from "#orba/lib/capabilities"

// BELL_ITEMS is how many incidents the open bell lists.
const BELL_ITEMS = 10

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
  const { text: adminText } = useAdminUI()

  const { adminQueries, queryKeys } = useAdminServices()
  const queryClient = useQueryClient()

  const navigate = useNavigate()
  const { pathname } = useLocation()
  const [open, setOpen] = React.useState(false)
  const merchantConfig = useMerchantConfig()
  const { data, isPending: loading } = useQuery(
    adminQueries.notifications(merchantConfig)
  )
  const incidents = data?.data ?? []
  const count = incidents.length
  const more = Boolean(data?.next_cursor)
  const reread = React.useCallback(
    () =>
      void queryClient.invalidateQueries({
        queryKey: queryKeys.notifications(),
      }),
    [queryClient, queryKeys]
  )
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
  const items = incidents.slice(0, BELL_ITEMS)
  if (!merchantConfig) return null

  const onItemClick = (f: Incident) => {
    setOpen(false)
    navigate(`/ops/incidents/${encodeURIComponent(f.id)}`)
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
            aria-label={adminText("Notifications")}
            className="relative"
          >
            <HugeiconsIcon icon={Notification01Icon} className="size-4" />
            {count > 0 && (
              <span className="absolute -top-0.5 -right-0.5 flex h-4 min-w-4 items-center justify-center rounded-full bg-destructive px-1 text-[10px] font-medium text-white">
                {count > 9 || more ? "9+" : count}
              </span>
            )}
          </Button>
        }
      />
      <DropdownMenuContent align="end" className="w-80 p-0 sm:w-96">
        <div className="flex items-center justify-between border-b px-3 py-2">
          <span className="text-sm font-medium">
            <AdminMessage id={"Needs attention"} />
          </span>
          {(count > items.length || more) && (
            <Button
              variant="ghost"
              size="sm"
              className="h-6 px-2 text-xs"
              onClick={() => {
                setOpen(false)
                navigate("/ops/incidents?needs_person=1&acknowledged=0")
              }}
            >
              <AdminMessage id={"View all "} />
              {count}
              {more ? "+" : ""}
            </Button>
          )}
        </div>
        <div className="max-h-96 overflow-y-auto">
          {loading ? (
            <p className="px-3 py-6 text-center text-sm text-muted-foreground">
              <AdminMessage id={"Loading…"} />
            </p>
          ) : items.length === 0 ? (
            <div className="flex flex-col items-center gap-1 px-3 py-8 text-center">
              <HugeiconsIcon
                icon={Notification01Icon}
                className="size-5 text-muted-foreground"
              />
              <p className="text-sm text-muted-foreground">
                <AdminMessage id={"You're all caught up."} />
              </p>
            </div>
          ) : (
            items.map((f) => (
              <button
                key={f.id}
                type="button"
                onClick={() => onItemClick(f)}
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
                      {f.open_items > 1 ? ` (${f.open_items})` : ""}
                    </span>
                    <span className="shrink-0 text-[11px] text-muted-foreground">
                      {timeAgo(f.opened_at)}
                    </span>
                  </span>
                  <span className="mt-0.5 line-clamp-2 block text-xs text-muted-foreground">
                    {f.action ?? f.fix}
                  </span>
                </span>
              </button>
            ))
          )}
        </div>
      </DropdownMenuContent>
    </DropdownMenu>
  )
}
