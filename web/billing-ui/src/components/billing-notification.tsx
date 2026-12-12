import { useInsertionEffect, useMemo } from "react"

import {
  appearanceStyle,
  appearanceTheme,
  type BillingAppearance,
} from "../appearance"
import { interpolate, type MessageVars } from "../i18n/interpolate"
import { useBillingMessages } from "../i18n/locales"
import type { BillingUiMessageBundle, MessageKey } from "../i18n/messages"
import { useOptionalMessages } from "../i18n/messages-context"
import { enBillingNotifications } from "../locales/en-notifications"
import { useUiSettings } from "../scope-context"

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

const FULL_STYLE_ID = "billing-ui-styles"
const NOTIFICATION_STYLE_ID = "billing-ui-notification-styles"
const NOTIFICATION_CSS = [
  '.orck[data-orck="billing-notification"]:not([data-orck-theme="inherit"]){--foreground:oklch(0.141 0.005 285.823);--muted-foreground:oklch(0.552 0.016 285.938);--orck-font:"Instrument Sans Variable","Instrument Sans",-apple-system,"Segoe UI",Roboto,"Helvetica Neue",Arial,sans-serif;font-family:var(--orck-font)}',
  '.orck[data-orck="billing-notification"][data-orck-theme="dark"]{--foreground:oklch(0.985 0 0);--muted-foreground:oklch(0.705 0.015 285.938)}',
  '@media (prefers-color-scheme:dark){.orck[data-orck="billing-notification"][data-orck-theme="auto"]{--foreground:oklch(0.985 0 0);--muted-foreground:oklch(0.705 0.015 285.938)}}',
  '.orck[data-orck="billing-notification"][data-orck-theme="inherit"]{font-family:inherit}',
  '.orck[data-orck="billing-notification"]{color:var(--foreground);-webkit-font-smoothing:antialiased;display:grid;gap:.5rem}',
  '.orck[data-orck="billing-notification"] .font-medium{font-weight:500}',
  '.orck[data-orck="billing-notification"] .whitespace-pre-line{white-space:pre-line}',
  '.orck[data-orck="billing-notification"] .text-muted-foreground{color:var(--muted-foreground)}',
  '.orck[data-orck="billing-notification"] .underline{text-decoration-line:underline}',
  '.orck[data-orck="billing-notification"] .underline-offset-4{text-underline-offset:4px}',
].join("")

function installNotificationStyles(nonce?: string) {
  if (typeof document === "undefined") return
  if (document.getElementById(FULL_STYLE_ID)) return
  const existing = document.getElementById(
    NOTIFICATION_STYLE_ID
  ) as HTMLStyleElement | null
  if (!existing) {
    const style = document.createElement("style")
    style.id = NOTIFICATION_STYLE_ID
    style.setAttribute("data-billing-ui", "notification")
    if (nonce) style.nonce = nonce
    style.textContent = NOTIFICATION_CSS
    ;(document.head || document.documentElement)?.appendChild(style)
    return
  }
  if (nonce && !existing.nonce) {
    const next = document.createElement("style")
    next.id = NOTIFICATION_STYLE_ID
    next.setAttribute("data-billing-ui", "notification")
    next.nonce = nonce
    next.textContent = NOTIFICATION_CSS
    if (typeof existing.replaceWith === "function") {
      existing.replaceWith(next)
    } else {
      const parent =
        existing.parentNode ?? document.head ?? document.documentElement
      existing.parentNode?.removeChild(existing)
      parent?.appendChild(next)
    }
  }
}

type Tree = { [key: string]: string | Tree }

function mergeTree(target: Tree, source: Tree): Tree {
  const out: Tree = { ...target }
  for (const [key, value] of Object.entries(source)) {
    if (value === undefined || value === null) continue
    const current = out[key]
    if (typeof value === "string") {
      if (value !== "") out[key] = value
    } else if (typeof current === "object") {
      out[key] = mergeTree(current, value)
    } else {
      out[key] = mergeTree({}, value)
    }
  }
  return out
}

function lookupTree(tree: Tree, key: string): string | undefined {
  let node: unknown = tree
  for (const part of key.split(".")) {
    if (!node || typeof node !== "object") return undefined
    node = (node as Tree)[part]
  }
  return typeof node === "string" ? node : undefined
}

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
  const settings = useUiSettings()
  const resolvedAppearance = appearance ?? settings.appearance
  useInsertionEffect(() => {
    installNotificationStyles(settings.nonce)
  }, [settings.nonce])

  const inherited = useOptionalMessages()
  const normalizedLanguageTag =
    language?.trim().replaceAll("_", "-") || undefined
  const { messages: loadedLocale } = useBillingMessages(normalizedLanguageTag)
  const effectiveLocale = normalizedLanguageTag ?? inherited?.locale

  const t = useMemo(() => {
    if (!normalizedLanguageTag && !messages && inherited) {
      return (key: string, vars?: MessageVars) =>
        inherited.t(`billingNotifications.${key}` as MessageKey, vars)
    }
    const overrides = messages
      ? Array.isArray(messages)
        ? messages
        : [messages as BillingUiMessageBundle]
      : []
    const base = (
      !normalizedLanguageTag && inherited
        ? inherited.messages.billingNotifications
        : enBillingNotifications
    ) as unknown as Tree
    let tree = base
    if (loadedLocale?.billingNotifications) {
      tree = mergeTree(tree, loadedLocale.billingNotifications as unknown as Tree)
    }
    for (const bundle of overrides) {
      if (bundle.billingNotifications) {
        tree = mergeTree(tree, bundle.billingNotifications as unknown as Tree)
      }
    }
    return (key: string, vars?: MessageVars) => {
      const value = lookupTree(tree, key)
      return value === undefined
        ? `billingNotifications.${key}`
        : interpolate(value, vars)
    }
  }, [inherited, loadedLocale, messages, normalizedLanguageTag])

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
        ? t("paymentMethodRequiredTitle")
        : type === "payment_authentication_required"
          ? t("authenticationRequiredTitle")
          : type === "invoice_collection_stopped"
            ? t("collectionStoppedTitle")
            : t("paymentFailed")
    const status = fieldOf(item, "retry_status")
    const attempt = formatDate(fieldOf(item, "next_attempt_at"), effectiveLocale)
    detail =
      status === "scheduled" && attempt
        ? t("retryScheduled", { date: attempt })
        : status === "payment_method_required"
          ? t("paymentMethodRequired")
          : status === "stopped"
            ? t("retryStopped")
            : t("retryUnknown")
  } else if (type === "subscription_ended") {
    title = t("membershipEnded")
    const ended = formatDate(fieldOf(item, "ended_at"), effectiveLocale)
    detail = ended ? t("endedAt", { date: ended }) : t("ended")
  } else if (downgraded) {
    title = t("membershipDowngraded")
    const from = fieldOf(item, "from_product_name")
    const to = fieldOf(item, "to_product_name")
    detail =
      from && to ? t("downgradedTo", { from, to }) : t("downgraded")
  } else {
    // A notice billing has no wording of its own for: its own words.
    title = content.title
    detail = content.body
  }
  const action = billingNotificationAction(item)
  const href = actions[action] ?? actions.manage_billing ?? content.link?.url
  const label = actions[action]
    ? t(`actions.${action}`)
    : actions.manage_billing
      ? t("actions.manage_billing")
      : content.link?.label || t("actions.manage_billing")
  return (
    <div
      data-orck-theme={appearanceTheme(resolvedAppearance)}
      className="orck grid gap-2"
      style={appearanceStyle(resolvedAppearance)}
      data-orck="billing-notification"
    >
      <p className="font-medium">{title}</p>
      <p className="whitespace-pre-line text-muted-foreground">{detail}</p>
      {isPaymentFailure(type) && (
        <p className="text-muted-foreground">{t(`instructions.${action}`)}</p>
      )}
      {href && (
        <a href={href} className="font-medium underline underline-offset-4">
          {label}
        </a>
      )}
    </div>
  )
}

/** A notice's date, written in English ("December 3, 2026"), in the reader's locale; as written when it does not parse. */
function formatDate(value: string, locale?: string): string | undefined {
  if (!value) return undefined
  const at = Date.parse(value)
  if (!Number.isFinite(at)) return value
  return new Intl.DateTimeFormat(locale, {
    dateStyle: "medium",
    timeZone: "UTC",
  }).format(new Date(at))
}
