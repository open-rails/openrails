// Stripe Payment Element that saves a card in one call: Stripe's frames make
// a payment method, and OpenRails saves it to the customer
// (POST /v1/me/payment-methods). A bank that asks for 3-D Secure is answered
// in the page (handleNextAction), then the save is confirmed.
import * as React from "react"
import type {
  Stripe,
  StripeElements,
  StripePaymentElementChangeEvent,
} from "@stripe/stripe-js"

import type { BillingClient } from "#orck/client/client"
import { loadStripeFor } from "#orck/lib/stripe"
import { stripeAppearance } from "#orck/lib/stripe-appearance"
import type { PspConfig } from "#orck/psp"

export interface StripeCardHandle {
  /** Saves the entered card and returns its payment method id. */
  save(): Promise<string>
  /**
   * The entered card as Stripe's single-use payment method (`pm_`), for an
   * invoice to charge and save in one call.
   */
  tokenize(): Promise<string>
  /** Answers the bank's authentication of a payment or a card save. */
  handleNextAction(clientSecret: string): Promise<void>
}

export type StripeFailureReason =
  | "elements_script_failed"
  | "elements_mount_failed"
  | "tokenization_failed"

function isStripeValidationError(error: { type?: string } | undefined): boolean {
  return error?.type === "validation_error" || error?.type === "card_error"
}

export const StripeCardEntry = React.forwardRef<
  StripeCardHandle,
  {
    psp: PspConfig
    client: BillingClient
    defaultCountry?: string
    /** Completeness of the entered card, from the element's change events. */
    onCompleteChange?: (complete: boolean) => void
    onFailure?: (reason: StripeFailureReason) => void
    unavailableMessage: string
    verificationPendingMessage: string
  }
>(function StripeCardEntry(
  {
    psp,
    client,
    defaultCountry,
    onCompleteChange,
    onFailure,
    unavailableMessage,
    verificationPendingMessage,
  },
  ref
) {
  const [error, setError] = React.useState<string>()
  const host = React.useRef<HTMLDivElement>(null)
  const mounted = React.useRef<{ stripe: Stripe; elements: StripeElements }>(
    null
  )
  const completeRef = React.useRef(onCompleteChange)
  const failureRef = React.useRef(onFailure)
  React.useEffect(() => {
    completeRef.current = onCompleteChange
    failureRef.current = onFailure
  })

  const publishable = psp.config?.publishable_key
  React.useEffect(() => {
    if (!publishable || !host.current) return
    let canceled = false
    let unmount: (() => void) | undefined
    void loadStripeFor(publishable).then(
      (stripe) => {
        if (canceled || !host.current) return
        try {
          const elements = stripe.elements({
            mode: "setup",
            paymentMethodTypes: ["card"],
            paymentMethodCreation: "manual",
            appearance: stripeAppearance(host.current),
          })
          // Cards only: the panel saves a card, so no Link bank or wallets.
          const element = elements.create("payment", {
            wallets: { link: "never", applePay: "never", googlePay: "never" },
            ...(defaultCountry
              ? {
                  defaultValues: {
                    billingDetails: { address: { country: defaultCountry } },
                  },
                }
              : {}),
          })
          element.on("change", (event: StripePaymentElementChangeEvent) => {
            completeRef.current?.(event.complete)
          })
          element.on("loaderror", () => {
            if (!canceled) {
              setError(unavailableMessage)
              failureRef.current?.("elements_mount_failed")
            }
          })
          element.mount(host.current)
          mounted.current = { stripe, elements }
          unmount = () => element.destroy()
        } catch (cause: unknown) {
          if (!canceled) {
            setError(cause instanceof Error ? cause.message : unavailableMessage)
            failureRef.current?.("elements_mount_failed")
          }
        }
      },
      (cause: unknown) => {
        if (!canceled) {
          setError(cause instanceof Error ? cause.message : unavailableMessage)
          failureRef.current?.("elements_script_failed")
        }
      }
    )
    return () => {
      canceled = true
      mounted.current = null
      unmount?.()
    }
  }, [publishable, defaultCountry, unavailableMessage])

  React.useImperativeHandle(ref, () => {
    const tokenize = async () => {
      const current = mounted.current
      if (!current) throw new Error(unavailableMessage)
      setError(undefined)
      const validation = await current.elements.submit()
      if (validation.error) {
        if (!isStripeValidationError(validation.error)) {
          failureRef.current?.("tokenization_failed")
        }
        throw new Error(validation.error.message ?? unavailableMessage)
      }
      let created
      try {
        created = await current.stripe.createPaymentMethod({
          elements: current.elements,
        })
      } catch (cause) {
        failureRef.current?.("tokenization_failed")
        throw cause
      }
      if (created.error || !created.paymentMethod) {
        if (!isStripeValidationError(created.error)) {
          failureRef.current?.("tokenization_failed")
        }
        throw new Error(created.error?.message ?? unavailableMessage)
      }
      return created.paymentMethod.id
    }
    const handleNextAction = async (clientSecret: string) => {
      const current = mounted.current
      if (!current) throw new Error(unavailableMessage)
      const answered = await current.stripe.handleNextAction({ clientSecret })
      if (answered.error)
        throw new Error(answered.error.message ?? unavailableMessage)
    }
    return {
      tokenize,
      handleNextAction,
      async save() {
        let method = await client.addPaymentMethod({
          psp_id: psp.psp_id,
          token: await tokenize(),
        })
        const secret = method.next_action?.payload?.client_secret
        if (method.status === "requires_action" && secret) {
          await handleNextAction(secret)
          method = await client.confirmPaymentMethod(method.id)
        }
        if (method.status === "requires_action")
          throw new Error(verificationPendingMessage)
        return method.id
      },
    }
  }, [client, psp.psp_id, unavailableMessage, verificationPendingMessage])

  return (
    <div className="grid gap-2">
      <div ref={host} data-testid="stripe-card-entry" />
      {error ? (
        <p role="alert" className="text-[13px] text-destructive">
          {error}
        </p>
      ) : null}
    </div>
  )
})
