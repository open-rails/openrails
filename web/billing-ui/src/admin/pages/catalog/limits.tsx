import { useMutation, useQuery } from "@tanstack/react-query"
import { useState } from "react"

import { useAdminServices } from "#orck/admin/context"
import { collectCursorPages } from "#orck/admin/lib/api/client"
import { Button } from "#orck/admin/components/ui/button"
import { Input } from "#orck/admin/components/ui/input"
import { formatQuantity, quantityFromInput, quantityToInput } from "#orck/admin/lib/format"
import { useAdminUI } from "#orck/admin/ui-context"
import type { Limit, LimitReset, ListPage, SetLimitParams } from "#orck/client/generated/wire"

interface LimitDraft {
  key: string
  meter: string
  unit: string
  capacity: string
  reset: LimitReset
  revision: number
  overrun?: SetLimitParams["overrun"]
  rollover: boolean
  maxBalance: string
}

const newLimit: LimitDraft = {
  key: "",
  meter: "",
  unit: "",
  capacity: "",
  reset: { kind: "week" },
  revision: 0,
  rollover: false,
  maxBalance: "",
}

const ratedSpendMeter = "rated-spend"

// A named meter's capacity is micro-units on the wire, written in the unit; a
// rated-spend limit's is native units of its currency.
const quantityPattern = "[0-9]+(\\.[0-9]{1,6})?"

function capacityToInput(meter: string, value?: string | null): string {
  if (value === undefined || value === null) return ""
  return meter === ratedSpendMeter ? value : quantityToInput(value)
}

function capacityFromInput(meter: string, value: string, label: string): string {
  if (meter === ratedSpendMeter) return value
  const micro = quantityFromInput(value)
  if (micro === null) throw new Error(`${label} must be a number with at most 6 decimal places.`)
  return micro
}

function formatCapacity(meter: string, value?: string | null): string {
  return meter === ratedSpendMeter ? (value ?? "—") : formatQuantity(value)
}

const selectClass = "h-9 w-full rounded-md border bg-background px-2 text-sm"

export function CatalogLimits({ writesAllowed }: { writesAllowed: boolean }) {
  const { text } = useAdminUI()
  const { api, queryRoot, adminQueries } = useAdminServices()
  const [draft, setDraft] = useState<LimitDraft>()
  const limits = useQuery({
    queryKey: [...queryRoot(), "catalog", "limits"],
    queryFn: ({ signal }) => collectCursorPages(
      (cursor) => api<ListPage<Limit>>("/catalog/limits", { query: { limit: 200, cursor }, signal }),
      signal,
    ),
  })
  const meters = useQuery({ ...adminQueries.allUsageMeters(), enabled: draft !== undefined })
  const save = useMutation({
    mutationFn: (value: LimitDraft) => {
      const body: SetLimitParams = {
        meter: value.meter,
        unit: value.unit || undefined,
        capacity: capacityFromInput(value.meter, value.capacity, "Capacity"),
        reset: value.reset,
        overrun: value.overrun,
        rollover: value.rollover || undefined,
        max_balance: value.rollover ? capacityFromInput(value.meter, value.maxBalance, "Most it holds") : undefined,
        expected_revision: value.revision,
      }
      return api<Limit>(`/catalog/limits/${encodeURIComponent(value.key)}`, { method: "PUT", body })
    },
    onSuccess: () => {
      setDraft(undefined)
      void limits.refetch()
    },
  })
  const edit = (limit?: Limit) => {
    save.reset()
    setDraft(limit ? {
      key: limit.key,
      meter: limit.meter,
      unit: limit.unit,
      capacity: capacityToInput(limit.meter, limit.capacity),
      reset: limit.reset,
      revision: limit.revision,
      overrun: limit.overrun,
      rollover: limit.rollover,
      maxBalance: capacityToInput(limit.meter, limit.max_balance),
    } : newLimit)
  }

  return (
    <section className="flex flex-col gap-3 border-t pt-4">
      <div className="flex items-center justify-between gap-3">
        <h2 className="text-lg font-semibold">{text("Usage limits")}</h2>
        {writesAllowed && !draft && <Button variant="outline" onClick={() => edit()}>{text("Add limit")}</Button>}
      </div>
      {limits.isPending && <p>{text("Loading usage limits…")}</p>}
      {limits.error && <p role="alert">{limits.error.message}</p>}
      {limits.data?.length === 0 && <p className="text-sm text-muted-foreground">{text("No usage limits are configured.")}</p>}
      {limits.data?.map((limit) => (
        <div key={limit.key} className="flex items-center justify-between gap-3 py-1">
          <div>
            <div className="font-medium">{limit.key}</div>
            <div className="text-sm text-muted-foreground">
              {formatCapacity(limit.meter, limit.capacity)} {limit.unit} · {limit.reset.kind}{limit.rollover && ` · ${text("rolls over to")} ${formatCapacity(limit.meter, limit.max_balance)}`} · {limit.meter}
            </div>
          </div>
          {writesAllowed && <Button variant="ghost" onClick={() => edit(limit)}>{text("Edit")}</Button>}
        </div>
      ))}
      {draft && (
        <form className="grid gap-3 rounded-md border p-3 sm:grid-cols-2" onSubmit={(event) => {
          event.preventDefault()
          save.mutate(draft)
        }}>
          <label className="grid gap-1 text-sm">
            {text("Limit key")}
            <Input required pattern="[a-z][a-z0-9_-]{0,63}" readOnly={draft.revision > 0} value={draft.key} onChange={(e) => setDraft({ ...draft, key: e.target.value })} />
          </label>
          <label className="grid gap-1 text-sm">
            {text("Meter")}
            <select className={selectClass} required value={draft.meter} onChange={(e) => setDraft({ ...draft, meter: e.target.value, unit: "" })}>
              <option value="">{text("Choose a meter")}</option>
              <option value={ratedSpendMeter}>{text("Rated spend")}</option>
              {meters.data?.data.filter((m) => m.aggregation === "sum" || m.aggregation === "count").map((m) => <option key={m.key} value={m.key}>{m.key}</option>)}
            </select>
          </label>
          <label className="grid gap-1 text-sm">
            {text("Unit")}
            <Input required={draft.meter === ratedSpendMeter} placeholder={draft.meter === ratedSpendMeter ? "USD" : draft.meter.replaceAll("-", "_")} value={draft.unit} onChange={(e) => setDraft({ ...draft, unit: e.target.value })} />
          </label>
          <label className="grid gap-1 text-sm">
            {text("Capacity")}
            <Input required pattern={draft.meter === ratedSpendMeter ? "[0-9]+" : quantityPattern} inputMode={draft.meter === ratedSpendMeter ? "numeric" : "decimal"} value={draft.capacity} onChange={(e) => setDraft({ ...draft, capacity: e.target.value })} />
          </label>
          <label className="grid gap-1 text-sm">
            {text("Window")}
            <select className={selectClass} value={draft.reset.kind} onChange={(e) => setDraft({ ...draft, reset: { kind: e.target.value as LimitReset["kind"] } })}>
              <option value="week">{text("Calendar week (UTC)")}</option>
              <option value="month">{text("Calendar month (UTC)")}</option>
              {draft.reset.kind !== "week" && draft.reset.kind !== "month" && <option value={draft.reset.kind}>{draft.reset.kind}</option>}
            </select>
          </label>
          {draft.meter !== ratedSpendMeter && draft.reset.kind !== "rolling" && draft.reset.kind !== "rate" && (
            <label className="flex items-center gap-2 text-sm">
              <input type="checkbox" checked={draft.rollover} onChange={(e) => setDraft({ ...draft, rollover: e.target.checked })} />
              {text("Unspent refills roll over")}
            </label>
          )}
          {draft.rollover && (
            <label className="grid gap-1 text-sm">
              {text("Most it holds")}
              <Input required pattern={quantityPattern} inputMode="decimal" value={draft.maxBalance} onChange={(e) => setDraft({ ...draft, maxBalance: e.target.value })} />
            </label>
          )}
          {save.error && <p className="text-destructive sm:col-span-2" role="alert">{save.error.message}</p>}
          <div className="flex justify-end gap-2 sm:col-span-2">
            <Button type="button" variant="outline" onClick={() => setDraft(undefined)}>{text("Cancel")}</Button>
            <Button type="submit" disabled={save.isPending}>{text("Save limit")}</Button>
          </div>
        </form>
      )}
    </section>
  )
}
