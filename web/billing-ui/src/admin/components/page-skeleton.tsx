import type { ReactNode } from "react"
import { AdminMessage } from "#orck/admin/ui-context"
import { Skeleton } from "#orck/admin/components/ui/skeleton"
import {
  Sidebar,
  SidebarContent,
  SidebarGroup,
  SidebarHeader,
  SidebarInset,
  SidebarMenu,
  SidebarMenuItem,
  SidebarProvider,
} from "#orck/admin/components/ui/sidebar"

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

const MENU = ["70%", "55%", "65%", "50%", "60%", "45%"]

/**
 * The layout's frame before the caller's access is known: the sidebar, the
 * header and the page's skeleton.
 */
export function FrameSkeleton({ path }: { path: string }) {
  return (
    <SidebarProvider
      defaultOpen={window.matchMedia?.("(min-width: 64rem)").matches ?? true}
      aria-busy="true"
    >
      <Sidebar variant="inset" collapsible="icon">
        <SidebarHeader>
          <div className="flex h-12 items-center gap-2 p-2">
            <Skeleton className="size-8 shrink-0 rounded-lg" />
            <Skeleton className="h-4 flex-1" />
          </div>
        </SidebarHeader>
        <SidebarContent>
          <SidebarGroup>
            <SidebarMenu>
              {MENU.map((width, i) => (
                <SidebarMenuItem key={i}>
                  <div className="flex h-8 items-center gap-2 px-2">
                    <Skeleton className="size-4 shrink-0" />
                    <Skeleton className="h-4" style={{ width }} />
                  </div>
                </SidebarMenuItem>
              ))}
            </SidebarMenu>
          </SidebarGroup>
        </SidebarContent>
      </Sidebar>
      <SidebarInset className="min-w-0">
        <header className="flex h-14 shrink-0 items-center gap-2 border-b px-4">
          <Skeleton className="h-4 w-24" />
        </header>
        <main className="flex min-w-0 flex-1 flex-col p-4 md:p-8">
          <div className="@container/page mx-auto w-full max-w-7xl min-w-0">
            <PageSkeleton path={path} />
          </div>
        </main>
      </SidebarInset>
    </SidebarProvider>
  )
}
