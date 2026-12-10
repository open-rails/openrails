import { useRef, useState } from "react"
import { HugeiconsIcon } from "@hugeicons/react"
import { Calendar01Icon } from "@hugeicons/core-free-icons"
// Range picker for the dashboard and its reports: the presets, or a custom
// start and end date. The choice lives in the URL, so a link shows the same
// range.
import { Button } from "#orba/components/ui/button"
import { Input } from "#orba/components/ui/input"
import {
  Popover,
  PopoverContent,
  PopoverTrigger,
} from "#orba/components/ui/popover"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "#orba/components/ui/select"

import {
  DEFAULT_PRESET,
  RANGE_PRESETS,
  forecastSpanLabel,
  rangeLabel,
  type CalendarRange,
} from "./range"
import { useDashboardRange } from "./use-range"

const CUSTOM = "custom"

export function RangePicker({ dates }: { dates?: CalendarRange }) {
  const [range, setRange] = useDashboardRange()
  const [customOpen, setCustomOpen] = useState(false)
  // A host router can publish its new URL after the next input edit. Read
  // both live fields; the committed URL key resets them on back/forward.
  const startInput = useRef<HTMLInputElement>(null)
  const endInput = useRef<HTMLInputElement>(null)
  const custom = "from" in range
  const shown = "from" in range ? range : dates
  const extraPreset =
    !custom && !RANGE_PRESETS.some((p) => p.value === range.preset)
      ? [
          {
            value: range.preset,
            label: `Last ${forecastSpanLabel(range.preset)}`,
          },
        ]
      : []
  const items = [
    ...RANGE_PRESETS.map((p) => ({ value: p.value, label: p.label })),
    ...extraPreset,
    { value: CUSTOM, label: "Custom range" },
  ]
  return (
    <div className="flex flex-wrap items-center gap-2">
      {!custom && shown && (
        <span
          className="hidden text-sm text-muted-foreground tabular-nums sm:inline"
          aria-live="polite"
        >
          {rangeLabel(shown)}
        </span>
      )}
      <Select
        items={items}
        value={custom ? CUSTOM : range.preset}
        onValueChange={(next) => {
          if (!next) return
          if (next === CUSTOM) {
            if (shown) {
              setRange(shown)
              setCustomOpen(true)
            }
          } else {
            setCustomOpen(false)
            setRange({ preset: next })
          }
        }}
      >
        <SelectTrigger size="sm" className="w-[150px]" aria-label="Date range">
          <SelectValue />
        </SelectTrigger>
        <SelectContent>
          {items.map((item) => (
            <SelectItem
              key={item.value}
              value={item.value}
              disabled={item.value === CUSTOM && !shown}
            >
              {item.label}
            </SelectItem>
          ))}
        </SelectContent>
      </Select>
      {custom && (
        <Popover open={customOpen} onOpenChange={setCustomOpen}>
          <PopoverTrigger
            render={
              <Button
                variant="outline"
                size="sm"
                className="gap-1.5 font-normal tabular-nums"
                aria-label="Custom range"
              >
                <HugeiconsIcon
                  icon={Calendar01Icon}
                  className="size-3.5 text-muted-foreground"
                  aria-hidden="true"
                />
                <span>{rangeLabel(range)}</span>
              </Button>
            }
          />
          <PopoverContent align="end" className="w-auto p-3">
            <div
              key={`${range.from}/${range.to}`}
              className="flex flex-col gap-2.5"
            >
              <label className="flex items-center justify-between gap-3 text-xs font-medium">
                Start
                <Input
                  ref={startInput}
                  type="date"
                  className="h-8 w-auto"
                  defaultValue={range.from}
                  max={range.to}
                  onChange={(e) => {
                    const from = e.target.value
                    const to = endInput.current?.value || range.to
                    if (from) setRange({ from, to: from > to ? from : to })
                  }}
                />
              </label>
              <label className="flex items-center justify-between gap-3 text-xs font-medium">
                End
                <Input
                  ref={endInput}
                  type="date"
                  className="h-8 w-auto"
                  defaultValue={range.to}
                  min={range.from}
                  onChange={(e) => {
                    const to = e.target.value
                    const from = startInput.current?.value || range.from
                    if (to) setRange({ from: to < from ? to : from, to })
                  }}
                />
              </label>
              <div className="flex justify-end border-t pt-2">
                <Button
                  variant="ghost"
                  size="sm"
                  onClick={() => {
                    setCustomOpen(false)
                    setRange({ preset: DEFAULT_PRESET })
                  }}
                >
                  Reset
                </Button>
              </div>
            </div>
          </PopoverContent>
        </Popover>
      )}
    </div>
  )
}
