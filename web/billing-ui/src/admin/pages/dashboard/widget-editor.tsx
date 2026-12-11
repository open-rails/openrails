import { useAdminUI } from "#orba/ui-context"
import { useAdminServices } from "#orba/context"
// Add or edit a widget: its title, chart type, range behaviour and query,
// built from the metrics registry so any measure can be charted. A heading
// and the dispute programs have no query.
import { HugeiconsIcon } from "@hugeicons/react"
import { Loading02Icon } from "@hugeicons/core-free-icons"
import * as React from "react"
import { useQuery } from "@tanstack/react-query"
import { Button } from "#orba/components/ui/button"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "#orba/components/ui/dialog"
import { Input } from "#orba/components/ui/input"
import { Label } from "#orba/components/ui/label"
import { Switch } from "#orba/components/ui/switch"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "#orba/components/ui/select"
import { ApiError } from "#orba/lib/api/client"
import { DIALOG_WIDE } from "#orba/lib/dialog-width"
import {
  CHART_VIZ,
  queryless,
  type Widget,
  type WidgetViz,
} from "#orba/lib/api/metrics"

import { cn } from "#orba/lib/utils"
import { indexColumns, ownRange, undatedPSPs } from "./lib"
import {
  draftOf,
  isCohortMeasure,
  QueryBuilder,
  queryOf,
  type Draft,
} from "./query-builder"
import { awaitsProducts, productsInView } from "./products"
import {
  DEFAULT_FORECAST_HORIZON,
  forecastRange,
  isForecastWidget,
  sparkQuery,
  widgetQuery,
  type DashboardView,
} from "./range"
import { measureLabel, type Registry } from "./registry"
import { WidgetVizView } from "./widget-viz"

export const VIZ_LABELS: Record<WidgetViz, string> = {
  kpi: "KPI tile",
  forecast: "Forecast",
  breakdown: "Breakdown",
  stat: "Single number",
  line: "Line chart",
  area: "Area chart",
  bar: "Bar chart",
  donut: "Donut chart",
  table: "Table",
  cohort: "Cohort heatmap",
  matrix: "Matrix",
  funnel: "Funnel",
  heading: "Section heading",
  programs: "Dispute programs",
}

// A tile is one figure: it takes no time grouping (a kpi draws its own
// sparkline) and compares with the period before; a forecast and a
// breakdown take no time grouping either.
const scalar = (viz: WidgetViz) => viz === "kpi" || viz === "stat"
const untimed = (viz: WidgetViz) =>
  scalar(viz) ||
  viz === "forecast" ||
  viz === "breakdown" ||
  viz === "cohort" ||
  viz === "matrix" ||
  viz === "funnel" ||
  viz === "donut"
const series = (viz: WidgetViz) =>
  viz === "line" || viz === "area" || viz === "bar"

// widgetCompatibilityError returns a human explanation when viz and draft
// cannot be combined meaningfully, or null when compatible.
export function widgetCompatibilityError(
  viz: WidgetViz,
  draft: Draft
): string | null {
  if (queryless(viz)) return null
  const hasCohort = draft.measures.some(
    (m) => m === "cohort_retention" || m === "cohort_ltv"
  )
  const hasAnyUntimed = draft.measures.some(isCohortMeasure)
  const hasForecast = draft.measures.some(
    (m) => m === "expected_renewal_revenue" || m === "expected_new_sales"
  )
  if (viz === "cohort") {
    if (!hasCohort)
      return "Cohort heatmap requires Retention by cohort or Cohort LTV."
    if (
      !draft.dims.includes("cohort") ||
      !draft.dims.includes("months_since_start")
    )
      return "Cohort heatmap requires splitting by Cohort and Months since starting."
    return null
  }
  if (viz === "forecast") {
    if (!hasForecast)
      return "Forecast requires Expected renewal revenue or Expected new sales."
    return null
  }
  if (series(viz)) {
    if (hasAnyUntimed)
      return "Cohort measures cannot be charted over time. Switch Chart type to Cohort heatmap or Table."
    if (!draft.time)
      return "Time-series charts require Over time to be turned on."
    return null
  }
  if (viz === "matrix") {
    if (draft.time) return "Matrix requires Over time to be turned off."
    if (draft.dims.length < 2)
      return "Matrix requires splitting by two dimensions."
    return null
  }
  if (viz === "funnel") {
    if (draft.time) return "Funnel requires Over time to be turned off."
    if (draft.dims.length < 1)
      return "Funnel requires splitting by a dimension."
    return null
  }
  if (viz === "donut") {
    if (draft.time) return "Donut chart requires Over time to be turned off."
    if (draft.dims.length < 1)
      return "Donut chart requires splitting by a dimension."
    return null
  }
  if (scalar(viz) && hasAnyUntimed) {
    return "Cohort measures need a Cohort heatmap or Table."
  }
  return null
}

export type WidgetDraft = Pick<
  Widget,
  "title" | "viz" | "fixed_range" | "query"
>

export function WidgetEditor({
  onOpenChange,
  initial,
  added = false,
  view,
  registry,
  onSave,
}: {
  onOpenChange: (open: boolean) => void
  initial: Widget
  // added: a new widget, not yet on the dashboard.
  added?: boolean
  view: DashboardView
  registry: Registry
  onSave: (data: WidgetDraft) => void
}) {
  const { id: adminId } = useAdminUI()

  const { adminQueries } = useAdminServices()

  // A queryless widget (a heading, the dispute programs) has a title only.
  const heading = queryless(initial.viz)
  const [title, setTitle] = React.useState(initial.title)
  const [titleTouched, setTitleTouched] = React.useState(!added)
  const [fixedRange, setFixedRange] = React.useState(
    initial.fixed_range ?? false
  )
  const [viz, setViz] = React.useState<WidgetViz>(initial.viz)
  const [draft, setDraft] = React.useState<Draft>(() => draftOf(initial.query))
  const changeViz = (next: WidgetViz) => {
    setViz(next)
    // Tiles and non-series charts take no time grouping; series run over time.
    if (untimed(next)) setDraft((d) => ({ ...d, time: false }))
    if (series(next))
      setDraft((d) =>
        d.measures.some(isCohortMeasure) ? d : { ...d, time: true }
      )
  }
  const changeDraft = (next: Draft) => {
    const firstChanged = next.measures[0] !== draft.measures[0]
    if (!titleTouched && added && firstChanged && next.measures[0]) {
      setTitle(measureLabel(next.measures[0]))
    }
    const nextIsCohort = next.measures.some(
      (m) => m === "cohort_retention" || m === "cohort_ltv"
    )
    if (nextIsCohort && viz !== "cohort" && viz !== "table") {
      setViz("cohort")
    } else if (!nextIsCohort && viz === "cohort") {
      setViz("line")
      setDraft({ ...next, time: true })
      return
    }
    setDraft(next)
  }
  const compatError = heading ? null : widgetCompatibilityError(viz, draft)
  // A saved query without a comparison reads back as "". Forecast widgets never
  // attach a historical prior-period comparison and default to a forward range.
  const forecast = isForecastWidget({
    ...initial,
    viz,
    query: { ...initial.query, measures: draft.measures },
  })
  const base = {
    ...initial.query,
    range: forecast
      ? initial.query.range?.next
        ? initial.query.range
        : forecastRange(DEFAULT_FORECAST_HORIZON)
      : initial.query.range,
    compare:
      !forecast && scalar(viz)
        ? initial.query.compare || "previous_period"
        : undefined,
  }
  const query = heading ? initial.query : queryOf(draft, base)
  const shown = widgetQuery(
    { ...initial, viz, query, fixed_range: fixedRange },
    view,
    registry
  )
  // A preview reads on its own: it waits to know what a picked tier group
  // holds.
  const waiting = awaitsProducts(query.measures, view, registry)
  const products = React.useMemo(() => productsInView(undefined, view), [view])
  const {
    data: preview,
    error: previewQueryError,
    isFetching: previewing,
    refetch: refreshPreview,
  } = useQuery({
    ...adminQueries.widgetMetrics(shown),
    enabled: !heading && !waiting && compatError === null,
  })
  const spark = useQuery({
    ...adminQueries.widgetMetrics(sparkQuery(shown)),
    enabled: !heading && !waiting && compatError === null && viz === "kpi",
  })
  const previewError =
    compatError ??
    (previewQueryError
      ? previewQueryError instanceof ApiError
        ? previewQueryError.message
        : "query failed"
      : null)
  const previewHeld = React.useMemo(() => {
    if (!preview) return false
    const idx = indexColumns(preview.columns)
    if (idx.measures.length === 0) return false
    const allNull =
      preview.rows.length > 0 &&
      preview.rows.every((r) => idx.measures.every((m) => r[m.index] === null))
    return (
      allNull ||
      (preview.rows.length === 0 &&
        undatedPSPs(preview).length > 0 &&
        !preview.known_through)
    )
  }, [preview])

  return (
    <Dialog open onOpenChange={onOpenChange}>
      <DialogContent
        className={cn(
          "flex max-h-[90vh] flex-col overflow-hidden",
          DIALOG_WIDE
        )}
      >
        <DialogHeader>
          <DialogTitle>{added ? "Add widget" : "Edit widget"}</DialogTitle>
          <DialogDescription>
            Pick what it measures, how it is split and how it is drawn.
          </DialogDescription>
        </DialogHeader>
        <div className="flex min-h-0 flex-1 flex-col gap-4 overflow-y-auto">
          <div className="grid gap-2 sm:grid-cols-[1fr_14rem]">
            <div className="flex flex-col gap-1.5">
              <Label htmlFor={adminId("widget-title")}>Title</Label>
              <Input
                id={adminId("widget-title")}
                value={title}
                onChange={(e) => {
                  setTitleTouched(true)
                  setTitle(e.target.value)
                }}
                placeholder="Widget title"
              />
            </div>
            {heading ? null : (
              <div className="flex flex-col gap-1.5">
                <Label htmlFor={adminId("widget-viz")}>Chart type</Label>
                <Select
                  items={CHART_VIZ.map((value) => ({
                    value,
                    label: VIZ_LABELS[value],
                  }))}
                  value={viz}
                  onValueChange={(v) => v && changeViz(v as WidgetViz)}
                >
                  <SelectTrigger
                    id={adminId("widget-viz")}
                    className="w-full [&_[data-slot=select-value]]:truncate"
                  >
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent className="w-auto min-w-(--anchor-width)">
                    {CHART_VIZ.map((v) => (
                      <SelectItem key={v} value={v}>
                        {VIZ_LABELS[v]}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              </div>
            )}
          </div>
          {heading ? null : (
            <>
              <QueryBuilder
                draft={draft}
                onChange={changeDraft}
                registry={registry}
                range={shown.range}
                products={view.offered}
              />
              <div className="flex items-start gap-3">
                <Switch
                  id={adminId("widget-fixed-range")}
                  checked={fixedRange}
                  onCheckedChange={setFixedRange}
                />
                <div className="grid gap-0.5">
                  <Label htmlFor={adminId("widget-fixed-range")}>
                    Keep its own range
                  </Label>
                  <p className="text-xs text-muted-foreground">
                    {fixedRange
                      ? `Always shows ${ownRange(query.range)}, whatever range the dashboard shows.`
                      : isForecastWidget({
                            ...initial,
                            viz,
                            query,
                            fixed_range: fixedRange,
                          })
                        ? "Follows the forecast horizon picked on the dashboard."
                        : "Follows the range picked on the dashboard."}
                  </p>
                </div>
              </div>
              <div className="flex min-h-56 flex-1 flex-col rounded-lg border bg-muted/30 p-3">
                <div className="mb-2 flex items-center justify-between">
                  <span className="text-xs font-medium text-muted-foreground uppercase">
                    Preview
                  </span>
                  <Button
                    size="sm"
                    variant="outline"
                    onClick={() => void refreshPreview()}
                    disabled={previewing}
                  >
                    {previewing ? (
                      <HugeiconsIcon
                        icon={Loading02Icon}
                        className="size-3.5 animate-spin"
                      />
                    ) : null}{" "}
                    Refresh
                  </Button>
                </div>
                <div className="h-56 w-full">
                  {previewError ? (
                    <p
                      className="flex h-full items-center justify-center text-center text-xs whitespace-pre-wrap text-destructive"
                      role="alert"
                    >
                      {previewError}
                    </p>
                  ) : previewHeld ? (
                    <p className="flex h-full items-center justify-center text-center text-xs text-muted-foreground">
                      Preview held while provider history catches up. Filter to
                      a synced PSP or save to view once caught up.
                    </p>
                  ) : preview ? (
                    <WidgetVizView
                      viz={viz}
                      result={preview}
                      query={shown}
                      spark={spark.data}
                      products={products}
                      registry={registry}
                    />
                  ) : (
                    <p className="flex h-full items-center justify-center text-xs text-muted-foreground">
                      {previewing || waiting ? "Loading preview…" : "No preview yet"}
                    </p>
                  )}
                </div>
              </div>
            </>
          )}
        </div>
        <DialogFooter>
          <Button variant="outline" onClick={() => onOpenChange(false)}>
            Cancel
          </Button>
          <Button
            onClick={() => {
              onSave({
                title: title.trim(),
                viz,
                fixed_range: fixedRange,
                query,
              })
              onOpenChange(false)
            }}
            disabled={
              !title.trim() ||
              (!heading && (compatError !== null || previewError !== null))
            }
          >
            {added ? "Add widget" : "Save changes"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
