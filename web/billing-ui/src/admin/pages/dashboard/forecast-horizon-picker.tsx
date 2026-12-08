// Forward horizon selector for the Forecast dashboard section: projects
// forward from today independently of the historical date range picker.
import { useAdminUI } from "#orba/ui-context"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "#orba/components/ui/select"

import {
  FORECAST_HORIZONS,
  forecastDates,
  rangeLabel,
  type ForecastHorizon,
} from "./range"
import { useForecastHorizon } from "./use-range"

export function ForecastHorizonPicker() {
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
        {rangeLabel(forecastDates(horizon))}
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
