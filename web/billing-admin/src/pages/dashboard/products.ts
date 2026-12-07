// The page's products: all of them by default, or those picked, kept in the
// URL (?product=…, repeated). Each is an entry of the page's products: a
// product, or a tier group's products as one (its id a product_group
// value). A measure that takes a product reads the picked ones summed
// (revenue); one that counts each product's customers apart (per_product)
// is never summed across them: each one's figure is its own row, by
// product_group. A page's reads carry its picks (MetricsPage.products):
// its server narrows and splits them, as it applies the currency.
import type {
  MetricsCell,
  MetricsPageProduct,
  MetricsResult,
  QueryMetricsParams,
  Widget,
} from "#orba/lib/api/metrics"

import {
  GROUP_DIM,
  PRODUCT_DIM,
  chartColor,
  indexColumns,
  productDim,
} from "./lib"
import type { Registry } from "./registry"

const PRODUCT_PARAM = "product"

// ProductView is what a page knows of its products: the entries picked
// (none: every one) and those it offers, once its page line settles.
export interface ProductView {
  products?: string[]
  offered?: MetricsPageProduct[]
}

export function productsFromParams(params: URLSearchParams): string[] {
  return [...new Set(params.getAll(PRODUCT_PARAM).filter(Boolean))]
}

// withProducts is params showing ids; every product leaves no trace.
export function withProducts(
  params: URLSearchParams,
  ids: string[]
): URLSearchParams {
  const p = new URLSearchParams(params)
  p.delete(PRODUCT_PARAM)
  for (const id of ids) p.append(PRODUCT_PARAM, id)
  return p
}

// pickedEntries are the entries picked the page offers, as its server
// reads them: an id it does not offer is ignored, and none left is every
// entry. Until the page says, every id picked.
export function pickedEntries(view: ProductView): string[] {
  const picked = view.products ?? []
  if (!view.offered) return picked
  return picked.filter((id) => view.offered!.some((p) => p.id === id))
}

const takes = (measures: string[], registry: Registry, dim: string) =>
  measures.length > 0 && registry.dims(measures).includes(dim)

// takesProduct: every measure may be narrowed to products.
export function takesProduct(measures: string[], registry: Registry): boolean {
  return (
    takes(measures, registry, GROUP_DIM) ||
    takes(measures, registry, PRODUCT_DIM)
  )
}

// productFilter narrows measures to the entries picked: by product_group
// where they take it, else by product_id over the entries' products.
// Undefined with none picked or for measures that take neither; null while
// a picked tier group's products are unknown (its page has not settled).
function productFilter(
  measures: string[],
  view: ProductView,
  registry: Registry
): [string, string[]] | null | undefined {
  const picked = pickedEntries(view)
  if (!picked.length) return undefined
  if (takes(measures, registry, GROUP_DIM))
    return [GROUP_DIM, [...picked].sort()]
  if (!takes(measures, registry, PRODUCT_DIM)) return undefined
  const ids: string[] = []
  for (const id of picked) {
    const entry = view.offered?.find((p) => p.id === id)
    // An entry of one product is that product.
    const own = entry?.product_ids ?? (id.startsWith("prod_") ? [id] : null)
    if (!own) return null
    ids.push(...own)
  }
  return [PRODUCT_DIM, [...new Set(ids)].sort()]
}

// entriesInView is how many entries a read covers: those picked, else
// every one the page offers; undefined until the page says.
function entriesInView(view: ProductView): number | undefined {
  const picked = pickedEntries(view)
  return picked.length ? picked.length : view.offered?.length
}

// splits: measures that count each product's customers apart and are read
// by product_group.
const splits = (measures: string[], registry: Registry) =>
  registry.perProduct(measures) && takes(measures, registry, GROUP_DIM)

// awaitsProducts: a read off a page waits for the page's entries: what a
// picked tier group holds or, for a per-product split, how many are in
// view.
export function awaitsProducts(
  measures: string[],
  view: ProductView,
  registry: Registry
): boolean {
  return (
    productFilter(measures, view, registry) === null ||
    (splits(measures, registry) && entriesInView(view) === undefined)
  )
}

const named = (query: QueryMetricsParams) =>
  !!query.filters?.[GROUP_DIM] ||
  !!query.filters?.[PRODUCT_DIM] ||
  !!query.by?.some((d) => d === GROUP_DIM || d === PRODUCT_DIM)

// productNarrowed is query narrowed to the entries picked, where its
// measures take a product and it neither groups nor filters by one. On a
// page the server narrows it, as it applies the currency.
export function productNarrowed(
  query: QueryMetricsParams,
  view: ProductView,
  registry: Registry,
  onPage = false
): QueryMetricsParams {
  if (onPage || named(query)) return query
  const filter = productFilter(query.measures, view, registry)
  if (!filter) return query
  return { ...query, filters: { ...query.filters, [filter[0]]: filter[1] } }
}

// productScoped is query under view's products: narrowed to the entries
// picked; and, its measures all per_product, split by product_group when
// more than one entry is in view. On a page the server does both: a read
// waits for nothing, and a merchant with one product pays for no split.
export function productScoped(
  query: QueryMetricsParams,
  view: ProductView,
  registry: Registry,
  onPage = false
): QueryMetricsParams {
  if (onPage || named(query)) return query
  const out = productNarrowed(query, view, registry)
  if (splits(query.measures, registry) && (entriesInView(view) ?? 0) > 1)
    return { ...out, by: [...(query.by ?? []), GROUP_DIM] }
  return out
}

// ShownProduct is an entry a widget draws, with its colour: the same on
// every widget, by its place among the page's products. optional: drawn
// only where it has a figure (an archived one while all are in view).
export interface ShownProduct extends MetricsPageProduct {
  color: string
  optional?: boolean
}

// productsInView are the entries a widget covers, in the page's order: its
// own product_group filter (ids), else those picked, else every one the
// page offers.
export function productsInView(
  ids: string[] | undefined,
  view: ProductView
): ShownProduct[] {
  const offered = view.offered ?? []
  const shown = offered.map((p, i) => ({ ...p, color: chartColor(i) }))
  const picked = pickedEntries(view)
  const wanted = ids?.length ? ids : picked.length ? picked : null
  if (!wanted) return shown.map((p) => ({ ...p, optional: p.archived }))
  const unknown = wanted.filter((id) => !offered.some((p) => p.id === id))
  return [
    ...shown.filter((p) => wanted.includes(p.id)),
    ...unknown.map((id, i) => ({
      id,
      name: id,
      archived: false,
      product_ids: [],
      color: chartColor(offered.length + i),
    })),
  ]
}

// productName names a product_group or product_id value by the page's
// entries; the value otherwise.
export function productName(
  products: ShownProduct[] | undefined,
  value: MetricsCell
): string {
  const text = String(value ?? "")
  if (!text) return "No product"
  return products?.find((p) => p.id === text)?.name ?? text
}

// ProductLine is one entry's rows of a result split by product.
export interface ProductLine {
  product: ShownProduct
  rows: MetricsCell[][]
}

// productLines are a result split by product, one line per entry: those in
// view in the page's order (an optional one only with rows), then any other
// it holds; null when it is not split by product.
export function productLines(
  result: Pick<MetricsResult, "columns" | "rows">,
  products: ShownProduct[] = []
): ProductLine[] | null {
  const dim = productDim(indexColumns(result.columns).dims)
  if (!dim) return null
  const rows = new Map<string, MetricsCell[][]>()
  for (const row of result.rows) {
    const id = String(row[dim.index] ?? "")
    rows.set(id, [...(rows.get(id) ?? []), row])
  }
  const lines: ProductLine[] = products
    .filter((p) => !p.optional || rows.has(p.id))
    .map((product) => ({ product, rows: rows.get(product.id) ?? [] }))
  let extra = products.length
  for (const [id, held] of rows)
    if (!products.some((p) => p.id === id))
      lines.push({
        product: {
          id,
          name: productName(products, id),
          archived: false,
          product_ids: [],
          color: chartColor(extra++),
        },
        rows: held,
      })
  return lines
}

// productOrder sorts items by their entry's place among products; those of
// none in view last.
export function productOrder<T>(
  items: T[],
  productOf: (item: T) => string | undefined,
  products: ShownProduct[] = []
): T[] {
  const rank = (item: T) => {
    const at = products.findIndex((p) => p.id === productOf(item))
    return at < 0 ? products.length : at
  }
  return [...items].sort((a, b) => rank(a) - rank(b))
}

// widgetMatchesProducts reports whether widget belongs in view's picked
// products: widgets with no product filter always match, and an unfiltered
// view shows every widget.
export function widgetMatchesProducts(
  widget: Widget,
  view: ProductView
): boolean {
  const filters = widget.query?.filters
  const groups = filters?.[GROUP_DIM]
  const products = filters?.[PRODUCT_DIM]
  if (!groups?.length && !products?.length) return true
  const picked = pickedEntries(view)
  if (!picked.length) return true
  if (groups?.length && !groups.some((g) => picked.includes(g))) return false
  if (products?.length) {
    const resolved = new Set<string>()
    for (const id of picked) {
      const entry = view.offered?.find((p) => p.id === id)
      const own = entry?.product_ids ?? (id.startsWith("prod_") ? [id] : [])
      for (const pid of own) resolved.add(pid)
    }
    if (!products.some((id) => resolved.has(id))) return false
  }
  return true
}
