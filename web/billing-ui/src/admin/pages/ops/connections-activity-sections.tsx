import { CursorPager } from "#orba/components/cursor-pager"
import { StatusBadge } from "#orba/components/status-badge"
import { Badge } from "#orba/components/ui/badge"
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
  toneClass,
  vaultStatsAccountLabel,
  vaultStatsKindLabel,
} from "#orba/lib/psp-words"
import { recordCount } from "#orba/pages/imports/progress"
import {
  ProgressText,
  RECORD_STATES,
  importDisplayStatus,
  pspKey,
  recordStates,
} from "#orba/pages/imports/shared"
import { Link } from "#orba/router"
import type { CardVaultStats, PSP, PSPImport } from "#orck/wire"

import { TableSkeletonRows } from "./connections-health-table"
import { cardVaultRowStatus } from "./connections-model"

function findVaultPSP(
  vault: CardVaultStats,
  pspById?: Map<string, PSP>
): PSP | undefined {
  if (!vault.built_in || !pspById) return undefined
  if (vault.psp_id) {
    const byId = pspById.get(vault.psp_id)
    if (byId) return byId
  }
  for (const p of pspById.values()) {
    if (p.key === vault.key) return p
  }
  return undefined
}

export function CardVaultsSection({
  error,
  loading,
  allVaultStats,
  visibleVaultStats,
  pspById,
}: {
  error: unknown
  loading: boolean
  allVaultStats: CardVaultStats[]
  visibleVaultStats: CardVaultStats[]
  pspById?: Map<string, PSP>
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
                  psp={findVaultPSP(vault, pspById)}
                />
              ))
            )}
          </TableBody>
        </Table>
      </div>
    </section>
  )
}

function CardVaultStatsRow({
  vault,
  psp,
}: {
  vault: CardVaultStats
  psp?: PSP
}) {
  const unused = vault.payment_methods_count === 0
  const account = vaultStatsAccountLabel(vault)
  const status = cardVaultRowStatus(vault, psp)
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
          {status && (
            <Badge
              variant="secondary"
              className={toneClass[status.tone]}
              data-testid="vault-status"
            >
              {status.label}
            </Badge>
          )}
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
        {status?.reason && (
          <p className="mt-1 max-w-64 text-xs whitespace-normal text-muted-foreground">
            {status.reason}
          </p>
        )}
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
              {["Started", "PSP", "Status", "Records", "Refused"].map((h) => (
                <TableHead
                  key={h}
                  className={
                    h === "Refused"
                      ? "text-right text-muted-foreground"
                      : "text-muted-foreground"
                  }
                >
                  {h}
                </TableHead>
              ))}
            </TableRow>
          </TableHeader>
          <TableBody>
            {error ? (
              <TableRow>
                <TableCell colSpan={5} className="text-destructive">
                  {errorText(error).text}
                </TableCell>
              </TableRow>
            ) : loading ? (
              <TableSkeletonRows columns={5} name="imports" />
            ) : !rows.length ? (
              <TableRow>
                <TableCell colSpan={5} className="text-muted-foreground">
                  No PSP has been pulled yet.
                </TableCell>
              </TableRow>
            ) : (
              rows.map((imp) => {
                const displayStatus = importDisplayStatus(imp)
                return (
                  <TableRow key={imp.id} data-import={imp.id}>
                    <TableCell>
                      <Link
                        className="underline"
                        to={`/ops/connections/imports/${imp.id}`}
                      >
                        {formatDate(imp.created_at)}
                      </Link>
                    </TableCell>
                    <TableCell>{pspKey(pspById, imp.psp)}</TableCell>
                    <TableCell>
                      <StatusBadge status={displayStatus} />
                      {displayStatus !== "applied" &&
                        displayStatus !== "landed" &&
                        displayStatus !== "catching_up" && (
                          <span className="mt-1 block text-xs whitespace-normal text-muted-foreground">
                            <ProgressText imp={imp} />
                          </span>
                        )}
                    </TableCell>
                    <TableCell className="min-w-0 text-sm leading-snug whitespace-normal tabular-nums">
                      <CountsText imp={imp} />
                    </TableCell>
                    <TableCell
                      className="text-right text-sm tabular-nums"
                      data-testid="refused"
                    >
                      <RefusedLink imp={imp} />
                    </TableCell>
                  </TableRow>
                )
              })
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
  return (
    <span className="inline-flex flex-wrap items-baseline gap-x-1.5 gap-y-0.5">
      {parts.map(([s, n], idx) => (
        <span key={s} className="whitespace-nowrap">
          {idx > 0 ? "· " : ""}
          {`${n.toLocaleString()} ${RECORD_STATES[s][0]}`}
        </span>
      ))}
    </span>
  )
}

// RefusedLink is how many of a run's rows did not land, linking to them.
function RefusedLink({ imp }: { imp: PSPImport }) {
  const refused = recordCount(imp, "blocked")
  if (!refused) return <>—</>
  return (
    <Link
      className="underline"
      to={`/ops/connections/imports/${imp.id}/records?status=blocked`}
    >
      {refused.toLocaleString()}
    </Link>
  )
}
