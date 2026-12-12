import { useAdminServices } from "#orba/context"
import * as React from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Link, useParams } from "#orba/router"

import { StatusBadge } from "#orba/components/status-badge"
import { TypedConfirmDialog } from "#orba/components/typed-confirm-dialog"
import { Button } from "#orba/components/ui/button"
import {
  Card,
  CardContent,
  CardHeader,
  CardTitle,
} from "#orba/components/ui/card"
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
} from "#orba/lib/capabilities"
import { importBusy } from "#orba/lib/import-queries"
import { errorText } from "#orba/lib/error-text"
import { formatDate, shortId } from "#orba/lib/format"
import type { PSP, PSPImport } from "#orck/wire"
import { MapButton, MapPriceDialog } from "#orba/pages/catalog/map-dialog"
import {
  defaultRecordsStatus,
  importKinds,
  importProgress,
  recordCount,
  recordKindLabel,
} from "./progress"
import {
  ProgressText,
  RECORD_STATES,
  Superseded,
  importDisplayStatus,
  importTitle,
  isBookImport,
  recordStates,
  ruleText,
  termsText,
  usePSPs,
  useSuccessor,
} from "./shared"

function titleCaseLabel(label: string): string {
  return label ? label.charAt(0).toUpperCase() + label.slice(1) : label
}

export function ImportDetailPage() {
  return useMerchantConfig() ? <ImportDetail /> : null
}

function ImportDetail() {
  const { id = "" } = useParams<"id">()
  const { importQueries } = useAdminServices()
  const psps = usePSPs()
  const { data: imp, error } = useQuery(importQueries.detail(id))
  const newer = useSuccessor(imp)
  if (error)
    return (
      <p role="alert" className="text-destructive">
        {error.message}
      </p>
    )
  if (!imp) return <p role="status">Loading…</p>
  const psp = psps.byId.get(imp.psp)
  const book = isBookImport(imp)
  const allKinds = importKinds(imp)
  const nonZeroKinds = allKinds.filter((kind) =>
    recordStates.some((state) => recordCount(imp, state, kind) > 0)
  )
  const visibleKinds = nonZeroKinds.length > 0 ? nonZeroKinds : allKinds
  const nonZeroStates = recordStates.filter((state) =>
    visibleKinds.some((kind) => recordCount(imp, state, kind) > 0)
  )
  const visibleStates = nonZeroStates.length > 0 ? nonZeroStates : recordStates
  const displayStatus = importDisplayStatus(imp)
  const reviewStatus = defaultRecordsStatus(imp)
  const showProgressBlock =
    imp.status === "failed" ||
    (displayStatus !== "applied" &&
      displayStatus !== "landed" &&
      displayStatus !== "catching_up")
  return (
    <div className="flex flex-col gap-5">
      <Link to="/ops/connections" className="text-sm underline">
        ← Connections
      </Link>
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div className="flex flex-col gap-1">
          <h1 className="flex items-center gap-2 text-xl font-semibold">
            {importTitle(psps.byId, imp)}
            <StatusBadge status={displayStatus} />
          </h1>
          <p className="text-sm text-muted-foreground">
            {"Started "}
            {formatDate(imp.created_at)}
            {imp.applied_at && (
              <>
                {book ? " · landed " : " · applied "}
                {formatDate(imp.applied_at)}
              </>
            )}
          </p>
        </div>
        {!book && (
          <ImportActions imp={imp} psp={psp} superseded={Boolean(newer)} />
        )}
      </div>
      {newer && <Superseded by={newer} />}
      {showProgressBlock && <Progress imp={imp} />}
      <Card>
        <CardHeader>
          <CardTitle className="text-base">Records</CardTitle>
        </CardHeader>
        <CardContent className="overflow-x-auto">
          <Table>
            <TableHeader>
              <TableRow className="hover:bg-transparent">
                <TableHead className="text-muted-foreground">Type</TableHead>
                {visibleStates.map((s) => (
                  <TableHead
                    key={s}
                    className="text-muted-foreground"
                    title={RECORD_STATES[s][1]}
                  >
                    {titleCaseLabel(RECORD_STATES[s][0])}
                  </TableHead>
                ))}
              </TableRow>
            </TableHeader>
            <TableBody>
              {visibleKinds.map((kind) => (
                <TableRow key={kind} data-kind={kind}>
                  <TableCell className="font-medium">
                    {titleCaseLabel(recordKindLabel(kind))}
                  </TableCell>
                  {visibleStates.map((state) => {
                    const n = recordCount(imp, state, kind)
                    return (
                      <TableCell
                        key={state}
                        data-state={state}
                        className="tabular-nums"
                      >
                        {n ? (
                          <Link
                            className="underline"
                            to={`/ops/connections/imports/${imp.id}/records?status=${state}&kind=${kind}`}
                          >
                            {n.toLocaleString()}
                          </Link>
                        ) : (
                          "0"
                        )}
                      </TableCell>
                    )
                  })}
                </TableRow>
              ))}
            </TableBody>
          </Table>
          <Link
            className="mt-3 inline-block text-sm underline"
            to={`/ops/connections/imports/${imp.id}/records?status=${reviewStatus}`}
          >
            Review records
          </Link>
        </CardContent>
      </Card>
      {psp && <Plans imp={imp} psp={psp} />}
      {!book && (
        <Card>
          <CardHeader>
            <CardTitle className="text-base">Linking rules</CardTitle>
          </CardHeader>
          <CardContent>
            <ol className="list-decimal pl-5 text-sm">
              {imp.rules.map((rule, i) => (
                <li key={i}>{ruleText(rule)}</li>
              ))}
            </ol>
            <p className="mt-2 text-xs text-muted-foreground">
              A manual link wins over every rule.
            </p>
          </CardContent>
        </Card>
      )}
    </div>
  )
}

function Progress({ imp }: { imp: PSPImport }) {
  const p = importProgress(imp)
  if (imp.status === "failed")
    return (
      <div
        role="alert"
        className="rounded-md border border-destructive/40 p-3 text-sm"
      >
        <p className="font-medium text-destructive">
          {imp.error_code ?? "failed"}: {imp.error}
        </p>
        {imp.error_code === "psp_credentials_rejected" && (
          <p className="mt-1">
            The provider refused this PSP's credentials. Correct them in{" "}
            <Link className="underline" to="/settings/psps">
              Settings › Payment providers
            </Link>
            , then pull again.
          </p>
        )}
        {imp.error_code === "pull_roster_implausible" && (
          <p className="mt-1">
            The provider listed far fewer live subscriptions than OpenRails
            holds, so nothing was staged. Check the PSP's account and pull
            again.
          </p>
        )}
        {imp.error_code === "psp_not_readable" && (
          <p className="mt-1">
            This PSP cannot be read: it is gone, or a credential the pull needs
            is not declared.
          </p>
        )}
      </div>
    )
  return (
    <div className="flex flex-col gap-1" data-testid="import-progress">
      <p className="text-sm">
        <ProgressText imp={imp} />
      </p>
      {p.phase === "history" && p.percent !== undefined && (
        <div className="h-1.5 w-full max-w-md rounded bg-muted">
          <div
            className="h-1.5 rounded bg-primary"
            style={{ width: `${p.percent}%` }}
          />
        </div>
      )}
    </div>
  )
}

// Plans are the provider prices the import's subscriptions name: each must
// map to a product before its subscriptions land.
function Plans({ imp, psp }: { imp: PSPImport; psp: PSP }) {
  const { importQueries } = useAdminServices()
  const canUpdate = useMerchantConfigUpdates()
  const [mapping, setMapping] = React.useState<string>()
  const planned = psp.rail === "nmi" || psp.rail === "stripe"
  const plansEnabled = planned && Boolean(imp.pulled_at)
  const plans = useQuery({
    ...importQueries.plans(imp.id, 500),
    enabled: plansEnabled,
  })
  if (!planned) return null
  const plansLoading =
    plansEnabled &&
    (plans.isPending ||
      plans.isLoading ||
      (!plans.data && plans.isFetching) ||
      (!plans.data && !plans.error))
  return (
    <Card>
      <CardHeader>
        <CardTitle className="text-base">
          Plans its subscriptions name
        </CardTitle>
      </CardHeader>
      <CardContent className="overflow-x-auto">
        {plans.error ? (
          <p role="alert" className="text-sm text-destructive">
            {errorText(plans.error).text}
          </p>
        ) : plansLoading ? (
          <p className="text-sm text-muted-foreground" role="status">
            Loading…
          </p>
        ) : !plans.data?.data.length ? (
          <p className="text-sm text-muted-foreground">
            No staged subscription names a plan.
          </p>
        ) : (
          <Table>
            <TableHeader>
              <TableRow className="hover:bg-transparent">
                {[
                  "Plan",
                  "Name",
                  "Terms",
                  "Subscriptions",
                  "Mapped to",
                  "",
                ].map((h, i) => (
                  <TableHead key={i} className="text-muted-foreground">
                    {h && h}
                  </TableHead>
                ))}
              </TableRow>
            </TableHeader>
            <TableBody>
              {plans.data.data.map((o) => (
                <TableRow key={o.ref} data-ref={o.ref}>
                  <TableCell className="font-mono text-xs">{o.ref}</TableCell>
                  <TableCell>{o.name ?? "—"}</TableCell>
                  <TableCell>{termsText(o.terms, psp.rail)}</TableCell>
                  <TableCell className="tabular-nums">
                    {o.subscriptions.toLocaleString()}
                  </TableCell>
                  <TableCell>
                    {o.price ? (
                      <Link
                        className="underline"
                        to={`/catalog/prices/${o.price}`}
                      >
                        {shortId(o.price, 14)}
                      </Link>
                    ) : (
                      "Unmapped"
                    )}
                  </TableCell>
                  <TableCell className="text-right">
                    {canUpdate && !o.price && (
                      <MapButton onClick={() => setMapping(o.ref)} />
                    )}
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        )}
      </CardContent>
      {mapping && (
        <MapPriceDialog
          psp={psp}
          priceRef={mapping}
          onClose={() => setMapping(undefined)}
        />
      )}
    </Card>
  )
}

// ImportActions re-links (after a mapped plan or a new customer) and applies.
// Apply lands only linked records and is refused while the import's job runs.
function ImportActions({
  imp,
  psp,
  superseded,
}: {
  imp: PSPImport
  psp?: PSP
  superseded: boolean
}) {
  const { importMutations, toast, toastApiError } = useAdminServices()
  const queryClient = useQueryClient()
  const canUpdate = useMerchantConfigUpdates()
  const relink = useMutation(importMutations.link(queryClient))
  const apply = useMutation(importMutations.apply(queryClient))
  const [confirming, setConfirming] = React.useState(false)
  if (!canUpdate) return null
  const ready =
    !superseded && (imp.status === "pulled" || imp.status === "applied")
  const again = imp.status === "applied"
  const word = psp?.key ?? imp.psp
  return (
    <div className="flex gap-2">
      <Button
        variant="outline"
        disabled={!ready || relink.isPending || importBusy(imp.status)}
        onClick={async () => {
          try {
            await relink.mutateAsync({ id: imp.id, params: {} })
            toast.success("Re-link requested")
          } catch (err) {
            toastApiError(err, "Re-link")
          }
        }}
      >
        Re-link
      </Button>
      <Button
        disabled={!ready || apply.isPending}
        onClick={() => setConfirming(true)}
      >
        {again ? "Apply again" : "Apply"}
      </Button>
      <TypedConfirmDialog
        open={confirming}
        onOpenChange={setConfirming}
        title={again ? "Apply again" : "Apply import"}
        description={`Lands the linked records as billing. ${recordCount(imp, "linked").toLocaleString()} linked; ${recordCount(imp, "blocked").toLocaleString()} blocked and ${(recordCount(imp, "unmatched") + recordCount(imp, "conflict")).toLocaleString()} unmatched or conflicting stay staged.`}
        confirmationWord={word}
        actionLabel={again ? "Apply again" : "Apply"}
        onConfirm={async () => {
          try {
            await apply.mutateAsync(imp.id)
            toast.success("Apply queued")
          } catch (err) {
            toastApiError(err, "Apply import")
          }
        }}
      />
    </div>
  )
}
