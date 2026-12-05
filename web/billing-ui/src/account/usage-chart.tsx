import * as React from "react"

import { useMessages } from "#orck/i18n/context"

/** One bucket of a usage chart: its label and cost in major units. */
export interface UsagePoint {
  startsAt: string
  label: string
  value: number
  amount: string
  requests: number
}

function niceTicks(max: number): number[] {
  if (!Number.isFinite(max) || max <= 0) return [0, 1]
  const step = Math.pow(10, Math.floor(Math.log10(max / 4)))
  const scaled = max / 4 / step
  const niceStep =
    scaled <= 1 ? step : scaled <= 2 ? 2 * step : scaled <= 5 ? 5 * step : 10 * step
  const top = Math.ceil(max / niceStep) * niceStep
  const ticks: number[] = []
  for (let v = 0; v <= top + niceStep * 0.001; v += niceStep) {
    ticks.push(Number(v.toPrecision(12)))
  }
  return ticks
}

function formatAxisTick(value: number): string {
  if (Math.abs(value) >= 1_000_000) return `${(value / 1_000_000).toFixed(1)}M`
  if (Math.abs(value) >= 1_000) return `${(value / 1_000).toFixed(1)}k`
  return String(value)
}

// Picks evenly spaced X-axis label indices without colliding near the end.
function xLabelIndices(count: number, maxLabels = 6): Set<number> {
  const out = new Set<number>()
  if (count <= 0) return out
  if (count <= maxLabels) {
    for (let i = 0; i < count; i++) out.add(i)
    return out
  }
  const step = Math.ceil(count / maxLabels)
  const picked: number[] = []
  for (let i = 0; i < count; i += step) picked.push(i)
  const last = count - 1
  const prev = picked[picked.length - 1]
  if (prev !== last) {
    if (last - prev < Math.max(2, Math.ceil(step / 2))) {
      picked[picked.length - 1] = last
    } else {
      picked.push(last)
    }
  }
  for (const idx of picked) out.add(idx)
  return out
}

/** A usage series as bars; loaded lazily by UsagePanel. */
export default function UsageChart({
  data,
  money,
  requestsLabel,
}: {
  data: UsagePoint[]
  money: (amount: string) => string
  requestsLabel: string
}) {
  const { t } = useMessages()
  const [activeIndex, setActiveIndex] = React.useState<number | null>(null)
  const values = data.map((p) =>
    Number.isFinite(p.value) && p.value > 0 ? p.value : 0
  )
  const maxVal = values.reduce((a, b) => Math.max(a, b), 0)
  const ticks = niceTicks(maxVal)
  const top = ticks[ticks.length - 1] || 1
  const labelSet = React.useMemo(() => xLabelIndices(data.length), [data.length])
  const active = activeIndex !== null ? data[activeIndex] : undefined
  const count = Math.max(data.length, 1)

  return (
    <div
      className="relative flex h-full w-full flex-col select-none"
      role="region"
      aria-label={t("usage.chart")}
    >
      <div className="flex min-h-0 flex-1 items-stretch">
        {/* Y-axis ticks (HTML text so labels never distort across viewports) */}
        <div
          aria-hidden="true"
          className="relative w-14 shrink-0 pr-2 text-right text-[11px] leading-none text-muted-foreground tabular-nums"
        >
          {ticks.map((tick) => {
            const pct = (tick / top) * 100
            return (
              <span
                key={tick}
                style={{ bottom: `${pct}%` }}
                className="absolute right-2 translate-y-1/2 whitespace-nowrap"
              >
                {formatAxisTick(tick)}
              </span>
            )
          })}
        </div>

        {/* Plot area: horizontal gridlines + focusable bars */}
        <div className="relative min-w-0 flex-1">
          {ticks.map((tick) => {
            const pct = (tick / top) * 100
            return (
              <div
                key={tick}
                aria-hidden="true"
                style={{ bottom: `${pct}%` }}
                className="pointer-events-none absolute right-0 left-0 border-t border-border"
              />
            )
          })}

          <div className="relative z-1 flex h-full items-end">
            {data.map((point, index) => {
              const v = values[index]
              const heightPct = v > 0 ? Math.max(1.5, (v / top) * 100) : 0
              const isActive = activeIndex === index
              const summary = `${point.label}: ${money(point.amount)}, ${requestsLabel}: ${point.requests}`
              return (
                <button
                  key={point.startsAt}
                  type="button"
                  title={summary}
                  aria-label={summary}
                  onMouseEnter={() => setActiveIndex(index)}
                  onMouseLeave={() =>
                    setActiveIndex((prev) => (prev === index ? null : prev))
                  }
                  onFocus={() => setActiveIndex(index)}
                  onBlur={() =>
                    setActiveIndex((prev) => (prev === index ? null : prev))
                  }
                  className="group relative flex h-full min-w-0 flex-1 items-end justify-center px-0.5 outline-none focus-visible:bg-muted/60"
                >
                  {isActive && (
                    <span
                      aria-hidden="true"
                      className="pointer-events-none absolute inset-0 bg-muted/50"
                    />
                  )}
                  {heightPct > 0 && (
                    <span
                      aria-hidden="true"
                      style={{ height: `${heightPct}%` }}
                      className="relative z-1 w-full max-w-9 rounded-t-[3px] bg-primary"
                    />
                  )}
                </button>
              )
            })}
          </div>

          {active && activeIndex !== null && (
            <div
              role="tooltip"
              style={{
                left: `${Math.min(84, Math.max(16, ((activeIndex + 0.5) / count) * 100))}%`,
              }}
              className="pointer-events-none absolute top-2 z-10 grid -translate-x-1/2 gap-0.5 rounded-md border bg-popover px-2.5 py-1.5 text-xs text-popover-foreground shadow-md"
            >
              <span className="font-medium whitespace-nowrap">
                {active.label}
              </span>
              <span className="tabular-nums">{money(active.amount)}</span>
              <span className="text-muted-foreground tabular-nums">
                {requestsLabel}: {active.requests}
              </span>
            </div>
          )}
        </div>
      </div>

      {/* X-axis labels */}
      <div
        aria-hidden="true"
        className="relative ml-14 h-6 shrink-0 text-[11px] leading-none text-muted-foreground"
      >
        {data.map((point, index) => {
          if (!labelSet.has(index)) return null
          const pct = ((index + 0.5) / count) * 100
          const alignClass =
            index === 0
              ? "translate-x-0"
              : index === data.length - 1
                ? "-translate-x-full"
                : "-translate-x-1/2"
          return (
            <span
              key={point.startsAt}
              style={{ left: `${pct}%` }}
              className={`absolute top-2 whitespace-nowrap ${alignClass}`}
            >
              {point.label}
            </span>
          )
        })}
      </div>
    </div>
  )
}
