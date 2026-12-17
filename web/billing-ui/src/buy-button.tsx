// BuyButton prepares a checkout for the signed-in customer. It pays on the
// host page or in the checkout's pay URL on a registered merchant origin.
import * as React from "react"
import { cn } from "cn"

import { formatMoney } from "#orck/account/format"
import type { BillingAppearance } from "#orck/appearance"
import { isBillingError, localError, toBillingError } from "#orck/client/errors"
import type {
  Attribution,
  CheckoutSession,
  CreditBalance,
  CustomerDiscount,
  FixedPrice,
} from "#orck/client/types"
import { Button } from "#orck/components/ui/button"
import { useMessages } from "#orck/i18n/context"
import {
  computePriceAdjustment,
  formatPercentBps,
} from "#orck/lib/price-adjustments"
import { priceLabel } from "#orck/lib/price-label"
import {
  useCurrencyScales,
  useOptionalCurrencyMinorScales,
} from "#orck/react/config"
import { useOptionalBuyerPricingContext } from "#orck/react/hooks"

const loadModal = () => import("#orck/modal")
const CheckoutModal = React.lazy(() =>
  loadModal().then((m) => ({ default: m.CheckoutModal }))
)
// Offers show the price before credit: only checkout knows which balances a
// product and checkout origin may draw, so it prices credit. No account read.
const NO_CREDIT: readonly CreditBalance[] = []
const EmbeddedModal = React.lazy(() =>
  loadModal().then((m) => ({ default: m.EmbeddedModal }))
)
import { useBillingContext } from "#orck/react/context"
import { useScopeProps } from "#orck/scope-props"
import { useUiSettings } from "#orck/scope-context"

export interface BuyButtonProps {
  /**
   * The price to buy, from a product the host's server put in its page (the
   * Go Client's ListProducts, its prices as a buyer sees them:
   * `billing.BuyerPrices`). The browser never reads the catalog.
   */
  price: FixedPrice
  /** The button's text; by default the price's amount and terms. */
  label?: string
  /**
   * A customer-chosen deposit, as a major-unit decimal string, for a
   * price with `customer_amount`; checkout charges exactly this.
   */
  amount?: string
  /** Where a redirect PSP (Stripe's hosted page) returns the buyer: one of the app's return origins. */
  returnUrl?: string
  /** Where the host's page says the customer came from (utm_*, referrer). */
  attribution?: Attribution
  /**
   * The checkout completed. The host's own access gate decides entitlement.
   */
  onPaid: (session: CheckoutSession) => void
  /**
   * Buying needs a signed-in customer: called instead of paying when
   * `signedIn` is false or OpenRails answers 401.
   */
  onSignInRequired: () => void
  /** false when the host knows the visitor is signed out. */
  signedIn?: boolean
  /** Optional pre-loaded attached customer discounts (overrides `/me/discounts`). */
  customerDiscounts?: readonly CustomerDiscount[]
  appearance?: BillingAppearance
  className?: string
}

// Where checkout is paid on the host page or at the checkout origin.
type Paying =
  | { kind: "inline"; sessionId: string; session?: CheckoutSession }
  | { kind: "embedded"; sessionId: string; url: string }

// A page on an origin the merchant registered to frame its pay URLs pays
// there; any other pays on the page.
const framesCheckout = (origins: string[]) =>
  typeof window !== "undefined" && origins.includes(window.location.origin)

/** One price's button and its checkout. Requires `BillingProvider`. */
export function BuyButton({
  price,
  label,
  amount,
  returnUrl,
  attribution,
  onPaid,
  onSignInRequired,
  signedIn,
  customerDiscounts,
  appearance,
  className,
}: BuyButtonProps) {
  const m = useMessages()
  const { locale } = useUiSettings()
  const scales = useCurrencyScales()
  const minorScales = useOptionalCurrencyMinorScales()
  const buyerPricing = useOptionalBuyerPricingContext({
    signedIn,
    discountsOverride: customerDiscounts,
    creditBalancesOverride: NO_CREDIT,
  })
  const scope = useScopeProps(appearance)
  const { client, customerConfig } = useBillingContext()
  const [paying, setPaying] = React.useState<Paying>()
  const [starting, setStarting] = React.useState(false)
  const [failure, setFailure] = React.useState<string>()
  const paid = (session: CheckoutSession) => {
    if (session.status !== "complete") return
    setPaying(undefined)
    onPaid(session)
  }

  const isRecurring = Boolean(
    price.fixed.billing_interval_hours || price.fixed.billing_interval_months
  )
  const isMonthly =
    price.fixed.billing_interval_months === 1 ||
    price.fixed.billing_interval_hours === 720
  const isAnnual =
    price.fixed.billing_interval_months === 12 ||
    price.fixed.billing_interval_hours === 8760
  const effectiveAmount = amount ?? price.fixed.unit_amount
  const adjustment = React.useMemo(
    () =>
      computePriceAdjustment(
        {
          productId: price.product_id,
          priceId: price.id,
          amount: effectiveAmount,
          currency: price.currency,
          recurring: isRecurring,
          providerOwned: Boolean(price.provider),
        },
        {
          discounts: buyerPricing.discounts,
          scales,
          minorScales,
        }
      ),
    [
      price.product_id,
      price.id,
      effectiveAmount,
      price.currency,
      isRecurring,
      price.provider,
      buyerPricing.discounts,
      scales,
      minorScales,
    ]
  )

  const defaultLabel = React.useMemo(() => {
    const regular = priceLabel(price, scales, m, locale)
    if (!adjustment.isAdjusted) return regular
    const adjustedText =
      formatMoney(adjustment.finalAmount, price.currency, scales, locale) ??
      `${adjustment.finalAmount} ${price.currency}`
    const originalText =
      formatMoney(adjustment.originalAmount, price.currency, scales, locale) ??
      `${adjustment.originalAmount} ${price.currency}`
    if (adjustment.isFreeFirstCycle) {
      return isMonthly
        ? m.t("pricing.freeFirstMonth", { next: regular })
        : m.t("pricing.freeFirstCycle", { next: regular })
    }
    const isFinite =
      adjustment.discount != null &&
      adjustment.discount.discount.duration !== "forever"
    if (isRecurring && isFinite) {
      const period =
        adjustment.discount!.discount.duration === "repeating" &&
        (adjustment.discount!.discount.duration_cycles ?? 0) > 1
          ? m.t("pricing.forCycles", {
              count: adjustment.discount!.discount.duration_cycles!,
            })
          : isMonthly
            ? m.t("pricing.firstMonth")
            : isAnnual
              ? m.t("pricing.firstYear")
              : m.t("pricing.firstPeriod")
      return m.t("pricing.priceFirstPeriod", {
        amount: adjustedText,
        period,
        next: regular,
      })
    }
    return m.t("pricing.priceWas", {
      amount: adjustedText,
      original: originalText,
    })
  }, [adjustment, isAnnual, isMonthly, isRecurring, locale, m, price, scales])

  const offerBadgeText = React.useMemo(() => {
    const d = adjustment.discount?.discount
    if (!d || !adjustment.isAdjusted) return null
    if (d.kind === "percent" && d.percent_bps) {
      return m.t("discount.percentOff", {
        percent: formatPercentBps(d.percent_bps),
      })
    }
    if (d.kind === "fixed" && d.amount) {
      const formatted =
        formatMoney(d.amount, d.currency ?? price.currency, scales, locale) ??
        `${d.amount} ${d.currency ?? price.currency}`
      return m.t("discount.amountOff", { amount: formatted })
    }
    return null
  }, [adjustment, locale, m, price.currency, scales])


  const buy = async () => {
    if (signedIn === false) return onSignInRequired()
    setFailure(undefined)
    setStarting(true)
    void loadModal()
    try {
      const { merchant } = await customerConfig.get()
      const embedded = framesCheckout(merchant.embed_origins)
      // No key: OpenRails answers the customer's open checkout of these
      // lines, so a second click, a closed dialog or a reload reopens it.
      const session: CheckoutSession = await client.createCheckoutSession({
        lines: [{ price_id: price.id, ...(amount ? { amount } : {}) }],
        ...(embedded ? { payUrl: { embedded: true } } : {}),
        ...(attribution ? { attribution } : {}),
      })
      if (session.status === "complete") return paid(session)
      if (!embedded) {
        setPaying({ kind: "inline", sessionId: session.id, session })
        return
      }
      const url = session.pay_url
      if (!url) {
        if (session.payment?.status === "processing") {
          setPaying({ kind: "inline", sessionId: session.id, session })
          return
        }
        throw localError("invalid_response", "the checkout answered no pay URL")
      }
      setPaying({ kind: "embedded", sessionId: session.id, url })
    } catch (err) {
      if (isBillingError(err) && err.status === 401) onSignInRequired()
      else setFailure(m.error(toBillingError(err)))
    } finally {
      setStarting(false)
    }
  }

  // The paid frame's signal is confirmed with OpenRails. A failed read is
  // retried for the same session until the dialog closes.
  const confirmation = React.useRef(0)
  const [confirming, setConfirming] = React.useState<"checking" | "failed">()
  const confirm = (sessionId: string) => {
    const run = ++confirmation.current
    setConfirming("checking")
    const attempt = (n: number) =>
      void client
        .getCheckoutSession(sessionId)
        .then((session) =>
          session.status === "complete" ? session : Promise.reject()
        )
        .then(
          (session) => {
            if (run !== confirmation.current) return
            setConfirming(undefined)
            paid(session)
          },
          () => {
            if (run !== confirmation.current) return
            if (n < 4)
              window.setTimeout(
                () => run === confirmation.current && attempt(n + 1),
                1000 * 2 ** n
              )
            else setConfirming("failed")
          }
        )
    attempt(0)
  }
  const close = (open: boolean) => {
    if (open) return
    confirmation.current++
    setConfirming(undefined)
    setPaying(undefined)
  }
  return (
    <span
      className={cn(scope.className, "inline-flex flex-col gap-1", className)}
      data-orck-theme={scope["data-orck-theme"]}
      // A styling root is a size container; a button sizes to its label.
      style={{ ...scope.style, containerType: "normal" }}
    >
      <Button disabled={starting} onClick={() => void buy()}>
        {label ?? defaultLabel}
      </Button>
      {offerBadgeText ? (
        <span
          data-testid="buy-button-offer"
          className="text-xs text-muted-foreground"
        >
          {offerBadgeText}
        </span>
      ) : null}
      {failure ? (
        <span role="alert" className="text-sm text-destructive">
          {failure}
        </span>
      ) : null}
      {paying ? (
        <React.Suspense fallback={null}>
          {paying.kind === "inline" ? (
            <CheckoutModal
              open
              onOpenChange={close}
              sessionId={paying.sessionId}
              session={paying.session}
              returnUrl={returnUrl}
              appearance={appearance}
              onSettled={paid}
            />
          ) : (
            <EmbeddedModal
              open
              onOpenChange={close}
              url={paying.url}
              appearance={appearance}
              onComplete={() => confirm(paying.sessionId)}
              status={
                confirming === "checking" ? (
                  <p
                    role="status"
                    className="px-6 pb-4 text-center text-sm text-muted-foreground"
                  >
                    {m.t("embeddedPayment.confirming")}
                  </p>
                ) : confirming === "failed" ? (
                  <div
                    role="alert"
                    className="grid justify-items-center gap-2 px-6 pb-4 text-center text-sm"
                  >
                    <span>{m.t("embeddedPayment.confirmFailed")}</span>
                    <Button
                      type="button"
                      variant="outline"
                      size="sm"
                      onClick={() => confirm(paying.sessionId)}
                    >
                      {m.t("common.retry")}
                    </Button>
                  </div>
                ) : null
              }
              onLoadFailure={() =>
                void client.reportPortalFailure({
                  payable_id: paying.sessionId,
                  surface: "embedded",
                  driver: "iframe",
                  reason: "iframe_load_timeout",
                })
              }
            />
          )}
        </React.Suspense>
      ) : null}
    </span>
  )
}
