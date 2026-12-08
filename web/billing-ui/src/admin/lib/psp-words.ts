// A payment account in the merchant's words: its provider and account as the
// provider names them, its credentials, environment and status.
import type { CardVaultStats, PSP } from "#orck/wire"

export const RAIL_NAMES: Record<string, string> = {
  nmi: "NMI",
  ccbill: "CCBill",
  stripe: "Stripe",
  solana: "Solana",
}

export const railName = (rail: string) => RAIL_NAMES[rail] ?? rail

// short keeps a long address readable: its start and end.
export const short = (value: string) =>
  value.length > 12 ? `${value.slice(0, 4)}…${value.slice(-4)}` : value

// pspAccount is the account in its provider's own words.
export function pspAccount(psp: PSP): { text: string; full?: string } {
  switch (psp.rail) {
    case "nmi":
      return { text: `Gateway ID ${psp.gateway_id ?? ""}` }
    case "stripe":
      return { text: `Account ${psp.account_id ?? ""}` }
    case "ccbill":
      return {
        text: `Account ${psp.client_accnum ?? ""}, sub-account ${psp.client_subacc ?? ""}`,
      }
    case "solana":
      return {
        text: `Treasury wallet ${short(psp.treasury ?? "")}`,
        full: psp.treasury,
      }
  }
  return { text: "" }
}

// pspSubtitle is "NMI · Gateway ID 579145".
export const pspSubtitle = (psp: PSP) =>
  `${railName(psp.rail)} · ${pspAccount(psp).text}`

const CREDENTIALS: Record<string, string> = {
  security_key: "Security key",
  secret_key: "Secret key",
  webhook_signing_secret: "Webhook signing secret",
  webhook_signing_secret_thin: "Thin-event signing secret",
  salt: "Salt",
  datalink_username: "DataLink username",
  datalink_password: "DataLink password",
  webhook_token: "Webhook token",
  api_key: "Private API key",
}

export const credentialLabel = (key: string) =>
  CREDENTIALS[key] ??
  key.charAt(0).toUpperCase() + key.slice(1).replaceAll("_", " ")

// An overlap slot keeps a rotated-out secret verifying for a while: an
// internal detail of rotation, never a credential to set.
export const overlapSlot = (key: string) => key.endsWith("_previous")

export const environmentLabel = (env: string) =>
  env.charAt(0).toUpperCase() + env.slice(1)

export type Tone = "settled" | "held" | "muted"

// pspStatus is the Status column: what the account's configuration lets it
// do, and why not.
export function pspStatus(psp: PSP): {
  label: string
  reason?: string
  tone: Tone
} {
  if (psp.archived) {
    if (psp.revision === 0) {
      return {
        label: "Archived",
        reason:
          "Not configured in Vault. Unarchive to restore and configure credentials.",
        tone: "muted",
      }
    }
    return {
      label: "Archived",
      reason: "Historical only: reads and writes are paused.",
      tone: "muted",
    }
  }
  switch (psp.status) {
    case "active":
      return { label: "Active", tone: "settled" }
    case "not_configured": {
      const missing = psp.status_reason
      const reason =
        missing && psp.credentials?.[missing]
          ? `${credentialLabel(missing)} not set`
          : (missing ?? undefined)
      return { label: "Not configured", reason, tone: "held" }
    }
    case "credentials_rejected":
      return {
        label: "Credentials rejected",
        reason: psp.status_reason ?? undefined,
        tone: "held",
      }
    case "draining":
    case "archived":
      return {
        label: "Archived",
        reason: "Historical only: reads and writes are paused.",
        tone: "muted",
      }
  }
  return { label: psp.status, tone: "muted" }
}

export const toneClass: Record<Tone, string> = {
  settled: "bg-settled-surface text-settled",
  held: "bg-held-surface text-held",
  muted: "",
}

export const VAULT_KINDS: Record<string, string> = {
  basis_theory: "Basis Theory",
  hyperswitch: "HyperSwitch",
  platform: "Platform vault",
}

export const vaultKindLabel = (kind: string) => VAULT_KINDS[kind] ?? kind

export const selfVaultedLabel = (rail: string) =>
  `Self-vaulted (${railName(rail)})`

// hasBuiltInCardVault reports whether a PSP rail maintains its own built-in
// self-scoped card vault (NMI and Stripe; never CCBill or Solana).
export const hasBuiltInCardVault = (psp: Pick<PSP, "rail">): boolean =>
  psp.rail === "nmi" || psp.rail === "stripe"

// vaultStatsKindLabel names a card vault's type in operational stats tables.
export const vaultStatsKindLabel = (kind: string, builtIn: boolean): string =>
  builtIn ? `Built-in (${railName(kind)})` : vaultKindLabel(kind)

// vaultStatsAccountLabel formats the translatable account/gateway prefix and
// raw identifier for a vault row so callers translate only the static prefix.
export function vaultStatsAccountLabel(
  stats: Pick<CardVaultStats, "kind" | "account_id">
): { prefix: string; value?: string } | null {
  switch (stats.kind) {
    case "nmi":
      return stats.account_id
        ? { prefix: "Gateway ID", value: stats.account_id }
        : null
    case "stripe":
      return stats.account_id
        ? { prefix: "Account", value: stats.account_id }
        : null
    case "basis_theory":
      return stats.account_id
        ? { prefix: "Tenant", value: stats.account_id }
        : null
    case "hyperswitch":
      return stats.account_id
        ? { prefix: "Merchant", value: stats.account_id }
        : null
    case "platform":
      return { prefix: "Hosted vault" }
  }
  return stats.account_id
    ? { prefix: "Account", value: stats.account_id }
    : null
}

// vaultEnvironmentClass maps a PSP environment (live/test/sandbox/mainnet/...)
// to the custodian environment class (live or test) used by the backend.
export const vaultEnvironmentClass = (environment: string): "live" | "test" =>
  environment === "live" || environment === "mainnet" ? "live" : "test"

// cardStorageLabel names where a PSP stores the cards it takes: its own
// vault (""), the platform vault, or one of the merchant's vaults by key.
export function cardStorageLabel(
  rail: string,
  custodian: string | undefined,
  vaultKinds: Record<string, string>
): string {
  if (!custodian) return selfVaultedLabel(rail)
  if (custodian === "platform") return VAULT_KINDS.platform
  return `${VAULT_KINDS[vaultKinds[custodian] ?? ""] ?? "Vault"} · ${custodian}`
}

export const SOLANA_ONE_TIME_ONLY_HINT =
  "One-time only · recurring off (no deployment cranker configured)"

// solanaPspCapabilityHint returns a non-alarming capability note for active
// Solana PSP rows when the deployment has no armed Solana cranker.
export function solanaPspCapabilityHint(
  psp: Pick<PSP, "rail" | "archived">,
  solanaRebillingArmed: boolean | undefined
): string | undefined {
  if (psp.rail !== "solana" || psp.archived || solanaRebillingArmed !== false)
    return undefined
  return SOLANA_ONE_TIME_ONLY_HINT
}
