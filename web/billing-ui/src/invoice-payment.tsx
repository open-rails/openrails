// Shows an invoice and pays it, on the host's own page: a saved card, a new card
// in the PSP's own fields (charged and saved in one call), Apple Pay or Google
// Pay through a Stripe PSP (when asked), a Solana wallet through a Solana
// Pay QR, or a PSP's own page. A card other than the customer's default
// becomes it unless they tick "keep" (keep_default). A bank challenge runs in
// the page, then confirm. Server-evaluated fallback PSPs (merchant
// checkout.fallbacks) appear once their primary PSPs hit their failure
// threshold or are unavailable.
// Driven only by the invoice API (GET, pay, confirm), GET /config and GET
// /me/config; never cancels.
import * as React from "react"

import {
  appearanceStyle,
  appearanceTheme,
  type BillingAppearance,
} from "./appearance"
import type { BillingClient } from "./client/client"
import { BillingError, isBillingError } from "./client/errors"
import {
  checkoutSessionSchema,
  type Invoice,
  type CheckoutSession,
  type PaymentIntent,
  type PaymentInput,
  type PaymentMethod,
  type PortalFailureSurface,
} from "./client/types"
import { PayButton, TrustLine } from "./components/pay-button"
import { Button } from "./components/ui/button"
import { cardText } from "./account/format"
import { SolanaBody } from "./components/qr"
import { SavedMethods, NEW_CARD_VALUE } from "./components/saved-methods"
import { AppliedDiscountRow } from "./components/applied-discount-row"
import { ShippingPicker } from "./components/shipping-picker"
import { LoadingSkeleton } from "./components/states"
import {
  StripeCardEntry,
  type StripeCardHandle,
} from "./components/stripe-card"
import { StripeWallets } from "./components/stripe-wallets"
import { useMessages } from "./i18n/context"
import { billingDetailsOf } from "./lib/billing"
import {
  addDecimals,
  decimalToMinorUnits,
  formatAmount,
  isZeroDecimal,
} from "./lib/money"
import { everyLabel } from "./lib/period"
import { usePortalFailureReporter } from "./lib/portal-failures"
import { loadStripeFor } from "./lib/stripe"
import { visibleDelay } from "./lib/visible"
import { cardSetupDriver, type PspConfig } from "./psp"
import { useConfig, useCurrencyScales, useCustomerConfig } from "./react/config"
import { useBillingContext } from "./react/context"
import {
  TokenizedCardForm,
  type TokenizedCardData,
} from "./tokenized-card-form"
import { PlatformCardForm } from "./components/platform-card-form"
import type { SavedPaymentMethod } from "./types"
import { cn } from "cn"
import { useBillingStyles } from "./styles"

interface PaymentFormProps {
  /** The client to pay through; default: the provider's. */
  client?: BillingClient
  /** Where a redirect PSP will return to; card PSPs need none. */
  returnUrl?: string
  /** Offer the customer's saved cards (GET /me/payment-methods). Default true. */
  savedPaymentMethods?: boolean
  /**
   * Offer Apple Pay and Google Pay through a Stripe PSP's Express Checkout
   * Element. The page's host must be a payment-method domain registered on
   * that Stripe account. Default false.
   */
  wallets?: boolean
  /**
   * Which portal surface rendered this form for client-side telemetry.
   * Default `"direct"` (merchant's own page).
   */
  surface?: PortalFailureSurface
  appearance?: BillingAppearance
  className?: string
}

export interface InvoicePaymentProps extends PaymentFormProps {
  invoiceId: string
  /** A previously read invoice with the same id is used for the first render. */
  invoice?: Invoice
  onSettled?: (invoice: Invoice) => void
}

export interface CheckoutPaymentProps extends PaymentFormProps {
  sessionId: string
  /** A previously read checkout with the same id is used for the first render. */
  session?: CheckoutSession
  onSettled?: (session: CheckoutSession) => void
}

type Payable = Invoice | CheckoutSession
type PaymentResult<T extends Payable> = { payable: T; error?: BillingError }
type CollectionInput = Parameters<BillingClient["payInvoice"]>[1]
type ConfirmInput = Parameters<BillingClient["confirmInvoice"]>[1]

interface CollectionCommands<T extends Payable> {
  read(client: BillingClient, id: string, signal?: AbortSignal): Promise<T>
  collection(client: BillingClient, id: string, key: string): Promise<PaymentIntent>
  pay(client: BillingClient, id: string, input: CollectionInput): Promise<PaymentResult<T>>
  confirm(client: BillingClient, id: string, input?: ConfirmInput): Promise<PaymentResult<T>>
}

const invoiceCollection: CollectionCommands<Invoice> = {
  read: (client, id, signal) => client.getInvoice(id, signal),
  collection: (client, id, key) => client.getInvoicePaymentIntent(id, key),
  pay: async (client, id, input) => {
    const { invoice, error } = await client.payInvoice(id, input)
    return { payable: invoice, error }
  },
  confirm: async (client, id, input) => {
    const { invoice, error } = await client.confirmInvoice(id, input)
    return { payable: invoice, error }
  },
}

const checkoutCollection: CollectionCommands<CheckoutSession> = {
  read: (client, id, signal) => client.getCheckoutSession(id, signal),
  collection: (client, id, key) => client.getCheckoutSessionPaymentIntent(id, key),
  pay: async (client, id, input) => {
    const { session, error } = await client.payCheckoutSession(id, input)
    return { payable: session, error }
  },
  confirm: async (client, id, input) => {
    const { session, error } = await client.confirmCheckoutSession(id, input)
    return { payable: session, error }
  },
}

const platformCard = (psp: PspConfig) =>
  psp.card_vault === "platform" && psp.rail === "nmi" &&
  psp.flow === "tokenize" && !psp.status && !!psp.config?.public_api_key

const paid = (payable: Payable) =>
  payable.status === "paid" || payable.status === "complete"

const settled = (payable: Payable) =>
  paid(payable) || payable.payment.status === "processing"

const canCollect = (payable?: Payable) =>
  payable !== undefined &&
  ("invoice_id" in payable || payable.collection_owner === "engine")

// pageURL is where a hosted payment page returns the customer: this page,
// without its query or fragment, which may hold what a URL must not carry.
const pageURL = () => window.location.origin + window.location.pathname

// A Solana invoice awaiting its wallet is read SOLANA_READ_MS after each
// answer: OpenRails watches the chain itself. Confirm, a purchase request
// limited per minute, asks it to read the chain at once, only every
// SOLANA_CONFIRM_MS. A quote is offered for 15 minutes and a transfer sent
// before its end still lands, so the page reads for SOLANA_WAIT_MS after it
// began waiting for the quote. That is timed on this device's clock alone: a
// clock unlike OpenRails' cannot end it early.
const SOLANA_READ_MS = 3000
const SOLANA_CONFIRM_MS = 30000
const SOLANA_WAIT_MS = 20 * 60_000
// A pay whose answer never arrived may still have been taken: these answers
// and a lost one are read back under the same key.
const UNANSWERED = new Set(["idempotency_key_in_use", "idempotency_key_reused", "payment_in_progress"])
const unanswered = (cause: unknown) =>
  !isBillingError(cause) || cause.type === "local" || cause.status >= 500 || UNANSWERED.has(cause.code)
// A collection that ended without the payment: the next one takes a new key.
const ENDED = new Set(["failed", "expired", "canceled"])
// An invoice whose payment OpenRails is still confirming is read again after
// 10 s, then twice as long each time up to a minute: a lost card answer takes
// minutes to settle from the provider.
const PROCESSING_POLL_MS = 10000
const PROCESSING_POLL_MAX_MS = 60000

// Fills a translated message's {slots} with elements, in the message's own
// word order; an unknown slot stays as written, as in interpolate.
const fill = (template: string, parts: Record<string, React.ReactNode>) =>
  template
    .split(/\{(\w+)\}/)
    .map((piece, index) =>
      index % 2 === 0 ? (
        piece
      ) : Object.hasOwn(parts, piece) ? (
        <React.Fragment key={index}>{parts[piece]}</React.Fragment>
      ) : (
        `{${piece}}`
      )
    )

/** Pays one invoice. Requires `BillingProvider`. */
export function InvoicePayment({ invoiceId, invoice, ...props }: InvoicePaymentProps) {
  return (
    <CollectionPayment
      key={invoiceId}
      {...props}
      payableId={invoiceId}
      initial={invoice}
      commands={invoiceCollection}
    />
  )
}

/** Pays one checkout session. Requires `BillingProvider`. */
export function CheckoutPayment({ sessionId, session, ...props }: CheckoutPaymentProps) {
  return (
    <CollectionPayment
      key={sessionId}
      {...props}
      payableId={sessionId}
      initial={session}
      commands={checkoutCollection}
    />
  )
}

function CollectionPayment<T extends Payable>({
  payableId,
  initial,
  commands,
  client: given,
  returnUrl,
  savedPaymentMethods = true,
  wallets = false,
  surface = "direct",
  onSettled,
  appearance,
  className,
}: PaymentFormProps & {
  payableId: string
  initial?: T
  onSettled?: (payable: T) => void
  commands: CollectionCommands<T>
}) {
  useBillingStyles()
  const m = useMessages()
  const context = useBillingContext()
  const client = given ?? context.client
  const { config } = useConfig()
  const {
    config: merchant,
    error: merchantError,
    refetch: refetchMerchant,
  } = useCustomerConfig()
  const scales = useCurrencyScales()
  const reportFailure = usePortalFailureReporter(client, {
    surface,
    payableId,
  })
  const [payable, setPayable] = React.useState(() =>
    initial?.id === payableId ? initial : undefined
  )
  // The payable it was given stands for the first read only.
  const supplied = React.useRef(payable)
  const collectible = canCollect(payable)
  const [methods, setMethods] = React.useState<PaymentMethod[]>([])
  const [choice, setChoice] = React.useState<string>(NEW_CARD_VALUE)
  const [pspID, setPspID] = React.useState<string>()
  const [error, setError] = React.useState<string>()
  const [busy, setBusy] = React.useState(false)
  const [shippingBusy, setShippingBusy] = React.useState(false)
  const [pendingSaved, setPendingSaved] = React.useState<string>()
  const [walletShown, setWalletShown] = React.useState(false)
  const [keepDefault, setKeepDefault] = React.useState(false)
  // One key per payment, minted at render. It is kept until the payment it
  // names has an answer: a retry after a lost answer is answered as the
  // first request was, never charged twice. A decline or a refusal mints
  // the next.
  const [key, setKey] = React.useState(() => crypto.randomUUID())
  const stripeCard = React.useRef<StripeCardHandle>(null)
  const settledRef = React.useRef(onSettled)
  React.useEffect(() => {
    settledRef.current = onSettled
  })

  React.useEffect(() => {
    if (supplied.current?.id === payableId) {
      supplied.current = undefined
      return
    }
    const abort = new AbortController()
    commands.read(client, payableId, abort.signal).then(setPayable, (cause: unknown) => {
      if (!abort.signal.aborted) setError(m.error(cause))
    })
    return () => abort.abort()
  }, [client, commands, payableId, m])

  React.useEffect(() => {
    if (!savedPaymentMethods || !collectible) return
    const abort = new AbortController()
    client.listPaymentMethods({ signal: abort.signal }).then(
      (page) => setMethods(page.data),
      () => undefined
    )
    return () => abort.abort()
  }, [client, savedPaymentMethods, collectible])

  React.useEffect(() => {
    if (payable && settled(payable)) settledRef.current?.(payable)
  }, [payable])

  // A Solana payable awaits its wallet until the transfer lands: read it, and
  // now and then ask OpenRails to confirm it.
  const awaitingWallet =
    collectible &&
    payable?.payment.status === "requires_action" &&
    payable.payment.next_action?.type === "solana_pay"
  const awaitedPayable = awaitingWallet ? payable?.id : undefined
  // A new quote is waited for anew.
  const quote = awaitingWallet
    ? payable?.payment.next_action?.payload?.quote_expires_at
    : undefined
  React.useEffect(() => {
    if (!awaitedPayable) return
    const abort = new AbortController()
    const { signal } = abort
    const confirmEvery = SOLANA_CONFIRM_MS / SOLANA_READ_MS
    const until = Date.now() + SOLANA_WAIT_MS
    // One read at a time, each after the last answered. Each tab reads on its
    // own: two tabs confirm four times a minute, still under the limit.
    void (async () => {
      for (let read = 1; Date.now() < until; read++) {
        await visibleDelay(SOLANA_READ_MS, signal)
        try {
          setPayable(
            read % confirmEvery === 0
              ? (await commands.confirm(client, awaitedPayable, { signal })).payable
              : await commands.read(client, awaitedPayable, signal)
          )
        } catch {
          if (signal.aborted) return
        }
      }
    })().catch(() => undefined)
    return () => abort.abort()
  }, [awaitedPayable, quote, client, commands])

  // A processing payable is confirmed later: show the decline or the receipt
  // once OpenRails has it.
  const confirming =
    collectible && payable?.payment.status === "processing"
  React.useEffect(() => {
    if (!confirming) return
    const abort = new AbortController()
    const { signal } = abort
    void (async () => {
      for (let wait = PROCESSING_POLL_MS; ; wait = Math.min(wait * 2, PROCESSING_POLL_MAX_MS)) {
        await visibleDelay(wait, signal)
        let next: T
        try {
          next = await commands.read(client, payableId, signal)
        } catch {
          if (signal.aborted) return
          continue
        }
        if (next.payment.status === "processing") continue
        setPayable(next)
        // Declined after all: say why, and pay again under a new key.
        if (next.status === "open") {
          const failure = next.payment.last_payment_error?.message
          if (failure) setError(failure)
          setKey(crypto.randomUUID())
        }
        return
      }
    })().catch(() => undefined)
    return () => abort.abort()
  }, [confirming, client, commands, payableId])

  // What the payable offers here (server-filtered for merchant checkout.fallbacks).
  const options = React.useMemo(
    () => (collectible ? (payable?.payment_options ?? []) : []),
    [collectible, payable]
  )
  const psps = React.useMemo(
    () =>
      (merchant?.payment.psps ?? []).filter((psp) =>
        options.some((option) => option.psp_id === psp.psp_id)
      ),
    [merchant, options]
  )
  // New cards: PSPs whose own fields make a token, where the payable takes
  // one (a renewal takes saved cards only).
  const cardPsps = psps.filter((psp) => {
    const driver = cardSetupDriver(psp)
    return (
      (driver === "collect_js" || driver === "stripe_elements" || platformCard(psp)) &&
      options.some(
        (option) =>
          option.psp_id === psp.psp_id && option.accepts.includes("new_card")
      )
    )
  })
  // A saved card pays by reference on any PSP, `card_entry: server` included.
  const saved: SavedPaymentMethod[] = methods
    .filter(
      (method) =>
        (method.status ?? "active") === "active" &&
        method.reusable !== false &&
        method.health?.active !== false &&
        psps.some((psp) =>
          psp.psp_id === method.psp_id || options.some((option) =>
            option.psp_id === psp.psp_id &&
            option.saved_payment_method_ids?.includes(method.id)
          )
        )
    )
    .map((method) => ({
      id: method.id,
      psp_id: method.psp_id ?? "",
      rail: method.rail ?? "",
      card: method.card ?? undefined,
    }))
  const psp: PspConfig | undefined =
    cardPsps.find((item) => item.psp_id === pspID) ?? cardPsps[0]
  // A card other than the customer's default would replace it: they may keep
  // theirs.
  const defaultMethod = methods.find((method) => method.default)
  const paying = pendingSaved ?? choice
  const asksToKeepDefault =
    !!defaultMethod &&
    paying !== defaultMethod.id &&
    (paying !== NEW_CARD_VALUE || !!psp)
  const keeps = asksToKeepDefault && keepDefault
  const solana = options.find((option) => option.accepts.includes("solana_pay"))
  // A PSP with no fields in this page takes the payable on its hosted page.
  const redirects = psps.filter(
    (item) =>
      cardSetupDriver(item) === null &&
      options.some(
        (option) =>
          option.psp_id === item.psp_id && option.accepts.includes("redirect")
      )
  )
  const fallsBack = (item: PspConfig) =>
    options.some(
      (option) => option.psp_id === item.psp_id && option.fallback === true
    )
  const hosted = redirects.filter((item) => !fallsBack(item))
  const revealed = redirects.filter(fallsBack)
  const recurring = payable?.lines.some((line) => !!(line.billing_interval_hours || line.billing_interval_months)) ?? false
  const tokens = solana
    ? (merchant?.payment.solana?.tokens ?? []).filter(
        (token) => !recurring || token.recurring_eligible === true
      )
    : []
  const walletPsp = wallets
    ? cardPsps.find(
        (item) =>
          cardSetupDriver(item) === "stripe_elements" &&
          !!item.config?.publishable_key
      )
    : undefined

  if (!payable)
    return error ? (
      <p role="alert" className="text-sm text-destructive">
        {error}
      </p>
    ) : (
      <LoadingSkeleton />
    )

  const usage = "usage" in payable ? payable.usage : undefined
  const amountDue = usage ? usage.amount_due : (payable.amount_due ?? payable.total)
  const decimals = scales[payable.currency.toUpperCase()] ?? 2
  const money = (amount: string) =>
    formatAmount(amount, payable.currency, decimals)
  const currency = config?.currencies?.find(
    (item) => item.code.toUpperCase() === payable.currency.toUpperCase()
  )
  // Stripe takes the amount due in minor units; a total that is not a whole
  // number of them is offered no wallet.
  const walletAmount =
    walletPsp && currency?.minor_decimals != null
      ? decimalToMinorUnits(amountDue, currency.minor_decimals)
      : null

  // answer applies an payable request's answer: settle, run the bank's
  // challenge, or show why the payment failed.
  const answer = async (result: PaymentResult<T>): Promise<boolean> => {
    setPayable(result.payable)
    if (result.error) {
      setError(
        result.payable.payment.last_payment_error?.message ?? result.error.message
      )
      setKey(crypto.randomUUID())
      return false
    }
    const next = result.payable.payment.next_action
    if (!canCollect(result.payable) || result.payable.payment.status !== "requires_action" || !next) return true
    // The page shows the wallet's request and reads the payable until it lands.
    if (next.type === "solana_pay") return true
    if (next.type === "redirect_to_url" && next.url) {
      window.location.assign(next.url)
      return true
    }
    const secret = next.payload?.client_secret
    const challenger = merchant?.payment.psps.find(
      (item) => item.psp_id === next.psp_id
    )
    const publishable = challenger?.config?.publishable_key
    if (next.type !== "authenticate" || !secret || !publishable) {
      setError(m.t("paymentMethods.unavailable"))
      return false
    }
    if (stripeCard.current && next.psp_id === psp?.psp_id)
      await stripeCard.current.handleNextAction(secret)
    else {
      const stripe = await loadStripeFor(publishable)
      const answered = await stripe.handleNextAction({ clientSecret: secret })
      if (answered.error) throw new Error(answered.error.message)
    }
    let confirmed: PaymentResult<T>
    try {
      confirmed = await commands.confirm(client, payable.id)
    } catch (cause) {
      // The challenge passed and only its confirmation was lost: the same
      // payment, under the same key, read again.
      const current = await commands.read(client, payable.id).catch(() => undefined)
      if (current) setPayable(current)
      setError(message(cause))
      return false
    }
    return answer(confirmed)
  }

  const message = (cause: unknown) =>
    !isBillingError(cause) && cause instanceof Error && cause.message
      ? cause.message
      : m.error(cause)

  // recover reads back what a pay under key did when its answer was lost:
  // the payable as the pay would have answered it, or undefined when nothing
  // was taken under the key or it cannot be read now, and the key stays for
  // the retry.
  const recover = async (): Promise<PaymentResult<T> | undefined> => {
    let collection: PaymentIntent
    let current: T
    try {
      collection = await commands.collection(client, payable.id, key)
      current = await commands.read(client, payable.id)
    } catch {
      return undefined
    }
    if (!ENDED.has(collection.status)) return { payable: current }
    const failure = current.payment.last_payment_error?.message ?? m.t("errors.generic")
    return { payable: current, error: new BillingError(402, { type: "card_error", code: "payment_failed", message: failure }) }
  }

  // pay answers whether the payment went through (or awaits its rail).
  // preserveUnconfirmed rethrows a pay whose answer was lost; reusable and
  // keepDefault are a card payment's.
  const pay = async (
    payment: () => Promise<PaymentInput>,
    {
      preserveUnconfirmed = false,
      reusable,
      keepDefault,
    }: { preserveUnconfirmed?: boolean; reusable?: boolean; keepDefault?: boolean } = {}
  ): Promise<boolean> => {
    if (
      busy ||
      shippingBusy ||
      !collectible ||
      (pendingSaved && !preserveUnconfirmed)
    )
      return false
    setBusy(true)
    setError(undefined)
    try {
      let result: PaymentResult<T> | undefined
      try {
        const input = await payment()
        result = await commands.pay(client, payable.id, {
          payment: input,
          expectedTotal: amountDue,
          idempotencyKey: key,
          ...(reusable === undefined ? {} : { reusable }),
          ...(keepDefault ? { keepDefault } : {}),
        })
      } catch (cause) {
        if (isBillingError(cause) && cause.code === "total_changed") {
          const refreshed = cause.checkoutSession
            ? checkoutSessionSchema.safeParse(cause.checkoutSession)
            : undefined
          if (refreshed?.success) {
            setPayable(refreshed.data as T)
          } else {
            const current = await commands.read(client, payable.id).catch(() => undefined)
            if (current) setPayable(current)
          }
          setError(message(cause))
          setKey(crypto.randomUUID())
          return false
        }
        if (isBillingError(cause) && !unanswered(cause)) {
          // Refused before any attempt: corrected, it is a new payment.
          setError(message(cause))
          setKey(crypto.randomUUID())
          return false
        }
        // Lost, or never sent: read back what the key took, if anything.
        result = await recover()
        if (!result) {
          setError(message(cause))
          if (preserveUnconfirmed) throw cause
          return false
        }
      }
      try {
        return await answer(result)
      } catch (cause) {
        // The bank's challenge failed: pay again, as a new payment.
        setError(message(cause))
        setKey(crypto.randomUUID())
        return false
      }
    } finally {
      setBusy(false)
    }
  }

  // A payment the bank asks the customer to authenticate before they came
  // here (a renewal charged while they were away).
  const authenticate = async () => {
    if (busy || !collectible) return
    setBusy(true)
    setError(undefined)
    try {
      await answer({ payable })
    } catch (cause) {
      setError(
        !isBillingError(cause) && cause instanceof Error && cause.message
          ? cause.message
          : m.error(cause)
      )
    } finally {
      setBusy(false)
    }
  }
  const awaitingAuthentication =
    collectible &&
    payable.status === "open" &&
    payable.payment.status === "requires_action" &&
    payable.payment.next_action?.type === "authenticate"
  // Back from a PSP's page before it reported the payment.
  const awaitingRedirect =
    collectible &&
    payable.status === "open" &&
    payable.payment.status === "requires_action" &&
    payable.payment.next_action?.type === "redirect_to_url" &&
    !!payable.payment.next_action.url
  const redirectPsp = merchant?.payment.psps.find(
    (item) => item.psp_id === payable.payment.next_action?.psp_id
  )

  const isZeroRecurring = recurring && isZeroDecimal(amountDue)
  const recurringLines = payable.lines.filter(
    (line) => !!(line.billing_interval_hours || line.billing_interval_months)
  )
  const firstRecurring = recurringLines[0]
  const recurringRegularAmount =
    recurringLines.length > 0
      ? addDecimals(...recurringLines.map((line) => line.amount))
      : null
  const recurringCadence = firstRecurring
    ? firstRecurring.billing_interval_months === 12
      ? m.t("pricing.perYear")
      : firstRecurring.billing_interval_months === 1
        ? m.t("pricing.perMonth")
        : firstRecurring.billing_interval_months
          ? m.plural(
              "interval.every.month",
              firstRecurring.billing_interval_months
            )
          : firstRecurring.billing_interval_hours === 8760
            ? m.t("pricing.perYear")
            : firstRecurring.billing_interval_hours === 720
              ? m.t("pricing.perMonth")
              : firstRecurring.billing_interval_hours
                ? (everyLabel(firstRecurring.billing_interval_hours, m) ?? "")
                : ""
    : ""
  const recurringMonthly =
    firstRecurring?.billing_interval_months === 1 ||
    firstRecurring?.billing_interval_hours === 720

  // A usage payable is paid for what it still owes; a written-off one too.
  const payLabel = (() => {
    if (!isZeroRecurring) {
      return m.t(recurring ? "checkout.subscribe" : "checkout.pay")
    }
    if (recurringRegularAmount && recurringCadence) {
      const next = `${money(recurringRegularAmount)} ${recurringCadence}`
      const singleFreeCycle =
        !payable.discount ||
        payable.discount.duration === "once" ||
        (payable.discount.duration_cycles ?? 1) <= 1
      return recurringMonthly && singleFreeCycle
        ? m.t("checkout.startFreeFirstMonth", { next })
        : m.t("checkout.startFreeRecurring", { next })
    }
    return m.t("checkout.verifyCardZero")
  })()
  const profile = merchant?.merchant
  const link = (href: string, label: string) => (
    <a href={href} target="_blank" rel="noreferrer" className="underline">
      {label}
    </a>
  )
  const termsLink =
    profile?.terms_url &&
    link(profile.terms_url, m.t("checkout.termsOfService"))
  const privacyLink =
    profile?.privacy_url &&
    link(profile.privacy_url, m.t("checkout.privacyPolicy"))
  const documents =
    termsLink && privacyLink
      ? "checkout.agreeBoth"
      : termsLink
        ? "checkout.agreeTerms"
        : "checkout.agreePrivacy"
  const terms =
    termsLink || privacyLink ? (
      <>
        {fill(
          m.t(recurring ? "checkout.agreeSubscribe" : "checkout.agreePay"),
          {
            documents: fill(m.t(documents), {
              terms: termsLink,
              privacy: privacyLink,
            }),
          }
        )}
      </>
    ) : undefined
  const open =
    collectible &&
    (payable.status === "open" ||
      (payable.status === "uncollectible" && !!usage)) &&
    payable.payment.status === "requires_payment_method"
  const checkoutSession =
    "invoice_id" in payable ? (payable as CheckoutSession) : undefined
  const paysFromCredit =
    !!checkoutSession && !recurring && isZeroDecimal(amountDue) &&
    !!checkoutSession.credited_amount && !isZeroDecimal(checkoutSession.credited_amount)
  const showsShippingPicker =
    !!checkoutSession &&
    open &&
    (checkoutSession.collect_shipping === true ||
      (checkoutSession.shipping_options?.length ?? 0) > 0)
  const hasShippingSummary =
    payable.shipping_option != null ||
    (payable.shipping_amount !== undefined &&
      payable.shipping_amount !== "" &&
      !isZeroDecimal(payable.shipping_amount))
  const hasTaxSummary =
    payable.tax_amount !== undefined &&
    payable.tax_amount !== "" &&
    !isZeroDecimal(payable.tax_amount)
  const hasCreditSummary =
    payable.credited_amount !== undefined &&
    payable.credited_amount !== null &&
    payable.credited_amount !== "" &&
    !isZeroDecimal(payable.credited_amount)

  return (
    <div
      className={cn("orck grid gap-5", className)}
      data-orck-theme={appearanceTheme(appearance)}
      style={appearanceStyle(appearance)}
    >
      <div className="grid">
        {payable.lines.map((line, index) => (
          <div
            key={"id" in line ? line.id : index}
            className="flex items-start justify-between gap-4 py-2 text-[13.5px]"
          >
            <span>
              {line.description}
              {line.quantity && line.quantity > 1 ? ` × ${line.quantity}` : ""}
            </span>
            <span className="whitespace-nowrap tabular-nums">
              {money(line.amount)}
            </span>
          </div>
        ))}
        <AppliedDiscountRow
          discount={payable.discount}
          discountAmount={payable.discount_amount}
          formatMoney={money}
        />
        {hasShippingSummary ? (
          <div className="flex items-start justify-between gap-4 py-1.5 text-[13.5px] text-muted-foreground">
            <span>
              {payable.shipping_option?.display_name
                ? m.t("shipping.labelWithOption", {
                    option: payable.shipping_option.display_name,
                  })
                : m.t("shipping.label")}
            </span>
            <span className="whitespace-nowrap tabular-nums">
              {payable.shipping_amount && !isZeroDecimal(payable.shipping_amount)
                ? money(payable.shipping_amount)
                : m.t("discount.free")}
            </span>
          </div>
        ) : null}
        {hasTaxSummary ? (
          <div className="flex items-start justify-between gap-4 py-1.5 text-[13.5px] text-muted-foreground">
            <span>{m.t("checkout.tax")}</span>
            <span className="whitespace-nowrap tabular-nums">
              {money(payable.tax_amount!)}
            </span>
          </div>
        ) : null}
        <div className="flex items-start justify-between gap-4 border-t border-border pt-3 text-[13.5px] font-semibold">
          <span>
            {isZeroRecurring && !hasCreditSummary
              ? m.t("checkout.dueToday")
              : m.t("cart.total")}
          </span>
          <span className="whitespace-nowrap tabular-nums">
            {money(payable.total)}
          </span>
        </div>
        {hasCreditSummary ? (
          <>
            <div className="flex items-start justify-between gap-4 pt-1 text-[13.5px] text-muted-foreground">
              <span>{m.t("checkout.creditApplied")}</span>
              <span className="whitespace-nowrap tabular-nums">
                {`−${money(payable.credited_amount!)}`}
              </span>
            </div>
            <div className="flex items-start justify-between gap-4 pt-1 text-[13.5px] font-semibold">
              <span>{m.t("checkout.dueToday")}</span>
              <span className="whitespace-nowrap tabular-nums">
                {money(payable.amount_due ?? payable.total)}
              </span>
            </div>
          </>
        ) : null}
        {isZeroRecurring ? (
          <div className="grid gap-1 pt-2 text-xs text-muted-foreground">
            {recurringRegularAmount && recurringCadence ? (
              <p
                data-testid="checkout-zero-recurring-terms"
                className="tabular-nums"
              >
                {payable.discount?.duration === "repeating" &&
                (payable.discount.duration_cycles ?? 0) > 1
                  ? m.t("checkout.freeForCyclesThen", {
                      count: payable.discount.duration_cycles!,
                      amount: money(recurringRegularAmount),
                      cadence: recurringCadence,
                    })
                  : m.t("checkout.thenRecurring", {
                      amount: money(recurringRegularAmount),
                      cadence: recurringCadence,
                    })}
              </p>
            ) : null}
            <p data-testid="checkout-zero-verify-note">
              {m.t("checkout.zeroCardVerifyNote")}
            </p>
          </div>
        ) : null}
        {usage && !isZeroDecimal(usage.amount_paid) && (
          <div className="flex items-start justify-between gap-4 pt-1 text-[13.5px]">
            <span>{m.t("checkout.due")}</span>
            <span className="whitespace-nowrap tabular-nums">
              {money(usage.amount_due)}
            </span>
          </div>
        )}
      </div>

      {showsShippingPicker && checkoutSession ? (
        <ShippingPicker
          client={client}
          session={checkoutSession}
          formatMoney={money}
          disabled={busy}
          onBusyChange={setShippingBusy}
          onUpdated={(updated) => {
            setPayable(updated as T)
            setError(undefined)
            setKey(crypto.randomUUID())
          }}
        />
      ) : null}

      {awaitingWallet ? (
        <SolanaBody
          amountLabel={`${payable.payment.next_action?.payload?.token_amount ?? ""} ${payable.payment.next_action?.payload?.token_symbol ?? ""}`.trim()}
          payload={payable.payment.next_action?.url ?? undefined}
          statusLine={m.t("checkout.waitingForWallet")}
        />
      ) : paid(payable) ? (
        <p role="status" className="text-sm font-semibold">
          {m.t("checkout.complete")}
        </p>
      ) : !collectible ? (
        <p role="status" className="text-sm text-muted-foreground">
          {m.t("checkout.collectedByProvider")}
        </p>
      ) : payable.payment.status === "processing" ? (
        <p role="status" className="text-sm text-muted-foreground">
          {m.t("checkout.processing")}
        </p>
      ) : payable.status !== "open" ? (
        <p role="status" className="text-sm text-muted-foreground">
          {m.t(
            "invoice_id" in payable
              ? "checkout.checkoutExpired"
              : "checkout.invoiceClosed"
          )}
        </p>
      ) : awaitingRedirect ? (
        <form
          className="grid gap-4"
          onSubmit={(event) => {
            event.preventDefault()
            window.location.assign(payable.payment.next_action!.url!)
          }}
        >
          <p className="text-sm text-muted-foreground">
            {redirectPsp
              ? m.t("checkout.redirectWaiting", {
                  name: redirectPsp.display_name,
                })
              : m.t("checkout.redirectWaitingPage")}
          </p>
          <PayButton
            label={
              redirectPsp
                ? m.t("checkout.continueTo", { name: redirectPsp.display_name })
                : m.t("checkout.continueToPage")
            }
            processing={false}
          />
        </form>
      ) : awaitingAuthentication ? (
        <form
          className="grid gap-4"
          onSubmit={(event) => {
            event.preventDefault()
            void authenticate()
          }}
        >
          <p className="text-sm text-muted-foreground">
            {m.t("checkout.authenticate")}
          </p>
          <PayButton label={m.t("checkout.confirm")} processing={busy} />
          {error ? (
            <p role="alert" className="text-sm text-destructive">
              {error}
            </p>
          ) : null}
        </form>
      ) : paysFromCredit && open ? (
        <div className="grid gap-4">
          <Button type="button" disabled={busy || shippingBusy} onClick={() => void pay(async () => ({}))}>
            {m.t("checkout.confirm")}
          </Button>
          {error ? (
            <p role="alert" className="text-sm text-destructive">{error}</p>
          ) : null}
        </div>
      ) : (
        <div className="grid gap-4">
          {!pendingSaved &&
          walletPsp &&
          walletAmount !== null &&
          walletAmount > 0 ? (
            <StripeWallets
              publishableKey={walletPsp.config!.publishable_key!}
              amount={walletAmount}
              currency={payable.currency}
              onAvailable={setWalletShown}
              onFailure={(reason) =>
                reportFailure("stripe_wallets", reason, {
                  pspId: walletPsp.psp_id,
                })
              }
              onPaymentMethod={(method) =>
                pay(async () => ({ token: method, psp_id: walletPsp.psp_id }))
              }
            />
          ) : null}
          {!pendingSaved &&
          walletShown &&
          walletPsp &&
          walletAmount !== null &&
          walletAmount > 0 ? (
            <p className="text-center text-[13px] text-muted-foreground">
              {m.t("checkout.payAnotherWay")}
            </p>
          ) : null}
          {saved.length > 0 ? (
            <SavedMethods
              methods={saved}
              value={choice}
              onChange={setChoice}
              disabled={busy || !open || !!pendingSaved}
              idPrefix={`orck-payable-${payable.id}`}
            />
          ) : null}
          {asksToKeepDefault && defaultMethod ? (
            <label className="flex items-start gap-2 text-[13px] text-foreground">
              <input
                type="checkbox"
                className="mt-0.5"
                checked={keepDefault}
                onChange={(event) => setKeepDefault(event.target.checked)}
                disabled={busy || !open || !!pendingSaved}
              />
              {m.t("paymentMethods.keepDefault", {
                card: cardText(defaultMethod.card, m),
              })}
            </label>
          ) : null}
          {choice !== NEW_CARD_VALUE ? (
            <form
              className="grid gap-4"
              onSubmit={(event) => {
                event.preventDefault()
                const method = pendingSaved ?? choice
                const platform = options.some((option) =>
                  option.saved_payment_method_ids?.includes(method)
                )
                void pay(async () => ({ payment_method_id: method }), {
                  preserveUnconfirmed: platform,
                  keepDefault: keeps,
                })
                  .then(() => setPendingSaved(undefined))
                  .catch(() => setPendingSaved(method))
              }}
            >
              <PayButton
                label={pendingSaved ? m.t("cardForm.retryPayment") : payLabel}
                processing={busy}
                disabled={!open}
              />
            </form>
          ) : psp ? (
            <>
              {cardPsps.length > 1 ? (
                <select
                  aria-label={m.t("checkout.payWithLabel")}
                  className="h-9 rounded-md border border-border bg-transparent px-2 text-sm"
                  value={psp.psp_id}
                  onChange={(event) => setPspID(event.target.value)}
                >
                  {cardPsps.map((item) => (
                    <option key={item.psp_id} value={item.psp_id}>
                      {item.display_name}
                    </option>
                  ))}
                </select>
              ) : null}
              {platformCard(psp) ? (
                <PlatformCardForm
                  key={psp.psp_id}
                  publicKey={psp.config!.public_api_key!}
                  submitLabel={payLabel}
                  disabled={busy || !open}
                  onFailure={(reason) =>
                    reportFailure("platform", reason, { pspId: psp.psp_id })
                  }
                  onTokenized={(card) => pay(async () => ({
                    token: card.payment_token,
                    psp_id: psp.psp_id,
                    billing_details: billingDetailsOf(card),
                  }), { preserveUnconfirmed: true, keepDefault: keeps })}
                />
              ) : cardSetupDriver(psp) === "collect_js" ? (
                <TokenizedCardForm
                  key={psp.psp_id}
                  tokenizationKey={psp.config!.tokenization_key!}
                  tokenizationURL={psp.config!.tokenization_url!}
                  submitLabel={payLabel}
                  disabled={busy || !open}
                  appearance={appearance}
                  defaultCountry={merchant?.client_country || undefined}
                  saveOptInMerchant={recurring ? undefined : profile?.display_name}
                  terms={terms}
                  statementDescriptor={profile?.statement_descriptor ?? undefined}
                  onFailure={(reason) =>
                    reportFailure("collect_js", reason, { pspId: psp.psp_id })
                  }
                  // A refused payment leaves the form open for another card.
                  onTokenized={(card: TokenizedCardData) =>
                    pay(
                      async () => ({
                        token: card.payment_token,
                        psp_id: psp.psp_id,
                        billing_details: billingDetailsOf(card),
                      }),
                      { reusable: card.reusable, keepDefault: keeps }
                    )
                  }
                />
              ) : (
                <form
                  className="grid gap-4"
                  onSubmit={(event) => {
                    event.preventDefault()
                    void pay(
                      async () => ({
                        token: await stripeCard.current!.tokenize(),
                        psp_id: psp.psp_id,
                      }),
                      { keepDefault: keeps }
                    )
                  }}
                >
                  <StripeCardEntry
                    key={psp.psp_id}
                    ref={stripeCard}
                    psp={psp}
                    client={client}
                    onFailure={(reason) =>
                      reportFailure("stripe_elements", reason, {
                        pspId: psp.psp_id,
                      })
                    }
                    unavailableMessage={m.t("paymentMethods.unavailable")}
                    verificationPendingMessage={m.t(
                      "paymentMethods.verificationPending"
                    )}
                  />
                  <PayButton
                    label={payLabel}
                    processing={busy}
                    disabled={!open}
                  />
                  <TrustLine />
                </form>
              )}
            </>
          ) : solana || hosted.length > 0 || revealed.length > 0 ? null : !merchant ? (
            // The merchant's payment setup is still loading, or failed to:
            // never read that as card entry being unavailable.
            merchantError ? (
              <div role="alert" className="grid gap-2 text-sm">
                <p className="text-destructive">{m.error(merchantError)}</p>
                <Button type="button" variant="outline" size="sm" onClick={refetchMerchant}>
                  {m.t("common.retry")}
                </Button>
              </div>
            ) : (
              <p className="text-sm text-muted-foreground">{m.t("common.loading")}</p>
            )
          ) : (
            <p role="alert" className="text-sm text-destructive">
              {m.t("paymentMethods.unavailable")}
            </p>
          )}
          {hosted.map((item) => {
            const requires =
              options.find((option) => option.psp_id === item.psp_id)
                ?.requires ?? []
            const blocked = requires.length > 0
            const reason = `${item.psp_id}-requires`
            return (
              <form
                key={item.psp_id}
                className="grid gap-2"
                onSubmit={(event) => {
                  event.preventDefault()
                  void pay(async () => ({
                    return_url: returnUrl ?? pageURL(),
                    psp_id: item.psp_id,
                  }))
                }}
              >
                <PayButton
                  label={m.t(
                    recurring ? "checkout.subscribeWith" : "checkout.payWith",
                    { name: item.display_name }
                  )}
                  processing={busy}
                  disabled={!open || !!pendingSaved || blocked}
                />
                {blocked ? (
                  <p id={reason} className="text-[13px] text-muted-foreground">
                    {m.t(
                      requires.length > 1
                        ? "errors.customer_email_required"
                        : requires[0] === "username"
                          ? "errors.ccbill_username_required"
                          : "errors.ccbill_email_required"
                    )}
                  </p>
                ) : null}
              </form>
            )
          })}
          {revealed.length > 0 ? (
            <div
              className={cn(
                "grid gap-2",
                cardPsps.length > 0 || saved.length > 0
                  ? "border-t border-border pt-4"
                  : undefined
              )}
            >
              {cardPsps.length > 0 || saved.length > 0 ? (
                <p className="text-[13px] text-muted-foreground">
                  {m.t("checkout.cardNotWorking")}
                </p>
              ) : null}
              {revealed.map((item) => {
                // A CCBill page names the customer; one it cannot name yet
                // says what to add first.
                const requires =
                  options.find((option) => option.psp_id === item.psp_id)
                    ?.requires ?? []
                const blocked = requires.length > 0
                const reason = `${item.psp_id}-requires`
                return (
                  <React.Fragment key={item.psp_id}>
                    <button
                      type="button"
                      className="h-9 rounded-md border border-border text-sm disabled:cursor-not-allowed disabled:opacity-60"
                      disabled={busy || !open || !!pendingSaved || blocked}
                      aria-describedby={blocked ? reason : undefined}
                      onClick={() =>
                        void pay(async () => ({
                          return_url: returnUrl ?? pageURL(),
                          psp_id: item.psp_id,
                        }))
                      }
                    >
                      {m.t("checkout.payWith", { name: item.display_name })}
                    </button>
                    {blocked ? (
                      <p id={reason} className="text-[13px] text-muted-foreground">
                        {m.t(
                          requires.length > 1
                            ? "errors.customer_email_required"
                            : requires[0] === "username"
                              ? "errors.ccbill_username_required"
                              : "errors.ccbill_email_required"
                        )}
                      </p>
                    ) : null}
                  </React.Fragment>
                )
              })}
            </div>
          ) : null}
          {solana && tokens.length > 0 ? (
            <div className="grid gap-2 border-t border-border pt-4">
              {tokens.map((token) => (
                <button
                  key={token.symbol}
                  type="button"
                  className="h-9 rounded-md border border-border text-sm"
                  disabled={busy || !open || !!pendingSaved}
                  onClick={() =>
                    void pay(async () => ({
                      token_symbol: token.symbol,
                      psp_id: solana.psp_id,
                    }))
                  }
                >
                  {m.t("checkout.payWithSolana", { token: token.symbol })}
                </button>
              ))}
            </div>
          ) : null}
          {error ? (
            <p role="alert" className="text-sm text-destructive">
              {error}
            </p>
          ) : null}
        </div>
      )}
    </div>
  )
}
