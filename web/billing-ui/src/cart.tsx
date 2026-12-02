// Shows the customer's cart, priced live, removes lines and checks it out:
// one checkout made from the cart at the total shown, then paid
// here through CheckoutPayment unless the host takes the session itself. Hosts add
// and change lines with client.setCartLine.
import * as React from "react"

import {
  appearanceStyle,
  appearanceTheme,
  type BillingAppearance,
} from "./appearance"
import type { BillingClient } from "./client/client"
import type {
  Cart as CartData,
  CheckoutSession,
  InvoiceAttribution,
} from "./client/types"
import { PayButton } from "./components/pay-button"
import type { PaymentFallbacks } from "./fallbacks"
import { LoadingSkeleton } from "./components/states"
import { useMessages } from "./i18n/context"
import { formatAmount } from "./lib/money"
import { CheckoutPayment } from "./invoice-payment"
import { useCurrencyScales } from "./react/config"
import { useBillingContext } from "./react/context"
import { cn } from "cn"
import { useBillingStyles } from "./styles"

export interface CartProps {
  /** The client to read and buy through; default: the provider's. */
  client?: BillingClient
  /**
   * The session made from the cart. Otherwise Cart shows its payment form.
   */
  onCheckout?: (session: CheckoutSession) => void
  /** The checkout completed or its payment is processing. */
  onSettled?: (session: CheckoutSession) => void
  /** Payment providers kept back until others fail on the checkout. */
  fallbacks?: PaymentFallbacks
  /** Where the host's page says the customer came from (utm_*, referrer). */
  attribution?: InvoiceAttribution
  appearance?: BillingAppearance
  className?: string
}

/** The customer's cart. Requires `BillingProvider`. */
export function Cart({
  client: given,
  onCheckout,
  onSettled,
  fallbacks,
  attribution,
  appearance,
  className,
}: CartProps) {
  useBillingStyles()
  const m = useMessages()
  const context = useBillingContext()
  const client = given ?? context.client
  const scales = useCurrencyScales()
  const [cart, setCart] = React.useState<CartData>()
  const [session, setSession] = React.useState<CheckoutSession>()
  const [error, setError] = React.useState<string>()
  const [busy, setBusy] = React.useState(false)
  // A retry for the same cart creates one checkout.
  const [key, setKey] = React.useState(() => crypto.randomUUID())

  React.useEffect(() => {
    const abort = new AbortController()
    client.getCart(abort.signal).then(setCart, (cause: unknown) => {
      if (!abort.signal.aborted) setError(m.error(cause))
    })
    return () => abort.abort()
  }, [client, m])

  const act = async (work: () => Promise<void>) => {
    if (busy) return
    setBusy(true)
    setError(undefined)
    try {
      await work()
    } catch (cause) {
      setError(m.error(cause))
    } finally {
      setBusy(false)
    }
  }

  if (session && !onCheckout)
    return (
      <CheckoutPayment
        sessionId={session.id}
        session={session}
        client={client}
        onSettled={onSettled}
        fallbacks={fallbacks}
        appearance={appearance}
        className={className}
      />
    )
  if (!cart)
    return error ? (
      <p role="alert" className="text-sm text-destructive">
        {error}
      </p>
    ) : (
      <LoadingSkeleton />
    )

  const decimals = scales[cart.currency.toUpperCase()] ?? 2
  const money = (amount: string) =>
    formatAmount(amount, cart.currency, decimals)
  const buyable =
    cart.lines.length > 0 && cart.lines.every((line) => !line.refusal)

  const remove = (priceId: string) =>
    act(async () => {
      setCart(await client.setCartLine(priceId, { quantity: 0 }))
      setKey(crypto.randomUUID())
    })

  const purchase = () =>
    act(async () => {
      const result = await client.createCheckoutSession({
        cart: true,
        expectedTotal: cart.total,
        ...(attribution ? { attribution } : {}),
        idempotencyKey: key,
      })
      setSession(result)
      onCheckout?.(result)
    })

  return (
    <div
      className={cn("orck grid gap-5", className)}
      data-orck-theme={appearanceTheme(appearance)}
      style={appearanceStyle(appearance)}
    >
      {cart.lines.length === 0 ? (
        <p role="status" className="text-sm text-muted-foreground">
          Your cart is empty.
        </p>
      ) : (
        <div className="grid">
          {cart.lines.map((line) => (
            <div
              key={line.price_id}
              className="grid gap-1 border-b border-border py-2 text-[13.5px]"
            >
              <div className="flex items-start justify-between gap-4">
                <span>{line.description || line.price_id}</span>
                <span className="whitespace-nowrap tabular-nums">
                  {money(line.amount)}
                </span>
              </div>
              <div className="flex items-center gap-2">
                {line.quantity != null && line.quantity > 1 ? (
                  <span className="text-[13px] text-muted-foreground">
                    Quantity {line.quantity}
                  </span>
                ) : null}
                <button
                  type="button"
                  className="text-[13px] text-muted-foreground underline"
                  disabled={busy}
                  onClick={() => void remove(line.price_id)}
                >
                  Remove
                </button>
              </div>
              {line.refusal ? (
                <p className="text-[13px] text-destructive">
                  {line.refusal.message}
                </p>
              ) : null}
            </div>
          ))}
          <div className="flex items-start justify-between gap-4 pt-3 text-[13.5px] font-semibold">
            <span>Total</span>
            <span className="whitespace-nowrap tabular-nums">
              {money(cart.total)}
            </span>
          </div>
        </div>
      )}
      {cart.lines.length > 0 ? (
        <form
          className="grid gap-2"
          onSubmit={(event) => {
            event.preventDefault()
            void purchase()
          }}
        >
          <PayButton label="Check out" processing={busy} disabled={!buyable} />
          <button
            type="button"
            className="text-[13px] text-muted-foreground underline"
            disabled={busy}
            onClick={() =>
              void act(async () => {
                await client.clearCart()
                setCart(await client.getCart())
              })
            }
          >
            Empty cart
          </button>
        </form>
      ) : null}
      {error ? (
        <p role="alert" className="text-sm text-destructive">
          {error}
        </p>
      ) : null}
    </div>
  )
}
