import type {
  Meter,
  MeteredPrice,
  Price,
  RatePrice,
} from "#orck/wire"
import type { UsageMeterRequest } from "#orba/lib/api/endpoints"
import {
  amountFromInput,
  compareDecimals,
  currencyScale,
  formatNativeAmount,
  formatQuantity,
  isNegativeDecimal,
  isZeroDecimal,
  parseAmount,
  quantityFromInput,
  quantityToInput,
  supportedCurrencies,
  type MerchantUnits,
} from "#orba/lib/format"

// Money is a price's currency as its amounts are entered: in major units, at
// the registry's scale or, for one of the merchant's units, the scale it
// declares (undefined: a unit the merchant does not declare).
type Money = { code: string; scale: number | undefined }

function moneyOf(code: string, units: MerchantUnits): Money {
  const c = code.trim().toUpperCase()
  return { code: c, scale: currencyScale(c) ?? units[c]?.scale }
}

export interface KeyValueRow {
  key: string
  value: string
}

export interface MatrixCellRow {
  key: string
  unitAmount: string
  maximumAmount: string
}

export interface TierRow {
  upTo: string
  unitAmount: string
  flatAmount: string
}

export interface MeterFormValues {
  key: string
  eventType: string
  aggregation: "sum" | "count"
  valueProperty: string
  unit: string
  dimensions: KeyValueRow[]
}

export interface MeteredPriceFormValues {
  productId: string
  model: "per_unit" | "tiered" | "package" | "dynamic"
  currency: string
  unitAmount: string
  divideBy: string
  round: "half_up" | "up" | "down"
  maximumAmount: string
  matrixEnabled: boolean
  matrixDimensions: string[]
  matrixCells: MatrixCellRow[]
  tierMode: "graduated" | "volume"
  tiers: TierRow[]
  packageAmount: string
  packageSize: string
  freeUnits: string
  filters: KeyValueRow[]
}

export class MeteredPriceFormError extends Error {
  readonly fieldId: string

  constructor(fieldId: string, message: string) {
    super(message)
    this.name = "MeteredPriceFormError"
    this.fieldId = fieldId
  }
}

export type MeterCollectionState =
  "loading" | "permission" | "error" | "empty" | "ready"

export function meterCollectionState(params: {
  pending: boolean
  error?: { status?: number } | null
  count: number
}): MeterCollectionState {
  if (params.pending) return "loading"
  if (params.error?.status === 403) return "permission"
  if (params.error) return "error"
  if (params.count === 0) return "empty"
  return "ready"
}

export function normalizeMeterKey(value: string): string {
  return value
    .trim()
    .toLowerCase()
    .replace(/[^a-z0-9_-]+/g, "-")
    .replace(/^[-_]+|[-_]+$/g, "")
}

export function meterFormValues(meter?: Meter): MeterFormValues {
  return {
    key: meter?.key ?? "",
    eventType: meter?.event_type ?? "",
    aggregation: meter?.aggregation === "count" ? "count" : "sum",
    valueProperty: meter?.value_property ?? "",
    unit: meter?.unit ?? "",
    dimensions: Object.entries(meter?.dimensions ?? {}).map(([key, value]) => ({
      key,
      value,
    })),
  }
}

export function buildMeterRequest(values: MeterFormValues): {
  key: string
  meter: UsageMeterRequest
} {
  const key = normalizeMeterKey(values.key)
  if (!key) throw new Error("Enter a meter key.")
  const eventType = values.eventType.trim()
  const valueProperty = values.valueProperty.trim()
  const dimensions = rowsToMap(values.dimensions, "dimension")
  return {
    key,
    meter: {
      event_type: eventType,
      aggregation: values.aggregation,
      value_property: values.aggregation === "sum" ? valueProperty : "",
      unit: values.unit.trim() || undefined,
      dimensions,
    },
  }
}

export function meteredPriceFormValues(
  price?: Price | null,
  units: MerchantUnits = {}
): MeteredPriceFormValues {
  const card = price?.metered
  const pricing = card?.pricing
  const matrix = pricing?.per_unit?.matrix
  const currency = price ? (price.currency ?? "") : "USD"
  const money = moneyOf(currency, units)
  return {
    productId: price?.product_id ?? "",
    model: pricing?.model ?? "per_unit",
    currency,
    unitAmount: moneyToInput(money, pricing?.per_unit?.unit_amount),
    divideBy: integerToInput(pricing?.per_unit?.divide_by, "1"),
    round: pricing?.per_unit?.round ?? "half_up",
    maximumAmount: moneyToInput(money, pricing?.per_unit?.maximum_amount),
    matrixEnabled: Boolean(matrix),
    matrixDimensions: matrix?.dimensions?.length ? [...matrix.dimensions] : [""],
    matrixCells: Object.entries(matrix?.cells ?? {}).map(([key, cell]) => ({
      key,
      unitAmount: moneyToInput(money, cell.unit_amount),
      maximumAmount: moneyToInput(money, cell.maximum_amount),
    })),
    tierMode: pricing?.tiered?.mode ?? "graduated",
    tiers: (
      pricing?.tiered?.tiers ?? [
        { up_to: null, unit_amount: "0", flat_amount: "0" },
      ]
    ).map((tier) => ({
      upTo: quantityToInput(tier.up_to),
      unitAmount: moneyToInput(money, tier.unit_amount),
      flatAmount: moneyToInput(money, tier.flat_amount),
    })),
    packageAmount: moneyToInput(money, pricing?.package?.amount),
    packageSize: quantityInput(pricing?.package?.package_size, "1"),
    freeUnits: quantityInput(pricing?.package?.free_units),
    filters: Object.entries(card?.filter ?? {}).map(([key, values]) => ({
      key,
      value: values.join(", "),
    })),
  }
}

export type MeteredPriceDraft = {
  product_id: string
  currency?: string
  terms: Omit<MeteredPrice, "meter">
}

export function buildMeteredPriceRequest(
  values: MeteredPriceFormValues,
  units: MerchantUnits = {}
): MeteredPriceDraft {
  if (!values.productId) meteredPriceError("rate-product", "Select a product.")
  const currency = values.currency.trim().toUpperCase()
  if (
    currency &&
    currencyScale(currency) === undefined &&
    !/^[A-Z][A-Z0-9]{3,11}$/.test(currency)
  ) {
    meteredPriceError(
      "rate-currency",
      `Use a supported currency: ${supportedCurrencies.join(", ")}.`
    )
  }
  if (!currency && values.model !== "dynamic") {
    meteredPriceError(
      "rate-currency",
      "Name the price's currency: only a dynamic price charges each event in its own."
    )
  }

  const price = buildPrice(values, moneyOf(currency, units))
  return {
    product_id: values.productId,
    currency: currency || undefined,
    terms: {
      filter: filterRowsToMap(values.filters),
      pricing: price,
    },
  }
}

function buildPrice(
  values: MeteredPriceFormValues,
  currency: Money
): RatePrice {
  if (values.model === "dynamic") return { model: "dynamic" }
  if (values.model === "per_unit") {
    const divideBy = positiveInteger(
      values.divideBy,
      "Divisor",
      "rate-divide-by"
    )
    const maximumAmount = optionalMoney(
      currency,
      values.maximumAmount,
      "Maximum amount",
      "rate-maximum"
    )
    if (values.matrixEnabled) {
      const dimensions: string[] = []
      const seenDimensions = new Set<string>()
      for (const [index, raw] of values.matrixDimensions.entries()) {
        const dim = raw.trim()
        if (!dim) {
          meteredPriceError(
            `matrix-dimension-${index}`,
            "Select a matrix dimension."
          )
        }
        if (seenDimensions.has(dim)) {
          meteredPriceError(
            `matrix-dimension-${index}`,
            `Duplicate matrix dimension “${dim}”.`
          )
        }
        seenDimensions.add(dim)
        dimensions.push(dim)
      }
      if (dimensions.length === 0) {
        meteredPriceError(
          "matrix-dimension",
          "Select at least one matrix dimension."
        )
      }
      if (dimensions.length > 8) {
        meteredPriceError(
          "matrix-dimension",
          "A matrix supports at most 8 dimensions."
        )
      }
      if (values.matrixCells.length === 0) {
        meteredPriceError("matrix-add-cell", "Add at least one matrix cell.")
      }
      const cells: NonNullable<
        NonNullable<RatePrice["per_unit"]>["matrix"]
      >["cells"] = {}
      for (const [index, row] of values.matrixCells.entries()) {
        const key = row.key.trim()
        const fieldPrefix = `matrix-cell-${index}`
        if (!key) {
          meteredPriceError(
            `${fieldPrefix}-value`,
            "Each matrix cell needs a value."
          )
        }
        if (cells[key]) {
          meteredPriceError(
            `${fieldPrefix}-value`,
            `Duplicate matrix value “${key}”.`
          )
        }
        cells[key] = {
          unit_amount: requiredMoney(
            currency,
            row.unitAmount,
            `Price for ${key}`,
            `${fieldPrefix}-unit-price`,
            true
          ),
          ...(optionalMoney(
            currency,
            row.maximumAmount,
            `Maximum for ${key}`,
            `${fieldPrefix}-maximum`
          ) !== "0"
            ? {
                maximum_amount: optionalMoney(
                  currency,
                  row.maximumAmount,
                  `Maximum for ${key}`,
                  `${fieldPrefix}-maximum`
                ),
              }
            : {}),
        }
      }
      return {
        model: "per_unit",
        per_unit: {
          divide_by: divideBy,
          round: values.round,
          ...(maximumAmount !== "0" ? { maximum_amount: maximumAmount } : {}),
          matrix: { dimensions, cells },
        },
      }
    }
    return {
      model: "per_unit",
      per_unit: {
        unit_amount: requiredMoney(
          currency,
          values.unitAmount,
          "Unit price",
          "rate-unit-amount",
          true
        ),
        divide_by: divideBy,
        round: values.round,
        ...(maximumAmount !== "0" ? { maximum_amount: maximumAmount } : {}),
      },
    }
  }

  if (values.model === "tiered") {
    if (values.tiers.length === 0) {
      meteredPriceError("tier-add", "Add at least one tier.")
    }
    const tiers = values.tiers.map((row, index) => {
      const last = index === values.tiers.length - 1
      const upTo = row.upTo.trim()
      if (last && upTo) {
        meteredPriceError(
          `tier-${index}-limit`,
          "The final tier must be unbounded."
        )
      }
      if (!last && !upTo) {
        meteredPriceError(
          `tier-${index}-limit`,
          "Only the final tier can be unbounded."
        )
      }
      return {
        up_to: last
          ? null
          : positiveQuantity(
              upTo,
              `Tier ${index + 1} limit`,
              `tier-${index}-limit`
            ),
        unit_amount: requiredMoney(
          currency,
          row.unitAmount,
          `Tier ${index + 1} unit price`,
          `tier-${index}-unit-price`,
          true
        ),
        flat_amount: optionalMoney(
          currency,
          row.flatAmount,
          `Tier ${index + 1} flat amount`,
          `tier-${index}-flat-amount`
        ),
      }
    })
    for (let index = 1; index < tiers.length - 1; index += 1) {
      if (
        compareDecimals(
          tiers[index].up_to ?? "0",
          tiers[index - 1].up_to ?? "0"
        ) <= 0
      ) {
        meteredPriceError(`tier-${index}-limit`, "Tier limits must increase.")
      }
    }
    return {
      model: "tiered",
      tiered: { mode: values.tierMode, tiers },
    }
  }

  return {
    model: "package",
    package: {
      amount: requiredMoney(
        currency,
        values.packageAmount,
        "Package price",
        "package-amount"
      ),
      package_size: positiveQuantity(
        values.packageSize,
        "Package size",
        "package-size"
      ),
      free_units: optionalQuantity(
        values.freeUnits,
        "Free units",
        "package-free"
      ),
    },
  }
}

function rowsToMap(rows: KeyValueRow[], name: string): Record<string, string> {
  const result: Record<string, string> = {}
  for (const row of rows) {
    const key = row.key.trim()
    const value = row.value.trim()
    if (!key || !value) throw new Error(`Each ${name} row needs both fields.`)
    if (result[key]) throw new Error(`Duplicate ${name} key “${key}”.`)
    result[key] = value
  }
  return result
}

function filterRowsToMap(rows: KeyValueRow[]): Record<string, string[]> {
  const result: Record<string, string[]> = {}
  for (const [index, row] of rows.entries()) {
    const key = row.key.trim()
    const values = [
      ...new Set(row.value.split(",").map((value) => value.trim())),
    ].filter(Boolean)
    if (!key) {
      meteredPriceError(
        `filter-${index}-dimension`,
        "Select a dimension for this filter."
      )
    }
    if (values.length === 0) {
      meteredPriceError(
        `filter-${index}-values`,
        "Enter at least one value for this filter."
      )
    }
    if (result[key]) {
      meteredPriceError(
        `filter-${index}-dimension`,
        `Duplicate filter dimension “${key}”.`
      )
    }
    result[key] = values
  }
  return result
}

function requiredMoney(
  currency: Money,
  value: string,
  label: string,
  fieldId: string,
  allowZero = false
): string {
  if (currency.scale === undefined) {
    meteredPriceError(
      "rate-currency",
      `Declare ${currency.code} in the merchant's currencies before pricing in it.`
    )
  }
  const amount = amountFromInput(value.trim(), currency.scale)
  if (
    amount === null ||
    isNegativeDecimal(amount) ||
    (!allowZero && isZeroDecimal(amount))
  ) {
    meteredPriceError(
      fieldId,
      `${label} must be ${allowZero ? "zero or more" : "greater than zero"}, in major units with at most ${currency.scale} decimal places.`
    )
  }
  return amount
}

function optionalMoney(
  currency: Money,
  value: string,
  label: string,
  fieldId: string
): string {
  if (!value.trim()) return "0"
  return requiredMoney(currency, value, label, fieldId, true)
}

function positiveInteger(
  value: string,
  label: string,
  fieldId: string
): number {
  const amount = Number(value)
  if (!Number.isSafeInteger(amount) || amount <= 0) {
    meteredPriceError(fieldId, `${label} must be a positive whole number.`)
  }
  return amount
}

// A quantity is entered and sent in the meter's unit, to six decimal places.
function positiveQuantity(
  value: string,
  label: string,
  fieldId: string
): string {
  const quantity = quantityFromInput(value)
  if (quantity === null || isZeroDecimal(quantity)) {
    meteredPriceError(
      fieldId,
      `${label} must be a positive number with at most 6 decimal places.`
    )
  }
  return quantity
}

function optionalQuantity(
  value: string,
  label: string,
  fieldId: string
): string {
  if (!value.trim()) return "0"
  const quantity = quantityFromInput(value)
  if (quantity === null) {
    meteredPriceError(
      fieldId,
      `${label} must be zero or a positive number with at most 6 decimal places.`
    )
  }
  return quantity
}

function quantityInput(quantity?: string, fallback = ""): string {
  return quantity && !isZeroDecimal(quantity)
    ? quantityToInput(quantity)
    : fallback
}

function meteredPriceError(fieldId: string, message: string): never {
  throw new MeteredPriceFormError(fieldId, message)
}

function moneyToInput(currency: Money, value?: string): string {
  if (!value || isZeroDecimal(value) || currency.scale === undefined) return ""
  return parseAmount(value, currency.scale) ?? ""
}

function integerToInput(value?: number, fallback = ""): string {
  return value ? String(value) : fallback
}

export function summarizeMeteredPrice(
  price?: Pick<Price, "metered" | "currency"> | null,
  units: MerchantUnits = {}
): string {
  if (!price?.metered) return "Not priced"
  const { pricing } = price.metered
  const currency = price.currency ?? "event currency"
  const money = moneyOf(price.currency ?? "", units)
  const amount = (value: string) =>
    money.scale === undefined
      ? formatNativeAmount(value, currency)
      : `${parseAmount(value, money.scale) ?? value} ${money.code}`
  if (pricing.model === "dynamic") return `Event amount · ${currency}`
  if (pricing.model === "per_unit" && pricing.per_unit) {
    if (pricing.per_unit.matrix) {
      return `${Object.keys(pricing.per_unit.matrix.cells ?? {}).length} matrix rates · ${currency}`
    }
    return `${amount(pricing.per_unit.unit_amount ?? "0")} per ${pricing.per_unit.divide_by || 1} units`
  }
  if (pricing.model === "tiered" && pricing.tiered) {
    return `${pricing.tiered.tiers?.length ?? 0} ${pricing.tiered.mode} tiers · ${currency}`
  }
  if (pricing.model === "package" && pricing.package) {
    return `${amount(pricing.package.amount ?? "0")} per ${formatQuantity(pricing.package.package_size ?? "1")} units`
  }
  return `Unsupported price · ${currency}`
}

// meterDefinitionLocked says why a meter's definition cannot change, given
// whether this deployment accepts catalog writes.
export function meterDefinitionLocked(
  meter: Meter,
  writesAllowed: boolean
): string | null {
  if (!writesAllowed) return "Catalog updates are disabled."
  if (meter.has_activity) return "Meter definitions lock after the first event."
  return null
}
