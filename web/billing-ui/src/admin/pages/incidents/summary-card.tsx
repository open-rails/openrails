import { useQuery } from "@tanstack/react-query"

import { useAdminServices } from "#orba/context"
import { useAdminArea } from "#orba/lib/capabilities"
import { formatDate, formatDay, railLabel, shortId } from "#orba/lib/format"
import { Link } from "#orba/router"
import type { Incident } from "#orck/wire"

import {
  formatAfterCancelGap,
  formatBlastRefundAmount,
  formatEndReason,
  formatHydratedCustomer,
  formatStoredAmountWithCode,
  isDuplicateRecord,
  type IncidentFacts,
} from "./summary"

// IncidentSummaryCard surfaces who is affected and what happened in plain
// English, hydrating the live customer record at render time without storing
// PII in incident evidence.
export function IncidentSummaryCard({
  incident,
  facts,
  compact = false,
}: {
  incident: Incident
  facts: IncidentFacts
  compact?: boolean
}) {
  const { adminQueries } = useAdminServices()
  const canReadCustomers = useAdminArea()
  const customerId = facts.customerId ?? ""
  const { data: customer } = useQuery({
    ...adminQueries.customer(customerId),
    enabled: Boolean(customerId) && canReadCustomers && !incident.deployment,
    retry: false,
  })
  const customerDisplay = formatHydratedCustomer(customer, customerId)
  const customerNode = customerId ? (
    <Link
      to={`/customers/${encodeURIComponent(customerId)}`}
      className="font-medium underline underline-offset-2"
      data-testid="summary-customer-link"
    >
      {customerDisplay}
    </Link>
  ) : (
    <span className="font-medium">A customer</span>
  )

  const effectiveCancelAt = facts.canceledAt ?? facts.endedAt
  const afterCancelGap = formatAfterCancelGap(
    facts.chargedAt,
    effectiveCancelAt
  )
  const endReasonLabel = formatEndReason(facts.endReason)
  const formattedAmount =
    facts.amount && facts.currency
      ? formatStoredAmountWithCode(facts.amount, facts.currency)
      : null
  const refundableSummary = formatBlastRefundAmount(facts)
  const railName = facts.rail ? railLabel(facts.rail) : null

  const sentenceShowsCustomer =
    Boolean(customerId) && incident.type !== "drift.unlinked_schedule"
  const chips: { label: string; to: string; value: string; testId: string }[] =
    []
  if (customerId && !sentenceShowsCustomer) {
    chips.push({
      label: "Customer",
      to: `/customers/${encodeURIComponent(customerId)}`,
      value:
        customerDisplay !== customerId
          ? customerDisplay
          : shortId(customerId, 12),
      testId: "chip-customer",
    })
  }
  if (facts.duplicateSubscriptionId) {
    chips.push({
      label: "Duplicate subscription",
      to: `/subscriptions/${encodeURIComponent(facts.duplicateSubscriptionId)}`,
      value: shortId(facts.duplicateSubscriptionId, 16),
      testId: "chip-duplicate-subscription",
    })
  }
  if (facts.keptSubscriptionId) {
    chips.push({
      label: "Kept subscription",
      to: `/subscriptions/${encodeURIComponent(facts.keptSubscriptionId)}`,
      value: shortId(facts.keptSubscriptionId, 16),
      testId: "chip-kept-subscription",
    })
  } else if (facts.subscriptionId) {
    chips.push({
      label: "Subscription",
      to: `/subscriptions/${encodeURIComponent(facts.subscriptionId)}`,
      value: shortId(facts.subscriptionId, 16),
      testId: "chip-subscription",
    })
  }
  if (facts.paymentId) {
    chips.push({
      label: isDuplicateRecord(facts) ? "Latest payment" : "Payment",
      to: `/payments/${encodeURIComponent(facts.paymentId)}`,
      value: shortId(facts.paymentId, 16),
      testId: "chip-payment",
    })
  }
  if (facts.invoiceId) {
    chips.push({
      label: "Invoice",
      to: `/invoices/${encodeURIComponent(facts.invoiceId)}`,
      value: shortId(facts.invoiceId, 16),
      testId: "chip-invoice",
    })
  }

  return (
    <section
      className="grid gap-3 rounded-lg border bg-card p-4 text-sm"
      data-testid="incident-summary"
    >
      {incident.type === "pull.charge.after_cancel" ? (
        <div className="grid gap-1">
          <p className="leading-relaxed">
            {customerNode}
            {" was charged "}
            {formattedAmount ? <strong>{formattedAmount}</strong> : "again"}
            {facts.chargedAt ? (
              <>
                {" on "}
                <strong>{formatDay(facts.chargedAt)}</strong>
              </>
            ) : null}
            {effectiveCancelAt ? (
              <>
                {afterCancelGap ? (
                  <>
                    {" — "}
                    <strong>{afterCancelGap}</strong>
                    {" after canceling on "}
                  </>
                ) : (
                  " after canceling on "
                )}
                <strong>{formatDay(effectiveCancelAt)}</strong>
              </>
            ) : (
              " after cancellation"
            )}
            {endReasonLabel ? ` (canceled by ${endReasonLabel})` : ""}
            {"."}
          </p>
          {facts.scheduleActive !== undefined && (
            <p className="text-xs text-muted-foreground">
              Provider schedule
              {": "}
              <strong
                className={
                  facts.scheduleActive ? "text-failed" : "text-settled"
                }
              >
                {facts.scheduleActive ? "Still active" : "Stopped"}
              </strong>
            </p>
          )}
        </div>
      ) : isDuplicateRecord(facts) ? (
        <div className="grid gap-1">
          <p className="leading-relaxed">
            {customerNode}
            {" is billed on two overlapping subscriptions"}
            {facts.productKey ? (
              <>
                {" for "}
                <strong>{facts.productKey}</strong>
              </>
            ) : null}
            {refundableSummary ? (
              <>
                {" — "}
                <strong>{refundableSummary}</strong>
                {" refundable"}
              </>
            ) : null}
            {"."}
          </p>
          {facts.blastRadius?.currency &&
          facts.blastRadius.overlapNetTotal &&
          facts.blastRadius.overlapNetTotal !== "0" ? (
            <p className="text-xs text-muted-foreground tabular-nums">
              Net overlap:{" "}
              <strong className="text-foreground">
                {formatStoredAmountWithCode(
                  facts.blastRadius.overlapNetTotal,
                  facts.blastRadius.currency
                )}
              </strong>
              {" · 180-day card-refundable: "}
              <strong className="text-foreground">
                {formatStoredAmountWithCode(
                  facts.blastRadius.refundable180dTotal ?? "0",
                  facts.blastRadius.currency
                )}
              </strong>
              {facts.blastRadius.refundable180dCount
                ? ` (${facts.blastRadius.refundable180dCount} ${facts.blastRadius.refundable180dCount === 1 ? "charge" : "charges"})`
                : ""}
              {facts.blastRadius.nonRefundableOlderTotal &&
              facts.blastRadius.nonRefundableOlderTotal !== "0" ? (
                <>
                  {" · Older (>180d, credit-only): "}
                  <strong className="text-foreground">
                    {formatStoredAmountWithCode(
                      facts.blastRadius.nonRefundableOlderTotal,
                      facts.blastRadius.currency
                    )}
                  </strong>
                </>
              ) : null}
            </p>
          ) : null}
        </div>
      ) : incident.type === "drift.still_billing_canceled" ? (
        <p className="leading-relaxed">
          {customerNode}
          {" has a locally canceled subscription"}
          {facts.productKey ? (
            <>
              {" for "}
              <strong>{facts.productKey}</strong>
            </>
          ) : null}
          {" that is still live"}
          {railName ? (
            <>
              {" at "}
              <strong>{railName}</strong>
            </>
          ) : (
            " at the provider"
          )}
          {refundableSummary ? (
            <>
              {" — "}
              <strong>{refundableSummary}</strong>
              {" refundable"}
            </>
          ) : null}
          {"."}
        </p>
      ) : incident.type === "drift.unlinked_schedule" ? (
        <p className="leading-relaxed">
          Unlinked provider schedule
          {railName ? ` (${railName})` : ""}
          {facts.railSubscriptionId ? (
            <>
              {" "}
              <span className="font-mono font-medium">
                {facts.railSubscriptionId}
              </span>
            </>
          ) : null}
          {" is billing at the provider with no matching local subscription."}
        </p>
      ) : incident.type === "drift.provider_ended" ? (
        <p className="leading-relaxed">
          {customerNode}
          {" has a locally live subscription that is "}
          <strong>{facts.providerSchedule?.status ?? "ended"}</strong>
          {railName ? (
            <>
              {" at "}
              <strong>{railName}</strong>
            </>
          ) : (
            " at the provider"
          )}
          {"."}
        </p>
      ) : incident.type === "drift.terms_mismatch" ? (
        <p className="leading-relaxed">
          {customerNode}
          {" has recurring schedule terms"}
          {railName ? (
            <>
              {" at "}
              <strong>{railName}</strong>
            </>
          ) : null}
          {" that differ from the local subscription."}
        </p>
      ) : customerId ? (
        <p className="leading-relaxed">
          Customer
          {": "}
          {customerNode}
        </p>
      ) : null}
      {compact ? (
        <p className="text-xs text-muted-foreground">
          Opened {formatDate(incident.opened_at)}
          {" · "}
          Last seen {formatDate(incident.last_seen_at)}
        </p>
      ) : (
        chips.length > 0 && (
          <div className="flex flex-wrap gap-2">
            {chips.map((chip) => (
              <Link
                key={chip.testId}
                to={chip.to}
                data-testid={chip.testId}
                className="inline-flex items-center gap-1.5 rounded-md border bg-muted/40 px-2.5 py-1 text-xs transition-colors hover:bg-muted"
              >
                <span className="text-muted-foreground">{chip.label}</span>
                <span className="font-mono font-medium">{chip.value}</span>
              </Link>
            ))}
          </div>
        )
      )}
    </section>
  )
}
