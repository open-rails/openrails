import * as React from "react"

import { formatDate, formatStoredAmount } from "#orba/lib/format"
import { Link } from "#orba/router"

import { recordPath } from "./model"

export function TechnicalDetails({
  value,
  meta,
}: {
  value: Record<string, unknown>
  meta?: Record<string, unknown>
}) {
  const combined = meta ? { ...meta, ...value } : value
  return (
    <details
      className="rounded-md border bg-muted/20 px-3 py-2 text-xs"
      data-testid="technical-details"
    >
      <summary className="cursor-pointer font-medium text-muted-foreground select-none hover:text-foreground">
        Technical details
      </summary>
      <div className="mt-2 grid gap-3">
        <Body value={combined} technical />
        <div className="grid gap-1">
          <span className="text-muted-foreground">Raw JSON</span>
          <pre className="max-h-64 overflow-auto rounded bg-muted/50 p-2 font-mono text-[11px]">
            {JSON.stringify(combined, null, 2)}
          </pre>
        </div>
      </div>
    </details>
  )
}

const HUMAN_EVIDENCE_LABELS: Record<string, string> = {
  operations: "Held operations",
  by_type: "By operation type",
  reads: "Held reads",
  manual_rebill: "Manual rebill",
  provider_cancel: "Cancel at provider",
  subscription_collection: "Charge renewal",
  invoice_collection: "Charge invoice",
  card_sale: "Card charge",
  refund: "Refund",
  tier_change: "Change tier",
  price_migration_push: "Push price migration",
  price_migration_release: "Release price migration",
  method_delete: "Delete payment method",
  nmi_schedule_pause: "Pause NMI schedule",
  nmi_card_vault: "Update NMI vault",
  nmi_vault_discard: "Discard NMI vault",
  nmi_payment_source_update: "Update NMI payment source",
  nmi_recurring_confirmation: "Confirm NMI schedule",
  stripe_resume_subscription: "Resume Stripe subscription",
  stripe_payment_method_domain: "Register Stripe domain",
  stripe_subscription_item: "Update Stripe item",
  solana_pull: "Solana renewal",
  customer_notice: "Customer notice",
}

function evidenceKeyLabel(name: string, technical: boolean): string {
  if (technical) return name
  return HUMAN_EVIDENCE_LABELS[name] ?? name
}

// Body is a record's redacted body or an incident's evidence, as fields: an
// amount as money in its currency (a <prefix>_amount's <prefix>_currency
// beside it, else its object's currency, else the nearest enclosing one), a
// total by currency as money, an instant as a date, and a customer's,
// subscription's, payment's or invoice's id as a link to its page. Internal
// action-offer payloads are omitted.
export function Body({
  value,
  inherited = "",
  technical = false,
}: {
  value: Record<string, unknown>
  inherited?: string
  technical?: boolean
}) {
  const own = typeof value.currency === "string" ? value.currency : inherited
  const fields = Object.entries(value).filter(
    ([k, v]) =>
      k !== "actions" &&
      k !== "recommended_action" &&
      v !== null &&
      v !== "" &&
      v !== undefined
  )
  return (
    <dl className="grid grid-cols-[minmax(6rem,auto)_1fr] gap-x-3 gap-y-0.5 text-xs">
      {fields.map(([name, v]) => {
        const sibling = name.endsWith("_amount")
          ? value[name.slice(0, -"amount".length) + "currency"]
          : undefined
        return (
          <React.Fragment key={name}>
            <dt className="text-muted-foreground">
              {evidenceKeyLabel(name, technical)}
            </dt>
            <dd
              className="min-w-0 [overflow-wrap:anywhere]"
              data-field={technical ? undefined : name}
            >
              <EvidenceField
                name={name}
                value={v}
                currency={typeof sibling === "string" ? sibling : own}
                inherited={own}
                technical={technical}
              />
            </dd>
          </React.Fragment>
        )
      })}
    </dl>
  )
}

function EvidenceField({
  name,
  value,
  currency,
  inherited,
  technical = false,
}: {
  name: string
  value: unknown
  currency: string
  inherited: string
  technical?: boolean
}): React.ReactNode {
  if (Array.isArray(value))
    return value.length ? (
      <ol className="grid gap-1">
        {value.map((v, i) => (
          <li key={i} className="border-l pl-2">
            <EvidenceField
              name={name}
              value={v}
              currency={currency}
              inherited={inherited}
              technical={technical}
            />
          </li>
        ))}
      </ol>
    ) : (
      "—"
    )
  if (value && typeof value === "object") {
    const entries = value as Record<string, unknown>
    if (name === "totals" || name.endsWith("_totals"))
      return Object.entries(entries)
        .map(([c, amount]) => formatStoredAmount(String(amount), c))
        .join(" + ")
    return <Body value={entries} inherited={inherited} technical={technical} />
  }
  const text = String(value)
  if (currency && /(^|_)amount$/.test(name) && /^-?\d+$/.test(text))
    return formatStoredAmount(text, currency)
  if (name.endsWith("_at")) return formatDate(text)
  const to = recordPath(name, text)
  if (to)
    return (
      <Link className="font-mono underline-offset-2 hover:underline" to={to}>
        {text}
      </Link>
    )
  if (!technical && typeof value === "number" && Number.isInteger(value)) {
    return <span className="tabular-nums">{value.toLocaleString()}</span>
  }
  return <span className="font-mono">{text}</span>
}
