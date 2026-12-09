import { useMemo } from "react"

import { useMessages } from "../i18n/context"
import { useBillingMessages } from "../i18n/locales"
import {
  createTranslator,
  resolveMessages,
  type Translator,
  type BillingUiMessageBundle,
} from "../i18n/messages"
import { BillingUiRoot } from "../scope"
import type { BillingAppearance } from "../appearance"

import {
  contentOf,
  eventTypeOf,
  fieldOf,
  isPaymentFailure,
  isBillingNotification,
  billingNotificationAction,
  type BillingNotificationItem,
  type BillingNotificationActions,
} from "../lib/billing-notification"

/** Shared billing wording for an OpenRails notice. Hosts supply only their authorized destination URLs; a notice without one links to its own action. */
export function BillingNotification({
  item,
  actions = {},
  language,
  messages,
  appearance,
}: {
  item: BillingNotificationItem
  actions?: BillingNotificationActions
  language?: string
  messages?: BillingUiMessageBundle | readonly BillingUiMessageBundle[]
  appearance?: BillingAppearance
}) {
  const inherited = useMessages()
  const normalizedLanguageTag =
    language?.trim().replaceAll("_", "-") || undefined
  const { messages: loadedLocale } = useBillingMessages(normalizedLanguageTag)
  const effectiveLocale = normalizedLanguageTag ?? inherited.locale
  const translator = useMemo(() => {
    if (!normalizedLanguageTag && !messages) return inherited
    const overrides = messages
      ? Array.isArray(messages)
        ? messages
        : [messages as BillingUiMessageBundle]
      : []
    const bundles = loadedLocale ? [loadedLocale, ...overrides] : overrides
    return createTranslator(
      bundles.length > 0
        ? resolveMessages(bundles)
        : normalizedLanguageTag
          ? resolveMessages(undefined)
          : inherited.messages,
      undefined,
      effectiveLocale
    )
  }, [
    effectiveLocale,
    inherited,
    loadedLocale,
    messages,
    normalizedLanguageTag,
  ])
  const { t } = translator
  if (!isBillingNotification(item)) return null
  const type = eventTypeOf(item)
  const content = contentOf(item)
  const downgraded =
    type === "subscription_renewed" &&
    fieldOf(item, "downgrade_applied") === "true"
  let title: string
  let detail: string
  if (isPaymentFailure(type)) {
    title =
      type === "payment_method_update_required"
        ? t("billingNotifications.paymentMethodRequiredTitle")
        : type === "payment_authentication_required"
          ? t("billingNotifications.authenticationRequiredTitle")
          : type === "invoice_collection_stopped"
            ? t("billingNotifications.collectionStoppedTitle")
            : t("billingNotifications.paymentFailed")
    const status = fieldOf(item, "retry_status")
    const attempt = date(fieldOf(item, "next_attempt_at"), translator)
    detail =
      status === "scheduled" && attempt
        ? t("billingNotifications.retryScheduled", { date: attempt })
        : status === "payment_method_required"
          ? t("billingNotifications.paymentMethodRequired")
          : status === "stopped"
            ? t("billingNotifications.retryStopped")
            : t("billingNotifications.retryUnknown")
  } else if (type === "subscription_ended") {
    title = t("billingNotifications.membershipEnded")
    const ended = date(fieldOf(item, "ended_at"), translator)
    detail = ended
      ? t("billingNotifications.endedAt", { date: ended })
      : t("billingNotifications.ended")
  } else if (downgraded) {
    title = t("billingNotifications.membershipDowngraded")
    const from = fieldOf(item, "from_product_name")
    const to = fieldOf(item, "to_product_name")
    detail =
      from && to
        ? t("billingNotifications.downgradedTo", { from, to })
        : t("billingNotifications.downgraded")
  } else {
    // A notice billing has no wording of its own for: its own words.
    title = content.title
    detail = content.body
  }
  const action = billingNotificationAction(item)
  const href = actions[action] ?? actions.manage_billing ?? content.link?.url
  const label = actions[action]
    ? t(`billingNotifications.actions.${action}`)
    : actions.manage_billing
      ? t("billingNotifications.actions.manage_billing")
      : content.link?.label || t("billingNotifications.actions.manage_billing")
  return (
    <BillingUiRoot
      appearance={appearance}
      className="grid gap-2"
      data-orck="billing-notification"
    >
      <p className="font-medium">{title}</p>
      <p className="whitespace-pre-line text-muted-foreground">{detail}</p>
      {isPaymentFailure(type) && (
        <p className="text-muted-foreground">
          {t(`billingNotifications.instructions.${action}`)}
        </p>
      )}
      {href && (
        <a href={href} className="font-medium underline underline-offset-4">
          {label}
        </a>
      )}
    </BillingUiRoot>
  )
}

/** A notice's date, written in English ("December 3, 2026"), in the reader's locale; as written when it does not parse. */
function date(value: string, translator: Translator): string | undefined {
  if (!value) return undefined
  const at = Date.parse(value)
  if (!Number.isFinite(at)) return value
  return new Intl.DateTimeFormat(translator.locale, {
    dateStyle: "medium",
    timeZone: "UTC",
  }).format(new Date(at))
}
