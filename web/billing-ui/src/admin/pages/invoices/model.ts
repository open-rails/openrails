import type { Invoice, Payment } from "#orck/client/generated/wire"
import type { UsageAction } from "#orck/admin/lib/api/invoice-endpoints"
import {
  amountFromInput,
  compareDecimals,
  isPositiveDecimal,
} from "#orck/admin/lib/format"

export const usageActionLabels: Record<UsageAction, string> = {
  waive_balance: "Waive balance",
  mark_uncollectible: "Mark uncollectible",
  record_payment: "Record payment",
}
export const usageActionDescriptions: Record<UsageAction, string> = {
  waive_balance:
    "Forgive the remaining debt. Existing payments stay recorded and are not refunded.",
  mark_uncollectible:
    "Stop scheduled collection. What the invoice owes remains owed; collecting it again reopens it.",
  record_payment:
    "Record money already received outside automatic collection. This does not charge a payment method.",
}
// usageActions are what staff who may change billing can do to a usage
// invoice in its state: none while a collection is in progress.
export function usageActions(invoice: Invoice): UsageAction[] {
  const usage = invoice.usage
  if (invoice.payment.status === "processing" || invoice.collection_owner !== "engine" || !usage || !isPositiveDecimal(usage.amount_due)) return []
  switch (invoice.status) {
    case "open":
      return ["record_payment", "mark_uncollectible", "waive_balance"]
    case "uncollectible":
      return ["record_payment", "waive_balance"]
  }
  return []
}
export function usageResultMessage(result: Invoice | Payment) {
  if ("kind" in result) return "Payment recorded."
  if (result.status === "paid") return "Invoice paid."
  if (result.payment.status === "processing")
    return "Collection is pending verification. No new collection should be started."
  return "Invoice updated."
}
export function usagePaymentAmount(
  input: string,
  amountDue: string,
  decimals: number
) {
  const amount = amountFromInput(input.trim(), decimals)
  if (amount === null)
    throw new Error(
      `Enter a positive amount with up to ${decimals} decimal places.`
    )
  if (!isPositiveDecimal(amount) || compareDecimals(amount, amountDue) > 0)
    throw new Error(
      "Payment must be positive and no greater than what the invoice owes."
    )
  return amount
}
