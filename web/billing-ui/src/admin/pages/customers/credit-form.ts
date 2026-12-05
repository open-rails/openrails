import type { WalletGrantInput } from "#orck/admin/lib/api/credit-types"
import { amountFromInput, isPositiveDecimal } from "#orck/admin/lib/format"

export function walletGrantInput(
  input: {
    amount: string
    decimals: number
    currency: string
    expires: string
    description: string
    sourceID: string
  },
  now = Date.now()
): WalletGrantInput {
  const amount = amountFromInput(input.amount, input.decimals)
  if (amount === null || !isPositiveDecimal(amount))
    throw new Error(
      `Enter a positive amount with at most ${input.decimals} decimal places, within the supported range.`
    )
  const currency = input.currency.trim()
  if (!currency) throw new Error("Select a currency.")
  let expires: string | undefined
  if (input.expires) {
    const time = new Date(input.expires).getTime()
    if (!Number.isFinite(time) || time <= now)
      throw new Error("Expiry must be a valid future date.")
    expires = new Date(time).toISOString()
  }
  return {
    amount,
    currency,
    source: "admin",
    source_id: input.sourceID,
    expires_at: expires,
    description: input.description.trim() || undefined,
  }
}
