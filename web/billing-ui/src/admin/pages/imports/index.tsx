import { AdminMessage, useAdminUI } from "#orck/admin/ui-context"
import { useAdminServices } from "#orck/admin/context"
import * as React from "react"
import { useQuery } from "@tanstack/react-query"
import { Link } from "#orck/admin/router"

import { CursorPager } from "#orck/admin/components/cursor-pager"
import { StatusBadge } from "#orck/admin/components/status-badge"
import { Button } from "#orck/admin/components/ui/button"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "#orck/admin/components/ui/table"
import {
  useMerchantConfig,
  useMerchantConfigUpdates,
} from "#orck/admin/lib/capabilities"
import { useUrlCursor } from "#orck/admin/lib/cursor-pages"
import { formatDate } from "#orck/admin/lib/format"
import type { PSPImport } from "#orck/client/generated/wire"
import { recordCount } from "./progress"
import {
  ProgressText,
  PullDialog,
  RECORD_STATES,
  pspKey,
  recordStates,
  usePSPs,
} from "./shared"

export function ImportsPage() {
  return useMerchantConfig() ? <Imports /> : null
}

function Imports() {
  const { text } = useAdminUI()
  const { importQueries } = useAdminServices()
  const canUpdate = useMerchantConfigUpdates()
  const psps = usePSPs()
  const paging = useUrlCursor(25)
  const { data, isPending, isFetching } = useQuery(
    importQueries.list({}, paging.size, paging.cursor || undefined)
  )
  const [pulling, setPulling] = React.useState(false)
  return (
    <div className="flex flex-col gap-4">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <h1 className="text-xl font-semibold">
            <AdminMessage id="PSP imports" />
          </h1>
          <p className="text-sm text-muted-foreground">
            <AdminMessage id="Each import pulls one PSP read-only and stages what it read. Link and map what it staged, then apply it." />
          </p>
        </div>
        {canUpdate && (
          <Button onClick={() => setPulling(true)}>
            <AdminMessage id="Pull" />
          </Button>
        )}
      </div>
      <div className="overflow-x-auto rounded-md border">
        <Table>
          <TableHeader>
            <TableRow className="hover:bg-transparent">
              {["Started", "PSP", "Status", "Progress", "Records"].map((h) => (
                <TableHead key={h} className="text-muted-foreground">
                  {text(h)}
                </TableHead>
              ))}
            </TableRow>
          </TableHeader>
          <TableBody>
            {isPending ? (
              <TableRow>
                <TableCell colSpan={5}>
                  <AdminMessage id="Loading…" />
                </TableCell>
              </TableRow>
            ) : !data?.data.length ? (
              <TableRow>
                <TableCell colSpan={5} className="text-muted-foreground">
                  <AdminMessage id="No PSP has been pulled yet." />
                </TableCell>
              </TableRow>
            ) : (
              data.data.map((imp) => (
                <TableRow key={imp.id} data-import={imp.id}>
                  <TableCell>
                    <Link className="underline" to={`/ops/imports/${imp.id}`}>
                      {formatDate(imp.created_at)}
                    </Link>
                  </TableCell>
                  <TableCell>{pspKey(psps.byId, imp.psp)}</TableCell>
                  <TableCell>
                    <StatusBadge status={imp.status} />
                  </TableCell>
                  <TableCell className="text-sm">
                    <ProgressText imp={imp} />
                  </TableCell>
                  <TableCell className="text-sm">
                    <CountsText imp={imp} />
                  </TableCell>
                </TableRow>
              ))
            )}
          </TableBody>
        </Table>
      </div>
      <CursorPager
        pages={paging}
        rows={data?.data.length ?? 0}
        nextCursor={data?.next_cursor}
        busy={isFetching}
      />
      {pulling && <PullDialog onClose={() => setPulling(false)} />}
    </div>
  )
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
