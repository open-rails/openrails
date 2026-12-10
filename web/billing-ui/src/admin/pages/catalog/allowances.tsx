import { useMutation, useQuery } from "@tanstack/react-query"
import { useState } from "react"

import { useAdminServices } from "#orba/context"
import { collectCursorPages } from "#orba/lib/api/client"
import { Button } from "#orba/components/ui/button"
import { Input } from "#orba/components/ui/input"
import { Label } from "#orba/components/ui/label"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "#orba/components/ui/select"
import { Switch } from "#orba/components/ui/switch"
import { useAdminUI } from "#orba/ui-context"
import type {
  Allowance,
  AllowanceLevel,
  ListPage,
  SetAllowanceParams,
  UsagePeriod,
} from "#orck/wire"

// What an allowance's amount counts: a meter's units, rated spend in a real
// currency, or credit in a declared unit.
type Spends = "meter" | "rated-spend" | "credit"

interface LevelDraft {
  entitlement: string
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
  kind: "fixed",
  overage: "refuse",
  overrun: "require_estimate",
  maxRollover: "",
  minRollover: "",
  preserveOverage: false,
  revision: 0,
}

const ratedSpendMeter = "rated-spend"

const intervals = [
  "1 minute",
  "1 hour",
  "1 day",
  "1 week",
  "1 month",
  "30 days",
  "billing_period",
]

// amountPattern is the written form an amount of spends takes.
const amountPattern = (spends: Spends) =>
  spends === "meter"
    ? "[0-9]+(\\.[0-9]+)?"
    : "[0-9]+(\\.[0-9]+)? [A-Za-z][A-Za-z0-9]*"

const amountPlaceholder = (spends: Spends) =>
  ({ meter: "10", "rated-spend": "100 USD", credit: "10 CREDITS" })[spends]

// zero reads an empty or zero rollover amount as none.
const zero = (amount: string) =>
  amount.trim() === "" || /^0+(\.0*)?( |$)/.test(amount.trim())

function spendsOf(allowance: Allowance): Spends {
  if (allowance.meter === null) return "credit"
  return allowance.meter === ratedSpendMeter ? "rated-spend" : "meter"
}

function levelDraft(level: AllowanceLevel): LevelDraft {
  return {
    entitlement: level.entitlement,
    amount: level.amount,
    maxRollover: level.max_rollover_amount ?? "",
    minRollover: level.min_rollover_amount ?? "",
  }
}

function levelParams(level: LevelDraft): AllowanceLevel {
  return {
    entitlement: level.entitlement,
    amount: level.amount,
    max_rollover_amount: level.maxRollover || null,
    min_rollover_amount: level.minRollover || null,
  }
}

function describePeriod(period: UsagePeriod | null): string {
  if (!period) return "never resets"
  let out = period.interval
  if (period.kind && period.kind !== "fixed") out += ` ${period.kind}`
  return out
}

export function CatalogAllowances({
  writesAllowed,
}: {
  writesAllowed: boolean
}) {
  const { id: adminId } = useAdminUI()
  const { api, queryRoot, adminQueries } = useAdminServices()
  const [draft, setDraft] = useState<AllowanceDraft>()
  const [formError, setFormError] = useState<string | null>(null)
  const allowances = useQuery({
    queryKey: [...queryRoot(), "catalog", "allowances"],
    queryFn: ({ signal }) =>
      collectCursorPages(
        (cursor) =>
          api<ListPage<Allowance>>("/allowances", {
            query: { limit: 200, cursor },
            signal,
          }),
        signal
      ),
  })
  const meters = useQuery({
    ...adminQueries.allUsageMeters(),
    enabled: draft !== undefined,
  })
  const save = useMutation({
    mutationFn: (value: AllowanceDraft) => {
      const body: SetAllowanceParams = {
        meter:
          value.spends === "credit"
            ? undefined
            : value.spends === "rated-spend"
              ? ratedSpendMeter
              : value.meter,
        amount: value.amount,
        levels: value.levels.map(levelParams),
        usage_period: value.resets
          ? { interval: value.interval, kind: value.kind }
          : undefined,
        overage: value.overage,
        overrun: value.overrun,
        max_rollover_amount: value.maxRollover || undefined,
        min_rollover_amount: value.minRollover || undefined,
        preserve_overage_at_reset: value.preserveOverage || undefined,
        expected_revision: value.revision,
      }
      return api<Allowance>(`/allowances/${encodeURIComponent(value.key)}`, {
        method: "PUT",
        body,
      })
    },
    onSuccess: () => {
      setDraft(undefined)
      setFormError(null)
      void allowances.refetch()
    },
  })
  const edit = (allowance?: Allowance) => {
    save.reset()
    setFormError(null)
    setDraft(
      allowance
        ? {
            key: allowance.key,
            spends: spendsOf(allowance),
            meter:
              allowance.meter && allowance.meter !== ratedSpendMeter
                ? allowance.meter
                : "",
            amount: allowance.amount,
            levels: allowance.levels.map(levelDraft),
            resets: allowance.usage_period !== null,
            interval: allowance.usage_period?.interval ?? newAllowance.interval,
            kind: allowance.usage_period?.kind ?? "fixed",
            overage: allowance.overage,
            overrun: allowance.overrun,
            maxRollover: zero(allowance.max_rollover_amount)
              ? ""
              : allowance.max_rollover_amount,
            minRollover: zero(allowance.min_rollover_amount)
              ? ""
              : allowance.min_rollover_amount,
            preserveOverage: allowance.preserve_overage_at_reset,
            revision: allowance.revision,
          }
        : newAllowance
    )
  }
  const setLevel = (i: number, level: Partial<LevelDraft>) => {
    if (!draft) return
    setDraft({
      ...draft,
      levels: draft.levels.map((l, j) => (j === i ? { ...l, ...level } : l)),
    })
  }
  const moveLevel = (i: number, by: number) => {
    if (!draft) return
    const levels = [...draft.levels]
    const [level] = levels.splice(i, 1)
    levels.splice(i + by, 0, level)
    setDraft({ ...draft, levels })
  }

  const spendsItems = [
    { value: "meter", label: "A meter's count" },
    { value: "rated-spend", label: "Rated spend (a spend cap)" },
    { value: "credit", label: "Credit in a declared unit" },
  ]
  const meterItems = (meters.data?.data ?? [])
    .filter((m) => m.aggregation === "sum" || m.aggregation === "count")
    .map((m) => ({ value: m.key, label: m.key }))
  const kindItems = [
    { value: "fixed", label: "Fixed" },
    { value: "rolling", label: "Rolling" },
    { value: "rate", label: "Rate (refills continuously)" },
  ]
  const overrunItems = [
    {
      value: "require_estimate",
      label: "Admitted only when its estimate fits",
    },
    {
      value: "admit_while_positive",
      label: "Admitted while any remains",
    },
  ]

  return (
    <section className="flex flex-col gap-3 border-t pt-4">
      <div className="flex items-center justify-between gap-3">
        <h2 className="text-lg font-semibold">Allowances</h2>
        {writesAllowed && !draft && (
          <Button variant="outline" onClick={() => edit()}>
            Add allowance
          </Button>
        )}
      </div>
      {allowances.isPending && <p>Loading allowances…</p>}
      {allowances.error && <p role="alert">{allowances.error.message}</p>}
      {allowances.data?.length === 0 && (
        <p className="text-sm text-muted-foreground">
          No allowances are configured.
        </p>
      )}
      {allowances.data?.map((allowance) => (
        <div
          key={allowance.key}
          className="flex items-center justify-between gap-3 py-1"
        >
          <div>
            <div className="font-medium">{allowance.key}</div>
            <div className="text-sm text-muted-foreground">
              {allowance.amount} · {describePeriod(allowance.usage_period)}
              {allowance.levels.length > 0 &&
                ` · ${allowance.levels.map((l) => `${l.entitlement} ${l.amount}`).join(", ")}`}
              {!zero(allowance.max_rollover_amount) &&
                ` · rolls over up to ${allowance.max_rollover_amount}`}
              {` · ${allowance.meter ?? "credit"}`}
            </div>
          </div>
          {writesAllowed && (
            <Button variant="ghost" onClick={() => edit(allowance)}>
              Edit
            </Button>
          )}
        </div>
      ))}
      {draft && (
        <form
          className="grid gap-3 rounded-md border p-3 sm:grid-cols-2"
          onSubmit={(event) => {
            event.preventDefault()
            if (draft.spends === "meter" && !draft.meter) {
              setFormError("Choose a meter")
              return
            }
            setFormError(null)
            save.mutate(draft)
          }}
        >
          <label className="grid gap-1 text-sm">
            Allowance key
            <Input
              required
              pattern="[a-z][a-z0-9_-]{0,63}"
              readOnly={draft.revision > 0}
              value={draft.key}
              onChange={(e) => setDraft({ ...draft, key: e.target.value })}
            />
          </label>
          <div className="grid gap-1 text-sm">
            <Label htmlFor={adminId("allowance-spends")}>Spent by</Label>
            <Select
              items={spendsItems}
              value={draft.spends}
              onValueChange={(value) => {
                if (!value) return
                setFormError(null)
                setDraft({ ...draft, spends: value as Spends, meter: "" })
              }}
            >
              <SelectTrigger
                id={adminId("allowance-spends")}
                className="w-full"
              >
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {spendsItems.map((item) => (
                  <SelectItem key={item.value} value={item.value}>
                    {item.label}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </div>
          {draft.spends === "meter" && (
            <div className="grid gap-1 text-sm">
              <Label htmlFor={adminId("allowance-meter")}>Meter</Label>
              <Select
                items={meterItems}
                value={draft.meter || null}
                onValueChange={(value) => {
                  setFormError(null)
                  setDraft({ ...draft, meter: value ?? "" })
                }}
              >
                <SelectTrigger
                  id={adminId("allowance-meter")}
                  className="w-full"
                  aria-invalid={Boolean(formError && !draft.meter) || undefined}
                >
                  <SelectValue placeholder="Choose a meter" />
                </SelectTrigger>
                <SelectContent>
                  {meterItems.map((item) => (
                    <SelectItem key={item.value} value={item.value}>
                      {item.label}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>
          )}
          <label className="grid gap-1 text-sm">
            Amount
            <Input
              required
              pattern={amountPattern(draft.spends)}
              placeholder={amountPlaceholder(draft.spends)}
              value={draft.amount}
              onChange={(e) => setDraft({ ...draft, amount: e.target.value })}
            />
          </label>
          <div className="flex items-center gap-2 text-sm">
            <Switch
              id={adminId("allowance-resets")}
              checked={draft.resets}
              onCheckedChange={(checked) =>
                setDraft({ ...draft, resets: checked })
              }
            />
            <Label htmlFor={adminId("allowance-resets")}>
              Resets each usage period
            </Label>
          </div>
          {draft.resets && (
            <>
              <label className="grid gap-1 text-sm">
                Interval
                <Input
                  required
                  list={adminId("allowance-intervals")}
                  placeholder="1 week"
                  value={draft.interval}
                  onChange={(e) =>
                    setDraft({ ...draft, interval: e.target.value })
                  }
                />
                <datalist id={adminId("allowance-intervals")}>
                  {intervals.map((i) => (
                    <option key={i} value={i} />
                  ))}
                </datalist>
              </label>
              <div className="grid gap-1 text-sm">
                <Label htmlFor={adminId("allowance-kind")}>Window shape</Label>
                <Select
                  items={kindItems}
                  value={draft.kind}
                  onValueChange={(value) => {
                    if (!value) return
                    setDraft({
                      ...draft,
                      kind: value as AllowanceDraft["kind"],
                    })
                  }}
                >
                  <SelectTrigger
                    id={adminId("allowance-kind")}
                    className="w-full"
                  >
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    {kindItems.map((item) => (
                      <SelectItem key={item.value} value={item.value}>
                        {item.label}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              </div>
            </>
          )}
          <div className="grid gap-1 text-sm">
            <span className="font-medium">When used up</span>
            <p className="flex min-h-8 items-center text-muted-foreground">
              Refuse — further requests are refused once the allowance is
              exhausted.
            </p>
          </div>
          <div className="grid gap-1 text-sm">
            <Label htmlFor={adminId("allowance-overrun")}>
              A request that would cross it
            </Label>
            <Select
              items={overrunItems}
              value={draft.overrun}
              onValueChange={(value) => {
                if (!value) return
                setDraft({
                  ...draft,
                  overrun: value as AllowanceDraft["overrun"],
                })
              }}
            >
              <SelectTrigger
                id={adminId("allowance-overrun")}
                className="w-full"
              >
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {overrunItems.map((item) => (
                  <SelectItem key={item.value} value={item.value}>
                    {item.label}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </div>
          {draft.spends !== "rated-spend" && draft.kind === "fixed" && (
            <>
              <label className="grid gap-1 text-sm">
                Carries over at most
                <Input
                  pattern={amountPattern(draft.spends)}
                  placeholder="0"
                  value={draft.maxRollover}
                  onChange={(e) =>
                    setDraft({ ...draft, maxRollover: e.target.value })
                  }
                />
              </label>
              <label className="grid gap-1 text-sm">
                Carries over at least
                <Input
                  pattern={amountPattern(draft.spends)}
                  placeholder="0"
                  value={draft.minRollover}
                  onChange={(e) =>
                    setDraft({ ...draft, minRollover: e.target.value })
                  }
                />
              </label>
              <div className="flex items-center gap-2 text-sm">
                <Switch
                  id={adminId("allowance-preserve-overage")}
                  checked={draft.preserveOverage}
                  onCheckedChange={(checked) =>
                    setDraft({ ...draft, preserveOverage: checked })
                  }
                />
                <Label htmlFor={adminId("allowance-preserve-overage")}>
                  An overspend carries into the next period
                </Label>
              </div>
            </>
          )}
          <fieldset className="grid gap-2 sm:col-span-2">
            <legend className="text-sm font-medium">
              Levels (the last one a customer qualifies for applies)
            </legend>
            {draft.levels.map((level, i) => (
              <div
                key={i}
                className="grid items-end gap-2 sm:grid-cols-[1fr_1fr_1fr_1fr_auto]"
              >
                <label className="grid gap-1 text-sm">
                  Entitlement held
                  <Input
                    required
                    value={level.entitlement}
                    onChange={(e) =>
                      setLevel(i, { entitlement: e.target.value })
                    }
                  />
                </label>
                <label className="grid gap-1 text-sm">
                  Level amount
                  <Input
                    required
                    pattern={amountPattern(draft.spends)}
                    placeholder={amountPlaceholder(draft.spends)}
                    value={level.amount}
                    onChange={(e) => setLevel(i, { amount: e.target.value })}
                  />
                </label>
                <label className="grid gap-1 text-sm">
                  Carries over at most
                  <Input
                    pattern={amountPattern(draft.spends)}
                    placeholder="as the base"
                    value={level.maxRollover}
                    onChange={(e) =>
                      setLevel(i, { maxRollover: e.target.value })
                    }
                  />
                </label>
                <label className="grid gap-1 text-sm">
                  Carries over at least
                  <Input
                    pattern={amountPattern(draft.spends)}
                    placeholder="as the base"
                    value={level.minRollover}
                    onChange={(e) =>
                      setLevel(i, { minRollover: e.target.value })
                    }
                  />
                </label>
                <div className="flex gap-1">
                  <Button
                    type="button"
                    variant="ghost"
                    disabled={i === 0}
                    aria-label="Move level up"
                    onClick={() => moveLevel(i, -1)}
                  >
                    ↑
                  </Button>
                  <Button
                    type="button"
                    variant="ghost"
                    disabled={i === draft.levels.length - 1}
                    aria-label="Move level down"
                    onClick={() => moveLevel(i, 1)}
                  >
                    ↓
                  </Button>
                  <Button
                    type="button"
                    variant="ghost"
                    aria-label="Remove level"
                    onClick={() =>
                      setDraft({
                        ...draft,
                        levels: draft.levels.filter((_, j) => j !== i),
                      })
                    }
                  >
                    ×
                  </Button>
                </div>
              </div>
            ))}
            <div>
              <Button
                type="button"
                variant="outline"
                onClick={() =>
                  setDraft({
                    ...draft,
                    levels: [
                      ...draft.levels,
                      {
                        entitlement: "",
                        amount: "",
                        maxRollover: "",
                        minRollover: "",
                      },
                    ],
                  })
                }
              >
                Add level
              </Button>
            </div>
          </fieldset>
          {(formError || save.error) && (
            <p className="text-sm text-destructive sm:col-span-2" role="alert">
              {formError ?? save.error?.message}
            </p>
          )}
          <div className="flex justify-end gap-2 sm:col-span-2">
            <Button
              type="button"
              variant="outline"
              onClick={() => {
                setFormError(null)
                setDraft(undefined)
              }}
            >
              Cancel
            </Button>
            <Button type="submit" disabled={save.isPending}>
              Save allowance
            </Button>
          </div>
        </form>
      )}
    </section>
  )
}
