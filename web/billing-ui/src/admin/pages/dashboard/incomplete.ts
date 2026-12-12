// Trailing incomplete/in-progress period detection and series-splitting helpers
// shared by KPI sparklines and full time-series charts.
import type { Pivoted } from "./lib"
import { calendarDate, FORECAST_MEASURES } from "./range"
import type { Registry } from "./registry"

export type IncompleteReason = "stale" | "in_progress"

export interface TrailingIncompleteOptions {
  // Provider staleness boundary (result.known_through), if any.
  incompleteFrom?: string | null
  // Exclusive range end ISO timestamp (result.range.to).
  rangeEnd?: string
  // Time bucket grain ("hour" | "day" | "week" | "month" | "quarter" | "year").
  grain?: string
  // Accounting IANA timezone (defaults to "UTC").
  timeZone?: string
  // Measures plotted in the chart or sparkline.
  measures?: string[]
  // Registry for reading measure class ("snapshot" vs flow/ratio/median).
  registry?: Pick<Registry, "measure">
  // Forward-looking forecast charts are never flagged as incomplete.
  isForecast?: boolean
  // Current instant override for deterministic testing.
  now?: Date | number
}

export interface TrailingIncomplete {
  // First incomplete bucket index, or -1 when every bucket is complete.
  index: number
  reason: IncompleteReason | null
  staleIndex: number
  inProgressIndex: number
}

const TAIL_SUFFIX = ":tail"
const DAY_MS = 86_400_000
const HOUR_MS = 3_600_000

export function tailKey(key: string): string {
  return `${key}${TAIL_SUFFIX}`
}

export function isTailKey(key: string): boolean {
  return key.endsWith(TAIL_SUFFIX)
}

export function stripTailKey(key: string): string {
  return isTailKey(key) ? key.slice(0, -TAIL_SUFFIX.length) : key
}

// isSnapshotOnly reports whether every plotted measure is a point-in-time
// snapshot (such as MRR or Members) whose live today reading is valid once
// synced rather than an accumulating partial flow.
export function isSnapshotOnly(
  measures: string[] | undefined,
  registry?: Pick<Registry, "measure">
): boolean {
  if (!measures || measures.length === 0 || !registry) return false
  return measures.every((m) => registry.measure(m)?.class === "snapshot")
}

// isAccumulatingFlowOnly reports whether every plotted measure is an
// accumulating additive or distinct flow count/sum (such as cash or new
// customers) that starts at 0 at midnight UTC. Rates, ratios, medians, and
// snapshots return false so real in-progress drops are never hidden flat.
export function isAccumulatingFlowOnly(
  measures: string[] | undefined,
  registry?: Pick<Registry, "measure">
): boolean {
  if (!measures || measures.length === 0 || !registry) return false
  return measures.every((m) => {
    const meta = registry.measure(m)
    if (!meta || meta.unit === "ratio") return false
    return meta.class === "additive" || meta.class === "distinct"
  })
}

// isForecastSeries reports whether a chart plots forward-looking forecast
// measures or explicitly runs over a forward ("next") horizon.
export function isForecastSeries(
  measures: string[] | undefined,
  isForecast?: boolean
): boolean {
  if (isForecast) return true
  if (!measures || measures.length === 0) return false
  return measures.every((m) => FORECAST_MEASURES.has(m))
}

// firstStaleBucketIndex returns the index of the first bucket whose interval
// [bucketStart, bucketEnd) extends past incompleteFrom (using numeric epoch ms
// so fractional-second timestamps compare accurately), or -1 when none does.
export function firstStaleBucketIndex(
  data: Pivoted["data"],
  incompleteFrom?: string | null,
  rangeEnd?: string
): number {
  if (!incompleteFrom || data.length === 0) return -1
  const incompleteMs = Date.parse(incompleteFrom)
  if (!Number.isFinite(incompleteMs)) return -1
  const endFallback = rangeEnd ? Date.parse(rangeEnd) : NaN
  for (let i = 0; i < data.length; i++) {
    const startMs = Date.parse(String(data[i].bucketISO ?? ""))
    if (!Number.isFinite(startMs)) continue
    if (startMs >= incompleteMs) return i
    const nextISO = data[i + 1]?.bucketISO
    const endMs = nextISO ? Date.parse(String(nextISO)) : endFallback
    if (Number.isFinite(endMs) && endMs > incompleteMs) return i
  }
  return -1
}

function inferGrain(data: Pivoted["data"]): string {
  if (data.length >= 2) {
    const prev = Date.parse(String(data[data.length - 2].bucketISO ?? ""))
    const last = Date.parse(String(data[data.length - 1].bucketISO ?? ""))
    const diff = last - prev
    if (Number.isFinite(diff) && diff > 0) {
      if (diff <= 4_500_000) return "hour"
      if (diff <= 130_000_000) return "day"
      if (diff <= 700_000_000) return "week"
      if (diff <= 3_000_000_000) return "month"
      if (diff <= 8_500_000_000) return "quarter"
      return "year"
    }
  }
  return "day"
}

function utcDayNumber(isoDate: string): number {
  const [y, m, d] = isoDate.split("-").map(Number)
  return Math.floor(Date.UTC(y, m - 1, d) / DAY_MS)
}

function isBucketInProgress(
  bucketISO: string,
  startMs: number,
  nowMs: number,
  nowDate: string,
  grain: string,
  timeZone: string
): boolean {
  if (nowMs < startMs) return false
  if (grain === "hour") return nowMs < startMs + HOUR_MS
  const bucketDate = calendarDate(bucketISO, timeZone)
  switch (grain) {
    case "day":
      return bucketDate === nowDate
    case "week": {
      const delta = utcDayNumber(nowDate) - utcDayNumber(bucketDate)
      return delta >= 0 && delta < 7
    }
    case "month":
      return bucketDate.slice(0, 7) === nowDate.slice(0, 7)
    case "quarter": {
      if (bucketDate.slice(0, 4) !== nowDate.slice(0, 4)) return false
      const bq = Math.floor((Number(bucketDate.slice(5, 7)) - 1) / 3)
      const nq = Math.floor((Number(nowDate.slice(5, 7)) - 1) / 3)
      return bq === nq
    }
    case "year":
      return bucketDate.slice(0, 4) === nowDate.slice(0, 4)
    default:
      return bucketDate === nowDate
  }
}

// firstInProgressBucketIndex returns the index of the first bucket containing
// now (whose natural calendar period has not finished yet), or -1 when all
// buckets have completed or the range ended in the past.
export function firstInProgressBucketIndex(
  data: Pivoted["data"],
  {
    rangeEnd,
    grain,
    timeZone,
    now,
  }: Pick<
    TrailingIncompleteOptions,
    "rangeEnd" | "grain" | "timeZone" | "now"
  > = {}
): number {
  if (data.length === 0) return -1
  const nowMs =
    typeof now === "number" ? now : (now ?? new Date()).getTime()
  if (!Number.isFinite(nowMs)) return -1
  const effectiveGrain = grain || inferGrain(data)
  if (effectiveGrain !== "hour" && rangeEnd) {
    const rangeEndMs = Date.parse(rangeEnd)
    if (Number.isFinite(rangeEndMs) && rangeEndMs <= nowMs) return -1
  }
  const tz = timeZone || "UTC"
  const nowDate = calendarDate(new Date(nowMs).toISOString(), tz)
  for (let i = 0; i < data.length; i++) {
    const iso = String(data[i].bucketISO ?? "")
    const startMs = Date.parse(iso)
    if (!Number.isFinite(startMs)) continue
    if (isBucketInProgress(iso, startMs, nowMs, nowDate, effectiveGrain, tz)) {
      return i
    }
  }
  return -1
}

// trailingIncomplete combines provider staleness (incompleteFrom) with
// in-progress calendar period detection for non-snapshot historical measures.
// Forecast charts are never flagged.
export function trailingIncomplete(
  data: Pivoted["data"],
  opts: TrailingIncompleteOptions = {}
): TrailingIncomplete {
  if (data.length === 0 || isForecastSeries(opts.measures, opts.isForecast)) {
    return { index: -1, reason: null, staleIndex: -1, inProgressIndex: -1 }
  }
  const staleIndex = firstStaleBucketIndex(
    data,
    opts.incompleteFrom,
    opts.rangeEnd
  )
  const inProgressIndex = isSnapshotOnly(opts.measures, opts.registry)
    ? -1
    : firstInProgressBucketIndex(data, opts)
  if (staleIndex < 0 && inProgressIndex < 0) {
    return { index: -1, reason: null, staleIndex: -1, inProgressIndex: -1 }
  }
  if (staleIndex >= 0 && (inProgressIndex < 0 || staleIndex <= inProgressIndex)) {
    return {
      index: staleIndex,
      reason: "stale",
      staleIndex,
      inProgressIndex,
    }
  }
  return {
    index: inProgressIndex,
    reason: "in_progress",
    staleIndex,
    inProgressIndex,
  }
}

export function trailingIncompleteIndex(
  data: Pivoted["data"],
  opts: TrailingIncompleteOptions = {}
): number {
  return trailingIncomplete(data, opts).index
}

export function inProgressLabel(grain?: string): string {
  switch (grain) {
    case "hour":
      return "Current hour · in progress"
    case "day":
      return "Today · in progress"
    case "week":
      return "Current week · in progress"
    case "month":
      return "Current month · in progress"
    case "quarter":
      return "Current quarter · in progress"
    case "year":
      return "Current year · in progress"
    default:
      return "In progress"
  }
}

function isFiniteNumber(value: unknown): value is number {
  return typeof value === "number" && Number.isFinite(value)
}

// splitSeriesTail partitions each series at incompleteIndex into its solid
// complete prefix (key) and a bridged dashed tail (tailKey(key)), leaving all
// exact wire fields intact for tooltips.
export function splitSeriesTail<T extends Record<string, unknown>>(
  data: T[],
  series: { key: string; connectNulls?: boolean }[],
  incompleteIndex: number
): T[] {
  if (incompleteIndex < 0 || incompleteIndex >= data.length || series.length === 0)
    return data
  const bridges = new Map<string, number>()
  for (const s of series) {
    let bridge = -1
    if (incompleteIndex > 0) {
      if (s.connectNulls) {
        for (let j = incompleteIndex - 1; j >= 0; j--) {
          if (isFiniteNumber(data[j][s.key])) {
            bridge = j
            break
          }
        }
      } else if (isFiniteNumber(data[incompleteIndex - 1][s.key])) {
        bridge = incompleteIndex - 1
      }
    }
    bridges.set(s.key, bridge)
  }
  return data.map((row, i) => {
    const out: Record<string, unknown> = { ...row }
    for (const s of series) {
      const tk = tailKey(s.key)
      if (i < incompleteIndex) {
        out[tk] = i === bridges.get(s.key) ? row[s.key] : null
      } else {
        out[s.key] = null
        out[tk] = row[s.key]
      }
    }
    return out as T
  })
}

// prepareSparklineData splits sparkline rows into solid complete points and a
// muted dashed tail. When holdLastComplete is true (accumulating additive flow
// sums only), the dashed tail holds the last complete point horizontally so an
// in-progress $0 day never draws a cliff drop or squashes the sparkline domain.
// For rates, ratios, and snapshots, actual in-progress values render as-is and
// explicit backend nulls stay null (never fabricated from the previous bucket).
export function prepareSparklineData(
  data: Record<string, number | string | null>[],
  series: { key: string }[],
  incompleteIndex: number,
  holdLastComplete: boolean
): {
  data: Record<string, number | string | null>[]
  hasTail: boolean
} {
  if (incompleteIndex < 0 || incompleteIndex >= data.length || series.length === 0)
    return { data, hasTail: false }
  const anchors = new Map<string, { index: number; value: number } | null>()
  for (const s of series) {
    let found: { index: number; value: number } | null = null
    for (let j = incompleteIndex - 1; j >= 0; j--) {
      const v = data[j][s.key]
      if (isFiniteNumber(v)) {
        found = { index: j, value: v }
        break
      }
    }
    anchors.set(s.key, found)
  }
  const next = data.map((row, i) => {
    const out: Record<string, number | string | null> = { ...row }
    for (const s of series) {
      const tk = tailKey(s.key)
      const anchor = anchors.get(s.key) ?? null
      if (i < incompleteIndex) {
        out[tk] = anchor && i === anchor.index ? anchor.value : null
      } else {
        out[s.key] = null
        const raw = row[s.key]
        if (anchor && holdLastComplete && isFiniteNumber(raw)) {
          out[tk] = anchor.value
        } else {
          out[tk] = isFiniteNumber(raw) ? raw : null
        }
      }
    }
    return out
  })
  return { data: next, hasTail: true }
}

// sparklineDomain fits a padded [low, high] Y-axis domain across the plotted
// keys (or [0, "auto"] when threshold lines are shown).
export function sparklineDomain(
  data: Record<string, number | string | null>[],
  keys: string[],
  hasThresholds: boolean
): [number, number] | [number, "auto"] {
  if (hasThresholds) return [0, "auto"]
  let min = Infinity
  let max = -Infinity
  for (const row of data) {
    for (const key of keys) {
      const v = row[key]
      if (isFiniteNumber(v)) {
        if (v < min) min = v
        if (v > max) max = v
      }
    }
  }
  if (!Number.isFinite(min) || !Number.isFinite(max)) return [0, "auto"]
  if (min === max) {
    if (min === 0) return [0, 1]
    const pad = Math.abs(min) * 0.1
    return [min - pad, max + pad]
  }
  const pad = (max - min) * 0.1
  const low = min >= 0 ? Math.max(0, min - pad) : min - pad
  return [low, max + pad]
}
