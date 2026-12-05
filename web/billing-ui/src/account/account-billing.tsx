import { cn } from "cn"

import type { BillingAppearance } from "#orck/appearance"
import type { SendSolanaTransaction } from "#orck/client/client"
import { BillingUiRoot } from "#orck/scope"
import { PaymentHistory } from "./payment-history"
import { PaymentMethodsPanel } from "./payment-methods-panel"
import { UsagePanel } from "./usage-panel"
import {
  SubscriptionsPanel,
  type SubscriptionsPanelProps,
} from "./subscriptions-panel"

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
  historyPageSize?: number
  /** Shows the customer's usage over time in this currency (or unit). */
  usageCurrency?: string
  appearance?: BillingAppearance
  className?: string
}

/** Subscriptions, payment methods, history and, with `usageCurrency`, usage in one column. */
export function AccountBilling({
  defaultCountry,
  serverCardEntry,
  sendSolanaTransaction,
  plansHref,
  renderSubscriptionFooter,
  historyPageSize,
  usageCurrency,
  appearance,
  className,
}: AccountBillingProps) {
  return (
    <BillingUiRoot
      appearance={appearance}
      className={cn("grid gap-6", className)}
      data-testid="account-billing"
    >
      <SubscriptionsPanel
        sendSolanaTransaction={sendSolanaTransaction}
        plansHref={plansHref}
        renderSubscriptionFooter={renderSubscriptionFooter}
        serverCardEntry={serverCardEntry}
        appearance={appearance}
      />
      <PaymentMethodsPanel
        defaultCountry={defaultCountry}
        serverCardEntry={serverCardEntry}
        appearance={appearance}
      />
      <PaymentHistory pageSize={historyPageSize} appearance={appearance} />
      {usageCurrency ? (
        <UsagePanel currency={usageCurrency} appearance={appearance} />
      ) : null}
    </BillingUiRoot>
  )
}
