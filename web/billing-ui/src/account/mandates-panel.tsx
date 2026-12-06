import * as React from "react"
import { cn } from "cn"

import type { BillingAppearance } from "#orck/appearance"
import type { BillingError } from "#orck/client/errors"
import type { Mandate } from "#orck/client/types"
import { CardBrandPlate } from "#orck/components/card-brands"
import {
  AlertDialog,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "#orck/components/ui/alert-dialog"
import { Button } from "#orck/components/ui/button"
import { Spinner } from "#orck/components/ui/spinner"
import { useMessages } from "#orck/i18n/context"
import type { MessageKey, Translator } from "#orck/i18n/messages"
import { everyLabel } from "#orck/lib/period"
import { useCurrencyScales } from "#orck/react/config"
import { useMandates, type MandatesOptions } from "#orck/react/hooks"
import { useUiSettings } from "#orck/scope-context"
import { useScopeProps } from "#orck/scope-props"
import { cardText, formatDate, formatMoney, RESET } from "./format"
import { useNotice } from "./notice"
import { EmptyState, ErrorState, ListSkeleton, Section } from "./section"
import { BillingStatusBadge } from "./status-badge"

export interface MandatesPanelProps extends MandatesOptions {
  appearance?: BillingAppearance
  className?: string
}

function mandateInterval(mandate: Mandate, m: Translator): string | null {
  const sub = mandate.subscription
  if (!sub) return null
  if (sub.billing_interval_months)
    return m.plural("interval.every.month", sub.billing_interval_months)
  if (sub.billing_interval_hours)
    return everyLabel(sub.billing_interval_hours, m)
  return null
}

function revokeDescriptionKey(kind: Mandate["kind"]): MessageKey {
  switch (kind) {
    case "recurring":
      return "mandates.revokeRecurringDescription"
    case "unscheduled":
      return "mandates.revokeUnscheduledDescription"
    case "card_on_file":
      return "mandates.revokeCardOnFileDescription"
  }
}

export function MandatesPanel({
  appearance,
  className,
  ...options
}: MandatesPanelProps) {
  const m = useMessages()
  const { t } = m
  const { locale } = useUiSettings()
  const scope = useScopeProps(appearance)
  const state = useMandates(options)
  const scales = useCurrencyScales()
  const [revoking, setRevoking] = React.useState<Mandate | null>(null)
  const [dialogError, setDialogError] = React.useState<BillingError | null>(
    null
  )
  const [notice, announce] = useNotice()
  const revokingRef = React.useRef(false)

  const confirmRevoke = async () => {
    if (!revoking || state.pending[revoking.id] || revokingRef.current) return
    revokingRef.current = true
    setDialogError(null)
    try {
      const err = await state.revoke(revoking.id)
      if (err) {
        setDialogError(err)
        return
      }
      setRevoking(null)
      announce(t("mandates.revoked"))
    } finally {
      revokingRef.current = false
    }
  }

  let body: React.ReactNode
  const mandates = state.mandates
  if (mandates === null && state.error) {
    body = <ErrorState error={state.error} onRetry={state.refetch} />
  } else if (mandates === null) {
    body = <ListSkeleton rows={2} />
  } else if (mandates.length === 0) {
    body = (
      <EmptyState
        title={t("mandates.empty")}
        description={t("mandates.emptyDescription")}
      />
    )
  } else {
    body = (
      <ul
        className={cn(
          "-my-1 divide-y divide-border",
          state.loading && "opacity-60 transition-opacity"
        )}
        aria-busy={state.loading || undefined}
      >
        {mandates.map((mandate) => {
          const kindLabel = t(`mandates.kind.${mandate.kind}` as MessageKey)
          const live =
            mandate.status === "active" ||
            mandate.status === "requires_reconsent"
          const busy = !!state.pending[mandate.id]
          const accepted = formatDate(mandate.accepted_at, locale)
          const ended = formatDate(mandate.ended_at, locale)
          const nextCharge = formatDate(
            mandate.subscription?.next_charge_at,
            locale
          )
          const subPrice =
            mandate.subscription && mandate.currency
              ? (formatMoney(
                  mandate.subscription.amount,
                  mandate.currency,
                  scales,
                  locale
                ) ?? `${mandate.subscription.amount} ${mandate.currency}`)
              : null
          const interval = mandateInterval(mandate, m)
          const cardLabel = mandate.card ? cardText(mandate.card, m) : null

          return (
            <li
              key={mandate.id}
              data-testid="mandate-row"
              data-mandate-id={mandate.id}
              data-mandate-kind={mandate.kind}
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
                    {kindLabel}
                  </span>
                  <BillingStatusBadge status={mandate.status} />
                </div>

                {cardLabel ? (
                  <div className="flex items-center gap-2 text-sm text-muted-foreground tabular-nums">
                    {mandate.card?.brand ? (
                      <CardBrandPlate
                        brand={mandate.card.brand}
                        fallback={t("paymentMethods.fallbackBrand")}
                      />
                    ) : null}
                    <span>{cardLabel}</span>
                  </div>
                ) : null}

                {mandate.subscription ? (
                  <p className="text-sm tabular-nums">
                    <span className="font-medium">
                      {mandate.subscription.product}
                    </span>
                    {subPrice ? (
                      <span className="text-muted-foreground">
                        {" · "}
                        {subPrice}
                        {interval ? ` ${interval}` : ""}
                      </span>
                    ) : null}
                    {nextCharge && live ? (
                      <span className="text-muted-foreground">
                        {" · "}
                        {t("mandates.nextCharge", { date: nextCharge })}
                      </span>
                    ) : null}
                  </p>
                ) : null}

                <p className="text-xs text-muted-foreground tabular-nums">
                  {[
                    accepted && t("mandates.accepted", { date: accepted }),
                    ended && t("mandates.ended", { date: ended }),
                  ]
                    .filter(Boolean)
                    .join(" · ") || t("common.notAvailable")}
                </p>
              </div>

              {live ? (
                <div className="flex flex-wrap gap-2 @md:justify-end">
                  <Button
                    type="button"
                    variant="outline"
                    size="sm"
                    disabled={busy}
                    aria-label={t("mandates.revokeLabel", { kind: kindLabel })}
                    onClick={() => {
                      setDialogError(null)
                      setRevoking(mandate)
                    }}
                  >
                    {busy ? <Spinner /> : null}
                    {t("mandates.revoke")}
                  </Button>
                </div>
              ) : null}
            </li>
          )
        })}
      </ul>
    )
  }

  const dialogBusy = revoking ? !!state.pending[revoking.id] : false

  return (
    <Section
      title={t("mandates.title")}
      description={t("mandates.description")}
      appearance={appearance}
      className={className}
      data-testid="mandates-panel"
    >
      {body}
      {mandates !== null && state.error ? (
        <div className="pt-3">
          <ErrorState error={state.error} onRetry={state.refetch} />
        </div>
      ) : null}
      {state.hasMore ? (
        <div className="flex justify-center pt-4">
          <Button
            type="button"
            variant="outline"
            size="sm"
            disabled={state.loadingMore || state.loading}
            onClick={() => void state.loadMore()}
          >
            {state.loadingMore ? <Spinner /> : null}
            {state.loadingMore
              ? t("common.loadingMore")
              : t("common.loadMore")}
          </Button>
        </div>
      ) : null}
      {notice}
      <AlertDialog
        open={revoking !== null}
        onOpenChange={(open) => {
          if (!open && dialogBusy) return
          if (!open) {
            setRevoking(null)
            setDialogError(null)
          }
        }}
      >
        <AlertDialogContent
          className={`${scope.className} ${RESET} bg-popover text-popover-foreground`}
          data-orck-theme={scope["data-orck-theme"]}
          style={scope.style}
        >
          <AlertDialogHeader>
            <AlertDialogTitle>{t("mandates.revokeTitle")}</AlertDialogTitle>
            <AlertDialogDescription>
              {revoking ? t(revokeDescriptionKey(revoking.kind)) : null}
            </AlertDialogDescription>
          </AlertDialogHeader>
          {dialogError ? (
            <p role="alert" className="text-sm text-destructive">
              {m.error(dialogError)}
            </p>
          ) : null}
          <AlertDialogFooter>
            <AlertDialogCancel disabled={dialogBusy}>
              {t("common.cancel")}
            </AlertDialogCancel>
            <Button
              type="button"
              variant="destructive"
              disabled={dialogBusy}
              onClick={() => void confirmRevoke()}
            >
              {dialogBusy ? <Spinner /> : null}
              {dialogBusy ? t("mandates.revoking") : t("mandates.revokeConfirm")}
            </Button>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </Section>
  )
}
