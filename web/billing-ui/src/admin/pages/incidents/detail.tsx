import * as React from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"

import { CursorPager } from "#orck/admin/components/cursor-pager"
import { MissingRecord } from "#orck/admin/components/missing-record"
import { Badge } from "#orck/admin/components/ui/badge"
import { Button } from "#orck/admin/components/ui/button"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "#orck/admin/components/ui/dialog"
import { Label } from "#orck/admin/components/ui/label"
import { Textarea } from "#orck/admin/components/ui/textarea"
import { useAdminServices } from "#orck/admin/context"
import {
  useAdminUpdates,
  useCatalogWrites,
  useDeploymentIncidentUpdates,
  useMerchantConfig,
  useMerchantConfigUpdates,
  usePendingActionsUpdates,
} from "#orck/admin/lib/capabilities"
import { useCursorPages } from "#orck/admin/lib/cursor-pages"
import { DIALOG_FORM } from "#orck/admin/lib/dialog-width"
import { formatDate, formatNativeAmount, isAmount } from "#orck/admin/lib/format"
import { Link, useParams } from "#orck/admin/router"
import { AdminMessage, useAdminUI } from "#orck/admin/ui-context"
import type {
  Incident,
  IncidentActionDone,
  IncidentItem,
} from "#orck/client/generated/wire"

import { IncidentBadges } from "./badges"
import {
  ACTIONS,
  actionGrant,
  actionLabel,
  holdAction,
  holdActions,
  kept,
  personReset,
  recordPath,
  severityTone,
  unmappedPrice,
  type ActionGrant,
} from "./model"

export function IncidentDetailPage() {
  return useMerchantConfig() ? <IncidentDetail /> : null
}

// IncidentDetail is one incident: what OpenRails saw, who fixes it, the
// records it is about, and what a person does about it. Notices link here.
function IncidentDetail() {
  const { id = "" } = useParams()
  const { adminQueries } = useAdminServices()
  const { text } = useAdminUI()
  const {
    data: incident,
    isPending,
    error,
  } = useQuery(adminQueries.incident(id))
  if (isPending)
    return (
      <p className="text-sm text-muted-foreground">
        <AdminMessage id={"Loading…"} />
      </p>
    )
  if (!incident)
    return (
      <MissingRecord
        title="Incident not found"
        error={error}
        back="/ops/incidents"
        backLabel="Incidents"
      />
    )
  const facts: [string, React.ReactNode][] = [
    ["Opened", formatDate(incident.opened_at)],
    ["Last seen", formatDate(incident.last_seen_at)],
    ["Open records", incident.open_items],
  ]
  if (incident.items_dropped > 0)
    facts.push(["Not kept past its cap", incident.items_dropped])
  if (incident.hold) facts.push(["Holds", incident.hold])
  if (incident.expires_at)
    facts.push(["Ends by itself", formatDate(incident.expires_at)])
  if (incident.acknowledged_at)
    facts.push([
      "Acknowledged",
      `${formatDate(incident.acknowledged_at)} · ${incident.acknowledged_by ?? ""}`,
    ])
  if (incident.snoozed_until)
    facts.push(["Snoozed until", formatDate(incident.snoozed_until)])
  if (incident.resolved_at)
    facts.push([
      incident.state === "dismissed" ? "Dismissed" : "Resolved",
      `${formatDate(incident.resolved_at)} · ${incident.resolved_by ?? "OpenRails"}`,
    ])
  if (incident.reason) facts.push(["Reason", incident.reason])

  return (
    <div className="flex flex-col gap-5" data-incident={incident.id}>
      <Link
        to={
          incident.deployment
            ? "/ops/incidents?scope=deployment"
            : "/ops/incidents"
        }
        className="text-sm underline"
      >
        <AdminMessage id={"← Incidents"} />
      </Link>
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div className="grid min-w-0 gap-2">
          <div className="flex flex-wrap items-center gap-2">
            <Badge
              variant="secondary"
              className={severityTone[incident.severity] ?? ""}
            >
              {text(incident.severity)}
            </Badge>
            <h1 className="text-2xl font-semibold tracking-tight">
              {incident.label}
            </h1>
          </div>
          <p className="text-xs [overflow-wrap:anywhere] text-muted-foreground">
            {[
              incident.type,
              incident.subject,
              incident.provider,
              incident.psp_id,
            ]
              .filter(Boolean)
              .join(" · ")}
          </p>
          <IncidentBadges incident={incident} />
        </div>
        <IncidentControls incident={incident} />
      </div>
      <section className="grid max-w-prose gap-1 text-sm">
        <p data-testid="incident-fix">{incident.fix}</p>
        {incident.action && (
          <p className="[overflow-wrap:anywhere] text-muted-foreground">
            {incident.action}
          </p>
        )}
      </section>
      <dl className="grid grid-cols-2 gap-3 text-sm sm:grid-cols-3">
        {facts.map(([label, value]) => (
          <div key={label}>
            <dt className="text-muted-foreground">{text(label)}</dt>
            <dd className="[overflow-wrap:anywhere]">{value}</dd>
          </div>
        ))}
      </dl>
      {incident.evidence && Object.keys(incident.evidence).length > 0 && (
        <section className="grid gap-2" data-testid="incident-evidence">
          <h2 className="text-sm font-medium">
            <AdminMessage id={"What OpenRails saw"} />
          </h2>
          <Body value={incident.evidence} />
        </section>
      )}
      <IncidentItems incident={incident} />
    </div>
  )
}

// useIncidentUpdates reports whether the caller acknowledges, snoozes,
// dismisses and resolves the incident: a merchant's with configuration's
// manage, the deployment's with its root: twin.
function useIncidentUpdates(incident: Incident): boolean {
  const merchant = useMerchantConfigUpdates()
  const deployment = useDeploymentIncidentUpdates()
  return incident.deployment ? deployment : merchant
}

// useActionGrant reports whether the caller may approve an action: the
// incident route's configuration manage and the action's own permission.
function useActionGrant(): (action: string) => boolean {
  const config = useMerchantConfigUpdates()
  const grants: Record<ActionGrant, boolean> = {
    config,
    customer: useAdminUpdates(),
    pending: usePendingActionsUpdates(),
  }
  return (action) => config && grants[actionGrant(action)]
}

type Asked =
  | { kind: "action"; action: string; item?: IncidentItem }
  | { kind: "dismiss"; item?: IncidentItem }
  | { kind: "resolve" }

// IncidentControls is what a person does with the incident as a whole:
// acknowledge, snooze, a hold's release or discard, dismiss with why, or
// resolve. Kept
// provider facts are decided item by item, or placed by fixing their cause
// (an unmapped price is mapped in the catalog). A hold lifts when its cause
// clears, but for a breaker trip or an erasure hold, which a person resolves.
function IncidentControls({ incident: f }: { incident: Incident }) {
  const { text } = useAdminUI()
  const { adminMutations, toast, toastApiError } = useAdminServices()
  const queryClient = useQueryClient()
  const canUpdate = useIncidentUpdates(f)
  const catalogWrites = useCatalogWrites()
  const may = useActionGrant()
  const acknowledge = useMutation(
    adminMutations.acknowledgeIncident(queryClient)
  )
  const snooze = useMutation(adminMutations.snoozeIncident(queryClient))
  const [asked, setAsked] = React.useState<Asked | null>(null)
  const open = f.state === "open"
  const busy = acknowledge.isPending || snooze.isPending
  const run = async (
    work: () => Promise<unknown>,
    done: string,
    failed: string
  ) => {
    try {
      await work()
      toast.success(text(done))
    } catch (err) {
      toastApiError(err, text(failed))
    }
  }
  const price = unmappedPrice(f)
  const held = holdActions(f).filter(may)
  const hold = Boolean(f.hold) && !personReset(f)
  const resolvable = canUpdate && !kept(f) && !hold && f.state !== "resolved"
  const dismissible = canUpdate && open && !kept(f) && !f.hold

  return (
    <div
      className="flex flex-wrap items-center justify-end gap-2"
      data-testid="incident-controls"
    >
      {canUpdate && open && !f.acknowledged_at && (
        <Button
          variant="outline"
          size="sm"
          disabled={busy}
          onClick={() =>
            void run(
              () => acknowledge.mutateAsync(f.id),
              "Acknowledged",
              "Acknowledge"
            )
          }
        >
          <AdminMessage id={"Acknowledge"} />
        </Button>
      )}
      {canUpdate && open && (
        <Button
          variant="outline"
          size="sm"
          disabled={busy}
          onClick={() => {
            const until = f.snoozed_until
              ? null
              : new Date(Date.now() + 24 * 60 * 60 * 1000).toISOString()
            void run(
              () => snooze.mutateAsync({ id: f.id, until }),
              until ? "Snoozed for a day" : "Woken",
              "Snooze"
            )
          }}
        >
          <AdminMessage id={f.snoozed_until ? "Wake" : "Snooze a day"} />
        </Button>
      )}
      {price && catalogWrites && (
        <Link
          className="text-sm underline"
          to={`/catalog?${new URLSearchParams({
            map: price,
            ...(f.psp_id ? { psp: f.psp_id } : {}),
          })}`}
        >
          <AdminMessage id={"Map in catalog"} />
        </Link>
      )}
      {hold && open && (
        <span className="text-xs text-muted-foreground">
          <AdminMessage id={"Lifts when its cause clears"} />
        </span>
      )}
      {held.map((action) => (
        <Button
          key={action}
          size="sm"
          variant={action === "release_held" ? "default" : "outline"}
          onClick={() => setAsked({ kind: "action", action })}
        >
          {text(actionLabel(action))}
        </Button>
      ))}
      {dismissible && (
        <Button
          variant="outline"
          size="sm"
          onClick={() => setAsked({ kind: "dismiss" })}
        >
          <AdminMessage id={"Dismiss"} />
        </Button>
      )}
      {resolvable && (
        <Button
          variant="outline"
          size="sm"
          onClick={() => setAsked({ kind: "resolve" })}
        >
          <AdminMessage id={"Resolve"} />
        </Button>
      )}
      {asked && (
        <AskedDialog
          incident={f}
          asked={asked}
          onClose={() => setAsked(null)}
        />
      )}
    </div>
  )
}

// IncidentItems pages the records the incident is about: the open ones while
// it is open, every one once it closed. Each open record offers the actions
// it takes now (its actions: none while approved work runs, again once it
// failed) and its dismissal.
function IncidentItems({ incident }: { incident: Incident }) {
  const { adminQueries } = useAdminServices()
  const { text } = useAdminUI()
  const canUpdate = useIncidentUpdates(incident)
  const may = useActionGrant()
  const open = incident.state === "open"
  const pages = useCursorPages(incident.id, 25)
  const { data, isPending, isFetching } = useQuery(
    adminQueries.incidentItems(
      incident.id,
      { limit: pages.size, cursor: pages.cursor },
      !open
    )
  )
  const [asked, setAsked] = React.useState<Asked | null>(null)
  const dismissible = canUpdate && open && !incident.hold
  const rows = data?.data ?? []
  return (
    <section className="grid gap-2" data-testid="incident-items">
      <h2 className="text-sm font-medium">
        <AdminMessage id={open ? "Open records" : "Records"} />
      </h2>
      {isPending ? (
        <p className="text-sm text-muted-foreground">
          <AdminMessage id={"Loading…"} />
        </p>
      ) : !rows.length ? (
        <p className="text-sm text-muted-foreground">
          <AdminMessage id={"No open records."} />
        </p>
      ) : (
        rows.map((item) => {
          const actions = item.actions.filter(may)
          return (
            <div
              key={item.key}
              data-item={item.key}
              className="grid gap-2 rounded-md border p-3"
            >
              <div className="flex flex-wrap items-start justify-between gap-2">
                <div className="grid min-w-0 gap-0.5">
                  <p className="font-mono text-xs [overflow-wrap:anywhere]">
                    {item.key}
                  </p>
                  <p className="text-xs text-muted-foreground">
                    {text("First seen ")}
                    {formatDate(item.first_seen_at)}
                    {text(" · last seen ")}
                    {formatDate(item.last_seen_at)}
                  </p>
                  <ItemState item={item} />
                </div>
                {!item.cleared_at && (actions.length > 0 || dismissible) && (
                  <div className="flex flex-wrap items-center gap-1">
                    {actions.map((action) => (
                      <Button
                        key={action}
                        size="sm"
                        variant="destructive"
                        onClick={() =>
                          setAsked({ kind: "action", action, item })
                        }
                      >
                        {text(actionLabel(action))}
                      </Button>
                    ))}
                    {dismissible && (
                      <Button
                        size="sm"
                        variant="ghost"
                        onClick={() => setAsked({ kind: "dismiss", item })}
                      >
                        <AdminMessage id={"Dismiss"} />
                      </Button>
                    )}
                  </div>
                )}
              </div>
              {item.body && Object.keys(item.body).length > 0 && (
                <Body value={item.body} />
              )}
            </div>
          )
        })
      )}
      <CursorPager
        pages={pages}
        rows={rows.length}
        nextCursor={data?.next_cursor}
        busy={isFetching}
      />
      {asked && (
        <AskedDialog
          incident={incident}
          asked={asked}
          onClose={() => setAsked(null)}
        />
      )}
    </section>
  )
}

// ItemState is what became of a record: dismissed, approved and waiting for
// its operations or failed (naming the operations that did not succeed), or
// cleared.
function ItemState({ item }: { item: IncidentItem }) {
  const { text } = useAdminUI()
  if (item.dismissed_at)
    return (
      <p className="text-xs" data-item-state="dismissed">
        {text("Dismissed by ")}
        {item.dismissed_by ?? "—"} · {formatDate(item.dismissed_at)}
      </p>
    )
  if (item.action)
    return (
      <>
        <p
          className={`text-xs ${item.action_failed ? "text-destructive" : ""}`}
          data-item-state={item.action_failed ? "failed" : "approved"}
        >
          {text(actionLabel(item.action))}
          {text(" approved by ")}
          {item.acted_by ?? "—"} · {formatDate(item.acted_at)}
          {!item.cleared_at &&
            text(
              !item.action_failed
                ? ": it clears once its operations have run."
                : item.actions.length
                  ? ": its work did not complete. Approve it again, or dismiss it."
                  : ": its work did not complete. Dismiss it once you have handled it."
            )}
        </p>
        {!item.cleared_at && item.failed_operation_ids.length > 0 && (
          <p
            className="text-xs [overflow-wrap:anywhere] text-destructive"
            data-testid="failed-operations"
          >
            {text("Did not succeed: ")}
            <span className="font-mono">
              {item.failed_operation_ids.join(", ")}
            </span>
          </p>
        )}
      </>
    )
  if (item.cleared_at)
    return (
      <p className="text-xs text-muted-foreground" data-item-state="cleared">
        {text("Cleared ")}
        {formatDate(item.cleared_at)}
      </p>
    )
  return null
}

// REASON_BYTES is the longest reason the server takes, in UTF-8 bytes.
const REASON_BYTES = 1024

// AskedDialog asks a person why before they approve an action, dismiss the
// incident or a record of it, or resolve it; an action first says what it
// does and shows the record it acts on, a hold's release or discard how many
// operations it holds.
function AskedDialog({
  incident: f,
  asked,
  onClose,
}: {
  incident: Incident
  asked: Asked
  onClose: () => void
}) {
  const { text, id: adminId } = useAdminUI()
  const { adminMutations, adminQueries, toast, toastApiError } =
    useAdminServices()
  const queryClient = useQueryClient()
  const acting = useMutation(adminMutations.actOnIncident(queryClient))
  const dismissal = useMutation(adminMutations.dismissIncident(queryClient))
  const resolution = useMutation(adminMutations.resolveIncident(queryClient))
  const provider =
    asked.kind === "action" && actionGrant(asked.action) !== "config"
  const { data: controls } = useQuery({
    ...adminQueries.merchantControls(),
    enabled: provider,
  })
  const [reason, setReason] = React.useState("")
  const trimmed = reason.trim()
  const busy = acting.isPending || dismissal.isPending || resolution.isPending
  // A hold's release or discard takes the count the person read.
  const holding = asked.kind === "action" && holdAction(asked.action)
  const count = Number(f.evidence?.operations ?? 0)
  const required = asked.kind !== "resolve" || Boolean(f.hold)

  const { title, description, confirm } =
    asked.kind === "action"
      ? {
          title: `${text(actionLabel(asked.action))}?`,
          description: text(ACTIONS[asked.action]?.does ?? ""),
          confirm: text(actionLabel(asked.action)),
        }
      : asked.kind === "dismiss"
        ? {
            title: text(asked.item ? "Dismiss record" : "Dismiss incident"),
            description: text(
              asked.item
                ? "It clears and is never raised again."
                : "It is told no more, and resolves when its records clear."
            ),
            confirm: text("Dismiss"),
          }
        : {
            title: text("Resolve incident"),
            description: text(
              f.hold
                ? "Resolving it releases what it holds."
                : "Mark it resolved once you have handled its cause. If OpenRails sees it again, it opens anew."
            ),
            confirm: text("Mark resolved"),
          }

  const submit = async () => {
    try {
      if (asked.kind === "action") {
        const result = await acting.mutateAsync({
          id: f.id,
          action: asked.action,
          reason: trimmed,
          items: asked.item ? [asked.item.key] : undefined,
          expect: holding ? count : undefined,
        })
        const outcome = outcomeText(result.done)
        const heading = `${text(actionLabel(asked.action))}: ${text(outcome.title)}`
        if (outcome.skipped)
          toast.warning(heading, { description: outcome.skipped })
        else toast.success(heading)
      } else if (asked.kind === "dismiss") {
        await dismissal.mutateAsync({
          id: f.id,
          reason: trimmed,
          item: asked.item?.key,
        })
        toast.success(
          text(asked.item ? "Record dismissed" : "Incident dismissed")
        )
      } else {
        await resolution.mutateAsync({
          id: f.id,
          reason: trimmed || undefined,
        })
        toast.success(text("Incident resolved"))
      }
      onClose()
    } catch (err) {
      toastApiError(err, title)
    }
  }

  return (
    <Dialog open onOpenChange={(o) => !o && !busy && onClose()}>
      <DialogContent className={DIALOG_FORM}>
        <DialogHeader>
          <DialogTitle>{title}</DialogTitle>
          <DialogDescription>
            {f.label}
            {asked.kind !== "resolve" && asked.item
              ? ` · ${asked.item.key}`
              : ""}
          </DialogDescription>
        </DialogHeader>
        <div className="grid gap-2 text-sm">
          <p>{description}</p>
          {holding && (
            <p className="font-medium" data-testid="held-count">
              {text("It holds ")}
              {count}
              {text(count === 1 ? " operation." : " operations.")}
            </p>
          )}
          {asked.kind === "action" &&
            asked.item?.body &&
            Object.keys(asked.item.body).length > 0 && (
              <div
                className="max-h-64 overflow-y-auto rounded-md border p-2"
                data-testid="action-record"
              >
                <Body value={asked.item.body} />
              </div>
            )}
          {provider && controls?.writes === "readonly" && (
            <p className="font-medium" data-testid="writes-note">
              <AdminMessage
                id={
                  "This merchant is read-only: its provider writes wait until writes are turned on."
                }
              />
            </p>
          )}
        </div>
        <div className="grid gap-1.5">
          <Label htmlFor={adminId("incident-reason")}>
            <AdminMessage id={required ? "Reason (required)" : "Reason"} />
          </Label>
          <Textarea
            id={adminId("incident-reason")}
            value={reason}
            onChange={(event) => {
              const next = event.target.value
              if (new TextEncoder().encode(next).length <= REASON_BYTES)
                setReason(next)
            }}
          />
        </div>
        <DialogFooter>
          <Button variant="outline" disabled={busy} onClick={onClose}>
            <AdminMessage id={"Cancel"} />
          </Button>
          <Button
            variant={asked.kind === "action" ? "destructive" : "default"}
            disabled={busy || (required && !trimmed)}
            onClick={() => void submit()}
          >
            {busy ? text("Working…") : confirm}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

// outcomeText says what an action did to the records it named: done, queued
// (a record clears once its operations run) or skipped, with why.
function outcomeText(done: IncidentActionDone[]) {
  const count = (o: IncidentActionDone["outcome"]) =>
    done.filter((d) => d.outcome === o).length
  const parts = [
    count("completed") && `${count("completed")} done`,
    count("queued") && `${count("queued")} queued`,
    count("skipped") && `${count("skipped")} skipped`,
  ].filter(Boolean)
  return {
    title: parts.join(", ") || "nothing to do",
    skipped: done
      .filter((d) => d.outcome === "skipped")
      .map((d) => `${d.key}: ${d.detail ?? "skipped"}`)
      .join("; "),
  }
}

// Body is a record's redacted body or an incident's evidence, as fields: an
// amount as money in its currency (a <prefix>_amount's <prefix>_currency
// beside it, else its object's currency, else the nearest enclosing one), a
// total by currency as money, an instant as a date, and a customer's,
// subscription's, payment's or invoice's id as a link to its page.
function Body({
  value,
  inherited = "",
}: {
  value: Record<string, unknown>
  inherited?: string
}) {
  const own = typeof value.currency === "string" ? value.currency : inherited
  const fields = Object.entries(value).filter(
    ([, v]) => v !== null && v !== "" && v !== undefined
  )
  return (
    <dl className="grid grid-cols-[minmax(6rem,auto)_1fr] gap-x-3 gap-y-0.5 text-xs">
      {fields.map(([name, v]) => {
        const sibling = name.endsWith("_amount")
          ? value[name.slice(0, -"amount".length) + "currency"]
          : undefined
        return (
          <React.Fragment key={name}>
            <dt className="text-muted-foreground">{name}</dt>
            <dd className="min-w-0 [overflow-wrap:anywhere]" data-field={name}>
              <Field
                name={name}
                value={v}
                currency={typeof sibling === "string" ? sibling : own}
                inherited={own}
              />
            </dd>
          </React.Fragment>
        )
      })}
    </dl>
  )
}

function Field({
  name,
  value,
  currency,
  inherited,
}: {
  name: string
  value: unknown
  currency: string
  inherited: string
}): React.ReactNode {
  if (Array.isArray(value))
    return value.length ? (
      <ol className="grid gap-1">
        {value.map((v, i) => (
          <li key={i} className="border-l pl-2">
            <Field
              name={name}
              value={v}
              currency={currency}
              inherited={inherited}
            />
          </li>
        ))}
      </ol>
    ) : (
      "—"
    )
  if (value && typeof value === "object") {
    const entries = value as Record<string, unknown>
    if (name === "totals" || name.endsWith("_totals"))
      return Object.entries(entries)
        .map(([c, amount]) => formatNativeAmount(String(amount), c))
        .join(" + ")
    return <Body value={entries} inherited={inherited} />
  }
  const text = String(value)
  if (currency && /(^|_)amount$/.test(name) && isAmount(text))
    return formatNativeAmount(text, currency)
  if (name.endsWith("_at")) return formatDate(text)
  const to = recordPath(name, text)
  if (to)
    return (
      <Link className="font-mono underline-offset-2 hover:underline" to={to}>
        {text}
      </Link>
    )
  return <span className="font-mono">{text}</span>
}
