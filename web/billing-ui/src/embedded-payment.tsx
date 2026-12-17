// An invoice's pay URL framed on the merchant's own page, as Stripe's
// embedded Checkout: the invoice's pay URL (embedded) in an
// iframe the checkout origin allows only on the merchant's registered origins.
// The framed page reports its height and the invoice's completion, and only
// messages from the pay URL's origin and this iframe are heard. Fulfil
// on invoice.paid, never on the completion message.
import * as React from "react"

import { useMessages } from "./i18n/context"
import { useUiSettings } from "./scope-context"

/** The framed page's message when a payment has been accepted. */
export const PAYMENT_COMPLETE_MESSAGE = "openrails.payment.complete"
/** The framed page's message when its height changes. */
export const PAYMENT_RESIZE_MESSAGE = "openrails.payment.resize"

export type EmbeddedPaymentCompletion =
  | { invoiceId: string; checkoutSessionId?: never; successUrl: string }
  | { invoiceId: string | null; checkoutSessionId: string; successUrl: string }

export interface EmbeddedPaymentProps {
  /** The invoice or checkout's pay URL, including its fragment secret. */
  url: string
  /**
   * Called once the invoice completes. Without it the page goes to the
   * invoice's success_url, if it has one.
   */
  onComplete?: (completion: EmbeddedPaymentCompletion) => void
  /** Called once when the pay page never loads (no message from the frame). */
  onLoadFailure?: () => void
  /** Optional BCP 47 locale tag passed to the framed pay page (`?lang=...`); defaults to `BillingProvider`'s locale. */
  locale?: string
  title?: string
  className?: string
}

// The pay page posts its height on mount; silence this long means it failed.
const LOAD_TIMEOUT_MS = 12_000

export function EmbeddedPayment(props: EmbeddedPaymentProps) {
  return <PaymentFrame key={props.url} {...props} />
}

function PaymentFrame({
  url,
  locale,
  onComplete,
  onLoadFailure,
  title,
  className,
}: EmbeddedPaymentProps) {
  const { t } = useMessages()
  const { locale: uiLocale } = useUiSettings()
  const resolvedLocale = (locale ?? uiLocale)?.trim() || undefined
  const resolvedTitle = title ?? t("embeddedPayment.title")
  const frame = React.useRef<HTMLIFrameElement>(null)
  const [height, setHeight] = React.useState<number>()
  const [attempt, setAttempt] = React.useState(0)
  const [loaded, setLoaded] = React.useState(false)
  const [failed, setFailed] = React.useState(false)
  const reported = React.useRef(false)
  const failure = React.useRef(onLoadFailure)
  React.useEffect(() => {
    failure.current = onLoadFailure
  })
  const completed = React.useRef(onComplete)
  React.useEffect(() => {
    completed.current = onComplete
  })
  const destination = React.useMemo(() => {
    try {
      const parsed = new URL(url)
      const payableId = /^\/pay\/([^/]+)$/.exec(parsed.pathname)?.[1]
      if (
        (parsed.protocol !== "https:" && parsed.protocol !== "http:") ||
        !payableId
      ) {
        return null
      }
      if (resolvedLocale && !parsed.searchParams.has("lang")) {
        parsed.searchParams.set("lang", resolvedLocale)
      }
      return { origin: parsed.origin, payableId, src: parsed.toString() }
    } catch {
      return null
    }
  }, [url, resolvedLocale])
  const origin = destination?.origin
  const payableId = destination?.payableId

  React.useEffect(() => {
    if (!origin || !payableId) return
    let done = false
    const heard = (event: MessageEvent) => {
      if (
        event.origin !== origin ||
        !frame.current ||
        event.source !== frame.current.contentWindow
      )
        return
      const data: unknown = event.data
      if (!data || typeof data !== "object") return
      setLoaded(true)
      const message = data as Record<string, unknown>
      if (
        message.type === PAYMENT_RESIZE_MESSAGE &&
        typeof message.height === "number" &&
        message.height > 0 &&
        message.height < 20_000
      ) {
        setHeight(Math.ceil(message.height))
        return
      }
      if (message.type !== PAYMENT_COMPLETE_MESSAGE || done) return
      const successUrl =
        typeof message.success_url === "string" ? message.success_url : ""
      let completion: EmbeddedPaymentCompletion
      if (payableId.startsWith("cs_")) {
        if (message.checkout_session_id !== payableId ||
          (message.invoice_id !== null && typeof message.invoice_id !== "string"))
          return
        completion = { checkoutSessionId: payableId, invoiceId: message.invoice_id, successUrl }
      } else {
        if (message.invoice_id !== payableId) return
        completion = { invoiceId: payableId, successUrl }
      }
      done = true
      if (completed.current)
        completed.current(completion)
      else if (/^https?:\/\//i.test(successUrl))
        window.location.assign(successUrl)
    }
    window.addEventListener("message", heard)
    return () => window.removeEventListener("message", heard)
  }, [origin, payableId])

  React.useEffect(() => {
    if (!origin || loaded || failed) return
    const timer = window.setTimeout(() => {
      setFailed(true)
      if (!reported.current) {
        reported.current = true
        failure.current?.()
      }
    }, LOAD_TIMEOUT_MS)
    return () => window.clearTimeout(timer)
  }, [origin, loaded, failed, attempt])

  if (!destination) return null
  if (failed)
    return (
      <div role="alert" className="grid gap-3 p-6 text-center">
        <p className="text-sm font-medium text-foreground">
          {t("embeddedPayment.loadErrorTitle")}
        </p>
        <p className="text-sm text-muted-foreground">
          {t("embeddedPayment.loadErrorDescription")}
        </p>
        <button
          type="button"
          className="mx-auto rounded-md border border-input px-4 py-2 text-sm"
          onClick={() => {
            setFailed(false)
            setAttempt((n) => n + 1)
          }}
        >
          {t("common.retry")}
        </button>
      </div>
    )
  return (
    <>
      {loaded ? null : (
        <p className="p-6 text-center text-sm text-muted-foreground">
          {t("embeddedPayment.loading")}
        </p>
      )}
      <iframe
        key={attempt}
        ref={frame}
        src={destination.src}
        title={resolvedTitle}
        className={className}
        scrolling="no"
        allow="payment *; publickey-credentials-get *; publickey-credentials-create *"
        style={{
          border: 0,
          width: "100%",
          height: loaded ? (height ?? 640) : 0,
          visibility: loaded ? "visible" : "hidden",
        }}
      />
    </>
  )
}
