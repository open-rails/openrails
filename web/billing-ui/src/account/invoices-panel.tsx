import * as React from "react"
import { HugeiconsIcon } from "@hugeicons/react"
import { Cancel01Icon } from "@hugeicons/core-free-icons"
import { cn } from "cn"

import type { BillingAppearance } from "#orck/appearance"
import type { Invoice } from "#orck/client/types"
import { Button } from "#orck/components/ui/button"
import {
  Dialog,
  DialogClose,
  DialogContent,
  DialogDescription,
  DialogTitle,
} from "#orck/components/ui/dialog"
import { Spinner } from "#orck/components/ui/spinner"
import { useMessages } from "#orck/i18n/context"
import { isZeroDecimal } from "#orck/lib/money"

const InvoicePayment = React.lazy(() =>
  import("#orck/invoice-payment").then((m) => ({ default: m.InvoicePayment }))
)
import { useCurrencyScales } from "#orck/react/config"
import { useBillingContext } from "#orck/react/context"
import { useInvoices, type InvoicesOptions } from "#orck/react/hooks"
import { useUiSettings } from "#orck/scope-context"
import { useScopeProps } from "#orck/scope-props"
import { formatDate, formatMoney } from "./format"
import { useNotice } from "./notice"
import { EmptyState, ErrorState, ListSkeleton, Section } from "./section"
import { BillingStatusBadge } from "./status-badge"

export interface InvoicesPanelProps extends InvoicesOptions {
  /** Where a redirect PSP returns after paying an invoice. */
  returnUrl?: string
  /** Offer the customer's saved cards inside the pay-invoice modal. Default true. */
  savedPaymentMethods?: boolean
  /** Offer Apple Pay / Google Pay wallets inside the pay-invoice modal. Default false. */
  wallets?: boolean
  /** Called once an open invoice settles from the Pay now modal. */
  onPaid?: (invoice: Invoice) => void
  appearance?: BillingAppearance
  className?: string
}

function shortInvoiceId(id: string): string {
  return id.length > 14 ? `${id.slice(0, 12)}…` : id
}

function invoiceAmountDue(invoice: Invoice): string | null {
  if (invoice.usage?.amount_due !== undefined) return invoice.usage.amount_due
  if (invoice.amount_due != null) return invoice.amount_due
  if (invoice.status === "open") return invoice.total
  return null
}

function invoiceDueDate(invoice: Invoice): string | null {
  return (
    invoice.due_at ?? invoice.usage?.due_at ?? invoice.renewal?.due_at ?? null
  )
}

export function InvoicesPanel({
  returnUrl,
  savedPaymentMethods,
  wallets,
  onPaid,
  appearance,
  className,
  ...options
}: InvoicesPanelProps) {
  const m = useMessages()
  const { t } = m
  const { locale } = useUiSettings()
  const scope = useScopeProps(appearance)
  const { notify } = useBillingContext()
  const state = useInvoices(options)
  const scales = useCurrencyScales()
  const [expanded, setExpanded] = React.useState<Readonly<Record<string, boolean>>>(
    {}
  )
  const [paying, setPaying] = React.useState<Invoice | null>(null)
  const [notice, announce] = useNotice()

  const toggleExpanded = (id: string) =>
    setExpanded((prev) => ({ ...prev, [id]: !prev[id] }))

  let body: React.ReactNode
  const invoices = state.invoices
  if (invoices === null && state.error) {
    body = <ErrorState error={state.error} onRetry={state.refetch} />
  } else if (invoices === null) {
    body = <ListSkeleton rows={3} />
  } else if (invoices.length === 0) {
    body = (
      <EmptyState
        title={t("invoices.empty")}
        description={t("invoices.emptyDescription")}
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
        {invoices.map((inv) => {
          const isOpen = inv.status === "open"
          const isProcessing = isOpen && inv.payment.status === "processing"
          const isPayable =
            isOpen && inv.collection_owner === "engine" && !isProcessing
          const isExpanded = !!expanded[inv.id]
          const label =
            inv.number !== null && inv.number !== undefined
              ? t("invoices.invoiceNumber", { number: inv.number })
              : shortInvoiceId(inv.id)
          const issued = formatDate(inv.created_at, locale)
          const due = formatDate(invoiceDueDate(inv), locale)
          const total =
            formatMoney(inv.total, inv.currency, scales, locale) ??
            `${inv.total} ${inv.currency}`
          const rawDue = invoiceAmountDue(inv)
          const dueFormatted =
            rawDue && !isZeroDecimal(rawDue)
              ? (formatMoney(rawDue, inv.currency, scales, locale) ??
                `${rawDue} ${inv.currency}`)
              : null
          const showDueSeparately =
            dueFormatted !== null && (rawDue !== inv.total || isOpen)

          return (
            <li
              key={inv.id}
              data-testid="invoice-row"
              data-invoice-id={inv.id}
              className="grid gap-3 py-4"
            >
              <div className="grid gap-3 @md:grid-cols-[1fr_auto] @md:items-center">
                <div className="grid min-w-0 gap-1">
                  <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
                    <span className="truncate text-sm font-semibold">
                      {label}
                    </span>
                    <BillingStatusBadge status={inv.status} />
                  </div>
                  <p className="text-xs text-muted-foreground tabular-nums">
                    {[
                      issued && t("invoices.issued", { date: issued }),
                      due && t("invoices.due", { date: due }),
                    ]
                      .filter(Boolean)
                      .join(" · ") || t("common.notAvailable")}
                  </p>
                </div>

                <div className="flex flex-wrap items-center gap-2 @md:justify-end">
                  <div className="mr-1 text-right tabular-nums">
                    <div className="text-sm font-medium">{total}</div>
                    {showDueSeparately ? (
                      <div
                        data-testid="invoice-amount-due"
                        className="text-xs text-muted-foreground"
                      >
                        {t("invoices.amountDue", { amount: dueFormatted })}
                      </div>
                    ) : null}
                  </div>
                  {inv.lines.length > 0 ? (
                    <Button
                      type="button"
                      variant="ghost"
                      size="sm"
                      aria-expanded={isExpanded}
                      onClick={() => toggleExpanded(inv.id)}
                    >
                      {isExpanded
                        ? t("invoices.hideLines")
                        : t("invoices.showLines")}
                    </Button>
                  ) : null}
                  {isProcessing ? (
                    <span
                      data-testid="invoice-processing"
                      className="inline-flex items-center gap-1.5 text-xs font-medium text-muted-foreground"
                    >
                      <Spinner />
                      {t("invoices.processing")}
                    </span>
                  ) : isPayable ? (
                    <Button
                      type="button"
                      size="sm"
                      onClick={() => setPaying(inv)}
                    >
                      {t("invoices.payNow")}
                    </Button>
                  ) : null}
                </div>
              </div>

              {isExpanded ? (
                <div
                  data-testid="invoice-lines"
                  className="rounded-md border border-border/70 bg-muted/30 px-3 py-2"
                >
                  {inv.lines.length === 0 ? (
                    <p className="text-xs text-muted-foreground">
                      {t("invoices.noLines")}
                    </p>
                  ) : (
                    <ul className="divide-y divide-border/60 text-xs">
                      {inv.lines.map((line) => {
                        const lineAmount =
                          formatMoney(
                            line.amount,
                            inv.currency,
                            scales,
                            locale
                          ) ?? `${line.amount} ${inv.currency}`
                        const qty =
                          line.quantity !== null &&
                          line.quantity !== undefined &&
                          line.quantity !== 1
                            ? t("invoices.quantity", {
                                quantity: line.quantity,
                              })
                            : null
                        return (
                          <li
                            key={line.id}
                            className="flex items-start justify-between gap-3 py-2 first:pt-0 last:pb-0"
                          >
                            <div className="min-w-0">
                              <span className="font-medium">
                                {line.description}
                              </span>
                              {qty ? (
                                <span className="ml-2 text-muted-foreground">
                                  {qty}
                                </span>
                              ) : null}
                            </div>
                            <span className="shrink-0 font-medium tabular-nums">
                              {lineAmount}
                            </span>
                          </li>
                        )
                      })}
                    </ul>
                  )}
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
      title={t("invoices.title")}
      description={t("invoices.description")}
      appearance={appearance}
      className={className}
      data-testid="invoices-panel"
    >
      {body}
      {invoices !== null && state.error ? (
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
      <Dialog
        open={paying !== null}
        onOpenChange={(open) => {
          if (!open) setPaying(null)
        }}
      >
        <DialogContent
          className={cn(
            scope.className,
            "max-h-[calc(100dvh-2rem)] w-[460px] max-w-[calc(100vw-2rem)] gap-0 overflow-hidden bg-background p-6 text-foreground ring-0 [&>[data-slot=dialog-close]]:top-5 [&>[data-slot=dialog-close]]:right-5 [&>[data-slot=dialog-close]]:text-foreground"
          )}
          data-orck-theme={scope["data-orck-theme"]}
          style={scope.style}
          showCloseButton={false}
        >
          <DialogTitle className="sr-only">{t("invoices.payTitle")}</DialogTitle>
          <DialogDescription className="sr-only">
            {t("invoices.payDescription")}
          </DialogDescription>
          <div className="max-h-[calc(100dvh-5rem)] min-h-0 touch-pan-y [scrollbar-width:none] overflow-y-auto overscroll-contain pt-7 pr-6 [-webkit-overflow-scrolling:touch] [&::-webkit-scrollbar]:hidden">
            {paying ? (
              <React.Suspense
                fallback={
                  <div className="flex justify-center py-8">
                    <Spinner />
                  </div>
                }
              >
                <InvoicePayment
                  invoiceId={paying.id}
                  returnUrl={returnUrl}
                  savedPaymentMethods={savedPaymentMethods}
                  wallets={wallets}
                  appearance={appearance}
                  onSettled={(settled) => {
                    if (settled.status !== "paid") return
                    notify({ type: "invoice.paid", invoiceId: settled.id })
                    setPaying(null)
                    announce(t("invoices.paid"))
                    onPaid?.(settled)
                  }}
                />
              </React.Suspense>
            ) : null}
          </div>
          <DialogClose
            data-slot="dialog-close"
            render={
              <Button
                variant="ghost"
                className="absolute top-4 right-4"
                size="icon-sm"
              />
            }
          >
            <HugeiconsIcon icon={Cancel01Icon} strokeWidth={2} />
            <span className="sr-only">{t("common.close")}</span>
          </DialogClose>
        </DialogContent>
      </Dialog>
    </Section>
  )
}
