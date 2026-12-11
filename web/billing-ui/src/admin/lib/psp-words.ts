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
    case "ccbill": {
      const subs = (psp.subaccounts ?? [])
        .map((s) => s.subaccount)
        .filter(Boolean)
      const suffix =
        subs.length > 0
          ? ` · ${subs.length === 1 ? "Subaccount" : "Subaccounts"} ${subs.join(", ")}`
          : ""
      return {
        text: `Account ${psp.client_accnum ?? ""}${suffix}`,
      }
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
  subaccounts: "Subaccounts",
  datalink_username: "DataLink username",
  datalink_password: "DataLink password",
  webhook_token: "Webhook token",
  api_key: "Private API key",
  treasury: "Treasury wallet",
}

export const credentialLabel = (key: string) =>
  CREDENTIALS[key] ??
  key.charAt(0).toUpperCase() + key.slice(1).replaceAll("_", " ")

export const environmentLabel = (env: string) =>
  env.charAt(0).toUpperCase() + env.slice(1)

export type Tone = "settled" | "held" | "muted"

// pspMissingReason formats a missing-credential status_reason in the
// merchant's words for views without a separate Credentials column.
export function pspMissingReason(psp: PSP): string | undefined {
  const missing = psp.status_reason
  if (!missing) return undefined
  return psp.credentials?.[missing] ||
    (psp.rail === "ccbill" && missing === "salt")
    ? `${credentialLabel(missing)} not set`
    : missing
}

// isReadOnlyPSP reports whether a PSP can read/reconcile from its provider
// (e.g. CCBill with DataLink credentials configured) but lacks checkout
// credentials needed to take new payments.
export function isReadOnlyPSP(psp: PSP): boolean {
  if (psp.archived || psp.status !== "not_configured") return false
  if (psp.freshness?.cause === "credentials_refused") return false
  if (psp.rail === "ccbill") {
    const creds = psp.credentials ?? {}
    const defaultSub = (psp.subaccounts ?? []).find((s) => s.default)
    const defaultSaltSet = Boolean(defaultSub?.salt_configured)
    return Boolean(
      creds.datalink_username?.configured &&
      creds.datalink_password?.configured &&
      !defaultSaltSet
    )
  }
  return false
}

// missingPaymentCredentials returns the required payment credential/account
// keys that are absent from psp and block taking new payments on its rail
// (NMI: security_key, Stripe: secret_key, CCBill: default subaccount salt,
// Solana: treasury).
export function missingPaymentCredentials(psp: PSP): string[] {
  if (psp.rail === "solana") {
    return psp.treasury?.trim() ? [] : ["treasury"]
  }
  if (psp.rail === "ccbill") {
    const defaultSub = (psp.subaccounts ?? []).find((s) => s.default)
    if (!defaultSub) return ["subaccounts"]
    return defaultSub.salt_configured ? [] : ["salt"]
  }
  const missing: string[] = []
  for (const [key, credential] of Object.entries(psp.credentials ?? {})) {
    if (
      credential.required &&
      !credential.configured &&
      !key.startsWith("webhook_")
    ) {
      missing.push(key)
    }
  }
  return missing
}

// takesNewPaymentsBlockedReason explains why toggling Takes new payments ON is
// currently blocked for psp, or undefined when turning it on is allowed.
export function takesNewPaymentsBlockedReason(psp: PSP): string | undefined {
  if (psp.archived) {
    return "Unarchive this PSP to take new payments."
  }
  if (psp.status === "credentials_rejected") {
    return "Update rejected credentials to take new payments."
  }
  const missing = missingPaymentCredentials(psp)
  if (missing.length > 0) {
    const labels = missing.map(credentialLabel).join(", ")
    return `Configure ${labels} to take new payments.`
  }
  return undefined
}

// missingWebhookCredential returns the primary webhook secret/token slot
// that is declared on psp but not yet configured (excluding secondary slots
// such as Stripe's optional thin-event secret).
export function missingWebhookCredential(psp: PSP): string | undefined {
  if (psp.webhook_secret_ring?.current) return undefined
  for (const key of ["webhook_signing_secret", "webhook_token"]) {
    const credential = psp.credentials?.[key]
    if (credential && !credential.configured) {
      return key
    }
  }
  return undefined
}

// nmiTokenizationHint notes when an active NMI PSP lacks a Collect.js
// tokenization_key (browser card checkout cannot tokenize new cards).
export function nmiTokenizationHint(psp: PSP): string | undefined {
  if (psp.archived || psp.rail !== "nmi") return undefined
  if (psp.tokenization_key?.trim()) return undefined
  return "Tokenization key not set · browser card checkout off"
}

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
      if (missingWebhookCredential(psp)) {
        return { label: "Webhooks off", tone: "held" }
      }
      return { label: "Healthy", tone: "settled" }
    case "not_configured": {
      if (isReadOnlyPSP(psp)) {
        const defaultSub = (psp.subaccounts ?? []).find((s) => s.default)
        const saltLabel = defaultSub
          ? `Salt (${defaultSub.subaccount})`
          : "Salt"
        return {
          label: "Sync only",
          reason: `Missing ${saltLabel} for checkout`,
          tone: "muted",
        }
      }
      const missing = psp.status_reason
      const reason =
        missing &&
        (psp.credentials?.[missing] ||
          (psp.rail === "ccbill" && missing === "salt"))
          ? undefined
          : (missing ?? undefined)
      return { label: "Not configured", reason, tone: "held" }
    }
    case "credentials_rejected":
      return {
        label: "Credentials rejected",
        reason: psp.status_reason ?? undefined,
        tone: "held",
      }
    case "archived":
      return {
        label: "Archived",
        reason: "Historical only: reads and writes are paused.",
        tone: "muted",
      }
  }
  return { label: psp.status, tone: "muted" }
}

// builtInVaultStatus reports readiness of a direct-card PSP's built-in card
// vault based on vault/payment credential readiness (including browser card
// tokenization on NMI), never webhook state.
export function builtInVaultStatus(psp: PSP): {
  label: string
  reason?: string
  tone: Tone
} {
  if (psp.archived || psp.status === "archived") {
    return { label: "Archived", tone: "muted" }
  }
  if (psp.status === "credentials_rejected") {
    return { label: "Credentials rejected", tone: "held" }
  }
  if (
    psp.status === "not_configured" ||
    missingPaymentCredentials(psp).length > 0
  ) {
    return { label: "Not configured", tone: "held" }
  }
  if (psp.rail === "nmi" && !psp.tokenization_key?.trim()) {
    return {
      label: "Existing cards only",
      reason: "Tokenization key not set: cannot vault new cards in browser",
      tone: "held",
    }
  }
  return { label: "Active", tone: "settled" }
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
