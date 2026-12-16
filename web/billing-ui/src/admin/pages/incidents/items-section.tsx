import * as React from "react"

import { CursorPager } from "#orba/components/cursor-pager"
import { Button } from "#orba/components/ui/button"
import type { useCursorPages } from "#orba/lib/cursor-pages"
import { formatDate, railLabel, shortId } from "#orba/lib/format"
import { Link } from "#orba/router"
import type { Incident, IncidentItem } from "#orck/wire"

import {
  ActionButtonWithTooltip,
  AskedDialog,
  useActionGrant,
  useIncidentUpdates,
  type Asked,
} from "./action-dialog"
import { DriftItemCard } from "./drift-card"
import { Body, TechnicalDetails } from "./evidence-body"
import {
  actionButtonVariant,
  actionDoes,
  actionLabel,
  actionSide,
  isDriftType,
  orderActionsWithRecommended,
  resolveRecommendedAction,
} from "./model"
import {
  extractFactsFromBody,
  formatBlastCreditAmount,
  formatBlastRefundAmount,
  formatStoredAmountWithCode,
  hasDriftComparison,
  isDuplicateRecord,
  sanitizedRecord,
} from "./summary"

function itemActionDisplayLabel(
  action: string,
  incidentType: string,
  refundAmount: string | null,
  creditAmount: string | null
): string {
  const base = actionLabel(action, incidentType)
  if (action === "cancel_and_refund" && refundAmount) {
    return `${base} (${refundAmount})`
  }
  if (action === "credit_and_takeover" && creditAmount) {
    return `${base} (${creditAmount})`
  }
  return base
}

// IncidentItems pages the records the incident is about: the open ones while
// it is open, every one once it closed. Each open record offers the actions
// it takes now (its actions: none while approved work runs, again once it
// failed) and its dismissal.
export function IncidentItems({
  incident,
  rows,
  isPending,
  isFetching,
  nextCursor,
  pages,
  collapseBody,
  singleDriftItem = false,
  summaryCustomerId,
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
  summaryCustomerId?: string
  technicalMeta?: Record<string, unknown>
}) {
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
          // A transaction confirms one sale.
          .filter((a) => a !== "confirm_sale")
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
            {open ? "Open records" : "Records"}
          </h2>
          {showSelect && (
            <label className="inline-flex cursor-pointer items-center gap-1.5 text-xs text-muted-foreground select-none">
              <input
                type="checkbox"
                checked={allSelected}
                onChange={toggleAll}
              />
              Select all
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
            <span className="font-medium">{selectedItems.length} selected</span>
            <Button
              size="sm"
              variant="ghost"
              onClick={() => setSelectedKeys(new Set())}
            >
              Clear
            </Button>
          </div>
          <div className="flex flex-wrap items-center gap-1.5">
            {sharedBulkActions.map((action) => {
              const does = actionDoes(action, incident.type)
              return (
                <ActionButtonWithTooltip
                  key={action}
                  hint={does || undefined}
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
                      {actionLabel(action, incident.type)} (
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
        <p className="text-sm text-muted-foreground">Loading…</p>
      ) : !rows.length ? (
        <p className="text-sm text-muted-foreground">No open records.</p>
      ) : (
        rows.map((item) => {
          const rawActions = item.actions.filter(may)
          const recommendedAction = resolveRecommendedAction(
            incident.type,
            rawActions,
            item.body,
            incident.evidence
          )
          const actions = orderActionsWithRecommended(
            rawActions,
            recommendedAction
          )
          const sanitizedBody = sanitizedRecord(item.body)
          const itemFacts = extractFactsFromBody(sanitizedBody)
          const driftCard = hasDriftComparison(incident.type, itemFacts)
          const refundAmount = formatBlastRefundAmount(itemFacts)
          const creditAmount = formatBlastCreditAmount(itemFacts)
          const selectable =
            showSelect && !item.cleared_at && actions.length > 0
          const matchPspActions = orderActionsWithRecommended(
            actions.filter((a) => actionSide(a) === "match_psp"),
            recommendedAction
          )
          const matchLocalActions = orderActionsWithRecommended(
            actions.filter((a) => actionSide(a) === "match_local"),
            recommendedAction
          )
          const otherActions = orderActionsWithRecommended(
            actions.filter((a) => actionSide(a) === "other"),
            recommendedAction
          )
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
              creditAmount
            )
            const baseVariant =
              recommendedAction && !isRecommended && symmetricDriftBar
                ? "outline"
                : actionButtonVariant(action, actions, recommendedAction)
            const strongDestructive =
              isRecommended && baseVariant === "destructive"
            return (
              <ActionButtonWithTooltip
                key={action}
                hint={does || undefined}
                button={
                  <Button
                    size={prominent ? "lg" : "sm"}
                    variant={baseVariant}
                    className={
                      prominent
                        ? strongDestructive
                          ? "h-10 bg-destructive px-4 text-sm font-medium text-white hover:bg-destructive/90"
                          : "h-10 px-4 text-sm font-medium"
                        : strongDestructive
                          ? "bg-destructive font-medium text-white hover:bg-destructive/90"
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
                        Recommended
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

          const isUnappliedItem =
            incident.type === "provider.unapplied" && !driftCard
          const unappliedAmount =
            itemFacts.amount && itemFacts.currency
              ? formatStoredAmountWithCode(itemFacts.amount, itemFacts.currency)
              : null
          const unappliedDate =
            itemFacts.chargedAt ??
            (typeof sanitizedBody?.occurred_at === "string"
              ? sanitizedBody.occurred_at
              : undefined) ??
            (typeof sanitizedBody?.created_at === "string"
              ? sanitizedBody.created_at
              : undefined)
          const unappliedVault =
            typeof sanitizedBody?.vault === "string" && sanitizedBody.vault
              ? sanitizedBody.vault
              : undefined
          const hasUnappliedSummary =
            isUnappliedItem &&
            Boolean(
              itemFacts.customerId ||
              itemFacts.subscriptionId ||
              unappliedAmount ||
              unappliedDate ||
              unappliedVault
            )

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
                        aria-label="Select record"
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
                          {hasUnappliedSummary && (
                            <p
                              className="flex flex-wrap items-center gap-x-2 gap-y-0.5 text-xs text-muted-foreground"
                              data-testid="unapplied-item-summary"
                            >
                              {itemFacts.customerId && (
                                <span>
                                  Customer:{" "}
                                  <Link
                                    to={`/customers/${encodeURIComponent(itemFacts.customerId)}`}
                                    className="font-mono text-foreground underline underline-offset-2"
                                    title={itemFacts.customerId}
                                  >
                                    {shortId(itemFacts.customerId, 16)}
                                  </Link>
                                </span>
                              )}
                              {itemFacts.subscriptionId && (
                                <span>
                                  Subscription:{" "}
                                  <Link
                                    to={`/subscriptions/${encodeURIComponent(itemFacts.subscriptionId)}`}
                                    className="font-mono text-foreground underline underline-offset-2"
                                    title={itemFacts.subscriptionId}
                                  >
                                    {shortId(itemFacts.subscriptionId, 16)}
                                  </Link>
                                </span>
                              )}
                              {unappliedAmount && (
                                <span className="font-medium text-foreground">
                                  {unappliedAmount}
                                </span>
                              )}
                              {unappliedDate && (
                                <span>{formatDate(unappliedDate)}</span>
                              )}
                              {unappliedVault && (
                                <span>
                                  Vault:{" "}
                                  <span className="font-mono">
                                    {unappliedVault}
                                  </span>
                                </span>
                              )}
                            </p>
                          )}
                          <p className="text-xs text-muted-foreground">
                            {"First seen "}
                            {formatDate(item.first_seen_at)}
                            {" · last seen "}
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
                            hint="Not an issue / false positive — suppresses future alerts for this item"
                            button={
                              <Button
                                size="sm"
                                variant="ghost"
                                onClick={() =>
                                  setAsked({ kind: "dismiss", item })
                                }
                              >
                                Dismiss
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
                  hideCustomer={Boolean(
                    summaryCustomerId &&
                    itemFacts.customerId === summaryCustomerId
                  )}
                />
              )}
              {!item.cleared_at &&
                symmetricDriftBar &&
                (actions.length > 0 || dismissible) && (
                  <section
                    className="grid gap-3 rounded-lg border bg-card p-4"
                    data-testid="drift-action-bar"
                  >
                    <div className="flex flex-wrap items-start justify-between gap-2">
                      <div className="grid gap-1">
                        <h3 className="text-sm font-semibold tracking-tight">
                          Action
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
                                        Cancel local:
                                      </span>{" "}
                                      <span className="font-mono text-foreground">
                                        {targetLocalId}
                                      </span>
                                      {" · "}
                                    </>
                                  )}
                                  <span className="font-medium text-foreground">
                                    Delete provider schedule:
                                  </span>{" "}
                                  {targetRemoteId ? (
                                    <>
                                      {targetRail
                                        ? `${railLabel(targetRail)} `
                                        : ""}
                                      <span className="font-mono text-foreground">
                                        {targetRemoteId}
                                      </span>
                                    </>
                                  ) : (
                                    "none linked"
                                  )}
                                </p>
                                {keptLocalId && (
                                  <p>
                                    <span className="font-medium text-foreground">
                                      Keep:
                                    </span>{" "}
                                    <span className="font-mono text-foreground">
                                      {keptLocalId}
                                    </span>
                                    {keptRemoteId && (
                                      <>
                                        {" · "}
                                        {keptRail
                                          ? `${railLabel(keptRail)} `
                                          : ""}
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
                                      Local:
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
                                      Provider schedule:
                                    </span>{" "}
                                    {targetRail
                                      ? `${railLabel(targetRail)} `
                                      : ""}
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
                      {dismissible && (
                        <ActionButtonWithTooltip
                          hint="Not an issue / false positive — suppresses future alerts for this item"
                          button={
                            <Button
                              size="sm"
                              variant="ghost"
                              className="shrink-0"
                              onClick={() =>
                                setAsked({ kind: "dismiss", item })
                              }
                            >
                              Dismiss
                            </Button>
                          }
                        />
                      )}
                    </div>
                    <div className="flex flex-wrap items-center gap-3">
                      {matchPspActions.length > 0 && (
                        <div
                          className="flex flex-wrap items-center gap-2"
                          data-action-group="match_psp"
                        >
                          <span className="text-[11px] font-medium text-muted-foreground uppercase">
                            Match PSP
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
                            Match Local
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
                  </section>
                )}
              {sanitizedBody &&
                (driftCard || collapseBody || hasUnappliedSummary ? (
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
  if (item.dismissed_at)
    return (
      <p className="text-xs" data-item-state="dismissed">
        {"Dismissed by "}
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
          {actionLabel(item.action, incidentType)}
          {" approved by "}
          {item.acted_by ?? "—"} · {formatDate(item.acted_at)}
          {!item.cleared_at &&
            (!item.action_failed
              ? ": it clears once its operations have run."
              : item.actions.length
                ? ": its work did not complete. Approve it again, or dismiss it."
                : ": its work did not complete. Dismiss it once you have handled it.")}
        </p>
        {!item.cleared_at && item.failed_operation_ids.length > 0 && (
          <p
            className="text-xs [overflow-wrap:anywhere] text-destructive"
            data-testid="failed-operations"
          >
            {"Did not succeed: "}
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
        {"Cleared "}
        {formatDate(item.cleared_at)}
      </p>
    )
  return null
}
