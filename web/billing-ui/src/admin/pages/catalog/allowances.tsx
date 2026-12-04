import { useMutation, useQuery } from "@tanstack/react-query"
import { useState } from "react"

import { useAdminServices } from "#orck/admin/context"
import { collectCursorPages } from "#orck/admin/lib/api/client"
import { Button } from "#orck/admin/components/ui/button"
import { Input } from "#orck/admin/components/ui/input"
import { useAdminUI } from "#orck/admin/ui-context"
import type { Allowance, AllowanceLevel, ListPage, SetAllowanceParams, UsagePeriod } from "#orck/client/generated/wire"

// What an allowance's amount counts: a meter's units, rated spend in a real
// currency, or credit in a declared unit.
type Spends = "meter" | "rated-spend" | "credit"

interface LevelDraft {
  by: "tier" | "entitlement"
  name: string
  amount: string
  maxRollover: string
  minRollover: string
}

interface AllowanceDraft {
  key: string
  spends: Spends
  meter: string
  amount: string
  levels: LevelDraft[]
  resets: boolean
  interval: string
  anchor: NonNullable<UsagePeriod["anchor"]>
  kind: NonNullable<UsagePeriod["kind"]>
  overage: NonNullable<SetAllowanceParams["overage"]>
  overrun: NonNullable<SetAllowanceParams["overrun"]>
  maxRollover: string
  minRollover: string
  preserveOverage: boolean
  revision: number
}

const newAllowance: AllowanceDraft = {
  key: "",
  spends: "meter",
  meter: "",
  amount: "",
  levels: [],
  resets: true,
  interval: "1 week",
  anchor: "calendar",
  kind: "fixed",
  overage: "refuse",
  overrun: "require_estimate",
  maxRollover: "",
  minRollover: "",
  preserveOverage: false,
  revision: 0,
}

const ratedSpendMeter = "rated-spend"

const intervals = ["1 minute", "1 hour", "1 day", "1 week", "1 month", "30 days", "billing_period"]

const selectClass = "h-9 w-full rounded-md border bg-background px-2 text-sm"

// amountPattern is the written form an amount of spends takes.
const amountPattern = (spends: Spends) => spends === "meter" ? "[0-9]+(\\.[0-9]+)?" : "[0-9]+(\\.[0-9]+)? [A-Za-z][A-Za-z0-9]*"

const amountPlaceholder = (spends: Spends) => ({ "meter": "10", "rated-spend": "100 USD", "credit": "10 CREDITS" })[spends]

// zero reads an empty or zero rollover amount as none.
const zero = (amount: string) => amount.trim() === "" || /^0+(\.0*)?( |$)/.test(amount.trim())

function spendsOf(allowance: Allowance): Spends {
  if (allowance.meter === null) return "credit"
  return allowance.meter === ratedSpendMeter ? "rated-spend" : "meter"
}

function levelDraft(level: AllowanceLevel): LevelDraft {
  return {
    by: level.tier !== null ? "tier" : "entitlement",
    name: level.tier ?? level.entitlement ?? "",
    amount: level.amount,
    maxRollover: level.max_rollover_amount ?? "",
    minRollover: level.min_rollover_amount ?? "",
  }
}

function levelParams(level: LevelDraft): AllowanceLevel {
  return {
    tier: level.by === "tier" ? level.name : null,
    entitlement: level.by === "entitlement" ? level.name : null,
    amount: level.amount,
    max_rollover_amount: level.maxRollover || null,
    min_rollover_amount: level.minRollover || null,
  }
}

function describePeriod(period: UsagePeriod | null, text: (message: string) => string): string {
  if (!period) return text("never resets")
  let out = period.interval
  if (period.anchor && period.anchor !== "calendar") out += ` ${text("from")} ${period.anchor}`
  if (period.kind && period.kind !== "fixed") out += ` ${period.kind}`
  return out
}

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
        meter: value.spends === "credit" ? undefined : value.spends === "rated-spend" ? ratedSpendMeter : value.meter,
        amount: value.amount,
        levels: value.levels.map(levelParams),
        usage_period: value.resets ? { interval: value.interval, anchor: value.anchor, kind: value.kind } : undefined,
        overage: value.overage,
        overrun: value.overrun,
        max_rollover_amount: value.maxRollover || undefined,
        min_rollover_amount: value.minRollover || undefined,
        preserve_overage_at_reset: value.preserveOverage || undefined,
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
      spends: spendsOf(allowance),
      meter: allowance.meter && allowance.meter !== ratedSpendMeter ? allowance.meter : "",
      amount: allowance.amount,
      levels: allowance.levels.map(levelDraft),
      resets: allowance.usage_period !== null,
      interval: allowance.usage_period?.interval ?? newAllowance.interval,
      anchor: allowance.usage_period?.anchor ?? "calendar",
      kind: allowance.usage_period?.kind ?? "fixed",
      overage: allowance.overage,
      overrun: allowance.overrun,
      maxRollover: zero(allowance.max_rollover_amount) ? "" : allowance.max_rollover_amount,
      minRollover: zero(allowance.min_rollover_amount) ? "" : allowance.min_rollover_amount,
      preserveOverage: allowance.preserve_overage_at_reset,
      revision: allowance.revision,
    } : newAllowance)
  }
  const setLevel = (i: number, level: Partial<LevelDraft>) => {
    if (!draft) return
    setDraft({ ...draft, levels: draft.levels.map((l, j) => j === i ? { ...l, ...level } : l) })
  }
  const moveLevel = (i: number, by: number) => {
    if (!draft) return
    const levels = [...draft.levels]
    const [level] = levels.splice(i, 1)
    levels.splice(i + by, 0, level)
    setDraft({ ...draft, levels })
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
              {allowance.amount} · {describePeriod(allowance.usage_period, text)}
              {allowance.levels.length > 0 && ` · ${allowance.levels.map((l) => `${l.tier ?? l.entitlement} ${l.amount}`).join(", ")}`}
              {!zero(allowance.max_rollover_amount) && ` · ${text("rolls over up to")} ${allowance.max_rollover_amount}`}
              {` · ${allowance.meter ?? text("credit")}`}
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
            {text("Spent by")}
            <select className={selectClass} value={draft.spends} onChange={(e) => setDraft({ ...draft, spends: e.target.value as Spends, meter: "" })}>
              <option value="meter">{text("A meter's count")}</option>
              <option value="rated-spend">{text("Rated spend (a spend cap)")}</option>
              <option value="credit">{text("Credit in a declared unit")}</option>
            </select>
          </label>
          {draft.spends === "meter" && (
            <label className="grid gap-1 text-sm">
              {text("Meter")}
              <select className={selectClass} required value={draft.meter} onChange={(e) => setDraft({ ...draft, meter: e.target.value })}>
                <option value="">{text("Choose a meter")}</option>
                {meters.data?.data.filter((m) => m.aggregation === "sum" || m.aggregation === "count").map((m) => <option key={m.key} value={m.key}>{m.key}</option>)}
              </select>
            </label>
          )}
          <label className="grid gap-1 text-sm">
            {text("Amount")}
            <Input required pattern={amountPattern(draft.spends)} placeholder={amountPlaceholder(draft.spends)} value={draft.amount} onChange={(e) => setDraft({ ...draft, amount: e.target.value })} />
          </label>
          <label className="flex items-center gap-2 text-sm">
            <input type="checkbox" checked={draft.resets} onChange={(e) => setDraft({ ...draft, resets: e.target.checked })} />
            {text("Resets each usage period")}
          </label>
          {draft.resets && (
            <>
              <label className="grid gap-1 text-sm">
                {text("Interval")}
                <Input required list="allowance-intervals" placeholder="1 week" value={draft.interval} onChange={(e) => setDraft({ ...draft, interval: e.target.value })} />
                <datalist id="allowance-intervals">{intervals.map((i) => <option key={i} value={i} />)}</datalist>
              </label>
              <label className="grid gap-1 text-sm">
                {text("Windows start")}
                <select className={selectClass} value={draft.anchor} onChange={(e) => setDraft({ ...draft, anchor: e.target.value as AllowanceDraft["anchor"] })}>
                  <option value="calendar">{text("On the UTC calendar")}</option>
                  <option value="subscription">{text("From the subscription's start")}</option>
                  <option value="first_use">{text("At the first use")}</option>
                </select>
              </label>
              <label className="grid gap-1 text-sm">
                {text("Window shape")}
                <select className={selectClass} value={draft.kind} onChange={(e) => setDraft({ ...draft, kind: e.target.value as AllowanceDraft["kind"] })}>
                  <option value="fixed">{text("Fixed")}</option>
                  <option value="rolling">{text("Rolling")}</option>
                  <option value="rate">{text("Rate (refills continuously)")}</option>
                </select>
              </label>
            </>
          )}
          <label className="grid gap-1 text-sm">
            {text("When used up")}
            <select className={selectClass} value={draft.overage} onChange={(e) => setDraft({ ...draft, overage: e.target.value as AllowanceDraft["overage"] })}>
              <option value="refuse">{text("Refuse")}</option>
            </select>
          </label>
          <label className="grid gap-1 text-sm">
            {text("A request that would cross it")}
            <select className={selectClass} value={draft.overrun} onChange={(e) => setDraft({ ...draft, overrun: e.target.value as AllowanceDraft["overrun"] })}>
              <option value="require_estimate">{text("Admitted only when its estimate fits")}</option>
              <option value="admit_while_positive">{text("Admitted while any remains")}</option>
            </select>
          </label>
          {draft.spends !== "rated-spend" && draft.kind === "fixed" && (
            <>
              <label className="grid gap-1 text-sm">
                {text("Carries over at most")}
                <Input pattern={amountPattern(draft.spends)} placeholder="0" value={draft.maxRollover} onChange={(e) => setDraft({ ...draft, maxRollover: e.target.value })} />
              </label>
              <label className="grid gap-1 text-sm">
                {text("Carries over at least")}
                <Input pattern={amountPattern(draft.spends)} placeholder="0" value={draft.minRollover} onChange={(e) => setDraft({ ...draft, minRollover: e.target.value })} />
              </label>
              <label className="flex items-center gap-2 text-sm">
                <input type="checkbox" checked={draft.preserveOverage} onChange={(e) => setDraft({ ...draft, preserveOverage: e.target.checked })} />
                {text("An overspend carries into the next period")}
              </label>
            </>
          )}
          <fieldset className="grid gap-2 sm:col-span-2">
            <legend className="text-sm font-medium">{text("Levels (the last one a customer qualifies for applies)")}</legend>
            {draft.levels.map((level, i) => (
              <div key={i} className="grid items-end gap-2 sm:grid-cols-[8rem_1fr_1fr_1fr_1fr_auto]">
                <label className="grid gap-1 text-sm">
                  {text("Qualifies by")}
                  <select className={selectClass} value={level.by} onChange={(e) => setLevel(i, { by: e.target.value as LevelDraft["by"] })}>
                    <option value="tier">{text("Trust tier")}</option>
                    <option value="entitlement">{text("Entitlement")}</option>
                  </select>
                </label>
                <label className="grid gap-1 text-sm">
                  {level.by === "tier" ? text("Tier, or higher") : text("Entitlement held")}
                  <Input required value={level.name} onChange={(e) => setLevel(i, { name: e.target.value })} />
                </label>
                <label className="grid gap-1 text-sm">
                  {text("Level amount")}
                  <Input required pattern={amountPattern(draft.spends)} placeholder={amountPlaceholder(draft.spends)} value={level.amount} onChange={(e) => setLevel(i, { amount: e.target.value })} />
                </label>
                <label className="grid gap-1 text-sm">
                  {text("Carries over at most")}
                  <Input pattern={amountPattern(draft.spends)} placeholder={text("as the base")} value={level.maxRollover} onChange={(e) => setLevel(i, { maxRollover: e.target.value })} />
                </label>
                <label className="grid gap-1 text-sm">
                  {text("Carries over at least")}
                  <Input pattern={amountPattern(draft.spends)} placeholder={text("as the base")} value={level.minRollover} onChange={(e) => setLevel(i, { minRollover: e.target.value })} />
                </label>
                <div className="flex gap-1">
                  <Button type="button" variant="ghost" disabled={i === 0} aria-label={text("Move level up")} onClick={() => moveLevel(i, -1)}>↑</Button>
                  <Button type="button" variant="ghost" disabled={i === draft.levels.length - 1} aria-label={text("Move level down")} onClick={() => moveLevel(i, 1)}>↓</Button>
                  <Button type="button" variant="ghost" aria-label={text("Remove level")} onClick={() => setDraft({ ...draft, levels: draft.levels.filter((_, j) => j !== i) })}>×</Button>
                </div>
              </div>
            ))}
            <div>
              <Button type="button" variant="outline" onClick={() => setDraft({ ...draft, levels: [...draft.levels, { by: "tier", name: "", amount: "", maxRollover: "", minRollover: "" }] })}>{text("Add level")}</Button>
            </div>
          </fieldset>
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
