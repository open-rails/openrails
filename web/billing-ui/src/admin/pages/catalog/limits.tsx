import { useMutation, useQuery } from "@tanstack/react-query"
import { useState } from "react"

import { useAdminServices } from "#orck/admin/context"
import { collectCursorPages } from "#orck/admin/lib/api/client"
import { Button } from "#orck/admin/components/ui/button"
import { Input } from "#orck/admin/components/ui/input"
import { useAdminUI } from "#orck/admin/ui-context"
import type { Limit, LimitReset, ListPage, SetLimitParams } from "#orck/client/generated/wire"

interface LimitDraft {
  key: string
  audience: "product" | "tier"
  product: string
  tier: string
  meter: string
  unit: string
  capacity: string
  reset: LimitReset
  revision: number
  overrun?: SetLimitParams["overrun"]
}

const newLimit: LimitDraft = {
  key: "",
  audience: "product",
  product: "",
  tier: "",
  meter: "",
  unit: "",
  capacity: "",
  reset: { kind: "week" },
  revision: 0,
}

const ratedSpendMeter = "rated-spend"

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
  const products = useQuery({ ...adminQueries.allProducts(), enabled: draft?.audience === "product" })
  const meters = useQuery({ ...adminQueries.allUsageMeters(), enabled: draft !== undefined })
  const save = useMutation({
    mutationFn: (value: LimitDraft) => {
      const body: SetLimitParams = {
        product: value.audience === "product" ? value.product : undefined,
        tier: value.audience === "tier" ? value.tier : undefined,
        meter: value.meter,
        unit: value.unit || undefined,
        capacity: value.capacity,
        reset: value.reset,
        overrun: value.overrun,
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
      audience: limit.tier ? "tier" : "product",
      product: limit.product ?? "",
      tier: limit.tier ?? "",
      meter: limit.meter,
      unit: limit.unit,
      capacity: limit.capacity,
      reset: limit.reset,
      revision: limit.revision,
      overrun: limit.overrun,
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
              {limit.tier ? `${text("Customer tier")} ${limit.tier}` : limit.product} · {limit.capacity} {limit.unit} · {limit.reset.kind} · {limit.meter}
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
            {text("Applies to")}
            <select className={selectClass} value={draft.audience} onChange={(e) => setDraft({ ...draft, audience: e.target.value as LimitDraft["audience"] })}>
              <option value="product">{text("Product")}</option>
              <option value="tier">{text("Customer tier")}</option>
            </select>
          </label>
          {draft.audience === "product" ? (
            <label className="grid gap-1 text-sm">
              {text("Product")}
              <select className={selectClass} required value={draft.product} onChange={(e) => setDraft({ ...draft, product: e.target.value })}>
                <option value="">{text("Choose a product")}</option>
                {products.data?.data.filter((p) => p.key).map((p) => <option key={p.id} value={p.key ?? ""}>{p.display_name ?? p.key}</option>)}
              </select>
            </label>
          ) : (
            <label className="grid gap-1 text-sm">
              {text("Customer tier")}
              <Input required maxLength={64} placeholder="free" value={draft.tier} onChange={(e) => setDraft({ ...draft, tier: e.target.value })} />
            </label>
          )}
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
            {text("Allowance")}
            <Input required pattern="[0-9]+" inputMode="numeric" value={draft.capacity} onChange={(e) => setDraft({ ...draft, capacity: e.target.value })} />
          </label>
          <label className="grid gap-1 text-sm">
            {text("Window")}
            <select className={selectClass} value={draft.reset.kind} onChange={(e) => setDraft({ ...draft, reset: { kind: e.target.value as LimitReset["kind"] } })}>
              <option value="week">{text("Calendar week (UTC)")}</option>
              <option value="month">{text("Calendar month (UTC)")}</option>
              {draft.reset.kind !== "week" && draft.reset.kind !== "month" && <option value={draft.reset.kind}>{draft.reset.kind}</option>}
            </select>
          </label>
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
