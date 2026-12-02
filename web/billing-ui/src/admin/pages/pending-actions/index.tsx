import { AdminMessage, useAdminUI } from "#orck/admin/ui-context"
import { STAT_TILES_4 } from "#orck/admin/lib/tile-grids"
import { useAdminServices } from "#orck/admin/context"
import * as React from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Link, useSearchParams } from "#orck/admin/router"

import { CursorPager } from "#orck/admin/components/cursor-pager"
import { StatusBadge, statusLabel } from "#orck/admin/components/status-badge"
import { Badge } from "#orck/admin/components/ui/badge"
import { Button } from "#orck/admin/components/ui/button"
import {
  Card,
  CardContent,
  CardHeader,
  CardTitle,
} from "#orck/admin/components/ui/card"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "#orck/admin/components/ui/dialog"
import { Label } from "#orck/admin/components/ui/label"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "#orck/admin/components/ui/table"
import { Textarea } from "#orck/admin/components/ui/textarea"
import { ApiError } from "#orck/admin/lib/api/client"
import {
  useMerchantConfig,
  usePendingActions,
  usePendingActionsUpdates,
} from "#orck/admin/lib/capabilities"
import { useUrlCursor } from "#orck/admin/lib/cursor-pages"
import { DIALOG_FORM } from "#orck/admin/lib/dialog-width"
import { errorText } from "#orck/admin/lib/error-text"
import {
  formatCard,
  formatDate,
  formatNativeAmount,
  shortId,
} from "#orck/admin/lib/format"
import { selectClass } from "#orck/admin/pages/imports/shared"
import { ProposedChanges } from "./proposed"
import type {
  Forecast,
  ForecastControls,
  ForecastItem,
  PendingAction,
  PendingActionFilter,
} from "#orck/client/generated/wire"

type Decision = "approve" | "deny"
type Category = ForecastItem["category"]
type Blocker = PendingAction["blockers"][number]

const CATEGORIES: Record<Category, string> = {
  charge: "Charges",
  end: "Ends",
  provider_write: "Provider writes",
  message: "Messages",
  change: "Changes",
}
const RAILS: NonNullable<PendingActionFilter["rail"]>[] = [
  "nmi",
  "stripe",
  "ccbill",
  "solana",
]
const ORIGINS: NonNullable<PendingActionFilter["origin"]>[] = [
  "system",
  "admin",
  "user",
  "provider",
]
const BLOCKERS: Blocker[] = [
  "writes_readonly",
  "writes_limited",
  "rebills_held",
  "destructive_disarmed",
]

const openTone = "bg-settled-surface text-settled"
const heldTone = "bg-held-surface text-held"

const money = (amount: string | null, currency: string | null) =>
  amount !== null && currency ? formatNativeAmount(amount, currency) : "—"

export function PendingActionsPage() {
  return usePendingActions() ? <PendingActions /> : null
}

// PendingActions is the merchant's one inbox of decisions: the changes a
// provider read proposes, the provider operations waiting to run, and the
// forecast of what would happen were its controls open.
function PendingActions() {
  const { adminQueries } = useAdminServices()
  const config = useMerchantConfig()
  const { data: psps } = useQuery({ ...adminQueries.psps(), enabled: config })
  const forecast = useQuery(adminQueries.forecast())
  const psp = (id: string | null) =>
    id ? (psps?.data.find((p) => p.id === id)?.key ?? shortId(id, 12)) : "—"
  // The types a queued operation can have are those the forecast lists.
  const types = [
    ...new Set(
      (forecast.data?.items ?? []).filter((i) => i.intent).map((i) => i.kind)
    ),
  ].sort()
  return (
    <div className="flex flex-col gap-4">
      <div>
        <h1 className="text-2xl font-semibold tracking-tight">
          <AdminMessage id="Pending actions" />
        </h1>
        <p className="text-sm text-muted-foreground">
          <AdminMessage id="Everything waiting for a person: the changes a read of your payment providers proposes, the provider operations waiting to run, and what OpenRails would do were this merchant's controls open." />
        </p>
      </div>
      {forecast.data && <Controls controls={forecast.data.controls} />}
      <ProposedChanges />
      <Queue types={types} psp={psp} />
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
            <AdminMessage id="Nothing runs under readonly writes. An approved action runs once writes are above readonly. Deny works now." />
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

// Queue is the provider operations that have not run, filtered by the URL.
function Queue({
  types,
  psp,
}: {
  types: string[]
  psp: (id: string | null) => string
}) {
  const { text, id: adminId } = useAdminUI()
  const { adminQueries } = useAdminServices()
  const canDecide = usePendingActionsUpdates()
  const [params, setParams] = useSearchParams()
  const approved = params.get("approved")
  const filter: PendingActionFilter = {
    type: params.get("type") || undefined,
    rail: (params.get("rail") || undefined) as PendingActionFilter["rail"],
    origin: (params.get("origin") ||
      undefined) as PendingActionFilter["origin"],
    blocker: (params.get("blocker") ||
      undefined) as PendingActionFilter["blocker"],
    approved:
      approved === "true" ? true : approved === "false" ? false : undefined,
  }
  const paging = useUrlCursor(50)
  const { data, isPending, isFetching } = useQuery(
    adminQueries.pendingActions(filter, paging.size, paging.cursor || undefined)
  )
  const [deciding, setDeciding] = React.useState<{
    decision: Decision
    action?: PendingAction
  }>()
  const set = (key: string, value: string) => {
    const next = new URLSearchParams(params)
    if (value) next.set(key, value)
    else next.delete(key)
    next.delete("cursor")
    setParams(next)
  }
  const select = (
    key: string,
    label: string,
    all: string,
    options: { value: string; label: string }[]
  ) => (
    <div className="grid gap-1.5">
      <Label htmlFor={adminId(`pending-${key}`)}>{text(label)}</Label>
      <select
        id={adminId(`pending-${key}`)}
        className={selectClass}
        value={params.get(key) ?? ""}
        onChange={(e) => set(key, e.target.value)}
      >
        <option value="">{text(all)}</option>
        {options.map((o) => (
          <option key={o.value} value={o.value}>
            {o.label}
          </option>
        ))}
      </select>
    </div>
  )
  const plain = (values: string[]) =>
    values.map((v) => ({ value: v, label: v }))
  const shownTypes =
    filter.type && !types.includes(filter.type)
      ? [...types, filter.type]
      : types
  return (
    <section className="flex flex-col gap-3">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <h2 className="text-lg font-semibold">
            <AdminMessage id="Queued operations" />
          </h2>
          <p className="text-sm text-muted-foreground">
            <AdminMessage id="Provider operations that have not run, oldest first." />
          </p>
        </div>
        {canDecide && (
          <div className="flex gap-2">
            <Button
              variant="outline"
              onClick={() => setDeciding({ decision: "deny" })}
            >
              <AdminMessage id="Deny all matching" />
            </Button>
            <Button onClick={() => setDeciding({ decision: "approve" })}>
              <AdminMessage id="Approve all matching" />
            </Button>
          </div>
        )}
      </div>
      <div className="grid items-end gap-3 md:grid-cols-5">
        {select("type", "Type", "All types", plain(shownTypes))}
        {select("rail", "Rail", "All rails", plain(RAILS))}
        {select("origin", "Origin", "All origins", plain(ORIGINS))}
        {select(
          "blocker",
          "Blocker",
          "Any blocker",
          BLOCKERS.map((b) => ({ value: b, label: text(statusLabel(b)) }))
        )}
        {select("approved", "Approval", "Any", [
          { value: "true", label: text("Approved") },
          { value: "false", label: text("Not approved") },
        ])}
      </div>
      <div className="overflow-x-auto rounded-md border">
        <Table>
          <TableHeader>
            <TableRow className="hover:bg-transparent">
              {[
                "Operation",
                "Status",
                "Amount",
                "Customer",
                "Subscription",
                "Origin",
                "Blockers",
                "Next attempt",
                "Approved",
                "",
              ].map((h, i) => (
                <TableHead key={i} className="text-muted-foreground">
                  {h && text(h)}
                </TableHead>
              ))}
            </TableRow>
          </TableHeader>
          <TableBody>
            {isPending ? (
              <TableRow>
                <TableCell colSpan={10}>
                  <AdminMessage id="Loading…" />
                </TableCell>
              </TableRow>
            ) : !data?.data.length ? (
              <TableRow>
                <TableCell colSpan={10} className="text-muted-foreground">
                  <AdminMessage id="No provider operation is waiting." />
                </TableCell>
              </TableRow>
            ) : (
              data.data.map((a) => (
                <TableRow key={a.id} data-action={a.id}>
                  <TableCell className="text-xs">
                    {a.type}
                    <span className="block font-mono text-muted-foreground">
                      {shortId(a.id, 16)}
                    </span>
                    <span className="block text-muted-foreground">
                      {a.rail} · {psp(a.psp_id)}
                    </span>
                  </TableCell>
                  <TableCell className="text-xs">
                    <StatusBadge status={a.status} />
                    {a.last_failure_reason && (
                      <span className="block max-w-48 [overflow-wrap:anywhere] whitespace-normal text-muted-foreground">
                        {a.last_failure_reason}
                      </span>
                    )}
                  </TableCell>
                  <TableCell className="whitespace-nowrap tabular-nums">
                    {money(a.amount, a.currency)}
                  </TableCell>
                  <TableCell className="font-mono text-xs">
                    <RecordLink kind="customers" id={a.customer_id} />
                  </TableCell>
                  <TableCell className="font-mono text-xs">
                    <RecordLink kind="subscriptions" id={a.subscription_id} />
                  </TableCell>
                  <TableCell className="text-xs">
                    {a.origin}
                    {a.origin_reason && (
                      <span className="block text-muted-foreground">
                        {a.origin_reason}
                      </span>
                    )}
                  </TableCell>
                  <TableCell>
                    <Blockers blockers={a.blockers} />
                  </TableCell>
                  <TableCell className="whitespace-nowrap tabular-nums">
                    {formatDate(a.next_attempt_at)}
                  </TableCell>
                  <TableCell className="text-xs">
                    {a.approved_at ? (
                      <>
                        {a.approved_by}
                        <span className="block text-muted-foreground">
                          {formatDate(a.approved_at)}
                        </span>
                        {a.approval_reason && (
                          <span className="block text-muted-foreground">
                            {a.approval_reason}
                          </span>
                        )}
                      </>
                    ) : (
                      "—"
                    )}
                  </TableCell>
                  <TableCell className="text-right whitespace-nowrap">
                    {canDecide && (
                      <span className="inline-flex gap-2">
                        {a.deniable && (
                          <Button
                            size="sm"
                            variant="outline"
                            onClick={() =>
                              setDeciding({ decision: "deny", action: a })
                            }
                          >
                            <AdminMessage id="Deny" />
                          </Button>
                        )}
                        {a.approvable && (
                          <Button
                            size="sm"
                            onClick={() =>
                              setDeciding({ decision: "approve", action: a })
                            }
                          >
                            <AdminMessage id="Approve" />
                          </Button>
                        )}
                      </span>
                    )}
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
      {deciding && (
        <DecideDialog
          decision={deciding.decision}
          action={deciding.action}
          filter={filter}
          onClose={() => setDeciding(undefined)}
        />
      )}
    </section>
  )
}

// refusal says why a decision was refused, in staff words.
function refusal(error: unknown): string {
  if (error instanceof ApiError && error.code === "person_required")
    return "Approvals and denials need a signed-in person: an API key or service token cannot decide them."
  return errorText(error).text
}

// DecideDialog approves or denies one action, or every one the filter names:
// a dry run counts that set first, and the decision names the count, so a set
// that changed meanwhile is refused and counted again.
function DecideDialog({
  decision,
  action,
  filter,
  onClose,
}: {
  decision: Decision
  action?: PendingAction
  filter: PendingActionFilter
  onClose: () => void
}) {
  const { text, id: adminId } = useAdminUI()
  const { toast, adminMutations } = useAdminServices()
  const queryClient = useQueryClient()
  const decide = useMutation(adminMutations.decidePendingActions(queryClient))
  const [reason, setReason] = React.useState("")
  const [count, setCount] = React.useState<number>()
  const [moved, setMoved] = React.useState(false)
  const trimmed = reason.trim()
  const approve = decision === "approve"
  const counting = !action && count === undefined
  const title = action
    ? text(approve ? "Approve this action?" : "Deny this action?")
    : count === undefined
      ? text(approve ? "Approve all matching" : "Deny all matching")
      : `${text(approve ? "Approve " : "Deny ")}${count}${text(count === 1 ? " action" : " actions")}`

  const submit = async () => {
    if (!trimmed) return
    try {
      if (counting) {
        const dry = await decide.mutateAsync({
          decision,
          params: { filter, reason: trimmed, dry_run: true },
        })
        setCount(dry.decided.length)
        setMoved(false)
        return
      }
      const result = await decide.mutateAsync({
        decision,
        params: action
          ? { ids: [action.id], reason: trimmed }
          : { filter, expect: count, reason: trimmed },
      })
      const n = result.decided.length
      const left = result.skipped.length
      const summary = `${text(approve ? "Approved " : "Denied ")}${n}`
      const description = left
        ? `${left}${text(" left: not waiting, not the system's, approved before, or past their provider.")}`
        : undefined
      if (n) toast.success(summary, { description })
      else toast.warning(text("Nothing was decided"), { description })
      onClose()
    } catch (err) {
      if (err instanceof ApiError && err.code === "expected_count_mismatch") {
        const now = err.metadata?.count
        setCount(typeof now === "number" ? now : undefined)
        setMoved(true)
      }
      // anything else is shown from decide.error
    }
  }

  const mismatch =
    decide.error instanceof ApiError &&
    decide.error.code === "expected_count_mismatch"
  return (
    <Dialog open onOpenChange={(o) => !o && !decide.isPending && onClose()}>
      <DialogContent className={DIALOG_FORM}>
        <DialogHeader>
          <DialogTitle>{title}</DialogTitle>
          <DialogDescription>
            {approve
              ? text(
                  "An approved action becomes your request, recorded with your reason. Under limited writes it runs at once; under readonly it waits for writes above readonly; a destructive one still waits for destructive actions to be armed."
                )
              : text(
                  "A denied action is canceled before it reaches its provider, recorded with your reason. A renewal's collection is not denied."
                )}
          </DialogDescription>
        </DialogHeader>
        {action && (
          <p className="text-sm">
            {action.type} · {money(action.amount, action.currency)} ·{" "}
            <span className="font-mono text-xs">{action.id}</span>
          </p>
        )}
        {!action && count === 0 && (
          <p className="text-sm text-muted-foreground">
            {text(
              approve
                ? "No action in this filter can be approved."
                : "No action in this filter can be denied."
            )}
          </p>
        )}
        {moved && (
          <p role="alert" className="text-held text-sm">
            {text(
              "The set changed since it was counted. The list is reloaded: check it and confirm the new count."
            )}
          </p>
        )}
        <form
          id={adminId("decide-pending")}
          className="grid gap-1.5"
          onSubmit={(event) => {
            event.preventDefault()
            void submit()
          }}
        >
          <Label htmlFor={adminId("decide-pending-reason")}>
            <AdminMessage id="Reason (required)" />
          </Label>
          <Textarea
            id={adminId("decide-pending-reason")}
            value={reason}
            maxLength={1024}
            onChange={(event) => setReason(event.target.value)}
          />
        </form>
        {decide.error && !mismatch && (
          <p role="alert" className="text-sm text-destructive">
            {text(refusal(decide.error))}
          </p>
        )}
        <DialogFooter>
          <Button
            variant="outline"
            disabled={decide.isPending}
            onClick={onClose}
          >
            <AdminMessage id="Cancel" />
          </Button>
          <Button
            type="submit"
            form={adminId("decide-pending")}
            variant={counting || approve ? "default" : "destructive"}
            disabled={!trimmed || decide.isPending || count === 0}
          >
            {decide.isPending
              ? text("Working…")
              : counting
                ? text("Count actions")
                : action
                  ? text(approve ? "Approve" : "Deny")
                  : title}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
