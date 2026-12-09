// Forward horizon and comparison selectors for the Forecast dashboard section:
// project forward from today and compare against the matching recent trailing
// window, the same calendar period last year, or no baseline — independent of
// the historical date range and comparison selectors above.
import { useAdminUI } from "#orba/ui-context"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "#orba/components/ui/select"

import {
  FORECAST_COMPARES,
  FORECAST_HORIZONS,
  forecastCompareOptionLabel,
  forecastDates,
  rangeLabel,
  type ForecastCompare,
  type ForecastHorizon,
} from "./range"
import { useForecastCompare, useForecastHorizon } from "./use-range"

export function ForecastHorizonPicker({ timezone }: { timezone?: string }) {
  const { text: adminText } = useAdminUI()
  const [horizon, setHorizon] = useForecastHorizon()
  const items = FORECAST_HORIZONS.map((h) => ({
    value: h.value,
    label: adminText(h.label),
  }))
  return (
    <div className="flex flex-wrap items-center gap-2">
      <span
        className="hidden text-sm text-muted-foreground tabular-nums sm:inline"
        aria-live="polite"
      >
        {rangeLabel(forecastDates(horizon, undefined, timezone))}
      </span>
      <Select
        items={items}
        value={horizon}
        onValueChange={(next) => {
          if (next) setHorizon(next as ForecastHorizon)
        }}
      >
        <SelectTrigger
          size="sm"
          className="w-[150px]"
          aria-label={adminText("Forecast horizon")}
        >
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
    </div>
  )
}

export function ForecastComparePicker() {
  const { text: adminText } = useAdminUI()
  const [horizon] = useForecastHorizon()
  const [compare, setCompare] = useForecastCompare()
  const items = FORECAST_COMPARES.map((value) => ({
    value,
    label: forecastCompareOptionLabel(value, horizon, adminText),
  }))
  return (
    <Select
      items={items}
      value={compare}
      onValueChange={(next) => {
        if (next) setCompare(next as ForecastCompare)
      }}
    >
      <SelectTrigger
        size="sm"
        className="w-[210px]"
        aria-label={adminText("Forecast comparison")}
      >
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
