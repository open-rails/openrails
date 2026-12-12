import { useQuery } from "@tanstack/react-query"

import { Badge } from "#orba/components/ui/badge"
import { useAdminServices } from "#orba/context"
import { useAdminArea } from "#orba/lib/capabilities"
import {
  formatDate,
  formatDay,
  formatNativeAmount,
  formatStoredAmount,
  railLabel,
  shortId,
} from "#orba/lib/format"
import { Link } from "#orba/router"

import {
  formatCadence,
  formatEndReason,
  formatHydratedCustomer,
  formatProviderRawStatus,
  formatRefundableTotals,
  formatZeroAmount,
  isDuplicateRecord,
  parsePositiveNativeBigInt,
  type BlastRadiusFacts,
  type IncidentFacts,
  type ProviderScheduleFacts,
} from "./summary"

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
  const cadence = formatCadence(ps.intervalMonths, ps.intervalDays)
  const amountFormatted = formatScheduleAmount(ps, fallbackCurrency)
  return (
    <dl className="grid grid-cols-[minmax(5.5rem,auto)_1fr] gap-x-3 gap-y-1">
      {ps.rail && (
        <>
          <dt className="text-muted-foreground">Rail</dt>
          <dd className="font-medium">{railLabel(ps.rail)}</dd>
        </>
      )}
      {ps.railSubscriptionId && (
        <>
          <dt className="text-muted-foreground">Schedule ID</dt>
          <dd className="font-mono [overflow-wrap:anywhere]">
            {ps.railSubscriptionId}
          </dd>
        </>
      )}
      {ps.rawStatus && ps.rawStatus !== ps.status && (
        <>
          <dt className="text-muted-foreground">Provider status</dt>
          <dd data-testid="provider-raw-status">
            {formatProviderRawStatus(ps.rawStatus, ps.rail)}
          </dd>
        </>
      )}
      {amountFormatted && (
        <>
          <dt className="text-muted-foreground">Amount</dt>
          <dd className="font-medium">{amountFormatted}</dd>
        </>
      )}
      {cadence && (
        <>
          <dt className="text-muted-foreground">Cadence</dt>
          <dd>{cadence}</dd>
        </>
      )}
      {ps.nextBillingAt && (
        <>
          <dt className="text-muted-foreground">Next billing</dt>
          <dd>{formatDate(ps.nextBillingAt)}</dd>
        </>
      )}
      {ps.lastPaidAt && (
        <>
          <dt className="text-muted-foreground">Last paid</dt>
          <dd>{formatDate(ps.lastPaidAt)}</dd>
        </>
      )}
      {ps.remotePlanId && (
        <>
          <dt className="text-muted-foreground">Provider plan</dt>
          <dd className="font-mono [overflow-wrap:anywhere]">
            {ps.remotePlanId}
          </dd>
        </>
      )}
      {ps.remoteCustomerRef && (
        <>
          <dt className="text-muted-foreground">Provider customer</dt>
          <dd className="font-mono [overflow-wrap:anywhere]">
            {ps.remoteCustomerRef}
          </dd>
        </>
      )}
      {ps.observedAt && (
        <>
          <dt className="text-muted-foreground">Observed</dt>
          <dd>
            {formatDate(ps.observedAt)}
            {ps.observationSource ? ` · ${ps.observationSource}` : ""}
          </dd>
        </>
      )}
    </dl>
  )
}

function DuplicateProviderScheduleBox({
  schedule,
  fallbackCurrency,
  fallbackRail,
  fallbackRailSubscriptionId,
  testId,
}: {
  schedule?: ProviderScheduleFacts
  fallbackCurrency?: string
  fallbackRail?: string
  fallbackRailSubscriptionId?: string
  testId: string
}) {
  return (
    <div
      className="grid gap-1.5 rounded border bg-background/70 p-2.5"
      data-testid={testId}
    >
      <div className="flex flex-wrap items-center justify-between gap-1.5">
        <span className="font-medium text-muted-foreground">
          Provider Schedule
        </span>
        {schedule?.status && (
          <Badge
            variant="secondary"
            className={scheduleStatusTone(schedule.status)}
          >
            {schedule.status}
          </Badge>
        )}
      </div>
      {schedule ? (
        <ProviderScheduleDetails
          ps={schedule}
          fallbackCurrency={fallbackCurrency}
        />
      ) : fallbackRailSubscriptionId ? (
        <dl className="grid grid-cols-[minmax(5.5rem,auto)_1fr] gap-x-3 gap-y-1">
          {fallbackRail && (
            <>
              <dt className="text-muted-foreground">Rail</dt>
              <dd className="font-medium">{railLabel(fallbackRail)}</dd>
            </>
          )}
          <dt className="text-muted-foreground">Schedule ID</dt>
          <dd className="font-mono [overflow-wrap:anywhere]">
            {fallbackRailSubscriptionId}
          </dd>
        </dl>
      ) : (
        <p className="text-muted-foreground">No provider schedule linked.</p>
      )}
    </div>
  )
}

// DriftItemCard renders side-by-side Provider Schedule (PSP Truth) vs Local
// Subscription (Merchant Intent), optional kept duplicate peer, and upfront
// Blast Radius with an expandable list of refundable charges.
export function DriftItemCard({
  facts,
  deployment,
  hideHeaderStrip = false,
  hideCustomer = false,
}: {
  facts: IncidentFacts
  deployment: boolean
  hideHeaderStrip?: boolean
  hideCustomer?: boolean
}) {
  const { adminQueries } = useAdminServices()
  const canReadCustomers = useAdminArea()
  const customerId = facts.customerId ?? ""
  const showCustomerInStrip = !hideHeaderStrip && !hideCustomer && Boolean(customerId)
  const { data: customer } = useQuery({
    ...adminQueries.customer(customerId),
    enabled: showCustomerInStrip && canReadCustomers && !deployment,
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
    ps?.currency ?? ls?.currency ?? facts.kept?.currency ?? facts.currency
  const lsAmountFormatted =
    ls?.amount && ls?.currency
      ? formatStoredAmount(ls.amount, ls.currency)
      : null
  const endReasonLabel = formatEndReason(ls?.endReason)
  const dupProviderSchedule = facts.duplicate?.providerSchedule ?? ps
  const keptProviderSchedule = facts.kept?.providerSchedule

  return (
    <div className="grid gap-3 text-xs" data-testid="drift-item-card">
      {!hideHeaderStrip &&
        (showCustomerInStrip || facts.productKey || facts.rail) && (
        <div className="flex flex-wrap items-center gap-x-4 gap-y-1 rounded-md bg-muted/30 px-3 py-2">
          {showCustomerInStrip && (
            <div className="flex items-center gap-1.5">
              <span className="text-muted-foreground">Customer:</span>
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
              <span className="text-muted-foreground">Product:</span>
              <span className="font-mono font-medium">{facts.productKey}</span>
            </div>
          )}
          {facts.rail && (
            <div className="flex items-center gap-1.5">
              <span className="text-muted-foreground">Rail:</span>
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
                Duplicate
              </h3>
              <Badge
                variant="secondary"
                className="bg-failed-surface text-failed"
              >
                Will cancel
              </Badge>
            </div>
            <div
              className="grid gap-1.5 rounded border bg-background/70 p-2.5"
              data-testid="drift-local-subscription"
            >
              <div className="flex flex-wrap items-center justify-between gap-1.5">
                <span className="font-medium text-muted-foreground">
                  Local Subscription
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
                      <dt className="text-muted-foreground">Subscription</dt>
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
                      <dt className="text-muted-foreground">Amount</dt>
                      <dd className="font-medium" data-field="amount">
                        {lsAmountFormatted}
                      </dd>
                    </>
                  )}
                  {(facts.duplicate?.startedAt ?? ls.startedAt) && (
                    <>
                      <dt className="text-muted-foreground">Started</dt>
                      <dd>
                        {formatDay(
                          (facts.duplicate?.startedAt ?? ls.startedAt)!
                        )}
                      </dd>
                    </>
                  )}
                  {ls.endedAt && (
                    <>
                      <dt className="text-muted-foreground">Ended</dt>
                      <dd>{formatDate(ls.endedAt)}</dd>
                    </>
                  )}
                </dl>
              ) : (
                <p className="text-muted-foreground">
                  No local subscription linked.
                </p>
              )}
            </div>
            <DuplicateProviderScheduleBox
              schedule={dupProviderSchedule}
              fallbackCurrency={inferredCurrency}
              fallbackRail={facts.duplicate?.rail}
              fallbackRailSubscriptionId={facts.duplicate?.railSubscriptionId}
              testId="drift-provider-schedule"
            />
          </div>

          <div
            className="grid content-start gap-2.5 rounded-md border bg-muted/20 p-3"
            data-testid="drift-kept-subscription"
            data-field="kept"
          >
            <div className="flex flex-wrap items-center justify-between gap-2">
              <h3 className="text-xs font-semibold tracking-tight">Kept</h3>
              <div className="flex items-center gap-1.5">
                <Badge
                  variant="secondary"
                  className="bg-settled-surface text-settled"
                >
                  Keep
                </Badge>
                {facts.kept?.status === "ended" && (
                  <Badge
                    variant="secondary"
                    className="bg-held-surface text-held"
                  >
                    Will be revived
                  </Badge>
                )}
              </div>
            </div>
            <div className="grid gap-1.5 rounded border bg-background/70 p-2.5">
              <div className="flex flex-wrap items-center justify-between gap-1.5">
                <span className="font-medium text-muted-foreground">
                  Local Subscription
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
                      <dt className="text-muted-foreground">Subscription</dt>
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
                      <dt className="text-muted-foreground">Amount</dt>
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
                      <dt className="text-muted-foreground">Rail</dt>
                      <dd>{railLabel(facts.kept.rail)}</dd>
                    </>
                  )}
                  {facts.kept.startedAt && (
                    <>
                      <dt className="text-muted-foreground">Started</dt>
                      <dd>
                        {"since "}
                        {formatDay(facts.kept.startedAt)}
                      </dd>
                    </>
                  )}
                  {facts.kept.endedAt && (
                    <>
                      <dt className="text-muted-foreground">Ended</dt>
                      <dd>{formatDate(facts.kept.endedAt)}</dd>
                    </>
                  )}
                </dl>
              ) : (
                <p className="text-muted-foreground">
                  No local subscription linked.
                </p>
              )}
            </div>
            <DuplicateProviderScheduleBox
              schedule={keptProviderSchedule}
              fallbackCurrency={facts.kept?.currency ?? inferredCurrency}
              fallbackRail={facts.kept?.rail}
              fallbackRailSubscriptionId={facts.kept?.railSubscriptionId}
              testId="drift-provider-kept"
            />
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
                Provider Schedule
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
                No provider schedule snapshot recorded.
              </p>
            )}
          </div>

          <div
            className="grid content-start gap-2.5 rounded-md border bg-muted/20 p-3"
            data-testid="drift-local-subscription"
          >
            <div className="flex items-center justify-between gap-2">
              <h3 className="text-xs font-semibold tracking-tight">
                Local Subscription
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
                    <dt className="text-muted-foreground">Subscription</dt>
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
                {ls.dunningState && (
                  <>
                    <dt className="text-muted-foreground">Dunning state</dt>
                    <dd className="font-mono">{ls.dunningState}</dd>
                  </>
                )}
                {endReasonLabel && (
                  <>
                    <dt className="text-muted-foreground">End reason</dt>
                    <dd>{endReasonLabel}</dd>
                  </>
                )}
                {ls.endedAt && (
                  <>
                    <dt className="text-muted-foreground">Ended</dt>
                    <dd>{formatDate(ls.endedAt)}</dd>
                  </>
                )}
                {lsAmountFormatted && (
                  <>
                    <dt className="text-muted-foreground">Amount</dt>
                    <dd className="font-medium" data-field="amount">
                      {lsAmountFormatted}
                    </dd>
                  </>
                )}
                {lsCadence && (
                  <>
                    <dt className="text-muted-foreground">Cadence</dt>
                    <dd>{lsCadence}</dd>
                  </>
                )}
                {ls.currentPeriodEndsAt && (
                  <>
                    <dt className="text-muted-foreground">Period ends</dt>
                    <dd>{formatDate(ls.currentPeriodEndsAt)}</dd>
                  </>
                )}
              </dl>
            ) : (
              <p className="text-muted-foreground">
                No local subscription linked.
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
        <span className="font-semibold tracking-tight">Blast radius</span>
        <span className="text-muted-foreground">
          No charges billed ({zeroDisplay})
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
        <h3 className="text-xs font-semibold tracking-tight">Blast radius</h3>
        {latestPaymentId && charges.length === 0 && (
          <div className="flex items-center gap-1.5">
            <span className="text-muted-foreground">Latest payment:</span>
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
            <span className="text-muted-foreground">Months billed</span>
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
            <span className="text-muted-foreground">Total billed</span>
            <span
              className="font-medium tabular-nums"
              data-testid="blast-total-billed"
            >
              {totalBilledDisplay}
            </span>
          </div>
        )}
        <div className="grid gap-0.5">
          <span className="text-muted-foreground">Refund action issues</span>
          <span
            className="font-medium tabular-nums"
            data-field="refundable_totals"
            data-testid="blast-refund-amount"
          >
            {refundDisplay}
          </span>
        </div>
        <div className="grid gap-0.5">
          <span className="text-muted-foreground">No-refund actions issue</span>
          <span
            className="font-medium text-muted-foreground tabular-nums"
            data-testid="blast-zero-refund"
          >
            {zeroDisplay} (no refund)
          </span>
        </div>
      </div>
      {charges.length > 0 && (
        <details
          className="rounded border bg-background/60 px-2.5 py-1.5"
          data-testid="blast-refundable-charges"
        >
          <summary className="cursor-pointer font-medium text-muted-foreground select-none hover:text-foreground">
            Refundable charges ({targetedCount} / {charges.length})
          </summary>
          <div className="mt-2 overflow-x-auto">
            <table className="w-full text-left text-xs">
              <thead>
                <tr className="border-b text-muted-foreground">
                  <th className="py-1 pr-3 font-medium">Date</th>
                  <th className="py-1 pr-3 font-medium">Payment</th>
                  <th className="py-1 pr-3 font-medium">Transaction</th>
                  <th className="py-1 pr-3 text-right font-medium">Charged</th>
                  <th className="py-1 pr-3 text-right font-medium">
                    Refundable
                  </th>
                  <th className="py-1 font-medium">Status</th>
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
                        {charge.refundable
                          ? "Included in refund"
                          : "Not refundable"}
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
