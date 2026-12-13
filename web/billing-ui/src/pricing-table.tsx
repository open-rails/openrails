import * as React from "react"
import { cn } from "cn"

import { formatMoney, RESET } from "#orck/account/format"
import { EmptyState, ErrorState } from "#orck/account/section"
import type { BillingAppearance } from "#orck/appearance"
import type { BillingClientOptions } from "#orck/client/client"
import type {
  CreditBalance,
  CurrencyScales,
  CustomerDiscount,
  Discount,
  PublicPricingPrice,
  PublicPricingProduct,
} from "#orck/client/types"
import { Badge } from "#orck/components/ui/badge"
import { Button } from "#orck/components/ui/button"
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "#orck/components/ui/card"
import { Skeleton } from "#orck/components/ui/skeleton"
import { useMessages } from "#orck/i18n/context"
import type { Translator } from "#orck/i18n/messages"
import { accessLabel, everyLabel } from "#orck/lib/period"
import {
  computePriceAdjustment,
  formatPercentBps,
} from "#orck/lib/price-adjustments"
import {
  useOptionalCurrencyMinorScales,
  useOptionalCurrencyScales,
} from "#orck/react/config"
import {
  useOptionalBuyerPricingContext,
  usePublicPricing,
} from "#orck/react/hooks"
import { useUiSettings } from "#orck/scope-context"
import { useScopeProps } from "#orck/scope-props"

export interface PricingTableProps {
  /** Merchant slug passed to `GET /merchants/{slug}/pricing`. */
  merchantSlug: string
  /** Optional API base URL when rendered standalone outside `<BillingProvider>`. */
  baseUrl?: string
  /** Optional custom fetch transport. */
  fetch?: BillingClientOptions["fetch"]
  /** Called when the buyer selects a price. */
  onSelectPrice?: (
    price: PublicPricingPrice,
    product: PublicPricingProduct
  ) => void
  /** Custom CTA button label (or formatter per price/product). */
  selectLabel?:
    | string
    | ((price: PublicPricingPrice, product: PublicPricingProduct) => string)
  /** Optional product key to highlight as recommended. */
  highlightedProductKey?: string
  /** Set false when the visitor is known to be signed out (skips `/me/*` reads). */
  signedIn?: boolean
  /** Optional pre-loaded attached customer discounts (overrides `/me/discounts`). */
  customerDiscounts?: readonly CustomerDiscount[]
  /** Optional pre-loaded prepaid credit balances (overrides `/me/account`). */
  creditBalances?: readonly CreditBalance[]
  appearance?: BillingAppearance
  className?: string
}

type BillingCadence = "monthly" | "annual" | "other"

function priceCadence(price: PublicPricingPrice): BillingCadence {
  if (price.billing_type !== "recurring") return "other"
  if (
    price.billing_interval_months === 1 ||
    price.billing_interval_hours === 720
  )
    return "monthly"
  if (
    price.billing_interval_months === 12 ||
    price.billing_interval_hours === 8760
  )
    return "annual"
  return "other"
}

function compareProducts(
  a: PublicPricingProduct,
  b: PublicPricingProduct
): number {
  const aGroup = a.tier_group?.trim() ?? ""
  const bGroup = b.tier_group?.trim() ?? ""
  if (Boolean(aGroup) !== Boolean(bGroup)) return aGroup ? -1 : 1
  if (aGroup !== bGroup) return aGroup.localeCompare(bGroup)
  if (a.tier_rank !== b.tier_rank) return a.tier_rank - b.tier_rank
  if (a.key !== b.key) return a.key.localeCompare(b.key)
  return a.id.localeCompare(b.id)
}

function formatPriceAmount(
  price: PublicPricingPrice,
  scales: CurrencyScales,
  m: Translator,
  locale?: string
): string {
  if (price.customer_amount) {
    const min =
      formatMoney(
        price.customer_amount.min_amount,
        price.currency,
        scales,
        locale
      ) ?? `${price.customer_amount.min_amount} ${price.currency}`
    const max =
      formatMoney(
        price.customer_amount.max_amount,
        price.currency,
        scales,
        locale
      ) ?? `${price.customer_amount.max_amount} ${price.currency}`
    return m.t("pricing.customAmountRange", { min, max })
  }
  return (
    formatMoney(price.amount, price.currency, scales, locale) ??
    `${price.amount} ${price.currency}`
  )
}

function formatPriceCadence(
  price: PublicPricingPrice,
  m: Translator
): string {
  if (price.billing_interval_months === 12) return m.t("pricing.perYear")
  if (price.billing_interval_months === 1) return m.t("pricing.perMonth")
  if (price.billing_interval_months)
    return m.plural("interval.every.month", price.billing_interval_months)
  if (price.billing_interval_hours === 8760) return m.t("pricing.perYear")
  if (price.billing_interval_hours === 720) return m.t("pricing.perMonth")
  if (price.billing_interval_hours)
    return everyLabel(price.billing_interval_hours, m) ?? m.t("interval.once")
  return accessLabel(price.access_duration_hours, m) ?? m.t("interval.once")
}

function formatDiscountOfferBadge(
  discount: Discount,
  currency: string,
  scales: CurrencyScales,
  m: Translator,
  locale?: string
): string | null {
  if (discount.kind === "percent" && discount.percent_bps) {
    return m.t("discount.percentOff", {
      percent: formatPercentBps(discount.percent_bps),
    })
  }
  if (discount.kind === "fixed" && discount.amount) {
    const formatted =
      formatMoney(discount.amount, discount.currency ?? currency, scales, locale) ??
      `${discount.amount} ${discount.currency ?? currency}`
    return m.t("discount.amountOff", { amount: formatted })
  }
  if (discount.kind === "free_shipping") {
    return m.t("discount.freeShipping")
  }
  return null
}

function formatFirstPeriodQualifier(
  price: PublicPricingPrice,
  discount: Discount | null,
  m: Translator
): string {
  if (
    discount?.duration === "repeating" &&
    discount.duration_cycles != null &&
    discount.duration_cycles > 1
  ) {
    return m.t("pricing.forCycles", { count: discount.duration_cycles })
  }
  const cadence = priceCadence(price)
  if (cadence === "monthly") return m.t("pricing.firstMonth")
  if (cadence === "annual") return m.t("pricing.firstYear")
  return m.t("pricing.firstPeriod")
}

function PricingSkeleton() {
  return (
    <div
      data-testid="pricing-table-loading"
      aria-busy="true"
      className="grid gap-4 @md:grid-cols-2 @2xl:grid-cols-3"
    >
      {[0, 1, 2].map((i) => (
        <Card key={i} className="gap-4">
          <CardHeader>
            <Skeleton className="h-5 w-28" />
            <Skeleton className="h-3.5 w-44" />
          </CardHeader>
          <CardContent className="grid gap-3">
            <Skeleton className="h-8 w-32" />
            <Skeleton className="h-9 w-full" />
          </CardContent>
        </Card>
      ))}
    </div>
  )
}

export function PricingTable({
  merchantSlug,
  baseUrl,
  fetch: customFetch,
  onSelectPrice,
  selectLabel,
  highlightedProductKey,
  signedIn,
  customerDiscounts,
  creditBalances,
  appearance,
  className,
}: PricingTableProps) {
  const m = useMessages()
  const { t } = m
  const { locale } = useUiSettings()
  const scope = useScopeProps(appearance)
  const scales = useOptionalCurrencyScales()
  const minorScales = useOptionalCurrencyMinorScales()
  const buyerPricing = useOptionalBuyerPricingContext({
    signedIn,
    discountsOverride: customerDiscounts,
    creditBalancesOverride: creditBalances,
  })
  const { pricing, loading, error, refetch } = usePublicPricing(merchantSlug, {
    baseUrl,
    fetch: customFetch,
  })
  const [interval, setInterval] = React.useState<"monthly" | "annual">(
    "monthly"
  )

  const products = React.useMemo(
    () =>
      [...(pricing?.products ?? [])]
        .filter((p) => p.prices.length > 0)
        .sort(compareProducts),
    [pricing]
  )

  const hasMonthlyAndAnnual = React.useMemo(() => {
    let hasMonthly = false
    let hasAnnual = false
    for (const product of products) {
      for (const price of product.prices) {
        const cadence = priceCadence(price)
        if (cadence === "monthly") hasMonthly = true
        else if (cadence === "annual") hasAnnual = true
      }
    }
    return hasMonthly && hasAnnual
  }, [products])

  let body: React.ReactNode
  if (pricing === null && error) {
    body = <ErrorState error={error} onRetry={refetch} />
  } else if (pricing === null && loading) {
    body = <PricingSkeleton />
  } else if (products.length === 0) {
    body = (
      <EmptyState
        title={t("pricing.empty")}
        description={t("pricing.emptyDescription")}
      />
    )
  } else {
    body = (
      <div className="grid gap-5">
        {hasMonthlyAndAnnual ? (
          <div
            role="group"
            aria-label={t("usage.intervalLabel")}
            data-testid="pricing-interval-toggle"
            className="flex justify-center gap-2"
          >
            <Button
              type="button"
              size="sm"
              variant={interval === "monthly" ? "default" : "outline"}
              aria-pressed={interval === "monthly"}
              onClick={() => setInterval("monthly")}
            >
              {t("pricing.monthly")}
            </Button>
            <Button
              type="button"
              size="sm"
              variant={interval === "annual" ? "default" : "outline"}
              aria-pressed={interval === "annual"}
              onClick={() => setInterval("annual")}
            >
              {t("pricing.annual")}
            </Button>
          </div>
        ) : null}

        <div className="grid gap-4 @md:grid-cols-2 @2xl:grid-cols-3">
          {products.map((product) => {
            const visiblePrices = hasMonthlyAndAnnual
              ? (() => {
                  const matching = product.prices.filter(
                    (p) => priceCadence(p) === interval
                  )
                  const other = product.prices.filter(
                    (p) => priceCadence(p) === "other"
                  )
                  if (matching.length > 0) return [...matching, ...other]
                  return product.prices
                })()
              : product.prices
            const highlighted = highlightedProductKey === product.key
            const creditSummary =
              product.credit_grant?.amount
                ? t("pricing.creditsIncluded", {
                    amount:
                      formatMoney(
                        product.credit_grant.amount,
                        product.credit_grant.currency,
                        scales,
                        locale
                      ) ??
                      `${product.credit_grant.amount} ${product.credit_grant.currency}`,
                  })
                : null

            return (
              <Card
                key={product.id}
                data-testid="pricing-product"
                data-product-key={product.key}
                data-tier-group={product.tier_group ?? undefined}
                data-tier-rank={product.tier_rank}
                className={cn(
                  "flex flex-col justify-between gap-4 bg-card text-card-foreground",
                  highlighted && "border-primary ring-1 ring-primary"
                )}
              >
                <CardHeader>
                  <div className="flex items-start justify-between gap-2">
                    <CardTitle role="heading" aria-level={3}>
                      {product.display_name}
                    </CardTitle>
                    {highlighted ? (
                      <Badge variant="default">{t("pricing.featured")}</Badge>
                    ) : null}
                  </div>
                  {product.description ? (
                    <CardDescription>{product.description}</CardDescription>
                  ) : null}
                </CardHeader>

                <CardContent className="grid gap-4">
                  {creditSummary ? (
                    <p className="text-xs font-medium text-muted-foreground">
                      {creditSummary}
                    </p>
                  ) : null}

                  {product.entitlements.length > 0 ? (
                    <ul className="grid gap-1 text-xs text-muted-foreground">
                      {product.entitlements.map((ent) => (
                        <li key={ent} className="truncate">
                          • {ent}
                        </li>
                      ))}
                    </ul>
                  ) : null}

                  <div className="grid gap-3">
                    {visiblePrices.map((price) => {
                      const amountText = formatPriceAmount(
                        price,
                        scales,
                        m,
                        locale
                      )
                      const cadenceText = formatPriceCadence(price, m)
                      const adjustment = price.customer_amount
                        ? null
                        : computePriceAdjustment(
                            {
                              productId: product.id,
                              priceId: price.id,
                              amount: price.amount,
                              currency: price.currency,
                              recurring: price.billing_type === "recurring",
                              isCredit: Boolean(product.credit_grant?.amount),
                            },
                            {
                              discounts: buyerPricing.discounts,
                              creditBalances: buyerPricing.creditBalances,
                              scales,
                              minorScales,
                            }
                          )
                      const isAdjusted = adjustment?.isAdjusted ?? false
                      const adjustedAmountText =
                        adjustment && isAdjusted
                          ? (formatMoney(
                              adjustment.finalAmount,
                              price.currency,
                              scales,
                              locale
                            ) ?? `${adjustment.finalAmount} ${price.currency}`)
                          : null
                      const discountBadgeText =
                        adjustment?.discount && isAdjusted
                          ? formatDiscountOfferBadge(
                              adjustment.discount.discount,
                              price.currency,
                              scales,
                              m,
                              locale
                            )
                          : null
                      const isRecurring = price.billing_type === "recurring"
                      const isFiniteDiscount =
                        adjustment?.discount != null &&
                        adjustment.discount.discount.duration !== "forever"
                      const hasCreditApplied = adjustment?.credit != null
                      const adjustedCadenceText =
                        isAdjusted &&
                        isRecurring &&
                        (isFiniteDiscount || hasCreditApplied)
                          ? formatFirstPeriodQualifier(
                              price,
                              isFiniteDiscount && !hasCreditApplied
                                ? adjustment!.discount!.discount
                                : null,
                              m
                            )
                          : cadenceText
                      const renewalAfterAmount =
                        adjustment?.discount &&
                        adjustment.discount.discount.duration === "forever"
                          ? (formatMoney(
                              adjustment.afterDiscountAmount,
                              price.currency,
                              scales,
                              locale
                            ) ?? amountText)
                          : amountText
                      const showThenLine =
                        isAdjusted &&
                        isRecurring &&
                        (isFiniteDiscount || hasCreditApplied)
                      const creditIndicatorText = adjustment?.credit
                        ? t("pricing.creditApplied", {
                            amount:
                              formatMoney(
                                adjustment.credit.creditApplied,
                                price.currency,
                                scales,
                                locale
                              ) ??
                              `${adjustment.credit.creditApplied} ${price.currency}`,
                          })
                        : null
                      const seats =
                        price.quantity && price.quantity.max > 1
                          ? t("pricing.seatsRange", {
                              min: price.quantity.min,
                              max: price.quantity.max,
                            })
                          : null
                      const ctaLabel =
                        typeof selectLabel === "function"
                          ? selectLabel(price, product)
                          : (selectLabel ?? t("pricing.select"))

                      return (
                        <div
                          key={price.id}
                          data-testid="pricing-price"
                          data-price-id={price.id}
                          className="grid gap-2 border-t border-border/60 pt-3 first:border-t-0 first:pt-0"
                        >
                          {discountBadgeText ? (
                            <div className="flex flex-wrap items-center gap-1.5">
                              <Badge
                                variant="secondary"
                                data-testid="pricing-discount-badge"
                              >
                                {discountBadgeText}
                              </Badge>
                            </div>
                          ) : null}
                          <div className="flex flex-wrap items-baseline gap-x-1.5 gap-y-0.5 tabular-nums">
                            {isAdjusted && adjustedAmountText ? (
                              <>
                                <s
                                  data-testid="pricing-original-amount"
                                  className="text-sm text-muted-foreground"
                                >
                                  {amountText}
                                </s>
                                <span
                                  data-testid="pricing-adjusted-amount"
                                  className="text-xl font-semibold"
                                >
                                  {adjustedAmountText}
                                </span>
                                <span className="text-xs text-muted-foreground">
                                  {adjustedCadenceText}
                                </span>
                              </>
                            ) : (
                              <>
                                <span className="text-xl font-semibold">
                                  {amountText}
                                </span>
                                <span className="text-xs text-muted-foreground">
                                  {cadenceText}
                                </span>
                              </>
                            )}
                          </div>
                          {showThenLine ? (
                            <p
                              data-testid="pricing-then-amount"
                              className="text-xs text-muted-foreground tabular-nums"
                            >
                              {t("pricing.thenPrice", {
                                amount: renewalAfterAmount,
                                cadence: cadenceText,
                              })}
                            </p>
                          ) : null}
                          {creditIndicatorText ? (
                            <p
                              data-testid="pricing-credit-indicator"
                              className="text-xs font-medium text-muted-foreground tabular-nums"
                            >
                              {creditIndicatorText}
                            </p>
                          ) : null}
                          {seats ? (
                            <p className="text-xs text-muted-foreground tabular-nums">
                              {seats}
                            </p>
                          ) : null}
                          {onSelectPrice ? (
                            <Button
                              type="button"
                              variant={highlighted ? "default" : "outline"}
                              size="sm"
                              onClick={() => onSelectPrice(price, product)}
                            >
                              {ctaLabel}
                            </Button>
                          ) : null}
                        </div>
                      )
                    })}
                  </div>
                </CardContent>
              </Card>
            )
          })}
        </div>
      </div>
    )
  }

  return (
    <div
      className={cn(scope.className, RESET, "grid gap-4", className)}
      data-orck-theme={scope["data-orck-theme"]}
      style={scope.style}
      data-testid="pricing-table"
    >
      {body}
      {pricing !== null && error ? (
        <ErrorState error={error} onRetry={refetch} />
      ) : null}
    </div>
  )
}
