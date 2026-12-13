import { useCallback, useEffect, useMemo, useRef, useState } from "react"

import {
  createBillingClient,
  type BillingClientOptions,
  type UsageSeriesOptions,
  isWalletAction,
  isWalletRejection,
  signWalletAction,
  type SendSolanaTransaction,
  type SubscriptionChangeInput,
} from "../client/client"
import {
  isBillingError,
  localError,
  toBillingError,
  type BillingError,
} from "../client/errors"
import type {
  Account,
  CreditBalance,
  CreditTransaction,
  CustomerDiscount,
  CustomerDiscountStatus,
  Invoice,
  InvoiceStatus,
  ListPage,
  Mandate,
  NewCard,
  Payment,
  PaymentMethod,
  PublicPricingTable,
  Subscription,
  SubscriptionChange,
  SubscriptionChangeOption,
  UsageSeries,
} from "../client/types"
import {
  useBillingContext,
  useOptionalBillingContext,
  type CancellationFeedback,
} from "./context"
import { remoteScopeId, useRemote } from "./remote"

const MAX_CANCEL_REASON_RUNES = 500

/** Formats optional cancellation feedback into a <=500-char reason for the API. */
export function formatCancellationReason(
  feedback: CancellationFeedback | undefined
): string | undefined {
  if (!feedback) return undefined
  const base = feedback.reason.trim()
  const comment = feedback.comment?.trim()
  const combined =
    base && comment ? `${base}: ${comment}` : base || comment || ""
  if (!combined) return undefined
  return Array.from(combined).slice(0, MAX_CANCEL_REASON_RUNES).join("")
}

// Actions never throw: they resolve to null on success or the error.
export type ActionResult = Promise<BillingError | null>

/** `signing` and `confirming` are a wallet step's stages. */
export type SubscriptionAction =
  "cancel" | "resume" | "payment_method" | "change" | "signing" | "confirming"

export interface SubscriptionsOptions {
  /** Server filter; default `all`. */
  status?: string
  limit?: number
}

export interface SubscriptionsState {
  subscriptions: Subscription[] | null
  /** The next page's cursor; null on the last page. */
  nextCursor: string | null
  loading: boolean
  error: BillingError | null
  refetch: () => void
  /** In-flight action per subscription id. */
  pending: Readonly<Record<string, SubscriptionAction>>
  /**
   * Cancels at period end without a wallet. Set `revokeOnChain` and pass
   * `sendTransaction` to also cancel the Solana subscription on chain.
   * Optional `feedback` sends a bounded `reason` and propagates to `onChange`.
   */
  cancel: (
    subscriptionId: string,
    sendTransaction?: SendSolanaTransaction,
    revokeOnChain?: boolean,
    feedback?: CancellationFeedback
  ) => ActionResult
  resume: (subscriptionId: string) => ActionResult
  /** `null` makes the subscription follow the default card. */
  setPaymentMethod: (
    subscriptionId: string,
    paymentMethodId: string | null
  ) => ActionResult
  /**
   * Resolves to the change, whose `status` may still be `processing` or
   * `requires_action`, or to the error. A Solana change is signed with
   * `sendTransaction` and resolves once the chain confirms it.
   */
  changeSubscription: (
    subscriptionId: string,
    input: SubscriptionChangeInput & { idempotencyKey: string },
    sendTransaction?: SendSolanaTransaction
  ) => Promise<SubscriptionChange | BillingError>
}

function usePending<A extends string>() {
  const [pending, setPending] = useState<Readonly<Record<string, A>>>({})
  const mark = useCallback((id: string, action: A | null) => {
    setPending((p) => {
      const next = { ...p }
      if (action) next[id] = action
      else delete next[id]
      return next
    })
  }, [])
  return [pending, mark] as const
}

const walletRequired = () =>
  localError("wallet_required", "A wallet must sign this action.")

export function useSubscriptions(
  options: SubscriptionsOptions = {}
): SubscriptionsState {
  const { client, versions, notify } = useBillingContext()
  const status = options.status ?? "all"
  const limit = options.limit ?? 100
  const remote = useRemote(
    `${status}|${limit}|${versions.subscriptions}`,
    (signal) => client.listSubscriptions({ status, limit, signal }),
    client
  )
  const [pending, mark] = usePending<SubscriptionAction>()
  const { replace } = remote

  const patchRow = useCallback(
    (next: Subscription) =>
      replace((page) => ({
        ...page,
        data: page.data.map((s) => (s.id === next.id ? next : s)),
      })),
    [replace]
  )

  const act = useCallback(
    async (
      id: string,
      action: SubscriptionAction,
      run: () => Promise<Subscription>,
      done: (subscription: Subscription) => void
    ): ActionResult => {
      mark(id, action)
      try {
        const next = await run()
        patchRow(next)
        done(next)
        return null
      } catch (err) {
        return toBillingError(err)
      } finally {
        mark(id, null)
      }
    },
    [mark, patchRow]
  )

  // Declining the optional wallet prompt keeps the completed local cancel.
  const cancel = useCallback(
    (
      id: string,
      sendTransaction?: SendSolanaTransaction,
      revokeOnChain = false,
      feedback?: CancellationFeedback
    ) =>
      act(
        id,
        "cancel",
        async () => {
          if (revokeOnChain && !sendTransaction) throw walletRequired()
          const reason = formatCancellationReason(feedback)
          const sub = await client.cancelSubscription(id, {
            reason,
            revokeOnChain,
          })
          // The local cancellation has already succeeded, even if the optional
          // wallet step is declined or fails. Keep that state visible.
          patchRow(sub)
          if (!sub.next_action) return sub
          if (!isWalletAction(sub.next_action) || !sendTransaction)
            throw walletRequired()
          mark(id, "signing")
          let signature: string
          try {
            signature = await signWalletAction(sub.next_action, sendTransaction)
          } catch (err) {
            if (isWalletRejection(toBillingError(err))) return sub
            throw err
          }
          mark(id, "confirming")
          return client.cancelSubscription(id, { signature })
        },
        () =>
          notify({
            type: "subscription.canceled",
            subscriptionId: id,
            ...(feedback ? { feedback } : {}),
          })
      ),
    [act, client, mark, notify, patchRow]
  )

  const resume = useCallback(
    (id: string) =>
      act(
        id,
        "resume",
        () => client.resumeSubscription(id),
        () => notify({ type: "subscription.resumed", subscriptionId: id })
      ),
    [act, client, notify]
  )

  const setPaymentMethod = useCallback(
    (id: string, paymentMethodId: string | null) =>
      act(
        id,
        "payment_method",
        () => client.setSubscriptionPaymentMethod(id, paymentMethodId),
        () =>
          notify({
            type: "subscription.payment_method_changed",
            subscriptionId: id,
            paymentMethodId,
          })
      ),
    [act, client, notify]
  )

  // An upgrade may open a successor subscription: notify refetches the list.
  const changeSubscription = useCallback(
    async (
      id: string,
      input: SubscriptionChangeInput & { idempotencyKey: string },
      sendTransaction?: SendSolanaTransaction
    ) => {
      mark(id, "change")
      try {
        let change = await client.changeSubscription(id, input)
        if (
          change.status === "requires_action" &&
          isWalletAction(change.next_action) &&
          sendTransaction
        ) {
          mark(id, "signing")
          const signature = await signWalletAction(
            change.next_action!,
            sendTransaction
          )
          mark(id, "confirming")
          change = await client.changeSubscription(id, { ...input, signature })
        }
        notify({
          type: "subscription.changed",
          subscriptionId: id,
          change,
        })
        return change
      } catch (err) {
        return toBillingError(err)
      } finally {
        mark(id, null)
      }
    },
    [client, mark, notify]
  )

  return {
    subscriptions: remote.data?.data ?? null,
    nextCursor: remote.data?.next_cursor ?? null,
    loading: remote.loading,
    error: remote.error,
    refetch: remote.refetch,
    pending,
    cancel,
    resume,
    setPaymentMethod,
    changeSubscription,
  }
}

export interface ChangeOptionsState {
  /** Ranked, each with the change's preview; null while loading. */
  options: SubscriptionChangeOption[] | null
  loading: boolean
  error: BillingError | null
  refetch: () => void
}

/** The prices a subscription can change to now; a null id loads nothing. */
export function useChangeOptions(
  subscriptionId: string | null
): ChangeOptionsState {
  const { client, versions } = useBillingContext()
  const remote = useRemote(
    `${subscriptionId}|${versions.subscriptions}`,
    (signal) =>
      subscriptionId
        ? client.listSubscriptionChangeOptions(subscriptionId, signal)
        : Promise.resolve(null),
    client
  )
  return {
    options: remote.data?.data ?? null,
    loading: remote.loading,
    error: remote.error,
    refetch: remote.refetch,
  }
}

export type PaymentMethodAction = "remove" | "default"

export interface PaymentMethodsState {
  methods: PaymentMethod[] | null
  loading: boolean
  error: BillingError | null
  refetch: () => void
  pending: Readonly<Record<string, PaymentMethodAction>>
  adding: boolean
  add: (card: NewCard) => ActionResult
  remove: (paymentMethodId: string) => ActionResult
  /** Makes the card the customer's default. */
  setDefault: (paymentMethodId: string) => ActionResult
}

export function usePaymentMethods(): PaymentMethodsState {
  const { client, versions, notify } = useBillingContext()
  const remote = useRemote(
    `${versions.paymentMethods}`,
    (signal) => client.listPaymentMethods({ signal }),
    client
  )
  const [pending, mark] = usePending<PaymentMethodAction>()
  const [adding, setAdding] = useState(false)
  const { replace, refetch } = remote

  const add = useCallback(
    async (card: NewCard): ActionResult => {
      setAdding(true)
      try {
        const method = await client.addPaymentMethod(card)
        replace((page) => ({ ...page, data: [...page.data, method] }))
        notify({ type: "payment_method.added", paymentMethodId: method.id })
        return null
      } catch (err) {
        return toBillingError(err)
      } finally {
        setAdding(false)
      }
    },
    [client, notify, replace]
  )

  const remove = useCallback(
    async (id: string): ActionResult => {
      mark(id, "remove")
      try {
        await client.removePaymentMethod(id)
        replace((page) => ({
          ...page,
          data: page.data.filter((m) => m.id !== id),
        }))
        notify({ type: "payment_method.removed", paymentMethodId: id })
        return null
      } catch (err) {
        return toBillingError(err)
      } finally {
        mark(id, null)
      }
    },
    [client, mark, notify, replace]
  )

  const setDefault = useCallback(
    async (id: string): ActionResult => {
      mark(id, "default")
      try {
        await client.setDefaultPaymentMethod({ paymentMethodId: id })
        replace((page) => ({
          ...page,
          data: page.data.map((m) => ({ ...m, default: m.id === id })),
        }))
        notify({
          type: "payment_method.default_changed",
          paymentMethodId: id,
        })
        return null
      } catch (err) {
        const error = toBillingError(err)
        // The default changed, but a subscription stayed on its card.
        if (error.code === "payment_method_update_failed") refetch()
        return error
      } finally {
        mark(id, null)
      }
    },
    [client, mark, notify, replace, refetch]
  )

  return {
    methods: remote.data?.data ?? null,
    loading: remote.loading,
    error: remote.error,
    refetch: remote.refetch,
    pending,
    adding,
    add,
    remove,
    setDefault,
  }
}

export interface PaymentsOptions {
  pageSize?: number
  /** Filter by rail. */
  rail?: string
}

export interface PaymentsState {
  payments: Payment[] | null
  /** The bills these payments settle, by invoice id: what each one bought. */
  invoices: Record<string, Invoice>
  /** Zero-based. */
  page: number
  hasMore: boolean
  loading: boolean
  error: BillingError | null
  next: () => void
  previous: () => void
  refetch: () => void
}

const noInvoices: Record<string, Invoice> = {}

export function usePayments(options: PaymentsOptions = {}): PaymentsState {
  const { client, versions } = useBillingContext()
  const pageSize = options.pageSize ?? 20
  // cursors[i] reads page i of this filter; page 0 is the newest payments.
  const filter = `${remoteScopeId(client)}|${pageSize}|${options.rail ?? ""}`
  const [state, setState] = useState({
    filter,
    cursors: [null] as (string | null)[],
  })
  const cursors = useMemo(
    () => (state.filter === filter ? state.cursors : [null]),
    [state, filter]
  )
  const page = cursors.length - 1
  const cursor = cursors[page]
  const remote = useRemote(
    `${filter}|${cursor ?? ""}|${versions.payments}|${versions.invoices}`,
    async (signal) => {
      const page = await client.listPayments({
        limit: pageSize,
        cursor,
        rail: options.rail,
        signal,
      })
      // One read names every payment on the page by the invoice it settles.
      const ids = [
        ...new Set(page.data.flatMap((p) => (p.invoice_id ? [p.invoice_id] : []))),
      ]
      const invoices: Record<string, Invoice> = {}
      if (ids.length) {
        const bills = await client.listInvoices({ ids, signal })
        for (const o of bills.data) invoices[o.id] = o
      }
      return { ...page, invoices }
    },
    client
  )
  const data = remote.data
  const nextCursor = data?.next_cursor ?? null
  return {
    payments: data?.data ?? null,
    invoices: data?.invoices ?? noInvoices,
    page,
    hasMore: nextCursor !== null,
    loading: remote.loading,
    error: remote.error,
    next: useCallback(() => {
      if (nextCursor !== null)
        setState({ filter, cursors: [...cursors, nextCursor] })
    }, [filter, cursors, nextCursor]),
    previous: useCallback(() => {
      if (cursors.length > 1)
        setState({ filter, cursors: cursors.slice(0, -1) })
    }, [filter, cursors]),
    refetch: remote.refetch,
  }
}

export interface UsageSeriesState {
  series: UsageSeries | null
  loading: boolean
  error: BillingError | null
  refetch: () => void
}

/**
 * The customer's usage over time (`client.getUsageSeries`). Pass a fixed
 * `from` and `to`: a window that moves on each render reads again each time.
 */
export function useUsageSeries(
  options: Omit<UsageSeriesOptions, "signal">
): UsageSeriesState {
  const { client, versions } = useBillingContext()
  const { currency, interval, timezone, groupBy, from, to } = options
  const remote = useRemote(
    [
      currency,
      interval,
      timezone ?? "",
      groupBy ?? "",
      from ?? "",
      to ?? "",
      versions.usage,
    ].join("|"),
    (signal) =>
      client.getUsageSeries({ currency, interval, timezone, groupBy, from, to, signal }),
    client
  )
  return {
    series: remote.data,
    loading: remote.loading,
    error: remote.error,
    refetch: remote.refetch,
  }
}

function useCursorList<T extends { id: string }>(
  filterKey: string,
  versionKey: string,
  enabled: boolean,
  loadPage: (cursor: string | null, signal: AbortSignal) => Promise<ListPage<T>>,
  scope?: object
) {
  const [nonce, setNonce] = useState(0)
  const scopedFilterKey = `${remoteScopeId(scope)}|${filterKey}`
  const request = enabled ? `${scopedFilterKey}|${versionKey}|${nonce}` : null
  const [state, setState] = useState<{
    filterKey: string | null
    request: string | null
    items: T[] | null
    nextCursor: string | null
    error: BillingError | null
  }>({
    filterKey: null,
    request: null,
    items: null,
    nextCursor: null,
    error: null,
  })
  const [loadingMoreRequest, setLoadingMoreRequest] = useState<string | null>(
    null
  )

  const loadRef = useRef(loadPage)
  const requestRef = useRef(request)
  const moreCtlRef = useRef<AbortController | null>(null)
  const nextCursorRef = useRef<string | null>(null)
  const loadingMoreRef = useRef(false)

  useEffect(() => {
    loadRef.current = loadPage
    requestRef.current = request
    nextCursorRef.current = state.request === request ? state.nextCursor : null
  })

  useEffect(() => {
    moreCtlRef.current?.abort()
    moreCtlRef.current = null
    loadingMoreRef.current = false
    if (!request) return
    const ctl = new AbortController()
    loadRef.current(null, ctl.signal).then(
      (page) => {
        if (!ctl.signal.aborted && requestRef.current === request) {
          nextCursorRef.current = page.next_cursor
          setState({
            filterKey: scopedFilterKey,
            request,
            items: page.data,
            nextCursor: page.next_cursor,
            error: null,
          })
        }
      },
      (err: unknown) => {
        if (!ctl.signal.aborted && requestRef.current === request) {
          setState((s) => ({
            filterKey: scopedFilterKey,
            request,
            items: s.filterKey === scopedFilterKey ? s.items : null,
            nextCursor: s.filterKey === scopedFilterKey ? s.nextCursor : null,
            error: toBillingError(err),
          }))
        }
      }
    )
    return () => {
      ctl.abort()
      moreCtlRef.current?.abort()
    }
  }, [scopedFilterKey, request])

  const loadMore = useCallback(async () => {
    const activeRequest = requestRef.current
    const cursor = nextCursorRef.current
    if (!activeRequest || !cursor || loadingMoreRef.current) return
    const ctl = new AbortController()
    moreCtlRef.current = ctl
    loadingMoreRef.current = true
    setLoadingMoreRequest(activeRequest)
    try {
      const page = await loadRef.current(cursor, ctl.signal)
      if (ctl.signal.aborted || requestRef.current !== activeRequest) return
      nextCursorRef.current = page.next_cursor
      setState((s) => {
        if (s.request !== activeRequest) return s
        const existing = s.items ?? []
        const seen = new Set(existing.map((item) => item.id))
        const appended = page.data.filter((item) => !seen.has(item.id))
        return {
          filterKey: s.filterKey,
          request: activeRequest,
          items: [...existing, ...appended],
          nextCursor: page.next_cursor,
          error: null,
        }
      })
    } catch (err: unknown) {
      if (ctl.signal.aborted || requestRef.current !== activeRequest) return
      setState((s) =>
        s.request === activeRequest ? { ...s, error: toBillingError(err) } : s
      )
    } finally {
      if (moreCtlRef.current === ctl) {
        moreCtlRef.current = null
        loadingMoreRef.current = false
        setLoadingMoreRequest((cur) => (cur === activeRequest ? null : cur))
      }
    }
  }, [])

  const refetch = useCallback(() => setNonce((n) => n + 1), [])
  const replaceItems = useCallback(
    (update: (items: T[]) => T[]) =>
      setState((s) =>
        s.filterKey === scopedFilterKey && s.items !== null
          ? { ...s, items: update(s.items) }
          : s
      ),
    [scopedFilterKey]
  )

  const sameFilter = state.filterKey === scopedFilterKey
  const loading = enabled && state.request !== request
  const items = enabled ? (sameFilter ? state.items : null) : []
  const nextCursor =
    enabled && state.request === request ? state.nextCursor : null
  const error = enabled && state.request === request ? state.error : null
  const loadingMore = request !== null && loadingMoreRequest === request

  return {
    items,
    nextCursor,
    hasMore: nextCursor !== null,
    loading,
    loadingMore,
    error,
    loadMore,
    refetch,
    replaceItems,
  }
}

export interface InvoicesOptions {
  status?: InvoiceStatus
  limit?: number
  origin?: string
  subscriptionId?: string
  overdue?: boolean
}

export interface InvoicesState {
  invoices: Invoice[] | null
  nextCursor: string | null
  hasMore: boolean
  loading: boolean
  loadingMore: boolean
  error: BillingError | null
  loadMore: () => Promise<void>
  refetch: () => void
}

/** The customer's invoices, newest first, with cursor pagination ("Load more"). */
export function useInvoices(options: InvoicesOptions = {}): InvoicesState {
  const { client, versions } = useBillingContext()
  const { status, origin, subscriptionId, overdue } = options
  const limit = options.limit ?? 20
  const list = useCursorList(
    [
      status ?? "",
      origin ?? "",
      subscriptionId ?? "",
      overdue ? "1" : "",
      limit,
    ].join("|"),
    `${versions.invoices}`,
    true,
    (cursor, signal) =>
      client.listInvoices({
        status,
        origin,
        subscriptionId,
        overdue,
        limit,
        cursor,
        signal,
      }),
    client
  )
  return {
    invoices: list.items,
    nextCursor: list.nextCursor,
    hasMore: list.hasMore,
    loading: list.loading,
    loadingMore: list.loadingMore,
    error: list.error,
    loadMore: list.loadMore,
    refetch: list.refetch,
  }
}

export interface AccountState {
  account: Account | null
  loading: boolean
  error: BillingError | null
  refetch: () => void
  /** Currencies currently updating their low-balance alert line. */
  pending: Readonly<Record<string, boolean>>
  /** Sets the customer's low-balance alert line (`null` inherits merchant default, `"0"` disables). */
  setLowBalanceLine: (currency: string, amount: string | null) => ActionResult
}

/** The signed-in customer's account summary (`GET /me`): credit balances, default card and low-balance lines. */
export function useAccount(): AccountState {
  const { client, versions, notify } = useBillingContext()
  const remote = useRemote(
    `${versions.wallet}|${versions.paymentMethods}`,
    (signal) => client.getAccount(signal),
    client
  )
  const [pending, setPending] = useState<Readonly<Record<string, boolean>>>({})
  const { replace } = remote

  const setLowBalanceLine = useCallback(
    async (currency: string, amount: string | null): ActionResult => {
      const code = currency.toUpperCase()
      setPending((prev) => ({ ...prev, [code]: true }))
      try {
        const line = await client.setLowBalanceLine({ currency: code, amount })
        replace((account) => {
          const exists = account.low_balance_lines.some(
            (item) => item.currency.toUpperCase() === code
          )
          const nextLines = exists
            ? account.low_balance_lines.map((item) =>
                item.currency.toUpperCase() === code ? line : item
              )
            : [...account.low_balance_lines, line]
          return { ...account, low_balance_lines: nextLines }
        })
        notify({
          type: "credit_balance.low_balance_line_updated",
          currency: code,
        })
        return null
      } catch (err) {
        return toBillingError(err)
      } finally {
        setPending((prev) => {
          const next = { ...prev }
          delete next[code]
          return next
        })
      }
    },
    [client, notify, replace]
  )

  return {
    account: remote.data,
    loading: remote.loading,
    error: remote.error,
    refetch: remote.refetch,
    pending,
    setLowBalanceLine,
  }
}

export interface CreditTransactionsOptions {
  currency: string
  limit?: number
}

export interface CreditTransactionsState {
  transactions: CreditTransaction[] | null
  nextCursor: string | null
  hasMore: boolean
  loading: boolean
  loadingMore: boolean
  error: BillingError | null
  loadMore: () => Promise<void>
  refetch: () => void
}

/** The customer's credit balance ledger (`GET /me/credit-transactions`), newest first. */
export function useCreditTransactions(
  options: CreditTransactionsOptions
): CreditTransactionsState {
  const { client, versions } = useBillingContext()
  const currency = options.currency.trim()
  const limit = options.limit ?? 20
  const list = useCursorList(
    `${currency}|${limit}`,
    `${versions.wallet}`,
    Boolean(currency),
    (cursor, signal) =>
      client.listCreditTransactions({ currency, limit, cursor, signal }),
    client
  )
  return {
    transactions: list.items,
    nextCursor: list.nextCursor,
    hasMore: list.hasMore,
    loading: list.loading,
    loadingMore: list.loadingMore,
    error: list.error,
    loadMore: list.loadMore,
    refetch: list.refetch,
  }
}

export type MandateAction = "revoke"

export interface MandatesOptions {
  limit?: number
}

export interface MandatesState {
  mandates: Mandate[] | null
  nextCursor: string | null
  hasMore: boolean
  loading: boolean
  loadingMore: boolean
  error: BillingError | null
  pending: Readonly<Record<string, MandateAction>>
  revoke: (mandateId: string) => ActionResult
  loadMore: () => Promise<void>
  refetch: () => void
}

/** The customer's charge mandates (`GET /me/mandates`) with revocation. */
export function useMandates(options: MandatesOptions = {}): MandatesState {
  const { client, versions, notify } = useBillingContext()
  const limit = options.limit ?? 50
  const list = useCursorList(
    `${limit}`,
    `${versions.mandates}`,
    true,
    (cursor, signal) => client.listMandates({ limit, cursor, signal }),
    client
  )
  const [pending, mark] = usePending<MandateAction>()
  const { replaceItems } = list

  const revoke = useCallback(
    async (mandateId: string): ActionResult => {
      mark(mandateId, "revoke")
      try {
        const result = await client.revokeMandate(mandateId)
        replaceItems((items) =>
          items.map((item) =>
            item.id === result.mandate.id ? result.mandate : item
          )
        )
        notify({ type: "mandate.revoked", mandateId })
        return null
      } catch (err) {
        return toBillingError(err)
      } finally {
        mark(mandateId, null)
      }
    },
    [client, mark, notify, replaceItems]
  )

  return {
    mandates: list.items,
    nextCursor: list.nextCursor,
    hasMore: list.hasMore,
    loading: list.loading,
    loadingMore: list.loadingMore,
    error: list.error,
    pending,
    revoke,
    loadMore: list.loadMore,
    refetch: list.refetch,
  }
}

export interface PublicPricingOptions {
  baseUrl?: string
  fetch?: BillingClientOptions["fetch"]
}

export interface PublicPricingState {
  pricing: PublicPricingTable | null
  loading: boolean
  error: BillingError | null
  refetch: () => void
}

/**
 * Fetches a merchant's unauthenticated buyer-facing pricing table
 * (`GET /merchants/{slug}/pricing`). Works inside `<BillingProvider>` or
 * standalone with `baseUrl`, without requiring a customer session or using an
 * authenticating transport.
 */
export function usePublicPricing(
  merchantSlug: string | undefined,
  opts?: PublicPricingOptions
): PublicPricingState {
  const ctx = useOptionalBillingContext()
  const effectiveBaseUrl = opts?.baseUrl ?? ctx?.client.baseUrl
  const customFetch = opts?.fetch
  const hasCustomFetch = customFetch !== undefined
  const [fetchSlot] = useState(() => {
    let current = customFetch
    return {
      set(next: BillingClientOptions["fetch"] | undefined) {
        current = next
      },
      fetch: async (input: string, init: RequestInit): Promise<Response> => {
        if (!current) await Promise.resolve()
        return current ? current(input, init) : fetch(input, init)
      },
    }
  })
  useEffect(() => {
    fetchSlot.set(customFetch)
  }, [fetchSlot, customFetch])

  const client = useMemo(
    () =>
      createBillingClient({
        baseUrl: effectiveBaseUrl,
        ...(hasCustomFetch ? { fetch: fetchSlot.fetch } : {}),
      }),
    [effectiveBaseUrl, hasCustomFetch, fetchSlot]
  )

  const slug = merchantSlug?.trim() ?? ""
  const targetKey = slug ? `${client.baseUrl}|${slug}` : null
  const [nonce, setNonce] = useState(0)
  const request = targetKey ? `${targetKey}|${nonce}` : null
  const [state, setState] = useState<{
    targetKey: string | null
    request: string | null
    data: PublicPricingTable | null
    error: BillingError | null
  }>({ targetKey: null, request: null, data: null, error: null })

  useEffect(() => {
    if (!targetKey || !request || !slug) return
    const ctl = new AbortController()
    client.getPublicPricing(slug, ctl.signal).then(
      (data) => {
        if (!ctl.signal.aborted) {
          setState({ targetKey, request, data, error: null })
        }
      },
      (err: unknown) => {
        if (!ctl.signal.aborted) {
          setState((s) => ({
            targetKey,
            request,
            data: s.targetKey === targetKey ? s.data : null,
            error: toBillingError(err),
          }))
        }
      }
    )
    return () => ctl.abort()
  }, [client, slug, targetKey, request])

  const refetch = useCallback(() => setNonce((n) => n + 1), [])
  const sameTarget = targetKey !== null && state.targetKey === targetKey
  return {
    pricing: sameTarget ? state.data : null,
    loading: request !== null && state.request !== request,
    error: request !== null && state.request === request ? state.error : null,
    refetch,
  }
}

export interface CustomerDiscountsOptions {
  /** Filter by customer-discount status (default `"active"`). */
  status?: CustomerDiscountStatus
  limit?: number
  /** Set false to skip fetching (e.g. when the visitor is signed out). */
  enabled?: boolean
}

export interface CustomerDiscountsState {
  discounts: CustomerDiscount[] | null
  nextCursor: string | null
  loading: boolean
  error: BillingError | null
  refetch: () => void
}

/**
 * Lists the signed-in customer's attached discounts (`GET /me/discounts`),
 * automatically invalidating when `versions.discounts` bumps.
 */
export function useCustomerDiscounts(
  options: CustomerDiscountsOptions = {}
): CustomerDiscountsState {
  const { client, versions } = useBillingContext()
  const status = options.status ?? "active"
  const limit = options.limit ?? 100
  const enabled = options.enabled ?? true
  const remote = useRemote<ListPage<CustomerDiscount>>(
    `${enabled ? "1" : "0"}|${status}|${limit}|${versions.discounts}`,
    (signal) =>
      enabled
        ? client.listDiscounts({ status, limit, signal })
        : Promise.resolve({ data: [], next_cursor: null, has_more: false }),
    client
  )
  return {
    discounts: enabled ? (remote.data?.data ?? null) : null,
    nextCursor: enabled ? (remote.data?.next_cursor ?? null) : null,
    loading: enabled && remote.loading,
    error: enabled ? remote.error : null,
    refetch: remote.refetch,
  }
}

export interface OptionalBuyerPricingContext {
  discounts: readonly CustomerDiscount[] | null
  creditBalances: readonly CreditBalance[] | null
}

/**
 * Passively reads the signed-in customer's active attached discounts and
 * prepaid credit balances when rendered inside `<BillingProvider>` and
 * `signedIn !== false`. Silently returns empty arrays on 401 so public pricing
 * surfaces never error for signed-out visitors.
 */
export function useOptionalBuyerPricingContext(options?: {
  signedIn?: boolean
  discountsOverride?: readonly CustomerDiscount[]
  creditBalancesOverride?: readonly CreditBalance[]
}): OptionalBuyerPricingContext {
  const ctx = useOptionalBillingContext()
  const signedIn = options?.signedIn
  const discountsOverride = options?.discountsOverride
  const creditBalancesOverride = options?.creditBalancesOverride

  const fetchDiscounts =
    ctx !== null && signedIn !== false && discountsOverride === undefined
  const fetchBalances =
    ctx !== null && signedIn !== false && creditBalancesOverride === undefined

  const discountVersion = ctx?.versions.discounts ?? 0
  const walletVersion = ctx?.versions.wallet ?? 0

  const clientScope = ctx?.client ?? null
  const [discountsState, setDiscountsState] = useState<{
    client: object | null
    data: CustomerDiscount[] | null
  }>({ client: null, data: null })
  const [balancesState, setBalancesState] = useState<{
    client: object | null
    data: CreditBalance[] | null
  }>({ client: null, data: null })

  useEffect(() => {
    if (!ctx || !fetchDiscounts) return
    const activeClient = ctx.client
    const ctl = new AbortController()
    activeClient
      .listDiscounts({ status: "active", limit: 100, signal: ctl.signal })
      .then(
        (page) => {
          if (!ctl.signal.aborted) {
            setDiscountsState({ client: activeClient, data: page.data })
          }
        },
        (err: unknown) => {
          if (ctl.signal.aborted) return
          if (isBillingError(err) && err.status === 401) {
            setDiscountsState({ client: activeClient, data: [] })
          }
        }
      )
    return () => ctl.abort()
  }, [ctx, fetchDiscounts, discountVersion])

  useEffect(() => {
    if (!ctx || !fetchBalances) return
    const activeClient = ctx.client
    const ctl = new AbortController()
    activeClient.getAccount(ctl.signal).then(
      (account) => {
        if (!ctl.signal.aborted) {
          setBalancesState({
            client: activeClient,
            data: account.credit_balances,
          })
        }
      },
      (err: unknown) => {
        if (ctl.signal.aborted) return
        if (isBillingError(err) && err.status === 401) {
          setBalancesState({ client: activeClient, data: [] })
        }
      }
    )
    return () => ctl.abort()
  }, [ctx, fetchBalances, walletVersion])

  const discounts =
    discountsState.client === clientScope ? discountsState.data : null
  const creditBalances =
    balancesState.client === clientScope ? balancesState.data : null

  return {
    discounts: discountsOverride ?? (fetchDiscounts ? discounts : null),
    creditBalances:
      creditBalancesOverride ?? (fetchBalances ? creditBalances : null),
  }
}
