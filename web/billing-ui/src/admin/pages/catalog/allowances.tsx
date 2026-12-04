import { useMutation, useQuery } from "@tanstack/react-query"
import { useState } from "react"

import { useAdminServices } from "#orck/admin/context"
import { collectCursorPages } from "#orck/admin/lib/api/client"
import { Button } from "#orck/admin/components/ui/button"
import { Input } from "#orck/admin/components/ui/input"
import { useAdminUI } from "#orck/admin/ui-context"
import type { Allowance, ListPage, SetAllowanceParams, UsagePeriod } from "#orck/client/generated/wire"

interface AllowanceDraft {
  key: string
  meter: string
  unit: string
  amount: string
  usagePeriod: UsagePeriod
  revision: number
  overrun?: SetAllowanceParams["overrun"]
  rollover: boolean
  maxBalance: string
}

const newAllowance: AllowanceDraft = {
  key: "",
  meter: "",
  unit: "",
  amount: "",
  usagePeriod: { kind: "week" },
  revision: 0,
  rollover: false,
  maxBalance: "",
}

const ratedSpendMeter = "rated-spend"

const selectClass = "h-9 w-full rounded-md border bg-background px-2 text-sm"

export function CatalogAllowances({ writesAllowed }: { writesAllowed: boolean }) {
  const { text } = useAdminUI()
  const { api, queryRoot, adminQueries } = useAdminServices()
  const [draft, setDraft] = useState<AllowanceDraft>()
  const allowances = useQuery({
    queryKey: [...queryRoot(), "catalog", "allowances"],
    queryFn: ({ signal }) => collectCursorPages(
      (cursor) => api<ListPage<Allowance>>("/catalog/allowances", { query: { limit: 200, cursor }, signal }),
      signal,
    ),
  })
  const meters = useQuery({ ...adminQueries.allUsageMeters(), enabled: draft !== undefined })
  const save = useMutation({
    mutationFn: (value: AllowanceDraft) => {
      const body: SetAllowanceParams = {
        meter: value.meter,
        unit: value.unit || undefined,
        issue_after_reset: { amount: value.amount },
        usage_period: value.usagePeriod,
        overrun: value.overrun,
        rollover: value.rollover || undefined,
        max_balance: value.rollover ? value.maxBalance : undefined,
        expected_revision: value.revision,
      }
      return api<Allowance>(`/catalog/allowances/${encodeURIComponent(value.key)}`, { method: "PUT", body })
    },
    onSuccess: () => {
      setDraft(undefined)
      void allowances.refetch()
    },
  })
  const edit = (allowance?: Allowance) => {
    save.reset()
    setDraft(allowance ? {
      key: allowance.key,
      meter: allowance.meter,
      unit: allowance.unit,
      amount: allowance.issue_after_reset.amount,
      usagePeriod: allowance.usage_period,
      revision: allowance.revision,
      overrun: allowance.overrun,
      rollover: allowance.rollover,
      maxBalance: allowance.max_balance ?? "",
    } : newAllowance)
  }

  return (
    <section className="flex flex-col gap-3 border-t pt-4">
      <div className="flex items-center justify-between gap-3">
        <h2 className="text-lg font-semibold">{text("Allowances")}</h2>
        {writesAllowed && !draft && <Button variant="outline" onClick={() => edit()}>{text("Add allowance")}</Button>}
      </div>
      {allowances.isPending && <p>{text("Loading allowances…")}</p>}
      {allowances.error && <p role="alert">{allowances.error.message}</p>}
      {allowances.data?.length === 0 && <p className="text-sm text-muted-foreground">{text("No allowances are configured.")}</p>}
      {allowances.data?.map((allowance) => (
        <div key={allowance.key} className="flex items-center justify-between gap-3 py-1">
          <div>
            <div className="font-medium">{allowance.key}</div>
            <div className="text-sm text-muted-foreground">
              {allowance.issue_after_reset.amount} {allowance.unit} · {allowance.usage_period.kind}{allowance.rollover && ` · ${text("rolls over to")} ${allowance.max_balance}`} · {allowance.meter}
            </div>
          </div>
          {writesAllowed && <Button variant="ghost" onClick={() => edit(allowance)}>{text("Edit")}</Button>}
        </div>
      ))}
      {draft && (
        <form className="grid gap-3 rounded-md border p-3 sm:grid-cols-2" onSubmit={(event) => {
          event.preventDefault()
          save.mutate(draft)
        }}>
          <label className="grid gap-1 text-sm">
            {text("Allowance key")}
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
            {text("Amount")}
            <Input required pattern="[0-9]+" inputMode="numeric" value={draft.amount} onChange={(e) => setDraft({ ...draft, amount: e.target.value })} />
          </label>
          <label className="grid gap-1 text-sm">
            {text("Usage period")}
            <select className={selectClass} value={draft.usagePeriod.kind} onChange={(e) => setDraft({ ...draft, usagePeriod: { kind: e.target.value as UsagePeriod["kind"] } })}>
              <option value="week">{text("Calendar week (UTC)")}</option>
              <option value="month">{text("Calendar month (UTC)")}</option>
              {draft.usagePeriod.kind !== "week" && draft.usagePeriod.kind !== "month" && <option value={draft.usagePeriod.kind}>{draft.usagePeriod.kind}</option>}
            </select>
          </label>
          {draft.meter !== ratedSpendMeter && draft.usagePeriod.kind !== "rolling" && draft.usagePeriod.kind !== "rate" && (
            <label className="flex items-center gap-2 text-sm">
              <input type="checkbox" checked={draft.rollover} onChange={(e) => setDraft({ ...draft, rollover: e.target.checked })} />
              {text("Unspent refills roll over")}
            </label>
          )}
          {draft.rollover && (
            <label className="grid gap-1 text-sm">
              {text("Most it holds")}
              <Input required pattern="[0-9]+" inputMode="numeric" value={draft.maxBalance} onChange={(e) => setDraft({ ...draft, maxBalance: e.target.value })} />
            </label>
          )}
          {save.error && <p className="text-destructive sm:col-span-2" role="alert">{save.error.message}</p>}
          <div className="flex justify-end gap-2 sm:col-span-2">
            <Button type="button" variant="outline" onClick={() => setDraft(undefined)}>{text("Cancel")}</Button>
            <Button type="submit" disabled={save.isPending}>{text("Save allowance")}</Button>
          </div>
        </form>
      )}
    </section>
  )
}
