import { useEffect, useMemo, useRef, useState, type ReactNode } from "react"
import {
  BillingProvider,
  CheckoutPayment,
  PAYMENT_COMPLETE_MESSAGE,
  PAYMENT_RESIZE_MESSAGE,
  InvoicePayment,
  SUPPORTED_LANGUAGES,
  createBillingClient,
  normalizeLanguage,
  useMessages,
} from "@openrails/billing-ui"
import {
  isBillingError,
  type CheckoutSession,
  type CustomerConfig,
  type Invoice,
  type PortalFailureDriver,
  type PortalFailureReason,
  type PortalFailureSurface,
  type PublicConfig,
} from "@openrails/billing-ui/client"

import { paymentPageFetch } from "./api"
import { CaptchaPrompt, captchaFetch } from "./captcha"

type Ended = "not_found" | "expired" | "void" | "unavailable"
type Payable = Invoice | CheckoutSession

type State =
  | { kind: "loading" }
  | { kind: "ended"; reason: Ended }
  | { kind: "ready"; config: PublicConfig; customer: CustomerConfig; payable: Payable }

// Paid, or with the provider (Stripe redirects on a complete session even
// while an asynchronous payment settles): standalone pages send the customer
// back to the merchant, who fulfils on invoice.paid, never on this redirect.
// Embedded pages keep CheckoutPayment/InvoicePayment mounted while processing
// so it keeps polling until the payment completes or declines to retry.
const completed = (payable: Payable) =>
  payable.status === "paid" || payable.status === "complete"

const settled = (payable: Payable) =>
  completed(payable) || payable.payment.status === "processing"

const pageSettled = (payable: Payable, isEmbedded: boolean) =>
  isEmbedded ? completed(payable) : settled(payable)

const isCheckout = (payable: Payable): payable is CheckoutSession => "invoice_id" in payable

const isSupportedLanguage = (tag: string): boolean =>
  (SUPPORTED_LANGUAGES as readonly string[]).includes(normalizeLanguage(tag) ?? "")

// The page speaks the host's requested language (?lang=...) when valid, else
// the browser's first language billing-ui has; with none of them, English.
// The full tag stays for dates and amounts (de-AT, not de).
export function resolveLanguage(
  search: string = typeof window !== "undefined" ? window.location.search : "",
  languages: readonly string[] = (typeof navigator !== "undefined" ? navigator.languages : undefined) ?? []
): string | undefined {
  const requested = new URLSearchParams(search).get("lang")?.trim()
  if (requested && isSupportedLanguage(requested)) return requested
  return languages.find(isSupportedLanguage)
}

export const language = resolveLanguage()

// An embedded payment page runs in the merchant's frame; opened on its own it
// behaves as a hosted one.
const isFramed = () => window.parent !== window

// tellFrame posts to the page framing this one, only on the merchant's
// registered origins (never "*").
const tellFrame = (origins: string[], message: Record<string, unknown>) => {
  for (const origin of origins) window.parent.postMessage(message, origin)
}

export function App({ payableId, secret }: { payableId: string; secret: string | null }) {
  const m = useMessages()
  const config = useRef<PublicConfig | null>(null)
  // billing-ui's client: every call carries the secret, and a pay the server
  // challenges is resent with the customer's captcha token.
  const client = useMemo(
    () => (secret ? createBillingClient({ baseUrl: "/v1", fetch: captchaFetch(paymentPageFetch(secret), () => config.current?.captcha) }) : null),
    [secret]
  )
  const [state, setState] = useState<State>(() => (secret ? { kind: "loading" } : { kind: "ended", reason: "not_found" }))
  const framed = isFramed()
  const embedded = state.kind === "ready" && framed && state.payable.embedded
  const surface: PortalFailureSurface = state.kind === "ready" ? (embedded ? "embedded" : "pay_url") : framed ? "embedded" : "pay_url"
  const surfaceRef = useRef(surface)
  useEffect(() => {
    surfaceRef.current = surface
  }, [surface])
  const reportedFailures = useRef(new Set<string>())
  const reportFailure = useMemo(
    () => (driver: PortalFailureDriver, reason: PortalFailureReason) => {
      if (!client) return
      const key = `${driver}:${reason}`
      if (reportedFailures.current.has(key)) return
      reportedFailures.current.add(key)
      void client.reportPortalFailure({
        payable_id: payableId,
        surface: surfaceRef.current,
        driver,
        reason,
      })
    },
    [client, payableId]
  )

  useEffect(() => {
    if (!client) return
    const onViolation = (event: SecurityPolicyViolationEvent) => {
      const directive = (event.effectiveDirective || event.violatedDirective || "").toLowerCase()
      if (
        directive.startsWith("script-src") ||
        directive.startsWith("frame-src") ||
        directive.startsWith("connect-src")
      ) {
        reportFailure("page", "csp_blocked")
      }
    }
    window.addEventListener("securitypolicyviolation", onViolation)
    return () => window.removeEventListener("securitypolicyviolation", onViolation)
  }, [client, reportFailure])

  useEffect(() => {
    if (!client) return
    const abort = new AbortController()
    // The deployment's configuration and the payable's merchant: the secret
    // reads both, once, for the page and the payment form.
    const readPayable = payableId.startsWith("cs_")
      ? client.getCheckoutSession(payableId, abort.signal)
      : client.getInvoice(payableId, abort.signal)
    Promise.all([client.getConfig(abort.signal), client.getCustomerConfig(abort.signal), readPayable]).then(
      ([loaded, customer, payable]) => {
        config.current = loaded
        setState({ kind: "ready", config: loaded, customer, payable })
      },
      (err: unknown) => {
        if (abort.signal.aborted) return
        const code = isBillingError(err) ? err.code : ""
        if (code !== "pay_url_expired" && code !== "pay_url_not_found") {
          if (!isBillingError(err) || err.type === "local" || err.status >= 500) {
            reportFailure("page", "page_boot_failed")
          }
        }
        setState({ kind: "ended", reason: code === "pay_url_expired" ? "expired" : code === "pay_url_not_found" ? "not_found" : "unavailable" })
      }
    )
    return () => abort.abort()
  }, [client, payableId, reportFailure])

  // The frame sizes itself to the page, so the page never scrolls inside it.
  useEffect(() => {
    document.documentElement.classList.toggle("framed", embedded)
  }, [embedded])
  const origins = state.kind === "ready" ? state.customer.merchant.embed_origins : []
  const [finished, setFinished] = useState<Payable>()
  const done = (payable: Payable) => {
    if (!isCheckout(payable) && !payable.pay_url_expires_at) return
    if (embedded) {
      if (!completed(payable)) return
      setFinished(payable)
      const identity = isCheckout(payable)
        ? { checkout_session_id: payable.id, invoice_id: payable.invoice_id }
        : { invoice_id: payable.id }
      tellFrame(origins, { type: PAYMENT_COMPLETE_MESSAGE, ...identity, success_url: payable.success_url ?? null })
      return
    }
    // A customer's own pay URL returns nowhere: the page says it is paid.
    if (payable.success_url) window.location.replace(payable.success_url)
    else setFinished(payable)
  }
  useEffect(() => {
    if (state.kind === "ready" && pageSettled(state.payable, embedded)) done(state.payable)
  }, [state])
  // The frame follows the page's height.
  useEffect(() => {
    if (!embedded) return
    const report = () => tellFrame(origins, { type: PAYMENT_RESIZE_MESSAGE, height: document.documentElement.scrollHeight })
    const observer = new ResizeObserver(report)
    observer.observe(document.body)
    report()
    return () => observer.disconnect()
  }, [embedded, origins.join(" ")])

  if (state.kind === "loading") return <Shell><p className="muted">{m.t("payPage.loading")}</p></Shell>
  if (state.kind === "ended") return <Shell><Notice reason={state.reason} /></Shell>

  const { customer, payable } = state
  const merchant = customer.merchant
  const leaving = !embedded && !!payable.success_url
  const form = {
    client: client!,
    savedPaymentMethods: payable.saved_payment_methods,
    wallets: true,
    surface,
    onSettled: done,
  }
  return (
    <Shell
      merchant={merchant.display_name}
      logo={merchant.logo_url ?? undefined}
      back={embedded ? undefined : (payable.cancel_url ?? undefined)}
    >
      {payable.status === "void" || payable.status === "expired" ? (
        <Notice reason={payable.status} />
      ) : pageSettled(payable, embedded) || finished ? (
        <p className="muted" role="status">
          {leaving
            ? merchant.display_name
              ? m.t("payPage.returning", { merchant: merchant.display_name })
              : m.t("payPage.returningToMerchant")
            : (finished ?? payable).payment.status === "processing"
              ? m.t("payPage.processing")
              : m.t("payPage.complete")}
        </p>
      ) : (
        <BillingProvider client={client!} config={state.config} customerConfig={customer} language={language}>
          {isCheckout(payable) ? (
            <CheckoutPayment sessionId={payable.id} session={payable} {...form} />
          ) : (
            <InvoicePayment invoiceId={payable.id} invoice={payable} {...form} />
          )}
          <CaptchaPrompt onFailure={() => reportFailure("captcha", "captcha_failed")} />
        </BillingProvider>
      )}
    </Shell>
  )
}

const notices = {
  not_found: "payPage.linkNotFound",
  expired: "payPage.linkExpired",
  void: "payPage.invoiceVoid",
  unavailable: "payPage.unavailable",
} as const

function Notice({ reason }: { reason: Ended }) {
  const m = useMessages()
  return (
    <p className="notice" role="status">
      {m.t(notices[reason])}
    </p>
  )
}

function Shell({
  merchant,
  logo,
  back,
  children,
}: {
  merchant?: string
  logo?: string
  back?: string
  children: ReactNode
}) {
  const m = useMessages()
  return (
    <main className="payment">
      <header>
        {back && (
          <a className="back" href={back} rel="noreferrer">
            ← {m.t("payPage.back")}
          </a>
        )}
        {logo && <img className="logo" src={logo} alt="" referrerPolicy="no-referrer" />}
        {merchant && <h1>{merchant}</h1>}
      </header>
      {children}
      <footer>
        <a href="https://openrails.app" target="_blank" rel="noreferrer">
          {m.t("payPage.poweredBy")}
        </a>
      </footer>
    </main>
  )
}
