import * as React from "react"
import { cn } from "cn"

import type { BillingAppearance } from "#orck/appearance"
import type { SendSolanaTransaction } from "#orck/client/client"
import type { Invoice } from "#orck/client/types"
import { Button } from "#orck/components/ui/button"
import { useMessages } from "#orck/i18n/context"
import type { CancellationReasonOption } from "#orck/react/context"
import { BillingUiRoot } from "#orck/scope"
import { CreditBalancePanel } from "./credit-balance-panel"
import { InvoicesPanel } from "./invoices-panel"
import { MandatesPanel } from "./mandates-panel"
import { PaymentHistory } from "./payment-history"
import { PaymentMethodsPanel } from "./payment-methods-panel"
import {
  SubscriptionsPanel,
  type SubscriptionsPanelProps,
} from "./subscriptions-panel"
import { UsagePanel } from "./usage-panel"

export type AccountBillingLayout = "stack" | "tabs"

export interface AccountBillingProps {
  /** Billing country to preselect when adding a card. */
  defaultCountry?: string
  /**
   * Offer a PSP whose `card_entry` is `server` for new cards: raw card numbers
   * in this page (PCI SAQ D / SAQ A-EP). Default `false`.
   */
  serverCardEntry?: boolean
  sendSolanaTransaction?: SendSolanaTransaction
  plansHref?: string
  renderSubscriptionFooter?: SubscriptionsPanelProps["renderSubscriptionFooter"]
  /** Optional cancellation reason choices rendered inside the cancel dialog. */
  cancellationReasons?: readonly CancellationReasonOption[]
  historyPageSize?: number
  /** Shows the customer's usage over time in this currency (or unit). */
  usageCurrency?: string
  /** Presentation layout for the billing sections. Default `"stack"`. */
  layout?: AccountBillingLayout
  /** Show the subscriptions panel. Default `true`. */
  showSubscriptions?: boolean
  /** Show the payment methods panel. Default `true`. */
  showPaymentMethods?: boolean
  /** Show the invoices panel. Default `true`. */
  showInvoices?: boolean
  /** Show the credit balance panel. Default `true`. */
  showCreditBalance?: boolean
  /** Show the authorizations (mandates) panel. Default `true`. */
  showMandates?: boolean
  /** Show the payment history panel. Default `true`. */
  showPaymentHistory?: boolean
  /** Where a redirect PSP returns after paying an invoice from the invoices panel. */
  invoiceReturnUrl?: string
  /** Called when an open invoice settles from the invoices panel. */
  onInvoicePaid?: (invoice: Invoice) => void
  /** Optional top-up action callback in the credit balance panel. */
  onTopUp?: (currency: string) => void
  /** Optional top-up link URL in the credit balance panel. */
  topUpHref?: string
  /** Allow editing the low-balance alert line in the credit balance panel. Default `true`. */
  allowLowBalanceEdit?: boolean
  appearance?: BillingAppearance
  className?: string
}

interface SectionEntry {
  id: string
  label: string
  render: () => React.ReactNode
}

/**
 * Self-service customer billing portal: subscriptions, payment methods,
 * invoices, credit balance, authorizations (mandates), payment history, and
 * optional usage in one stack or tabbed view.
 */
export function AccountBilling({
  defaultCountry,
  serverCardEntry,
  sendSolanaTransaction,
  plansHref,
  renderSubscriptionFooter,
  cancellationReasons,
  historyPageSize,
  usageCurrency,
  layout = "stack",
  showSubscriptions = true,
  showPaymentMethods = true,
  showInvoices = true,
  showCreditBalance = true,
  showMandates = true,
  showPaymentHistory = true,
  invoiceReturnUrl,
  onInvoicePaid,
  onTopUp,
  topUpHref,
  allowLowBalanceEdit,
  appearance,
  className,
}: AccountBillingProps) {
  const { t } = useMessages()

  const sections: SectionEntry[] = []
  if (showSubscriptions) {
    sections.push({
      id: "subscriptions",
      label: t("account.subscriptions"),
      render: () => (
        <SubscriptionsPanel
          sendSolanaTransaction={sendSolanaTransaction}
          plansHref={plansHref}
          renderSubscriptionFooter={renderSubscriptionFooter}
          serverCardEntry={serverCardEntry}
          cancellationReasons={cancellationReasons}
          appearance={appearance}
        />
      ),
    })
  }
  if (showPaymentMethods) {
    sections.push({
      id: "paymentMethods",
      label: t("account.paymentMethods"),
      render: () => (
        <PaymentMethodsPanel
          defaultCountry={defaultCountry}
          serverCardEntry={serverCardEntry}
          appearance={appearance}
        />
      ),
    })
  }
  if (showInvoices) {
    sections.push({
      id: "invoices",
      label: t("account.invoices"),
      render: () => (
        <InvoicesPanel
          returnUrl={invoiceReturnUrl}
          onPaid={onInvoicePaid}
          appearance={appearance}
        />
      ),
    })
  }
  if (showCreditBalance) {
    sections.push({
      id: "creditBalance",
      label: t("account.creditBalance"),
      render: () => (
        <CreditBalancePanel
          onTopUp={onTopUp}
          topUpHref={topUpHref}
          allowLowBalanceEdit={allowLowBalanceEdit}
          appearance={appearance}
        />
      ),
    })
  }
  if (showMandates) {
    sections.push({
      id: "mandates",
      label: t("account.mandates"),
      render: () => <MandatesPanel appearance={appearance} />,
    })
  }
  if (showPaymentHistory) {
    sections.push({
      id: "history",
      label: t("account.history"),
      render: () => (
        <PaymentHistory pageSize={historyPageSize} appearance={appearance} />
      ),
    })
  }
  if (usageCurrency) {
    sections.push({
      id: "usage",
      label: t("account.usage"),
      render: () => (
        <UsagePanel currency={usageCurrency} appearance={appearance} />
      ),
    })
  }

  const [selectedTab, setSelectedTab] = React.useState<string>(
    sections[0]?.id ?? ""
  )
  const tabsId = React.useId()
  const activeTab = sections.some((s) => s.id === selectedTab)
    ? selectedTab
    : (sections[0]?.id ?? "")
  const activeSection = sections.find((s) => s.id === activeTab)

  return (
    <BillingUiRoot
      appearance={appearance}
      className={cn("grid gap-6", className)}
      data-testid="account-billing"
    >
      {layout === "tabs" && sections.length > 1 ? (
        <>
          <div
            role="tablist"
            aria-label={t("account.tabsLabel")}
            className="flex flex-wrap gap-2"
            data-testid="account-billing-tabs"
          >
            {sections.map((section, index) => {
              const selected = section.id === activeTab
              // One tab stop; arrows, Home and End move and select.
              const onKeyDown = (event: React.KeyboardEvent) => {
                const last = sections.length - 1
                const next =
                  event.key === "ArrowRight" || event.key === "ArrowDown"
                    ? index === last ? 0 : index + 1
                    : event.key === "ArrowLeft" || event.key === "ArrowUp"
                      ? index === 0 ? last : index - 1
                      : event.key === "Home"
                        ? 0
                        : event.key === "End"
                          ? last
                          : null
                if (next === null) return
                event.preventDefault()
                const target = sections[next]!
                setSelectedTab(target.id)
                document.getElementById(`${tabsId}-tab-${target.id}`)?.focus()
              }
              return (
                <Button
                  key={section.id}
                  id={`${tabsId}-tab-${section.id}`}
                  type="button"
                  role="tab"
                  size="sm"
                  variant={selected ? "default" : "outline"}
                  aria-selected={selected}
                  aria-controls={
                    selected ? `${tabsId}-panel-${section.id}` : undefined
                  }
                  tabIndex={selected ? 0 : -1}
                  onClick={() => setSelectedTab(section.id)}
                  onKeyDown={onKeyDown}
                >
                  {section.label}
                </Button>
              )
            })}
          </div>
          {activeSection ? (
            <div
              id={`${tabsId}-panel-${activeSection.id}`}
              role="tabpanel"
              aria-labelledby={`${tabsId}-tab-${activeSection.id}`}
            >
              {activeSection.render()}
            </div>
          ) : null}
        </>
      ) : (
        sections.map((section) => (
          <React.Fragment key={section.id}>{section.render()}</React.Fragment>
        ))
      )}
    </BillingUiRoot>
  )
}
