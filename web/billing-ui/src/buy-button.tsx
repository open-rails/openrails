// BuyButton prepares a checkout for the signed-in customer. It pays on the
// host page or in the checkout's pay URL on a registered merchant origin.
import * as React from "react"
import { cn } from "cn"

import type { BillingAppearance } from "#orck/appearance"
import { isBillingError, localError, toBillingError } from "#orck/client/errors"
import type {
  CheckoutSession,
  FixedPrice,
  Attribution,
} from "#orck/client/types"
import { Button } from "#orck/components/ui/button"
import { useMessages } from "#orck/i18n/context"
import { priceLabel } from "#orck/lib/price-label"
import { useCurrencyScales } from "#orck/react/config"

const loadModal = () => import("#orck/modal")
const CheckoutModal = React.lazy(() =>
  loadModal().then((m) => ({ default: m.CheckoutModal }))
)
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
  appearance,
  className,
}: BuyButtonProps) {
  const m = useMessages()
  const { locale } = useUiSettings()
  const scales = useCurrencyScales()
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
      if (!url)
        throw localError("invalid_response", "the checkout answered no pay URL")
      setPaying({ kind: "embedded", sessionId: session.id, url })
    } catch (err) {
      if (isBillingError(err) && err.status === 401) onSignInRequired()
      else setFailure(m.error(toBillingError(err)))
    } finally {
      setStarting(false)
    }
  }

  const close = (open: boolean) => !open && setPaying(undefined)
  return (
    <span
      className={cn(scope.className, "inline-flex flex-col gap-1", className)}
      data-orck-theme={scope["data-orck-theme"]}
      // A styling root is a size container; a button sizes to its label.
      style={{ ...scope.style, containerType: "normal" }}
    >
      <Button disabled={starting} onClick={() => void buy()}>
        {label ?? priceLabel(price, scales, m, locale)}
      </Button>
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
              // Confirm checkout completion with OpenRails.
              onComplete={() =>
                void client
                  .getCheckoutSession(paying.sessionId)
                  .then(paid, () => undefined)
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
