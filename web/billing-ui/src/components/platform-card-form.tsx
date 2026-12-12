import * as React from "react"
import { useMessages } from "../i18n/context"
import { CardBillingFields } from "./billing-fields"
import { CardFields } from "./card-fields"
import { PayButton, TrustLine } from "./pay-button"
import {
  billingSchema,
  emptyNMIBilling,
  initialCountry,
  type BillingFields,
} from "../lib/billing"
import { useBillingFields } from "../react/config"
import type { TokenizedCardData } from "../tokenized-card-form"

// Distinguish client-side card field validation errors from vault transport /
// authentication failures so invalid user typos do not fire portal alerts.
function isBasisTheoryValidationError(cause: unknown): boolean {
  if (!cause || typeof cause !== "object") return false
  const err = cause as {
    name?: unknown
    type?: unknown
    code?: unknown
    status?: unknown
    data?: { errors?: unknown }
    details?: unknown
  }
  const code = typeof err.code === "string" ? err.code.toLowerCase() : ""
  if (
    err.name === "BasisTheoryValidationError" ||
    err.type === "validation_error" ||
    err.type === "validation" ||
    code === "validation_error" ||
    code === "invalid_token_data"
  )
    return true
  if (
    err.status === 400 &&
    (err.data?.errors !== undefined || Array.isArray(err.details))
  )
    return true
  return false
}

// Only the vendor's iframe handles PAN/CVC. An unconfirmed payment retains
// exactly the same token and billing details so Retry replays its request.
export function PlatformCardForm({
  publicKey,
  submitLabel,
  disabled,
  onTokenized,
  onFailure,
  purpose = "payment",
  defaultCountry,
  billingFields,
}: {
  purpose?: "payment" | "setup"
  defaultCountry?: string
  billingFields?: BillingFields
  publicKey: string
  submitLabel: string
  disabled: boolean
  onTokenized: (card: TokenizedCardData) => Promise<boolean>
  onFailure?: (reason: "elements_mount_failed" | "tokenization_failed") => void
}) {
  const m = useMessages()
  const fields = useBillingFields(billingFields)
  const schema = React.useMemo(() => billingSchema(fields, m), [fields, m])
  const uid = React.useId().replace(/[^a-zA-Z0-9-]/g, "")
  const ids = React.useMemo(
    () => ({
      number: `bt-${uid}-number`,
      expiry: `bt-${uid}-expiry`,
      cvv: `bt-${uid}-cvv`,
    }),
    [uid]
  )
  const [billing, setBilling] = React.useState(() => ({
    ...emptyNMIBilling,
    country: initialCountry(defaultCountry),
  }))
  const [ready, setReady] = React.useState(false)
  const [busy, setBusy] = React.useState(false)
  const [submitted, setSubmitted] = React.useState(false)
  const [retry, setRetry] = React.useState(false)
  const [error, setError] = React.useState<string>()
  const pending = React.useRef<TokenizedCardData>(undefined)
  const tokenize = React.useRef<() => Promise<string>>(undefined)
  const submitting = React.useRef(false)
  const authorization = React.useRef({ generation: 0, disabled })
  const mRef = React.useRef(m)
  const failureRef = React.useRef(onFailure)
  React.useEffect(() => {
    mRef.current = m
    failureRef.current = onFailure
  })
  React.useLayoutEffect(() => {
    authorization.current = {
      generation: authorization.current.generation + 1,
      disabled,
    }
  }, [publicKey, disabled])
  React.useEffect(() => {
    let active = true
    let instance: { destroy: () => Promise<void> | void } | undefined
    void import("@basis-theory/web-elements").then(
      ({ default: BasisTheory }) => {
        if (!active) return
        const bt = BasisTheory(publicKey)
        instance = bt
        const number = bt.createElement("cardNumber")
        const expiry = bt.createElement("expiry")
        const cvv = bt.createElement("cvv")
        return Promise.all([
          number.mount(`#${ids.number}`),
          expiry.mount(`#${ids.expiry}`),
          cvv.mount(`#${ids.cvv}`),
        ]).then(() => {
          if (!active) return
          tokenize.current = async () =>
            (
              await bt.tokenIntents.create({
                type: "card",
                data: {
                  number,
                  expiration_month: expiry,
                  expiration_year: expiry,
                  cvc: cvv,
                },
              })
            ).id
          setReady(true)
        })
      }
    ).catch(() => {
      if (active) {
        setError(mRef.current.t("cardForm.platformLoadError"))
        failureRef.current?.("elements_mount_failed")
      }
    })
    return () => {
      active = false
      authorization.current.generation++
      tokenize.current = undefined
      void instance?.destroy()
    }
  }, [publicKey, ids])
  const retryLabel =
    purpose === "setup"
      ? m.t("cardForm.retrySavingCard")
      : m.t("cardForm.retryPayment")
  const unconfirmedMessage =
    purpose === "setup"
      ? m.t("cardForm.platformSaveUnconfirmed")
      : m.t("cardForm.platformPaymentUnconfirmed")
  const submit = async (event: React.FormEvent) => {
    event.preventDefault()
    if (disabled || submitting.current || submitted || !tokenize.current) return
    const parsed = schema.safeParse(billing)
    if (!parsed.success) {
      setError(
        parsed.error.issues[0]?.message ?? m.t("cardForm.checkBillingDetails")
      )
      return
    }
    submitting.current = true
    setBusy(true)
    setError(undefined)
    const generation = authorization.current.generation
    try {
      const card = pending.current ?? {
        payment_token: await tokenize.current(),
        ...parsed.data,
      }
      if (
        authorization.current.generation !== generation ||
        authorization.current.disabled
      )
        return
      pending.current = card
      const accepted = await onTokenized(card)
      if (accepted) setSubmitted(true)
      else pending.current = undefined
      setRetry(false)
    } catch (cause) {
      const sent = !!pending.current
      if (!sent && !isBasisTheoryValidationError(cause)) {
        failureRef.current?.("tokenization_failed")
      }
      setRetry(sent)
      setError(sent ? unconfirmedMessage : m.t("cardForm.checkCardDetails"))
    } finally {
      submitting.current = false
      setBusy(false)
    }
  }
  return (
    <form
      aria-label={
        purpose === "setup"
          ? m.t("cardForm.platformSetupAriaLabel")
          : m.t("cardForm.platformPaymentAriaLabel")
      }
      className="grid gap-4"
      onSubmit={(event) => void submit(event)}
    >
      <CardBillingFields
        idPrefix={`bt-${uid}`}
        value={billing}
        onChange={setBilling}
        fields={fields}
        disabled={disabled || busy || retry || submitted}
      >
        <CardFields ids={ids} preview={false} />
      </CardBillingFields>
      {error ? (
        <p role="alert" className="text-sm text-destructive">
          {error}
        </p>
      ) : null}
      <PayButton
        label={retry ? retryLabel : submitLabel}
        processing={busy}
        disabled={disabled || submitted || !ready || !schema.safeParse(billing).success}
      />
      <TrustLine />
    </form>
  )
}
