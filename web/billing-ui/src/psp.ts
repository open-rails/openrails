// OpenRails's browser-safe PSP projection (GET /config's payment). Which
// browser flow a PSP needs is decided here, never by the host.
import { z } from "zod"

export const pspConfigSchema = z.object({
  psp_id: z.string().min(1),
  /** The PSP's key. */
  key: z.string().min(1),
  rail: z.string(),
  /** The vault holding its new cards: its own (its rail) or a neutral one. */
  card_vault: z.string(),
  display_name: z.string(),
  /** `tokenize | card | elements | redirect | wallet` */
  flow: z.string(),
  /** True when deployment pci_compliance is saq_d and this PSP supports direct-card pass-through. */
  direct_card: z.boolean().optional(),
  config: z.record(z.string(), z.string()).nullish(),
  /**
   * New purchases and new cards use this PSP under the merchant's routing.
   * Other PSPs stay listed so existing cards and subscriptions keep working.
   */
  routed: z.boolean().nullish(),
  /**
   * `temporarily_unavailable`: the PSP could not be checked just now and is
   * listed without `config`; ask again after `retry_after` seconds.
   */
  status: z.string().nullish(),
  retry_after: z.number().int().nullish(),
})
export type PspConfig = z.infer<typeof pspConfigSchema>

/** PSPs that take new purchases and new cards. */
export const routedPsps = (psps: readonly PspConfig[]): PspConfig[] =>
  psps.filter((psp) => psp.routed !== false)

const cardFlows = new Set(["tokenize", "card", "elements"])
const tokenizedCardFlows = new Set(["tokenize", "elements"])

/**
 * Seconds until a card PSP listed as temporarily unavailable is worth asking
 * for again; null when none is.
 */
export function cardRetryAfter(
  psps: readonly PspConfig[],
  options?: { serverCardEntry?: boolean }
): number | null {
  const flows = options?.serverCardEntry ? cardFlows : tokenizedCardFlows
  const waits = psps
    .filter(
      (psp) =>
        !!psp.status &&
        (psp.card_vault === psp.rail ||
          (psp.card_vault === "platform" && psp.rail === "nmi")) &&
        flows.has(psp.flow)
    )
    .map((psp) => psp.retry_after ?? 30)
  return waits.length > 0 ? Math.min(...waits) : null
}

export type CardSetupDriver =
  "collect_js" | "card" | "stripe_elements" | "platform"

const usable = (value?: string) => !!value && !value.startsWith("preview_")

const stripeKey = (psp: PspConfig) =>
  psp.rail === "stripe" && !!psp.config?.publishable_key?.startsWith("pk_")

/** How a card is saved with this PSP in the page, or null when it cannot be. */
export function cardSetupDriver(psp: PspConfig): CardSetupDriver | null {
  if (psp.status) return null
  if (psp.card_vault === "platform")
    return psp.rail === "nmi" &&
      psp.flow === "tokenize" &&
      usable(psp.config?.public_api_key)
      ? "platform"
      : null
  if (psp.card_vault !== psp.rail) return null
  // The deployment accepts direct-card pass-through on this PSP (pci_compliance: saq_d).
  if (psp.flow === "card" && psp.rail === "nmi") return "card"
  if (
    psp.flow === "tokenize" &&
    usable(psp.config?.tokenization_key) &&
    !!psp.config?.tokenization_url
  )
    return "collect_js"
  if (stripeKey(psp)) return "stripe_elements"
  return null
}

/**
 * Whether a card can be saved with this PSP in the page. A direct-card
 * (`flow: "card"`) PSP takes raw card numbers, so it counts only with
 * `serverCardEntry`.
 */
export const canSavePaymentMethod = (
  psp: PspConfig,
  options?: { serverCardEntry?: boolean }
): boolean => {
  const driver = cardSetupDriver(psp)
  return (
    driver !== null &&
    (driver !== "card" || options?.serverCardEntry === true)
  )
}

/** Whether a pending payment on this PSP can be authenticated in the page. */
export const canAuthenticatePayment = (psp: PspConfig): boolean =>
  cardSetupDriver(psp) === "stripe_elements"
