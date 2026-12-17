import { useAdminUI } from "#orba/ui-context"
import { useAdminServices } from "#orba/context"
// The merchant's dashboard: a per-merchant widget grid over the metrics API
// on react-grid-layout v2 — drag, resize, add, edit, remove; the layout
// persists via PUT (debounced) once its viewer changes it, never on the
// grid's own compaction. With no saved row it is the health overview
// built for the merchant's profile. The page's range, currency,
// comparison and products apply to every widget.
import type { AdminAccess } from "#orck/wire"
import { useAccess, useDashboardLayout } from "#orba/lib/capabilities"
import * as React from "react"
import { Link, Navigate } from "#orba/router"
import { GridLayout, type Layout } from "react-grid-layout"
import {
  keepPreviousData,
  useMutation,
  useQuery,
  useQueryClient,
} from "@tanstack/react-query"

import "react-grid-layout/css/styles.css"

import { useConfirm } from "#orba/lib/confirm"
import { errorText } from "#orba/lib/error-text"
import { Button } from "#orba/components/ui/button"
import { DashboardSkeleton } from "#orba/components/page-skeleton"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "#orba/components/ui/select"
import type { Compare, MetricsPage, Widget } from "#orba/lib/api/metrics"

import { deepLinkFor } from "./lib"
import {
  metricsRange,
  resolvedDates,
  splitDashboardSections,
} from "./range"
import { DataCompletenessBanner } from "./data-completeness-banner"
import {
  ForecastComparePicker,
  ForecastHorizonPicker,
} from "./forecast-horizon-picker"
import { FreshnessNote } from "./freshness-note"
import { ProductPicker } from "./product-picker"
import { pickedEntries, widgetMatchesProducts } from "./products"
import { PSPPicker, type PSPChoice } from "./psp-picker"
import { RangePicker } from "./range-picker"
import { useRegistry, type Registry } from "./registry"
import { applyTileToggle, tileToggleSpec } from "./tile-toggle"
import { useDashboardView } from "./use-range"
import { WidgetEditor, type WidgetDraft } from "./widget-editor"
import { displayWidgetTitle, isTile, WidgetTile } from "./widget-tile"
import { PaymentHealthAlert } from "./payment-health-alert"
import { PaymentSetup } from "./payment-setup"

const COLS = 12
const ROW_HEIGHT = 56

const useIsomorphicLayoutEffect =
  typeof window === "undefined" ? React.useEffect : React.useLayoutEffect

// useMeasuredWidth tracks the live content width of the grid container;
// measuring synchronously in useLayoutEffect before paint eliminates the
// blank initial frame, and ResizeObserver rescales on subsequent resizes.
function useMeasuredWidth() {
  // Callback ref: the grid container mounts after loading returns early, so
  // a one-shot ref effect would observe null and never re-attach.
  const [el, setEl] = React.useState<HTMLDivElement | null>(null)
  const [width, setWidth] = React.useState(0)
  useIsomorphicLayoutEffect(() => {
    if (!el) return
    const measured = Math.round(el.getBoundingClientRect().width)
    if (measured > 0) setWidth((prev) => (prev === measured ? prev : measured))
    const observer = new ResizeObserver((entries) => {
      const next = Math.round(entries[0].contentRect.width)
      setWidth((prev) => (prev === next ? prev : next))
    })
    observer.observe(el)
    return () => observer.disconnect()
  }, [el])
  return { containerRef: setEl, width, mounted: width > 0, el }
}

// A tile's label is uppercase 12px medium text at 0.05em tracking, clamped
// to two lines; it needs its best two-line break (the split whose longer
// line is shortest), its info icon beside it, any unit toggle and inline
// toolbar controls, and the tile's 16px padding on each side. The saved grid
// is kept wherever every tile has that room; narrower, the dashboard reflows
// instead of cutting labels.
const TILE_PADDING = 32 + 20
const MARGIN = 12
let measuring: CanvasRenderingContext2D | null | undefined
function labelRoom(
  widgets: Widget[],
  font: string,
  editable: boolean,
  registry: Registry,
  offered?: { id: string }[]
): number {
  measuring ??= document.createElement("canvas").getContext("2d")
  const context = measuring
  if (!context) return 0
  const line = (words: string[]) => {
    const text = words.join(" ")
    return context.measureText(text).width + text.length * 0.6
  }
  const bestBreak = (title: string) => {
    const words = title.toUpperCase().split(/\s+/).filter(Boolean)
    let best = line(words)
    for (let i = 1; i < words.length; i++)
      best = Math.min(
        best,
        Math.max(line(words.slice(0, i)), line(words.slice(i)))
      )
    return best
  }
  let widest = 0
  for (const widget of widgets) {
    if (!isTile(widget)) continue
    const spec = tileToggleSpec(widget, registry)
    context.font = `500 12px ${font}`
    let best = bestBreak(displayWidgetTitle(widget, offered))
    let toggle = 0
    if (spec) {
      // Its count title, and the toggle: two padded buttons in a bordered
      // group, then the header's gap (the toolbar's own term counts it when
      // the toolbar shows).
      best = Math.max(
        best,
        bestBreak(displayWidgetTitle(applyTileToggle(widget, "count"), offered))
      )
      context.font = `500 11px ${font}`
      toggle =
        context.measureText(spec.moneyLabel).width +
        context.measureText(spec.countLabel).width +
        2 * 12 +
        6 +
        4
    }
    const hasLink = deepLinkFor(widget.query, widget.viz) !== null
    const icons = (editable ? 2 : 0) + (hasLink ? 1 : 0)
    const toolbar = icons > 0 ? icons * 24 + (icons - 1) * 2 + 4 : 0
    const gap = toggle && !toolbar ? 4 : 0
    widest = Math.max(widest, best + TILE_PADDING + toggle + toolbar + gap)
  }
  return Math.ceil(widest)
}

type Kind = "tile" | "chart" | "heading"
const kindOf = (widget: Widget): Kind =>
  widget.viz === "heading" ? "heading" : isTile(widget) ? "tile" : "chart"

// narrowest is the width react-grid-layout gives the narrowest widget of a
// kind in the saved layout at this container width.
function narrowest(widgets: Widget[], width: number, kind: Kind): number {
  const column = (width - MARGIN * (COLS - 1) - MARGIN * 2) / COLS
  let least = Infinity
  for (const widget of widgets)
    if (kindOf(widget) === kind)
      least = Math.min(
        least,
        column * widget.grid.w + MARGIN * (widget.grid.w - 1)
      )
  return least
}

// runs splits the reflowed order into consecutive runs of one kind, so each
// run gets its own columns while the saved order is kept.
function runs(widgets: Widget[]): { kind: Kind; widgets: Widget[] }[] {
  const out: { kind: Kind; widgets: Widget[] }[] = []
  for (const widget of widgets) {
    const kind = kindOf(widget)
    const last = out.at(-1)
    if (last && last.kind === kind && kind !== "heading")
      last.widgets.push(widget)
    else out.push({ kind, widgets: [widget] })
  }
  return out
}

// Reflowed columns come from the content, not from device sizes: a tile
// needs 10rem (its widest label with room for a four-digit amount), a chart
// 22rem to keep its axis labels readable. Of the columns that fit, the row
// count is kept and the widgets are spread evenly over it, so twelve tiles
// that fit five across sit four, four and four rather than five, five and
// two.
const TILE_MIN = 160
const CHART_MIN = 352
function balancedColumns(count: number, width: number, min: number) {
  const fit = Math.max(1, Math.floor((width + MARGIN) / (min + MARGIN)))
  return Math.ceil(count / Math.ceil(count / fit))
}
// A reflowed widget's height: a kpi or forecast has room for its figure,
// partial-bound note, delta, and sparkline without vertical clipping.
function reflowHeight(widget: Widget, collapsed = false): string {
  if (collapsed) return "h-14"
  if (widget.viz === "heading") return "h-9"
  if (widget.viz === "kpi" || widget.viz === "forecast") return "min-h-[184px]"
  if (widget.viz === "cohort") return "h-auto min-h-[340px]"
  return widget.viz === "stat" ? "h-[124px]" : "h-64"
}

// stackedWidgets orders widgets by their grid position (top-left first) for
// the single-column mobile flow.
function stackedWidgets<T extends { id: string }>(
  widgets: T[],
  layout: Layout
): T[] {
  const pos = new Map(layout.map((l) => [l.i, l.y * 1000 + l.x]))
  return [...widgets].sort(
    (a, b) => (pos.get(a.id) ?? 0) - (pos.get(b.id) ?? 0)
  )
}

// compactLayout packs filtered widgets row-by-row into COLS columns without
// horizontal gaps while keeping section headings on their own full-width rows
// and separating rows of different heights (e.g., tiles vs charts).
function compactLayout(widgets: Widget[], collapsedIds?: Set<string>): Layout {
  const ordered = [...widgets].sort(
    (a, b) => a.grid.y - b.grid.y || a.grid.x - b.grid.x
  )
  const items: Layout[number][] = []
  let x = 0
  let y = 0
  let rowH = 0
  for (const w of ordered) {
    const collapsed = !!collapsedIds?.has(w.id)
    const width = Math.max(1, Math.min(w.grid.w, COLS))
    const height = collapsed ? 1 : w.grid.h
    if (w.viz === "heading") {
      if (x > 0) {
        y += rowH
        x = 0
        rowH = 0
      }
      items.push({
        i: w.id,
        x: 0,
        y,
        w: COLS,
        h: height,
        minW: COLS,
        minH: 1,
      })
      y += height
      continue
    }
    if (x > 0 && (x + width > COLS || (rowH > 0 && height !== rowH))) {
      y += rowH
      x = 0
      rowH = 0
    }
    items.push({
      i: w.id,
      x,
      y,
      w: width,
      h: height,
      minW: 2,
      minH: collapsed ? 1 : 2,
    })
    x += width
    rowH = Math.max(rowH, height)
  }
  return items
}

// normalizeSectionLayout maps a section's widgets into a 0-based grid layout:
// compacting when filtered, else rebasing y from the section's top row so each
// section starts flush at y=0 (and collapsing any empty full-width matrix rows
// so subsequent sections slide up cleanly without leaving a blank gap).
export function normalizeSectionLayout(
  widgets: Widget[],
  filtered: boolean,
  collapsedIds?: Set<string>
): Layout {
  if (filtered) return compactLayout(widgets, collapsedIds)
  if (widgets.length === 0) return []
  const minY = widgets.reduce((min, w) => Math.min(min, w.grid.y), Infinity)
  const offset = Number.isFinite(minY) ? minY : 0
  const collapsedFull = collapsedIds?.size
    ? widgets
        .filter((w) => collapsedIds.has(w.id) && w.grid.w === COLS && w.grid.h > 1)
        .map((w) => ({
          bottom: w.grid.y - offset + w.grid.h,
          saved: w.grid.h - 1,
        }))
    : []
  return widgets.map((w) => {
    const relY = Math.max(0, w.grid.y - offset)
    const shift = collapsedFull.reduce(
      (sum, c) => (relY >= c.bottom ? sum + c.saved : sum),
      0
    )
    const collapsed = !!collapsedIds?.has(w.id)
    return {
      i: w.id,
      x: w.grid.x,
      y: Math.max(0, relY - shift),
      w: w.grid.w,
      h: collapsed ? 1 : w.grid.h,
      minW: w.viz === "heading" ? COLS : 2,
      minH: w.viz === "heading" || collapsed ? 1 : 2,
    }
  })
}

// mergeSectionLayout applies a drag or resize from the leading, forecast, or
// trailing historical grid back into the full widget list, keeping each band
// anchored cleanly in order without overlapping coordinates.
export function mergeSectionLayout(
  widgets: Widget[],
  section: "leading" | "historical" | "forecast",
  layout: Layout
): Widget[] | null {
  const byId = new Map(layout.map((l) => [l.i, l]))
  const { leading, forecast, forecastHeading, trailing } =
    splitDashboardSections(widgets)

  const leadingBaseY =
    leading.length > 0
      ? leading.reduce((min, w) => Math.min(min, w.grid.y), Infinity)
      : 0
  const leadingUpdated = leading.map((w) => {
    if (section === "leading") {
      const l = byId.get(w.id)
      return l
        ? { ...w, grid: { x: l.x, y: l.y, w: l.w, h: l.h } }
        : w
    }
    const relY = Math.max(0, w.grid.y - leadingBaseY)
    return { ...w, grid: { ...w.grid, y: relY } }
  })
  const leadingBottom =
    leadingUpdated.length > 0
      ? leadingUpdated.reduce((y, w) => Math.max(y, w.grid.y + w.grid.h), 0)
      : 0

  const headingHeight = forecastHeading
    ? Math.max(1, forecastHeading.grid.h)
    : 0
  const forecastBaseY =
    forecast.length > 0
      ? forecast.reduce((min, w) => Math.min(min, w.grid.y), Infinity)
      : 0
  const forecastUpdated = forecast.map((w) => {
    if (section === "forecast") {
      const l = byId.get(w.id)
      return l
        ? {
            ...w,
            grid: {
              x: l.x,
              y: leadingBottom + headingHeight + l.y,
              w: l.w,
              h: l.h,
            },
          }
        : w
    }
    const relY = Math.max(0, w.grid.y - forecastBaseY)
    return {
      ...w,
      grid: { ...w.grid, y: leadingBottom + headingHeight + relY },
    }
  })
  const forecastBottom =
    forecastUpdated.length > 0
      ? forecastUpdated.reduce((y, w) => Math.max(y, w.grid.y + w.grid.h), 0)
      : leadingBottom + headingHeight
  const trailingBaseY =
    trailing.length > 0
      ? trailing.reduce((min, w) => Math.min(min, w.grid.y), Infinity)
      : 0

  const nextById = new Map<string, Widget>()
  for (const w of leadingUpdated) nextById.set(w.id, w)
  if (forecastHeading) {
    nextById.set(forecastHeading.id, {
      ...forecastHeading,
      grid: { x: 0, y: leadingBottom, w: COLS, h: headingHeight },
    })
  }
  for (const w of forecastUpdated) nextById.set(w.id, w)
  for (const w of trailing) {
    if (section === "historical") {
      const l = byId.get(w.id)
      nextById.set(
        w.id,
        l
          ? {
              ...w,
              grid: { x: l.x, y: forecastBottom + l.y, w: l.w, h: l.h },
            }
          : w
      )
    } else {
      const relY = Math.max(0, w.grid.y - trailingBaseY)
      nextById.set(w.id, {
        ...w,
        grid: { ...w.grid, y: forecastBottom + relY },
      })
    }
  }

  let changed = false
  const next = widgets.map((w) => {
    const updated = nextById.get(w.id) ?? w
    if (
      updated.grid.x !== w.grid.x ||
      updated.grid.y !== w.grid.y ||
      updated.grid.w !== w.grid.w ||
      updated.grid.h !== w.grid.h
    ) {
      changed = true
    }
    return updated
  })
  return changed ? next : null
}

// DashboardPage is the console's home: the metrics dashboard for a caller
// holding Metrics, else their first area.
export function DashboardPage() {
  const access = useAccess()
  if (!access) return null
  if (!access.metrics) return <Navigate to={firstArea(access)} replace />
  return <MetricsDashboard />
}

// firstArea is where a caller without metrics starts.
export function firstArea(access: AdminAccess): string {
  if (access.admin === "read" || access.admin === "update") return "/customers"
  if (access.catalog === "read" || access.catalog === "update")
    return "/catalog"
  if (access.pending_actions === "read" || access.pending_actions === "update")
    return "/ops/pending-actions"
  // Callers holding merchant_config or host-only settingsTabs land on Settings.
  return "/settings"
}

// usePage is the page as the server settles it, read in the same batch as
// its widgets once they are on it: its range's dates, the currencies with
// activity there (cash, MRR, usage, credits sold, or credit held in a
// merchant's own unit), the most cash first, the one shown (the one picked
// if it has activity, else the first), the products it offers and each
// PSP's known-through. The note beside the range and the PSP pickers take
// them from it, so they say what the figures shown knew, and nothing polls
// them. The products are the merchant's whatever the range: a new range
// keeps them while it settles.
function usePage(page: MetricsPage, enabled: boolean) {
  const { adminQueries } = useAdminServices()
  const { data: last, isPlaceholderData } = useQuery({
    ...adminQueries.metricsPage(page, enabled),
    placeholderData: keepPreviousData,
  })
  const data = isPlaceholderData ? undefined : last
  // Keyed on the range, not the read: a read that moves only a PSP's
  // known-through hands every widget the same dates.
  const from = data?.range?.from
  const to = data?.range?.to
  const timezone = data?.timezone
  const dates = React.useMemo(
    () =>
      from && to ? resolvedDates({ range: { from, to }, timezone }) : undefined,
    [from, to, timezone]
  )
  return {
    currencies: (data?.currencies ?? []) as string[],
    currency: data?.currency ?? undefined,
    freshness: data?.freshness,
    products: last?.products,
    clearedProducts: data?.cleared_products,
    dates,
    timezone,
  }
}

const COMPARES: { value: Compare; label: string }[] = [
  { value: "previous_period", label: "vs previous period" },
  { value: "previous_year", label: "vs last year" },
]

// newWidget is where an added widget starts: cash over the range by day.
function newWidget(widgets: Widget[]): Widget {
  const bottom = widgets.reduce((y, w) => Math.max(y, w.grid.y + w.grid.h), 0)
  return {
    id: `widget-${Date.now().toString(36)}`,
    title: "Cash",
    viz: "line",
    query: {
      measures: ["cash"],
      by: ["time"],
      grain: "auto",
      range: { last: "30d" },
    },
    grid: { x: 0, y: bottom, w: 6, h: 4 },
    fixed_range: false,
  }
}

function MetricsDashboard() {
  const { toast, toastApiError, adminMutations, adminQueries } = useAdminServices()
  const { id: adminId } = useAdminUI()

  const queryClient = useQueryClient()
  // The layout is the merchant's configuration, over its metrics: editable
  // only to a caller holding both.
  const editable = useDashboardLayout()
  const { mutate: saveDashboard } = useMutation(
    adminMutations.saveDashboard(queryClient)
  )
  const dashboardOptions = adminQueries.dashboard()
  const {
    data,
    isPending: loading,
    error,
    refetch,
  } = useQuery(dashboardOptions)
  const [draftWidgets, setDraftWidgets] = React.useState<Widget[] | null>(null)
  const widgets = draftWidgets ?? data?.widgets ?? null
  const [editing, setEditing] = React.useState<{
    widget: Widget
    added: boolean
  } | null>(null)
  const {
    width: leadingWidth,
    containerRef: leadingContainerRef,
    mounted: leadingMounted,
    el: leadingEl,
  } = useMeasuredWidth()
  const { width, containerRef, mounted, el } = useMeasuredWidth()
  const {
    width: forecastWidth,
    containerRef: forecastContainerRef,
    mounted: forecastMounted,
    el: forecastEl,
  } = useMeasuredWidth()
  const [emptyMatricesState, setEmptyMatricesState] = React.useState<{
    scope: string
    ids: Set<string>
  }>(() => ({ scope: "", ids: new Set() }))
  const [singleSliceState, setSingleSliceState] = React.useState<{
    scope: string
    ids: Set<string>
  }>(() => ({ scope: "", ids: new Set() }))
  const [view, setView] = useDashboardView()
  const registry = useRegistry()
  const confirm = useConfirm()
  const saveTimer = React.useRef<ReturnType<typeof setTimeout> | null>(null)
  const profile = data?.is_default ? data.profile : null
  const empty =
    !!profile &&
    !profile.subscriptions &&
    !profile.card_payments &&
    !profile.usage &&
    !profile.credits
  // The page its widgets read on: their range, the currency and the
  // products picked.
  const page = React.useMemo<MetricsPage>(
    () => ({
      range: metricsRange(view.range),
      currency: view.currency ?? "",
      products: view.products,
    }),
    [view.range, view.currency, view.products]
  )
  // Read with the widgets: they are on the page once it is measured and
  // the schema says what they take.
  const anyMounted = leadingMounted || mounted || forecastMounted
  const {
    currencies,
    currency,
    freshness,
    products,
    clearedProducts,
    dates,
    timezone,
  } = usePage(page, !!widgets && anyMounted && registry.loaded)
  React.useEffect(() => {
    if (!clearedProducts?.length || !view.products?.length) return
    const remaining = view.products.filter((id) => !clearedProducts.includes(id))
    if (remaining.length === view.products.length) return
    toast.warning("Unavailable products removed from the dashboard filter", {
      id: adminId("dashboard-products-cleared"),
      description: remaining.length
        ? "The remaining selected products are still applied."
        : "The dashboard now shows all products.",
    })
    setView({ products: remaining })
  }, [adminId, clearedProducts, setView, toast, view.products])
  const shown = React.useMemo(
    () => ({ ...view, currency, dates, timezone, offered: products }),
    [view, currency, dates, timezone, products]
  )
  const scopeKey = React.useMemo(
    () => JSON.stringify([page, view.psp ?? ""]),
    [page, view.psp]
  )
  const emptyMatrices = React.useMemo(
    () =>
      emptyMatricesState.scope === scopeKey
        ? emptyMatricesState.ids
        : new Set<string>(),
    [emptyMatricesState, scopeKey]
  )
  const singleSliceDonuts = React.useMemo(
    () =>
      singleSliceState.scope === scopeKey
        ? singleSliceState.ids
        : new Set<string>(),
    [singleSliceState, scopeKey]
  )
  const onEmptyMatrix = React.useCallback(
    (id: string, isEmpty: boolean) => {
      setEmptyMatricesState((prev) => {
        const base =
          prev.scope === scopeKey ? prev.ids : new Set<string>()
        const has = base.has(id)
        if (prev.scope === scopeKey && has === isEmpty) return prev
        const next = new Set(base)
        if (isEmpty) next.add(id)
        else next.delete(id)
        return { scope: scopeKey, ids: next }
      })
    },
    [scopeKey]
  )
  const onSingleSliceDonut = React.useCallback(
    (id: string, isSingle: boolean) => {
      setSingleSliceState((prev) => {
        const base =
          prev.scope === scopeKey ? prev.ids : new Set<string>()
        const has = base.has(id)
        if (prev.scope === scopeKey && has === isSingle) return prev
        const next = new Set(base)
        if (isSingle) next.add(id)
        else next.delete(id)
        return { scope: scopeKey, ids: next }
      })
    },
    [scopeKey]
  )
  const filtered = pickedEntries(shown).length > 0
  const isSingleProductDefault =
    Boolean(data?.is_default) && products !== undefined && products.length <= 1
  const hiddenSingleProductIds = React.useMemo(() => {
    if (!isSingleProductDefault) return new Set<string>()
    const hidden = new Set<string>()
    if (emptyMatrices.has("plan-moves")) hidden.add("plan-moves")
    if (singleSliceDonuts.has("entry-plans")) hidden.add("entry-plans")
    return hidden
  }, [isSingleProductDefault, emptyMatrices, singleSliceDonuts])
  const visibleWidgets = React.useMemo(
    () =>
      widgets
        ? widgets.filter(
            (w) =>
              widgetMatchesProducts(w, shown) &&
              !hiddenSingleProductIds.has(w.id)
          )
        : null,
    [widgets, shown, hiddenSingleProductIds]
  )
  // The same PSPs while they hold, though each read tells a moved
  // freshness.
  const pspList = JSON.stringify(
    (freshness ?? []).map(({ psp_id, key }) => ({ psp_id, key }))
  )
  const psps = React.useMemo<PSPChoice[]>(
    () => JSON.parse(pspList) as PSPChoice[],
    [pspList]
  )

  React.useEffect(
    () => () => {
      if (saveTimer.current) clearTimeout(saveTimer.current)
    },
    []
  )

  // Debounced persistence: drags/resizes coalesce into one PUT.
  const persist = React.useCallback(
    (next: Widget[]) => {
      if (saveTimer.current) clearTimeout(saveTimer.current)
      saveTimer.current = setTimeout(() => {
        saveDashboard(next, {
          onError: (err) => toastApiError(err, "Save dashboard"),
        })
      }, 800)
    },
    [saveDashboard, toastApiError]
  )

  const update = React.useCallback(
    (next: Widget[]) => {
      setDraftWidgets(next)
      persist(next)
    },
    [persist]
  )

  // A drag or a resize that moved its widget is the viewer's change; the
  // grid's own compaction of a board on first view is not, so a board nobody
  // changed is never saved and keeps following the overview's defaults.
  const onSectionMoved =
    (section: "leading" | "historical" | "forecast") =>
    (
      nextLayout: Layout,
      before: Layout[number] | null,
      after: Layout[number] | null
    ) => {
      if (
        !before ||
        !after ||
        (before.x === after.x &&
          before.y === after.y &&
          before.w === after.w &&
          before.h === after.h)
      )
        return
      if (!widgets || !editable || filtered) return
      const next = mergeSectionLayout(widgets, section, nextLayout)
      if (next) update(next)
    }

  const saveWidget = (id: string, draft: WidgetDraft, added: boolean) => {
    if (!widgets) return
    if (added) {
      update([...widgets, { ...newWidget(widgets), ...draft, id }])
      return
    }
    update(widgets.map((w) => (w.id === id ? { ...w, ...draft } : w)))
  }

  const removeWidget = async (widget: Widget) => {
    if (!widgets) return
    const removing = await confirm({
      title: `Remove "${widget.title}"?`,
      description: "This removes it from the merchant dashboard for everyone.",
      confirmLabel: "Remove widget",
      tone: "destructive",
    })
    if (removing) update(widgets.filter((w) => w.id !== widget.id))
  }

  const header = (
    <div className="flex flex-wrap items-center justify-between gap-3">
      <div className="flex flex-wrap items-center gap-3">
        <h1 className="text-2xl font-semibold tracking-tight">Dashboard</h1>
        {freshness ? <FreshnessNote freshness={freshness} /> : null}
      </div>
      <div className="flex flex-wrap items-center gap-2" data-page-controls="">
        <div className="flex flex-wrap items-center gap-2">
          {currencies.length > 1 ? (
            <Select
              items={currencies.map((c) => ({ value: c, label: c }))}
              value={currency}
              onValueChange={(next) => setView({ currency: next ?? undefined })}
            >
              <SelectTrigger
                size="sm"
                className="w-[96px]"
                aria-label="Currency"
              >
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {currencies.map((c) => (
                  <SelectItem key={c} value={c}>
                    {c}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          ) : null}
          <ProductPicker products={products} />
          <PSPPicker psps={psps} />
          <Select
            items={COMPARES}
            value={view.compare ?? "previous_period"}
            onValueChange={(next) =>
              setView({
                compare: next === "previous_year" ? "previous_year" : undefined,
              })
            }
          >
            <SelectTrigger
              size="sm"
              className="w-[170px]"
              aria-label="Compare with"
            >
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {COMPARES.map((c) => (
                <SelectItem key={c.value} value={c.value}>
                  {c.label}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
          <RangePicker dates={dates} />
        </div>
        {editable && widgets ? (
          <Button
            size="sm"
            variant="outline"
            onClick={() =>
              setEditing({ widget: newWidget(widgets), added: true })
            }
          >
            Add widget
          </Button>
        ) : null}
      </div>
    </div>
  )

  const {
    leading: leadingWidgets,
    trailing: historicalWidgets,
    forecast: forecastWidgets,
    forecastHeading,
  } = React.useMemo(
    () =>
      visibleWidgets
        ? splitDashboardSections(visibleWidgets)
        : { leading: [], trailing: [], forecast: [], forecastHeading: null },
    [visibleWidgets]
  )

  // The saved grid needs room for each tile label; the reflow also keeps
  // room for a four-digit amount, and never less than the widest label.
  const leadingLabels = React.useMemo(
    () =>
      leadingEl
        ? labelRoom(
            leadingWidgets,
            getComputedStyle(leadingEl).fontFamily,
            editable,
            registry,
            products
          )
        : 0,
    [leadingEl, leadingWidgets, editable, registry, products]
  )
  const historicalLabels = React.useMemo(
    () =>
      el
        ? labelRoom(
            historicalWidgets,
            getComputedStyle(el).fontFamily,
            editable,
            registry,
            products
          )
        : 0,
    [el, historicalWidgets, editable, registry, products]
  )
  const forecastLabels = React.useMemo(
    () =>
      forecastEl
        ? labelRoom(
            forecastWidgets,
            getComputedStyle(forecastEl).fontFamily,
            editable,
            registry,
            products
          )
        : 0,
    [forecastEl, forecastWidgets, editable, registry, products]
  )
  const compactHistorical = filtered || hiddenSingleProductIds.size > 0
  const leadingLayout = React.useMemo<Layout>(
    () => normalizeSectionLayout(leadingWidgets, filtered, emptyMatrices),
    [leadingWidgets, filtered, emptyMatrices]
  )
  const historicalLayout = React.useMemo<Layout>(
    () =>
      normalizeSectionLayout(
        historicalWidgets,
        compactHistorical,
        emptyMatrices
      ),
    [historicalWidgets, compactHistorical, emptyMatrices]
  )
  const forecastLayout = React.useMemo<Layout>(
    () => normalizeSectionLayout(forecastWidgets, filtered),
    [forecastWidgets, filtered]
  )

  if (loading && !widgets)
    return (
      <DashboardSkeleton
        before={
          <>
            {header}
            <PaymentSetup />
          </>
        }
      />
    )
  if (!widgets || !visibleWidgets)
    return (
      <div className="flex flex-col gap-4">
        {header}
        <PaymentSetup />
        {error ? (
          <p role="alert" className="text-sm">
            {errorText(error).text}{" "}
            <button
              type="button"
              className="underline underline-offset-4"
              onClick={() => void refetch()}
            >
              Try again
            </button>
          </p>
        ) : null}
      </div>
    )

  const tile = (w: Widget) => (
    <WidgetTile
      widget={w}
      view={shown}
      page={page}
      registry={registry}
      psp={view.psp}
      empty={empty}
      editable={editable}
      onEmptyMatrix={onEmptyMatrix}
      onSingleSliceDonut={onSingleSliceDonut}
      onEdit={() => setEditing({ widget: w, added: false })}
      onDelete={() => void removeWidget(w)}
    />
  )

  const renderGrid = (
    section: "leading" | "historical" | "forecast",
    sectionWidgets: Widget[],
    sectionLayout: Layout,
    sectionWidth: number,
    sectionMounted: boolean,
    sectionEl: HTMLDivElement | null,
    sectionLabels: number
  ) => {
    const tileMin = Math.max(TILE_MIN, sectionLabels)
    const hasTiles = sectionWidgets.some((w) => kindOf(w) === "tile")
    const hasCharts = sectionWidgets.some((w) => kindOf(w) === "chart")
    const fits =
      sectionMounted &&
      sectionEl !== null &&
      (!hasTiles ||
        narrowest(sectionWidgets, sectionWidth, "tile") >= tileMin) &&
      (!hasCharts ||
        narrowest(sectionWidgets, sectionWidth, "chart") >= CHART_MIN)
    if (!sectionMounted) return null
    if (!fits) {
      return (
        <div className="flex flex-col gap-3">
          {runs(stackedWidgets(sectionWidgets, sectionLayout)).map((run) => (
            <div
              key={run.widgets[0].id}
              className="grid gap-3"
              style={{
                gridTemplateColumns: `repeat(${
                  run.kind === "heading"
                    ? 1
                    : balancedColumns(
                        run.widgets.length,
                        sectionWidth,
                        run.kind === "tile" ? tileMin : CHART_MIN
                      )
                }, minmax(0, 1fr))`,
              }}
            >
              {run.widgets.map((w) => (
                <div
                  key={w.id}
                  className={reflowHeight(w, emptyMatrices.has(w.id))}
                >
                  {tile(w)}
                </div>
              ))}
            </div>
          ))}
        </div>
      )
    }
    return (
      <GridLayout
        layout={sectionLayout}
        width={sectionWidth}
        gridConfig={{
          cols: COLS,
          rowHeight: ROW_HEIGHT,
          margin: [12, 12],
        }}
        dragConfig={{
          enabled: editable && !filtered,
          handle: ".widget-drag-handle",
        }}
        resizeConfig={{ enabled: editable && !filtered }}
        onDragStop={onSectionMoved(section)}
        onResizeStop={onSectionMoved(section)}
      >
        {sectionWidgets.map((w) => (
          <div key={w.id}>{tile(w)}</div>
        ))}
      </GridLayout>
    )
  }

  return (
    <div className="flex flex-col gap-4">
      {header}
      <PaymentSetup />
      <PaymentHealthAlert page={page} enabled={anyMounted && registry.loaded} />
      <DataCompletenessBanner
        page={page}
        enabled={anyMounted && registry.loaded}
      />
      {empty ? (
        <p className="text-sm text-muted-foreground">
          Nothing to show yet. Add products in{" "}
          <Link to="/catalog" className="underline underline-offset-2">
            Catalog
          </Link>{" "}
          and connect a PSP in{" "}
          <Link to="/settings/psps" className="underline underline-offset-2">
            Settings › Payment providers
          </Link>{" "}
          to start taking payments.
        </p>
      ) : null}

      {leadingWidgets.length > 0 ? (
        <div
          ref={leadingContainerRef}
          data-dashboard-section="overview"
          className="min-h-0 w-full"
        >
          {renderGrid(
            "leading",
            leadingWidgets,
            leadingLayout,
            leadingWidth,
            leadingMounted,
            leadingEl,
            leadingLabels
          )}
        </div>
      ) : null}

      {forecastWidgets.length > 0 ? (
        <section
          aria-labelledby={adminId("forecast-heading")}
          data-dashboard-section="forecast"
          className="flex flex-col gap-3 rounded-xl border bg-muted/20 p-4"
        >
          <div className="flex flex-wrap items-start justify-between gap-3 border-b pb-3">
            <div className="flex flex-col gap-0.5">
              <div className="flex items-center gap-2">
                <h2
                  id={adminId("forecast-heading")}
                  className="text-base font-semibold tracking-tight"
                >
                  {forecastHeading?.title ?? "Forecast"}
                </h2>
                <span className="rounded-full border bg-background px-2 py-0.5 text-[0.6875rem] font-medium text-muted-foreground">
                  Forward projection
                </span>
              </div>
              <p className="text-xs text-muted-foreground">
                Projects forward from today using scheduled changes and recent
                rates, independent of the historical date range above.
              </p>
            </div>
            <div className="flex flex-wrap items-center gap-2">
              <ForecastHorizonPicker timezone={timezone} />
              <ForecastComparePicker />
            </div>
          </div>
          <div ref={forecastContainerRef} className="min-h-0 w-full">
            {renderGrid(
              "forecast",
              forecastWidgets,
              forecastLayout,
              forecastWidth,
              forecastMounted,
              forecastEl,
              forecastLabels
            )}
          </div>
        </section>
      ) : null}

      <div ref={containerRef} className="min-h-0 w-full">
        {leadingWidgets.length === 0 &&
        historicalWidgets.length === 0 &&
        forecastWidgets.length === 0 ? (
          <div className="flex h-48 flex-col items-center justify-center gap-3 rounded-xl border border-dashed">
            <p className="text-sm text-muted-foreground">No widgets yet</p>
          </div>
        ) : historicalWidgets.length > 0 ? (
          renderGrid(
            "historical",
            historicalWidgets,
            historicalLayout,
            width,
            mounted,
            el,
            historicalLabels
          )
        ) : null}
      </div>

      {editing ? (
        <WidgetEditor
          onOpenChange={(open) => {
            if (!open) setEditing(null)
          }}
          initial={editing.widget}
          added={editing.added}
          view={shown}
          registry={registry}
          onSave={(draft) =>
            saveWidget(editing.widget.id, draft, editing.added)
          }
        />
      ) : null}
    </div>
  )
}
