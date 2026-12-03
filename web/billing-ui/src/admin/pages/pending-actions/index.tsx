import { AdminMessage, useAdminUI } from "#orck/admin/ui-context"
import { STAT_TILES_4 } from "#orck/admin/lib/tile-grids"
import { useAdminServices } from "#orck/admin/context"
import * as React from "react"
import { useQuery } from "@tanstack/react-query"
import { Link } from "#orck/admin/router"

import { statusLabel } from "#orck/admin/components/status-badge"
import { Badge } from "#orck/admin/components/ui/badge"
import {
  Card,
  CardContent,
  CardHeader,
  CardTitle,
} from "#orck/admin/components/ui/card"
import { Label } from "#orck/admin/components/ui/label"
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
  usePendingActions,
} from "#orck/admin/lib/capabilities"
import { errorText } from "#orck/admin/lib/error-text"
import {
  formatCard,
  formatDate,
  formatNativeAmount,
  shortId,
} from "#orck/admin/lib/format"
import { selectClass } from "#orck/admin/pages/imports/shared"
import type {
  Forecast,
  ForecastControls,
  ForecastItem,
} from "#orck/client/generated/wire"

type Category = ForecastItem["category"]
type Blocker = ForecastItem["blockers"][number]

const CATEGORIES: Record<Category, string> = {
  charge: "Charges",
  end: "Ends",
  provider_write: "Provider writes",
  message: "Messages",
  change: "Changes",
}

const openTone = "bg-settled-surface text-settled"
const heldTone = "bg-held-surface text-held"

const money = (amount: string | null, currency: string | null) =>
  amount !== null && currency ? formatNativeAmount(amount, currency) : "—"

export function PendingActionsPage() {
  return usePendingActions() ? <PendingActions /> : null
}

// PendingActions is the forecast of what OpenRails would do were the
// merchant's controls open, with the operations waiting for them; a hold's
// incident releases or discards what waits.
function PendingActions() {
  const { adminQueries } = useAdminServices()
  const config = useMerchantConfig()
  const { data: psps } = useQuery({ ...adminQueries.psps(), enabled: config })
  const forecast = useQuery(adminQueries.forecast())
  const psp = (id: string | null) =>
    id ? (psps?.data.find((p) => p.id === id)?.key ?? shortId(id, 12)) : "—"
  return (
    <div className="flex flex-col gap-4">
      <div>
        <h1 className="text-2xl font-semibold tracking-tight">
          <AdminMessage id="Pending actions" />
        </h1>
        <p className="text-sm text-muted-foreground">
          <AdminMessage id="What OpenRails would do were this merchant's controls open, and the provider operations waiting for them. A hold's incident releases or discards what waits." />
        </p>
      </div>
      {forecast.data && <Controls controls={forecast.data.controls} />}
      <ForecastSection
        forecast={forecast.data}
        loading={forecast.isPending}
        error={forecast.error}
        psp={psp}
      />
    </div>
  )
}

function Controls({ controls }: { controls: ForecastControls }) {
  const { text } = useAdminUI()
  const tone = (ok: boolean) => (ok ? openTone : heldTone)
  return (
    <Card>
      <CardHeader>
        <CardTitle className="text-sm">
          <AdminMessage id="Controls now" />
        </CardTitle>
      </CardHeader>
      <CardContent className="grid gap-2 text-sm">
        <div className="flex flex-wrap gap-2">
          <Badge
            variant="secondary"
            className={tone(controls.writes === "full")}
          >
            {text("Writes")}: {text(controls.writes)}
          </Badge>
          <Badge variant="secondary" className={tone(!controls.rebills_held)}>
            {text("Rebills")}:{" "}
            {text(controls.rebills_held ? "held" : "released")}
          </Badge>
          <Badge
            variant="secondary"
            className={tone(controls.destructive_armed)}
          >
            {text("Destructive actions")}:{" "}
            {text(controls.destructive_armed ? "armed" : "disarmed")}
          </Badge>
        </div>
        <p className="text-muted-foreground">
          <AdminMessage id="The forecast assumes writes full, rebills released and destructive actions armed." />
        </p>
        {controls.writes === "readonly" && (
          <p className="text-held">
            <AdminMessage id="Nothing runs under readonly writes. A released operation runs once writes are above readonly." />
          </p>
        )}
      </CardContent>
    </Card>
  )
}

function ForecastSection({
  forecast,
  loading,
  error,
  psp,
}: {
  forecast?: Forecast
  loading: boolean
  error: Error | null
  psp: (id: string | null) => string
}) {
  const { text, id: adminId } = useAdminUI()
  const [category, setCategory] = React.useState<Category | "">("")
  const items = (forecast?.items ?? []).filter(
    (i) => !category || i.category === category
  )
  return (
    <section className="flex flex-col gap-3">
      <div className="flex flex-wrap items-end justify-between gap-3">
        <div>
          <h2 className="text-lg font-semibold">
            <AdminMessage id="Forecast" />
          </h2>
          {forecast && (
            <p className="text-sm text-muted-foreground">
              {text("Nothing here has run. As of ")}
              {formatDate(forecast.at)}
            </p>
          )}
        </div>
        <div className="grid gap-1.5">
          <Label htmlFor={adminId("forecast-category")}>
            <AdminMessage id="Category" />
          </Label>
          <select
            id={adminId("forecast-category")}
            className={selectClass}
            value={category}
            onChange={(e) => setCategory(e.target.value as Category | "")}
          >
            <option value="">{text("All categories")}</option>
            {Object.entries(CATEGORIES).map(([value, label]) => (
              <option key={value} value={value}>
                {text(label)}
              </option>
            ))}
          </select>
        </div>
      </div>
      {forecast && forecast.totals.length > 0 && (
        <div className={STAT_TILES_4}>
          {forecast.totals.map((t) => (
            <Card key={`${t.category}-${t.currency ?? ""}`}>
              <CardHeader className="pb-1">
                <CardTitle className="text-xs font-normal text-muted-foreground uppercase">
                  {text(CATEGORIES[t.category])}
                  {t.currency && ` · ${t.currency}`}
                </CardTitle>
              </CardHeader>
              <CardContent>
                <p className="text-2xl font-semibold">{t.count}</p>
                {t.amount !== null && t.currency && (
                  <p className="text-sm text-muted-foreground tabular-nums">
                    {formatNativeAmount(t.amount, t.currency)}
                  </p>
                )}
              </CardContent>
            </Card>
          ))}
        </div>
      )}
      {error ? (
        <p role="alert" className="text-sm text-destructive">
          {text(errorText(error).text)}
        </p>
      ) : loading ? (
        <p role="status" className="text-sm text-muted-foreground">
          <AdminMessage id="Loading…" />
        </p>
      ) : !items.length ? (
        <p className="text-sm text-muted-foreground">
          <AdminMessage id="Nothing would happen." />
        </p>
      ) : (
        <div className="overflow-x-auto rounded-md border">
          <Table>
            <TableHeader>
              <TableRow className="hover:bg-transparent">
                {[
                  "When",
                  "Kind",
                  "Customer",
                  "Subscription",
                  "Amount",
                  "Method",
                  "PSP",
                  "Reason",
                  "Held",
                  "Blockers",
                ].map((h) => (
                  <TableHead key={h} className="text-muted-foreground">
                    {text(h)}
                  </TableHead>
                ))}
              </TableRow>
            </TableHeader>
            <TableBody>
              {items.map((it, i) => (
                <TableRow
                  key={`${it.intent ?? it.subscription_id ?? ""}-${it.kind}-${i}`}
                  data-category={it.category}
                  className={it.held ? "text-muted-foreground" : undefined}
                >
                  <TableCell className="whitespace-nowrap tabular-nums">
                    {formatDate(it.at)}
                  </TableCell>
                  <TableCell className="text-xs">
                    {it.kind}
                    {it.intent && (
                      <span className="block font-mono text-muted-foreground">
                        {shortId(it.intent, 16)}
                      </span>
                    )}
                  </TableCell>
                  <TableCell className="font-mono text-xs">
                    <RecordLink kind="customers" id={it.customer_id} />
                  </TableCell>
                  <TableCell className="font-mono text-xs">
                    <RecordLink kind="subscriptions" id={it.subscription_id} />
                  </TableCell>
                  <TableCell className="whitespace-nowrap tabular-nums">
                    {money(it.amount, it.currency)}
                  </TableCell>
                  <TableCell className="whitespace-nowrap">
                    {it.payment_method?.last4
                      ? formatCard(it.payment_method)
                      : it.payment_method?.wallet
                        ? shortId(it.payment_method.wallet, 10)
                        : "—"}
                  </TableCell>
                  <TableCell>
                    {it.psp_id ? psp(it.psp_id) : (it.rail ?? "—")}
                  </TableCell>
                  <TableCell className="min-w-48 text-xs [overflow-wrap:anywhere] whitespace-normal">
                    {it.reason}
                  </TableCell>
                  <TableCell className="min-w-40 text-xs [overflow-wrap:anywhere] whitespace-normal">
                    {it.held ? (
                      <>
                        <span className="font-medium">
                          {text("Would not happen")}
                        </span>
                        : {it.held}
                      </>
                    ) : (
                      "—"
                    )}
                  </TableCell>
                  <TableCell>
                    <Blockers blockers={it.blockers} />
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        </div>
      )}
    </section>
  )
}

function RecordLink({
  kind,
  id,
}: {
  kind: "customers" | "subscriptions"
  id: string | null
}) {
  if (!id) return "—"
  return (
    <Link className="underline" to={`/${kind}/${id}`}>
      {shortId(id, 13)}
    </Link>
  )
}

function Blockers({ blockers }: { blockers: Blocker[] }) {
  const { text } = useAdminUI()
  if (!blockers.length) return <span className="text-muted-foreground">—</span>
  return (
    <span className="flex flex-wrap gap-1">
      {blockers.map((b) => (
        <Badge key={b} variant="secondary" className={heldTone}>
          {text(statusLabel(b))}
        </Badge>
      ))}
    </span>
  )
}
