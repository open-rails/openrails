import { useCallback, useMemo, useState } from "react"

import {
  type UsageSeriesOptions,
  isWalletAction,
  isWalletRejection,
  signWalletAction,
  type SendSolanaTransaction,
  type SubscriptionChangeInput,
} from "../client/client"
import { localError, toBillingError, type BillingError } from "../client/errors"
import type {
  NewCard,
  Invoice,
  Payment,
  PaymentMethod,
  Subscription,
  SubscriptionChange,
  SubscriptionChangeOption,
  UsageSeries,
} from "../client/types"
import { useBillingContext } from "./context"
import { useRemote } from "./remote"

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
   */
  cancel: (
    subscriptionId: string,
    reason: string,
    sendTransaction?: SendSolanaTransaction,
    revokeOnChain?: boolean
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
  const { client, version, notify } = useBillingContext()
  const status = options.status ?? "all"
  const limit = options.limit ?? 100
  const remote = useRemote(`${status}|${limit}|${version}`, (signal) =>
    client.listSubscriptions({ status, limit, signal })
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
      reason: string,
      sendTransaction?: SendSolanaTransaction,
      revokeOnChain = false
    ) =>
      act(
        id,
        "cancel",
        async () => {
          if (revokeOnChain && !sendTransaction) throw walletRequired()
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
          return client.cancelSubscription(id, { reason, signature })
        },
        () => notify({ type: "subscription.canceled", subscriptionId: id })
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
  const { client, version } = useBillingContext()
  const remote = useRemote(`${subscriptionId}|${version}`, (signal) =>
    subscriptionId
      ? client.listSubscriptionChangeOptions(subscriptionId, signal)
      : Promise.resolve(null)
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
  /** Makes the card the default for the currency. */
  setDefault: (paymentMethodId: string, currency: string) => ActionResult
}

export function usePaymentMethods(): PaymentMethodsState {
  const { client, version, notify } = useBillingContext()
  const remote = useRemote(`${version}`, (signal) =>
    client.listPaymentMethods({ signal })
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
    async (id: string, currency: string): ActionResult => {
      mark(id, "default")
      try {
        await client.setDefaultPaymentMethod({
          currency,
          paymentMethodId: id,
        })
        const code = currency.toUpperCase()
        replace((page) => ({
          ...page,
          data: page.data.map((m) => {
            const others = (m.default_currencies ?? []).filter(
              (c) => c !== code
            )
            return {
              ...m,
              default_currencies: m.id === id ? [...others, code] : others,
            }
          }),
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
  const { client, version } = useBillingContext()
  const pageSize = options.pageSize ?? 20
  // cursors[i] reads page i of this filter; page 0 is the newest payments.
  const filter = `${pageSize}|${options.rail ?? ""}`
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
    `${filter}|${cursor ?? ""}|${version}`,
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
    }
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
  const { client, version } = useBillingContext()
  const { currency, interval, timezone, groupBy, from, to } = options
  const remote = useRemote(
    [currency, interval, timezone ?? "", groupBy ?? "", from ?? "", to ?? "", version].join("|"),
    (signal) =>
      client.getUsageSeries({ currency, interval, timezone, groupBy, from, to, signal })
  )
  return {
    series: remote.data,
    loading: remote.loading,
    error: remote.error,
    refetch: remote.refetch,
  }
}
