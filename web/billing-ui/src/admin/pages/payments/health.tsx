import { STAT_TILES_4 } from "#orba/lib/tile-grids"
import { useAdminServices } from "#orba/context"
// Payments → Health: decline and rebill-failure health from the metrics API.
// Every tile and cell opens the matching attempt or cycle list.
import { useMerchantConfig } from "#orba/lib/capabilities"
import * as React from "react"
import { HugeiconsIcon } from "@hugeicons/react"
import { InformationCircleIcon } from "@hugeicons/core-free-icons"
import { Link, useSearchParams } from "#orba/router"
import { useQuery } from "@tanstack/react-query"

import { Badge } from "#orba/components/ui/badge"
import { Button } from "#orba/components/ui/button"
import {
  Card,
  CardContent,
  CardHeader,
  CardTitle,
} from "#orba/components/ui/card"
import {
  Popover,
  PopoverContent,
  PopoverTrigger,
} from "#orba/components/ui/popover"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "#orba/components/ui/select"
import { Skeleton } from "#orba/components/ui/skeleton"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "#orba/components/ui/table"
import type {
  MetricsResult,
  PSPKnownThrough,
  QueryMetricsParams,
  WidgetViz,
} from "#orba/lib/api/metrics"

import { cn } from "#orba/lib/utils"
import { FreshnessNote } from "#orba/pages/dashboard/freshness-note"
import {
  formatMeasure,
  partialBoundKind,
  partialBoundLabel,
  partialBoundNote,
  partialExcludedPSPs,
  undatedPSPs,
  type PartialBoundKind,
} from "#orba/pages/dashboard/lib"
import {
  isDisputeStandingUnmonitored,
  ProgramsView,
  unmonitoredReason,
} from "#orba/pages/dashboard/programs"
import { WidgetVizView } from "#orba/pages/dashboard/widget-viz"

import {
  acquirerQueries,
  checkCodeMeaning,
  checkQueries,
  checkRows,
  checkoutFrictionQueries,
  checkoutOutcomeSummary,
  coverageQuery,
  coverageRows,
  declineCauseLabel,
  declineReasonLabel,
  DUNNING_TILES,
  FAILED_OUTCOMES,
  FIRST_FAILED,
  firstPaymentFailureRows,
  formatChange,
  gatewayCodeLabel,
  humanizeCode,
  isHourlyScope,
  isResultHeld,
  isSignificantChange,
  listURL,
  missedQuery,
  missedRows,
  NEW_CARD,
  OWNERS,
  RANGES,
  reasonGroups,
  reasonsQuery,
  RECOVERY_ATTEMPTS,
  RECOVERY_DAYS,
  recoveryChannelRows,
  recoveryCurves,
  recoveryQueries,
  riskQueries,
  tileAlertTone,
  TILES,
  tileValue,
  trendQueries,
  type CheckoutOutcomeTone,
  type RecoveryCurve,
  type Scope,
  type Tile,
} from "./health-model"

const pct = (v: number | null) => (v === null ? "—" : formatMeasure(v, "ratio"))
const ownerLabel = (owner: string) =>
  OWNERS.find((o) => o.value === owner)?.label ?? owner

export function PaymentHealthPage() {
  const { adminQueries } = useAdminServices()

  const [params, setParams] = useSearchParams()
  const config = useMerchantConfig()
  const psps = useQuery({ ...adminQueries.psps(), enabled: config }).data?.data
  const controls = useQuery({
    ...adminQueries.merchantControls(),
    enabled: config,
    meta: undefined,
  })
  const readOnly = controls.data?.writes === "readonly"
  const pspId = params.get("psp_id") ?? ""
  const psp = psps?.find((p) => p.id === pspId)
  const scope: Scope = {
    owner: params.get("owner") ?? "",
    psp: psp ? { id: psp.id } : undefined,
    last: params.get("last") ?? "30d",
  }
  const set = (key: string, value: string) => {
    const p = new URLSearchParams(params)
    if (value) p.set(key, value)
    else p.delete(key)
    setParams(p)
  }
  const pspKey = (id: string) => psps?.find((p) => p.id === id)?.key ?? id
  const freshness = React.useMemo<PSPKnownThrough[]>(
    () =>
      (psps ?? []).map((p) => ({
        psp_id: p.id,
        key: p.key,
        rail: p.rail,
        ...p.freshness,
      })),
    [psps]
  )
  const undatedKeys = React.useMemo(
    () =>
      freshness
        .filter((f) => f.has_data && !f.current && !f.known_through)
        .map((f) => f.key),
    [freshness]
  )
  const syncedPsps = React.useMemo(
    () =>
      (psps ?? [])
        .filter((p) => !p.archived && p.freshness.current && p.freshness.has_data)
        .map((p) => ({ id: p.id, key: p.key })),
    [psps]
  )
  const selectPsp = (id: string) => set("psp_id", id)
  const hourly = isHourlyScope(scope)
  const trends = trendQueries(scope)
  const trendSubtitle = hourly
    ? "Last 24 hours, hourly"
    : "Last 12 weeks, weekly"

  return (
    <div className="flex flex-col gap-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="flex flex-wrap items-center gap-3">
          <h1 className="text-2xl font-semibold tracking-tight">
            Payment health
          </h1>
          {freshness.length > 0 ? <FreshnessNote freshness={freshness} /> : null}
        </div>
        <div className="flex flex-wrap items-center gap-3">
          <Picker
            label="Owner"
            value={scope.owner}
            options={OWNERS.map((o) => ({ value: o.value, label: o.label }))}
            onChange={(v) => set("owner", v)}
          />
          <Picker
            label="PSP"
            value={pspId}
            options={[
              { value: "", label: "All PSPs" },
              ...(psps ?? []).map((p) => ({
                value: p.id,
                label: `${p.key} · ${p.rail}`,
              })),
            ]}
            onChange={(v) => set("psp_id", v)}
          />
          <Picker
            label="Range"
            value={scope.last}
            options={RANGES.map((r) => ({
              value: r.value,
              label: r.label,
            }))}
            onChange={(v) => set("last", v === "30d" ? "" : v)}
          />
        </div>
      </div>

      {!scope.psp && undatedKeys.length > 0 ? (
        <div
          role="status"
          data-testid="payment-health-held-banner"
          className="flex flex-wrap items-center justify-between gap-x-4 gap-y-2 rounded-lg border border-amber-500/40 bg-amber-500/5 px-3.5 py-2 text-xs text-muted-foreground"
        >
          <p className="leading-relaxed">
            {syncedPsps.length > 0 ? (
              <>
                <span className="font-medium text-foreground">
                  Showing synced PSPs only:
                </span>{" "}
                {undatedKeys.join(", ")}{" "}
                {undatedKeys.length === 1 ? "has" : "have"} no synced provider
                history yet and{" "}
                {undatedKeys.length === 1 ? "is" : "are"} excluded from combined
                figures (lower bounds on totals; partial rates). Filter to a
                synced PSP for single-provider figures.
              </>
            ) : (
              <>
                <span className="font-medium text-foreground">
                  Combined PSP figures held:
                </span>{" "}
                {undatedKeys.join(", ")}{" "}
                {undatedKeys.length === 1 ? "has" : "have"} no synced provider
                history yet, so combined totals are blanked instead of
                understated.
              </>
            )}
          </p>
          {syncedPsps.length > 0 ? (
            <div className="flex flex-wrap items-center gap-1.5">
              {syncedPsps.map((sp) => (
                <Button
                  key={sp.id}
                  size="sm"
                  variant="outline"
                  className="h-6 px-2 text-xs"
                  onClick={() => selectPsp(sp.id)}
                >
                  View {sp.key}
                </Button>
              ))}
            </div>
          ) : null}
        </div>
      ) : null}

      <Tiles scope={scope} />
      <DunningRecoveryKPIs scope={scope} readOnly={readOnly} />
      <div className="grid gap-4 @min-[48rem]/page:grid-cols-2">
        <Trend
          title={
            hourly
              ? "New-card authorization rate by hour"
              : "New-card authorization rate by week"
          }
          subtitle={trendSubtitle}
          query={trends.newCard}
        />
        <Trend
          title={
            hourly
              ? "First-try rebill approval by hour"
              : "First-try rebill approval by week"
          }
          subtitle={trendSubtitle}
          query={trends.rebill}
        />
      </div>
      <CheckoutFriction
        scope={scope}
        syncedPsps={syncedPsps}
        onSelectPsp={selectPsp}
      />
      <DisputeProgramsAndRisk scope={scope} />
      <AcquirerBreakdowns scope={scope} />
      <Reasons
        scope={scope}
        syncedPsps={syncedPsps}
        onSelectPsp={selectPsp}
      />
      <Checks
        scope={scope}
        syncedPsps={syncedPsps}
        onSelectPsp={selectPsp}
      />
      <Recovery
        scope={scope}
        readOnly={readOnly}
        syncedPsps={syncedPsps}
        onSelectPsp={selectPsp}
      />
      <MissedAndCoverage
        scope={scope}
        pspKey={pspKey}
        syncedPsps={syncedPsps}
        onSelectPsp={selectPsp}
      />
    </div>
  )
}

function Picker({
  label,
  value,
  options,
  onChange,
}: {
  label: string
  value: string
  options: { value: string; label: string }[]
  onChange: (value: string) => void
}) {
  // Base UI's select cannot hold "", so the empty option travels as "all".
  const items = options.map((o) => ({ ...o, value: o.value || "all" }))
  return (
    <Select
      items={items}
      value={value || "all"}
      onValueChange={(v) => onChange(!v || v === "all" ? "" : String(v))}
    >
      <SelectTrigger className="w-44" aria-label={label}>
        <SelectValue placeholder={label} />
      </SelectTrigger>
      <SelectContent>
        {items.map((o) => (
          <SelectItem key={o.value} value={o.value}>
            {o.label}
          </SelectItem>
        ))}
      </SelectContent>
    </Select>
  )
}

function PartialBadge({
  excluded,
  kind,
  unit,
}: {
  excluded: string[]
  kind: PartialBoundKind
  unit?: string
}) {
  if (excluded.length === 0) return null
  return (
    <span
      data-partial-bound={kind}
      title={partialBoundNote(excluded, kind, unit)}
      className="rounded border px-1.5 py-0.5 text-[0.6875rem] font-normal text-muted-foreground"
    >
      {partialBoundLabel(excluded, kind)}
    </span>
  )
}

function Panel({
  title,
  badge,
  subtitle,
  dataPanel,
  children,
  className,
}: {
  title: string
  badge?: React.ReactNode
  subtitle?: string
  dataPanel?: string
  children: React.ReactNode
  className?: string
}) {
  return (
    <Card className={className} data-panel={dataPanel}>
      <CardHeader className="gap-1">
        <CardTitle className="flex flex-wrap items-center gap-2 text-sm">
          <span>{title}</span>
          {badge}
        </CardTitle>
        {subtitle && (
          <p className="text-xs text-muted-foreground">{subtitle}</p>
        )}
      </CardHeader>
      <CardContent>{children}</CardContent>
    </Card>
  )
}

function Loading() {
  return <Skeleton className="h-24 w-full" />
}

function Empty({ label = "Nothing in this range." }: { label?: string }) {
  return <p className="text-sm text-muted-foreground">{label}</p>
}

interface SyncedPSP {
  id: string
  key: string
}

function HeldNotice({
  result,
  scope,
  syncedPsps,
  onSelectPsp,
}: {
  result?: MetricsResult
  scope: Scope
  syncedPsps: SyncedPSP[]
  onSelectPsp: (id: string) => void
}) {
  const undated = result ? undatedPSPs(result, scope.psp?.id) : []
  const who = undated.length > 0 ? undated.join(", ") : "a payment provider"
  return (
    <div
      data-freshness-held="true"
      className="flex flex-wrap items-center justify-between gap-2 text-sm text-muted-foreground"
    >
      <span>
        Held while {who} catches up
        {!scope.psp && syncedPsps.length > 0
          ? " — filter to a synced PSP to inspect live data."
          : "."}
      </span>
      {!scope.psp && syncedPsps.length > 0 ? (
        <div className="flex flex-wrap items-center gap-1.5">
          {syncedPsps.map((sp) => (
            <Button
              key={sp.id}
              size="sm"
              variant="outline"
              className="h-6 px-2 text-xs"
              onClick={() => onSelectPsp(sp.id)}
            >
              View {sp.key}
            </Button>
          ))}
        </div>
      ) : null}
    </div>
  )
}

function Tiles({ scope }: { scope: Scope }) {
  return (
    <div className={STAT_TILES_4}>
      {TILES.map((tile) => (
        <TileCard key={tile.id} tile={tile} scope={scope} />
      ))}
    </div>
  )
}

function InfoTip({ label, text }: { label: string; text: string }) {
  return (
    <Popover>
      <PopoverTrigger
        openOnHover
        delay={150}
        type="button"
        aria-label={`About ${label}`}
        onClick={(e) => {
          e.preventDefault()
          e.stopPropagation()
        }}
        className="ml-1 inline-flex size-4 shrink-0 items-center justify-center rounded-full align-text-bottom text-muted-foreground hover:text-foreground focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"
        data-health-info
      >
        <HugeiconsIcon icon={InformationCircleIcon} className="size-3.5" />
      </PopoverTrigger>
      <PopoverContent
        onClick={(e) => {
          e.preventDefault()
          e.stopPropagation()
        }}
        className="w-72 text-xs leading-relaxed font-normal tracking-normal normal-case"
      >
        <p>{text}</p>
      </PopoverContent>
    </Popover>
  )
}

function DunningRecoveryKPIs({
  scope,
  readOnly = false,
}: {
  scope: Scope
  readOnly?: boolean
}) {
  return (
    <section
      id="dunning-recovery"
      data-panel="dunning-recovery-kpis"
      className="flex flex-col gap-2"
    >
      <div className="flex flex-wrap items-center gap-2">
        <h2 className="text-xs font-medium tracking-wider text-muted-foreground uppercase">
          Dunning recovery ROI
        </h2>
        {readOnly ? (
          <Badge
            variant="outline"
            data-dunning-paused="true"
            className="border-amber-500/40 bg-amber-500/10 text-[11px] font-normal text-amber-700 dark:text-amber-400"
          >
            Dunning paused (read-only)
          </Badge>
        ) : null}
      </div>
      {readOnly ? (
        <p className="text-xs text-muted-foreground">
          Provider writes are in read-only mode, so OpenRails is not running
          automatic dunning retries.
        </p>
      ) : null}
      <div className="grid grid-cols-[minmax(0,1fr)] gap-3 @min-[31.5rem]/page:grid-cols-3">
        {DUNNING_TILES.map((tile) => (
          <TileCard key={tile.id} tile={tile} scope={scope} />
        ))}
      </div>
    </section>
  )
}

function TileCard({ tile, scope }: { tile: Tile; scope: Scope }) {
  const { adminQueries } = useAdminServices()
  const metrics = adminQueries.widgetMetrics

  const { data, isPending } = useQuery(metrics(tile.query(scope)))
  const isVamp = tile.measure === "vamp_ratio"
  const programs = useQuery({
    ...adminQueries.disputePrograms(),
    enabled: isVamp,
    meta: undefined,
  })
  const vampStandings = isVamp
    ? (programs.data?.data ?? []).filter(
        (s) =>
          s.program === "visa_vamp" &&
          (!scope.psp || s.psp_id === scope.psp.id)
      )
    : []
  const vampUnmonitoredList = vampStandings.filter(
    isDisputeStandingUnmonitored
  )
  const vampTripped = vampStandings.some((s) => s.level !== "none")
  const vampUnmonitored =
    isVamp &&
    !vampTripped &&
    vampStandings.length > 0 &&
    vampUnmonitoredList.length > 0
  const vampUnmonitoredHint = vampUnmonitored
    ? vampUnmonitoredList.length === vampStandings.length
      ? unmonitoredReason(vampUnmonitoredList[0])
      : "Dispute feed off on some PSPs"
    : undefined

  const value = tileValue(data, tile)
  const partialExcluded = partialExcludedPSPs(data, scope.psp?.id)
  const boundKind =
    !vampUnmonitored &&
    value &&
    value.value !== null &&
    partialExcluded.length > 0
      ? partialBoundKind(tile.measure, value.unit)
      : null
  const formattedValue = value
    ? formatMeasure(value.value, value.unit, value.currency)
    : "—"
  const numeric =
    value && value.value !== null ? Number(value.value) : Number.NaN
  const nonZeroAlert = tileAlertTone(tile, numeric)
  const canLink =
    Boolean(tile.list) &&
    !(tile.id === "missed" && (value?.value === null || Number(value?.value) === 0))
  const card = (
    <Card
      data-tile={tile.id}
      className={cn(
        "h-full gap-2",
        canLink && "transition-colors hover:bg-muted/40",
        nonZeroAlert === "error" && "border-failed/40 bg-failed-surface/30",
        nonZeroAlert === "warn" && "border-held/40 bg-held-surface/20",
        vampUnmonitored && "border-amber-500/40 bg-amber-500/5"
      )}
    >
      <CardHeader>
        <CardTitle className="text-xs font-medium tracking-wider text-muted-foreground uppercase">
          {tile.title}
          {tile.info ? <InfoTip label={tile.title} text={tile.info} /> : null}
        </CardTitle>
      </CardHeader>
      <CardContent className="flex flex-col gap-1">
        {isPending || !value ? (
          <Skeleton className="h-8 w-20" />
        ) : (
          <>
            <div className="flex flex-wrap items-center gap-2">
              <span
                className={cn(
                  "text-2xl font-semibold tabular-nums",
                  nonZeroAlert === "error" && "text-failed",
                  nonZeroAlert === "warn" && "text-held"
                )}
              >
                {vampUnmonitored
                  ? "—"
                  : boundKind === "lower_bound"
                    ? `≥ ${formattedValue}`
                    : formattedValue}
              </span>
              {vampUnmonitored ? (
                <Badge
                  variant="outline"
                  data-dispute-unmonitored="true"
                  className="border-amber-500/40 bg-amber-500/10 text-[11px] text-amber-700 dark:text-amber-400"
                >
                  Unmonitored
                </Badge>
              ) : null}
            </div>
            {boundKind ? (
              <span
                className="truncate text-[0.6875rem] text-muted-foreground"
                data-partial-bound={boundKind}
                title={partialBoundNote(partialExcluded, boundKind, value.unit)}
              >
                {partialBoundLabel(partialExcluded, boundKind)}
              </span>
            ) : null}
            {value.extraCurrencies && value.extraCurrencies.length > 0 && (
              <span className="text-xs text-muted-foreground tabular-nums">
                {value.extraCurrencies
                  .map(
                    (c) => `+ ${formatMeasure(c.value, "money", c.currency)}`
                  )
                  .join(" · ")}
              </span>
            )}
            {vampUnmonitored ? (
              <span className="text-xs text-muted-foreground">
                {vampUnmonitoredHint}
              </span>
            ) : (
              <span
                className={cn(
                  "text-xs",
                  !isSignificantChange(value)
                    ? "text-muted-foreground"
                    : value.worse
                      ? "text-failed"
                      : "text-settled"
                )}
              >
                {formatChange(value)}
              </span>
            )}
            {tile.note && (
              <span className="text-[11px] text-muted-foreground">
                {tile.note}
              </span>
            )}
          </>
        )}
      </CardContent>
    </Card>
  )
  if (!canLink || !tile.list) return card
  return (
    <Link
      to={listURL(tile.list, tile.listFilters ?? {}, scope, data?.range)}
      className="rounded-xl focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"
    >
      {card}
    </Link>
  )
}

function VizPanel({
  title,
  info,
  viz,
  query,
  dataPanel,
  heightClass = "h-56",
}: {
  title: string
  info?: string
  viz: WidgetViz
  query: QueryMetricsParams
  dataPanel?: string
  heightClass?: string
}) {
  const metrics = useAdminServices().adminQueries.widgetMetrics
  const { data, isPending } = useQuery(metrics(query))
  return (
    <Card data-panel={dataPanel}>
      <CardHeader>
        <CardTitle className="text-sm">
          {title}
          {info ? <InfoTip label={title} text={info} /> : null}
        </CardTitle>
      </CardHeader>
      <CardContent>
        <div className={heightClass}>
          {isPending || !data ? (
            <Loading />
          ) : (
            <WidgetVizView viz={viz} result={data} query={query} />
          )}
        </div>
      </CardContent>
    </Card>
  )
}

function DisputeProgramsAndRisk({ scope }: { scope: Scope }) {
  const queries = riskQueries(scope)
  return (
    <div className="flex flex-col gap-4">
      <Panel title="Dispute programs by PSP and network">
        <ProgramsView pspId={scope.psp?.id} />
      </Panel>
      <div className="grid gap-4 @min-[64rem]/page:grid-cols-3">
        <VizPanel
          title="Card testers"
          viz="bar"
          query={queries.cardTesters}
          dataPanel="card-testers"
        />
        <VizPanel
          title="Fraud warnings"
          viz="bar"
          query={queries.fraudWarnings}
          dataPanel="fraud-warnings"
        />
        <VizPanel
          title="Disputes by reason"
          viz="table"
          query={queries.disputesByReason}
          dataPanel="disputes-by-reason"
        />
      </div>
    </div>
  )
}

const BANK_DECLINES_INFO =
  "Authorization rate is approved charges over issuer-answered charges. Declines by the card's bank combines Issuer declines (e.g. Do not honor, Insufficient funds) and Fraud declines as a share of issuer-answered charges."

function AcquirerBreakdowns({ scope }: { scope: Scope }) {
  const queries = acquirerQueries(scope)
  return (
    <div className="flex flex-col gap-4">
      <VizPanel
        title="Authorization by PSP"
        info={BANK_DECLINES_INFO}
        viz="table"
        query={queries.byPsp}
        dataPanel="authorization-by-psp"
        heightClass="max-h-72 overflow-y-auto"
      />
      <div className="grid gap-4 @min-[48rem]/page:grid-cols-2">
        <VizPanel
          title="Authorization by brand"
          info={BANK_DECLINES_INFO}
          viz="table"
          query={queries.byBrand}
          dataPanel="authorization-by-brand"
          heightClass="max-h-72 overflow-y-auto"
        />
        <VizPanel
          title="Authorization by BIN"
          info={BANK_DECLINES_INFO}
          viz="table"
          query={queries.byBin}
          dataPanel="authorization-by-bin"
          heightClass="max-h-72 overflow-y-auto"
        />
      </div>
    </div>
  )
}

function Trend({
  title,
  subtitle,
  query,
}: {
  title: string
  subtitle?: string
  query: ReturnType<typeof trendQueries>["newCard"]
}) {
  const metrics = useAdminServices().adminQueries.widgetMetrics

  const { data, isPending } = useQuery(metrics(query))
  return (
    <Panel title={title} subtitle={subtitle}>
      <div className="h-56">
        {isPending || !data ? (
          <Loading />
        ) : (
          <WidgetVizView viz="line" result={data} query={query} />
        )}
      </div>
    </Panel>
  )
}

const OUTCOME_TONE_CLASS: Record<CheckoutOutcomeTone, string> = {
  settled: "text-settled",
  held: "text-held",
  failed: "text-failed",
  muted: "text-muted-foreground",
}

function CheckoutFriction({
  scope,
  syncedPsps,
  onSelectPsp,
}: {
  scope: Scope
  syncedPsps: SyncedPSP[]
  onSelectPsp: (id: string) => void
}) {
  const metrics = useAdminServices().adminQueries.widgetMetrics

  const queries = checkoutFrictionQueries(scope)
  const outcomes = useQuery(metrics(queries.outcomes))
  const failures = useQuery(metrics(queries.failuresByCause))

  const pspId = scope.psp?.id
  const summary = checkoutOutcomeSummary(outcomes.data, pspId)
  const failureRows = firstPaymentFailureRows(failures.data)
  const failuresHeld = isResultHeld(
    failures.data,
    "failed_first_payments",
    pspId
  )
  const partialExcluded =
    partialExcludedPSPs(outcomes.data, pspId).length > 0
      ? partialExcludedPSPs(outcomes.data, pspId)
      : partialExcludedPSPs(failures.data, pspId)
  const failureScope: Scope = { ...scope, owner: "" }

  return (
    <Panel
      title="Checkout friction (first purchases, excluding card testers)"
      badge={
        !summary.held &&
        !failuresHeld &&
        partialExcluded.length > 0 &&
        ((summary.total ?? 0) > 0 || failureRows.length > 0) ? (
          <PartialBadge excluded={partialExcluded} kind="lower_bound" />
        ) : null
      }
      subtitle="Real buyer checkout outcomes and first-purchase failures, excluding renewals and suspected card testing."
      dataPanel="checkout-friction"
    >
      <div className="grid gap-6 @min-[48rem]/page:grid-cols-2">
        <div className="flex flex-col gap-3">
          <div className="flex items-baseline justify-between gap-2">
            <h3 className="text-xs font-medium tracking-wider text-muted-foreground uppercase">
              Buyer outcomes
            </h3>
            {!outcomes.isPending && summary.total !== null && summary.total > 0 && (
              <span className="text-xs text-muted-foreground tabular-nums">
                {summary.total.toLocaleString()} buyers
              </span>
            )}
          </div>
          {outcomes.isPending ? (
            <Loading />
          ) : summary.held ? (
            <HeldNotice
              result={outcomes.data}
              scope={scope}
              syncedPsps={syncedPsps}
              onSelectPsp={onSelectPsp}
            />
          ) : (summary.total ?? 0) === 0 ? (
            <Empty label="No first-purchase attempts in this range." />
          ) : (
            <div className="grid grid-cols-2 gap-3">
              {summary.rows.map((row) => (
                <div
                  key={row.key}
                  className="flex flex-col gap-0.5 rounded-lg border bg-muted/20 px-3 py-2.5"
                >
                  <span className="text-xs text-muted-foreground">
                    {row.label}
                  </span>
                  <div className="flex items-baseline justify-between gap-2">
                    <span
                      className={cn(
                        "text-xl font-semibold tabular-nums",
                        row.count > 0
                          ? OUTCOME_TONE_CLASS[row.tone]
                          : "text-muted-foreground"
                      )}
                    >
                      {row.count.toLocaleString()}
                    </span>
                    <span className="text-xs text-muted-foreground tabular-nums">
                      {pct(row.share)}
                    </span>
                  </div>
                </div>
              ))}
            </div>
          )}
        </div>

        <div className="flex flex-col gap-3">
          <h3 className="text-xs font-medium tracking-wider text-muted-foreground uppercase">
            Failed first payments by cause
          </h3>
          {failures.isPending ? (
            <Loading />
          ) : failuresHeld ? (
            <HeldNotice
              result={failures.data}
              scope={scope}
              syncedPsps={syncedPsps}
              onSelectPsp={onSelectPsp}
            />
          ) : failureRows.length === 0 ? (
            <Empty label="No failed first payments in this range." />
          ) : (
            <Table>
              <TableHeader>
                <TableRow className="hover:bg-transparent">
                  <TableHead>Cause</TableHead>
                  <TableHead className="text-right">Failures</TableHead>
                  <TableHead className="text-right">Share</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {failureRows.map((row) => (
                  <TableRow key={row.cause}>
                    <TableCell
                      className={cn(
                        "font-medium",
                        row.cause === "processing" && "text-failed",
                        row.cause === "merchant" && "text-held"
                      )}
                    >
                      <Link
                        className="hover:underline"
                        to={listURL(
                          "attempts",
                          {
                            kind: ["initial"],
                            outcome: FAILED_OUTCOMES,
                            decline_cause: [row.cause],
                          },
                          failureScope,
                          failures.data?.range
                        )}
                      >
                        {row.label}
                      </Link>
                    </TableCell>
                    <TableCell className="text-right tabular-nums">
                      {row.count.toLocaleString()}
                    </TableCell>
                    <TableCell className="text-right tabular-nums">
                      {pct(row.share)}
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          )}
        </div>
      </div>
    </Panel>
  )
}

function Reasons({
  scope,
  syncedPsps,
  onSelectPsp,
}: {
  scope: Scope
  syncedPsps: SyncedPSP[]
  onSelectPsp: (id: string) => void
}) {
  const metrics = useAdminServices().adminQueries.widgetMetrics

  const { data, isPending } = useQuery(metrics(reasonsQuery(scope)))
  const groups = reasonGroups(data)
  const held = isResultHeld(data, undefined, scope.psp?.id)
  const partialExcluded = partialExcludedPSPs(data, scope.psp?.id)
  const link = (filters: Record<string, string[]>) =>
    listURL("attempts", filters, scope, data?.range)
  return (
    <Panel
      title="Decline reasons"
      badge={
        !held && groups.length > 0 ? (
          <PartialBadge excluded={partialExcluded} kind="lower_bound" />
        ) : null
      }
    >
      {isPending ? (
        <Loading />
      ) : held ? (
        <HeldNotice
          result={data}
          scope={scope}
          syncedPsps={syncedPsps}
          onSelectPsp={onSelectPsp}
        />
      ) : groups.length === 0 ? (
        <Empty label="No declines in this range." />
      ) : (
        <Table>
          <TableHeader>
            <TableRow className="hover:bg-transparent">
              <TableHead>Category / reason</TableHead>
              <TableHead>Code</TableHead>
              <TableHead className="text-right">Declines</TableHead>
              <TableHead className="text-right">Share</TableHead>
              <TableHead className="text-right">Previous period</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {groups.map((g) => (
              <React.Fragment key={g.cause}>
                <TableRow className="bg-muted/30">
                  <TableCell colSpan={2} className="font-medium">
                    <Link
                      className="hover:underline"
                      to={link({ decline_cause: [g.cause] })}
                    >
                      {declineCauseLabel(g.cause)}
                    </Link>
                  </TableCell>
                  <TableCell className="text-right tabular-nums">
                    {g.count.toLocaleString()}
                  </TableCell>
                  <TableCell className="text-right tabular-nums">
                    {pct(g.share)}
                  </TableCell>
                  <TableCell />
                </TableRow>
                {g.rows.map((r) => {
                  const codeMeaning = gatewayCodeLabel(r.code)
                  const reasonDisplay = declineReasonLabel(r.reason, r.code)
                  const delta =
                    r.previous !== null ? r.count - r.previous : null
                  return (
                    <TableRow key={`${r.reason}|${r.code}`}>
                      <TableCell className="pl-6">
                        <Link
                          className="hover:underline"
                          title={reasonDisplay.title}
                          to={link({
                            decline_cause: [r.cause],
                            reason: r.reason ? [r.reason] : [],
                          })}
                        >
                          {reasonDisplay.label}
                        </Link>
                      </TableCell>
                      <TableCell>
                        {r.code ? (
                          <Link
                            className="inline-flex items-baseline gap-1.5 hover:underline"
                            to={link({
                              decline_cause: [r.cause],
                              reason: r.reason ? [r.reason] : [],
                              response_code: [r.code],
                            })}
                          >
                            <span className="font-mono text-xs">{r.code}</span>
                            {codeMeaning ? (
                              <span className="text-xs text-muted-foreground">
                                {codeMeaning}
                              </span>
                            ) : null}
                          </Link>
                        ) : (
                          "—"
                        )}
                      </TableCell>
                      <TableCell className="text-right tabular-nums">
                        {r.count.toLocaleString()}
                      </TableCell>
                      <TableCell className="text-right tabular-nums">
                        {pct(r.share)}
                      </TableCell>
                      <TableCell className="text-right text-muted-foreground tabular-nums">
                        {r.previous === null ? (
                          "—"
                        ) : (
                          <span className="inline-flex items-baseline justify-end gap-1.5">
                            <span>{r.previous.toLocaleString()}</span>
                            {delta !== null && delta !== 0 ? (
                              <span
                                className={cn(
                                  "text-[11px]",
                                  delta > 0 ? "text-failed" : "text-settled"
                                )}
                                title={`${delta > 0 ? "Up" : "Down"} ${Math.abs(delta).toLocaleString()} vs previous period`}
                              >
                                {delta > 0
                                  ? `↑ +${delta.toLocaleString()}`
                                  : `↓ −${Math.abs(delta).toLocaleString()}`}
                              </span>
                            ) : null}
                          </span>
                        )}
                      </TableCell>
                    </TableRow>
                  )
                })}
              </React.Fragment>
            ))}
          </TableBody>
        </Table>
      )}
    </Panel>
  )
}

function Checks({
  scope,
  syncedPsps,
  onSelectPsp,
}: {
  scope: Scope
  syncedPsps: SyncedPSP[]
  onSelectPsp: (id: string) => void
}) {
  const queries = checkQueries(scope)
  return (
    <div className="grid gap-4 @min-[48rem]/page:grid-cols-2">
      <CheckTable
        title="New cards by AVS result"
        dimension="avs_result"
        query={queries.avs}
        scope={scope}
        syncedPsps={syncedPsps}
        onSelectPsp={onSelectPsp}
      />
      <CheckTable
        title="New cards by CVV result"
        dimension="cvv_result"
        query={queries.cvv}
        scope={scope}
        syncedPsps={syncedPsps}
        onSelectPsp={onSelectPsp}
      />
    </div>
  )
}

function CheckTable({
  title,
  dimension,
  query,
  scope,
  syncedPsps,
  onSelectPsp,
}: {
  title: string
  dimension: "avs_result" | "cvv_result"
  query: ReturnType<typeof checkQueries>["avs"]
  scope: Scope
  syncedPsps: SyncedPSP[]
  onSelectPsp: (id: string) => void
}) {
  const metrics = useAdminServices().adminQueries.widgetMetrics

  const { data, isPending } = useQuery(metrics(query))
  const rows = checkRows(data)
  const held = isResultHeld(data, "attempts", scope.psp?.id)
  const partialExcluded = partialExcludedPSPs(data, scope.psp?.id)
  return (
    <Panel
      title={title}
      badge={
        !held && rows.length > 0 ? (
          <PartialBadge excluded={partialExcluded} kind="lower_bound" />
        ) : null
      }
    >
      {isPending ? (
        <Loading />
      ) : held ? (
        <HeldNotice
          result={data}
          scope={scope}
          syncedPsps={syncedPsps}
          onSelectPsp={onSelectPsp}
        />
      ) : rows.length === 0 ? (
        <Empty />
      ) : (
        <Table>
          <TableHeader>
            <TableRow className="hover:bg-transparent">
              <TableHead>Result</TableHead>
              <TableHead className="text-right">Attempts</TableHead>
              <TableHead className="text-right">Declined</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {rows.map((r) => {
              const meaning = r.result
                ? checkCodeMeaning(dimension, r.result)
                : null
              return (
                <TableRow key={r.result}>
                  <TableCell
                    title={
                      meaning
                        ? `${r.result}: ${meaning}`
                        : r.result || undefined
                    }
                  >
                    {r.result ? (
                      meaning ? (
                        <span className="inline-flex items-baseline gap-2">
                          <span className="font-mono text-xs font-medium">
                            {r.result}
                          </span>
                          <span className="text-xs text-muted-foreground">
                            {meaning}
                          </span>
                        </span>
                      ) : (
                        <span
                          className={cn(
                            /^[A-Z0-9]{1,3}$/.test(r.result)
                              ? "font-mono text-xs"
                              : "text-sm"
                          )}
                        >
                          {humanizeCode(r.result)}
                        </span>
                      )
                    ) : (
                      "Not reported"
                    )}
                  </TableCell>
                  <TableCell className="text-right tabular-nums">
                    <Link
                      className="hover:underline"
                      to={listURL(
                        "attempts",
                        { ...NEW_CARD, [dimension]: r.result ? [r.result] : [] },
                        scope,
                        data?.range
                      )}
                    >
                      {r.attempts.toLocaleString()}
                    </Link>
                  </TableCell>
                  <TableCell className="text-right tabular-nums">
                    <Link
                      className="hover:underline"
                      to={listURL(
                        "attempts",
                        {
                          ...NEW_CARD,
                          [dimension]: r.result ? [r.result] : [],
                          outcome: FAILED_OUTCOMES,
                        },
                        scope,
                        data?.range
                      )}
                    >
                      {pct(r.failureRate)}
                    </Link>
                  </TableCell>
                </TableRow>
              )
            })}
          </TableBody>
        </Table>
      )}
    </Panel>
  )
}

function Recovery({
  scope,
  readOnly = false,
  syncedPsps,
  onSelectPsp,
}: {
  scope: Scope
  readOnly?: boolean
  syncedPsps: SyncedPSP[]
  onSelectPsp: (id: string) => void
}) {
  const metrics = useAdminServices().adminQueries.widgetMetrics

  const q = recoveryQueries(scope)
  const rate = useQuery({ ...metrics(q.rate), enabled: !readOnly })
  const byAttempt = useQuery({ ...metrics(q.byAttempt), enabled: !readOnly })
  const byDays = useQuery({ ...metrics(q.byDays), enabled: !readOnly })
  const byChannel = useQuery({ ...metrics(q.byChannel), enabled: !readOnly })

  if (readOnly) {
    return (
      <Card
        data-panel="dunning-recovery-paused"
        className="border-dashed bg-muted/30"
      >
        <CardContent className="flex flex-wrap items-center justify-between gap-3 py-4 text-sm text-muted-foreground">
          <p>
            Dunning recovery charts will populate once provider writes are
            enabled and automatic retries run.
          </p>
          <Link
            to="/subscriptions/dunning"
            className="font-medium text-foreground underline underline-offset-2 hover:text-primary"
          >
            Subscriptions › Dunning
          </Link>
        </CardContent>
      </Card>
    )
  }

  const channelRows = recoveryChannelRows(byChannel.data)
  const loading = rate.isPending || byAttempt.isPending || byDays.isPending
  const pspId = scope.psp?.id
  const curvesHeld =
    isResultHeld(rate.data, undefined, pspId) ||
    isResultHeld(byAttempt.data, undefined, pspId) ||
    isResultHeld(byDays.data, undefined, pspId)
  const channelHeld = isResultHeld(byChannel.data, undefined, pspId)
  const partialCurves = partialExcludedPSPs(rate.data ?? byAttempt.data, pspId)
  const partialChannel = partialExcludedPSPs(byChannel.data, pspId)
  return (
    <div className="flex flex-col gap-4">
      <div className="grid gap-4 @min-[48rem]/page:grid-cols-2">
        <Panel
          title="Dunning recovery by retry (share of failed cycles)"
          badge={
            !curvesHeld && (rate.data?.rows.length ?? 0) > 0 ? (
              <PartialBadge
                excluded={partialCurves}
                kind="partial"
                unit="ratio"
              />
            ) : null
          }
        >
          {loading ? (
            <Loading />
          ) : curvesHeld ? (
            <HeldNotice
              result={rate.data ?? byAttempt.data}
              scope={scope}
              syncedPsps={syncedPsps}
              onSelectPsp={onSelectPsp}
            />
          ) : (
            <CurveTable
              curves={recoveryCurves(
                rate.data,
                byAttempt.data,
                "recovery_attempt"
              )}
              steps={RECOVERY_ATTEMPTS.map((s) => `#${s}`)}
              scope={scope}
              range={rate.data?.range}
            />
          )}
        </Panel>
        <Panel
          title="Dunning recovery by days since the first failure"
          badge={
            !curvesHeld && (rate.data?.rows.length ?? 0) > 0 ? (
              <PartialBadge
                excluded={partialCurves}
                kind="partial"
                unit="ratio"
              />
            ) : null
          }
        >
          {loading ? (
            <Loading />
          ) : curvesHeld ? (
            <HeldNotice
              result={rate.data ?? byDays.data}
              scope={scope}
              syncedPsps={syncedPsps}
              onSelectPsp={onSelectPsp}
            />
          ) : (
            <CurveTable
              curves={recoveryCurves(rate.data, byDays.data, "days_to_recover")}
              steps={RECOVERY_DAYS.map((d) => `≤ ${d}d`)}
              scope={scope}
              range={rate.data?.range}
            />
          )}
        </Panel>
      </div>
      <Panel
        title="Recovery by channel"
        badge={
          !channelHeld && channelRows.length > 0 ? (
            <PartialBadge excluded={partialChannel} kind="lower_bound" />
          ) : null
        }
        subtitle="Recovered subscriptions and revenue saved, split by how payment was collected."
        dataPanel="dunning-recovery-by-channel"
      >
        {byChannel.isPending ? (
          <Loading />
        ) : channelHeld ? (
          <HeldNotice
            result={byChannel.data}
            scope={scope}
            syncedPsps={syncedPsps}
            onSelectPsp={onSelectPsp}
          />
        ) : channelRows.length === 0 ? (
          <Empty label="No recovered renewals in this range." />
        ) : (
          <Table>
            <TableHeader>
              <TableRow className="hover:bg-transparent">
                <TableHead>Channel</TableHead>
                <TableHead className="text-right">Subscriptions</TableHead>
                <TableHead className="text-right">Revenue saved</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {channelRows.map((r) => (
                <TableRow key={`${r.channel}|${r.currency}`}>
                  <TableCell className="font-medium">
                    {r.label}
                    {r.currency ? (
                      <span className="ml-1.5 text-xs text-muted-foreground">
                        {r.currency}
                      </span>
                    ) : null}
                  </TableCell>
                  <TableCell className="text-right tabular-nums">
                    {r.subscriptions.toLocaleString()}
                  </TableCell>
                  <TableCell className="text-right tabular-nums">
                    {formatMeasure(r.revenue, "money", r.currency || undefined)}
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        )}
      </Panel>
    </div>
  )
}

function CurveTable({
  curves,
  steps,
  scope,
  range,
}: {
  curves: RecoveryCurve[]
  steps: string[]
  scope: Scope
  range?: MetricsResult["range"]
}) {
  if (curves.length === 0) return <Empty label="No recovered cycles." />
  return (
    <Table>
      <TableHeader>
        <TableRow className="hover:bg-transparent">
          <TableHead>Owner</TableHead>
          {steps.map((s) => (
            <TableHead key={s} className="text-right">
              {s}
            </TableHead>
          ))}
        </TableRow>
      </TableHeader>
      <TableBody>
        {curves.map((c) => (
          <TableRow key={c.owner}>
            <TableCell>
              <Link
                className="hover:underline"
                to={listURL(
                  "cycles",
                  {
                    owner: [c.owner],
                    first_outcome: FIRST_FAILED,
                    outcome: ["collected"],
                  },
                  scope,
                  range
                )}
              >
                {ownerLabel(c.owner)}
              </Link>
            </TableCell>
            {c.points.map((p, i) => (
              <TableCell key={steps[i]} className="text-right tabular-nums">
                {pct(p)}
              </TableCell>
            ))}
          </TableRow>
        ))}
      </TableBody>
    </Table>
  )
}

function MissedAndCoverage({
  scope,
  pspKey,
  syncedPsps,
  onSelectPsp,
}: {
  scope: Scope
  pspKey: (id: string) => string
  syncedPsps: SyncedPSP[]
  onSelectPsp: (id: string) => void
}) {
  const metrics = useAdminServices().adminQueries.widgetMetrics
  const { data, isPending } = useQuery(metrics(missedQuery(scope)))
  const rows = missedRows(data)
  const held = isResultHeld(data, undefined, scope.psp?.id)
  const showMissed = isPending || held || rows.length > 0

  if (!showMissed) {
    return (
      <Coverage
        scope={scope}
        pspKey={pspKey}
        syncedPsps={syncedPsps}
        onSelectPsp={onSelectPsp}
      />
    )
  }
  return (
    <div className="grid gap-4 @min-[48rem]/page:grid-cols-2">
      <Missed
        data={data}
        isPending={isPending}
        rows={rows}
        held={held}
        scope={scope}
        pspKey={pspKey}
        syncedPsps={syncedPsps}
        onSelectPsp={onSelectPsp}
      />
      <Coverage
        scope={scope}
        pspKey={pspKey}
        syncedPsps={syncedPsps}
        onSelectPsp={onSelectPsp}
      />
    </div>
  )
}

function Missed({
  data,
  isPending,
  rows,
  held,
  scope,
  pspKey,
  syncedPsps,
  onSelectPsp,
}: {
  data?: MetricsResult
  isPending: boolean
  rows: ReturnType<typeof missedRows>
  held: boolean
  scope: Scope
  pspKey: (id: string) => string
  syncedPsps: SyncedPSP[]
  onSelectPsp: (id: string) => void
}) {
  const partialExcluded = partialExcludedPSPs(data, scope.psp?.id)
  return (
    <Panel
      title="Missed rebills"
      badge={
        !held && rows.length > 0 ? (
          <PartialBadge excluded={partialExcluded} kind="lower_bound" />
        ) : null
      }
    >
      {isPending ? (
        <Loading />
      ) : held ? (
        <HeldNotice
          result={data}
          scope={scope}
          syncedPsps={syncedPsps}
          onSelectPsp={onSelectPsp}
        />
      ) : rows.length === 0 ? (
        <Empty label="No missed rebills in this range." />
      ) : (
        <Table>
          <TableHeader>
            <TableRow className="hover:bg-transparent">
              <TableHead>Reason</TableHead>
              <TableHead>PSP</TableHead>
              <TableHead className="text-right">Cycles</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {rows.map((r) => (
              <TableRow key={`${r.reason}|${r.psp}`}>
                <TableCell title={r.reason}>{humanizeCode(r.reason)}</TableCell>
                <TableCell className="text-xs">{pspKey(r.psp)}</TableCell>
                <TableCell className="text-right tabular-nums">
                  <Link
                    className="hover:underline"
                    to={listURL(
                      "cycles",
                      { first_outcome: ["missed"], miss_reason: [r.reason] },
                      scope,
                      data?.range,
                      r.psp || undefined
                    )}
                  >
                    {r.count.toLocaleString()}
                  </Link>
                </TableCell>
              </TableRow>
            ))}
          </TableBody>
        </Table>
      )}
    </Panel>
  )
}

function Coverage({
  scope,
  pspKey,
  syncedPsps,
  onSelectPsp,
}: {
  scope: Scope
  pspKey: (id: string) => string
  syncedPsps: SyncedPSP[]
  onSelectPsp: (id: string) => void
}) {
  const metrics = useAdminServices().adminQueries.widgetMetrics

  const { data, isPending } = useQuery(metrics(coverageQuery(scope)))
  const rows = coverageRows(data)
  const held = isResultHeld(data, undefined, scope.psp?.id)
  const partialExcluded = partialExcludedPSPs(data, scope.psp?.id)
  const link = (psp: string, via: string) =>
    listURL(
      "attempts",
      { source: ["provider_schedule"], observed_via: [via] },
      scope,
      data?.range,
      psp || undefined
    )
  return (
    <Panel
      title="Provider charges seen by webhook"
      badge={
        !held && rows.length > 0 ? (
          <PartialBadge excluded={partialExcluded} kind="lower_bound" />
        ) : null
      }
    >
      {isPending ? (
        <Loading />
      ) : held ? (
        <HeldNotice
          result={data}
          scope={scope}
          syncedPsps={syncedPsps}
          onSelectPsp={onSelectPsp}
        />
      ) : rows.length === 0 ? (
        <Empty label="No provider-scheduled charges in this range." />
      ) : (
        <Table>
          <TableHeader>
            <TableRow className="hover:bg-transparent">
              <TableHead>PSP</TableHead>
              <TableHead className="text-right">Webhook</TableHead>
              <TableHead className="text-right">Pull</TableHead>
              <TableHead className="text-right">Coverage</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {rows.map((r) => (
              <TableRow key={r.psp}>
                <TableCell className="text-xs">{pspKey(r.psp)}</TableCell>
                <TableCell className="text-right tabular-nums">
                  <Link className="hover:underline" to={link(r.psp, "webhook")}>
                    {r.webhook.toLocaleString()}
                  </Link>
                </TableCell>
                <TableCell className="text-right tabular-nums">
                  <Link className="hover:underline" to={link(r.psp, "pull")}>
                    {r.pull.toLocaleString()}
                  </Link>
                </TableCell>
                <TableCell className="text-right tabular-nums">
                  {pct(r.coverage)}
                </TableCell>
              </TableRow>
            ))}
          </TableBody>
        </Table>
      )}
    </Panel>
  )
}
