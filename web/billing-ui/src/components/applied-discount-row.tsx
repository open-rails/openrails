// Displays an already-applied discount (link-applied or customer-attached,
// including free_shipping) transparently in checkout and cart summaries.
// OpenRails never renders a manual promo-code entry input box in checkout.
import type { DiscountSnapshot } from "../client/types"
import { useMessages } from "../i18n/context"
import { isZeroDecimal } from "../lib/money"

function formatPercentBps(bps: number): string {
  const whole = Math.floor(bps / 100)
  const frac = bps % 100
  if (frac === 0) return `${whole}%`
  return `${whole}.${String(frac).padStart(2, "0").replace(/0+$/, "")}%`
}

export interface AppliedDiscountRowProps {
  discount?: DiscountSnapshot | null
  discountAmount?: string
  formatMoney: (amount: string) => string
}

export function AppliedDiscountRow({
  discount,
  discountAmount,
  formatMoney,
}: AppliedDiscountRowProps) {
  const { t } = useMessages()
  const hasMonetaryDiscount =
    discountAmount !== undefined &&
    discountAmount !== "" &&
    !isZeroDecimal(discountAmount)
  if (!discount && !hasMonetaryDiscount) return null

  const label = discount?.name || t("discount.label")
  const isFreeShipping = discount?.kind === "free_shipping"
  let badge: string | null = null
  if (isFreeShipping) {
    badge = t("discount.freeShipping")
  } else if (discount?.kind === "percent" && discount.percent_bps != null) {
    badge = t("discount.percentOff", {
      percent: formatPercentBps(discount.percent_bps),
    })
  }

  return (
    <div
      data-testid="applied-discount"
      className="flex items-start justify-between gap-4 py-1.5 text-[13.5px] text-muted-foreground"
    >
      <span className="flex flex-wrap items-center gap-1.5">
        <span>{label}</span>
        {badge ? (
          <span className="inline-flex items-center rounded border border-border bg-muted px-1.5 py-0.5 text-[11px] font-medium text-foreground">
            {badge}
          </span>
        ) : null}
      </span>
      <span className="whitespace-nowrap tabular-nums">
        {isFreeShipping && !hasMonetaryDiscount
          ? t("discount.free")
          : `−${formatMoney(discountAmount ?? "0")}`}
      </span>
    </div>
  )
}
