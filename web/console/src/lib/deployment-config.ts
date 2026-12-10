import type { AuthClient } from "@openrails/auth-ui/client"
import { transportErrorMessage } from "./recovery"

export type PCICompliance = "saq_a" | "saq_d"

export interface DeploymentConfigLock {
  source: string
  hint?: string
}

export interface DeploymentConfigAudit {
  actor?: string
  actor_label?: string
  source?: string
  reason?: string
  request_id?: string
}

export interface EffectiveRateLimit {
  requests_per_minute: number
}

export interface EffectiveRateLimits {
  purchase: EffectiveRateLimit
  payment: EffectiveRateLimit
  subscribe: EffectiveRateLimit
  webhook: EffectiveRateLimit
}

export interface EffectiveCaptcha {
  provider: string
  site_key: string
  secret_key_set: boolean
  enabled: boolean
}

export interface EffectiveCardVault {
  tenant_id: string
  kv_mount: string
}

export interface EffectiveHyperSwitch {
  api_base_url: string
  sdk_url: string
}

export interface EffectiveSolanaCranker {
  mode: string
  key?: string
  public_key?: string
  private_key_set?: boolean
}

export interface EffectiveSolana {
  crankers: EffectiveSolanaCranker[]
}

export interface EffectiveDeploymentConfig {
  pci_compliance: PCICompliance
  outbound_ips?: string[]
  rate_limits: EffectiveRateLimits
  captcha: EffectiveCaptcha
  card_vault: EffectiveCardVault
  hyperswitch: EffectiveHyperSwitch
  solana: EffectiveSolana
  solana_rebilling_armed: boolean
  vault_transit_available: boolean
}

export interface DeploymentConfigurationState {
  writable: boolean
  revision: number
  updated_at?: string
  vault_path?: string
  effective: EffectiveDeploymentConfig
  locks: Record<string, DeploymentConfigLock> | null
  vault_shadowed?: Record<string, boolean>
  audit?: DeploymentConfigAudit
  degraded?: Record<string, string>
}

export interface RateLimitsPatch {
  purchase?: EffectiveRateLimit
  payment?: EffectiveRateLimit
  subscribe?: EffectiveRateLimit
  webhook?: EffectiveRateLimit
}

export interface CaptchaPatch {
  provider?: string
  site_key?: string
  secret_key?: string
}

export interface CardVaultPatch {
  tenant_id?: string
  kv_mount?: string
}

export interface HyperSwitchPatch {
  api_base_url?: string
  sdk_url?: string
}

export interface SolanaCrankerInput {
  mode: string
  key?: string
  private_key?: string
  public_key?: string
}

export interface SolanaPatch {
  crankers?: SolanaCrankerInput[]
}

export interface UpdateDeploymentConfigurationParams {
  expected_revision?: number
  reason?: string
  attest_saq_d?: boolean
  pci_compliance?: PCICompliance
  outbound_ips?: string[]
  rate_limits?: RateLimitsPatch
  captcha?: CaptchaPatch
  card_vault?: CardVaultPatch
  hyperswitch?: HyperSwitchPatch
  solana?: SolanaPatch
}

export interface GenerateSolanaCrankerParams {
  expected_revision?: number
  reason?: string
  key_name?: string
}

export interface DeploymentConfigFieldChange {
  field: string
  before?: unknown
  after?: unknown
  status?: string
}

export interface DeploymentConfigRevision {
  revision: number
  created_at?: string
  destroyed?: boolean
  deleted?: boolean
  audit?: DeploymentConfigAudit
  changes?: DeploymentConfigFieldChange[]
}

export interface DeploymentConfigHistoryPage {
  data: DeploymentConfigRevision[]
  has_more: boolean
  next_cursor: string | null
  metadata_degraded?: boolean
}

export interface DeploymentConfigErrorPayload {
  error?: {
    code?: string
    message?: string
    param?: string
    metadata?: {
      locked_fields?: Record<string, DeploymentConfigLock>
      revision?: number
    }
  }
}

export class DeploymentConfigError extends Error {
  status: number
  code?: string
  param?: string
  lockedFields?: Record<string, DeploymentConfigLock>
  currentRevision?: number

  constructor(
    status: number,
    message: string,
    detail?: DeploymentConfigErrorPayload["error"]
  ) {
    super(message)
    this.name = "DeploymentConfigError"
    this.status = status
    this.code = detail?.code
    this.param = detail?.param
    this.lockedFields = detail?.metadata?.locked_fields
    this.currentRevision = detail?.metadata?.revision
  }
}

export type RateLimitBucket = keyof EffectiveRateLimits

export const RATE_LIMIT_BUCKETS: readonly {
  key: RateLimitBucket
  lockKey: string
  label: string
  description: string
}[] = [
  {
    key: "purchase",
    lockKey: "rate_limits.purchase",
    label: "Purchase",
    description: "One-time purchase and checkout initiation endpoints.",
  },
  {
    key: "payment",
    lockKey: "rate_limits.payment",
    label: "Payment",
    description: "Payment submission and confirmation endpoints.",
  },
  {
    key: "subscribe",
    lockKey: "rate_limits.subscribe",
    label: "Subscribe",
    description: "Subscription creation and plan-change endpoints.",
  },
  {
    key: "webhook",
    lockKey: "rate_limits.webhook",
    label: "Webhook",
    description: "Inbound payment provider webhook endpoints.",
  },
]

export const BOOTSTRAP_ONLY_GROUPS: readonly {
  title: string
  description: string
  keys: readonly string[]
}[] = [
  {
    title: "Network & process",
    description:
      "Process bind addresses, logging level, and console mount toggle are bound at startup.",
    keys: [
      "host",
      "port",
      "metrics_port",
      "logger.level",
      "admin_console.disabled",
    ],
  },
  {
    title: "Origins & proxy trust",
    description:
      "Public origin routing and trusted proxy CIDRs are wired into both /auth and /v1 at boot.",
    keys: ["public_url", "checkout_origin", "trusted_proxies"],
  },
  {
    title: "Infrastructure, mail & auth keys",
    description:
      "Database, analytics, cache, Vault connection, SMTP, and signing key paths require a restart.",
    keys: [
      "email_smtp.*",
      "database.*",
      "clickhouse.*",
      "redis.*",
      "vault.*",
      "auth.keys.path",
    ],
  },
]

export type DeploymentMutationSection =
  | "pci"
  | "outbound_ips"
  | "rate_limits"
  | "captcha"
  | "card_vault"
  | "hyperswitch"
  | "solana_generate"
  | "solana_crankers"

export interface DeploymentDrafts {
  pciCompliance: PCICompliance
  outboundIPs: string
  rateLimits: Record<RateLimitBucket, string>
  captchaProvider: string
  captchaSiteKey: string
  captchaSecretKey: string
  captchaClearSecret: boolean
  cardVaultTenantId: string
  cardVaultKvMount: string
  hsApiBaseUrl: string
  hsSdkUrl: string
}

export const CAPTCHA_PROVIDERS: readonly {
  value: string
  label: string
}[] = [
  { value: "", label: "Default (Cloudflare Turnstile)" },
  { value: "turnstile", label: "Cloudflare Turnstile (turnstile)" },
  { value: "recaptcha-v3", label: "Google reCAPTCHA v3 (recaptcha-v3)" },
  { value: "hcaptcha", label: "hCaptcha (hcaptcha)" },
]

export function draftsFromState(
  state?: DeploymentConfigurationState
): DeploymentDrafts {
  return {
    pciCompliance: state?.effective.pci_compliance ?? "saq_a",
    outboundIPs: (state?.effective.outbound_ips ?? []).join("\n"),
    rateLimits: {
      purchase: String(
        state?.effective.rate_limits.purchase.requests_per_minute ?? 0
      ),
      payment: String(
        state?.effective.rate_limits.payment.requests_per_minute ?? 0
      ),
      subscribe: String(
        state?.effective.rate_limits.subscribe.requests_per_minute ?? 0
      ),
      webhook: String(
        state?.effective.rate_limits.webhook.requests_per_minute ?? 0
      ),
    },
    captchaProvider: state?.effective.captcha.provider ?? "",
    captchaSiteKey: state?.effective.captcha.site_key ?? "",
    captchaSecretKey: "",
    captchaClearSecret: false,
    cardVaultTenantId: state?.effective.card_vault.tenant_id ?? "",
    cardVaultKvMount: state?.effective.card_vault.kv_mount ?? "",
    hsApiBaseUrl: state?.effective.hyperswitch.api_base_url ?? "",
    hsSdkUrl: state?.effective.hyperswitch.sdk_url ?? "",
  }
}

export function syncSectionDrafts(
  current: DeploymentDrafts,
  updated: DeploymentConfigurationState,
  section: DeploymentMutationSection
): DeploymentDrafts {
  switch (section) {
    case "pci":
      return {
        ...current,
        pciCompliance: updated.effective.pci_compliance,
      }
    case "outbound_ips":
      return {
        ...current,
        outboundIPs: (updated.effective.outbound_ips ?? []).join("\n"),
      }
    case "rate_limits":
      return {
        ...current,
        rateLimits: {
          purchase: String(
            updated.effective.rate_limits.purchase.requests_per_minute
          ),
          payment: String(
            updated.effective.rate_limits.payment.requests_per_minute
          ),
          subscribe: String(
            updated.effective.rate_limits.subscribe.requests_per_minute
          ),
          webhook: String(
            updated.effective.rate_limits.webhook.requests_per_minute
          ),
        },
      }
    case "captcha":
      return {
        ...current,
        captchaProvider: updated.effective.captcha.provider || "",
        captchaSiteKey: updated.effective.captcha.site_key || "",
        captchaSecretKey: "",
        captchaClearSecret: false,
      }
    case "card_vault":
      return {
        ...current,
        cardVaultTenantId: updated.effective.card_vault.tenant_id || "",
        cardVaultKvMount: updated.effective.card_vault.kv_mount || "",
      }
    case "hyperswitch":
      return {
        ...current,
        hsApiBaseUrl: updated.effective.hyperswitch.api_base_url || "",
        hsSdkUrl: updated.effective.hyperswitch.sdk_url || "",
      }
    case "solana_generate":
    case "solana_crankers":
      return current
  }
}

export function formatLockSource(source: string): string {
  switch (source) {
    case "env":
      return "env"
    case "secret_file":
      return "secret_file"
    case "config_file":
      return "config_file"
    case "code":
      return "code"
    default:
      return source || "config"
  }
}

export function needsSaqDAttestation(
  current: PCICompliance,
  requested: PCICompliance
): boolean {
  return current !== "saq_d" && requested === "saq_d"
}

export function canConfirmSaqD(attested: boolean, reason: string): boolean {
  return attested && reason.trim().length > 0
}

export function parseOutboundIPsInput(raw: string): string[] {
  return raw
    .split(/[\n,]+/)
    .map((entry) => entry.trim())
    .filter(Boolean)
}

export function buildRateLimitsPatch(
  effective: EffectiveRateLimits,
  draft: Record<RateLimitBucket, string>,
  locks: Record<string, DeploymentConfigLock> | null | undefined
): { patch?: RateLimitsPatch; error?: string } {
  const patch: RateLimitsPatch = {}
  let changed = false
  for (const bucket of RATE_LIMIT_BUCKETS) {
    if (locks?.[bucket.lockKey]) continue
    const raw = draft[bucket.key].trim()
    if (!/^\d+$/.test(raw)) {
      return {
        error: `${bucket.label} requests per minute must be a non-negative whole number.`,
      }
    }
    const rpm = Number.parseInt(raw, 10)
    if (rpm !== effective[bucket.key].requests_per_minute) {
      patch[bucket.key] = { requests_per_minute: rpm }
      changed = true
    }
  }
  return changed ? { patch } : {}
}

export function crankersToInputs(
  crankers: readonly EffectiveSolanaCranker[]
): SolanaCrankerInput[] {
  return crankers.map((entry) =>
    entry.mode === "vault_transit"
      ? { mode: "vault_transit", key: entry.key ?? "" }
      : { mode: "local_keypair", public_key: entry.public_key ?? "" }
  )
}

export function formatDiffValue(value: unknown): string {
  if (value === undefined) return "—"
  if (value === null) return "null"
  if (typeof value === "string") return value === "" ? '""' : value
  if (typeof value === "number" || typeof value === "boolean")
    return String(value)
  try {
    return JSON.stringify(value)
  } catch {
    return String(value)
  }
}

function deploymentUrl(apiBaseUrl: string, suffix: string): string {
  const base = apiBaseUrl.replace(/\/$/, "")
  return `${base}/deployment/configuration${suffix}`
}

async function sendDeploymentRequest(
  auth: Pick<AuthClient, "authFetch">,
  url: string,
  init?: RequestInit
): Promise<Response> {
  try {
    return await auth.authFetch(url, init)
  } catch (error) {
    const transport = transportErrorMessage(error)
    if (transport) {
      throw new DeploymentConfigError(0, transport)
    }
    throw error
  }
}

async function parseError(
  response: Response,
  fallback: string
): Promise<DeploymentConfigError> {
  const payload = (await response
    .json()
    .catch(() => null)) as DeploymentConfigErrorPayload | null
  const message =
    payload?.error?.message ||
    transportErrorMessage({ status: response.status }) ||
    `${fallback} (${response.status}).`
  return new DeploymentConfigError(response.status, message, payload?.error)
}

export async function getDeploymentConfiguration(
  auth: Pick<AuthClient, "authFetch">,
  apiBaseUrl: string,
  signal?: AbortSignal
): Promise<DeploymentConfigurationState> {
  const response = await sendDeploymentRequest(
    auth,
    deploymentUrl(apiBaseUrl, ""),
    { signal }
  )
  if (!response.ok) {
    throw await parseError(response, "Failed to load deployment configuration")
  }
  return (await response.json()) as DeploymentConfigurationState
}

export async function updateDeploymentConfiguration(
  auth: Pick<AuthClient, "authFetch">,
  apiBaseUrl: string,
  params: UpdateDeploymentConfigurationParams
): Promise<DeploymentConfigurationState> {
  const response = await sendDeploymentRequest(
    auth,
    deploymentUrl(apiBaseUrl, ""),
    {
      method: "PATCH",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(params),
    }
  )
  if (!response.ok) {
    throw await parseError(
      response,
      "Failed to update deployment configuration"
    )
  }
  return (await response.json()) as DeploymentConfigurationState
}

export async function generateSolanaCranker(
  auth: Pick<AuthClient, "authFetch">,
  apiBaseUrl: string,
  params: GenerateSolanaCrankerParams = {}
): Promise<DeploymentConfigurationState> {
  const response = await sendDeploymentRequest(
    auth,
    deploymentUrl(apiBaseUrl, "/solana-cranker/generate"),
    {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(params),
    }
  )
  if (!response.ok) {
    throw await parseError(response, "Failed to generate Solana cranker key")
  }
  return (await response.json()) as DeploymentConfigurationState
}

export async function listDeploymentConfigurationHistory(
  auth: Pick<AuthClient, "authFetch">,
  apiBaseUrl: string,
  limit = 20,
  signal?: AbortSignal
): Promise<DeploymentConfigHistoryPage> {
  const response = await sendDeploymentRequest(
    auth,
    deploymentUrl(apiBaseUrl, `/history?limit=${encodeURIComponent(limit)}`),
    { signal }
  )
  if (!response.ok) {
    throw await parseError(
      response,
      "Failed to load deployment configuration history"
    )
  }
  return (await response.json()) as DeploymentConfigHistoryPage
}

export async function exportDeploymentConfigurationYAML(
  auth: Pick<AuthClient, "authFetch">,
  apiBaseUrl: string,
  clean = false,
  signal?: AbortSignal
): Promise<string> {
  const suffix = clean ? "/export?clean=true" : "/export"
  const response = await sendDeploymentRequest(
    auth,
    deploymentUrl(apiBaseUrl, suffix),
    { signal }
  )
  if (!response.ok) {
    throw await parseError(
      response,
      "Failed to export deployment configuration"
    )
  }
  return response.text()
}
