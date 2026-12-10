import { CursorPager } from "#orba/components/cursor-pager"
import { StatusBadge } from "#orba/components/status-badge"
import { Badge } from "#orba/components/ui/badge"
import { Skeleton } from "#orba/components/ui/skeleton"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "#orba/components/ui/table"
import type { CursorPages } from "#orba/lib/cursor-pages"
import { errorText } from "#orba/lib/error-text"
import { formatDate } from "#orba/lib/format"
import {
  environmentLabel,
  pspAccount,
  railName,
  toneClass,
  vaultStatsAccountLabel,
  vaultStatsKindLabel,
} from "#orba/lib/psp-words"
import { recordCount } from "#orba/pages/imports/progress"
import {
  ProgressText,
  RECORD_STATES,
  pspKey,
  recordStates,
} from "#orba/pages/imports/shared"
import { Link } from "#orba/router"
import type { CardVaultStats, Connection, PSP, PSPImport } from "#orck/wire"

import { TableSkeletonRows } from "./connections-health-table"
import { connectionState, formatVolumeAmount } from "./connections-model"

export function PSPActivitySection({
  connectionsError,
  connectionsLoading,
  allConnections,
  visibleConnections,
  canReadMetrics,
  metricsError,
  chargesError,
  volumeError,
  chargesLoading,
  volumeLoading,
  chargesByPSP,
  volumeByPSP,
}: {
  connectionsError: unknown
  connectionsLoading: boolean
  allConnections: Connection[]
  visibleConnections: Connection[]
  canReadMetrics: boolean
  metricsError: unknown
  chargesError: unknown
  volumeError: unknown
  chargesLoading: boolean
  volumeLoading: boolean
  chargesByPSP: Map<string, number>
  volumeByPSP: Map<string, { currency: string; amount: string }[]>
}) {
  return (
    <section
      className="flex flex-col gap-3"
      aria-label="Payment providers (30d activity)"
    >
      <div>
        <h2 className="text-base font-semibold">
          Payment providers (30d activity)
        </h2>
        <p className="text-sm text-muted-foreground">
          Trailing 30-day settled charges, gross volume, and active
          subscriptions per payment account.
        </p>
      </div>
      {metricsError ? (
        <div
          role="alert"
          className="rounded-md border border-destructive/40 bg-destructive/5 px-3 py-2 text-sm text-destructive"
        >
          {errorText(metricsError).text}
        </div>
      ) : null}
      {!canReadMetrics && (
        <p className="text-xs text-muted-foreground">
          30-day charge and volume metrics require metrics read access.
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
                  {h}
                </TableHead>
              ))}
            </TableRow>
          </TableHeader>
          <TableBody>
            {connectionsError ? (
              <TableRow>
                <TableCell
                  colSpan={5}
                  className="text-destructive"
                  role="alert"
                >
                  {errorText(connectionsError).text}
                </TableCell>
              </TableRow>
            ) : connectionsLoading ? (
              <TableSkeletonRows columns={5} name="psp-activity" />
            ) : !allConnections.length ? (
              <TableRow>
                <TableCell colSpan={5} className="text-muted-foreground">
                  No payment account activity yet.
                </TableCell>
              </TableRow>
            ) : !visibleConnections.length ? (
              <TableRow>
                <TableCell colSpan={5} className="text-muted-foreground">
                  No payment account matches this filter.
                </TableCell>
              </TableRow>
            ) : (
              visibleConnections.map((c) => {
                const p = c.psp
                const s = connectionState(c)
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
                      <Badge variant="secondary" className={toneClass[s.tone]}>
                        {s.label}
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
  )
}

export function CardVaultsSection({
  error,
  loading,
  allVaultStats,
  visibleVaultStats,
}: {
  error: unknown
  loading: boolean
  allVaultStats: CardVaultStats[]
  visibleVaultStats: CardVaultStats[]
}) {
  return (
    <section
      className="flex flex-col gap-3"
      aria-label="Card vaults (stored cards)"
    >
      <div>
        <h2 className="text-base font-semibold">Card vaults (stored cards)</h2>
        <p className="text-sm text-muted-foreground">
          Active vaulted cards and unique customers held in each external vault
          and built-in card PSP vault.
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
                  {h}
                </TableHead>
              ))}
            </TableRow>
          </TableHeader>
          <TableBody>
            {error ? (
              <TableRow>
                <TableCell
                  colSpan={6}
                  className="text-destructive"
                  role="alert"
                >
                  {errorText(error).text}
                </TableCell>
              </TableRow>
            ) : loading ? (
              <TableSkeletonRows columns={6} name="card-vault-stats" />
            ) : !allVaultStats.length ? (
              <TableRow>
                <TableCell colSpan={6} className="text-muted-foreground">
                  No card vaults configured yet.
                </TableCell>
              </TableRow>
            ) : !visibleVaultStats.length ? (
              <TableRow>
                <TableCell colSpan={6} className="text-muted-foreground">
                  No card vault matches this filter.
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
  )
}

function CardVaultStatsRow({ vault }: { vault: CardVaultStats }) {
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
            {account.prefix}
            {account.value ? ` ${account.value}` : ""}
          </span>
        )}
      </TableCell>
      <TableCell className="py-3">
        <Badge variant={vault.built_in ? "outline" : "secondary"}>
          {vaultStatsKindLabel(vault.kind, vault.built_in)}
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
              Archived
            </Badge>
          ) : !unused ? (
            <Badge variant="secondary" className={toneClass.settled}>
              Active
            </Badge>
          ) : null}
          {unused && (
            <Badge
              variant="outline"
              className="text-muted-foreground"
              data-testid="vault-unused"
            >
              Unused
            </Badge>
          )}
        </span>
      </TableCell>
    </TableRow>
  )
}

export function ImportRunsSection({
  error,
  loading,
  rows,
  pspById,
  paging,
  nextCursor,
  busy,
}: {
  error: unknown
  loading: boolean
  rows: PSPImport[]
  pspById: Map<string, PSP>
  paging: CursorPages
  nextCursor?: string | null
  busy: boolean
}) {
  return (
    <section className="flex flex-col gap-3" aria-label="Import runs">
      <h2 className="text-base font-semibold">Import runs</h2>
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
                  {h}
                </TableHead>
              ))}
            </TableRow>
          </TableHeader>
          <TableBody>
            {error ? (
              <TableRow>
                <TableCell colSpan={6} className="text-destructive">
                  {errorText(error).text}
                </TableCell>
              </TableRow>
            ) : loading ? (
              <TableSkeletonRows columns={6} name="imports" />
            ) : !rows.length ? (
              <TableRow>
                <TableCell colSpan={6} className="text-muted-foreground">
                  No PSP has been pulled yet.
                </TableCell>
              </TableRow>
            ) : (
              rows.map((imp) => (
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
        rows={rows.length}
        nextCursor={nextCursor}
        busy={busy}
      />
    </section>
  )
}

function CountsText({ imp }: { imp: PSPImport }) {
  const parts = recordStates
    .map((s) => [s, recordCount(imp, s)] as const)
    .filter(([, n]) => n > 0)
  if (!parts.length) return <>—</>
  return <>{parts.map(([s, n]) => `${n} ${RECORD_STATES[s][0]}`).join(" · ")}</>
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
