import * as React from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"

import { CursorPager } from "#orba/components/cursor-pager"
import { MissingRecord } from "#orba/components/missing-record"
import { Badge } from "#orba/components/ui/badge"
import { Button } from "#orba/components/ui/button"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "#orba/components/ui/dialog"
import { Label } from "#orba/components/ui/label"
import { Textarea } from "#orba/components/ui/textarea"
import {
  Tooltip,
  TooltipContent,
  TooltipProvider,
  TooltipTrigger,
} from "#orba/components/ui/tooltip"
import { useAdminServices } from "#orba/context"
import {
  useAdminArea,
  useAdminUpdates,
  useCatalogWrites,
  useDeploymentIncidentUpdates,
  useMerchantConfig,
  useMerchantConfigUpdates,
  usePendingActions,
  usePendingActionsUpdates,
} from "#orba/lib/capabilities"
import { useCursorPages } from "#orba/lib/cursor-pages"
import { DIALOG_FORM } from "#orba/lib/dialog-width"
import {
  formatDate,
  formatDay,
  formatNativeAmount,
  formatStoredAmount,
  railLabel,
  shortId,
} from "#orba/lib/format"
import { Link, useParams } from "#orba/router"
import { AdminMessage, useAdminUI } from "#orba/ui-context"
import type { Incident, IncidentActionDone, IncidentItem } from "#orck/wire"

import { IncidentBadges } from "./badges"
import {
  actionButtonVariant,
  actionDoes,
  actionGrant,
  actionLabel,
  actionSide,
  actionWritesProvider,
  holdAction,
  holdActions,
  isDriftType,
  kept,
  parseActionOffers,
  personReset,
  recordPath,
  severityTone,
  unmappedPrice,
  type ActionGrant,
} from "./model"
import {
  aggregateBlastRadius,
  evidenceMatches,
  extractFactsFromBody,
  extractIncidentFacts,
  formatAfterCancelGap,
  formatBigIntTotals,
  formatBlastRefundAmount,
  formatCadence,
  formatCancelType,
  formatHydratedCustomer,
  formatRefundableTotals,
  formatStoredAmountWithCode,
  formatZeroAmount,
  hasDriftComparison,
  hasTicketSummary,
  isDuplicateRecord,
  parsePositiveNativeBigInt,
  sanitizedRecord,
  type BlastRadiusFacts,
  type IncidentFacts,
  type ProviderScheduleFacts,
} from "./summary"

export function IncidentDetailPage() {
  return useMerchantConfig() ? <IncidentDetailLoader /> : null
}

function IncidentDetailLoader() {
  const { id = "" } = useParams()
  const { adminQueries } = useAdminServices()
  const {
    data: incident,
    isPending,
    error,
  } = useQuery(adminQueries.incident(id))
  if (isPending)
    return (
      <p className="text-sm text-muted-foreground">
        <AdminMessage id={"Loading…"} />
      </p>
    )
  if (!incident)
    return (
      <MissingRecord
        title="Incident not found"
        error={error}
        back="/ops/incidents"
        backLabel="Incidents"
      />
    )
  return <IncidentDetail incident={incident} />
}

// IncidentDetail is one incident: a plain-English ticket summary with live
// customer context, primary remediation controls, records it is about, and
// raw technical details tucked away. Notices link here.
function IncidentDetail({ incident }: { incident: Incident }) {
  const { adminQueries } = useAdminServices()
  const { text } = useAdminUI()
  const canReadOutbox = usePendingActions()
  const open = incident.status === "open"
  const pages = useCursorPages(incident.id, 25)
  const itemsQuery = useQuery(
    adminQueries.incidentItems(
      incident.id,
      { limit: pages.size, cursor: pages.cursor },
      !open
    )
  )
  const rows = itemsQuery.data?.data ?? []
  const singleItem =
    rows.length === 1 && !itemsQuery.data?.next_cursor ? rows[0] : undefined
  const facts = extractIncidentFacts(incident, singleItem?.body)
  const isDrift = isDriftType(incident.type)
  const showSummary = hasTicketSummary(incident, facts)
  const compactDrift = isDrift && showSummary
  const singleDriftItem =
    compactDrift && rows.length === 1 && incident.open_items <= 1
  const sanitizedEvidence = sanitizedRecord(incident.evidence)
  const evidenceDuplicated = Boolean(
    singleItem &&
    sanitizedEvidence &&
    evidenceMatches(incident.evidence, singleItem.body)
  )

  const metadataFacts: [string, React.ReactNode][] = []
  if (!compactDrift) {
    metadataFacts.push(
      ["Opened", formatDate(incident.opened_at)],
      ["Last seen", formatDate(incident.last_seen_at)],
      ["Open records", incident.open_items]
    )
  } else if (incident.open_items > 1) {
    metadataFacts.push(["Open records", incident.open_items])
  }
  if (incident.items_dropped > 0)
    metadataFacts.push(["Not kept past its cap", incident.items_dropped])
  if (incident.hold) metadataFacts.push(["Holds", incident.hold])
  if (incident.expires_at)
    metadataFacts.push(["Ends by itself", formatDate(incident.expires_at)])
  if (incident.acknowledged_at)
    metadataFacts.push([
      "Acknowledged",
      `${formatDate(incident.acknowledged_at)} · ${incident.acknowledged_by ?? ""}`,
    ])
  if (incident.snoozed_until)
    metadataFacts.push(["Snoozed until", formatDate(incident.snoozed_until)])
  if (incident.resolved_at)
    metadataFacts.push([
      incident.status === "dismissed" ? "Dismissed" : "Resolved",
      `${formatDate(incident.resolved_at)} · ${incident.resolved_by ?? "OpenRails"}`,
    ])
  if (incident.reason) metadataFacts.push(["Reason", incident.reason])

  const technicalMeta = compactDrift
    ? {
        incident_type: incident.type,
        subject: incident.subject,
        ...(incident.provider ? { provider: incident.provider } : {}),
        ...(incident.psp_id ? { psp_id: incident.psp_id } : {}),
        ...(incident.fix ? { fix: incident.fix } : {}),
        ...(incident.action ? { action: incident.action } : {}),
      }
    : undefined

  return (
    <TooltipProvider>
      <div className="flex flex-col gap-4" data-incident={incident.id}>
        <Link
          to={
            incident.deployment
              ? "/ops/incidents?scope=deployment"
              : "/ops/incidents"
          }
          className="text-sm underline"
        >
          <AdminMessage id={"← Incidents"} />
        </Link>
        <div className="flex flex-wrap items-start justify-between gap-3">
          <div className="grid min-w-0 gap-2">
            <div className="flex flex-wrap items-center gap-2">
              <Badge
                variant="secondary"
                className={severityTone[incident.severity] ?? ""}
              >
                {text(incident.severity)}
              </Badge>
              <h1 className="text-2xl font-semibold tracking-tight">
                {incident.label}
              </h1>
            </div>
            {!compactDrift && (
              <p className="text-xs [overflow-wrap:anywhere] text-muted-foreground">
                {[
                  incident.type,
                  incident.subject,
                  incident.provider,
                  incident.psp_id,
                ]
                  .filter(Boolean)
                  .join(" · ")}
              </p>
            )}
            <IncidentBadges incident={incident} detail />
            {incident.acknowledged_at && (
              <p
                className="text-xs text-muted-foreground"
                data-testid="incident-acknowledged-note"
              >
                <AdminMessage id={"Acknowledged by "} />
                {incident.acknowledged_by ?? "—"} ·{" "}
                {formatDate(incident.acknowledged_at)}
              </p>
            )}
          </div>
          <IncidentControls incident={incident} />
        </div>
        {showSummary && (
          <IncidentSummaryCard
            incident={incident}
            facts={facts}
            compact={singleDriftItem}
          />
        )}
        {!compactDrift && (
          <section className="grid max-w-prose gap-1 text-sm">
            <p data-testid="incident-fix">{incident.fix}</p>
            {incident.action && (
              <p className="[overflow-wrap:anywhere] text-muted-foreground">
                {incident.action}
              </p>
            )}
            {!incident.deployment && incident.hold && canReadOutbox && (
              <p>
                <Link to="/ops/pending-actions" className="underline">
                  <AdminMessage id="Review queued writes in Provider Outbox" />
                </Link>
              </p>
            )}
          </section>
        )}
        {metadataFacts.length > 0 && (
          <dl className="grid grid-cols-2 gap-3 text-sm sm:grid-cols-3">
            {metadataFacts.map(([label, value]) => (
              <div key={label}>
                <dt className="text-muted-foreground">{text(label)}</dt>
                <dd className="[overflow-wrap:anywhere]">{value}</dd>
              </div>
            ))}
          </dl>
        )}
        {sanitizedEvidence &&
          !evidenceDuplicated &&
          (showSummary ? (
            <TechnicalDetails value={sanitizedEvidence} meta={technicalMeta} />
          ) : (
            <section className="grid gap-2" data-testid="incident-evidence">
              <h2 className="text-sm font-medium">
                <AdminMessage id={"What OpenRails saw"} />
              </h2>
              <Body value={sanitizedEvidence} />
            </section>
          ))}
        <IncidentItems
          incident={incident}
          rows={rows}
          isPending={itemsQuery.isPending}
          isFetching={itemsQuery.isFetching}
          nextCursor={itemsQuery.data?.next_cursor}
          pages={pages}
          collapseBody={evidenceDuplicated || showSummary}
          singleDriftItem={singleDriftItem}
          technicalMeta={technicalMeta}
        />
      </div>
    </TooltipProvider>
  )
}

// IncidentSummaryCard surfaces who is affected and what happened in plain
// English, hydrating the live customer record at render time without storing
// PII in incident evidence.
function IncidentSummaryCard({
  incident,
  facts,
  compact = false,
}: {
  incident: Incident
  facts: IncidentFacts
  compact?: boolean
}) {
  const { adminQueries } = useAdminServices()
  const { text } = useAdminUI()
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
    <span className="font-medium">
      <AdminMessage id={"A customer"} />
    </span>
  )

  const effectiveCancelAt = facts.canceledAt ?? facts.endedAt
  const afterCancelGap = formatAfterCancelGap(
    facts.chargedAt,
    effectiveCancelAt
  )
  const cancelTypeLabel = formatCancelType(facts.cancelType)
  const formattedAmount =
    facts.amount && facts.currency
      ? formatStoredAmountWithCode(facts.amount, facts.currency)
      : null
  const refundableSummary = formatBlastRefundAmount(facts)
  const railName = facts.rail ? railLabel(facts.rail) : null

  const chips: { label: string; to: string; value: string; testId: string }[] =
    []
  if (customerId) {
    chips.push({
      label: text("Customer"),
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
      label: text("Duplicate subscription"),
      to: `/subscriptions/${encodeURIComponent(facts.duplicateSubscriptionId)}`,
      value: shortId(facts.duplicateSubscriptionId, 16),
      testId: "chip-duplicate-subscription",
    })
  }
  if (facts.keptSubscriptionId) {
    chips.push({
      label: text("Kept subscription"),
      to: `/subscriptions/${encodeURIComponent(facts.keptSubscriptionId)}`,
      value: shortId(facts.keptSubscriptionId, 16),
      testId: "chip-kept-subscription",
    })
  } else if (facts.subscriptionId) {
    chips.push({
      label: text("Subscription"),
      to: `/subscriptions/${encodeURIComponent(facts.subscriptionId)}`,
      value: shortId(facts.subscriptionId, 16),
      testId: "chip-subscription",
    })
  }
  if (facts.paymentId) {
    chips.push({
      label: text(isDuplicateRecord(facts) ? "Latest payment" : "Payment"),
      to: `/payments/${encodeURIComponent(facts.paymentId)}`,
      value: shortId(facts.paymentId, 16),
      testId: "chip-payment",
    })
  }
  if (facts.invoiceId) {
    chips.push({
      label: text("Invoice"),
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
            {cancelTypeLabel ? ` (canceled by ${cancelTypeLabel})` : ""}
            {"."}
          </p>
          {facts.scheduleActive !== undefined && (
            <p className="text-xs text-muted-foreground">
              <AdminMessage id={"Provider schedule"} />
              {": "}
              <strong
                className={
                  facts.scheduleActive ? "text-failed" : "text-settled"
                }
              >
                <AdminMessage
                  id={facts.scheduleActive ? "Still active" : "Stopped"}
                />
              </strong>
            </p>
          )}
        </div>
      ) : isDuplicateRecord(facts) ? (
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
          <AdminMessage id={"Unlinked provider schedule"} />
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
          <AdminMessage id={"Customer"} />
          {": "}
          {customerNode}
        </p>
      ) : null}
      {compact ? (
        <p className="text-xs text-muted-foreground">
          {text("Opened")} {formatDate(incident.opened_at)}
          {" · "}
          {text("Last seen")} {formatDate(incident.last_seen_at)}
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

function scheduleStatusTone(status?: string): string {
  switch (status) {
    case "active":
      return "bg-settled-surface text-settled"
    case "past_due":
    case "paused":
      return "bg-held-surface text-held"
    case "canceled":
    case "ended":
    case "absent":
      return "bg-failed-surface text-failed"
    default:
      return "bg-inactive-surface text-inactive"
  }
}

function formatScheduleAmount(
  ps: ProviderScheduleFacts | undefined,
  fallbackCurrency?: string
): string | null {
  if (!ps) return null
  const currency = ps.currency ?? fallbackCurrency
  if (ps.amount && currency) {
    return formatStoredAmount(ps.amount, currency)
  }
  if (ps.rawAmount) {
    return currency ? formatNativeAmount(ps.rawAmount, currency) : ps.rawAmount
  }
  return null
}

function ProviderScheduleDetails({
  ps,
  fallbackCurrency,
}: {
  ps: ProviderScheduleFacts
  fallbackCurrency?: string
}) {
  const { text } = useAdminUI()
  const cadence = formatCadence(ps.intervalMonths, ps.intervalDays)
  const amountFormatted = formatScheduleAmount(ps, fallbackCurrency)
  return (
    <dl className="grid grid-cols-[minmax(5.5rem,auto)_1fr] gap-x-3 gap-y-1">
      {ps.rail && (
        <>
          <dt className="text-muted-foreground">{text("Rail")}</dt>
          <dd className="font-medium">{railLabel(ps.rail)}</dd>
        </>
      )}
      {ps.railSubscriptionId && (
        <>
          <dt className="text-muted-foreground">{text("Schedule ID")}</dt>
          <dd className="font-mono [overflow-wrap:anywhere]">
            {ps.railSubscriptionId}
          </dd>
        </>
      )}
      {ps.rawStatus && ps.rawStatus !== ps.status && (
        <>
          <dt className="text-muted-foreground">{text("Provider status")}</dt>
          <dd className="font-mono">{ps.rawStatus}</dd>
        </>
      )}
      {amountFormatted && (
        <>
          <dt className="text-muted-foreground">{text("Amount")}</dt>
          <dd className="font-medium">{amountFormatted}</dd>
        </>
      )}
      {cadence && (
        <>
          <dt className="text-muted-foreground">{text("Cadence")}</dt>
          <dd>{cadence}</dd>
        </>
      )}
      {ps.nextBillingAt && (
        <>
          <dt className="text-muted-foreground">{text("Next billing")}</dt>
          <dd>{formatDate(ps.nextBillingAt)}</dd>
        </>
      )}
      {ps.lastPaidAt && (
        <>
          <dt className="text-muted-foreground">{text("Last paid")}</dt>
          <dd>{formatDate(ps.lastPaidAt)}</dd>
        </>
      )}
      {ps.remotePlanId && (
        <>
          <dt className="text-muted-foreground">{text("Provider plan")}</dt>
          <dd className="font-mono [overflow-wrap:anywhere]">
            {ps.remotePlanId}
          </dd>
        </>
      )}
      {ps.remoteCustomerRef && (
        <>
          <dt className="text-muted-foreground">{text("Provider customer")}</dt>
          <dd className="font-mono [overflow-wrap:anywhere]">
            {ps.remoteCustomerRef}
          </dd>
        </>
      )}
      {ps.observedAt && (
        <>
          <dt className="text-muted-foreground">{text("Observed")}</dt>
          <dd>
            {formatDate(ps.observedAt)}
            {ps.observationSource ? ` · ${ps.observationSource}` : ""}
          </dd>
        </>
      )}
    </dl>
  )
}

// DriftItemCard renders side-by-side Provider Schedule (PSP Truth) vs Local
// Subscription (Merchant Intent), optional kept duplicate peer, and upfront
// Blast Radius with an expandable list of refundable charges.
function DriftItemCard({
  facts,
  deployment,
  hideHeaderStrip = false,
}: {
  facts: IncidentFacts
  deployment: boolean
  hideHeaderStrip?: boolean
}) {
  const { adminQueries } = useAdminServices()
  const { text } = useAdminUI()
  const canReadCustomers = useAdminArea()
  const customerId = facts.customerId ?? ""
  const { data: customer } = useQuery({
    ...adminQueries.customer(customerId),
    enabled: Boolean(customerId) && canReadCustomers && !deployment,
    retry: false,
  })
  const customerDisplay = formatHydratedCustomer(customer, customerId)
  const ps = facts.providerSchedule
  const ls = facts.localSubscription
  const br = facts.blastRadius
  const isDuplicate = isDuplicateRecord(facts)
  const refundableFallback = formatRefundableTotals(facts.refundableTotals)
  const lsCadence = ls
    ? formatCadence(ls.intervalMonths, undefined, ls.intervalHours)
    : null
  const inferredCurrency =
    ps?.currency ??
    ls?.currency ??
    facts.kept?.currency ??
    facts.currency
  const lsAmountFormatted =
    ls?.amount && ls?.currency
      ? formatStoredAmount(ls.amount, ls.currency)
      : null
  const cancelTypeLabel = formatCancelType(ls?.cancelType)
  const dupProviderSchedule = facts.duplicate?.providerSchedule ?? ps
  const keptProviderSchedule = facts.kept?.providerSchedule

  return (
    <div className="grid gap-3 text-xs" data-testid="drift-item-card">
      {!hideHeaderStrip && (customerId || facts.productKey || facts.rail) && (
        <div className="flex flex-wrap items-center gap-x-4 gap-y-1 rounded-md bg-muted/30 px-3 py-2">
          {customerId && (
            <div className="flex items-center gap-1.5">
              <span className="text-muted-foreground">{text("Customer")}:</span>
              <Link
                to={`/customers/${encodeURIComponent(customerId)}`}
                className="font-medium [overflow-wrap:anywhere] underline-offset-2 hover:underline"
              >
                {customerDisplay}
              </Link>
            </div>
          )}
          {facts.productKey && (
            <div className="flex items-center gap-1.5">
              <span className="text-muted-foreground">{text("Product")}:</span>
              <span className="font-mono font-medium">{facts.productKey}</span>
            </div>
          )}
          {facts.rail && (
            <div className="flex items-center gap-1.5">
              <span className="text-muted-foreground">{text("Rail")}:</span>
              <span className="font-medium">{railLabel(facts.rail)}</span>
            </div>
          )}
        </div>
      )}

      {isDuplicate ? (
        <div
          className="grid gap-3 md:grid-cols-2"
          data-testid="drift-comparison"
        >
          <div
            className="grid content-start gap-2.5 rounded-md border border-destructive/30 bg-muted/20 p-3"
            data-testid="drift-duplicate-pair"
            data-field="duplicate"
          >
            <div className="flex flex-wrap items-center justify-between gap-2">
              <h3 className="text-xs font-semibold tracking-tight">
                <AdminMessage id={"Duplicate"} />
              </h3>
              <Badge
                variant="secondary"
                className="bg-failed-surface text-failed"
              >
                <AdminMessage id={"Will cancel"} />
              </Badge>
            </div>
            <div
              className="grid gap-1.5 rounded border bg-background/70 p-2.5"
              data-testid="drift-local-subscription"
            >
              <div className="flex flex-wrap items-center justify-between gap-1.5">
                <span className="font-medium text-muted-foreground">
                  <AdminMessage id={"Local Subscription"} />
                </span>
                {ls?.status && (
                  <Badge
                    variant="secondary"
                    className={scheduleStatusTone(ls.status)}
                  >
                    {ls.status}
                  </Badge>
                )}
              </div>
              {ls ? (
                <dl className="grid grid-cols-[minmax(5.5rem,auto)_1fr] gap-x-3 gap-y-1">
                  {ls.subscriptionId && (
                    <>
                      <dt className="text-muted-foreground">
                        {text("Subscription")}
                      </dt>
                      <dd className="min-w-0 [overflow-wrap:anywhere]">
                        <Link
                          to={`/subscriptions/${encodeURIComponent(ls.subscriptionId)}`}
                          className="font-mono underline-offset-2 hover:underline"
                        >
                          {ls.subscriptionId}
                        </Link>
                      </dd>
                    </>
                  )}
                  {lsAmountFormatted && (
                    <>
                      <dt className="text-muted-foreground">
                        {text("Amount")}
                      </dt>
                      <dd className="font-medium" data-field="amount">
                        {lsAmountFormatted}
                      </dd>
                    </>
                  )}
                  {(facts.duplicate?.startedAt ?? ls.startedAt) && (
                    <>
                      <dt className="text-muted-foreground">
                        {text("Started")}
                      </dt>
                      <dd>
                        {formatDay(
                          (facts.duplicate?.startedAt ?? ls.startedAt)!
                        )}
                      </dd>
                    </>
                  )}
                  {ls.endedAt && (
                    <>
                      <dt className="text-muted-foreground">{text("Ended")}</dt>
                      <dd>{formatDate(ls.endedAt)}</dd>
                    </>
                  )}
                </dl>
              ) : (
                <p className="text-muted-foreground">
                  <AdminMessage id={"No local subscription linked."} />
                </p>
              )}
            </div>
            <div
              className="grid gap-1.5 rounded border bg-background/70 p-2.5"
              data-testid="drift-provider-schedule"
            >
              <div className="flex flex-wrap items-center justify-between gap-1.5">
                <span className="font-medium text-muted-foreground">
                  <AdminMessage id={"Provider Schedule"} />
                </span>
                {dupProviderSchedule?.status && (
                  <Badge
                    variant="secondary"
                    className={scheduleStatusTone(dupProviderSchedule.status)}
                  >
                    {dupProviderSchedule.status}
                  </Badge>
                )}
              </div>
              {dupProviderSchedule ? (
                <ProviderScheduleDetails
                  ps={dupProviderSchedule}
                  fallbackCurrency={inferredCurrency}
                />
              ) : facts.duplicate?.railSubscriptionId ? (
                <dl className="grid grid-cols-[minmax(5.5rem,auto)_1fr] gap-x-3 gap-y-1">
                  {facts.duplicate.rail && (
                    <>
                      <dt className="text-muted-foreground">{text("Rail")}</dt>
                      <dd className="font-medium">
                        {railLabel(facts.duplicate.rail)}
                      </dd>
                    </>
                  )}
                  <dt className="text-muted-foreground">
                    {text("Schedule ID")}
                  </dt>
                  <dd className="font-mono [overflow-wrap:anywhere]">
                    {facts.duplicate.railSubscriptionId}
                  </dd>
                </dl>
              ) : (
                <p className="text-muted-foreground">
                  <AdminMessage id={"No provider schedule linked."} />
                </p>
              )}
            </div>
          </div>

          <div
            className="grid content-start gap-2.5 rounded-md border bg-muted/20 p-3"
            data-testid="drift-kept-subscription"
            data-field="kept"
          >
            <div className="flex flex-wrap items-center justify-between gap-2">
              <h3 className="text-xs font-semibold tracking-tight">
                <AdminMessage id={"Kept"} />
              </h3>
              <div className="flex items-center gap-1.5">
                <Badge
                  variant="secondary"
                  className="bg-settled-surface text-settled"
                >
                  <AdminMessage id={"Keep"} />
                </Badge>
                {facts.kept?.status === "ended" && (
                  <Badge
                    variant="secondary"
                    className="bg-held-surface text-held"
                  >
                    <AdminMessage id={"Will be revived"} />
                  </Badge>
                )}
              </div>
            </div>
            <div className="grid gap-1.5 rounded border bg-background/70 p-2.5">
              <div className="flex flex-wrap items-center justify-between gap-1.5">
                <span className="font-medium text-muted-foreground">
                  <AdminMessage id={"Local Subscription"} />
                </span>
                {facts.kept?.status && (
                  <Badge
                    variant="secondary"
                    className={scheduleStatusTone(facts.kept.status)}
                  >
                    {facts.kept.status}
                  </Badge>
                )}
              </div>
              {facts.kept ? (
                <dl className="grid grid-cols-[minmax(5.5rem,auto)_1fr] gap-x-3 gap-y-1">
                  {facts.kept.subscriptionId && (
                    <>
                      <dt className="text-muted-foreground">
                        {text("Subscription")}
                      </dt>
                      <dd className="min-w-0 [overflow-wrap:anywhere]">
                        <Link
                          to={`/subscriptions/${encodeURIComponent(facts.kept.subscriptionId)}`}
                          className="font-mono underline-offset-2 hover:underline"
                        >
                          {facts.kept.subscriptionId}
                        </Link>
                      </dd>
                    </>
                  )}
                  {facts.kept.amount && facts.kept.currency && (
                    <>
                      <dt className="text-muted-foreground">
                        {text("Amount")}
                      </dt>
                      <dd className="font-medium" data-field="amount">
                        {formatStoredAmount(
                          facts.kept.amount,
                          facts.kept.currency
                        )}
                      </dd>
                    </>
                  )}
                  {facts.kept.rail && (
                    <>
                      <dt className="text-muted-foreground">{text("Rail")}</dt>
                      <dd>{railLabel(facts.kept.rail)}</dd>
                    </>
                  )}
                  {facts.kept.startedAt && (
                    <>
                      <dt className="text-muted-foreground">
                        {text("Started")}
                      </dt>
                      <dd>
                        {text("since ")}
                        {formatDay(facts.kept.startedAt)}
                      </dd>
                    </>
                  )}
                  {facts.kept.endedAt && (
                    <>
                      <dt className="text-muted-foreground">{text("Ended")}</dt>
                      <dd>{formatDate(facts.kept.endedAt)}</dd>
                    </>
                  )}
                </dl>
              ) : (
                <p className="text-muted-foreground">
                  <AdminMessage id={"No local subscription linked."} />
                </p>
              )}
            </div>
            <div
              className="grid gap-1.5 rounded border bg-background/70 p-2.5"
              data-testid="drift-provider-kept"
            >
              <div className="flex flex-wrap items-center justify-between gap-1.5">
                <span className="font-medium text-muted-foreground">
                  <AdminMessage id={"Provider Schedule"} />
                </span>
                {keptProviderSchedule?.status && (
                  <Badge
                    variant="secondary"
                    className={scheduleStatusTone(keptProviderSchedule.status)}
                  >
                    {keptProviderSchedule.status}
                  </Badge>
                )}
              </div>
              {keptProviderSchedule ? (
                <ProviderScheduleDetails
                  ps={keptProviderSchedule}
                  fallbackCurrency={facts.kept?.currency ?? inferredCurrency}
                />
              ) : facts.kept?.railSubscriptionId ? (
                <dl className="grid grid-cols-[minmax(5.5rem,auto)_1fr] gap-x-3 gap-y-1">
                  {facts.kept.rail && (
                    <>
                      <dt className="text-muted-foreground">{text("Rail")}</dt>
                      <dd className="font-medium">
                        {railLabel(facts.kept.rail)}
                      </dd>
                    </>
                  )}
                  <dt className="text-muted-foreground">
                    {text("Schedule ID")}
                  </dt>
                  <dd className="font-mono [overflow-wrap:anywhere]">
                    {facts.kept.railSubscriptionId}
                  </dd>
                </dl>
              ) : (
                <p className="text-muted-foreground">
                  <AdminMessage id={"No provider schedule linked."} />
                </p>
              )}
            </div>
          </div>
        </div>
      ) : (
        <div
          className="grid gap-3 md:grid-cols-2"
          data-testid="drift-comparison"
        >
          <div
            className="grid content-start gap-2.5 rounded-md border bg-muted/20 p-3"
            data-testid="drift-provider-schedule"
          >
            <div className="flex items-center justify-between gap-2">
              <h3 className="text-xs font-semibold tracking-tight">
                <AdminMessage id={"Provider Schedule"} />
              </h3>
              {ps?.status && (
                <Badge
                  variant="secondary"
                  className={scheduleStatusTone(ps.status)}
                >
                  {ps.status}
                </Badge>
              )}
            </div>
            {ps ? (
              <ProviderScheduleDetails
                ps={ps}
                fallbackCurrency={inferredCurrency}
              />
            ) : (
              <p className="text-muted-foreground">
                <AdminMessage id={"No provider schedule snapshot recorded."} />
              </p>
            )}
          </div>

          <div
            className="grid content-start gap-2.5 rounded-md border bg-muted/20 p-3"
            data-testid="drift-local-subscription"
          >
            <div className="flex items-center justify-between gap-2">
              <h3 className="text-xs font-semibold tracking-tight">
                <AdminMessage id={"Local Subscription"} />
              </h3>
              {ls?.status && (
                <Badge
                  variant="secondary"
                  className={scheduleStatusTone(ls.status)}
                >
                  {ls.status}
                </Badge>
              )}
            </div>
            {ls ? (
              <dl className="grid grid-cols-[minmax(5.5rem,auto)_1fr] gap-x-3 gap-y-1">
                {ls.subscriptionId && (
                  <>
                    <dt className="text-muted-foreground">
                      {text("Subscription")}
                    </dt>
                    <dd className="min-w-0 [overflow-wrap:anywhere]">
                      <Link
                        to={`/subscriptions/${encodeURIComponent(ls.subscriptionId)}`}
                        className="font-mono underline-offset-2 hover:underline"
                      >
                        {ls.subscriptionId}
                      </Link>
                    </dd>
                  </>
                )}
                {ls.subStatus && (
                  <>
                    <dt className="text-muted-foreground">
                      {text("Sub-status")}
                    </dt>
                    <dd className="font-mono">{ls.subStatus}</dd>
                  </>
                )}
                {cancelTypeLabel && (
                  <>
                    <dt className="text-muted-foreground">
                      {text("Cancel type")}
                    </dt>
                    <dd>{cancelTypeLabel}</dd>
                  </>
                )}
                {ls.endedAt && (
                  <>
                    <dt className="text-muted-foreground">{text("Ended")}</dt>
                    <dd>{formatDate(ls.endedAt)}</dd>
                  </>
                )}
                {lsAmountFormatted && (
                  <>
                    <dt className="text-muted-foreground">{text("Amount")}</dt>
                    <dd className="font-medium" data-field="amount">
                      {lsAmountFormatted}
                    </dd>
                  </>
                )}
                {lsCadence && (
                  <>
                    <dt className="text-muted-foreground">{text("Cadence")}</dt>
                    <dd>{lsCadence}</dd>
                  </>
                )}
                {ls.currentPeriodEndsAt && (
                  <>
                    <dt className="text-muted-foreground">
                      {text("Period ends")}
                    </dt>
                    <dd>{formatDate(ls.currentPeriodEndsAt)}</dd>
                  </>
                )}
              </dl>
            ) : (
              <p className="text-muted-foreground">
                <AdminMessage id={"No local subscription linked."} />
              </p>
            )}
          </div>
        </div>
      )}

      {(br || refundableFallback) && (
        <BlastRadiusPanel
          blastRadius={br}
          fallbackRefundable={refundableFallback}
          fallbackCurrency={facts.currency}
          latestPaymentId={facts.paymentId}
        />
      )}
    </div>
  )
}

function BlastRadiusPanel({
  blastRadius: br,
  fallbackRefundable,
  fallbackCurrency,
  latestPaymentId,
}: {
  blastRadius?: BlastRadiusFacts
  fallbackRefundable: string | null
  fallbackCurrency?: string
  latestPaymentId?: string
}) {
  const { text } = useAdminUI()
  const currency = br?.currency ?? fallbackCurrency
  const totalBilledDisplay =
    br && currency
      ? formatStoredAmount(br.totalBilled, currency)
      : br
        ? br.totalBilled
        : null
  const refundNative = br
    ? parsePositiveNativeBigInt(br.recommendedRefundAmount)
    : 0n
  const refundDisplay =
    br && currency
      ? formatStoredAmount(refundNative.toString(), currency)
      : (fallbackRefundable ?? formatZeroAmount(currency))
  const zeroDisplay = formatZeroAmount(currency)
  const charges = br?.refundableCharges ?? []
  const targetedCount = charges.filter((c) => c.refundable).length
  const totalBilledNative = br ? parsePositiveNativeBigInt(br.totalBilled) : 0n
  const noChargesBilled =
    Boolean(br) &&
    br?.monthsBilled === 0 &&
    totalBilledNative === 0n &&
    refundNative === 0n &&
    charges.length === 0 &&
    !fallbackRefundable &&
    !latestPaymentId

  if (noChargesBilled) {
    return (
      <div
        className="flex flex-wrap items-center justify-between gap-2 rounded-md border bg-muted/20 px-3 py-2 text-xs"
        data-testid="drift-blast-radius"
      >
        <span className="font-semibold tracking-tight">
          <AdminMessage id={"Blast radius"} />
        </span>
        <span className="text-muted-foreground">
          <AdminMessage id={"No charges billed"} /> ({zeroDisplay})
        </span>
      </div>
    )
  }

  return (
    <div
      className="grid gap-2 rounded-md border bg-muted/20 p-3"
      data-testid="drift-blast-radius"
    >
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h3 className="text-xs font-semibold tracking-tight">
          <AdminMessage id={"Blast radius"} />
        </h3>
        {latestPaymentId && charges.length === 0 && (
          <div className="flex items-center gap-1.5">
            <span className="text-muted-foreground">
              {text("Latest payment")}:
            </span>
            <Link
              to={`/payments/${encodeURIComponent(latestPaymentId)}`}
              className="font-mono underline-offset-2 hover:underline"
            >
              {shortId(latestPaymentId, 16)}
            </Link>
          </div>
        )}
      </div>
      <div className="grid grid-cols-2 gap-3 sm:grid-cols-4">
        {br && (
          <div className="grid gap-0.5">
            <span className="text-muted-foreground">
              {text("Months billed")}
            </span>
            <span
              className="font-medium tabular-nums"
              data-testid="blast-months-billed"
            >
              {br.monthsBilled}
            </span>
          </div>
        )}
        {totalBilledDisplay && (
          <div className="grid gap-0.5">
            <span className="text-muted-foreground">
              {text("Total billed")}
            </span>
            <span
              className="font-medium tabular-nums"
              data-testid="blast-total-billed"
            >
              {totalBilledDisplay}
            </span>
          </div>
        )}
        <div className="grid gap-0.5">
          <span className="text-muted-foreground">
            {text("Refund action issues")}
          </span>
          <span
            className="font-medium tabular-nums"
            data-field="refundable_totals"
            data-testid="blast-refund-amount"
          >
            {refundDisplay}
          </span>
        </div>
        <div className="grid gap-0.5">
          <span className="text-muted-foreground">
            {text("No-refund actions issue")}
          </span>
          <span
            className="font-medium text-muted-foreground tabular-nums"
            data-testid="blast-zero-refund"
          >
            {zeroDisplay} ({text("no refund")})
          </span>
        </div>
      </div>
      {charges.length > 0 && (
        <details
          className="rounded border bg-background/60 px-2.5 py-1.5"
          data-testid="blast-refundable-charges"
        >
          <summary className="cursor-pointer font-medium text-muted-foreground select-none hover:text-foreground">
            {text("Refundable charges")} ({targetedCount} / {charges.length})
          </summary>
          <div className="mt-2 overflow-x-auto">
            <table className="w-full text-left text-xs">
              <thead>
                <tr className="border-b text-muted-foreground">
                  <th className="py-1 pr-3 font-medium">{text("Date")}</th>
                  <th className="py-1 pr-3 font-medium">{text("Payment")}</th>
                  <th className="py-1 pr-3 font-medium">
                    {text("Transaction")}
                  </th>
                  <th className="py-1 pr-3 text-right font-medium">
                    {text("Charged")}
                  </th>
                  <th className="py-1 pr-3 text-right font-medium">
                    {text("Refundable")}
                  </th>
                  <th className="py-1 font-medium">{text("Status")}</th>
                </tr>
              </thead>
              <tbody>
                {charges.map((charge) => (
                  <tr key={charge.paymentId} className="border-b last:border-0">
                    <td className="py-1 pr-3 whitespace-nowrap">
                      {formatDate(charge.occurredAt)}
                    </td>
                    <td className="py-1 pr-3 font-mono whitespace-nowrap">
                      <Link
                        to={`/payments/${encodeURIComponent(charge.paymentId)}`}
                        className="underline-offset-2 hover:underline"
                      >
                        {shortId(charge.paymentId, 16)}
                      </Link>
                    </td>
                    <td className="py-1 pr-3 font-mono whitespace-nowrap">
                      {charge.transactionId ?? "—"}
                    </td>
                    <td className="py-1 pr-3 text-right whitespace-nowrap tabular-nums">
                      {charge.currency
                        ? formatStoredAmount(charge.amount, charge.currency)
                        : charge.amount}
                    </td>
                    <td className="py-1 pr-3 text-right whitespace-nowrap tabular-nums">
                      {charge.currency
                        ? formatStoredAmount(
                            charge.refundableAmount,
                            charge.currency
                          )
                        : charge.refundableAmount}
                    </td>
                    <td className="py-1 whitespace-nowrap">
                      <Badge
                        variant="secondary"
                        className={
                          charge.refundable
                            ? "bg-held-surface text-held"
                            : "bg-inactive-surface text-inactive"
                        }
                      >
                        {text(
                          charge.refundable
                            ? "Included in refund"
                            : "Not refundable"
                        )}
                      </Badge>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        </details>
      )}
    </div>
  )
}

function TechnicalDetails({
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
        <AdminMessage id={"Technical details"} />
      </summary>
      <div className="mt-2 grid gap-3">
        <Body value={combined} technical />
        <div className="grid gap-1">
          <span className="text-muted-foreground">
            <AdminMessage id={"Raw JSON"} />
          </span>
          <pre className="max-h-64 overflow-auto rounded bg-muted/50 p-2 font-mono text-[11px]">
            {JSON.stringify(combined, null, 2)}
          </pre>
        </div>
      </div>
    </details>
  )
}

function ActionButtonWithTooltip({
  hint,
  button,
}: {
  hint?: string
  button: React.ReactElement<React.ComponentProps<typeof Button>>
}) {
  if (!hint) return button
  const withTitle = React.cloneElement(button, { title: hint })
  return (
    <Tooltip>
      <TooltipTrigger render={withTitle} />
      <TooltipContent>{hint}</TooltipContent>
    </Tooltip>
  )
}

// useIncidentUpdates reports whether the caller acknowledges, snoozes,
// dismisses and resolves the incident: a merchant's with configuration's
// manage, the deployment's with its root: twin.
function useIncidentUpdates(incident: Incident): boolean {
  const merchant = useMerchantConfigUpdates()
  const deployment = useDeploymentIncidentUpdates()
  return incident.deployment ? deployment : merchant
}

// useActionGrant reports whether the caller may approve an action: the
// incident route's configuration manage and the action's own permission.
function useActionGrant(): (action: string) => boolean {
  const config = useMerchantConfigUpdates()
  const grants: Record<ActionGrant, boolean> = {
    customer: useAdminUpdates(),
    pending: usePendingActionsUpdates(),
  }
  return (action) => config && grants[actionGrant(action)]
}

type Asked =
  | {
      kind: "action"
      action: string
      item?: IncidentItem
      items?: IncidentItem[]
    }
  | { kind: "dismiss"; item?: IncidentItem }
  | { kind: "resolve" }

// IncidentControls is what a person does with the incident as a whole:
// acknowledge, snooze, a hold's release or discard, dismiss with why, or
// resolve. Kept provider facts are decided item by item, or placed by fixing
// their cause (an unmapped price is mapped in the catalog). A hold lifts when
// its cause clears, but for a breaker trip or an erasure hold, which a person
// resolves.
function IncidentControls({ incident: f }: { incident: Incident }) {
  const { text } = useAdminUI()
  const { adminMutations, toast, toastApiError } = useAdminServices()
  const queryClient = useQueryClient()
  const canUpdate = useIncidentUpdates(f)
  const catalogWrites = useCatalogWrites()
  const may = useActionGrant()
  const acknowledge = useMutation(
    adminMutations.acknowledgeIncident(queryClient)
  )
  const snooze = useMutation(adminMutations.snoozeIncident(queryClient))
  const [asked, setAsked] = React.useState<Asked | null>(null)
  const open = f.status === "open"
  const busy = acknowledge.isPending || snooze.isPending
  const run = async (
    work: () => Promise<unknown>,
    done: string,
    failed: string
  ) => {
    try {
      await work()
      toast.success(text(done))
    } catch (err) {
      toastApiError(err, text(failed))
    }
  }
  const price = unmappedPrice(f)
  const held = holdActions(f).filter(may)
  const hold = Boolean(f.hold) && !personReset(f)
  const resolvable = canUpdate && !kept(f) && !hold && f.status !== "resolved"
  const dismissible = canUpdate && open && !kept(f) && !f.hold

  return (
    <div
      className="flex flex-wrap items-center justify-end gap-2"
      data-testid="incident-controls"
    >
      {canUpdate && open && !f.acknowledged_at && (
        <ActionButtonWithTooltip
          hint={text(
            "Marks this ticket as seen/in progress while keeping it open"
          )}
          button={
            <Button
              variant="outline"
              size="sm"
              disabled={busy}
              onClick={() =>
                void run(
                  () => acknowledge.mutateAsync(f.id),
                  "Acknowledged",
                  "Acknowledge"
                )
              }
            >
              <AdminMessage id={"Acknowledge"} />
            </Button>
          }
        />
      )}
      {canUpdate && open && (
        <ActionButtonWithTooltip
          hint={text(
            f.snoozed_until
              ? "Returns this ticket to the active queue immediately"
              : "Hides for 24h, then returns automatically"
          )}
          button={
            <Button
              variant="outline"
              size="sm"
              disabled={busy}
              onClick={() => {
                const until = f.snoozed_until
                  ? null
                  : new Date(Date.now() + 24 * 60 * 60 * 1000).toISOString()
                void run(
                  () => snooze.mutateAsync({ id: f.id, until }),
                  until ? "Snoozed for a day" : "Woken",
                  "Snooze"
                )
              }}
            >
              <AdminMessage id={f.snoozed_until ? "Wake" : "Snooze a day"} />
            </Button>
          }
        />
      )}
      {price && catalogWrites && (
        <Link
          className="text-sm underline"
          to={`/catalog?${new URLSearchParams({
            map: price,
            ...(f.psp_id ? { psp: f.psp_id } : {}),
          })}`}
        >
          <AdminMessage id={"Map in catalog"} />
        </Link>
      )}
      {hold && open && (
        <span className="text-xs text-muted-foreground">
          <AdminMessage id={"Lifts when its cause clears"} />
        </span>
      )}
      {held.map((action) => {
        const does = actionDoes(action, f.type)
        return (
          <ActionButtonWithTooltip
            key={action}
            hint={does ? text(does) : undefined}
            button={
              <Button
                size="sm"
                variant={action === "release_held" ? "default" : "outline"}
                onClick={() => setAsked({ kind: "action", action })}
              >
                {text(actionLabel(action, f.type))}
              </Button>
            }
          />
        )
      })}
      {dismissible && (
        <ActionButtonWithTooltip
          hint={text(
            "Not an issue / false positive — suppresses future alerts for this item"
          )}
          button={
            <Button
              variant="outline"
              size="sm"
              onClick={() => setAsked({ kind: "dismiss" })}
            >
              <AdminMessage id={"Dismiss"} />
            </Button>
          }
        />
      )}
      {resolvable && (
        <ActionButtonWithTooltip
          hint={text("Fixed — will reopen if detected again")}
          button={
            <Button
              variant="outline"
              size="sm"
              onClick={() => setAsked({ kind: "resolve" })}
            >
              <AdminMessage id={"Resolve"} />
            </Button>
          }
        />
      )}
      {asked && (
        <AskedDialog
          incident={f}
          asked={asked}
          onClose={() => setAsked(null)}
        />
      )}
    </div>
  )
}

function itemActionDisplayLabel(
  action: string,
  incidentType: string,
  refundAmount: string | null,
  text: (message: string) => string
): string {
  const base = text(actionLabel(action, incidentType))
  if (action === "cancel_and_refund" && refundAmount) {
    return `${base} (${refundAmount})`
  }
  return base
}

// IncidentItems pages the records the incident is about: the open ones while
// it is open, every one once it closed. Each open record offers the actions
// it takes now (its actions: none while approved work runs, again once it
// failed) and its dismissal.
function IncidentItems({
  incident,
  rows,
  isPending,
  isFetching,
  nextCursor,
  pages,
  collapseBody,
  singleDriftItem = false,
  technicalMeta,
}: {
  incident: Incident
  rows: IncidentItem[]
  isPending: boolean
  isFetching: boolean
  nextCursor?: string | null
  pages: ReturnType<typeof useCursorPages>
  collapseBody: boolean
  singleDriftItem?: boolean
  technicalMeta?: Record<string, unknown>
}) {
  const { text } = useAdminUI()
  const canUpdate = useIncidentUpdates(incident)
  const may = useActionGrant()
  const open = incident.status === "open"
  const [asked, setAsked] = React.useState<Asked | null>(null)
  const [selectedKeys, setSelectedKeys] = React.useState<Set<string>>(
    () => new Set()
  )
  const dismissible = canUpdate && open && !incident.hold
  const actionableRows = rows.filter(
    (item) => !item.cleared_at && item.actions.filter(may).length > 0
  )
  const showSelect = open && !incident.deployment && actionableRows.length > 1
  const selectedItems = actionableRows.filter((item) =>
    selectedKeys.has(item.key)
  )
  const sharedBulkActions =
    selectedItems.length > 0
      ? selectedItems[0].actions
          .filter(may)
          .filter((a) =>
            selectedItems.every((item) => item.actions.includes(a))
          )
      : []
  const allSelected =
    actionableRows.length > 0 &&
    actionableRows.every((item) => selectedKeys.has(item.key))
  const toggleItem = (key: string) => {
    setSelectedKeys((prev) => {
      const next = new Set(prev)
      if (next.has(key)) next.delete(key)
      else next.add(key)
      return next
    })
  }
  const toggleAll = () => {
    if (allSelected) setSelectedKeys(new Set())
    else setSelectedKeys(new Set(actionableRows.map((item) => item.key)))
  }

  return (
    <section className="grid gap-2" data-testid="incident-items">
      {(!singleDriftItem || showSelect) && (
        <div className="flex flex-wrap items-center justify-between gap-2">
          <h2 className="text-sm font-medium">
            <AdminMessage id={open ? "Open records" : "Records"} />
          </h2>
          {showSelect && (
            <label className="inline-flex cursor-pointer items-center gap-1.5 text-xs text-muted-foreground select-none">
              <input
                type="checkbox"
                checked={allSelected}
                onChange={toggleAll}
              />
              <AdminMessage id={"Select all"} />
            </label>
          )}
        </div>
      )}
      {showSelect && selectedItems.length > 0 && (
        <div
          className="flex flex-wrap items-center justify-between gap-2 rounded-md border bg-muted/40 px-3 py-2 text-xs"
          data-testid="incident-items-bulk-bar"
        >
          <div className="flex items-center gap-2">
            <span className="font-medium">
              {selectedItems.length} {text("selected")}
            </span>
            <Button
              size="sm"
              variant="ghost"
              onClick={() => setSelectedKeys(new Set())}
            >
              <AdminMessage id={"Clear"} />
            </Button>
          </div>
          <div className="flex flex-wrap items-center gap-1.5">
            {sharedBulkActions.map((action) => {
              const does = actionDoes(action, incident.type)
              return (
                <ActionButtonWithTooltip
                  key={action}
                  hint={does ? text(does) : undefined}
                  button={
                    <Button
                      size="sm"
                      variant={actionButtonVariant(action, sharedBulkActions)}
                      onClick={() =>
                        setAsked({
                          kind: "action",
                          action,
                          items: selectedItems,
                        })
                      }
                    >
                      {text(actionLabel(action, incident.type))} (
                      {selectedItems.length})
                    </Button>
                  }
                />
              )
            })}
          </div>
        </div>
      )}
      {isPending ? (
        <p className="text-sm text-muted-foreground">
          <AdminMessage id={"Loading…"} />
        </p>
      ) : !rows.length ? (
        <p className="text-sm text-muted-foreground">
          <AdminMessage id={"No open records."} />
        </p>
      ) : (
        rows.map((item) => {
          const actions = item.actions.filter(may)
          const offers = parseActionOffers(item.body, incident.evidence)
          const recommendedAction =
            incident.type === "drift.duplicate_billing" &&
            actions.includes("cancel_and_refund")
              ? "cancel_and_refund"
              : offers?.recommendedAction
          const sanitizedBody = sanitizedRecord(item.body)
          const itemFacts = extractFactsFromBody(sanitizedBody)
          const driftCard = hasDriftComparison(incident.type, itemFacts)
          const refundAmount = formatBlastRefundAmount(itemFacts)
          const selectable =
            showSelect && !item.cleared_at && actions.length > 0
          const matchPspActions = actions.filter(
            (a) => actionSide(a) === "match_psp"
          )
          const matchLocalActions = actions.filter(
            (a) => actionSide(a) === "match_local"
          )
          const otherActions = actions.filter((a) => actionSide(a) === "other")
          const symmetricDriftBar =
            isDriftType(incident.type) &&
            (matchPspActions.length > 0 || matchLocalActions.length > 0)

          const renderActionButton = (action: string, prominent = false) => {
            const does = actionDoes(action, incident.type)
            const isRecommended = recommendedAction === action
            const displayLabel = itemActionDisplayLabel(
              action,
              incident.type,
              refundAmount,
              text
            )
            const baseVariant =
              recommendedAction && !isRecommended && symmetricDriftBar
                ? "outline"
                : actionButtonVariant(action, actions)
            const strongDestructive =
              prominent && isRecommended && baseVariant === "destructive"
            return (
              <ActionButtonWithTooltip
                key={action}
                hint={does ? text(does) : undefined}
                button={
                  <Button
                    size={prominent ? "lg" : "sm"}
                    variant={baseVariant}
                    className={
                      prominent
                        ? strongDestructive
                          ? "h-10 bg-destructive px-4 text-sm font-medium text-white hover:bg-destructive/90"
                          : "h-10 px-4 text-sm font-medium"
                        : undefined
                    }
                    data-action={action}
                    data-recommended={isRecommended ? "true" : undefined}
                    onClick={() => setAsked({ kind: "action", action, item })}
                  >
                    <span>{displayLabel}</span>
                    {isRecommended && (
                      <span
                        className={
                          strongDestructive
                            ? "ml-2 rounded bg-white/20 px-1.5 py-0.5 text-[11px] font-medium text-white"
                            : "ml-1.5 rounded bg-background/20 px-1.5 py-0.5 text-[11px] font-medium"
                        }
                        data-testid="recommended-badge"
                      >
                        {text("Recommended")}
                      </span>
                    )}
                  </Button>
                }
              />
            )
          }

          const isDup = isDuplicateRecord(itemFacts)
          const targetLocalId =
            itemFacts.duplicate?.subscriptionId ??
            itemFacts.localSubscription?.subscriptionId
          const targetRemoteId =
            itemFacts.duplicate?.providerSchedule?.railSubscriptionId ??
            itemFacts.duplicate?.railSubscriptionId ??
            itemFacts.providerSchedule?.railSubscriptionId
          const targetRail =
            itemFacts.duplicate?.providerSchedule?.rail ??
            itemFacts.duplicate?.rail ??
            itemFacts.providerSchedule?.rail ??
            itemFacts.rail
          const keptLocalId = itemFacts.kept?.subscriptionId
          const keptRemoteId =
            itemFacts.kept?.providerSchedule?.railSubscriptionId ??
            itemFacts.kept?.railSubscriptionId
          const keptRail =
            itemFacts.kept?.providerSchedule?.rail ??
            itemFacts.kept?.rail ??
            targetRail

          const hasItemState = Boolean(
            item.dismissed_at ||
              item.cleared_at ||
              item.action ||
              item.action_failed
          )
          const showItemHeader =
            !singleDriftItem ||
            selectable ||
            hasItemState ||
            (!item.cleared_at &&
              !symmetricDriftBar &&
              (actions.length > 0 || dismissible))

          return (
            <div
              key={item.key}
              data-item={item.key}
              className={
                singleDriftItem
                  ? "grid gap-3"
                  : "grid gap-3 rounded-md border p-3"
              }
            >
              {showItemHeader && (
                <div className="flex flex-wrap items-start justify-between gap-2">
                  <div className="flex min-w-0 items-start gap-2">
                    {selectable && (
                      <input
                        type="checkbox"
                        aria-label={text("Select record")}
                        className="mt-0.5"
                        checked={selectedKeys.has(item.key)}
                        onChange={() => toggleItem(item.key)}
                      />
                    )}
                    <div className="grid min-w-0 gap-0.5">
                      {!singleDriftItem && (
                        <>
                          <p className="font-mono text-xs [overflow-wrap:anywhere]">
                            {item.key}
                          </p>
                          <p className="text-xs text-muted-foreground">
                            {text("First seen ")}
                            {formatDate(item.first_seen_at)}
                            {text(" · last seen ")}
                            {formatDate(item.last_seen_at)}
                          </p>
                        </>
                      )}
                      <ItemState item={item} incidentType={incident.type} />
                    </div>
                  </div>
                  {!item.cleared_at &&
                    !symmetricDriftBar &&
                    (actions.length > 0 || dismissible) && (
                      <div className="flex flex-wrap items-center gap-1.5">
                        {actions.map((action) => renderActionButton(action))}
                        {dismissible && (
                          <ActionButtonWithTooltip
                            hint={text(
                              "Not an issue / false positive — suppresses future alerts for this item"
                            )}
                            button={
                              <Button
                                size="sm"
                                variant="ghost"
                                onClick={() =>
                                  setAsked({ kind: "dismiss", item })
                                }
                              >
                                <AdminMessage id={"Dismiss"} />
                              </Button>
                            }
                          />
                        )}
                      </div>
                    )}
                </div>
              )}
              {driftCard && (
                <DriftItemCard
                  facts={itemFacts}
                  deployment={incident.deployment}
                  hideHeaderStrip={singleDriftItem}
                />
              )}
              {!item.cleared_at &&
                symmetricDriftBar &&
                (actions.length > 0 || dismissible) && (
                  <section
                    className="grid gap-3 rounded-lg border bg-card p-4"
                    data-testid="drift-action-bar"
                  >
                    <div className="grid gap-1">
                      <h3 className="text-sm font-semibold tracking-tight">
                        <AdminMessage id={"Action"} />
                      </h3>
                      {(targetLocalId || targetRemoteId) && (
                        <div
                          className="grid gap-0.5 text-xs text-muted-foreground"
                          data-testid="drift-action-target"
                        >
                          {isDup ? (
                            <>
                              <p>
                                {targetLocalId && (
                                  <>
                                    <span className="font-medium text-foreground">
                                      <AdminMessage id={"Cancel local:"} />
                                    </span>{" "}
                                    <span className="font-mono text-foreground">
                                      {targetLocalId}
                                    </span>
                                    {" · "}
                                  </>
                                )}
                                <span className="font-medium text-foreground">
                                  <AdminMessage id={"Delete provider schedule:"} />
                                </span>{" "}
                                {targetRemoteId ? (
                                  <>
                                    {targetRail ? `${railLabel(targetRail)} ` : ""}
                                    <span className="font-mono text-foreground">
                                      {targetRemoteId}
                                    </span>
                                  </>
                                ) : (
                                  <AdminMessage id={"none linked"} />
                                )}
                              </p>
                              {keptLocalId && (
                                <p>
                                  <span className="font-medium text-foreground">
                                    <AdminMessage id={"Keep:"} />
                                  </span>{" "}
                                  <span className="font-mono text-foreground">
                                    {keptLocalId}
                                  </span>
                                  {keptRemoteId && (
                                    <>
                                      {" · "}
                                      {keptRail ? `${railLabel(keptRail)} ` : ""}
                                      <span className="font-mono text-foreground">
                                        {keptRemoteId}
                                      </span>
                                    </>
                                  )}
                                </p>
                              )}
                            </>
                          ) : (
                            <p>
                              {targetLocalId && (
                                <>
                                  <span className="font-medium text-foreground">
                                    <AdminMessage id={"Local:"} />
                                  </span>{" "}
                                  <span className="font-mono text-foreground">
                                    {targetLocalId}
                                  </span>
                                  {targetRemoteId ? " · " : ""}
                                </>
                              )}
                              {targetRemoteId && (
                                <>
                                  <span className="font-medium text-foreground">
                                    <AdminMessage id={"Provider schedule:"} />
                                  </span>{" "}
                                  {targetRail ? `${railLabel(targetRail)} ` : ""}
                                  <span className="font-mono text-foreground">
                                    {targetRemoteId}
                                  </span>
                                </>
                              )}
                            </p>
                          )}
                        </div>
                      )}
                    </div>
                    <div className="flex flex-wrap items-center justify-between gap-3">
                      <div className="flex flex-wrap items-center gap-3">
                        {matchPspActions.length > 0 && (
                          <div
                            className="flex flex-wrap items-center gap-2"
                            data-action-group="match_psp"
                          >
                            <span className="text-[11px] font-medium text-muted-foreground uppercase">
                              <AdminMessage id={"Match PSP"} />
                            </span>
                            {matchPspActions.map((action) =>
                              renderActionButton(action, true)
                            )}
                          </div>
                        )}
                        {matchLocalActions.length > 0 && (
                          <div
                            className="flex flex-wrap items-center gap-2"
                            data-action-group="match_local"
                          >
                            <span className="text-[11px] font-medium text-muted-foreground uppercase">
                              <AdminMessage id={"Match Local"} />
                            </span>
                            {matchLocalActions.map((action) =>
                              renderActionButton(action, true)
                            )}
                          </div>
                        )}
                        {otherActions.length > 0 && (
                          <div className="flex flex-wrap items-center gap-2">
                            {otherActions.map((action) =>
                              renderActionButton(action, true)
                            )}
                          </div>
                        )}
                      </div>
                      {dismissible && (
                        <ActionButtonWithTooltip
                          hint={text(
                            "Not an issue / false positive — suppresses future alerts for this item"
                          )}
                          button={
                            <Button
                              size="lg"
                              variant="ghost"
                              className="h-10 px-4 text-sm"
                              onClick={() =>
                                setAsked({ kind: "dismiss", item })
                              }
                            >
                              <AdminMessage id={"Dismiss"} />
                            </Button>
                          }
                        />
                      )}
                    </div>
                  </section>
                )}
              {sanitizedBody &&
                (driftCard || collapseBody ? (
                  <TechnicalDetails
                    value={sanitizedBody}
                    meta={singleDriftItem ? technicalMeta : undefined}
                  />
                ) : (
                  <Body value={sanitizedBody} />
                ))}
            </div>
          )
        })
      )}
      <CursorPager
        pages={pages}
        rows={rows.length}
        nextCursor={nextCursor}
        busy={isFetching}
      />
      {asked && (
        <AskedDialog
          incident={incident}
          asked={asked}
          onDone={() => setSelectedKeys(new Set())}
          onClose={() => setAsked(null)}
        />
      )}
    </section>
  )
}

// ItemState is what became of a record: dismissed, approved and waiting for
// its operations or failed (naming the operations that did not succeed), or
// cleared.
function ItemState({
  item,
  incidentType,
}: {
  item: IncidentItem
  incidentType: string
}) {
  const { text } = useAdminUI()
  if (item.dismissed_at)
    return (
      <p className="text-xs" data-item-state="dismissed">
        {text("Dismissed by ")}
        {item.dismissed_by ?? "—"} · {formatDate(item.dismissed_at)}
      </p>
    )
  if (item.action)
    return (
      <>
        <p
          className={`text-xs ${item.action_failed ? "text-destructive" : ""}`}
          data-item-state={item.action_failed ? "failed" : "approved"}
        >
          {text(actionLabel(item.action, incidentType))}
          {text(" approved by ")}
          {item.acted_by ?? "—"} · {formatDate(item.acted_at)}
          {!item.cleared_at &&
            text(
              !item.action_failed
                ? ": it clears once its operations have run."
                : item.actions.length
                  ? ": its work did not complete. Approve it again, or dismiss it."
                  : ": its work did not complete. Dismiss it once you have handled it."
            )}
        </p>
        {!item.cleared_at && item.failed_operation_ids.length > 0 && (
          <p
            className="text-xs [overflow-wrap:anywhere] text-destructive"
            data-testid="failed-operations"
          >
            {text("Did not succeed: ")}
            <span className="font-mono">
              {item.failed_operation_ids.join(", ")}
            </span>
          </p>
        )}
      </>
    )
  if (item.cleared_at)
    return (
      <p className="text-xs text-muted-foreground" data-item-state="cleared">
        {text("Cleared ")}
        {formatDate(item.cleared_at)}
      </p>
    )
  return null
}

// REASON_BYTES is the longest reason the server takes, in UTF-8 bytes.
const REASON_BYTES = 1024

// AskedDialog asks a person why before they approve an action, dismiss the
// incident or a record of it, or resolve it; an action first says what it
// does and shows the record (and blast radius) it acts on, a hold's release or
// discard how many operations it holds.
function AskedDialog({
  incident: f,
  asked,
  onDone,
  onClose,
}: {
  incident: Incident
  asked: Asked
  onDone?: () => void
  onClose: () => void
}) {
  const { text, id: adminId } = useAdminUI()
  const { adminMutations, adminQueries, toast, toastApiError } =
    useAdminServices()
  const queryClient = useQueryClient()
  const acting = useMutation(adminMutations.actOnIncident(queryClient))
  const dismissal = useMutation(adminMutations.dismissIncident(queryClient))
  const resolution = useMutation(adminMutations.resolveIncident(queryClient))
  const provider = asked.kind === "action" && actionWritesProvider(asked.action)
  const destructiveProvider =
    asked.kind === "action" &&
    (asked.action === "cancel_and_refund" ||
      asked.action === "refund_charge" ||
      asked.action === "cancel_provider_schedule")
  const { data: controls } = useQuery({
    ...adminQueries.merchantControls(),
    enabled: provider,
  })
  const [reason, setReason] = React.useState("")
  const trimmed = reason.trim()
  const busy = acting.isPending || dismissal.isPending || resolution.isPending
  // A hold's release or discard takes the count the person read.
  const holding = asked.kind === "action" && holdAction(asked.action)
  const count = Number(f.evidence?.operations ?? 0)
  const required = asked.kind !== "resolve" || Boolean(f.hold)
  const bulkItems = asked.kind === "action" ? (asked.items ?? []) : []
  const actionRecordBody =
    asked.kind === "action" && bulkItems.length === 0
      ? sanitizedRecord(asked.item?.body)
      : null
  const singleFacts = actionRecordBody
    ? extractFactsFromBody(actionRecordBody)
    : null
  const singleRefund = singleFacts ? formatBlastRefundAmount(singleFacts) : null
  const bulkBlast =
    bulkItems.length > 0
      ? aggregateBlastRadius(bulkItems.map((item) => item.body))
      : null
  const bulkTotalBilled = bulkBlast
    ? formatBigIntTotals(bulkBlast.totalBilledByCurrency)
    : null
  const bulkRefund = bulkBlast
    ? formatBigIntTotals(bulkBlast.recommendedRefundByCurrency)
    : null

  const { title, description, confirm } =
    asked.kind === "action"
      ? {
          title: `${text(actionLabel(asked.action, f.type))}?`,
          description: text(actionDoes(asked.action, f.type)),
          confirm:
            bulkItems.length > 0
              ? `${text(actionLabel(asked.action, f.type))} (${bulkItems.length})`
              : text(actionLabel(asked.action, f.type)),
        }
      : asked.kind === "dismiss"
        ? {
            title: text(asked.item ? "Dismiss record" : "Dismiss incident"),
            description: text(
              asked.item
                ? "It clears and is never raised again."
                : "It is told no more, and resolves when its records clear."
            ),
            confirm: text("Dismiss"),
          }
        : {
            title: text("Resolve incident"),
            description: text(
              f.hold
                ? "Resolving it releases what it holds."
                : "Mark it resolved once you have handled its cause. If OpenRails sees it again, it opens anew."
            ),
            confirm: text("Mark resolved"),
          }

  const submit = async () => {
    try {
      if (asked.kind === "action") {
        const targetItems =
          bulkItems.length > 0
            ? bulkItems.map((i) => i.key)
            : asked.item
              ? [asked.item.key]
              : undefined
        const result = await acting.mutateAsync({
          id: f.id,
          action: asked.action,
          reason: trimmed,
          items: targetItems,
          expect: holding ? count : undefined,
        })
        const outcome = outcomeText(result.done)
        const heading = `${text(actionLabel(asked.action, f.type))}: ${text(outcome.title)}`
        if (outcome.skipped)
          toast.warning(heading, { description: outcome.skipped })
        else toast.success(heading)
      } else if (asked.kind === "dismiss") {
        await dismissal.mutateAsync({
          id: f.id,
          reason: trimmed,
          item: asked.item?.key,
        })
        toast.success(
          text(asked.item ? "Record dismissed" : "Incident dismissed")
        )
      } else {
        await resolution.mutateAsync({
          id: f.id,
          reason: trimmed || undefined,
        })
        toast.success(text("Incident resolved"))
      }
      onDone?.()
      onClose()
    } catch (err) {
      toastApiError(err, title)
    }
  }

  const confirmVariant =
    asked.kind === "action"
      ? actionSide(asked.action) === "match_psp" ||
        asked.action === "grant_access"
        ? "default"
        : "destructive"
      : "default"

  return (
    <Dialog open onOpenChange={(o) => !o && !busy && onClose()}>
      <DialogContent className={DIALOG_FORM}>
        <DialogHeader>
          <DialogTitle>{title}</DialogTitle>
          <DialogDescription>
            {f.label}
            {asked.kind !== "resolve" && asked.item
              ? ` · ${asked.item.key}`
              : ""}
          </DialogDescription>
        </DialogHeader>
        <div className="grid gap-2 text-sm">
          <p>{description}</p>
          {bulkItems.length > 0 && (
            <p className="font-medium" data-testid="bulk-items-count">
              {text("Applies to ")}
              {bulkItems.length}
              {text(
                bulkItems.length === 1
                  ? " selected record."
                  : " selected records."
              )}
            </p>
          )}
          {asked.kind === "action" && bulkBlast && bulkBlast.itemCount > 0 && (
            <div
              className="grid gap-1 rounded-md border bg-muted/30 p-2.5 text-xs"
              data-testid="bulk-blast-radius"
            >
              {bulkTotalBilled && (
                <p>
                  <span className="text-muted-foreground">
                    {text("Total billed")}:{" "}
                  </span>
                  <span className="font-medium">{bulkTotalBilled}</span>
                </p>
              )}
              {asked.action === "cancel_and_refund" ? (
                <p>
                  <span className="text-muted-foreground">
                    {text("Estimated refund")}:{" "}
                  </span>
                  <span className="font-medium">
                    {bulkRefund ?? formatZeroAmount()}
                    {bulkBlast.refundableChargeCount > 0
                      ? ` (${bulkBlast.refundableChargeCount})`
                      : ""}
                  </span>
                </p>
              ) : asked.action === "cancel_provider_schedule" ||
                asked.action === "adopt_or_revive" ? (
                <p>
                  <span className="text-muted-foreground">
                    {text("Refund issued")}:{" "}
                  </span>
                  <span className="font-medium">
                    {formatZeroAmount()} ({text("no refund")})
                  </span>
                </p>
              ) : null}
            </div>
          )}
          {asked.kind === "action" &&
            singleFacts &&
            (singleFacts.blastRadius || singleRefund) && (
              <div
                className="rounded-md border bg-muted/30 px-2.5 py-2 text-xs"
                data-testid="action-blast-summary"
              >
                {asked.action === "cancel_and_refund" ? (
                  <p>
                    <span className="text-muted-foreground">
                      {text("Refund to issue")}:{" "}
                    </span>
                    <span className="font-medium">
                      {singleRefund ??
                        formatZeroAmount(
                          singleFacts.blastRadius?.currency ??
                            singleFacts.currency
                        )}
                    </span>
                  </p>
                ) : asked.action === "cancel_provider_schedule" ||
                  asked.action === "adopt_or_revive" ? (
                  <p>
                    <span className="text-muted-foreground">
                      {text("Refund issued")}:{" "}
                    </span>
                    <span className="font-medium">
                      {formatZeroAmount(
                        singleFacts.blastRadius?.currency ??
                          singleFacts.currency
                      )}{" "}
                      ({text("no refund")})
                    </span>
                  </p>
                ) : null}
              </div>
            )}
          {holding && (
            <p className="font-medium" data-testid="held-count">
              {text("It holds ")}
              {count}
              {text(count === 1 ? " operation." : " operations.")}
            </p>
          )}
          {actionRecordBody && (
            <div
              className="max-h-64 overflow-y-auto rounded-md border p-2"
              data-testid="action-record"
            >
              <Body value={actionRecordBody} />
            </div>
          )}
          {provider && controls?.writes === "readonly" && (
            <p className="font-medium" data-testid="writes-note">
              <AdminMessage
                id={
                  "This merchant is read-only: its provider writes wait until writes are turned on."
                }
              />
            </p>
          )}
          {destructiveProvider && controls?.destructive_armed === false && (
            <p className="font-medium" data-testid="disarmed-note">
              <AdminMessage
                id={
                  "Destructive actions are disarmed for this merchant: external provider cancels, deletes, and refunds wait in Provider Outbox until armed."
                }
              />
            </p>
          )}
        </div>
        <div className="grid gap-1.5">
          <Label htmlFor={adminId("incident-reason")}>
            <AdminMessage id={required ? "Reason (required)" : "Reason"} />
          </Label>
          <Textarea
            id={adminId("incident-reason")}
            value={reason}
            onChange={(event) => {
              const next = event.target.value
              if (new TextEncoder().encode(next).length <= REASON_BYTES)
                setReason(next)
            }}
          />
        </div>
        <DialogFooter>
          <Button variant="outline" disabled={busy} onClick={onClose}>
            <AdminMessage id={"Cancel"} />
          </Button>
          <Button
            variant={confirmVariant}
            disabled={busy || (required && !trimmed)}
            onClick={() => void submit()}
          >
            {busy ? text("Working…") : confirm}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

// outcomeText says what an action did to the records it named: done, queued
// (a record clears once its operations run) or skipped, with why.
function outcomeText(done: IncidentActionDone[]) {
  const count = (o: IncidentActionDone["outcome"]) =>
    done.filter((d) => d.outcome === o).length
  const parts = [
    count("completed") && `${count("completed")} done`,
    count("queued") && `${count("queued")} queued`,
    count("skipped") && `${count("skipped")} skipped`,
  ].filter(Boolean)
  return {
    title: parts.join(", ") || "nothing to do",
    skipped: done
      .filter((d) => d.outcome === "skipped")
      .map((d) => `${d.key}: ${d.detail ?? "skipped"}`)
      .join("; "),
  }
}

// Body is a record's redacted body or an incident's evidence, as fields: an
// amount as money in its currency (a <prefix>_amount's <prefix>_currency
// beside it, else its object's currency, else the nearest enclosing one), a
// total by currency as money, an instant as a date, and a customer's,
// subscription's, payment's or invoice's id as a link to its page. Internal
// action-offer payloads are omitted.
function Body({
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
            <dt className="text-muted-foreground">{name}</dt>
            <dd
              className="min-w-0 [overflow-wrap:anywhere]"
              data-field={technical ? undefined : name}
            >
              <Field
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

function Field({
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
            <Field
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
  return <span className="font-mono">{text}</span>
}
