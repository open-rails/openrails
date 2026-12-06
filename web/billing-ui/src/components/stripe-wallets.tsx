// Apple Pay and Google Pay through Stripe's Express Checkout Element: the
// wallet makes a payment method (`pm_`) the invoice charges as it does a new
// card's. Stripe shows a wallet only on a registered payment-method domain,
// in a browser that supports it, with a card in the wallet.
import * as React from "react"
import type {
  StripeExpressCheckoutElementConfirmEvent,
  StripeExpressCheckoutElementReadyEvent,
} from "@stripe/stripe-js"

import { loadStripeFor } from "#orck/lib/stripe"
import { stripeAppearance } from "#orck/lib/stripe-appearance"
import type { StripeFailureReason } from "./stripe-card"

function isStripeValidationError(error: { type?: string } | undefined): boolean {
  return error?.type === "validation_error" || error?.type === "card_error"
}

export interface StripeWalletsProps {
  publishableKey: string
  /** The total in the currency's minor units (Stripe's `amount`). */
  amount: number
  currency: string
  /** Pays with the wallet's payment method; false when the payment failed. */
  onPaymentMethod: (paymentMethod: string) => Promise<boolean>
  /** Whether a wallet button shows. */
  onAvailable?: (available: boolean) => void
  onFailure?: (reason: StripeFailureReason) => void
}

export function StripeWallets({
  publishableKey,
  amount,
  currency,
  onPaymentMethod,
  onAvailable,
  onFailure,
}: StripeWalletsProps) {
  const host = React.useRef<HTMLDivElement>(null)
  const pay = React.useRef(onPaymentMethod)
  const available = React.useRef(onAvailable)
  const failureRef = React.useRef(onFailure)
  React.useEffect(() => {
    pay.current = onPaymentMethod
    available.current = onAvailable
    failureRef.current = onFailure
  })
  const [shown, setShown] = React.useState(false)

  React.useEffect(() => {
    if (!host.current) return
    let canceled = false
    let unmount: (() => void) | undefined
    const show = (value: boolean) => {
      if (canceled) return
      setShown(value)
      available.current?.(value)
    }
    void loadStripeFor(publishableKey).then(
      (stripe) => {
        if (canceled || !host.current) return
        try {
          const elements = stripe.elements({
            mode: "payment",
            amount,
            currency: currency.toLowerCase(),
            paymentMethodCreation: "manual",
            paymentMethodTypes: ["card"],
            appearance: stripeAppearance(host.current),
          })
          const element = elements.create("expressCheckout", {
            paymentMethods: {
              applePay: "auto",
              googlePay: "auto",
              link: "never",
              paypal: "never",
              amazonPay: "never",
              klarna: "never",
            },
          })
          element.on("ready", (event: StripeExpressCheckoutElementReadyEvent) => {
            const methods = event.availablePaymentMethods
            show(!!methods && (methods.applePay || methods.googlePay))
          })
          element.on("loaderror", () => {
            if (!canceled) {
              show(false)
              failureRef.current?.("elements_mount_failed")
            }
          })
          element.on(
            "confirm",
            (event: StripeExpressCheckoutElementConfirmEvent) => {
              void (async () => {
                try {
                  const submitted = await elements.submit()
                  if (submitted.error) {
                    if (!isStripeValidationError(submitted.error)) {
                      failureRef.current?.("tokenization_failed")
                    }
                    event.paymentFailed({ reason: "fail" })
                    return
                  }
                  const created = await stripe.createPaymentMethod({ elements })
                  if (created.error || !created.paymentMethod?.id) {
                    if (!isStripeValidationError(created.error)) {
                      failureRef.current?.("tokenization_failed")
                    }
                    event.paymentFailed({ reason: "fail" })
                    return
                  }
                  if (!(await pay.current(created.paymentMethod.id)))
                    event.paymentFailed({ reason: "fail" })
                } catch {
                  failureRef.current?.("tokenization_failed")
                  event.paymentFailed({ reason: "fail" })
                }
              })()
            }
          )
          element.mount(host.current)
          unmount = () => element.destroy()
        } catch {
          if (!canceled) {
            show(false)
            failureRef.current?.("elements_mount_failed")
          }
        }
      },
      () => {
        show(false)
        if (!canceled) failureRef.current?.("elements_script_failed")
      }
    )
    return () => {
      canceled = true
      unmount?.()
    }
  }, [publishableKey, amount, currency])

  return (
    <div
      ref={host}
      data-testid="stripe-wallets"
      style={{ visibility: shown ? "visible" : "hidden" }}
    />
  )
}
