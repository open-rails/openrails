import type {
  CCBillSubaccount,
  CCBillSubaccountParams,
  CardVault,
  CreatePSPParams,
  PSP,
  PSPCredential,
  RailDefinition,
  UpdatePSPParams,
} from "#orck/wire"
import { formatDate } from "#orba/lib/format"
import { RAIL_NAMES, vaultEnvironmentClass } from "#orba/lib/psp-words"
import { cardVaultSupportsRail } from "./custody"

export const NEW_PAYMENTS_OFF =
  "Off: existing subscriptions still renew, refunds and webhooks still work; no new checkout uses it."

// Public settings a PSP's rail takes, readable and editable in both Add and Edit.
export const PSP_SETTING_FIELDS: Record<
  string,
  {
    label: string
    hint: string
    info: string
  }
> = {
  tokenization_key: {
    label: "Tokenization key",
    hint: "NMI's public Collect.js key, for the card form.",
    info: "Browser-side public Collect.js key embedded in your checkout page so customer card numbers are tokenized directly with NMI without raw card numbers ever touching your server.",
  },
  publishable_key: {
    label: "Publishable key",
    hint: "Stripe's public key, for the card form. It starts with pk_.",
    info: "Browser-side public Stripe key (starts with pk_) used by Stripe Elements to tokenize cards safely in the customer's browser without raw card numbers touching your server.",
  },
}

const DEFAULT_RAIL_SETTING_FIELDS: Record<string, string[]> = {
  nmi: ["tokenization_key"],
  stripe: ["publishable_key"],
}

export const CREDENTIAL_INFO: Record<string, string> = {
  security_key:
    "Your private NMI API Security Key used on the server to charge cards, issue refunds, and query transactions. Stored write-only and never displayed again.",
  secret_key:
    "Your private Stripe secret API key (sk_live_ or sk_test_) used on the server to process payments, subscriptions, and refunds. Stored write-only and never displayed again.",
  webhook_signing_secret:
    "Shared secret used to cryptographically verify that incoming webhook events actually came from this payment provider and were not forged. Updating it automatically keeps the previous secret accepted for 24 hours.",
  webhook_signing_secret_thin:
    "Separate Stripe signing secret used to cryptographically verify incoming Stripe thin webhook events.",
  salt: "CCBill dynamic pricing and webhook verification salt. In CCBill Admin Portal, go to Account Info › Sub Account Admin › select subaccount › Advanced › Upgrade Security Setup Information › Encryption Key.",
  datalink_username:
    "Username for CCBill's DataLink reporting service, used by OpenRails to reconcile transactions and subscription status.",
  datalink_password:
    "Password for CCBill's DataLink reporting service. Stored write-only and never displayed again.",
  webhook_token:
    "Shared token used to verify that incoming webhook notifications came from this provider. Updating it automatically keeps the previous token accepted for 24 hours.",
}

export const CREDENTIAL_HINT: Record<string, string> = {
  salt: "In CCBill Admin: Account Info › Sub Account Admin › select subaccount › Advanced › Upgrade Security Setup Information › Encryption Key.",
}

export const ROTATED_WEBHOOK_SLOTS = new Set([
  "webhook_signing_secret",
  "webhook_token",
])

export const UNMASKED_CREDENTIAL_FIELDS = new Set(["datalink_username"])

// Each rail names its account in its own terms, read off its own dashboard.
// Naming where is the only way the field is answerable without a support
// ticket.
export const ACCOUNT_FIELDS: Record<
  string,
  { label: string; hint: string; info?: string }
> = {
  gateway_id: {
    label: "Gateway ID",
    hint: "The Gateway ID shown in your NMI dashboard.",
    info: "Your NMI merchant Gateway ID from the NMI dashboard. Used to uniquely identify which NMI account this PSP connects to.",
  },
  account_id: {
    label: "Account ID",
    hint: "Your Stripe account ID. It starts with acct_.",
    info: "Your Stripe account identifier (starts with acct_). OpenRails checks that your API keys belong to this exact Stripe account.",
  },
  client_accnum: {
    label: "Client account number",
    hint: "Your CCBill account number, such as 945280.",
    info: "Your numeric CCBill client account number (for example 945280) that identifies your merchant account at CCBill.",
  },
  treasury: {
    label: "Treasury Address",
    hint: "Solana public key (wallet address) where customer payments are received.",
  },
}

// What each environment means for money, in the merchant's words.
export const ENVIRONMENT_LABELS: Record<string, string> = {
  live: "Live: real money",
  test: "Test: the provider's own system, no money moves",
  sandbox: "Sandbox: the provider's separate sandbox",
  mainnet: "Mainnet: real money",
  devnet: "Devnet: Solana's development network",
  testnet: "Testnet: Solana's test network",
}

// Crisp provider names in the Add a PSP dropdown (NMI, CCBill, Stripe, Solana).
export function railProviderLabel(rail: string, displayName: string): string {
  return RAIL_NAMES[rail] ?? (displayName || rail)
}

// Credentials are write-only: a PSP shows whether each is set, never a value.
export function credentialTitle(c: PSPCredential): string {
  if (c.validated_at)
    return `Set; the provider last accepted it ${formatDate(c.validated_at)}`
  return c.configured ? "Set" : c.required ? "Not set: required" : "Not set"
}

export function singleVaultOptionHint(rail: string): string {
  if (rail === "nmi") {
    return "Add a Basis Theory vault in Card vaults (or configure HyperSwitch in your deployment) to store cards outside this PSP."
  }
  return "Stripe stores saved cards in its own vault. External card vaults (Basis Theory, HyperSwitch) are currently supported on NMI."
}

export function buildUnarchivePSPRequest(
  psp: Pick<PSP, "id" | "key" | "revision">
): {
  confirm: { title: string; description: string; confirmLabel: string }
  mutation: { id: string; psp: UpdatePSPParams }
} {
  return {
    confirm: {
      title: `Unarchive ${psp.key}?`,
      description:
        psp.revision === 0
          ? "Creates this PSP's configuration in Vault so you can enter credentials and resume reads and writes. New payments stay off until you turn them on."
          : "Resumes reads and writes to this PSP and automatically catches up from its last known state. New payments stay off until you turn them on.",
      confirmLabel: "Unarchive PSP",
    },
    mutation: {
      id: psp.id,
      psp: {
        archived: false,
        expected_revision: psp.revision,
      },
    },
  }
}

export function buildDeletePSPRequest(psp: Pick<PSP, "id" | "key">): {
  confirm: { title: string; description: string; confirmLabel: string }
  id: string
} {
  return {
    confirm: {
      title: `Delete ${psp.key}?`,
      description:
        "This PSP has no subscriptions, payments, or history and will be permanently removed.",
      confirmLabel: "Delete PSP",
    },
    id: psp.id,
  }
}

export function pspSettingFieldKeys(
  rail: string,
  definition?: Pick<RailDefinition, "fields">
): string[] {
  const fromDef = (definition?.fields ?? []).filter((key) => Boolean(key))
  const keys =
    fromDef.length > 0 ? fromDef : (DEFAULT_RAIL_SETTING_FIELDS[rail] ?? [])
  return Array.from(new Set(keys))
}

export function readPSPSettingValue(psp: PSP, key: string): string {
  const value = (psp as Record<string, unknown>)[key]
  return typeof value === "string" ? value : ""
}

export function isWebhookCredentialKey(key: string): boolean {
  return key.startsWith("webhook_")
}

export function splitPSPCredentialKeys(credentialKeys: string[]): {
  setupKeys: string[]
  webhookKeys: string[]
} {
  return {
    setupKeys: credentialKeys.filter((name) => !isWebhookCredentialKey(name)),
    webhookKeys: credentialKeys.filter((name) => isWebhookCredentialKey(name)),
  }
}

export type CCBillSubaccountDraft = {
  id: string
  subaccount: string
  originalSubaccount?: string
  isDefault: boolean
  saltConfigured: boolean
  salt: string
  clearSalt: boolean
}

export function ccbillDraftSaltConfigured(row: CCBillSubaccountDraft): boolean {
  return Boolean(
    row.saltConfigured &&
    row.originalSubaccount !== undefined &&
    row.subaccount.trim() === row.originalSubaccount
  )
}

let ccbillDraftSeq = 0
export function nextCCBillDraftId(): string {
  ccbillDraftSeq += 1
  return `sub-${ccbillDraftSeq}`
}

export function emptyCCBillSubaccounts(): CCBillSubaccountDraft[] {
  return [
    {
      id: nextCCBillDraftId(),
      subaccount: "",
      isDefault: true,
      saltConfigured: false,
      salt: "",
      clearSalt: false,
    },
  ]
}

export function ccbillSubaccountDraftsFromPSP(
  subaccounts?: CCBillSubaccount[]
): CCBillSubaccountDraft[] {
  if (!subaccounts || subaccounts.length === 0) {
    return emptyCCBillSubaccounts()
  }
  return subaccounts.map((item, idx) => ({
    id: `existing-${item.subaccount}-${idx}`,
    subaccount: item.subaccount,
    originalSubaccount: item.subaccount,
    isDefault: Boolean(item.default),
    saltConfigured: Boolean(item.salt_configured),
    salt: "",
    clearSalt: false,
  }))
}

export function ccbillSubaccountsValid(rows: CCBillSubaccountDraft[]): boolean {
  if (rows.length === 0) return false
  const seen = new Set<string>()
  let defaultCount = 0
  for (const row of rows) {
    const num = row.subaccount.trim()
    if (!/^\d+$/.test(num) || seen.has(num)) return false
    seen.add(num)
    if (row.isDefault) defaultCount += 1
  }
  return defaultCount === 1
}

export function ccbillSubaccountsDirty(
  current: CCBillSubaccount[] | undefined,
  rows: CCBillSubaccountDraft[]
): boolean {
  const orig = current ?? []
  if (orig.length !== rows.length) return true
  for (let i = 0; i < rows.length; i++) {
    const r = rows[i]!
    const o = orig[i]!
    if (r.subaccount.trim() !== o.subaccount) return true
    if (r.isDefault !== Boolean(o.default)) return true
    if (r.salt.trim() !== "") return true
    if (r.clearSalt) return true
  }
  return false
}

export function buildCCBillSubaccountParams(
  rows: CCBillSubaccountDraft[]
): CCBillSubaccountParams[] {
  return rows.map((row) => {
    const trimmedSalt = row.salt.trim()
    const clearSalt = row.clearSalt && ccbillDraftSaltConfigured(row)
    return {
      subaccount: row.subaccount.trim(),
      ...(row.isDefault ? { default: true } : {}),
      ...(trimmedSalt
        ? { salt: trimmedSalt }
        : clearSalt
          ? { clear_salt: true }
          : {}),
    }
  })
}

export function railSupportsCardVaultSelection(rail: string): boolean {
  return rail === "nmi" || rail === "stripe"
}

export function editPSPCardVaultOptions(
  psp: Pick<PSP, "rail" | "card_storage_options">
): string[] {
  if (!railSupportsCardVaultSelection(psp.rail)) return []
  const storageOptions = psp.card_storage_options ?? []
  return storageOptions.length > 0 ? storageOptions : [""]
}

export function addCardVaultOptions(
  rail: string,
  environment: string,
  cardVaults: CardVault[],
  platformVaultClasses: Set<"live" | "test">
): string[] {
  const options = [""]
  if (!environment) return options
  const envClass = vaultEnvironmentClass(environment)
  const matching = cardVaults
    .filter(
      (v) =>
        !v.archived &&
        v.environment === envClass &&
        cardVaultSupportsRail(v.kind, rail)
    )
    .map((v) => v.key)
    .sort()
  options.push(...matching)
  if (rail === "nmi" && platformVaultClasses.has(envClass)) {
    options.push("platform")
  }
  return options
}

export function buildCreatePSPPayload({
  value,
  definition,
  eligibleVaults,
}: {
  value: {
    rail: string
    environment: string
    key: string
    card_vault: string
    account: Record<string, string>
    settings: Record<string, string>
    subaccounts?: CCBillSubaccountDraft[]
    credentials: Record<string, string>
  }
  definition?: Pick<
    RailDefinition,
    "account_fields" | "fields" | "credential_keys"
  >
  eligibleVaults: string[]
}): CreatePSPParams {
  const { setupKeys } = splitPSPCredentialKeys(
    definition?.credential_keys ?? []
  )
  const credentials = Object.fromEntries(
    setupKeys
      .map((name) => [name, (value.credentials[name] ?? "").trim()] as const)
      .filter(([, item]) => item !== "")
  )
  const settingKeys = pspSettingFieldKeys(value.rail, definition)
  const settings = Object.fromEntries(
    settingKeys
      .map((name) => [name, (value.settings[name] ?? "").trim()] as const)
      .filter(([, item]) => item !== "")
  )
  const cardVault =
    value.rail !== "ccbill" &&
    value.card_vault &&
    eligibleVaults.includes(value.card_vault)
      ? value.card_vault
      : ""
  return {
    key: value.key.trim().toLowerCase(),
    rail: value.rail as PSP["rail"],
    environment: value.environment as PSP["environment"],
    ...(cardVault ? { card_vault: cardVault } : {}),
    ...Object.fromEntries(
      (definition?.account_fields ?? []).map((name) => [
        name,
        (value.account[name] ?? "").trim(),
      ])
    ),
    ...settings,
    ...(value.rail === "ccbill" && (value.subaccounts?.length ?? 0) > 0
      ? { subaccounts: buildCCBillSubaccountParams(value.subaccounts!) }
      : {}),
    ...(Object.keys(credentials).length ? { credentials } : {}),
  }
}

export function webhookOnboardingSuffix(rail: string): string {
  switch (rail) {
    case "nmi":
      return " was created. Add this webhook URL in your provider's dashboard, then save the signing secret below — or skip for now and finish later from Edit."
    case "ccbill":
      return " was created. Copy this Webhook URL into CCBill Admin for each configured subaccount — or finish later from Edit."
    case "stripe":
      return " was created. If you manage this endpoint manually in Stripe, copy the URL below and save its signing secret — or finish later from Edit."
    default:
      return " was created. Configure this webhook URL in your provider's dashboard, or finish later from Edit."
  }
}

export function webhookSaveButtonLabel(rail: string): string {
  return rail === "ccbill" ? "Save webhook token" : "Save webhook secret"
}

export function webhookSavedToastMessage(rail: string): string {
  return rail === "ccbill" ? "Webhook token saved" : "Webhook secret saved"
}
