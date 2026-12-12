import { useAdminUI } from "#orba/ui-context"
// Build a metrics query from the registry: curated business measures, over
// time at a grain, split by the dimensions its measures share, filtered by
// one of them. Both the widget editor and the Reports page's explorer use it.
import * as React from "react"
import { useQuery } from "@tanstack/react-query"
import { useAdminServices } from "#orba/context"
import { FormField } from "#orba/components/form-field"
import { Button } from "#orba/components/ui/button"
import { Input } from "#orba/components/ui/input"
import { Label } from "#orba/components/ui/label"
import { Switch } from "#orba/components/ui/switch"
import {
  Select,
  SelectContent,
  SelectGroup,
  SelectItem,
  SelectLabel,
  SelectSeparator,
  SelectTrigger,
  SelectValue,
} from "#orba/components/ui/select"
import type {
  MetricsPageProduct,
  MetricsRange,
  MetricsResult,
  QueryMetricsParams,
} from "#orba/lib/api/metrics"

import { dimValueLabel, isProductDim } from "./lib"
import { measureLabel, type Registry } from "./registry"
import { usePSPKeys } from "./widget-viz"

const NONE = "none"
const GRAINS = ["auto", "hour", "day", "week", "month", "quarter", "year"]

// Curated merchant business measures shown in the picker, grouped by topic.
// Operator telemetry (group === "ops") and open_incidents are never offered
// in merchant pickers.
const MEASURE_GROUPS: readonly {
  label: string
  measures: readonly string[]
}[] = [
  {
    label: "Revenue & balances",
    measures: ["cash", "recognized_revenue", "balance", "scheduled_revenue"],
  },
  {
    label: "MRR & subscribers",
    measures: [
      "mrr",
      "net_new_mrr",
      "mrr_movements",
      "cmrr",
      "mrr_at_risk",
      "expected_renewal_revenue",
      "members",
      "subscribers",
      "subscriber_movements",
    ],
  },
  {
    label: "Retention & plans",
    measures: [
      "cancellations",
      "subscriber_churn_rate",
      "nrr",
      "committed_nrr",
      "grr",
      "cohort_retention",
      "cohort_ltv",
      "net_expansion_mrr",
      "plan_moves",
      "arpa",
      "ltv",
    ],
  },
  {
    label: "Checkouts & sales",
    measures: [
      "checkouts",
      "checkout_conversion_rate",
      "sales",
      "sales_customers",
    ],
  },
  {
    label: "Payments & usage",
    measures: [
      "authorization_rate",
      "processing_error_rate",
      "merchant_refusal_rate",
      "rebill_rate",
      "dunning_recovery_rate",
      "recovered_subscriptions",
      "recovered_revenue",
      "refund_rate",
      "chargeback_rate",
      "credits_sold",
      "usage_charged",
      "usage_units",
      "active_customers",
    ],
  },
]

const CURATED_MEASURES = new Set(MEASURE_GROUPS.flatMap((g) => g.measures))

export const COHORT_MEASURES = new Set([
  "cohort_retention",
  "cohort_ltv",
  "cohort_members",
])
export const isCohortMeasure = (name: string) => COHORT_MEASURES.has(name)

// Draft is a query being built: its measures, whether it runs over time
// and at what grain, up to two dimensions to split by, and one filter.
export interface Draft {
  measures: string[]
  time: boolean
  grain: string
  dims: string[]
  filter?: { dim: string; values: string[] }
}

export function draftOf(query: QueryMetricsParams): Draft {
  const by = query.by ?? []
  const [dim, values] = Object.entries(query.filters ?? {}).find(
    ([d]) => d !== "currency"
  ) ?? [undefined, undefined]
  return {
    measures: query.measures,
    time: by.includes("time"),
    grain: query.grain || "auto",
    dims: by.filter((d) => d !== "time"),
    filter: dim && values ? { dim, values } : undefined,
  }
}

// queryOf is the query a draft asks, keeping base's range, comparison and
// the order and limit that still name what it groups.
export function queryOf(
  draft: Draft,
  base: QueryMetricsParams
): QueryMetricsParams {
  const by = [...(draft.time ? ["time"] : []), ...draft.dims]
  const filters: Record<string, string[]> = {}
  if (base.filters?.currency) filters.currency = base.filters.currency
  if (draft.filter?.values.length)
    filters[draft.filter.dim] = draft.filter.values
  const named = (o: { measure?: string; dimension?: string }) =>
    o.measure ? draft.measures.includes(o.measure) : by.includes(o.dimension!)
  const order = base.order?.every(named) ? base.order : undefined
  return {
    measures: draft.measures,
    by: by.length ? by : undefined,
    grain: draft.time ? draft.grain : undefined,
    range: base.range ?? { last: "30d" },
    filters: Object.keys(filters).length ? filters : undefined,
    order,
    limit: order ? base.limit : undefined,
    compare: base.compare,
  }
}

// FilterOption is one filter choice: what it reads as and the values it
// picks.
interface FilterOption {
  label: string
  values: string[]
}

// valuesQuery asks which values dim takes over range for measure, the
// largest first: an open dimension's choices.
function valuesQuery(
  measure: string,
  dim: string,
  range: MetricsRange
): QueryMetricsParams {
  return {
    measures: [measure],
    by: [dim],
    range,
    order: [{ measure, dir: "desc" }],
    limit: 100,
  }
}

// valuesIn are a result's values of dim, each once, in its order.
function valuesIn(result: MetricsResult, dim: string): string[] {
  const i = result.columns.findIndex((c) => c.name === dim)
  if (i < 0) return []
  return [...new Set(result.rows.map((row) => String(row[i] ?? "")))]
}

function Choice({
  id,
  value,
  items,
  onChange,
  label,
}: {
  id: string
  value: string
  items: { value: string; label: string }[]
  onChange: (value: string) => void
  label?: string
}) {
  return (
    <Select
      items={items}
      value={value}
      onValueChange={(next) => next && onChange(next)}
    >
      <SelectTrigger id={id} className="w-full" aria-label={label}>
        <SelectValue />
      </SelectTrigger>
      <SelectContent>
        {items.map((item) => (
          <SelectItem key={item.value} value={item.value}>
            {item.label}
          </SelectItem>
        ))}
      </SelectContent>
    </Select>
  )
}

function GroupedChoice({
  id,
  value,
  groups,
  onChange,
  label,
}: {
  id: string
  value: string
  groups: { label: string; items: { value: string; label: string }[] }[]
  onChange: (value: string) => void
  label?: string
}) {
  const items = groups.flatMap((g) => g.items)
  return (
    <Select
      items={items}
      value={value}
      onValueChange={(next) => next && onChange(next)}
    >
      <SelectTrigger id={id} className="w-full" aria-label={label}>
        <SelectValue />
      </SelectTrigger>
      <SelectContent>
        {groups.map((group, index) => (
          <React.Fragment key={group.label}>
            {index > 0 ? <SelectSeparator /> : null}
            <SelectGroup>
              <SelectLabel>{group.label}</SelectLabel>
              {group.items.map((item) => (
                <SelectItem key={item.value} value={item.value}>
                  {item.label}
                </SelectItem>
              ))}
            </SelectGroup>
          </React.Fragment>
        ))}
      </SelectContent>
    </Select>
  )
}

export function QueryBuilder({
  draft,
  onChange,
  registry,
  multiple = true,
  range,
  products,
}: {
  draft: Draft
  onChange: (draft: Draft) => void
  registry: Registry
  // multiple lets the draft chart more than one measure.
  multiple?: boolean
  // range is where an open dimension's choices are read; products are the
  // page's, which a product filter picks by name.
  range?: MetricsRange
  products?: MetricsPageProduct[]
}) {
  const { id: adminId } = useAdminUI()
  const { adminQueries } = useAdminServices()
  const isMerchantMeasure = (name: string) => {
    const m = registry.measure(name)
    return !!m && m.group !== "ops" && m.name !== "open_incidents"
  }
  const measureGroups = MEASURE_GROUPS.map((group) => ({
    label: group.label,
    items: group.measures
      .filter(isMerchantMeasure)
      .map((name) => ({ value: name, label: measureLabel(name) })),
  })).filter((group) => group.items.length > 0)
  // Keep any non-curated business measure already on a saved widget editable.
  const extras = [...new Set(draft.measures)].filter(
    (name) => !CURATED_MEASURES.has(name) && isMerchantMeasure(name)
  )
  if (extras.length > 0) {
    measureGroups.push({
      label: "Other",
      items: extras.map((name) => ({
        value: name,
        label: measureLabel(name),
      })),
    })
  }
  const measureItems = measureGroups.flatMap((g) => g.items)
  const dims = registry.dims(draft.measures).filter((d) => d !== "currency")
  const dimItems = [
    { value: NONE, label: "Nothing" },
    ...dims.map((d) => ({ value: d, label: measureLabel(d) })),
  ]
  const keep = (next: Draft): Draft => {
    // Dimensions and the filter follow the measures: one they no longer
    // share is dropped, and a measure read per a dimension (a balance per
    // account) is split by it. Untimed cohort measures cannot group by time.
    const shared = registry.dims(next.measures)
    const filter =
      next.filter && shared.includes(next.filter.dim) ? next.filter : undefined
    let dims = next.dims.filter((d) => shared.includes(d))
    for (const name of next.measures) {
      const per = registry.measure(name)?.per
      if (per && !dims.includes(per) && filter?.dim !== per)
        dims = [...dims, per]
    }
    const untimed = next.measures.some(isCohortMeasure)
    const time = untimed ? false : next.time
    if (
      untimed &&
      next.measures.some(
        (m) => m === "cohort_retention" || m === "cohort_ltv"
      ) &&
      dims.length === 0
    ) {
      dims = ["cohort", "months_since_start"].filter((d) => shared.includes(d))
    }
    return { ...next, time, dims, filter }
  }
  const setMeasure = (i: number, name: string) => {
    const measures = [...draft.measures]
    measures[i] = name
    onChange(keep({ ...draft, measures }))
  }
  const setDim = (i: number, dim: string) => {
    const next = [...draft.dims]
    if (dim === NONE) next.splice(i)
    else next[i] = dim
    onChange({ ...draft, dims: next.filter((d, j) => next.indexOf(d) === j) })
  }
  const filterDim = draft.filter?.dim
  const values = filterDim ? registry.values(draft.measures, filterDim) : null
  // An open dimension offers the values it takes over the range, a product
  // the page's products by name, a PSP its key, any other value in words.
  const open =
    filterDim && !values && !isProductDim(filterDim) && range
      ? valuesQuery(draft.measures[0], filterDim, range)
      : undefined
  const seen = useQuery({
    ...adminQueries.widgetMetrics(open),
    enabled: !!open && registry.loaded,
  })
  const pspKey = usePSPKeys(filterDim === "psp")
  const word = (dim: string, value: string) =>
    value === ""
      ? "(none)"
      : dim === "psp"
        ? pspKey(value)
        : dimValueLabel(dim, value)
  const options: FilterOption[] | null = !filterDim
    ? null
    : values
      ? values.map((v) => ({ label: word(filterDim, v), values: [v] }))
      : isProductDim(filterDim)
        ? (products ?? []).map((p) => ({
            label: p.archived ? `${p.name} (archived)` : p.name,
            values: filterDim === "product_group" ? [p.id] : p.product_ids,
          }))
        : open && seen.data
          ? valuesIn(seen.data, filterDim).map((v) => ({
              label: word(filterDim, v),
              values: [v],
            }))
          : null
  const describe = draft.measures
    .map((name) => registry.measure(name))
    .filter((m) => m !== undefined)

  return (
    <div className="flex flex-col gap-3">
      <div className="grid gap-2 sm:grid-cols-2">
        {draft.measures.map((name, i) => (
          <FormField
            key={i}
            htmlFor={adminId(`measure-${i}`)}
            label={i === 0 ? "Measure" : "And"}
          >
            <div className="flex gap-1">
              <GroupedChoice
                id={adminId(`measure-${i}`)}
                value={name}
                groups={measureGroups}
                onChange={(next) => setMeasure(i, next)}
              />
              {i > 0 ? (
                <Button
                  variant="ghost"
                  size="sm"
                  onClick={() =>
                    onChange(
                      keep({
                        ...draft,
                        measures: draft.measures.filter((_, j) => j !== i),
                      })
                    )
                  }
                >
                  Remove
                </Button>
              ) : null}
            </div>
          </FormField>
        ))}
      </div>
      {multiple && draft.measures.length < 4 ? (
        <Button
          variant="outline"
          size="sm"
          className="w-fit"
          onClick={() =>
            onChange(
              keep({
                ...draft,
                measures: [
                  ...draft.measures,
                  measureItems.find((m) => !draft.measures.includes(m.value))
                    ?.value ?? draft.measures[0],
                ],
              })
            )
          }
        >
          Add a measure
        </Button>
      ) : null}
      {describe.map((m) => (
        <p key={m.name} className="text-xs text-muted-foreground">
          <span className="font-medium">{measureLabel(m.name)}</span>:{" "}
          {m.description}
          {m.utc_days ? <> Days are UTC dates.</> : null}
        </p>
      ))}
      <div className="flex flex-wrap items-center gap-3">
        <div className="flex items-center gap-2">
          <Switch
            id={adminId("query-time")}
            checked={draft.time}
            disabled={draft.measures.some(isCohortMeasure)}
            onCheckedChange={(time) => onChange({ ...draft, time })}
          />
          <Label htmlFor={adminId("query-time")}>Over time</Label>
        </div>
        {draft.measures.some(isCohortMeasure) ? (
          <span className="text-xs text-muted-foreground">
            Cohort measures group by cohort month rather than time.
          </span>
        ) : null}
        {draft.time ? (
          <div className="w-36">
            <Choice
              id={adminId("query-grain")}
              label="Grain"
              value={draft.grain}
              items={GRAINS.map((g) => ({
                value: g,
                label: g === "auto" ? "Auto" : measureLabel(g),
              }))}
              onChange={(grain) => onChange({ ...draft, grain })}
            />
          </div>
        ) : null}
      </div>
      <div className="grid gap-2 sm:grid-cols-2">
        {[0, 1].map((i) =>
          i <= draft.dims.length ? (
            <FormField
              key={i}
              htmlFor={adminId(`query-dim-${i}`)}
              label={i === 0 ? "Split by" : "Then by"}
            >
              <Choice
                id={adminId(`query-dim-${i}`)}
                value={draft.dims[i] ?? NONE}
                items={dimItems}
                onChange={(dim) => setDim(i, dim)}
              />
            </FormField>
          ) : null
        )}
      </div>
      <div className="grid gap-2 sm:grid-cols-[12rem_1fr]">
        <FormField htmlFor={adminId("query-filter")} label="Only where">
          <Choice
            id={adminId("query-filter")}
            value={draft.filter?.dim ?? NONE}
            items={dimItems}
            onChange={(dim) =>
              onChange({
                ...draft,
                filter: dim === NONE ? undefined : { dim, values: [] },
              })
            }
          />
        </FormField>
        {draft.filter ? (
          options?.length ? (
            <div className="flex flex-wrap items-end gap-1">
              {options.map((option) => {
                const picked = draft.filter!.values
                const on = option.values.every((v) => picked.includes(v))
                return (
                  <Button
                    key={option.values.join(",")}
                    size="sm"
                    variant={on ? "secondary" : "outline"}
                    aria-pressed={on}
                    onClick={() =>
                      onChange({
                        ...draft,
                        filter: {
                          dim: draft.filter!.dim,
                          values: on
                            ? picked.filter((x) => !option.values.includes(x))
                            : [
                                ...picked,
                                ...option.values.filter(
                                  (v) => !picked.includes(v)
                                ),
                              ],
                        },
                      })
                    }
                  >
                    {option.label}
                  </Button>
                )
              })}
            </div>
          ) : (
            <FormField
              htmlFor={adminId("query-filter-values")}
              label="Values, comma separated"
            >
              <Input
                id={adminId("query-filter-values")}
                value={draft.filter.values.join(",")}
                onChange={(e) =>
                  onChange({
                    ...draft,
                    filter: {
                      dim: draft.filter!.dim,
                      values: e.target.value
                        .split(",")
                        .map((v) => v.trim())
                        .filter(Boolean),
                    },
                  })
                }
              />
            </FormField>
          )
        ) : null}
      </div>
    </div>
  )
}
