import type { z } from "zod"

import {
  BillingError,
  isBillingError,
  localError,
  readBillingError,
  toBillingError,
  transportFailure,
} from "./errors"
import { OPENRAILS_CURRENCY_SCALES } from "./generated/currencies"
import type * as wire from "./generated/wire"
import { isTokenSource } from "./token-source"
import {
  accountSchema,
  customerConfigSchema,
  customerEntitlementSchema,
  customerLimitSchema,
  lowBalanceLineSchema,
  publicConfigSchema,
  listPageSchema,
  invoiceSchema,
  checkoutPreviewSchema,
  checkoutSessionSchema,
  collectionAttemptSchema,
  cartSchema,
  paymentMethodSchema,
  paymentSchema,
  subscriptionSchema,
  subscriptionChangeOptionSchema,
  subscriptionChangePreviewSchema,
  subscriptionChangeSchema,
  usageSchema,
  usageSeriesSchema,
  type Account,
  type CustomerConfig,
  type CustomerEntitlement,
  type CustomerLimit,
  type LowBalanceLine,
  type PublicConfig,
  type CurrencyScales,
  type ListPage,
  type NewCard,
  type CardCaptureReference,
  type NextAction,
  type Cart,
  type CheckoutPreview,
  type CheckoutSession,
  type Invoice,
  type CollectionAttempt,
  type InvoicePaymentInput,
  type Payment,
  type PaymentMethod,
  type Subscription,
  type SubscriptionChange,
  type SubscriptionChangeOption,
  type SubscriptionChangePreview,
  type Usage,
  type UsageSeries,
} from "./types"

export interface BillingClientOptions {
  /** OpenRails embedded mount. Default "/billing/v1". */
  baseUrl?: string
  /**
   * Transport. Pass an authenticating fetch (auth-ui's `client.authFetch`)
   * or combine the default with `getToken`.
   */
  fetch?: (input: string, init: RequestInit) => Promise<Response>
  /**
   * The customer's access token, sent as the bearer of every request but
   * the public read (`getConfig`); omit when `fetch` authenticates. A
   * `tokenSource` keeps it fresh: a call answered 401
   * `credential_expired` is then retried once with a new token.
   */
  getToken?: () =>
    string | null | undefined | Promise<string | null | undefined>
  /**
   * Sent as Accept-Language: the language the checkout is shown in, which
   * an invoice records. Default: the `locale` of the `BillingProvider` the
   * client is given to, else the browser's own header.
   */
  language?: () => string | null | undefined
  /**
   * Extra or overriding currency scales (code -> native-unit decimals). The
   * pinned OpenRails registry is built in; `/me` amounts carry no scale.
   */
  currencies?: CurrencyScales
}

export interface ListOptions {
  limit?: number
  offset?: number
  /** A cursor list's next page: the previous page's `next_cursor`. */
  cursor?: string
  signal?: AbortSignal
}

/**
 * A subscription change: another price of its tier group, other seats of a
 * per-seat price, or both. A quantity for a price that is not per seat is
 * refused (`quantity_not_allowed`).
 */
export interface SubscriptionChangeInput {
  priceId?: string
  quantity?: number
}

export interface CursorOptions {
  limit?: number
  cursor?: string | null
  signal?: AbortSignal
}

/**
 * A page of the customer's usage report in `currency`, grouped by `groupBy`
 * (event type by default), over the days of `timezone` (an IANA zone; the
 * merchant's accounting zone when left out). `from` and `to` are RFC 3339 or
 * a date; left out, the month before now, or with `cursor` the window of the
 * page it came from. `limit` is at most 1,000 groups (default 100).
 */
export interface UsageOptions extends CursorOptions {
  currency: string
  groupBy?: UsageGroupBy
  timezone?: string
  from?: string
  to?: string
}

export type UsageGroupBy = "event_type" | "invoker" | "meter"
export type UsageInterval = "hour" | "day" | "week" | "month"

/** At most this many buckets a usage series answers (a month by hour fits). */
export const MAX_USAGE_BUCKETS = 1000

/**
 * The customer's usage in `currency` over time: one bucket per `interval` of
 * `timezone`'s calendar (the merchant's accounting zone when left out) over
 * [`from`, `to`), widened to whole buckets; left out, the month before now.
 * More than `MAX_USAGE_BUCKETS` buckets is refused, `too_many_buckets`.
 */
export interface UsageSeriesOptions {
  currency: string
  interval: UsageInterval
  timezone?: string
  groupBy?: UsageGroupBy
  from?: string
  to?: string
  signal?: AbortSignal
}

/**
 * Signs and submits a base64 transaction with the customer's wallet and
 * returns its signature. Throw `WalletRejectedError` when the user declines.
 */
export type SendSolanaTransaction = (
  transactionBase64: string
) => Promise<string>

export class WalletRejectedError extends Error {
  constructor(message = "The wallet request was declined.") {
    super(message)
    this.name = "WalletRejectedError"
  }
}

export const CANCEL_REASON_MIN = 4
export const CANCEL_REASON_MAX = 500

/** A next action the customer's wallet completes. */
export const isWalletAction = (next: NextAction | null | undefined): boolean =>
  next?.type === "solana_sign_transactions" && !!next.transactions?.length

/**
 * Signs and sends a `solana_sign_transactions` next action's transactions in
 * order and returns the last signature, the value the action is repeated
 * with. A declined prompt is a local `wallet_rejected` error.
 */
export async function signWalletAction(
  next: NextAction,
  sendTransaction: SendSolanaTransaction
): Promise<string> {
  let signature = ""
  for (const transaction of next.transactions ?? []) {
    try {
      signature = await sendTransaction(transaction)
    } catch (err) {
      if (isWalletRejection(err))
        throw localError("wallet_rejected", "The wallet request was declined.")
      throw err
    }
    if (!signature)
      throw localError(
        "wallet_no_signature",
        "The wallet returned no signature."
      )
  }
  if (!signature)
    throw localError("wallet_no_signature", "The wallet returned no signature.")
  return signature
}

type Query = Record<string, string | number | boolean | string[] | undefined>

interface RequestOptions {
  method?: string
  query?: Query
  body?: unknown
  signal?: AbortSignal
  headers?: Record<string, string>
  /** A public route: it reads no credential, so none is sent. */
  public?: boolean
}

/** Total wait a GET may spend on its one retry. */
export const RETRY_BUDGET_MS = 2_000
const RETRY_DELAY_MS = 300

// The wait before retrying a GET answered with res, or null if it is final.
function retryDelay(res: Response): number | null {
  const retryAfter = parseRetryAfter(res.headers.get("Retry-After"))
  switch (res.status) {
    case 429:
      return retryAfter
    case 503:
      return retryAfter ?? RETRY_DELAY_MS
    case 502:
    case 504:
      return RETRY_DELAY_MS
    default:
      return null
  }
}

function parseRetryAfter(value: string | null): number | null {
  if (!value) return null
  if (/^\d+$/.test(value.trim())) return Number(value.trim()) * 1000
  const at = Date.parse(value)
  return Number.isNaN(at) ? null : Math.max(0, at - Date.now())
}

function pause(ms: number, signal?: AbortSignal): Promise<number> {
  return new Promise((resolve, reject) => {
    if (signal?.aborted) return reject(signal.reason)
    const timer = setTimeout(() => {
      signal?.removeEventListener("abort", abort)
      resolve(ms)
    }, ms)
    const abort = () => {
      clearTimeout(timer)
      reject(signal?.reason)
    }
    signal?.addEventListener("abort", abort, { once: true })
  })
}

/**
 * An invoice request's answer. `error` is set when the payment failed: the
 * invoice is open again and its `payment.last_payment_error` says why.
 */
export interface InvoiceResult {
  invoice: Invoice
  error?: BillingError
}

export interface CheckoutSessionResult {
  session: CheckoutSession
  error?: BillingError
}

interface PaymentInput {
  payment: InvoicePaymentInput
  expectedTotal: string
  reusable?: boolean
  idempotencyKey: string
}

function paymentRequest(input: PaymentInput): RequestOptions {
  return {
    method: "POST",
    body: {
      payment: input.payment,
      expected_total: input.expectedTotal,
      ...(input.reusable === undefined ? {} : { reusable: input.reusable }),
    },
    headers: { "Idempotency-Key": input.idempotencyKey },
  }
}

export function createBillingClient(options: BillingClientOptions = {}) {
  const base = (options.baseUrl ?? "/billing/v1").replace(/\/+$/, "")
  const doFetch =
    options.fetch ?? ((input: string, init: RequestInit) => fetch(input, init))
  const currencies = normalizeScales({
    ...OPENRAILS_CURRENCY_SCALES,
    ...options.currencies,
  })

  function url(path: string, query?: Query): string {
    const qs = new URLSearchParams()
    for (const [k, v] of Object.entries(query ?? {}))
      if (Array.isArray(v)) for (const item of v) qs.append(k, item)
      else if (v !== undefined && v !== "") qs.set(k, String(v))
    const q = qs.toString()
    return `${base}${path}${q ? `?${q}` : ""}`
  }

  async function send(
    path: string,
    opts: RequestOptions = {}
  ): Promise<Response> {
    const headers = new Headers({ Accept: "application/json", ...opts.headers })
    if (opts.body !== undefined) headers.set("Content-Type", "application/json")
    let token = opts.public ? undefined : await options.getToken?.()
    if (token) headers.set("Authorization", `Bearer ${token}`)
    const lang = options.language ? options.language() : uiLanguage
    if (lang) headers.set("Accept-Language", lang)
    const method = opts.method ?? "GET"
    const init = {
      method,
      headers,
      body: opts.body === undefined ? undefined : JSON.stringify(opts.body),
      signal: opts.signal,
    }
    // Only a GET is retried: once, on a network error or 502/503/504 (and a
    // 429 that names its wait), within RETRY_BUDGET_MS. Writes never are.
    const retries = method === "GET" ? 1 : 0
    let waited = 0
    let renewed = false
    for (let attempt = 0; ; attempt++) {
      let res: Response
      try {
        res = await doFetch(url(path, opts.query), init)
      } catch (cause) {
        const delay = RETRY_DELAY_MS
        if (
          attempt >= retries ||
          opts.signal?.aborted ||
          !(cause instanceof TypeError) ||
          waited + delay > RETRY_BUDGET_MS
        )
          throw opts.signal?.aborted || !transportFailure(cause)
            ? cause
            : toBillingError(cause)
        waited += await pause(delay, opts.signal)
        continue
      }
      if (res.ok) return res
      // The gate refused an expired token before the route ran: any call,
      // a write too, is sent once more with the source's next token.
      if (
        res.status === 401 &&
        token &&
        !renewed &&
        isTokenSource(options.getToken)
      ) {
        const refusal = await readBillingError(res)
        if (refusal.code !== "credential_expired") throw refusal
        options.getToken.invalidate(token)
        token = await options.getToken()
        headers.set("Authorization", `Bearer ${token}`)
        renewed = true
        attempt--
        continue
      }
      const delay = retryDelay(res)
      if (
        attempt >= retries ||
        delay === null ||
        waited + delay > RETRY_BUDGET_MS
      )
        throw await readBillingError(res)
      await res.body?.cancel().catch(() => undefined)
      waited += await pause(delay, opts.signal)
    }
  }

  async function json<S extends z.ZodType>(
    schema: S,
    path: string,
    opts?: RequestOptions
  ): Promise<z.output<S>> {
    const res = await send(path, opts)
    let body: unknown
    try {
      body = await res.json()
    } catch {
      throw localError("invalid_response", `${path}: body is not JSON`)
    }
    const parsed = schema.safeParse(body)
    if (!parsed.success)
      throw localError(
        "invalid_response",
        `${path}: ${parsed.error.issues[0]?.path.join(".")} ${parsed.error.issues[0]?.message}`
      )
    return parsed.data
  }

  const id = (value: string) => encodeURIComponent(value)
  const subscriptionPage = listPageSchema(subscriptionSchema)
  const methodPage = listPageSchema(paymentMethodSchema)
  const paymentPage = listPageSchema(paymentSchema)
  const invoicePage = listPageSchema(invoiceSchema)
  const checkoutPage = listPageSchema(checkoutSessionSchema)
  const entitlementPage = listPageSchema(customerEntitlementSchema)
  const limitPage = listPageSchema(customerLimitSchema)
  const changeOptionPage = listPageSchema(subscriptionChangeOptionSchema)
  const cursorQuery = (opts: CursorOptions, limit: number) => ({
    limit: opts.limit ?? limit,
    cursor: opts.cursor ?? undefined,
  })

  // An invoice answer: the invoice, or a failed payment's 402 with it.
  async function invoiceResult(
    path: string,
    opts: RequestOptions
  ): Promise<InvoiceResult> {
    try {
      return { invoice: await json(invoiceSchema, path, opts) }
    } catch (cause) {
      if (isBillingError(cause) && cause.status === 402 && cause.invoice) {
        const invoice = invoiceSchema.safeParse(cause.invoice)
        if (invoice.success) return { invoice: invoice.data, error: cause }
      }
      throw cause
    }
  }

  async function checkoutSessionResult(
    path: string,
    opts: RequestOptions
  ): Promise<CheckoutSessionResult> {
    try {
      return { session: await json(checkoutSessionSchema, path, opts) }
    } catch (cause) {
      if (isBillingError(cause) && cause.status === 402 && cause.checkoutSession) {
        const session = checkoutSessionSchema.safeParse(cause.checkoutSession)
        if (session.success) return { session: session.data, error: cause }
      }
      throw cause
    }
  }

  // The BillingProvider's locale, when the client names no language.
  let uiLanguage: string | undefined

  const client = {
    baseUrl: base,

    /** Sets the language sent when `language` is not given (BillingProvider's `locale`). */
    setLanguage(locale: string | undefined) {
      uiLanguage = locale
    },

    /** Prepares a checkout from selected lines or the current cart. */
    createCheckoutSession(input: {
      lines?: { price_id: string; quantity?: number; amount?: string }[]
      cart?: boolean
      expectedTotal?: string
      payUrl?: wire.MyInvoicePayURLParams
      attribution?: Partial<wire.InvoiceAttribution>
      idempotencyKey: string
    }): Promise<CheckoutSession> {
      return json(checkoutSessionSchema, "/me/checkout-sessions", {
        method: "POST",
        body: {
          ...(input.cart ? { cart: true } : { lines: input.lines ?? [] }),
          expected_total: input.expectedTotal,
          pay_url: input.payUrl,
          attribution: input.attribution,
        },
        headers: { "Idempotency-Key": input.idempotencyKey },
      })
    },

    getCheckoutSession(sessionId: string, signal?: AbortSignal): Promise<CheckoutSession> {
      return json(checkoutSessionSchema, `/me/checkout-sessions/${id(sessionId)}`, { signal })
    },

    previewCheckoutSession(input: {
      lines?: { price_id: string; quantity?: number; amount?: string }[]
      cart?: boolean
      signal?: AbortSignal
    }): Promise<CheckoutPreview> {
      return json(checkoutPreviewSchema, "/me/checkout-sessions/preview", {
        method: "POST",
        body: input.cart ? { cart: true } : { lines: input.lines ?? [] },
        signal: input.signal,
      })
    },

    listCheckoutSessions(opts: CursorOptions & {
      status?: CheckoutSession["status"]
      origin?: CheckoutSession["origin"]
    } = {}): Promise<ListPage<CheckoutSession>> {
      return json(checkoutPage, "/me/checkout-sessions", {
        query: { ...cursorQuery(opts, 20), status: opts.status, origin: opts.origin },
        signal: opts.signal,
      })
    },

    getCheckoutSessionCollectionAttempt(
      sessionId: string,
      idempotencyKey: string,
      signal?: AbortSignal
    ): Promise<CollectionAttempt> {
      return json(
        collectionAttemptSchema,
        `/me/checkout-sessions/${id(sessionId)}/collection-attempt`,
        { headers: { "Idempotency-Key": idempotencyKey }, signal }
      )
    },

    payCheckoutSession(sessionId: string, input: PaymentInput): Promise<CheckoutSessionResult> {
      return checkoutSessionResult(
        `/me/checkout-sessions/${id(sessionId)}/pay`,
        paymentRequest(input)
      )
    },

    confirmCheckoutSession(
      sessionId: string,
      input?: { signature?: string; signal?: AbortSignal }
    ): Promise<CheckoutSessionResult> {
      return checkoutSessionResult(`/me/checkout-sessions/${id(sessionId)}/confirm`, {
        method: "POST",
        body: input?.signature ? { signature: input.signature } : {},
        signal: input?.signal,
      })
    },

    expireCheckoutSession(sessionId: string): Promise<CheckoutSession> {
      return json(checkoutSessionSchema, `/me/checkout-sessions/${id(sessionId)}/expire`, {
        method: "POST",
      })
    },

    async reportCheckoutPayURLFailure(sessionId: string): Promise<void> {
      await send(`/me/checkout-sessions/${id(sessionId)}/pay-url-failure`, {
        method: "POST",
      })
    },

    /** One page of the customer's subscriptions, newest first. */
    listSubscriptions(
      opts: CursorOptions & { status?: string } = {}
    ): Promise<ListPage<Subscription>> {
      return json(subscriptionPage, "/me/subscriptions", {
        query: { status: opts.status ?? "all", ...cursorQuery(opts, 100) },
        signal: opts.signal,
      })
    },

    /** Includes `recovery` (list rows do not). */
    getSubscription(
      subscriptionId: string,
      signal?: AbortSignal
    ): Promise<Subscription> {
      return json(
        subscriptionSchema,
        `/me/subscriptions/${id(subscriptionId)}`,
        {
          signal,
        }
      )
    },

    /**
     * Cancels at period end without a wallet. `revokeOnChain` also requests
     * an optional Solana wallet step in `next_action`; the local cancellation
     * is already effective. Complete the step and repeat with `signature`.
     */
    cancelSubscription(
      subscriptionId: string,
      input: { reason: string; revokeOnChain?: boolean; signature?: string }
    ): Promise<Subscription> {
      return json(
        subscriptionSchema,
        `/me/subscriptions/${id(subscriptionId)}/cancel`,
        {
          method: "POST",
          body: {
            reason: input.reason.trim(),
            revoke_on_chain: input.revokeOnChain,
            signature: input.signature,
          } satisfies wire.CustomerCancelSubscriptionParams,
        }
      )
    },

    /** Undoes a scheduled cancel before the period ends. */
    resumeSubscription(subscriptionId: string): Promise<Subscription> {
      return json(
        subscriptionSchema,
        `/me/subscriptions/${id(subscriptionId)}/resume`,
        { method: "POST", body: {} }
      )
    },

    /** Gives the subscription its own card; `null` makes it follow the default. */
    setSubscriptionPaymentMethod(
      subscriptionId: string,
      paymentMethodId: string | null
    ): Promise<Subscription> {
      return json(
        subscriptionSchema,
        `/me/subscriptions/${id(subscriptionId)}/payment-method`,
        {
          method: "PUT",
          body: {
            payment_method_id: paymentMethodId,
          } satisfies wire.SetSubscriptionPaymentMethodParams,
        }
      )
    },

    /**
     * The prices the subscription can change to now, ranked, each with the
     * change's preview. A subscription that cannot change answers why.
     */
    listSubscriptionChangeOptions(
      subscriptionId: string,
      signal?: AbortSignal
    ): Promise<ListPage<SubscriptionChangeOption>> {
      return json(
        changeOptionPage,
        `/me/subscriptions/${id(subscriptionId)}/change/options`,
        { signal }
      )
    },

    /** What `changeSubscription` would charge now and at the next renewal. */
    previewSubscriptionChange(
      subscriptionId: string,
      change: SubscriptionChangeInput,
      signal?: AbortSignal
    ): Promise<SubscriptionChangePreview> {
      return json(
        subscriptionChangePreviewSchema,
        `/me/subscriptions/${id(subscriptionId)}/change/preview`,
        {
          method: "POST",
          body: {
            price_id: change.priceId,
            quantity: change.quantity,
          } satisfies wire.PreviewSubscriptionChangeParams,
          signal,
        }
      )
    },

    /**
     * Reads the provider for a change awaiting the customer, after they
     * completed its `next_action` (the issuer's authentication), and answers
     * the change as it now stands.
     */
    confirmSubscriptionChange(
      subscriptionId: string
    ): Promise<SubscriptionChange> {
      return json(
        subscriptionChangeSchema,
        `/me/subscriptions/${id(subscriptionId)}/confirm`,
        { method: "POST", body: {} }
      )
    },

    /**
     * Moves the subscription to another price of its tier group, to other
     * seats of a per-seat price, or both. An upgrade and more seats charge
     * the saved card now; a downgrade and fewer seats apply at period end.
     * Reuse `idempotencyKey` until the change resolves (`processing`, a
     * `subscription_change_in_flight` refusal or a lost response) so the
     * stored result replays instead of charging twice. A Solana wallet next
     * action is completed with `signWalletAction`, then repeated with
     * `signature`; an `authenticate` one with `authenticateChange`.
     */
    changeSubscription(
      subscriptionId: string,
      input: SubscriptionChangeInput & {
        idempotencyKey: string
        signature?: string
      }
    ): Promise<SubscriptionChange> {
      return json(
        subscriptionChangeSchema,
        `/me/subscriptions/${id(subscriptionId)}/change`,
        {
          method: "POST",
          body: {
            price_id: input.priceId,
            quantity: input.quantity,
            signature: input.signature,
          } satisfies wire.CustomerChangeSubscriptionParams,
          headers: { "Idempotency-Key": input.idempotencyKey },
        }
      )
    },

    listPaymentMethods(
      opts: CursorOptions = {}
    ): Promise<ListPage<PaymentMethod>> {
      return json(methodPage, "/me/payment-methods", {
        query: cursorQuery(opts, 100),
        signal: opts.signal,
      })
    },

    /**
     * Saves a card entered in the page with the PSP `psp_id` in one call: the
     * token of its own fields, or the card itself ("card"). A Stripe card the
     * bank wants authenticated answers `requires_action`. HyperSwitch capture
     * starts without token/card and requires a stable `idempotencyKey`.
     */
    addPaymentMethod(
      card: NewCard,
      idempotencyKey?: string
    ): Promise<PaymentMethod> {
      return json(paymentMethodSchema, "/me/payment-methods", {
        method: "POST",
        body: card,
        headers: idempotencyKey
          ? { "Idempotency-Key": idempotencyKey }
          : undefined,
      })
    },

    /** The customer's cart, priced now. */
    getCart(signal?: AbortSignal): Promise<Cart> {
      return json(cartSchema, "/me/cart", { signal })
    },

    /**
     * Puts a price in the cart or changes its line, and answers the cart.
     * `quantity` 0 removes the line; omitted, the price's default. `amount`
     * is the customer's choice on a price that takes one.
     */
    setCartLine(
      priceId: string,
      input: { quantity?: number; amount?: string } = {}
    ): Promise<Cart> {
      return json(cartSchema, `/me/cart/lines/${id(priceId)}`, {
        method: "PUT",
        body: input satisfies wire.SetCartLineParams,
      })
    },

    /** Empties the cart. */
    async clearCart(): Promise<void> {
      await send("/me/cart", { method: "DELETE" })
    },

    /**
     * Creates an invoice from `lines` or the cart (`cart: true`), and with
     * `payment` pays it in the same call; `expectedTotal` is the total the
     * customer saw; `idempotencyKey`, required with `payment`, names the
     * payment attempt. A failed payment resolves as payInvoice's does. Without
     * `payment` the customer's open invoice of the same lines is answered when
     * there is one. With `payUrl` the invoice answers its embedded pay URL,
     * `invoice.pay_url` on the checkout origin, for `<EmbeddedPayment>`, fresh
     * on every answer: the merchant's own signed-in person only.
     */
    createInvoice(input: {
      lines?: { price_id: string; quantity?: number; amount?: string }[]
      cart?: boolean
      expectedTotal?: string
      payment?: InvoicePaymentInput
      reusable?: boolean
      payUrl?: wire.MyInvoicePayURLParams
      /** Where the host's page says the customer came from. */
      attribution?: Partial<wire.InvoiceAttribution>
      idempotencyKey?: string
    }): Promise<InvoiceResult> {
      return invoiceResult("/me/invoices", {
        method: "POST",
        body: {
          ...(input.cart ? { cart: true } : { lines: input.lines ?? [] }),
          ...(input.expectedTotal === undefined
            ? {}
            : { expected_total: input.expectedTotal }),
          ...(input.payment === undefined ? {} : { payment: input.payment }),
          ...(input.reusable === undefined ? {} : { reusable: input.reusable }),
          ...(input.payUrl === undefined ? {} : { pay_url: input.payUrl }),
          ...(input.attribution === undefined
            ? {}
            : { attribution: input.attribution }),
        },
        headers: input.idempotencyKey
          ? { "Idempotency-Key": input.idempotencyKey }
          : undefined,
      })
    },

    /**
     * The customer's invoices, newest first: `origin: "usage"` their usage
     * invoices, `overdue` those still owed past their due date. A page leaves
     * out purchases that expired unpaid; `ids` answers each as it is.
     */
    listInvoices(
      opts: CursorOptions & {
        /** Read exactly these invoices (at most 100), e.g. a page of payments'. */
        ids?: string[]
        origin?: string
        status?: string
        subscriptionId?: string
        overdue?: boolean
      } = {}
    ): Promise<ListPage<Invoice>> {
      // A set of ids is the whole query: it takes no paging or filter.
      if (opts.ids?.length)
        return json(invoicePage, "/me/invoices", {
          query: { ids: opts.ids.join(",") },
          signal: opts.signal,
        })
      return json(invoicePage, "/me/invoices", {
        query: {
          ...cursorQuery(opts, 20),
          origin: opts.origin,
          status: opts.status,
          subscription_id: opts.subscriptionId,
          overdue: opts.overdue ? "true" : undefined,
        },
        signal: opts.signal,
      })
    },

    /** One of the customer's invoices: the resumable handle of a purchase. */
    getInvoice(invoiceId: string, signal?: AbortSignal): Promise<Invoice> {
      return json(invoiceSchema, `/me/invoices/${id(invoiceId)}`, { signal })
    },

    /** Read the exact original payInvoice key, without retrying payment. This
     * does not look up createInvoice payment keys or renewal/usage collections. */
    getInvoiceCollectionAttempt(
      invoiceId: string,
      idempotencyKey: string,
      signal?: AbortSignal
    ): Promise<CollectionAttempt> {
      return json(
        collectionAttemptSchema,
        `/me/invoices/${id(invoiceId)}/collection-attempt`,
        {
          headers: { "Idempotency-Key": idempotencyKey },
          signal,
        }
      )
    },

    /**
     * Pays an open invoice. A failed payment resolves with the invoice (open,
     * `payment.last_payment_error` saying why) and `error`, the 402.
     * `idempotencyKey` is minted when the pay button renders: a retry with it
     * answers what the first request answered.
     */
    payInvoice(invoiceId: string, input: PaymentInput): Promise<InvoiceResult> {
      return invoiceResult(`/me/invoices/${id(invoiceId)}/pay`, paymentRequest(input))
    },

    /** Reports that this page could not frame the invoice's pay URL. */
    async reportPayURLFailure(invoiceId: string): Promise<void> {
      await send(`/me/invoices/${id(invoiceId)}/pay-url-failure`, {
        method: "POST",
      })
    },

    /**
     * Reads the provider after the customer completed `next_action`. A Solana
     * wallet's `signature` names the transaction it sent: a subscription's
     * first payment enrolls from it at once.
     */
    confirmInvoice(
      invoiceId: string,
      input?: { signature?: string; signal?: AbortSignal }
    ): Promise<InvoiceResult> {
      return invoiceResult(`/me/invoices/${id(invoiceId)}/confirm`, {
        method: "POST",
        body: input?.signature ? { signature: input.signature } : {},
        signal: input?.signal,
      })
    },

    /**
     * Finishes saving a card the bank asked to authenticate, after the PSP's
     * script answered its `next_action`.
     */
    confirmPaymentMethod(
      paymentMethodId: string,
      capture?: CardCaptureReference
    ): Promise<PaymentMethod> {
      return json(
        paymentMethodSchema,
        `/me/payment-methods/${id(paymentMethodId)}/confirm`,
        { method: "POST", body: capture ? { capture } : {} }
      )
    },

    /** Completes only after provider removal is confirmed. Retry is explicit. */
    async removePaymentMethod(paymentMethodId: string): Promise<void> {
      const res = await send(`/me/payment-methods/${id(paymentMethodId)}`, {
        method: "DELETE",
      })
      if (res.status !== 204)
        throw localError(
          "invalid_response",
          "Card removal was not confirmed. Please try again."
        )
    },

    /**
     * Makes the card the default for one currency: it pays the currency's
     * usage invoices and every subscription in it without its own card.
     */
    async setDefaultPaymentMethod(input: {
      currency: string
      paymentMethodId: string
    }): Promise<void> {
      await send(
        `/me/default-payment-methods/${id(input.currency.toUpperCase())}`,
        {
          method: "PUT",
          body: {
            payment_method_id: input.paymentMethodId,
          } satisfies wire.SetDefaultPaymentMethodParams,
        }
      )
    },

    /** Charges and refunds, newest first. `rail` filters by rail. */
    listPayments(
      opts: CursorOptions & { rail?: string } = {}
    ): Promise<ListPage<Payment>> {
      return json(paymentPage, "/me/payments", {
        query: { ...cursorQuery(opts, 20), rail: opts.rail },
        signal: opts.signal,
      })
    },

    /**
     * One page of the entitlement keys the customer holds (up to 500 by
     * default), by key. `at` reads them as of an RFC 3339 instant; `prefix`
     * keeps the keys that start with it.
     */
    getEntitlements(
      opts: CursorOptions & { at?: string; prefix?: string } = {}
    ): Promise<ListPage<CustomerEntitlement>> {
      return json(entitlementPage, "/me/entitlements", {
        query: { ...cursorQuery(opts, 500), at: opts.at, prefix: opts.prefix },
        signal: opts.signal,
      })
    },

    /**
     * The customer's summary: balance and amount owed per currency, the card
     * that pays each currency, and the low-balance line of each balance.
     */
    getAccount(signal?: AbortSignal): Promise<Account> {
      return json(accountSchema, "/me", { signal })
    },

    /**
     * Sets the customer's own low-balance line in one currency and answers
     * the line its balance is judged at. `null` inherits the merchant's; "0"
     * turns it off.
     */
    setLowBalanceLine(input: {
      currency: string
      amount: string | null
    }): Promise<LowBalanceLine> {
      return json(
        lowBalanceLineSchema,
        `/me/low-balance-lines/${id(input.currency.toUpperCase())}`,
        {
          method: "PUT",
          body: {
            amount: input.amount,
          } satisfies wire.SetLowBalanceLineParams,
        }
      )
    },

    /**
     * A page of the customer's usage: its groups by total amount, largest
     * first. Pass the answer's `next_cursor` as `cursor` for the next page.
     */
    getUsage(opts: UsageOptions): Promise<Usage> {
      return json(usageSchema, "/me/usage", {
        query: {
          currency: opts.currency,
          group_by: opts.groupBy,
          timezone: opts.timezone,
          from: opts.from,
          to: opts.to,
          limit: opts.limit,
          cursor: opts.cursor ?? undefined,
        },
        signal: opts.signal,
      })
    },

    /**
     * The customer's usage over time, one bucket per interval: each with its
     * groups as `getUsage` orders them.
     */
    getUsageSeries(opts: UsageSeriesOptions): Promise<UsageSeries> {
      return json(usageSeriesSchema, "/me/usage/series", {
        query: {
          currency: opts.currency,
          interval: opts.interval,
          timezone: opts.timezone,
          group_by: opts.groupBy,
          from: opts.from,
          to: opts.to,
        },
        signal: opts.signal,
      })
    },

    /**
     * Where the customer stands on each limit: the declared limits by key,
     * then a `balance` line per currency. One page; `next_cursor` is null.
     */
    getLimits(signal?: AbortSignal): Promise<ListPage<CustomerLimit>> {
      return json(limitPage, "/me/limits", { signal })
    },

    /**
     * The deployment's configuration, a public read: what the mount serves,
     * the currency registry and the captcha. React components share one
     * copy through `useConfig()`.
     */
    getConfig(signal?: AbortSignal): Promise<PublicConfig> {
      return json(publicConfigSchema, "/config", { signal, public: true })
    },

    /**
     * The customer's merchant: its payment setup (PSPs, Solana network and
     * tokens) and how it presents itself. React components share one copy
     * through `useCustomerConfig()`.
     */
    getCustomerConfig(signal?: AbortSignal): Promise<CustomerConfig> {
      return json(customerConfigSchema, "/me/config", { signal })
    },

    /** Currency code (upper case) to native-unit decimals. */
    currencies,
  }
  return client
}

function normalizeScales(scales: CurrencyScales): CurrencyScales {
  return Object.fromEntries(
    Object.entries(scales).map(([code, decimals]) => [
      code.toUpperCase(),
      decimals,
    ])
  )
}

export type BillingClient = ReturnType<typeof createBillingClient>

export const isWalletRejection = (error: unknown): boolean =>
  error instanceof WalletRejectedError ||
  (error instanceof Error && error.name === "WalletRejectedError") ||
  (error instanceof BillingError && error.code === "wallet_rejected")
