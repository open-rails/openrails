import type { ReactNode } from "react"
import { AdminMessage } from "#orck/admin/ui-context"
import { Skeleton } from "#orck/admin/components/ui/skeleton"

// Auto-fit rows, so a few placeholders spread over the row rather than
// leaving empty tracks.
const TILE_FLOW =
  "grid grid-cols-[repeat(auto-fit,minmax(min(100%,10rem),1fr))] gap-3"
const CHART_FLOW =
  "grid grid-cols-[repeat(auto-fit,minmax(min(100%,22rem),1fr))] gap-3"

/** The overview before its board is known: tiles, then charts. */
export function DashboardSkeleton({ before }: { before?: ReactNode }) {
  return (
    <div className="flex flex-col gap-4" data-skeleton="dashboard">
      {before ?? (
        <div className="flex flex-wrap items-center justify-between gap-3">
          <h1 className="text-2xl font-semibold tracking-tight">
            <AdminMessage id={"Dashboard"} />
          </h1>
          <Skeleton className="h-8 w-64" />
        </div>
      )}
      <div className={TILE_FLOW}>
        {Array.from({ length: 4 }, (_, i) => (
          <Skeleton key={i} className="h-[164px]" />
        ))}
      </div>
      <div className={CHART_FLOW}>
        <Skeleton className="h-64" />
        <Skeleton className="h-64" />
      </div>
    </div>
  )
}

/** Any other page before it loads: its title and rows. */
export function PageSkeleton({ path }: { path: string }) {
  if (path === "/") return <DashboardSkeleton />
  return (
    <div className="flex flex-col gap-4" data-skeleton="page">
      <Skeleton className="h-8 w-48" />
      {Array.from({ length: 6 }, (_, i) => (
        <Skeleton key={i} className="h-10" />
      ))}
    </div>
  )
}
