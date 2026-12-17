// Shows the customer's cart, their draft checkout session priced live,
// removes lines and checks it out: the draft freezes at the total shown, then
// is paid here through CheckoutPayment unless the host takes the session
// itself. Hosts add and change lines with client.setDraftLine.
import * as React from "react"

import {
  appearanceStyle,
  appearanceTheme,
  type BillingAppearance,
} from "./appearance"
import type { BillingClient } from "./client/client"
import { isBillingError } from "./client/errors"
import type { CheckoutSession, Attribution } from "./client/types"
import { AppliedDiscountRow } from "./components/applied-discount-row"
import { PayButton } from "./components/pay-button"
import { LoadingSkeleton } from "./components/states"
import { useMessages } from "./i18n/context"
import { formatAmount, isZeroDecimal } from "./lib/money"
import { CheckoutPayment } from "./invoice-payment"
import { useCurrencyScales } from "./react/config"
import { useBillingContext } from "./react/context"
import { remoteScopeId } from "./react/remote"
import { useUiSettings } from "./scope-context"
import { cn } from "cn"
import { useBillingStyles } from "./styles"

export interface CartProps {
  /** The client to read and buy through; default: the provider's. */
  client?: BillingClient
  /**
   * The frozen session. Otherwise Cart shows its payment form.
   */
  onCheckout?: (session: CheckoutSession) => void
  /** The checkout completed or its payment is processing. */
  onSettled?: (session: CheckoutSession) => void
  /** Where the host's page says the customer came from (utm_*, referrer). */
  attribution?: Attribution
  /** Optional originating site brand key for customer notices; defaults to `BillingProvider`'s `brand`. */
  brand?: string
  appearance?: BillingAppearance
  className?: string
}

// A freeze whose answer never arrived may still have been committed on the
// server: keep its idempotency key and frozen request payload so a retry
// recovers the open checkout session instead of emptying the cart.
const UNANSWERED = new Set(["idempotency_key_in_use"])
const unanswered = (cause: unknown) =>
  !isBillingError(cause) ||
  cause.type === "local" ||
  cause.status >= 500 ||
  UNANSWERED.has(cause.code)

interface FreezeRequest {
  draftId: string
  expectedRevision: number
  expectedTotal: string
  attribution?: Attribution
  brand?: string
  idempotencyKey: string
}

/** The customer's cart: their draft checkout session. Requires `BillingProvider`. */
export function Cart({ client: given, ...props }: CartProps) {
  const context = useBillingContext()
  const client = given ?? context.client
  return <CartBody key={remoteScopeId(client)} client={client} {...props} />
}

function CartBody({
  client,
  onCheckout,
  onSettled,
  attribution,
  brand,
  appearance,
  className,
}: Omit<CartProps, "client"> & { client: BillingClient }) {
  useBillingStyles()
  const m = useMessages()
  const { brand: uiBrand } = useUiSettings()
  const resolvedBrand = (brand ?? uiBrand)?.trim() || undefined
  const mRef = React.useRef(m)
  React.useEffect(() => {
    mRef.current = m
  })
  const scales = useCurrencyScales()
  // undefined while loading; null when the customer has no draft.
  const [draft, setDraft] = React.useState<CheckoutSession | null>()
  const [session, setSession] = React.useState<CheckoutSession>()
  const [error, setError] = React.useState<string>()
  const [busy, setBusy] = React.useState(false)
  // A retry for the same cart freezes it once.
  const [key, setKey] = React.useState(() => crypto.randomUUID())
  const [pendingFreeze, setPendingFreeze] = React.useState<FreezeRequest>()

  React.useEffect(() => {
    const abort = new AbortController()
    client
      .getDraftCheckoutSession(abort.signal)
      .then(setDraft, (cause: unknown) => {
        if (!abort.signal.aborted) setError(mRef.current.error(cause))
      })
    return () => abort.abort()
  }, [client])

  // A refused edit reads the draft again: another device may have changed,
  // checked out or emptied it.
  const act = async (work: () => Promise<void>) => {
    if (busy) return
    setBusy(true)
    setError(undefined)
    try {
      await work()
    } catch (cause) {
      setError(m.error(cause))
      setPendingFreeze(undefined)
      setKey(crypto.randomUUID())
      setDraft(await client.getDraftCheckoutSession().catch(() => draft))
    } finally {
      setBusy(false)
    }
  }

  if (session && !onCheckout)
    return (
      <CheckoutPayment
        sessionId={session.id}
        session={session}
        client={client}
        onSettled={onSettled}
        appearance={appearance}
        className={className}
      />
    )
  if (draft === undefined)
    return error ? (
      <p role="alert" className="text-sm text-destructive">
        {error}
      </p>
    ) : (
      <LoadingSkeleton />
    )

  const lines = draft?.lines ?? []
  const currency = draft?.currency ?? ""
  const decimals = scales[currency.toUpperCase()] ?? 2
  const money = (amount: string) =>
    formatAmount(amount, currency, decimals, m.locale)
  const buyable = lines.length > 0 && lines.every((line) => !line.refusal)

  const remove = (priceId: string) =>
    act(async () => {
      setPendingFreeze(undefined)
      setDraft(await client.setDraftLine(priceId, { quantity: 0 }))
      setKey(crypto.randomUUID())
    })

  const purchase = async () => {
    if (busy || !draft) return
    const request: FreezeRequest = pendingFreeze ?? {
      draftId: draft.id,
      expectedRevision: draft.revision,
      expectedTotal: draft.amount_due ?? draft.total,
      ...(attribution ? { attribution } : {}),
      ...(resolvedBrand ? { brand: resolvedBrand } : {}),
      idempotencyKey: key,
    }
    setBusy(true)
    setError(undefined)
    try {
      const result = await client.createCheckoutSession(request)
      setPendingFreeze(undefined)
      setSession(result)
      onCheckout?.(result)
    } catch (cause) {
      setError(m.error(cause))
      if (unanswered(cause)) {
        setPendingFreeze(request)
      } else {
        setPendingFreeze(undefined)
        setKey(crypto.randomUUID())
        setDraft(await client.getDraftCheckoutSession().catch(() => draft))
      }
    } finally {
      setBusy(false)
    }
  }

  return (
    <div
      className={cn("orck grid gap-5", className)}
      data-orck-theme={appearanceTheme(appearance)}
      style={appearanceStyle(appearance)}
    >
      {lines.length === 0 ? (
        <p role="status" className="text-sm text-muted-foreground">
          {m.t("cart.empty")}
        </p>
      ) : (
        <div className="grid">
          {lines.map((line) => (
            <div
              key={line.price_id}
              className="grid gap-1 border-b border-border py-2 text-[13.5px]"
            >
              <div className="flex items-start justify-between gap-4">
                <span>{line.description || line.price_id}</span>
                <span className="whitespace-nowrap tabular-nums">
                  {money(line.amount)}
                </span>
              </div>
              <div className="flex items-center gap-2">
                {line.quantity != null && line.quantity > 1 ? (
                  <span className="text-[13px] text-muted-foreground">
                    {m.t("cart.quantity", { quantity: line.quantity })}
                  </span>
                ) : null}
                <button
                  type="button"
                  className="text-[13px] text-muted-foreground underline"
                  disabled={busy}
                  onClick={() => void remove(line.price_id)}
                >
                  {m.t("cart.remove")}
                </button>
              </div>
              {line.refusal ? (
                <p className="text-[13px] text-destructive">
                  {line.refusal.message}
                </p>
              ) : null}
            </div>
          ))}
          <AppliedDiscountRow
            discount={draft?.discount}
            discountAmount={draft?.discount_amount}
            formatMoney={money}
          />
          <div className="flex items-start justify-between gap-4 pt-3 text-[13.5px] font-semibold">
            <span>{m.t("cart.total")}</span>
            <span className="whitespace-nowrap tabular-nums">
              {money(draft?.total ?? "0")}
            </span>
          </div>
          {draft?.credited_amount && !isZeroDecimal(draft.credited_amount) ? (
            <>
              <div className="flex items-start justify-between gap-4 pt-1 text-[13.5px] text-muted-foreground">
                <span>{m.t("checkout.creditApplied")}</span>
                <span className="whitespace-nowrap tabular-nums">
                  {`−${money(draft.credited_amount)}`}
                </span>
              </div>
              <div className="flex items-start justify-between gap-4 pt-1 text-[13.5px] font-semibold">
                <span>{m.t("checkout.dueToday")}</span>
                <span className="whitespace-nowrap tabular-nums">
                  {money(draft.amount_due ?? draft.total)}
                </span>
              </div>
            </>
          ) : null}
        </div>
      )}
      {lines.length > 0 ? (
        <form
          className="grid gap-2"
          onSubmit={(event) => {
            event.preventDefault()
            void purchase()
          }}
        >
          <PayButton
            label={m.t("cart.checkout")}
            processing={busy}
            disabled={!buyable}
          />
          <button
            type="button"
            className="text-[13px] text-muted-foreground underline"
            disabled={busy}
            onClick={() =>
              void act(async () => {
                setPendingFreeze(undefined)
                await client.deleteDraftCheckoutSession()
                setDraft(null)
                setKey(crypto.randomUUID())
              })
            }
          >
            {m.t("cart.emptyCart")}
          </button>
        </form>
      ) : null}
      {error ? (
        <p role="alert" className="text-sm text-destructive">
          {error}
        </p>
      ) : null}
    </div>
  )
}
