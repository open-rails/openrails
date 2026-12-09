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
  formatStoredAmount,
  shortId,
} from "#orba/lib/format"
import { Link, useParams } from "#orba/router"
import { AdminMessage, useAdminUI } from "#orba/ui-context"
import type {
  Incident,
  IncidentActionDone,
  IncidentItem,
} from "#orck/wire"

import { IncidentBadges } from "./badges"
import {
  actionDoes,
  actionGrant,
  actionLabel,
  holdAction,
  holdActions,
  kept,
  personReset,
  recordPath,
  severityTone,
  unmappedPrice,
  type ActionGrant,
} from "./model"
import {
  evidenceMatches,
  extractFactsFromBody,
  extractIncidentFacts,
  formatAfterCancelGap,
  formatCancelType,
  formatHydratedCustomer,
  formatRefundableTotals,
  formatStoredAmountWithCode,
  hasTicketSummary,
  isDuplicateRecord,
  sanitizedRecord,
  type IncidentFacts,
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
  const showSummary = hasTicketSummary(incident, facts)
  const sanitizedEvidence = sanitizedRecord(incident.evidence)
  const evidenceDuplicated = Boolean(
    singleItem &&
      sanitizedEvidence &&
      evidenceMatches(incident.evidence, singleItem.body)
  )

  const metadataFacts: [string, React.ReactNode][] = [
    ["Opened", formatDate(incident.opened_at)],
    ["Last seen", formatDate(incident.last_seen_at)],
    ["Open records", incident.open_items],
  ]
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

  return (
    <TooltipProvider>
      <div className="flex flex-col gap-5" data-incident={incident.id}>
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
          <IncidentSummaryCard incident={incident} facts={facts} />
        )}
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
        <dl className="grid grid-cols-2 gap-3 text-sm sm:grid-cols-3">
          {metadataFacts.map(([label, value]) => (
            <div key={label}>
              <dt className="text-muted-foreground">{text(label)}</dt>
              <dd className="[overflow-wrap:anywhere]">{value}</dd>
            </div>
          ))}
        </dl>
        {sanitizedEvidence && !evidenceDuplicated && (
          showSummary ? (
            <TechnicalDetails value={sanitizedEvidence} />
          ) : (
            <section className="grid gap-2" data-testid="incident-evidence">
              <h2 className="text-sm font-medium">
                <AdminMessage id={"What OpenRails saw"} />
              </h2>
              <Body value={sanitizedEvidence} />
            </section>
          )
        )}
        <IncidentItems
          incident={incident}
          rows={rows}
          isPending={itemsQuery.isPending}
          isFetching={itemsQuery.isFetching}
          nextCursor={itemsQuery.data?.next_cursor}
          pages={pages}
          collapseBody={evidenceDuplicated || showSummary}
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
}: {
  incident: Incident
  facts: IncidentFacts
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
  const refundableSummary = formatRefundableTotals(facts.refundableTotals)

  const chips: { label: string; to: string; value: string; testId: string }[] =
    []
  if (customerId) {
    chips.push({
      label: text("Customer"),
      to: `/customers/${encodeURIComponent(customerId)}`,
      value: customerDisplay !== customerId ? customerDisplay : shortId(customerId, 12),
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
            {formattedAmount ? (
              <strong>{formattedAmount}</strong>
            ) : (
              "again"
            )}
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
      ) : customerId ? (
        <p className="leading-relaxed">
          <AdminMessage id={"Customer"} />
          {": "}
          {customerNode}
        </p>
      ) : null}
      {chips.length > 0 && (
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
      )}
    </section>
  )
}

// DuplicateItemSummary presents one billing.duplicate record cleanly with live
// customer hydration and clickable entity links while preserving structured
// data-field attributes for assertions.
function DuplicateItemSummary({
  facts,
  deployment,
}: {
  facts: IncidentFacts
  deployment: boolean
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
  const refundableText = formatRefundableTotals(facts.refundableTotals)

  return (
    <div
      className="grid gap-2 rounded-md bg-muted/30 p-3 text-xs sm:grid-cols-2 lg:grid-cols-4"
      data-testid="duplicate-item-summary"
    >
      {customerId && (
        <div className="grid gap-0.5">
          <span className="text-muted-foreground">{text("Customer")}</span>
          <Link
            to={`/customers/${encodeURIComponent(customerId)}`}
            className="font-medium [overflow-wrap:anywhere] underline-offset-2 hover:underline"
          >
            {customerDisplay}
          </Link>
        </div>
      )}
      {facts.duplicate && (
        <div className="grid gap-0.5" data-field="duplicate">
          <span className="text-muted-foreground">
            {text("Duplicate subscription")}
          </span>
          <div className="flex flex-wrap items-center gap-1.5">
            {facts.duplicate.subscriptionId && (
              <Link
                to={`/subscriptions/${encodeURIComponent(facts.duplicate.subscriptionId)}`}
                className="font-mono underline-offset-2 hover:underline"
              >
                {facts.duplicate.subscriptionId}
              </Link>
            )}
            {facts.duplicate.amount && facts.duplicate.currency && (
              <span className="font-medium" data-field="amount">
                {formatStoredAmount(
                  facts.duplicate.amount,
                  facts.duplicate.currency
                )}
              </span>
            )}
          </div>
        </div>
      )}
      {facts.kept && (
        <div className="grid gap-0.5" data-field="kept">
          <span className="text-muted-foreground">
            {text("Kept subscription")}
          </span>
          <div className="flex flex-wrap items-center gap-1.5">
            {facts.kept.subscriptionId && (
              <Link
                to={`/subscriptions/${encodeURIComponent(facts.kept.subscriptionId)}`}
                className="font-mono underline-offset-2 hover:underline"
              >
                {facts.kept.subscriptionId}
              </Link>
            )}
            {facts.kept.amount && facts.kept.currency && (
              <span className="font-medium" data-field="amount">
                {formatStoredAmount(facts.kept.amount, facts.kept.currency)}
              </span>
            )}
          </div>
        </div>
      )}
      {(refundableText || facts.paymentId) && (
        <div className="grid gap-1">
          {refundableText && (
            <div className="grid gap-0.5">
              <span className="text-muted-foreground">
                {text("Refundable total")}
              </span>
              <span className="font-medium" data-field="refundable_totals">
                {refundableText}
              </span>
            </div>
          )}
          {facts.paymentId && (
            <div className="grid gap-0.5">
              <span className="text-muted-foreground">
                {text("Latest payment")}
              </span>
              <Link
                to={`/payments/${encodeURIComponent(facts.paymentId)}`}
                className="font-mono underline-offset-2 hover:underline"
              >
                {shortId(facts.paymentId, 16)}
              </Link>
            </div>
          )}
        </div>
      )}
    </div>
  )
}

function TechnicalDetails({ value }: { value: Record<string, unknown> }) {
  return (
    <details
      className="rounded-md border bg-muted/20 px-3 py-2 text-xs"
      data-testid="technical-details"
    >
      <summary className="cursor-pointer font-medium text-muted-foreground select-none hover:text-foreground">
        <AdminMessage id={"Technical details"} />
      </summary>
      <div className="mt-2 grid gap-3">
        <Body value={value} technical />
        <div className="grid gap-1">
          <span className="text-muted-foreground">
            <AdminMessage id={"Raw JSON"} />
          </span>
          <pre className="max-h-64 overflow-auto rounded bg-muted/50 p-2 font-mono text-[11px]">
            {JSON.stringify(value, null, 2)}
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
    config,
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
}: {
  incident: Incident
  rows: IncidentItem[]
  isPending: boolean
  isFetching: boolean
  nextCursor?: string | null
  pages: ReturnType<typeof useCursorPages>
  collapseBody: boolean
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
  const showSelect =
    open && !incident.deployment && actionableRows.length > 1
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
              const secondary =
                action === "cancel_provider_schedule" &&
                sharedBulkActions.includes("cancel_and_refund")
              return (
                <ActionButtonWithTooltip
                  key={action}
                  hint={does ? text(does) : undefined}
                  button={
                    <Button
                      size="sm"
                      variant={secondary ? "outline" : "destructive"}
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
          const sanitizedBody = sanitizedRecord(item.body)
          const itemFacts = extractFactsFromBody(sanitizedBody)
          const duplicateSummary = isDuplicateRecord(itemFacts)
          const selectable = showSelect && !item.cleared_at && actions.length > 0
          return (
            <div
              key={item.key}
              data-item={item.key}
              className="grid gap-2 rounded-md border p-3"
            >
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
                    <p className="font-mono text-xs [overflow-wrap:anywhere]">
                      {item.key}
                    </p>
                    <p className="text-xs text-muted-foreground">
                      {text("First seen ")}
                      {formatDate(item.first_seen_at)}
                      {text(" · last seen ")}
                      {formatDate(item.last_seen_at)}
                    </p>
                    <ItemState item={item} incidentType={incident.type} />
                  </div>
                </div>
                {!item.cleared_at && (actions.length > 0 || dismissible) && (
                  <div className="flex flex-wrap items-center gap-1.5">
                    {actions.map((action) => {
                      const does = actionDoes(action, incident.type)
                      const secondary =
                        action === "cancel_provider_schedule" &&
                        actions.includes("cancel_and_refund")
                      return (
                        <ActionButtonWithTooltip
                          key={action}
                          hint={does ? text(does) : undefined}
                          button={
                            <Button
                              size="sm"
                              variant={secondary ? "outline" : "destructive"}
                              onClick={() =>
                                setAsked({ kind: "action", action, item })
                              }
                            >
                              {text(actionLabel(action, incident.type))}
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
                            size="sm"
                            variant="ghost"
                            onClick={() => setAsked({ kind: "dismiss", item })}
                          >
                            <AdminMessage id={"Dismiss"} />
                          </Button>
                        }
                      />
                    )}
                  </div>
                )}
              </div>
              {duplicateSummary && (
                <DuplicateItemSummary
                  facts={itemFacts}
                  deployment={incident.deployment}
                />
              )}
              {sanitizedBody &&
                (duplicateSummary || collapseBody ? (
                  <TechnicalDetails value={sanitizedBody} />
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
// does and shows the record it acts on, a hold's release or discard how many
// operations it holds.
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
  const provider =
    asked.kind === "action" && actionGrant(asked.action) !== "config"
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
            variant={asked.kind === "action" ? "destructive" : "default"}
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
// recommendation payloads are omitted.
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
      k !== "recommendation" && v !== null && v !== "" && v !== undefined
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
