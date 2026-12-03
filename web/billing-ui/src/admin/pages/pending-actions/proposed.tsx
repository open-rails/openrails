import { AdminMessage, useAdminUI } from "#orck/admin/ui-context"
import { useAdminServices } from "#orck/admin/context"
import * as React from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Link, useSearchParams } from "#orck/admin/router"

import { CursorPager } from "#orck/admin/components/cursor-pager"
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
import { Input } from "#orck/admin/components/ui/input"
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
import type { ProposalFilter } from "#orck/admin/lib/api/endpoints"
import {
  useAdminUpdates,
  usePendingActionsUpdates,
} from "#orck/admin/lib/capabilities"
import { useUrlCursor } from "#orck/admin/lib/cursor-pages"
import { DIALOG_FORM } from "#orck/admin/lib/dialog-width"
import { errorText } from "#orck/admin/lib/error-text"
import { formatDate, shortId } from "#orck/admin/lib/format"
import { selectClass } from "#orck/admin/pages/imports/shared"
import type {
  Incident,
  ProposalChange,
  ProposalResult,
} from "#orck/client/generated/wire"

type Decision = "approve" | "deny"
type Kind = ProposalChange["kind"]
type Effect = keyof ProposalChange["effects"]

// What approving each kind does, in the merchant's words.
const KINDS: Record<Kind, string> = {
  record_charge: "Record a charge the provider made",
  record_refund: "Record a refund the provider made",
  adopt_subscription: "Record a renewal the provider charged",
  update_card: "Record the customer's new card",
  create_subscription: "Add the subscription",
  correct_subscription: "Correct the subscription's terms",
  cancel_subscription: "End the subscription",
  revoke_access: "Revoke access",
  cancel_provider_schedule: "Delete the provider's schedule",
  collect_skipped_renewal: "Collect a skipped renewal",
  refund_charge_after_cancel: "Refund a charge made after cancel",
}

// The kinds that only record what a provider did; approving any other
// cancels, revokes, refunds or changes a subscription, which also needs
// customer support's manage.
const RECORDS: ReadonlySet<Kind> = new Set<Kind>([
  "create_subscription",
  "record_charge",
  "record_refund",
  "adopt_subscription",
  "update_card",
])

const EFFECTS: Record<Effect, string> = {
  ends_access: "Ends access",
  moves_money: "Moves money",
  provider_write: "Writes to the provider",
}

const kindLabel = (f: Incident) =>
  f.change ? (KINDS[f.change.kind] ?? f.change.kind) : f.type

const effectsOf = (f: Incident) =>
  (Object.keys(EFFECTS) as Effect[]).filter((e) => f.change?.effects[e])

// A value of a change's from or to: a date as its day.
const shown = (value: unknown) =>
  typeof value === "string" && /^\d{4}-\d{2}-\d{2}T/.test(value)
    ? value.slice(0, 10)
    : typeof value === "object" && value !== null
      ? JSON.stringify(value)
      : String(value)

const summary = (state: Record<string, unknown> | null) =>
  state
    ? Object.entries(state)
        .filter(([, v]) => v !== null && v !== undefined && v !== "")
        .map(([k, v]) => `${k.replaceAll("_", " ")}: ${shown(v)}`)
        .join(", ")
    : ""

// ProposedChanges is every change OpenRails will not make without a person,
// paged on the server: what a read of the providers found. A person
// approves or denies them here, through the pending actions' decision.
export function ProposedChanges() {
  const { text, id: adminId } = useAdminUI()
  const { adminQueries } = useAdminServices()
  const canDecide = usePendingActionsUpdates()
  const customerWrites = useAdminUpdates()
  const approvable = (f: Incident) =>
    customerWrites || (!!f.change && RECORDS.has(f.change.kind))
  const [params, setParams] = useSearchParams()
  const paging = useUrlCursor(25, "proposals")
  const filter: ProposalFilter = params.get("proposals")
    ? { ids: params.get("proposals")! }
    : { kind: (params.get("proposal_kind") || undefined) as Kind | undefined }
  const { data, isPending, isFetching, error } = useQuery(
    adminQueries.proposals(filter, paging.size, paging.cursor || undefined)
  )
  const [selected, setSelected] = React.useState<Set<string>>(new Set())
  const [deciding, setDeciding] = React.useState<{
    decision: Decision
    proposals: Incident[]
  }>()
  const rows = data?.data ?? []
  const open = rows.filter((f) => !f.resolved_at)
  const chosen = open.filter((f) => selected.has(f.id))
  const setKind = (kind: string) => {
    const next = new URLSearchParams(params)
    if (kind) next.set("proposal_kind", kind)
    else next.delete("proposal_kind")
    next.delete("proposals_cursor")
    setParams(next)
    setSelected(new Set())
  }
  const toggle = (ids: string[], on: boolean) =>
    setSelected((prev) => {
      const next = new Set(prev)
      for (const id of ids) {
        if (on) next.add(id)
        else next.delete(id)
      }
      return next
    })
  const all = open.length > 0 && open.every((f) => selected.has(f.id))
  return (
    <section className="flex flex-col gap-3" data-testid="proposed-changes">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <h2 className="text-lg font-semibold">
            <AdminMessage id="Proposed changes" />
          </h2>
          <p className="text-sm text-muted-foreground">
            <AdminMessage id="What a read of your payment providers found that OpenRails will not change on its own. Nothing changes until someone approves it; a subscription it cannot confirm keeps its access." />
          </p>
          {filter.ids && (
            <Link className="text-sm underline" to="/ops/pending-actions">
              <AdminMessage id="Show every proposed change" />
            </Link>
          )}
        </div>
        {canDecide && (
          <div className="flex gap-2">
            <Button
              variant="outline"
              disabled={!chosen.length}
              onClick={() =>
                setDeciding({ decision: "deny", proposals: chosen })
              }
            >
              {text("Deny ")}
              {chosen.length}
            </Button>
            <Button
              disabled={!chosen.length || !chosen.every(approvable)}
              onClick={() =>
                setDeciding({ decision: "approve", proposals: chosen })
              }
            >
              {text("Approve ")}
              {chosen.length}
            </Button>
          </div>
        )}
      </div>
      {!filter.ids && (
        <div className="grid max-w-xs gap-1.5">
          <Label htmlFor={adminId("proposal-kind")}>
            <AdminMessage id="Change" />
          </Label>
          <select
            id={adminId("proposal-kind")}
            className={selectClass}
            value={filter.kind ?? ""}
            onChange={(e) => setKind(e.target.value)}
          >
            <option value="">{text("Every change")}</option>
            {(Object.entries(KINDS) as [Kind, string][]).map(([k, label]) => (
              <option key={k} value={k}>
                {text(label)}
              </option>
            ))}
          </select>
        </div>
      )}
      <div className="overflow-x-auto rounded-md border">
        <Table>
          <TableHeader>
            <TableRow className="hover:bg-transparent">
              <TableHead>
                {canDecide && open.length > 0 && (
                  <input
                    type="checkbox"
                    aria-label={text("Select the page")}
                    checked={all}
                    onChange={(e) =>
                      toggle(
                        open.map((f) => f.id),
                        e.target.checked
                      )
                    }
                  />
                )}
              </TableHead>
              {["Change", "Subscription", "Now", "After", "Found", "Why", ""].map(
                (h, i) => (
                  <TableHead key={i} className="text-muted-foreground">
                    {h && text(h)}
                  </TableHead>
                )
              )}
            </TableRow>
          </TableHeader>
          <TableBody>
            {error ? (
              <TableRow>
                <TableCell colSpan={8} className="text-destructive">
                  {text(errorText(error).text)}
                </TableCell>
              </TableRow>
            ) : isPending ? (
              <TableRow>
                <TableCell colSpan={8}>
                  <AdminMessage id="Loading…" />
                </TableCell>
              </TableRow>
            ) : !rows.length ? (
              <TableRow>
                <TableCell colSpan={8} className="text-muted-foreground">
                  <AdminMessage id="No change is proposed." />
                </TableCell>
              </TableRow>
            ) : (
              rows.map((f) => (
                <ProposalRow
                  key={f.id}
                  proposal={f}
                  canDecide={canDecide && !f.resolved_at}
                  canApprove={approvable(f)}
                  selected={selected.has(f.id)}
                  onToggle={(on) => toggle([f.id], on)}
                  onDecide={(decision) =>
                    setDeciding({ decision, proposals: [f] })
                  }
                />
              ))
            )}
          </TableBody>
        </Table>
      </div>
      {!filter.ids && (
        <CursorPager
          pages={paging}
          rows={rows.length}
          nextCursor={data?.next_cursor}
          busy={isFetching}
        />
      )}
      {deciding && (
        <DecideProposals
          decision={deciding.decision}
          proposals={deciding.proposals}
          onClose={(done) => {
            if (done) setSelected(new Set())
            setDeciding(undefined)
          }}
        />
      )}
    </section>
  )
}

function ProposalRow({
  proposal: f,
  canDecide,
  canApprove,
  selected,
  onToggle,
  onDecide,
}: {
  proposal: Incident
  canDecide: boolean
  canApprove: boolean
  selected: boolean
  onToggle: (on: boolean) => void
  onDecide: (decision: Decision) => void
}) {
  const { text } = useAdminUI()
  const c = f.change
  const subscription =
    c?.subject.type === "subscription" ? c.subject.id : undefined
  const evidence = (c?.evidence.provider ?? {}) as Record<string, unknown>
  return (
    <TableRow data-proposal={f.id}>
      <TableCell>
        {canDecide && (
          <input
            type="checkbox"
            aria-label={text("Select")}
            checked={selected}
            onChange={(e) => onToggle(e.target.checked)}
          />
        )}
      </TableCell>
      <TableCell className="text-xs">
        {text(kindLabel(f))}
        <span className="mt-1 flex flex-wrap gap-1">
          {effectsOf(f).map((e) => (
            <Badge
              key={e}
              variant="secondary"
              className="bg-held-surface text-held"
            >
              {text(EFFECTS[e])}
            </Badge>
          ))}
        </span>
      </TableCell>
      <TableCell className="font-mono text-xs">
        {subscription ? (
          <Link className="underline" to={`/subscriptions/${subscription}`}>
            {shortId(subscription, 13)}
          </Link>
        ) : (
          (c?.subject.id ?? f.item_key)
        )}
        {c?.customer_id && (
          <Link
            className="block text-muted-foreground underline"
            to={`/customers/${c.customer_id}`}
          >
            {shortId(c.customer_id, 13)}
          </Link>
        )}
      </TableCell>
      <TableCell className="max-w-64 text-xs [overflow-wrap:anywhere] whitespace-normal">
        {summary(c?.from ?? null) || "—"}
      </TableCell>
      <TableCell className="max-w-64 text-xs [overflow-wrap:anywhere] whitespace-normal">
        {summary(c?.to ?? null) || "—"}
      </TableCell>
      <TableCell className="text-xs">
        {c ? (
          <details>
            <summary>
              {[evidence.source ?? c.evidence.read, evidence.status]
                .filter(Boolean)
                .map(String)
                .join(" · ")}
              <span className="block text-muted-foreground">
                {formatDate(c.observed_at)}
              </span>
            </summary>
            <pre className="max-w-96 overflow-auto">
              {JSON.stringify(c.evidence.provider, null, 2)}
            </pre>
          </details>
        ) : (
          "—"
        )}
      </TableCell>
      <TableCell className="min-w-48 text-xs [overflow-wrap:anywhere] whitespace-normal">
        {f.action ?? f.fix}
      </TableCell>
      <TableCell className="text-right whitespace-nowrap">
        {canDecide && (
          <span className="inline-flex gap-2">
            <Button size="sm" variant="outline" onClick={() => onDecide("deny")}>
              <AdminMessage id="Deny" />
            </Button>
            {canApprove && (
              <Button size="sm" onClick={() => onDecide("approve")}>
                <AdminMessage id="Approve" />
              </Button>
            )}
          </span>
        )}
      </TableCell>
    </TableRow>
  )
}

// DecideProposals approves or denies proposals through the pending actions'
// decision, 100 a call: an approval applies each on its own, a denial
// dismisses it with the reason. Approving changes that end access, move
// money or write to a provider takes their count typed.
function DecideProposals({
  decision,
  proposals,
  onClose,
}: {
  decision: Decision
  proposals: Incident[]
  onClose: (done: boolean) => void
}) {
  const { text, id: adminId } = useAdminUI()
  const { toast, adminMutations } = useAdminServices()
  const queryClient = useQueryClient()
  const decide = useMutation(adminMutations.decidePendingActions(queryClient))
  const [reason, setReason] = React.useState("")
  const [typed, setTyped] = React.useState("")
  const trimmed = reason.trim()
  const approve = decision === "approve"
  const count = String(proposals.length)
  const weighty = approve
    ? proposals.filter((f) => effectsOf(f).length > 0).length
    : 0
  const ready = !!trimmed && (!weighty || typed === count)

  const submit = async () => {
    if (!ready) return
    const ids = proposals.map((f) => f.id)
    const results: ProposalResult[] = []
    try {
      for (let i = 0; i < ids.length; i += 100) {
        const out = await decide.mutateAsync({
          decision,
          params: { proposals: ids.slice(i, i + 100), reason: trimmed },
        })
        results.push(...out.proposals)
      }
    } catch {
      return // shown from decide.error
    }
    const counted = (outcome: ProposalResult["outcome"]) =>
      results.filter((r) => r.outcome === outcome).length
    const done = counted(approve ? "approved" : "dismissed")
    const held = counted("held")
    const superseded = counted("superseded")
    const failed = counted("failed")
    const description = [
      held &&
        `${held}${text(" held: turn on destructive actions in Settings to approve ends")}`,
      superseded &&
        `${superseded}${text(" superseded: the subscription or what the provider said has changed since")}`,
      failed && `${failed}${text(" failed: see each change's notes")}`,
    ]
      .filter(Boolean)
      .join("; ")
    const line = `${text(approve ? "Approved " : "Denied ")}${done}`
    if (done) toast.success(line, { description: description || undefined })
    else
      toast.warning(text("Nothing was decided"), {
        description: description || undefined,
      })
    onClose(true)
  }

  return (
    <Dialog
      open
      onOpenChange={(o) => !o && !decide.isPending && onClose(false)}
    >
      <DialogContent className={DIALOG_FORM}>
        <DialogHeader>
          <DialogTitle>
            {text(approve ? "Approve " : "Deny ")}
            {count}
            {text(proposals.length === 1 ? " change" : " changes")}
          </DialogTitle>
          <DialogDescription>
            {approve
              ? text(
                  "Each change applies on its own, if what it rests on has not moved since. An end or an access change waits while destructive actions are off. The approval run records the outcome."
                )
              : text(
                  "A denied change closes with your reason; a later read raises it again only on other evidence."
                )}
          </DialogDescription>
        </DialogHeader>
        {weighty > 0 && (
          <p className="text-sm text-held">
            {weighty}
            {text(" of them end access, move money or write to a provider.")}
          </p>
        )}
        <form
          id={adminId("decide-proposals")}
          className="grid gap-3"
          onSubmit={(event) => {
            event.preventDefault()
            void submit()
          }}
        >
          <div className="grid gap-1.5">
            <Label htmlFor={adminId("decide-proposals-reason")}>
              <AdminMessage id="Reason (required)" />
            </Label>
            <Textarea
              id={adminId("decide-proposals-reason")}
              value={reason}
              maxLength={1024}
              onChange={(event) => setReason(event.target.value)}
            />
          </div>
          {weighty > 0 && (
            <div className="grid gap-1.5">
              <Label htmlFor={adminId("decide-proposals-count")}>
                {text("Type ")}
                <span className="font-semibold">{count}</span>
                {text(" to confirm")}
              </Label>
              <Input
                id={adminId("decide-proposals-count")}
                value={typed}
                autoComplete="off"
                onChange={(e) => setTyped(e.target.value)}
              />
            </div>
          )}
        </form>
        {decide.error && (
          <p role="alert" className="text-sm text-destructive">
            {decide.error instanceof ApiError &&
            decide.error.code === "person_required"
              ? text(
                  "Approvals and denials need a signed-in person: an API key or service token cannot decide them."
                )
              : text(errorText(decide.error).text)}
          </p>
        )}
        <DialogFooter>
          <Button
            variant="outline"
            disabled={decide.isPending}
            onClick={() => onClose(false)}
          >
            <AdminMessage id="Cancel" />
          </Button>
          <Button
            type="submit"
            form={adminId("decide-proposals")}
            variant={approve ? "default" : "destructive"}
            disabled={!ready || decide.isPending}
          >
            {decide.isPending
              ? text("Working…")
              : text(approve ? "Approve" : "Deny")}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
