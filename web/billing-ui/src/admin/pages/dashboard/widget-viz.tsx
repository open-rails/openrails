// Visualization dispatcher and shared exports for dashboard widgets.
// Renderers live in focused primitive modules under ./viz/.
import type {
  MetricsResult,
  QueryMetricsParams,
  WidgetViz as VizType,
} from "#orba/lib/api/metrics"

import { filteredCurrency } from "./lib"
import type { ShownProduct } from "./products"
import type { RangeWords } from "./range"
import { registry as emptyRegistry, type Registry } from "./registry"
import { MerchantUnitsContext, useDeclaredUnits } from "./units"
import { BreakdownViz, DonutViz, FunnelViz, TableViz } from "./viz/breakdown"
import { CohortViz, MatrixViz } from "./viz/cohort"
import { ForecastViz, KpiViz, StatViz } from "./viz/kpi"
import { TimeSeriesViz } from "./viz/time-series"

export { MetricTooltip, usePSPKeys } from "./viz/shared"

export interface WidgetVizProps {
  viz: VizType
  result: MetricsResult
  query?: QueryMetricsParams
  spark?: MetricsResult
  subtitle?: string | null
  products?: ShownProduct[]
  words?: RangeWords
  label?: string
  collected?: MetricsResult
  // Cohort sizes its tile read beside it.
  sizes?: { result?: MetricsResult }
  compareWhen?: string | null
  registry?: Registry
}

export function WidgetVizView(props: WidgetVizProps) {
  const units = useDeclaredUnits()
  return (
    <MerchantUnitsContext.Provider value={units}>
      <WidgetVizBody {...props} registry={props.registry ?? emptyRegistry()} />
    </MerchantUnitsContext.Provider>
  )
}

function WidgetVizBody({
  viz,
  result,
  query,
  spark,
  subtitle,
  collected,
  sizes,
  compareWhen,
  words,
  label,
  products,
  registry,
}: WidgetVizProps & { registry: Registry }) {
  const currency = filteredCurrency(query)
  switch (viz) {
    case "kpi":
      return (
        <KpiViz
          result={result}
          spark={spark}
          subtitle={subtitle}
          currency={currency}
          psp={
            query?.filters?.psp?.length === 1 ? query.filters.psp[0] : undefined
          }
          filters={query?.filters}
          words={words}
          products={products}
          registry={registry}
        />
      )
    case "forecast":
      return (
        <ForecastViz
          result={result}
          collected={collected}
          compareWhen={compareWhen}
          currency={currency}
          psp={
            query?.filters?.psp?.length === 1 ? query.filters.psp[0] : undefined
          }
          words={words}
          registry={registry}
        />
      )
    case "breakdown":
      return <BreakdownViz result={result} products={products} />
    case "stat":
      return (
        <StatViz
          result={result}
          currency={currency}
          words={words}
          products={products}
          registry={registry}
        />
      )
    case "line":
    case "area":
    case "bar":
      return (
        <TimeSeriesViz
          viz={viz}
          result={result}
          currency={currency}
          label={label}
          products={products}
          registry={registry}
          isForecast={Boolean(query?.range?.next)}
        />
      )
    case "donut":
      return (
        <DonutViz
          result={result}
          currency={currency}
          products={products}
          registry={registry}
        />
      )
    case "table":
      return (
        <TableViz result={result} currency={currency} products={products} />
      )
    case "cohort":
      return (
        <CohortViz
          result={result}
          query={query}
          currency={currency}
          products={products}
          sizes={sizes}
        />
      )
    case "matrix":
      return <MatrixViz result={result} currency={currency} />
    case "funnel":
      return <FunnelViz result={result} query={query} registry={registry} />
    case "heading":
    case "programs":
      return null
  }
}
