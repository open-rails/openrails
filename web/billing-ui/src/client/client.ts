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
import {
  clientSecretSource,
  isTokenSource,
  type ClientSecretFetcher,
} from "./token-source"
import {
  accessTenureSchema,
  accountSchema,
  mandateRevocationSchema,
  mandateSchema,
  customerConfigSchema,
  customerAddressSchema,
  customerDiscountSchema,
  customerEntitlementSchema,
  customerAllowanceSchema,
  lowBalanceLineSchema,
  publicConfigSchema,
  publicPricingTableSchema,
  listPageSchema,
  invoiceSchema,
  checkoutPreviewSchema,
  checkoutSessionSchema,
  paymentIntentSchema,
  paymentMethodSchema,
  paymentSchema,
  stripePortalSessionSchema,
  subscriptionRetryNowResultSchema,
  subscriptionSchema,
  subscriptionChangeOptionSchema,
  subscriptionChangePreviewSchema,
  subscriptionChangeSchema,
  usageSchema,
  usageSeriesSchema,
  creditTransactionSchema,
  type AccessTenure,
  type Account,
  type Mandate,
  type MandateRevocation,
  type CustomerAddress,
  type CustomerConfig,
  type CustomerDiscount,
  type CustomerDiscountStatus,
  type CustomerEntitlement,
  type CustomerAllowance,
  type LowBalanceLine,
  type PublicConfig,
  type PublicPricingTable,
  type CurrencyScales,
  type ListPage,
  type NewCard,
  type CardCaptureReference,
  type NextAction,
  type CheckoutPreview,
  type CheckoutSession,
  type Invoice,
  type PaymentIntent,
  type PaymentInput,
  type Payment,
  type PaymentMethod,
  type StripePortalSession,
  type Subscription,
  type SubscriptionChange,
  type SubscriptionChangeOption,
  type SubscriptionChangePreview,
  type SubscriptionRetryNowResult,
  type Usage,
  type UsageSeries,
  type CreditTransaction,
  type ReportPortalFailureParams,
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
   * public reads (`getConfig`, `getPublicPricing`); omit when `fetch`
   * authenticates or when using `clientSecret` / `fetchClientSecret`. A
   * `tokenSource` keeps it fresh: a call answered 401
   * `credential_expired` is then retried once with a new token.
   */
  getToken?: () =>
    string | null | undefined | Promise<string | null | undefined>
  /**
   * Static short-lived customer session secret (`csess_...`), sent as the
   * bearer of authenticated `/me/*` requests. Mutually exclusive with
   * `getToken` and `fetchClientSecret`.
   */
  clientSecret?: string
  /**
   * Fetches a short-lived customer session secret (`csess_...`). Cached in
   * memory, refreshed proactively before `expires_at`, and retried once on
   * 401 `credential_expired`. Mutually exclusive with `getToken` and
   * `clientSecret`.
   */
  fetchClientSecret?: ClientSecretFetcher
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

export interface CursorOptions {
  limit?: number
  /** A cursor list's next page: the previous page's `next_cursor`. */
  cursor?: string | null
  signal?: AbortSignal
}

export type ListOptions = CursorOptions

/**
 * A subscription change: another price of its tier group, other seats of a
 * per-seat price, or both. A quantity for a price that is not per seat is
 * refused (`quantity_not_allowed`).
 */
export interface SubscriptionChangeInput {
  priceId?: string
  quantity?: number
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
  /** Keep the request alive across page navigation / unload. */
  keepalive?: boolean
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

interface PayInput {
  payment: PaymentInput
  expectedTotal: string
  reusable?: boolean
  /** A card payment keeps the customer's default card instead of replacing it. */
  keepDefault?: boolean
  idempotencyKey: string
}

function paymentRequest(input: PayInput): RequestOptions {
  return {
    method: "POST",
    body: {
      payment: input.payment,
      expected_total: input.expectedTotal,
      ...(input.reusable === undefined ? {} : { reusable: input.reusable }),
      ...(input.keepDefault ? { keep_default: true } : {}),
    },
    headers: { "Idempotency-Key": input.idempotencyKey },
  }
}

function buildBillingClient(
  options: BillingClientOptions,
  fallbackLanguage?: string
) {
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
    const init: RequestInit = {
      method,
      headers,
      body: opts.body === undefined ? undefined : JSON.stringify(opts.body),
      signal: opts.signal,
      ...(opts.keepalive ? { keepalive: true } : {}),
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
  const allowancePage = listPageSchema(customerAllowanceSchema)
  const changeOptionPage = listPageSchema(subscriptionChangeOptionSchema)
  const mandatePage = listPageSchema(mandateSchema)
  const creditTransactionPage = listPageSchema(creditTransactionSchema)
  const cursorQuery = (opts: CursorOptions, limit: number) => ({
    limit: opts.limit ?? limit,
    cursor: opts.cursor ?? undefined,
  })

  // A payable answer: the resource, or a failed payment's 402 carrying it.
  async function payableResult<
    S extends z.ZodType,
    K extends "invoice" | "session",
  >(
    schema: S,
    key: K,
    extract: (error: BillingError) => unknown,
    path: string,
    opts: RequestOptions
  ): Promise<Record<K, z.output<S>> & { error?: BillingError }> {
    try {
      return { [key]: await json(schema, path, opts) } as Record<
        K,
        z.output<S>
      > & { error?: BillingError }
    } catch (cause) {
      if (isBillingError(cause) && cause.status === 402) {
        const embedded = extract(cause)
        if (embedded !== undefined) {
          const parsed = schema.safeParse(embedded)
          if (parsed.success)
            return { [key]: parsed.data, error: cause } as Record<
              K,
              z.output<S>
            > & { error?: BillingError }
        }
      }
      throw cause
    }
  }

  function invoiceResult(
    path: string,
    opts: RequestOptions
  ): Promise<InvoiceResult> {
    return payableResult(
      invoiceSchema,
      "invoice",
      (err) => err.invoice,
      path,
      opts
    )
  }

  function checkoutSessionResult(
    path: string,
    opts: RequestOptions
  ): Promise<CheckoutSessionResult> {
    return payableResult(
      checkoutSessionSchema,
      "session",
      (err) => err.checkoutSession,
      path,
      opts
    )
  }

  // The BillingProvider's locale, when the client names no language.
  let uiLanguage: string | undefined = fallbackLanguage

  const client = {
    baseUrl: base,

    /** Sets the language sent when `language` is not given (BillingProvider's `locale`). */
    setLanguage(locale: string | undefined) {
      uiLanguage = locale
    },

    /**
     * Prepares a checkout from selected lines, or freezes the customer's
     * draft (`draftId`) at the `revision` they read (`expectedRevision`,
     * required with it), which keeps its id. Without `idempotencyKey`,
     * OpenRails answers the customer's open checkout of the same lines, so a
     * second click or a reload reopens it.
     */
    createCheckoutSession(input: {
      lines?: { price_id: string; quantity?: number; amount?: string }[]
      draftId?: string
      expectedRevision?: number
      expectedTotal?: string
      payUrl?: wire.MyCheckoutPayURLParams
      attribution?: Partial<wire.Attribution>
      idempotencyKey?: string
    }): Promise<CheckoutSession> {
      return json(checkoutSessionSchema, "/me/checkout-sessions", {
        method: "POST",
        body: {
          ...(input.draftId
            ? {
                draft_id: input.draftId,
                expected_revision: input.expectedRevision,
              }
            : { lines: input.lines ?? [] }),
          expected_total: input.expectedTotal,
          pay_url: input.payUrl,
          attribution: input.attribution,
        },
        headers: input.idempotencyKey
          ? { "Idempotency-Key": input.idempotencyKey }
          : undefined,
      })
    },

    getCheckoutSession(sessionId: string, signal?: AbortSignal): Promise<CheckoutSession> {
      return json(checkoutSessionSchema, `/me/checkout-sessions/${id(sessionId)}`, { signal })
    },

    /** Updates shipping/billing address and/or shipping option on an open checkout session. */
    updateCheckoutSession(
      sessionId: string,
      input: wire.UpdateCheckoutSessionParams,
      signal?: AbortSignal
    ): Promise<CheckoutSession> {
      return json(checkoutSessionSchema, `/me/checkout-sessions/${id(sessionId)}`, {
        method: "PATCH",
        body: input,
        signal,
      })
    },

    /** Updates shipping/billing address and/or shipping option on the customer's draft cart. */
    updateDraftCheckoutSession(
      input: wire.UpdateCheckoutSessionParams,
      signal?: AbortSignal
    ): Promise<CheckoutSession> {
      return json(checkoutSessionSchema, "/me/checkout-sessions/draft", {
        method: "PATCH",
        body: input,
        signal,
      })
    },

    /** Lists the signed-in customer's saved postal/shipping addresses. */
    listAddresses(signal?: AbortSignal): Promise<ListPage<CustomerAddress>> {
      return json(listPageSchema(customerAddressSchema), "/me/addresses", {
        signal,
      })
    },

    /**
     * Claims a campaign offer code onto the signed-in customer's account so
     * OpenRails automatically applies it on their next eligible checkout.
     */
    claimDiscount(code: string, signal?: AbortSignal): Promise<CustomerDiscount> {
      return json(customerDiscountSchema, "/me/discounts/claim", {
        method: "POST",
        body: { code },
        signal,
      })
    },

    /** Lists the signed-in customer's attached discounts, newest first. */
    listDiscounts(
      opts: CursorOptions & { status?: CustomerDiscountStatus } = {}
    ): Promise<ListPage<CustomerDiscount>> {
      return json(listPageSchema(customerDiscountSchema), "/me/discounts", {
        query: { ...cursorQuery(opts, 20), status: opts.status },
        signal: opts.signal,
      })
    },

    previewCheckoutSession(input: {
      lines: { price_id: string; quantity?: number; amount?: string }[]
      signal?: AbortSignal
    }): Promise<CheckoutPreview> {
      return json(checkoutPreviewSchema, "/me/checkout-sessions/preview", {
        method: "POST",
        body: { lines: input.lines },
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

    getCheckoutSessionPaymentIntent(
      sessionId: string,
      idempotencyKey: string,
      signal?: AbortSignal
    ): Promise<PaymentIntent> {
      return json(
        paymentIntentSchema,
        `/me/checkout-sessions/${id(sessionId)}/payment-intent`,
        { query: { idempotency_key: idempotencyKey }, signal }
      )
    },

    payCheckoutSession(sessionId: string, input: PayInput): Promise<CheckoutSessionResult> {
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

    /**
     * Fire-and-forget structured client-side payment portal failure report
     * (`POST /me/portal-failures`, `keepalive: true`). Never throws so telemetry
     * cannot disrupt checkout.
     */
    async reportPortalFailure(
      input: ReportPortalFailureParams
    ): Promise<void> {
      try {
        await send("/me/portal-failures", {
          method: "POST",
          body: input,
          keepalive: true,
        })
      } catch {
        // Best-effort telemetry: swallow transport or refusal errors.
      }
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
     * Cancels at period end without a wallet. `reason` optionally records a
     * brief customer-provided cancellation reason (at most 500 characters).
     * `revokeOnChain` also requests an optional Solana wallet step in
     * `next_action`; the local cancellation is already effective. Complete the
     * step and repeat with `signature`.
     */
    cancelSubscription(
      subscriptionId: string,
      input: {
        reason?: string
        revokeOnChain?: boolean
        signature?: string
      } = {}
    ): Promise<Subscription> {
      const reason = input.reason?.trim()
      return json(
        subscriptionSchema,
        `/me/subscriptions/${id(subscriptionId)}/cancel`,
        {
          method: "POST",
          body: {
            ...(reason ? { reason } : {}),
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

    /**
     * Retries collection for a past-due or awaiting-method subscription now.
     * `idempotencyKey` is required and reused across retries of the same attempt.
     */
    retrySubscriptionNow(
      subscriptionId: string,
      input: {
        paymentMethodId?: string
        idempotencyKey: string
        signal?: AbortSignal
      }
    ): Promise<SubscriptionRetryNowResult> {
      return json(
        subscriptionRetryNowResultSchema,
        `/me/subscriptions/${id(subscriptionId)}/retry-now`,
        {
          method: "POST",
          body: (input.paymentMethodId
            ? { payment_method_id: input.paymentMethodId }
            : {}) satisfies wire.RetrySubscriptionNowParams,
          headers: { "Idempotency-Key": input.idempotencyKey },
          signal: input.signal,
        }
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

    /**
     * The customer's draft checkout session (their cart), priced now; null
     * when they have none.
     */
    async getDraftCheckoutSession(
      signal?: AbortSignal
    ): Promise<CheckoutSession | null> {
      try {
        return await json(
          checkoutSessionSchema,
          "/me/checkout-sessions/draft",
          { signal }
        )
      } catch (cause) {
        if (isBillingError(cause) && cause.status === 404) return null
        throw cause
      }
    },

    /**
     * Puts a price in the customer's draft, starting one, or changes its
     * line, and answers the draft. `quantity` 0 removes the line; omitted,
     * the price's default. `amount` is the customer's choice on a price that
     * takes one.
     */
    setDraftLine(
      priceId: string,
      input: { quantity?: number; amount?: string } = {}
    ): Promise<CheckoutSession> {
      return json(
        checkoutSessionSchema,
        `/me/checkout-sessions/draft/lines/${id(priceId)}`,
        { method: "PUT", body: input satisfies wire.SetDraftLineParams }
      )
    },

    /** Deletes the customer's draft. */
    async deleteDraftCheckoutSession(): Promise<void> {
      await send("/me/checkout-sessions/draft", { method: "DELETE" })
    },

    /**
     * The customer's invoices, newest first: `origin: "usage"` their usage
     * invoices, `overdue` those still owed past their due date. Use `ids` to
     * read the invoices linked from completed checkouts or payments.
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

    /** A bill or a paid receipt belonging to the customer. */
    getInvoice(invoiceId: string, signal?: AbortSignal): Promise<Invoice> {
      return json(invoiceSchema, `/me/invoices/${id(invoiceId)}`, { signal })
    },

    /** Reads the payment intent the original payInvoice key made. */
    getInvoicePaymentIntent(
      invoiceId: string,
      idempotencyKey: string,
      signal?: AbortSignal
    ): Promise<PaymentIntent> {
      return json(
        paymentIntentSchema,
        `/me/invoices/${id(invoiceId)}/payment-intent`,
        {
          query: { idempotency_key: idempotencyKey },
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
    payInvoice(invoiceId: string, input: PayInput): Promise<InvoiceResult> {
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
      if (res.status !== 200)
        throw localError(
          "invalid_response",
          "Card removal was not confirmed. Please try again."
        )
    },

    /**
     * Makes the card the customer's default: it pays their usage invoices in
     * every fiat currency and every subscription without its own card.
     */
    async setDefaultPaymentMethod(input: {
      paymentMethodId: string
    }): Promise<void> {
      await send("/me/default-payment-method", {
        method: "PUT",
        body: {
          payment_method_id: input.paymentMethodId,
        } satisfies wire.SetDefaultPaymentMethodParams,
      })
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
     * The customer's summary: balance and amount owed per currency, the
     * default card, and the low-balance line of each balance.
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
     * Where the customer stands on each allowance: the declared allowances by key,
     * then a `balance` line per currency. One page; `next_cursor` is null.
     */
    getAllowances(signal?: AbortSignal): Promise<ListPage<CustomerAllowance>> {
      return json(allowancePage, "/me/allowances", { signal })
    },

    /** One page of the customer's live charge mandates, newest first. */
    listMandates(opts: CursorOptions = {}): Promise<ListPage<Mandate>> {
      return json(mandatePage, "/me/mandates", {
        query: cursorQuery(opts, 100),
        signal: opts.signal,
      })
    },

    /** Revokes a customer charge mandate so the merchant charges its card no more. */
    revokeMandate(
      mandateId: string,
      signal?: AbortSignal
    ): Promise<MandateRevocation> {
      return json(
        mandateRevocationSchema,
        `/me/mandates/${id(mandateId)}/revoke`,
        { method: "POST", signal }
      )
    },

    /** One page of the customer's credit ledger in `currency`, newest first. */
    listCreditTransactions(
      opts: CursorOptions & { currency: string }
    ): Promise<ListPage<CreditTransaction>> {
      return json(creditTransactionPage, "/me/credit-transactions", {
        query: { ...cursorQuery(opts, 20), currency: opts.currency },
        signal: opts.signal,
      })
    },

    /**
     * Elapsed access in whole seconds per requested entitlement key, as of `at`
     * (RFC 3339; omitted uses the server's clock).
     */
    getAccessTenure(opts: {
      entitlements: string[]
      at?: string
      signal?: AbortSignal
    }): Promise<AccessTenure> {
      return json(accessTenureSchema, "/me/access-tenure", {
        query: {
          entitlement: opts.entitlements,
          at: opts.at,
        },
        signal: opts.signal,
      })
    },

    /**
     * Opens a Stripe Customer Portal session for the signed-in customer.
     * Mounted only when the merchant has an armed Stripe PSP.
     */
    createStripeBillingPortalSession(
      signal?: AbortSignal
    ): Promise<StripePortalSession> {
      return json(
        stripePortalSessionSchema,
        "/me/stripe/billing-portal-sessions",
        { method: "POST", signal }
      )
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
     * Public buyer-facing catalog for one active merchant (`GET
     * /merchants/{slug}/pricing`). Sends no `Authorization` header.
     */
    getPublicPricing(
      merchantSlug: string,
      signal?: AbortSignal
    ): Promise<PublicPricingTable> {
      const slug = merchantSlug.trim()
      if (!slug || slug === "." || slug === "..") {
        return Promise.reject(
          localError(
            "invalid_param",
            "merchantSlug must be a non-empty merchant slug"
          )
        )
      }
      return json(
        publicPricingTableSchema,
        `/merchants/${id(slug)}/pricing`,
        { signal, public: true }
      )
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

export type BillingClient = ReturnType<typeof buildBillingClient> & {
  /**
   * Returns a client sharing this client's configuration with `locale` as its
   * fallback `Accept-Language`, without mutating this client.
   */
  withLanguage(locale: string | undefined): BillingClient
}

function attachWithLanguage(
  options: BillingClientOptions,
  fallbackLanguage: string | undefined
): BillingClient {
  const core = buildBillingClient(options, fallbackLanguage)
  let currentLanguage = fallbackLanguage
  const client: BillingClient = {
    ...core,
    setLanguage(locale: string | undefined) {
      currentLanguage = locale
      core.setLanguage(locale)
    },
    withLanguage(locale: string | undefined): BillingClient {
      if (options.language || locale === currentLanguage) return client
      return attachWithLanguage(options, locale)
    },
  }
  return client
}

function normalizeAuthOptions(
  options: BillingClientOptions
): BillingClientOptions {
  const authMethods = [
    options.getToken !== undefined ? "getToken" : null,
    options.clientSecret !== undefined ? "clientSecret" : null,
    options.fetchClientSecret !== undefined ? "fetchClientSecret" : null,
  ].filter((name): name is string => name !== null)
  if (authMethods.length > 1) {
    throw new Error(
      `createBillingClient: cannot combine ${authMethods.join(" and ")}; pass at most one of getToken, clientSecret, or fetchClientSecret`
    )
  }
  if (options.clientSecret !== undefined) {
    const trimmed = options.clientSecret.trim()
    if (!trimmed) {
      throw new Error(
        "createBillingClient: clientSecret must be a non-empty string"
      )
    }
    const { clientSecret: _, fetchClientSecret: __, ...rest } = options
    void _
    void __
    return { ...rest, getToken: () => trimmed }
  }
  if (options.fetchClientSecret !== undefined) {
    const source = clientSecretSource(options.fetchClientSecret)
    const { clientSecret: _, fetchClientSecret: __, ...rest } = options
    void _
    void __
    return { ...rest, getToken: source }
  }
  return options
}

export function createBillingClient(
  options: BillingClientOptions = {}
): BillingClient {
  return attachWithLanguage(normalizeAuthOptions(options), undefined)
}

export const isWalletRejection = (error: unknown): boolean =>
  error instanceof WalletRejectedError ||
  (error instanceof Error && error.name === "WalletRejectedError") ||
  (error instanceof BillingError && error.code === "wallet_rejected")
