import * as React from "react"

import type { BillingAppearance } from "./appearance"
import { isBillingError } from "./client/errors"
import { CardBillingFields } from "./components/billing-fields"
import { PlatformCardForm } from "./components/platform-card-form"
import { NativeCardFields } from "./components/card-fields"
import { PayButton, TrustLine } from "./components/pay-button"
import {
  StripeCardEntry,
  type StripeCardHandle,
} from "./components/stripe-card"
import { useMessages } from "./i18n/context"
import {
  billingDetailsOf,
  billingSchema,
  emptyNMIBilling,
  initialCountry,
} from "./lib/billing"
import { useCardEntry } from "./lib/card-entry"
import { usePortalFailureReporter } from "./lib/portal-failures"
import { cardSetupDriver, type PspConfig } from "./psp"
import { useBillingFields } from "./react/config"
import { useBillingContext } from "./react/context"
import {
  TokenizedCardForm,
  type TokenizedCardData,
} from "./tokenized-card-form"
import { cn } from "cn"
import { useScopeProps } from "./scope-props"

export interface SavePaymentMethodProps {
  /** The PSP to save the card with, from OpenRails's payment config. */
  psp: PspConfig
  onSaved: (paymentMethodId: string) => void
  /**
   * Opt in to rendering raw-PAN card fields for a PSP whose `card_entry` is
   * `server` (PCI SAQ D / SAQ A-EP). Default `false` (SAQ A safe: tokenized
   * and hosted flows only).
   */
  serverCardEntry?: boolean
  /** Billing country to preselect; default: the browser locale's region. */
  defaultCountry?: string
  submitLabel?: string
  appearance?: BillingAppearance
  className?: string
}

/**
 * Saves a card to the customer's account with any PSP OpenRails serves, in
 * the page. The PSP's configuration picks the flow: card data enters the
 * provider's own frames by default (SAQ A safe). A PSP whose `card_entry` is
 * `server` (raw PAN posted to OpenRails) is refused unless the host explicitly
 * opts in with `serverCardEntry={true}`. Requires `BillingProvider`.
 */
export function SavePaymentMethod(props: SavePaymentMethodProps) {
  const { t } = useMessages()
  // Without its own appearance the form takes the provider's, like the
  // panel around it.
  const scope = useScopeProps(props.appearance)
  const driver = cardSetupDriver(props.psp)
  if (!driver || (driver === "card" && props.serverCardEntry !== true))
    return (
      <p role="alert" className="text-sm text-destructive">
        {t("paymentMethods.unavailable")}
      </p>
    )
  return (
    <div
      className={cn(scope.className, "grid gap-4", props.className)}
      data-orck-theme={scope["data-orck-theme"]}
      style={scope.style}
    >
      <p className="text-sm text-muted-foreground">
        {t("paymentMethods.saveNotice")}
      </p>
      {driver === "platform" ? (
        <PlatformSetup {...props} />
      ) : driver === "collect_js" ? (
        <TokenizedSetup {...props} />
      ) : driver === "card" ? (
        <NativeCardSetup {...props} />
      ) : (
        <ElementsSetup {...props} />
      )}
    </div>
  )
}

// Provider SDK errors carry customer-facing text ("Your card was declined.").
const describe = (m: ReturnType<typeof useMessages>, cause: unknown) =>
  !isBillingError(cause) && cause instanceof Error && cause.message
    ? cause.message
    : m.error(cause)

function TokenizedSetup({
  psp,
  onSaved,
  submitLabel,
  appearance,
  defaultCountry,
}: SavePaymentMethodProps) {
  const m = useMessages()
  const { client, notify } = useBillingContext()
  const reportFailure = usePortalFailureReporter(client, {
    surface: "direct",
    pspId: psp.psp_id,
  })
  const [formKey, setFormKey] = React.useState(0)
  const [error, setError] = React.useState<string>()
  const save = async (card: TokenizedCardData) => {
    setError(undefined)
    let method
    try {
      method = await client.addPaymentMethod({
        psp_id: psp.psp_id,
        token: card.payment_token,
        billing_details: billingDetailsOf(card),
      })
    } catch (cause) {
      setError(describe(m, cause))
      setFormKey((key) => key + 1)
      return
    }
    notify({ type: "payment_method.added", paymentMethodId: method.id })
    onSaved(method.id)
  }
  return (
    <>
      {error ? (
        <p role="alert" className="text-sm text-destructive">
          {error}
        </p>
      ) : null}
      <TokenizedCardForm
        key={formKey}
        tokenizationKey={psp.config!.tokenization_key!}
        tokenizationURL={psp.config!.tokenization_url!}
        onTokenized={save}
        defaultCountry={defaultCountry}
        submitLabel={submitLabel ?? m.t("paymentMethods.save")}
        onFailure={(reason) => reportFailure("collect_js", reason)}
        appearance={appearance}
      />
    </>
  )
}

function NativeCardSetup({
  psp,
  onSaved,
  submitLabel,
  defaultCountry,
}: SavePaymentMethodProps) {
  const m = useMessages()
  const { client, notify } = useBillingContext()
  const uid = React.useId().replace(/[^a-zA-Z0-9-]/g, "")
  const ids = React.useMemo(
    () => ({
      number: `orck-save-${uid}-number`,
      expiry: `orck-save-${uid}-expiry`,
      cvv: `orck-save-${uid}-cvv`,
    }),
    [uid]
  )
  const card = useCardEntry()
  const fields = useBillingFields()
  const schema = React.useMemo(() => billingSchema(fields, m), [fields, m])
  const [billing, setBilling] = React.useState(() => ({
    ...emptyNMIBilling,
    country: initialCountry(defaultCountry),
  }))
  const [busy, setBusy] = React.useState(false)
  const [error, setError] = React.useState<string>()

  const submit = async (event: React.FormEvent) => {
    event.preventDefault()
    if (busy) return
    const parsed = schema.safeParse(billing)
    if (!parsed.success) {
      setError(
        parsed.error.issues[0]?.message ?? m.t("cardForm.checkBillingDetails")
      )
      return
    }
    const entered = card.take()
    if (!entered) return
    setBusy(true)
    setError(undefined)
    try {
      const method = await client.addPaymentMethod({
        psp_id: psp.psp_id,
        card: entered,
        billing_details: billingDetailsOf(parsed.data),
      })
      notify({ type: "payment_method.added", paymentMethodId: method.id })
      onSaved(method.id)
    } catch (cause) {
      setError(describe(m, cause))
    } finally {
      setBusy(false)
    }
  }

  return (
    <form
      aria-label={m.t("cardForm.setupAriaLabel")}
      autoComplete="on"
      className="grid gap-4"
      noValidate
      onSubmit={(event) => void submit(event)}
    >
      <CardBillingFields
        idPrefix={`orck-save-${uid}`}
        value={billing}
        onChange={setBilling}
        fields={fields}
        disabled={busy}
      >
        <NativeCardFields ids={ids} card={card} disabled={busy} />
      </CardBillingFields>
      {error ? (
        <p role="alert" className="text-sm text-destructive">
          {error}
        </p>
      ) : null}
      <PayButton
        label={submitLabel ?? m.t("paymentMethods.save")}
        processing={busy}
        disabled={!card.valid || !schema.safeParse(billing).success}
      />
      <TrustLine />
    </form>
  )
}

function ElementsSetup({
  psp,
  onSaved,
  submitLabel,
  defaultCountry,
}: SavePaymentMethodProps) {
  const m = useMessages()
  const { t } = m
  const { client, notify } = useBillingContext()
  const reportFailure = usePortalFailureReporter(client, {
    surface: "direct",
    pspId: psp.psp_id,
  })
  const card = React.useRef<StripeCardHandle>(null)
  const [complete, setComplete] = React.useState(false)
  const [busy, setBusy] = React.useState(false)
  const [error, setError] = React.useState<string>()
  const country = React.useMemo(
    () => initialCountry(defaultCountry),
    [defaultCountry]
  )

  const submit = async (event: React.FormEvent) => {
    event.preventDefault()
    if (!card.current || busy) return
    setBusy(true)
    setError(undefined)
    try {
      const id = await card.current.save()
      notify({ type: "payment_method.added", paymentMethodId: id })
      onSaved(id)
    } catch (cause) {
      setError(describe(m, cause))
    } finally {
      setBusy(false)
    }
  }

  return (
    <form className="grid gap-4" onSubmit={(event) => void submit(event)}>
      <StripeCardEntry
        ref={card}
        psp={psp}
        client={client}
        defaultCountry={country || undefined}
        onCompleteChange={setComplete}
        onFailure={(reason) => reportFailure("stripe_elements", reason)}
        unavailableMessage={t("paymentMethods.unavailable")}
        verificationPendingMessage={t("paymentMethods.verificationPending")}
      />
      {error ? (
        <p role="alert" className="text-sm text-destructive">
          {error}
        </p>
      ) : null}
      <PayButton
        label={submitLabel ?? t("paymentMethods.save")}
        processing={busy}
        disabled={!complete}
      />
      <TrustLine />
    </form>
  )
}

function PlatformSetup({
  psp,
  onSaved,
  submitLabel,
  defaultCountry,
}: SavePaymentMethodProps) {
  const m = useMessages()
  const { client, notify } = useBillingContext()
  const reportFailure = usePortalFailureReporter(client, {
    surface: "direct",
    pspId: psp.psp_id,
  })
  const [error, setError] = React.useState<string>()
  const save = async (card: TokenizedCardData) => {
    setError(undefined)
    let method
    try {
      method = await client.addPaymentMethod({
        psp_id: psp.psp_id,
        token: card.payment_token,
        billing_details: billingDetailsOf(card),
      })
    } catch (cause) {
      setError(describe(m, cause))
      // A definite refusal can collect a corrected card. A lost response
      // keeps the original collection so Retry recovers the same save.
      if (
        isBillingError(cause) &&
        (cause.status === 400 || cause.status === 402)
      )
        return false
      throw cause
    }
    notify({ type: "payment_method.added", paymentMethodId: method.id })
    onSaved(method.id)
    return true
  }
  return (
    <>
      {error ? (
        <p role="alert" className="text-sm text-destructive">
          {error}
        </p>
      ) : null}
      <PlatformCardForm
        publicKey={psp.config!.public_api_key!}
        purpose="setup"
        defaultCountry={defaultCountry}
        submitLabel={submitLabel ?? m.t("paymentMethods.save")}
        disabled={false}
        onFailure={(reason) => reportFailure("platform", reason)}
        onTokenized={save}
      />
    </>
  )
}
