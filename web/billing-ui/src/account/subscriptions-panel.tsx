import * as React from "react"
import { HugeiconsIcon } from "@hugeicons/react"
import { ArrowUpRight01Icon } from "@hugeicons/core-free-icons"
import { cn } from "cn"

import type { BillingAppearance } from "#orck/appearance"
import type { SendSolanaTransaction } from "#orck/client/client"
import type { Subscription } from "#orck/client/types"
import { Button, buttonVariants } from "#orck/components/ui/button"
import { Spinner } from "#orck/components/ui/spinner"
import { useMessages } from "#orck/i18n/context"
import { useSubscriptions, type SubscriptionsOptions } from "#orck/react/hooks"
import { useCurrencyScales } from "#orck/react/config"
import { useUiSettings } from "#orck/scope-context"
import {
  CancelSubscriptionDialog,
  type CancellationReasonOption,
} from "./cancel-dialog"
import { ChangeCardDialog } from "./change-card-dialog"
import { ChangePlan } from "./change-plan"
import { ResumeSubscriptionDialog } from "./resume-dialog"
import {
  brandName,
  changeable,
  formatDate,
  formatMoney,
  intervalLabel,
  isEnding,
  isLive,
  subscriptionName,
} from "./format"
import { EmptyState, ErrorState, ListSkeleton, Section } from "./section"
import { useNotice } from "./notice"
import { BillingStatusBadge } from "./status-badge"

export interface SubscriptionsPanelProps extends SubscriptionsOptions {
  /**
   * Wallet for Solana subscriptions: plan changes and the optional on-chain
   * cancellation.
   */
  sendSolanaTransaction?: SendSolanaTransaction
  /** Empty-state link to the host's plans page (uses `navigate` if set). */
  plansHref?: string
  /** Host content under a row, e.g. a plan-change control. */
  renderSubscriptionFooter?: (subscription: Subscription) => React.ReactNode
  /**
   * Offer a PSP whose `card_entry` is `server` for the new card a resume
   * takes: raw card numbers in this page (PCI SAQ D / SAQ A-EP). Default `false`.
   */
  serverCardEntry?: boolean
  /** Optional cancellation reason choices rendered inside the cancel dialog. */
  cancellationReasons?: readonly CancellationReasonOption[]
  appearance?: BillingAppearance
  className?: string
}

// Canceled engine subscriptions support choosing a new card before resume.
// Provider-managed and wallet subscriptions retain their own resume flow.
const resumesWithCard = (s: Subscription) =>
  (s.rail === "nmi" || s.rail === "stripe") && s.collection_policy === "engine"

export function SubscriptionsPanel({
  sendSolanaTransaction,
  plansHref,
  renderSubscriptionFooter,
  serverCardEntry = false,
  cancellationReasons,
  appearance,
  className,
  ...options
}: SubscriptionsPanelProps) {
  const m = useMessages()
  const { t } = m
  const { locale, navigate } = useUiSettings()
  const state = useSubscriptions(options)
  const scales = useCurrencyScales()
  const [canceling, setCanceling] = React.useState<Subscription | null>(null)
  const [resuming, setResuming] = React.useState<Subscription | null>(null)
  const [changingCard, setChangingCard] = React.useState<Subscription | null>(
    null
  )
  const [rowError, setRowError] = React.useState<{
    id: string
    message: string
  } | null>(null)
  const [notice, announce] = useNotice()
  const [now] = React.useState(() => Date.now())

  const rows = React.useMemo(() => {
    const list = state.subscriptions ?? []
    return [...list.filter(isLive), ...list.filter((s) => !isLive(s))]
  }, [state.subscriptions])

  const resume = async (s: Subscription, paymentMethodId: string | null) => {
    setRowError(null)
    if (resumesWithCard(s) && paymentMethodId !== s.payment_method_id) {
      const error = await state.setPaymentMethod(s.id, paymentMethodId)
      if (error) return error
    }
    const error = await state.resume(s.id)
    if (!error) {
      setResuming(null)
      announce(t("subscriptions.resumed"))
    }
    return error
  }

  const onChain = canceling?.rail === "solana"

  let body: React.ReactNode
  if (state.subscriptions === null && state.error) {
    body = <ErrorState error={state.error} onRetry={state.refetch} />
  } else if (state.subscriptions === null) {
    body = <ListSkeleton />
  } else if (rows.length === 0) {
    body = (
      <EmptyState
        title={t("subscriptions.empty")}
        description={t("subscriptions.emptyDescription")}
        action={
          plansHref ? (
            <a
              href={plansHref}
              className={buttonVariants({ variant: "outline", size: "sm" })}
              onClick={(event) => {
                if (!navigate) return
                event.preventDefault()
                navigate(plansHref)
              }}
            >
              {t("subscriptions.browsePlans")}
            </a>
          ) : null
        }
      />
    )
  } else {
    body = (
      <ul className="-my-1 divide-y divide-border">
        {rows.map((s) => {
          const live = isLive(s)
          const pending = state.pending[s.id]
          const name = subscriptionName(s, m)
          const price = s.price
            ? formatMoney(
                s.price.fixed.unit_amount,
                s.price.currency,
                scales,
                locale
              )
            : null
          const interval = intervalLabel(s.price, m)
          const periodEnd = formatDate(s.current_period_ends_at, locale)
          const accessEnd = formatDate(s.access?.ends_at, locale)
          const endedAt = formatDate(
            s.ended_at ?? s.canceled_at ?? s.current_period_ends_at,
            locale
          )
          const scheduled = isEnding(s)
          const canCancel = s.can_cancel
          const bookEndNeedsCancel = s.cancel_at_period_end && canCancel
          const renews =
            live &&
            !scheduled &&
            !!(
              s.price?.fixed.billing_interval_hours ||
              s.price?.fixed.billing_interval_months
            )
          // A renewal date already passed says when it was last paid, not
          // when it renews: the provider's next charge may not be known yet.
          const lastPaid =
            renews &&
            s.current_period_starts_at &&
            s.current_period_ends_at &&
            Date.parse(s.current_period_ends_at) <= now
              ? formatDate(s.current_period_starts_at, locale)
              : null
          const accessSummary = accessEnd
            ? t("subscriptions.endsOn", { date: accessEnd })
            : bookEndNeedsCancel
              ? null
              : t("subscriptions.noMorePayments")
          const when = !live
            ? s.status === "ended"
              ? t("subscriptions.noMorePayments")
              : endedAt && t("subscriptions.endedOn", { date: endedAt })
            : lastPaid
              ? t("subscriptions.lastPayment", { date: lastPaid })
              : renews && periodEnd
                ? t("subscriptions.renews", { date: periodEnd })
                : accessSummary
          const paidWith = !renews
            ? null
            : s.rail === "solana"
              ? t("subscriptions.wallet")
              : s.card?.last4
                ? t("subscriptions.paidWith", {
                    brand: brandName(
                      s.card.brand,
                      t("paymentMethods.fallbackBrand")
                    ),
                    last4: s.card.last4,
                  })
                : null
          const portal = live && !scheduled ? s.cancel_portal_url : null
          const canChangeCard =
            ((s.resumable && s.collection_policy === "engine") ||
              ((s.status === "active" || s.status === "past_due") &&
                !scheduled)) &&
            !portal &&
            s.rail !== "solana" &&
            (s.collection_policy === "engine" ||
              s.collection_policy === "nmi_schedule")
          const status =
            s.status !== "ended" &&
            s.cancel_at_period_end &&
            !bookEndNeedsCancel
              ? "cancel_scheduled"
              : s.status === "past_due" && s.dunning_state === "awaiting_method"
                ? "awaiting_method"
                : s.status
          const footer = renderSubscriptionFooter?.(s)
          return (
            <li
              key={s.id}
              data-testid="subscription-row"
              data-subscription-id={s.id}
              className="grid gap-3 py-4 @md:grid-cols-[1fr_auto] @md:items-center"
            >
              <div className="grid min-w-0 gap-1">
                <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
                  <span
                    className={cn(
                      "truncate text-sm font-semibold",
                      !live && "text-muted-foreground"
                    )}
                  >
                    {name}
                  </span>
                  <BillingStatusBadge status={status} />
                </div>
                {(!bookEndNeedsCancel || when) && (
                  <p className="text-sm text-muted-foreground tabular-nums">
                    {[when, paidWith].filter(Boolean).join(" · ") ||
                      t("common.notAvailable")}
                  </p>
                )}
                {price ? (
                  <p
                    className={cn(
                      "text-sm tabular-nums",
                      !live && "text-muted-foreground"
                    )}
                  >
                    <span className="font-medium">{price}</span>
                    {interval ? (
                      <span className="text-muted-foreground"> {interval}</span>
                    ) : null}
                  </p>
                ) : null}
                {s.status === "past_due" ? (
                  <p className="text-sm text-destructive">
                    {t("subscriptions.pastDue")}
                  </p>
                ) : null}
                {rowError?.id === s.id ? (
                  <p role="alert" className="text-sm text-destructive">
                    {rowError.message}
                  </p>
                ) : null}
              </div>
              <div className="flex flex-wrap gap-2 @md:justify-end">
                {s.resumable && !bookEndNeedsCancel ? (
                  <Button
                    variant="outline"
                    size="sm"
                    disabled={!!pending}
                    onClick={() => {
                      setRowError(null)
                      setResuming(s)
                    }}
                  >
                    {pending === "resume" ? <Spinner /> : null}
                    {pending === "resume"
                      ? t("subscriptions.updating")
                      : t("subscriptions.resume")}
                  </Button>
                ) : null}
                {portal ? (
                  <a
                    href={portal}
                    target="_blank"
                    rel="noopener noreferrer"
                    className={buttonVariants({
                      variant: "outline",
                      size: "sm",
                    })}
                  >
                    {t("subscriptions.manageAtProvider")}
                    <HugeiconsIcon icon={ArrowUpRight01Icon} aria-hidden />
                  </a>
                ) : null}
                {changeable(s) &&
                (s.rail !== "solana" || sendSolanaTransaction) ? (
                  <ChangePlan
                    subscription={s}
                    name={name}
                    pending={pending}
                    changeSubscription={state.changeSubscription}
                    sendSolanaTransaction={sendSolanaTransaction}
                    onChanged={announce}
                    appearance={appearance}
                  />
                ) : null}
                {canChangeCard ? (
                  <Button
                    variant="ghost"
                    size="sm"
                    disabled={!!pending}
                    aria-label={t("subscriptions.changeCardLabel", { name })}
                    onClick={() => {
                      setRowError(null)
                      setChangingCard(s)
                    }}
                  >
                    {pending === "payment_method" ? <Spinner /> : null}
                    {t("subscriptions.changeCard")}
                  </Button>
                ) : null}
                {canCancel ? (
                  <Button
                    size="sm"
                    className="bg-red-600 text-white hover:bg-red-700"
                    disabled={!!pending}
                    aria-label={t("subscriptions.cancelLabel", { name })}
                    onClick={() => {
                      setRowError(null)
                      setCanceling(s)
                    }}
                  >
                    {pending === "cancel" ||
                    (canceling?.id === s.id && !!pending) ? (
                      <Spinner />
                    ) : null}
                    {t("subscriptions.cancel")}
                  </Button>
                ) : null}
              </div>
              {footer ? (
                <div
                  data-testid="subscription-footer"
                  className="border-t border-border/60 pt-3 @md:col-span-2"
                >
                  {footer}
                </div>
              ) : null}
            </li>
          )
        })}
      </ul>
    )
  }

  return (
    <Section
      title={t("subscriptions.title")}
      description={t("subscriptions.description")}
      appearance={appearance}
      className={className}
      data-testid="subscriptions-panel"
    >
      {body}
      {state.subscriptions !== null && state.error ? (
        <div className="pt-3">
          <ErrorState error={state.error} onRetry={state.refetch} />
        </div>
      ) : null}
      {notice}
      <ChangeCardDialog
        key={`card-${changingCard?.id ?? "closed"}`}
        subscription={changingCard}
        name={changingCard ? subscriptionName(changingCard, m) : ""}
        onOpenChange={(open) => !open && setChangingCard(null)}
        appearance={appearance}
        pending={
          !!changingCard && state.pending[changingCard.id] === "payment_method"
        }
        onConfirm={async (paymentMethodId) => {
          if (!changingCard) return null
          const error = await state.setPaymentMethod(
            changingCard.id,
            paymentMethodId
          )
          if (!error) {
            setChangingCard(null)
            announce(t("changeCard.done"))
          }
          return error
        }}
      />
      <ChangeCardDialog
        key={`resume-${resuming?.id ?? "closed"}`}
        subscription={resuming && resumesWithCard(resuming) ? resuming : null}
        mode="resume"
        serverCardEntry={serverCardEntry}
        onOpenChange={(open) => !open && setResuming(null)}
        name={resuming ? subscriptionName(resuming, m) : ""}
        description={
          resuming?.price && resuming.current_period_ends_at
            ? t("resume.description", {
                price:
                  formatMoney(
                    resuming.price.fixed.unit_amount,
                    resuming.price.currency,
                    scales,
                    locale
                  ) ?? "",
                date: formatDate(resuming.current_period_ends_at, locale) ?? "",
              })
            : t("resume.descriptionNoDate")
        }
        pending={resuming ? !!state.pending[resuming.id] : false}
        onConfirm={(paymentMethodId) =>
          resuming ? resume(resuming, paymentMethodId) : Promise.resolve(null)
        }
        appearance={appearance}
      />
      <ResumeSubscriptionDialog
        open={!!resuming && !resumesWithCard(resuming)}
        onOpenChange={(open) => !open && setResuming(null)}
        name={resuming ? subscriptionName(resuming, m) : ""}
        price={
          resuming?.price
            ? formatMoney(
                resuming.price.fixed.unit_amount,
                resuming.price.currency,
                scales,
                locale
              )
            : null
        }
        date={formatDate(resuming?.current_period_ends_at, locale)}
        busy={resuming ? !!state.pending[resuming.id] : false}
        onConfirm={async () => {
          if (!resuming) return
          const error = await resume(resuming, null)
          if (error) {
            setRowError({ id: resuming.id, message: m.error(error) })
            setResuming(null)
          }
        }}
        appearance={appearance}
      />
      <CancelSubscriptionDialog
        key={canceling?.id ?? "closed"}
        open={canceling !== null}
        onOpenChange={(open) => !open && setCanceling(null)}
        name={canceling ? subscriptionName(canceling, m) : ""}
        onChain={onChain && !!sendSolanaTransaction}
        cancellationReasons={cancellationReasons}
        appearance={appearance}
        pending={canceling ? state.pending[canceling.id] : undefined}
        onConfirm={async (revokeOnChain, feedback) => {
          if (!canceling) return null
          const error = await state.cancel(
            canceling.id,
            sendSolanaTransaction,
            revokeOnChain,
            feedback
          )
          if (!error) announce(t("cancel.done"))
          return error
        }}
      />
    </Section>
  )
}
