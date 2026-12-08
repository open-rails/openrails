import { AdminMessage, useAdminUI } from "#orba/ui-context"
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
import { ownRange } from "./lib"
import { draftOf, QueryBuilder, queryOf, type Draft } from "./query-builder"
import { awaitsProducts, productsInView } from "./products"
import {
  DEFAULT_FORECAST_HORIZON,
  forecastRange,
  isForecastWidget,
  sparkQuery,
  widgetQuery,
  type DashboardView,
} from "./range"
import type { Registry } from "./registry"
import { WidgetVizView } from "./widget-viz"

export const VIZ_LABELS: Record<WidgetViz, string> = {
  kpi: "KPI tile (value, change, sparkline)",
  forecast: "Forecast (a figure and the measures that reach it)",
  breakdown: "Breakdown (a count and its parts)",
  stat: "Single number",
  line: "Line chart",
  area: "Area chart",
  bar: "Bar chart",
  donut: "Donut chart",
  table: "Table",
  cohort: "Cohort heatmap",
  matrix: "Matrix (a measure by two dimensions)",
  funnel: "Funnel (a count by ordered steps)",
  heading: "Section heading",
  programs: "Dispute programs",
}

// A tile is one figure: it takes no time grouping (a kpi draws its own
// sparkline) and compares with the period before; a forecast and a
// breakdown take no time grouping either.
const scalar = (viz: WidgetViz) => viz === "kpi" || viz === "stat"
const untimed = (viz: WidgetViz) =>
  scalar(viz) || viz === "forecast" || viz === "breakdown"
const series = (viz: WidgetViz) =>
  viz === "line" || viz === "area" || viz === "bar"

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
  const { id: adminId, text: adminText } = useAdminUI()

  const { adminQueries } = useAdminServices()

  // A queryless widget (a heading, the dispute programs) has a title only.
  const heading = queryless(initial.viz)
  const [title, setTitle] = React.useState(initial.title)
  const [fixedRange, setFixedRange] = React.useState(
    initial.fixed_range ?? false
  )
  const [viz, setViz] = React.useState<WidgetViz>(initial.viz)
  const [draft, setDraft] = React.useState<Draft>(() => draftOf(initial.query))
  const changeViz = (next: WidgetViz) => {
    setViz(next)
    // Tiles are one figure; charts of a series run over time.
    if (untimed(next)) setDraft((d) => ({ ...d, time: false }))
    if (series(next)) setDraft((d) => ({ ...d, time: true }))
  }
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
    enabled: !heading && !waiting,
  })
  const spark = useQuery({
    ...adminQueries.widgetMetrics(sparkQuery(shown)),
    enabled: !heading && !waiting && viz === "kpi",
  })
  const previewError = previewQueryError
    ? previewQueryError instanceof ApiError
      ? previewQueryError.message
      : "query failed"
    : null

  return (
    <Dialog open onOpenChange={onOpenChange}>
      <DialogContent
        className={cn(
          "flex max-h-[90vh] flex-col overflow-hidden",
          DIALOG_WIDE
        )}
      >
        <DialogHeader>
          <DialogTitle>
            {added ? (
              <AdminMessage id={"Add widget"} />
            ) : (
              <AdminMessage id={"Edit widget"} />
            )}
          </DialogTitle>
          <DialogDescription>
            <AdminMessage
              id={"Pick what it measures, how it is split and how it is drawn."}
            />
          </DialogDescription>
        </DialogHeader>
        <div className="flex min-h-0 flex-1 flex-col gap-4 overflow-y-auto">
          <div className="grid gap-2 sm:grid-cols-[1fr_16rem]">
            <div className="flex flex-col gap-1.5">
              <Label htmlFor={adminId("widget-title")}>
                <AdminMessage id={"Title"} />
              </Label>
              <Input
                id={adminId("widget-title")}
                value={title}
                onChange={(e) => setTitle(e.target.value)}
                placeholder={adminText("Widget title")}
              />
            </div>
            {heading ? null : (
              <div className="flex flex-col gap-1.5">
                <Label htmlFor={adminId("widget-viz")}>
                  <AdminMessage id={"Chart type"} />
                </Label>
                <Select
                  items={CHART_VIZ.map((value) => ({
                    value,
                    label: VIZ_LABELS[value],
                  }))}
                  value={viz}
                  onValueChange={(v) => v && changeViz(v as WidgetViz)}
                >
                  <SelectTrigger id={adminId("widget-viz")} className="w-full">
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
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
                onChange={setDraft}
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
                    <AdminMessage id={"Keep its own range"} />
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
                        ? adminText(
                            "Follows the forecast horizon picked on the dashboard."
                          )
                        : adminText(
                            "Follows the range picked on the dashboard."
                          )}
                  </p>
                </div>
              </div>
              <div className="flex min-h-56 flex-1 flex-col rounded-lg border bg-muted/30 p-3">
                <div className="mb-2 flex items-center justify-between">
                  <span className="text-xs font-medium text-muted-foreground uppercase">
                    <AdminMessage id={"Preview"} />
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
                    <AdminMessage id={"Refresh"} />
                  </Button>
                </div>
                <div className="min-h-0 flex-1">
                  {previewError ? (
                    <p
                      className="text-xs whitespace-pre-wrap text-destructive"
                      role="alert"
                    >
                      {previewError}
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
                      {previewing ? "Running…" : "No preview yet"}
                    </p>
                  )}
                </div>
              </div>
            </>
          )}
        </div>
        <DialogFooter>
          <Button variant="outline" onClick={() => onOpenChange(false)}>
            <AdminMessage id={"Cancel"} />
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
            disabled={!title.trim() || (!heading && previewError !== null)}
          >
            {added ? (
              <AdminMessage id={"Add widget"} />
            ) : (
              <AdminMessage id={"Save changes"} />
            )}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
