import { AdminMessage, useAdminUI } from "#orba/ui-context"
import { useAdminContext, useAdminServices } from "#orba/context"
import * as React from "react"
import { useQuery } from "@tanstack/react-query"
import { Link, useSearchParams } from "#orba/router"

import { CursorPager } from "#orba/components/cursor-pager"
import { StatusBadge } from "#orba/components/status-badge"
import { Badge } from "#orba/components/ui/badge"
import { Button } from "#orba/components/ui/button"
import { Skeleton } from "#orba/components/ui/skeleton"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "#orba/components/ui/table"
import {
  useMerchantConfig,
  useMerchantConfigUpdates,
  useMetrics,
} from "#orba/lib/capabilities"
import { useUrlCursor } from "#orba/lib/cursor-pages"
import { errorText } from "#orba/lib/error-text"
import {
  addDecimals,
  formatDate,
  formatSummaryAmount,
  isZeroDecimal,
  timeAgo,
} from "#orba/lib/format"
import {
  environmentLabel,
  isReadOnlyPSP,
  pspAccount,
  pspMissingReason,
  railName,
  toneClass,
  vaultStatsAccountLabel,
  vaultStatsKindLabel,
  type Tone,
} from "#orba/lib/psp-words"
import type { MetricsResult, QueryMetricsParams } from "#orba/lib/api/metrics"
import type {
  CardVaultStats,
  Connection,
  PSP,
  PSPImport,
  ProviderRead,
} from "#orck/wire"
import { BookImportDialog } from "#orba/pages/imports/book-import"
import { recordCount } from "#orba/pages/imports/progress"
import {
  ProgressText,
  RECORD_STATES,
  ReadNowDialog,
  pspKey,
  recordStates,
  usePSPs,
} from "#orba/pages/imports/shared"

export const PSP_CHARGES_30D_QUERY: QueryMetricsParams = {
  measures: ["payments"],
  by: ["psp"],
  range: { last: "30d" },
  filters: { payment_kind: ["sale"] },
}

export const PSP_VOLUME_30D_QUERY: QueryMetricsParams = {
  measures: ["cash"],
  by: ["psp", "currency"],
  range: { last: "30d" },
  filters: { cash_kind: ["payment"] },
}

function parseChargesByPSP(result?: MetricsResult): Map<string, number> {
  const out = new Map<string, number>()
  if (!result) return out
  const pspCol = result.columns.findIndex((c) => c.name === "psp")
  const countCol = result.columns.findIndex((c) => c.name === "payments")
  if (pspCol < 0 || countCol < 0) return out
  for (const row of result.rows) {
    const pspId = typeof row[pspCol] === "string" ? row[pspCol] : ""
    const raw = row[countCol]
    const n = typeof raw === "number" ? raw : Number(raw)
    if (pspId && Number.isFinite(n)) {
      out.set(pspId, (out.get(pspId) ?? 0) + n)
    }
  }
  return out
}

// formatVolumeAmount formats a gross volume amount with its currency code
// without duplicating the code when formatSummaryAmount already includes it
// (for example non-ISO crypto/token codes like USDC or SOL).
export function formatVolumeAmount(amount: string, currency: string): string {
  const code = currency.trim().toUpperCase()
  const formatted = formatSummaryAmount(amount, code)
  const escaped = code.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")
  const hasCode = new RegExp(`(^|[^A-Z0-9])${escaped}([^A-Z0-9]|$)`).test(
    formatted.toUpperCase()
  )
  return hasCode ? formatted : `${formatted} ${code}`
}

function parseVolumeByPSP(
  result?: MetricsResult
): Map<string, { currency: string; amount: string }[]> {
  const out = new Map<string, { currency: string; amount: string }[]>()
  if (!result) return out
  const pspCol = result.columns.findIndex((c) => c.name === "psp")
  const currencyCol = result.columns.findIndex((c) => c.name === "currency")
  const cashCol = result.columns.findIndex((c) => c.name === "cash")
  if (pspCol < 0 || currencyCol < 0 || cashCol < 0) return out
  const totals = new Map<string, Map<string, string>>()
  for (const row of result.rows) {
    const pspId = typeof row[pspCol] === "string" ? row[pspCol] : ""
    const currency =
      typeof row[currencyCol] === "string"
        ? row[currencyCol].trim().toUpperCase()
        : ""
    const raw = row[cashCol]
    if (!pspId || !currency || raw == null) continue
    const amount = String(raw)
    if (isZeroDecimal(amount)) continue
    let perCurrency = totals.get(pspId)
    if (!perCurrency) {
      perCurrency = new Map<string, string>()
      totals.set(pspId, perCurrency)
    }
    const prev = perCurrency.get(currency)
    const next = prev ? (addDecimals(prev, amount) ?? amount) : amount
    perCurrency.set(currency, next)
  }
  for (const [pspId, perCurrency] of totals) {
    const list: { currency: string; amount: string }[] = []
    for (const [currency, amount] of perCurrency) {
      if (!isZeroDecimal(amount)) list.push({ currency, amount })
    }
    if (list.length > 0) {
      list.sort((a, b) => a.currency.localeCompare(b.currency))
      out.set(pspId, list)
    }
  }
  return out
}

export function ConnectionsPage() {
  return useMerchantConfig() ? <Connections /> : null
}

function formattedDate(iso?: string | null): string | undefined {
  const formatted = formatDate(iso)
  return formatted === "—" ? undefined : formatted
}

// state is a connection in a sentence: connected, or what holds it and why.
function state(c: Connection): { label: string; detail?: string; tone: Tone } {
  const p = c.psp
  const f = p.freshness
  if (p.archived || p.status === "archived") {
    return {
      label: "Archived",
      detail: "Historical only: reads and writes are paused.",
      tone: "muted",
    }
  }
  switch (p.status) {
    case "not_configured":
      if (isReadOnlyPSP(p)) {
        return {
          label: "Read-only",
          detail: pspMissingReason(p),
          tone: "muted",
        }
      }
      return {
        label: "Credentials missing: reads and payments are held",
        detail: pspMissingReason(p),
        tone: "held",
      }
    case "credentials_rejected":
      return {
        label: "Credentials rejected: reads and payments are held",
        detail: p.status_reason ?? undefined,
        tone: "held",
      }
  }
  switch (f.cause) {
    case "unreachable": {
      const since = formattedDate(f.failing_since)
      return {
        label: "Provider not answering",
        detail: since
          ? `Since ${since}. Reads retry on their own.`
          : "Reads retry on their own.",
        tone: "held",
      }
    }
    case "credentials_refused": {
      const since = formattedDate(f.failing_since)
      return {
        label: "Credentials rejected on the last read",
        detail: since ? `Since ${since}.` : undefined,
        tone: "held",
      }
    }
    case "not_configured":
      return { label: "Credentials missing: reads are held", tone: "held" }
    case "catching_up": {
      const since = formattedDate(f.known_through)
      return {
        label: "Catching up",
        detail: since
          ? `Reading what happened since ${since}.`
          : "Reading provider history.",
        tone: "muted",
      }
    }
    case "webhooks_silent":
      return {
        label: "Webhooks silent",
        detail:
          "Reads work but no webhook arrives: register the webhook endpoint at the provider again.",
        tone: "held",
      }
    case "no_recent_updates": {
      const confirmed = formattedDate(f.known_through)
      return {
        label: "No recent updates",
        detail: confirmed
          ? `Last confirmed ${confirmed}. Check credentials and webhook delivery.`
          : "Check credentials and webhook delivery.",
        tone: "held",
      }
    }
  }
  return { label: "Connected", tone: "settled" }
}

// Connections is each payment account's link to its provider: connection
// health, webhooks, provider reads (catch-up and daily read), and import runs.
function Connections() {
  const { text } = useAdminUI()
  const { adminQueries, importQueries } = useAdminServices()
  const { activeMerchant } = useAdminContext()
  const canUpdate = useMerchantConfigUpdates()
  const canReadMetrics = useMetrics()
  const [params, setParams] = useSearchParams()
  const focus = params.get("psp")?.trim() || undefined
  const paging = useUrlCursor(25)

  const connections = useQuery(adminQueries.connections())
  const reads = useQuery(importQueries.providerReads())
  const cardVaultStats = useQuery(adminQueries.cardVaultStats())
  const charges30d = useQuery({
    ...adminQueries.widgetMetrics(PSP_CHARGES_30D_QUERY),
    enabled: canReadMetrics,
  })
  const volume30d = useQuery({
    ...adminQueries.widgetMetrics(PSP_VOLUME_30D_QUERY),
    enabled: canReadMetrics,
  })
  const psps = usePSPs()

  const allConnections = React.useMemo(
    () => connections.data?.data ?? [],
    [connections.data]
  )
  const readsById = React.useMemo(
    () => new Map((reads.data?.data ?? []).map((r) => [r.psp.id, r])),
    [reads.data]
  )
  const pspById = React.useMemo(() => {
    const map = new Map<string, PSP>(psps.byId)
    for (const c of allConnections) map.set(c.psp.id, c.psp)
    for (const r of reads.data?.data ?? []) map.set(r.psp.id, r.psp)
    return map
  }, [psps.byId, allConnections, reads.data])

  const focusedConnection = focus
    ? allConnections.find((c) => c.psp.id === focus || c.psp.key === focus)
    : undefined
  const focusedImportPsp = focusedConnection?.psp.id ?? focus

  const imports = useQuery(
    importQueries.list(
      focus ? { psp: focus } : {},
      paging.size,
      paging.cursor || undefined
    )
  )

  const [reading, setReading] = React.useState<{ psp?: string }>()
  const [bookImport, setBookImport] = React.useState(false)
  const [now] = React.useState(() => Date.now())

  const connectionsLoading =
    connections.isPending ||
    connections.isLoading ||
    (!connections.data && connections.isFetching) ||
    (!connections.data && !connections.error)
  const readsLoading =
    reads.isPending ||
    reads.isLoading ||
    (!reads.data && reads.isFetching) ||
    (!reads.data && !reads.error)
  const importsLoading =
    imports.isPending ||
    imports.isLoading ||
    (!imports.data && imports.isFetching) ||
    (!imports.data && !imports.error) ||
    (imports.isPlaceholderData &&
      imports.isFetching &&
      !imports.data?.data.length)
  const targetPsp = React.useMemo(() => {
    if (!focus) return undefined
    if (focusedConnection?.psp) return focusedConnection.psp
    const byConn = allConnections.find(
      (c) => c.psp.id === focus || c.psp.key === focus
    )?.psp
    if (byConn) return byConn
    const byId = pspById.get(focus)
    if (byId) return byId
    for (const p of pspById.values()) {
      if (p.key === focus) return p
    }
    return undefined
  }, [focus, focusedConnection, allConnections, pspById])

  const vaultStatsLoading =
    cardVaultStats.isPending ||
    cardVaultStats.isLoading ||
    (!cardVaultStats.data && cardVaultStats.isFetching) ||
    (!cardVaultStats.data && !cardVaultStats.error) ||
    Boolean(focus && !targetPsp && connectionsLoading)
  const chargesError = canReadMetrics ? charges30d.error : null
  const volumeError = canReadMetrics ? volume30d.error : null
  const metricsError = chargesError ?? volumeError
  const chargesLoading =
    canReadMetrics &&
    !chargesError &&
    (charges30d.isPending ||
      charges30d.isLoading ||
      (!charges30d.data && charges30d.isFetching) ||
      (!charges30d.data && !charges30d.error))
  const volumeLoading =
    canReadMetrics &&
    !volumeError &&
    (volume30d.isPending ||
      volume30d.isLoading ||
      (!volume30d.data && volume30d.isFetching) ||
      (!volume30d.data && !volume30d.error))

  const chargesByPSP = React.useMemo(
    () => parseChargesByPSP(charges30d.data),
    [charges30d.data]
  )
  const volumeByPSP = React.useMemo(
    () => parseVolumeByPSP(volume30d.data),
    [volume30d.data]
  )

  const visibleConnections = focus
    ? allConnections.filter((c) => c.psp.id === focus || c.psp.key === focus)
    : allConnections
  const allVaultStats = React.useMemo(
    () => cardVaultStats.data?.data ?? [],
    [cardVaultStats.data]
  )
  const visibleVaultStats = React.useMemo(() => {
    if (!focus) return allVaultStats
    if (targetPsp) {
      const selectedVaultKey = targetPsp.card_vault?.trim().toLowerCase()
      return allVaultStats.filter(
        (v) =>
          v.psp_id === targetPsp.id ||
          (!v.built_in &&
            Boolean(selectedVaultKey) &&
            v.key.toLowerCase() === selectedVaultKey)
      )
    }
    const focusLower = focus.toLowerCase()
    return allVaultStats.filter(
      (v) => v.psp_id === focus || v.key.toLowerCase() === focusLower
    )
  }, [allVaultStats, focus, targetPsp])
  const importRows = imports.data?.data ?? []
  const focusLabel =
    focusedConnection?.psp.key ??
    (focus ? pspKey(pspById, focus) : undefined) ??
    focus

  return (
    <div className="flex flex-col gap-6">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <h1 className="text-2xl font-semibold tracking-tight">
            <AdminMessage id="Connections" />
          </h1>
          <p className="text-sm text-muted-foreground">
            <AdminMessage id="Each payment account's link to its provider: connection health, webhooks, provider reads, and import runs." />
          </p>
        </div>
        {canUpdate && (
          <div className="flex flex-wrap gap-2">
            <Button variant="outline" onClick={() => setBookImport(true)}>
              <AdminMessage id="Import your data" />
            </Button>
            <Button onClick={() => setReading({ psp: focusedImportPsp })}>
              <AdminMessage id="Read now" />
            </Button>
          </div>
        )}
      </div>

      {focus && (
        <div
          className="flex flex-wrap items-center justify-between gap-2 rounded-md border bg-muted/40 px-3 py-2 text-sm"
          data-testid="connections-psp-filter"
        >
          <span>
            <AdminMessage id="Filtered to " />
            <span className="font-medium">{focusLabel}</span>
          </span>
          <Button
            size="sm"
            variant="ghost"
            onClick={() => {
              const next = new URLSearchParams(params)
              next.delete("psp")
              next.delete("cursor")
              setParams(next)
            }}
          >
            <AdminMessage id="Show all connections" />
          </Button>
        </div>
      )}

      <div className="overflow-x-auto rounded-md border">
        <Table>
          <TableHeader>
            <TableRow className="hover:bg-transparent">
              {[
                "Payment account",
                "Connection",
                "Webhooks",
                "Provider reads",
                "",
              ].map((h, i) => (
                <TableHead key={i} className="text-muted-foreground">
                  {h && text(h)}
                </TableHead>
              ))}
            </TableRow>
          </TableHeader>
          <TableBody>
            {connections.error ? (
              <TableRow>
                <TableCell colSpan={5} className="text-destructive">
                  {text(errorText(connections.error).text)}
                </TableCell>
              </TableRow>
            ) : connectionsLoading ? (
              <TableSkeletonRows columns={5} name="connections" />
            ) : !allConnections.length ? (
              <TableRow>
                <TableCell colSpan={5} className="text-muted-foreground">
                  <AdminMessage id="No payment account yet: add one in Settings › Payment providers." />
                </TableCell>
              </TableRow>
            ) : !visibleConnections.length ? (
              <TableRow>
                <TableCell colSpan={5} className="text-muted-foreground">
                  <AdminMessage id="No payment account matches this filter." />
                </TableCell>
              </TableRow>
            ) : (
              visibleConnections.map((c) => {
                const read = readsById.get(c.psp.id)
                const canRead =
                  canUpdate && !c.psp.archived && Boolean(read?.readable)
                return (
                  <ConnectionRow
                    key={c.psp.id}
                    connection={c}
                    read={read}
                    readsLoading={readsLoading}
                    now={now}
                    onRead={
                      canRead ? () => setReading({ psp: c.psp.id }) : undefined
                    }
                  />
                )
              })
            )}
          </TableBody>
        </Table>
      </div>

      <section
        className="flex flex-col gap-3"
        aria-label={text("Payment providers (30d activity)")}
      >
        <div>
          <h2 className="text-base font-semibold">
            <AdminMessage id="Payment providers (30d activity)" />
          </h2>
          <p className="text-sm text-muted-foreground">
            <AdminMessage id="Trailing 30-day settled charges, gross volume, and active subscriptions per payment account." />
          </p>
        </div>
        {metricsError && (
          <div
            role="alert"
            className="rounded-md border border-destructive/40 bg-destructive/5 px-3 py-2 text-sm text-destructive"
          >
            {text(errorText(metricsError).text)}
          </div>
        )}
        {!canReadMetrics && (
          <p className="text-xs text-muted-foreground">
            <AdminMessage id="30-day charge and volume metrics require metrics read access." />
          </p>
        )}
        <div className="overflow-x-auto rounded-md border">
          <Table>
            <TableHeader>
              <TableRow className="hover:bg-transparent">
                {[
                  "Payment account",
                  "Status",
                  "30d charges",
                  "30d gross volume",
                  "Active subscriptions",
                ].map((h) => (
                  <TableHead key={h} className="text-muted-foreground">
                    {text(h)}
                  </TableHead>
                ))}
              </TableRow>
            </TableHeader>
            <TableBody>
              {connections.error ? (
                <TableRow>
                  <TableCell
                    colSpan={5}
                    className="text-destructive"
                    role="alert"
                  >
                    {text(errorText(connections.error).text)}
                  </TableCell>
                </TableRow>
              ) : connectionsLoading ? (
                <TableSkeletonRows columns={5} name="psp-activity" />
              ) : !allConnections.length ? (
                <TableRow>
                  <TableCell colSpan={5} className="text-muted-foreground">
                    <AdminMessage id="No payment account activity yet." />
                  </TableCell>
                </TableRow>
              ) : !visibleConnections.length ? (
                <TableRow>
                  <TableCell colSpan={5} className="text-muted-foreground">
                    <AdminMessage id="No payment account matches this filter." />
                  </TableCell>
                </TableRow>
              ) : (
                visibleConnections.map((c) => {
                  const p = c.psp
                  const s = state(c)
                  const account = pspAccount(p)
                  const charges = chargesByPSP.get(p.id) ?? 0
                  const volumes = volumeByPSP.get(p.id) ?? []
                  return (
                    <TableRow key={p.id} data-psp-activity={p.key}>
                      <TableCell className="py-3">
                        <span className="block font-medium">{p.key}</span>
                        <span
                          className="block text-xs text-muted-foreground"
                          title={account.full}
                        >
                          {railName(p.rail)} · {account.text}
                        </span>
                      </TableCell>
                      <TableCell className="py-3">
                        <Badge
                          variant="secondary"
                          className={toneClass[s.tone]}
                        >
                          {text(s.label)}
                        </Badge>
                      </TableCell>
                      <TableCell
                        className="py-3 text-sm tabular-nums"
                        data-testid="psp-30d-charges"
                      >
                        {!canReadMetrics || chargesError ? (
                          <span className="text-muted-foreground">—</span>
                        ) : chargesLoading ? (
                          <Skeleton
                            className="h-4 w-14"
                            data-skeleton="psp-metrics"
                          />
                        ) : (
                          charges.toLocaleString()
                        )}
                      </TableCell>
                      <TableCell
                        className="py-3 text-sm tabular-nums"
                        data-testid="psp-30d-volume"
                      >
                        {!canReadMetrics || volumeError ? (
                          <span className="text-muted-foreground">—</span>
                        ) : volumeLoading ? (
                          <Skeleton className="h-4 w-24" />
                        ) : volumes.length > 0 ? (
                          <div className="grid gap-0.5">
                            {volumes.map((v) => (
                              <span key={v.currency}>
                                {formatVolumeAmount(v.amount, v.currency)}
                              </span>
                            ))}
                          </div>
                        ) : (
                          <span className="text-muted-foreground">—</span>
                        )}
                      </TableCell>
                      <TableCell
                        className="py-3 text-sm tabular-nums"
                        data-testid="psp-active-subscriptions"
                      >
                        {(c.active_subscriptions ?? 0).toLocaleString()}
                      </TableCell>
                    </TableRow>
                  )
                })
              )}
            </TableBody>
          </Table>
        </div>
      </section>

      <section
        className="flex flex-col gap-3"
        aria-label={text("Card vaults (stored cards)")}
      >
        <div>
          <h2 className="text-base font-semibold">
            <AdminMessage id="Card vaults (stored cards)" />
          </h2>
          <p className="text-sm text-muted-foreground">
            <AdminMessage id="Active vaulted cards and unique customers held in each external vault and built-in card PSP vault." />
          </p>
        </div>
        <div className="overflow-x-auto rounded-md border">
          <Table>
            <TableHeader>
              <TableRow className="hover:bg-transparent">
                {[
                  "Vault",
                  "Type",
                  "Environment",
                  "Vaulted cards",
                  "Unique customers",
                  "Status",
                ].map((h) => (
                  <TableHead key={h} className="text-muted-foreground">
                    {text(h)}
                  </TableHead>
                ))}
              </TableRow>
            </TableHeader>
            <TableBody>
              {cardVaultStats.error ? (
                <TableRow>
                  <TableCell
                    colSpan={6}
                    className="text-destructive"
                    role="alert"
                  >
                    {text(errorText(cardVaultStats.error).text)}
                  </TableCell>
                </TableRow>
              ) : vaultStatsLoading ? (
                <TableSkeletonRows columns={6} name="card-vault-stats" />
              ) : !allVaultStats.length ? (
                <TableRow>
                  <TableCell colSpan={6} className="text-muted-foreground">
                    <AdminMessage id="No card vaults configured yet." />
                  </TableCell>
                </TableRow>
              ) : !visibleVaultStats.length ? (
                <TableRow>
                  <TableCell colSpan={6} className="text-muted-foreground">
                    <AdminMessage id="No card vault matches this filter." />
                  </TableCell>
                </TableRow>
              ) : (
                visibleVaultStats.map((vault) => (
                  <CardVaultStatsRow
                    key={
                      vault.built_in
                        ? `psp:${vault.psp_id ?? vault.key}`
                        : `ext:${vault.key}`
                    }
                    vault={vault}
                  />
                ))
              )}
            </TableBody>
          </Table>
        </div>
      </section>

      <section className="flex flex-col gap-3" aria-label={text("Import runs")}>
        <h2 className="text-base font-semibold">
          <AdminMessage id="Import runs" />
        </h2>
        <div className="overflow-x-auto rounded-md border">
          <Table>
            <TableHeader>
              <TableRow className="hover:bg-transparent">
                {[
                  "Started",
                  "PSP",
                  "Status",
                  "Progress",
                  "Records",
                  "Refused",
                ].map((h) => (
                  <TableHead key={h} className="text-muted-foreground">
                    {text(h)}
                  </TableHead>
                ))}
              </TableRow>
            </TableHeader>
            <TableBody>
              {imports.error ? (
                <TableRow>
                  <TableCell colSpan={6} className="text-destructive">
                    {text(errorText(imports.error).text)}
                  </TableCell>
                </TableRow>
              ) : importsLoading ? (
                <TableSkeletonRows columns={6} name="imports" />
              ) : !importRows.length ? (
                <TableRow>
                  <TableCell colSpan={6} className="text-muted-foreground">
                    <AdminMessage id="No PSP has been pulled yet." />
                  </TableCell>
                </TableRow>
              ) : (
                importRows.map((imp) => (
                  <TableRow key={imp.id} data-import={imp.id}>
                    <TableCell>
                      <Link
                        className="underline"
                        to={`/data/provider-imports/${imp.id}`}
                      >
                        {formatDate(imp.created_at)}
                      </Link>
                    </TableCell>
                    <TableCell>{pspKey(pspById, imp.psp)}</TableCell>
                    <TableCell>
                      <StatusBadge status={imp.status} />
                    </TableCell>
                    <TableCell className="text-sm">
                      <ProgressText imp={imp} />
                    </TableCell>
                    <TableCell className="text-sm">
                      <CountsText imp={imp} />
                    </TableCell>
                    <TableCell className="text-sm" data-testid="refused">
                      <RefusedLink imp={imp} />
                    </TableCell>
                  </TableRow>
                ))
              )}
            </TableBody>
          </Table>
        </div>
        <CursorPager
          pages={paging}
          rows={importRows.length}
          nextCursor={imports.data?.next_cursor}
          busy={imports.isFetching}
        />
      </section>

      {canUpdate && reading && (
        <ReadNowDialog
          psp={reading.psp}
          onClose={() => setReading(undefined)}
        />
      )}
      {canUpdate && bookImport && (
        <BookImportDialog
          key={activeMerchant.id}
          onClose={() => setBookImport(false)}
        />
      )}
    </div>
  )
}

function CardVaultStatsRow({ vault }: { vault: CardVaultStats }) {
  const { text } = useAdminUI()
  const unused = vault.payment_methods_count === 0
  const account = vaultStatsAccountLabel(vault)
  return (
    <TableRow
      className={vault.archived ? "opacity-60" : undefined}
      data-vault-stats={vault.built_in ? `psp:${vault.key}` : vault.key}
    >
      <TableCell className="py-3">
        <span className="block font-medium">{vault.key}</span>
        {account && (
          <span className="block text-xs text-muted-foreground">
            {text(account.prefix)}
            {account.value ? ` ${account.value}` : ""}
          </span>
        )}
      </TableCell>
      <TableCell className="py-3">
        <Badge variant={vault.built_in ? "outline" : "secondary"}>
          {text(vaultStatsKindLabel(vault.kind, vault.built_in))}
        </Badge>
      </TableCell>
      <TableCell className="py-3">
        {environmentLabel(vault.environment)}
      </TableCell>
      <TableCell
        className="py-3 text-sm tabular-nums"
        data-testid="vault-cards-count"
      >
        {vault.payment_methods_count.toLocaleString()}
      </TableCell>
      <TableCell
        className="py-3 text-sm tabular-nums"
        data-testid="vault-customers-count"
      >
        {vault.unique_customers_count.toLocaleString()}
      </TableCell>
      <TableCell className="py-3">
        <span className="flex flex-wrap gap-1">
          {vault.archived ? (
            <Badge variant="secondary" className={toneClass.muted}>
              {text("Archived")}
            </Badge>
          ) : !unused ? (
            <Badge variant="secondary" className={toneClass.settled}>
              {text("Active")}
            </Badge>
          ) : null}
          {unused && (
            <Badge
              variant="outline"
              className="text-muted-foreground"
              data-testid="vault-unused"
            >
              {text("Unused")}
            </Badge>
          )}
        </span>
      </TableCell>
    </TableRow>
  )
}

function TableSkeletonRows({
  columns,
  name,
}: {
  columns: number
  name: string
}) {
  return (
    <>
      {Array.from({ length: 3 }, (_, ri) => (
        <TableRow
          key={ri}
          className="hover:bg-transparent"
          data-skeleton={ri === 0 ? name : undefined}
        >
          {Array.from({ length: columns }, (_, ci) => (
            <TableCell key={ci} className="py-3.5">
              <Skeleton className="h-4 w-full max-w-28" />
            </TableCell>
          ))}
        </TableRow>
      ))}
    </>
  )
}

function ConnectionRow({
  connection: c,
  read,
  readsLoading,
  now,
  onRead,
}: {
  connection: Connection
  read?: ProviderRead
  readsLoading: boolean
  now: number
  onRead?: () => void
}) {
  const { text } = useAdminUI()
  const p = c.psp
  const f = p.freshness
  const s = state(c)
  const account = pspAccount(p)
  return (
    <TableRow data-connection={p.key} data-psp={p.key}>
      <TableCell className="py-3">
        <span className="block font-medium">{p.key}</span>
        <span
          className="block text-xs text-muted-foreground"
          title={account.full}
        >
          {railName(p.rail)} · {account.text}
        </span>
      </TableCell>
      <TableCell className="max-w-80 py-3 whitespace-normal">
        <Badge
          variant="secondary"
          className={toneClass[s.tone]}
          data-testid="connection-state"
        >
          {text(s.label)}
        </Badge>
        {s.detail && (
          <span className="mt-1 block text-xs text-muted-foreground">
            {text(s.detail)}
          </span>
        )}
      </TableCell>
      <TableCell className="py-3 text-sm" data-testid="connection-webhooks">
        {c.webhooks.last_received_at ? (
          <span title={formatDate(c.webhooks.last_received_at)}>
            {text("Last received ")}
            {timeAgo(c.webhooks.last_received_at)}
          </span>
        ) : (
          <span className="text-muted-foreground">
            <AdminMessage id="None received yet" />
          </span>
        )}
        {c.webhooks.errors > 0 && (
          <span className="text-held block text-xs">
            {c.webhooks.errors}
            {text(" refused or out of step since ")}
            {new Date(c.webhooks.errors_since).toLocaleDateString()}
          </span>
        )}
      </TableCell>
      <TableCell
        className="max-w-96 py-3 text-sm whitespace-normal"
        data-testid="connection-reads"
      >
        {f.last_read_at ? (
          <span title={formatDate(f.last_read_at)}>
            {text("Last read ")}
            {timeAgo(f.last_read_at)}
          </span>
        ) : (
          <span className="text-muted-foreground">
            <AdminMessage id="Never read" />
          </span>
        )}
        <span className="block text-xs text-muted-foreground">
          {f.current && f.cause !== "no_recent_updates"
            ? text("Up to date")
            : f.known_through
              ? `${text("Complete through ")}${formatDate(f.known_through)}`
              : text("Nothing read yet")}
        </span>
        {read ? (
          read.readable ? (
            <div className="mt-1.5 space-y-0.5 text-xs text-muted-foreground">
              <div data-testid="catch-up">
                <span className="font-medium text-foreground">
                  <AdminMessage id="Catch-up" />:
                </span>{" "}
                {catchUpText(read, now, text)}
              </div>
              <div data-testid="daily-read">
                <span className="font-medium text-foreground">
                  <AdminMessage id="Daily read" />:
                </span>{" "}
                {dailyReadText(read, text)}
              </div>
              {read.catch_up.queued > 0 ? (
                <div>
                  {`${read.catch_up.queued} ${text("reads queued")}`}
                  {read.catch_up.next_at &&
                  Date.parse(read.catch_up.next_at) > now
                    ? ` · ${text("the provider holds them until")} ${formatDate(read.catch_up.next_at)}`
                    : ""}
                </div>
              ) : (
                c.reads.queued > 0 && (
                  <div>
                    {c.reads.queued.toLocaleString()}
                    {text(" subscriptions waiting for a read")}
                  </div>
                )
              )}
            </div>
          ) : (
            <span className="mt-1 block text-xs text-muted-foreground">
              {text(
                `OpenRails does not read ${railName(p.rail)} accounts yet.`
              )}
            </span>
          )
        ) : readsLoading ? (
          <Skeleton className="mt-1.5 h-3 w-40" />
        ) : (
          c.reads.queued > 0 && (
            <span className="block text-xs">
              {c.reads.queued.toLocaleString()}
              {text(" subscriptions waiting for a read")}
            </span>
          )
        )}
      </TableCell>
      <TableCell className="py-3 text-right whitespace-nowrap">
        {onRead && (
          <Button size="sm" variant="outline" onClick={onRead}>
            <AdminMessage id="Read now" />
          </Button>
        )}
      </TableCell>
    </TableRow>
  )
}

// catchUpText is "120 of 400 subscriptions read · about 3 h left".
function catchUpText(
  read: ProviderRead,
  now: number,
  text: (s: string) => string
) {
  const up = read.catch_up
  if (up.total === 0) return text("No imported subscription waits for a read.")
  const done = `${up.read} ${text("of")} ${up.total} ${text("subscriptions read")}`
  if (up.read >= up.total) return `${text("Caught up:")} ${done}`
  if (!up.finishes_at) return done
  return `${done} · ${text("about")} ${timeLeft(up.finishes_at, now)} ${text("left")}`
}

function dailyReadText(read: ProviderRead, text: (s: string) => string) {
  const daily = read.daily_read
  if (!daily.through) return text("Begins once the catch-up is read.")
  return (
    `${text("Read through")} ${formatDate(daily.through)}` +
    (daily.transactions != null
      ? ` · ${daily.transactions} ${text("transactions in its latest read")}`
      : "") +
    (daily.next_at
      ? ` · ${text("next around")} ${formatDate(daily.next_at)}`
      : "")
  )
}

// timeLeft is the time from now until at, in hours and minutes.
function timeLeft(at: string, now: number) {
  const minutes = Math.max(1, Math.round((Date.parse(at) - now) / 60_000))
  if (minutes < 60) return `${minutes} min`
  const hours = Math.floor(minutes / 60)
  const rest = minutes % 60
  return rest ? `${hours} h ${rest} min` : `${hours} h`
}

function CountsText({ imp }: { imp: PSPImport }) {
  const { text } = useAdminUI()
  const parts = recordStates
    .map((s) => [s, recordCount(imp, s)] as const)
    .filter(([, n]) => n > 0)
  if (!parts.length) return <>—</>
  return (
    <>
      {parts.map(([s, n]) => `${n} ${text(RECORD_STATES[s][0])}`).join(" · ")}
    </>
  )
}

// RefusedLink is how many of a run's rows did not land, linking to them.
function RefusedLink({ imp }: { imp: PSPImport }) {
  const refused = recordCount(imp, "blocked")
  if (!refused) return <>—</>
  return (
    <Link
      className="underline"
      to={`/data/provider-imports/${imp.id}/records?status=blocked`}
    >
      {refused}
    </Link>
  )
}
