import * as React from "react"
import { useQuery } from "@tanstack/react-query"

import { Button } from "#orba/components/ui/button"
import { useAdminContext, useAdminServices } from "#orba/context"
import {
  useMerchantConfig,
  useMerchantConfigUpdates,
  useMetrics,
} from "#orba/lib/capabilities"
import { useUrlCursor } from "#orba/lib/cursor-pages"
import { BookImportDialog } from "#orba/pages/imports/book-import"
import { ReadNowDialog, pspKey, usePSPs } from "#orba/pages/imports/shared"
import { useSearchParams } from "#orba/router"
import type { PSP } from "#orck/wire"

import {
  PSP_CHARGES_30D_QUERY,
  PSP_VOLUME_30D_QUERY,
  isQueryLoading,
  parseChargesByPSP,
  parseVolumeByPSP,
} from "./connections-model"
import {
  CardVaultsSection,
  ImportRunsSection,
  PSPActivitySection,
} from "./connections-activity-sections"
import { ConnectionsHealthTable } from "./connections-health-table"

export {
  PSP_CHARGES_30D_QUERY,
  PSP_VOLUME_30D_QUERY,
  formatVolumeAmount,
} from "./connections-model"

export function ConnectionsPage() {
  return useMerchantConfig() ? <Connections /> : null
}

// Connections is each payment account's link to its provider: connection
// health, webhooks, provider reads (catch-up and daily read), and import runs.
function Connections() {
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

  const connectionsLoading = isQueryLoading(connections)
  const readsLoading = isQueryLoading(reads)
  const importsLoading =
    isQueryLoading(imports) ||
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
    isQueryLoading(cardVaultStats) ||
    Boolean(focus && !targetPsp && connectionsLoading)
  const chargesError = canReadMetrics ? charges30d.error : null
  const volumeError = canReadMetrics ? volume30d.error : null
  const metricsError = chargesError ?? volumeError
  const chargesLoading =
    canReadMetrics && !chargesError && isQueryLoading(charges30d)
  const volumeLoading =
    canReadMetrics && !volumeError && isQueryLoading(volume30d)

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
          <h1 className="text-2xl font-semibold tracking-tight">Connections</h1>
          <p className="text-sm text-muted-foreground">
            Each payment account's link to its provider: connection health,
            webhooks, provider reads, and import runs.
          </p>
        </div>
        {canUpdate && (
          <div className="flex flex-wrap gap-2">
            <Button variant="outline" onClick={() => setBookImport(true)}>
              Import your data
            </Button>
            <Button onClick={() => setReading({ psp: focusedImportPsp })}>
              Read now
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
            Filtered to <span className="font-medium">{focusLabel}</span>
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
            Show all connections
          </Button>
        </div>
      )}

      <ConnectionsHealthTable
        error={connections.error}
        loading={connectionsLoading}
        allConnections={allConnections}
        visibleConnections={visibleConnections}
        readsById={readsById}
        readsLoading={readsLoading}
        canUpdate={canUpdate}
        now={now}
        onRead={(psp) => setReading({ psp })}
      />

      <PSPActivitySection
        connectionsError={connections.error}
        connectionsLoading={connectionsLoading}
        allConnections={allConnections}
        visibleConnections={visibleConnections}
        canReadMetrics={canReadMetrics}
        metricsError={metricsError}
        chargesError={chargesError}
        volumeError={volumeError}
        chargesLoading={chargesLoading}
        volumeLoading={volumeLoading}
        chargesByPSP={chargesByPSP}
        volumeByPSP={volumeByPSP}
      />

      <CardVaultsSection
        error={cardVaultStats.error}
        loading={vaultStatsLoading}
        allVaultStats={allVaultStats}
        visibleVaultStats={visibleVaultStats}
      />

      <ImportRunsSection
        error={imports.error}
        loading={importsLoading}
        rows={importRows}
        pspById={pspById}
        paging={paging}
        nextCursor={imports.data?.next_cursor}
        busy={imports.isFetching}
      />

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
