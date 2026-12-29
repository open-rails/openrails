/** A notice OpenRails published: kind `openrails.<event type>`, data its message. */
export interface BillingNotificationItem {
  kind: string
  data?: unknown
}
export type BillingNotificationAction =
  | "update_payment_method"
  | "resubscribe"
  | "authenticate_payment"
  | "contact_support"
  | "manage_billing"
export type BillingNotificationActions = Partial<
  Record<BillingNotificationAction, string>
>

/** One fact of a notice: `type` "data" is not shown as written. */
export interface BillingNotificationField {
  key: string
  label?: string
  value: string
  type?: string
}

/** A notice's message: its words, keyed facts and one action. */
export interface BillingNotificationContent {
  title: string
  body: string
  fields: BillingNotificationField[]
  link?: { label: string; url: string }
  locale?: string
  brand?: string
}

const prefix = "openrails."

/** The event type an OpenRails notice tells; undefined for any other. */
export function eventTypeOf(item: BillingNotificationItem): string | undefined {
  return item.kind.startsWith(prefix)
    ? item.kind.slice(prefix.length)
    : undefined
}

export function contentOf(
  item: BillingNotificationItem
): BillingNotificationContent {
  const data: Record<string, unknown> =
    item.data && typeof item.data === "object" && !Array.isArray(item.data)
      ? (item.data as Record<string, unknown>)
      : {}
  const text = (v: unknown) => (typeof v === "string" ? v : "")
  const fields = (
    Array.isArray(data.fields) ? (data.fields as unknown[]) : []
  ).flatMap((f): BillingNotificationField[] => {
    if (!f || typeof f !== "object") return []
    const r = f as Record<string, unknown>
    return typeof r.key === "string"
      ? [
          {
            key: r.key,
            label: text(r.label),
            value: text(r.value),
            type: text(r.type),
          },
        ]
      : []
  })
  const link = data.link as { label?: unknown; url?: unknown } | undefined
  return {
    title: text(data.title),
    body: text(data.body),
    fields,
    link:
      link && typeof link.url === "string" && /^https?:\/\//.test(link.url)
        ? { label: text(link.label), url: link.url }
        : undefined,
    locale: text(data.locale) || undefined,
    brand: text(data.brand) || undefined,
  }
}

/** The value of the notice's field keyed key; "" for none. */
export function fieldOf(item: BillingNotificationItem, key: string): string {
  return contentOf(item).fields.find((f) => f.key === key)?.value ?? ""
}

/** The payment problems a notice asks the customer to act on. */
export function isPaymentFailure(eventType: string | undefined): boolean {
  return [
    "payment_method_failed",
    "payment_method_update_required",
    "payment_authentication_required",
    "invoice_collection_stopped",
  ].includes(eventType ?? "")
}

/** The event types OpenRails tells customers of; its operators' incidents
 * (`openrails.incident`) are not among them. */
const customerEventTypes = new Set([
  "access_renewal_reminder",
  "access_renewal_required",
  "account_delinquency_cleared",
  "account_delinquent",
  "agreement_revoked",
  "balance_depleted",
  "balance_low",
  "duplicate_billing_resolved",
  "invoice_collection_stopped",
  "invoice_due",
  "invoice_overdue",
  "one_off_purchase_completed",
  "payment_authentication_required",
  "payment_method_auto_updated",
  "payment_method_failed",
  "payment_method_update_required",
  "receivable_high",
  "refund_completed",
  "subscription_canceled",
  "subscription_changed",
  "subscription_ended",
  "subscription_plan_change_scheduled",
  "subscription_renewal_upcoming",
  "subscription_renewed",
  "subscription_reprice_scheduled",
  "subscription_started",
  "usage_charged",
])

/** A notice OpenRails tells a customer: billing renders it. */
export function isBillingNotification(item: BillingNotificationItem): boolean {
  return customerEventTypes.has(eventTypeOf(item) ?? "")
}

/** The notice's guidance, from its recovery_action field; not a claim that a debt remains open. */
export function billingNotificationAction(
  item: BillingNotificationItem
): BillingNotificationAction {
  const type = eventTypeOf(item)
  const action =
    fieldOf(item, "recovery_action") ||
    (type === "payment_method_update_required"
      ? "update_payment_method"
      : type === "payment_authentication_required"
        ? "authenticate_payment"
        : type === "access_renewal_required" ||
            type === "access_renewal_reminder"
          ? "resubscribe"
          : undefined)
  return action === "update_payment_method" ||
    action === "resubscribe" ||
    action === "authenticate_payment" ||
    action === "contact_support"
    ? action
    : "manage_billing"
}
