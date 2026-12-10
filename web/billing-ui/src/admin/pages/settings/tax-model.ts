import type {
  SetTaxProviderParams,
  TaxProviderConfig,
  TaxSettings,
} from "#orck/wire"

export type TaxMode = NonNullable<TaxSettings["mode"]>
export type TaxBehavior = NonNullable<TaxSettings["default_behavior"]>
export type TaxFallback = NonNullable<TaxSettings["fallback_on_error"]>
export type TaxProviderKind = TaxProviderConfig["kind"]
export type TaxProviderEnvironment = "live" | "test" | "sandbox"
export type NumeralIPResolution = "off" | "lenient" | "strict"

export function taxModeLabel(mode: TaxMode): string {
  switch (mode) {
    case "external":
      return "External provider"
    default:
      return "Disabled (none)"
  }
}

export function providerKindLabel(kind: TaxProviderKind): string {
  switch (kind) {
    case "anrok":
      return "Anrok"
    case "sphere":
      return "Sphere"
    case "numeral":
      return "Numeral"
    case "avalara":
      return "Avalara AvaTax"
    case "http":
      return "HTTP"
    default:
      return kind
  }
}

export function environmentsForTaxProviderKind(
  kind: TaxProviderKind
): Array<{ value: TaxProviderEnvironment; label: string }> {
  if (kind === "numeral" || kind === "avalara") {
    return [
      { value: "live", label: "Live" },
      { value: "sandbox", label: "Sandbox" },
    ]
  }
  return [
    { value: "live", label: "Live" },
    { value: "test", label: "Test" },
  ]
}

export function normalizeNumeralIPResolution(
  raw: unknown
): NumeralIPResolution {
  const normalized = typeof raw === "string" ? raw.trim().toLowerCase() : ""
  if (normalized === "lenient" || normalized === "strict") return normalized
  return "off"
}

export function readOriginAddress(
  settings: Record<string, unknown> | null | undefined
): Record<string, string> {
  const raw = settings?.origin_address
  if (!raw || typeof raw !== "object" || Array.isArray(raw)) return {}
  const record = raw as Record<string, unknown>
  const out: Record<string, string> = {}
  for (const field of [
    "country",
    "state",
    "postal_code",
    "city",
    "line1",
    "line2",
  ]) {
    const val = record[field]
    if (typeof val === "string" && val.trim()) {
      out[field] = val.trim()
    }
  }
  return out
}

export function providerConfiguration(provider: TaxProviderConfig): string {
  if (provider.kind === "anrok") {
    const productId = provider.settings?.default_product_id
    if (typeof productId === "string" && productId.trim()) {
      return `api.anrok.com · ${productId.trim()}`
    }
    return "api.anrok.com"
  }
  if (provider.kind === "sphere") {
    const productId = provider.settings?.default_product_id
    if (typeof productId === "string" && productId.trim()) {
      return `default_product_id: ${productId.trim()}`
    }
    return "Sphere API"
  }
  if (provider.kind === "numeral") {
    const ipRes = normalizeNumeralIPResolution(provider.settings?.ip_resolution)
    return ipRes === "off"
      ? "api.numeralhq.com"
      : `api.numeralhq.com · IP: ${ipRes}`
  }
  if (provider.kind === "avalara") {
    const code = provider.settings?.company_code
    if (typeof code !== "string" || !code.trim()) return "—"
    const origin = readOriginAddress(provider.settings)
    const originTag = origin.country
      ? origin.state
        ? `${origin.country}-${origin.state}`
        : origin.country
      : ""
    return originTag ? `${code.trim()} (${originTag})` : code.trim()
  }
  const val = provider.settings?.endpoint_url
  return typeof val === "string" && val.trim() ? val.trim() : "—"
}

export const providerEndpointSummary = providerConfiguration

export function validateTaxProviderDraft(input: {
  isEdit: boolean
  providerKey: string
  kind: TaxProviderKind
  environment: TaxProviderEnvironment
  endpointUrl: string
  apiKey: string
  companyCode?: string
  accountId?: string
  licenseKey?: string
  originCountry?: string
  originState?: string
  originPostalCode?: string
  originCity?: string
  originLine1?: string
  originLine2?: string
}): string | null {
  const cleanKey = input.providerKey.trim().toLowerCase()
  if (!cleanKey || !/^[a-z0-9][a-z0-9_-]{0,62}$/.test(cleanKey)) {
    return "Provider key must be 1–63 characters using lowercase letters, digits, hyphens, or underscores."
  }
  if (input.kind === "avalara") {
    if (!(input.companyCode ?? "").trim()) {
      return "Company code is required for Avalara AvaTax."
    }
    if (
      !input.isEdit &&
      (!(input.accountId ?? "").trim() || !(input.licenseKey ?? "").trim())
    ) {
      return "Account ID and license key are required when adding Avalara AvaTax."
    }
    const cleanCountry = (input.originCountry ?? "").trim().toUpperCase()
    const hasOrigin = Boolean(
      cleanCountry ||
      (input.originState ?? "").trim() ||
      (input.originPostalCode ?? "").trim() ||
      (input.originCity ?? "").trim() ||
      (input.originLine1 ?? "").trim() ||
      (input.originLine2 ?? "").trim()
    )
    if (hasOrigin && !/^[A-Z]{2}$/.test(cleanCountry)) {
      return "Origin country must be a 2-letter ISO code when an origin address is provided."
    }
    return null
  }
  if (input.kind === "http") {
    const cleanEndpoint = input.endpointUrl.trim()
    if (!cleanEndpoint || !cleanEndpoint.startsWith("https://")) {
      return "Endpoint URL must start with https://."
    }
  }
  const cleanKeySecret = input.apiKey.trim()
  if (!input.isEdit && !cleanKeySecret) {
    return "API key is required when adding a tax provider."
  }
  if (input.kind === "numeral" && cleanKeySecret) {
    if (
      input.environment === "live" &&
      (!cleanKeySecret.startsWith("sk_prod_") ||
        cleanKeySecret.length <= "sk_prod_".length)
    ) {
      return "Numeral live environment requires an API key starting with sk_prod_."
    }
    if (
      input.environment === "sandbox" &&
      (!cleanKeySecret.startsWith("sk_test_") ||
        cleanKeySecret.length <= "sk_test_".length)
    ) {
      return "Numeral sandbox environment requires an API key starting with sk_test_."
    }
  }
  return null
}

export function providerCredentialsConfigured(
  provider: TaxProviderConfig
): boolean {
  if (provider.kind === "avalara") {
    return Boolean(
      provider.credentials?.account_id?.configured &&
      provider.credentials?.license_key?.configured
    )
  }
  return Boolean(provider.credentials?.api_key?.configured)
}

export function providerStatus(
  provider: TaxProviderConfig
): "active" | "inactive" | "archived" {
  if (provider.archived) return "archived"
  if (provider.active) return "active"
  return "inactive"
}

export function buildTaxProviderRequest({
  provider,
  providerKey,
  kind,
  environment,
  endpointUrl,
  defaultProductId,
  ipResolution = "off",
  apiKey,
  companyCode = "",
  accountId = "",
  licenseKey = "",
  originCountry = "",
  originState = "",
  originPostalCode = "",
  originCity = "",
  originLine1 = "",
  originLine2 = "",
  active,
  archived,
}: {
  provider: TaxProviderConfig | null
  providerKey: string
  kind: TaxProviderKind
  environment: TaxProviderEnvironment
  endpointUrl: string
  defaultProductId: string
  ipResolution?: NumeralIPResolution
  apiKey: string
  companyCode?: string
  accountId?: string
  licenseKey?: string
  originCountry?: string
  originState?: string
  originPostalCode?: string
  originCity?: string
  originLine1?: string
  originLine2?: string
  active: boolean
  archived: boolean
}): { key: string; body: SetTaxProviderParams } | { error: string } {
  const isEdit = provider !== null
  const effectiveKind: TaxProviderKind = provider ? provider.kind : kind
  const validationError = validateTaxProviderDraft({
    isEdit,
    providerKey,
    kind: effectiveKind,
    environment,
    endpointUrl,
    apiKey,
    companyCode,
    accountId,
    licenseKey,
    originCountry,
    originState,
    originPostalCode,
    originCity,
    originLine1,
    originLine2,
  })
  if (validationError) {
    return { error: validationError }
  }
  const cleanKey = providerKey.trim().toLowerCase()
  let settings: Record<string, unknown>
  let credentials: Record<string, string> | undefined
  if (effectiveKind === "avalara") {
    const cleanCountry = originCountry.trim().toUpperCase()
    const cleanState = originState.trim()
    const cleanPostal = originPostalCode.trim()
    const cleanCity = originCity.trim()
    const cleanLine1 = originLine1.trim()
    const cleanLine2 = originLine2.trim()
    const hasOrigin = Boolean(
      cleanCountry ||
      cleanState ||
      cleanPostal ||
      cleanCity ||
      cleanLine1 ||
      cleanLine2
    )
    settings = {
      ...(provider?.settings ?? {}),
      company_code: companyCode.trim(),
    }
    if (hasOrigin) {
      settings.origin_address = {
        country: cleanCountry,
        ...(cleanState ? { state: cleanState } : {}),
        ...(cleanPostal ? { postal_code: cleanPostal } : {}),
        ...(cleanCity ? { city: cleanCity } : {}),
        ...(cleanLine1 ? { line1: cleanLine1 } : {}),
        ...(cleanLine2 ? { line2: cleanLine2 } : {}),
      }
    } else {
      delete settings.origin_address
    }
    const nextCreds: Record<string, string> = {}
    if (accountId.trim()) nextCreds.account_id = accountId.trim()
    if (licenseKey.trim()) nextCreds.license_key = licenseKey.trim()
    if (Object.keys(nextCreds).length > 0) {
      credentials = nextCreds
    }
  } else if (effectiveKind === "anrok" || effectiveKind === "sphere") {
    const cleanProductId = defaultProductId.trim()
    settings = cleanProductId ? { default_product_id: cleanProductId } : {}
    if (apiKey.trim()) {
      credentials = { api_key: apiKey.trim() }
    }
  } else if (effectiveKind === "numeral") {
    settings = { ip_resolution: normalizeNumeralIPResolution(ipResolution) }
    if (apiKey.trim()) {
      credentials = { api_key: apiKey.trim() }
    }
  } else {
    settings = {
      ...(provider?.settings ?? {}),
      endpoint_url: endpointUrl.trim(),
    }
    if (apiKey.trim()) {
      credentials = { api_key: apiKey.trim() }
    }
  }
  return {
    key: cleanKey,
    body: {
      expected_revision: provider ? provider.revision : 0,
      kind: effectiveKind,
      environment,
      settings,
      active: archived ? false : active,
      archived,
      ...(credentials ? { credentials } : {}),
    },
  }
}
