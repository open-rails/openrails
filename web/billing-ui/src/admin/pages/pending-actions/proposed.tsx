import { AdminMessage, useAdminUI } from "#orck/admin/ui-context"
import { useAdminServices } from "#orck/admin/context"
import * as React from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Link } from "#orck/admin/router"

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
import { usePendingActionsUpdates } from "#orck/admin/lib/capabilities"
import { DIALOG_FORM } from "#orck/admin/lib/dialog-width"
import { errorText } from "#orck/admin/lib/error-text"
import { formatDate, shortId } from "#orck/admin/lib/format"
import type { Finding, ProposalResult } from "#orck/client/generated/wire"

type Decision = "approve" | "deny"

const KINDS: Record<string, string> = {
  cancel_subscription: "End the subscription",
  correct_subscription: "Correct its paid-through",
  cancel_provider_schedule: "Delete the provider schedule",
  revoke_access: "Revoke access",
}

const day = (value: unknown) =>
  typeof value === "string" && value ? value.slice(0, 10) : "—"

const subjectOf = (f: Finding) =>
  f.change?.subject.type === "subscription" ? f.change.subject.id : null

// ProposedChanges is the proposals a by-id read of the providers raised (an
// access report's ends and access changes, an imported end's schedule
// delete): a person approves or denies each here, as the proposals page does.
export function ProposedChanges() {
  const { text } = useAdminUI()
  const { adminQueries } = useAdminServices()
  const canDecide = usePendingActionsUpdates()
  const { data, isPending, error } = useQuery(
    adminQueries.verificationProposals()
  )
  const [selected, setSelected] = React.useState<Set<string>>(new Set())
  const [deciding, setDeciding] = React.useState<{
    decision: Decision
    ids: string[]
  }>()
  const proposals = (data?.data ?? []).filter((f) => f.change)
  const toggle = (id: string, on: boolean) =>
    setSelected((prev) => {
      const next = new Set(prev)
      if (on) next.add(id)
      else next.delete(id)
      return next
    })
  const chosen = proposals.filter((f) => selected.has(f.id)).map((f) => f.id)
  return (
    <section className="flex flex-col gap-3">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <h2 className="text-lg font-semibold">
            <AdminMessage id="Proposed changes" />
          </h2>
          <p className="text-sm text-muted-foreground">
            <AdminMessage id="What a read of the providers found, such as the access report's ends and access changes. Nothing changes until a person approves it; unverified subscriptions keep their access." />
          </p>
          <Link className="text-sm underline" to="/ops/access-report">
            <AdminMessage id="Open the access report" />
          </Link>
        </div>
        {canDecide && (
          <div className="flex gap-2">
            <Button
              variant="outline"
              disabled={!chosen.length}
              onClick={() => setDeciding({ decision: "deny", ids: chosen })}
            >
              {text("Deny ")}
              {chosen.length}
            </Button>
            <Button
              disabled={!chosen.length}
              onClick={() => setDeciding({ decision: "approve", ids: chosen })}
            >
              {text("Approve ")}
              {chosen.length}
            </Button>
          </div>
        )}
      </div>
      <div className="overflow-x-auto rounded-md border">
        <Table>
          <TableHeader>
            <TableRow className="hover:bg-transparent">
              {[
                "",
                "Change",
                "Subscription",
                "From",
                "To",
                "Evidence",
                "Why",
                "",
              ].map((h, i) => (
                <TableHead key={i} className="text-muted-foreground">
                  {h && text(h)}
                </TableHead>
              ))}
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
            ) : !proposals.length ? (
              <TableRow>
                <TableCell colSpan={8} className="text-muted-foreground">
                  <AdminMessage id="No change is proposed." />
                </TableCell>
              </TableRow>
            ) : (
              proposals.map((f) => {
                const c = f.change!
                const subscription = subjectOf(f)
                const evidence = (c.evidence.provider ?? {}) as Record<
                  string,
                  unknown
                >
                return (
                  <TableRow key={f.id} data-proposal={f.id}>
                    <TableCell>
                      {canDecide && (
                        <input
                          type="checkbox"
                          aria-label={text("Select")}
                          checked={selected.has(f.id)}
                          onChange={(e) => toggle(f.id, e.target.checked)}
                        />
                      )}
                    </TableCell>
                    <TableCell className="text-xs">
                      {text(KINDS[c.kind] ?? c.kind)}
                      <span className="block font-mono text-muted-foreground">
                        {shortId(f.id, 16)}
                      </span>
                    </TableCell>
                    <TableCell className="font-mono text-xs">
                      {subscription ? (
                        <Link
                          className="underline"
                          to={`/subscriptions/${subscription}`}
                        >
                          {shortId(subscription, 13)}
                        </Link>
                      ) : (
                        c.subject.id
                      )}
                      {c.customer_id && (
                        <Link
                          className="block text-muted-foreground underline"
                          to={`/customers/${c.customer_id}`}
                        >
                          {shortId(c.customer_id, 13)}
                        </Link>
                      )}
                    </TableCell>
                    <TableCell className="text-xs">
                      {String(c.from?.status ?? "—")}
                      <span className="block">
                        {text("Access through ")}
                        {day(
                          c.from?.access_through ??
                            c.from?.current_period_ends_at
                        )}
                      </span>
                    </TableCell>
                    <TableCell className="text-xs">
                      {String(c.to?.status ?? "—")}
                      {c.to?.access_ends_at !== undefined && (
                        <span className="block">
                          {text("Access to ")}
                          {day(c.to.access_ends_at)}
                        </span>
                      )}
                    </TableCell>
                    <TableCell className="text-xs">
                      {String(evidence.source ?? c.evidence.read)} ·{" "}
                      {String(evidence.status ?? "")}
                      {typeof evidence.object_id === "string" && (
                        <span className="block font-mono text-muted-foreground">
                          {evidence.object_id}
                        </span>
                      )}
                      <span className="block text-muted-foreground">
                        {text("Read ")}
                        {formatDate(c.observed_at)}
                      </span>
                    </TableCell>
                    <TableCell className="min-w-48 text-xs [overflow-wrap:anywhere] whitespace-normal">
                      {f.recommended_action ?? "—"}
                    </TableCell>
                    <TableCell className="text-right whitespace-nowrap">
                      {canDecide && (
                        <span className="inline-flex gap-2">
                          <Button
                            size="sm"
                            variant="outline"
                            onClick={() =>
                              setDeciding({ decision: "deny", ids: [f.id] })
                            }
                          >
                            <AdminMessage id="Deny" />
                          </Button>
                          <Button
                            size="sm"
                            onClick={() =>
                              setDeciding({ decision: "approve", ids: [f.id] })
                            }
                          >
                            <AdminMessage id="Approve" />
                          </Button>
                        </span>
                      )}
                    </TableCell>
                  </TableRow>
                )
              })
            )}
          </TableBody>
        </Table>
      </div>
      {deciding && (
        <DecideProposals
          decision={deciding.decision}
          ids={deciding.ids}
          onClose={(done) => {
            if (done) setSelected(new Set())
            setDeciding(undefined)
          }}
        />
      )}
    </section>
  )
}

// DecideProposals approves or denies proposals through the pending actions'
// decision, 100 a call: an approval applies each as the proposals page does,
// a denial dismisses it with the reason.
function DecideProposals({
  decision,
  ids,
  onClose,
}: {
  decision: Decision
  ids: string[]
  onClose: (done: boolean) => void
}) {
  const { text, id: adminId } = useAdminUI()
  const { toast, adminMutations } = useAdminServices()
  const queryClient = useQueryClient()
  const decide = useMutation(adminMutations.decidePendingActions(queryClient))
  const [reason, setReason] = React.useState("")
  const trimmed = reason.trim()
  const approve = decision === "approve"

  const submit = async () => {
    if (!trimmed) return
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
    const count = (outcome: ProposalResult["outcome"]) =>
      results.filter((r) => r.outcome === outcome).length
    const done = count(approve ? "approved" : "dismissed")
    const held = count("held")
    const superseded = count("superseded")
    const description = [
      held &&
        `${held}${text(" held: arm destructive actions to approve ends")}`,
      superseded &&
        `${superseded}${text(" superseded: the subscription or its evidence moved")}`,
    ]
      .filter(Boolean)
      .join("; ")
    const summary = `${text(approve ? "Approved " : "Denied ")}${done}`
    if (done) toast.success(summary, { description: description || undefined })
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
            {ids.length}
            {text(ids.length === 1 ? " change" : " changes")}
          </DialogTitle>
          <DialogDescription>
            {approve
              ? text(
                  "Each change applies in its own transaction under one approval run, which `openrails undo-run` reverses. An end or an access change waits while destructive actions are disarmed, and evidence older than seven days is superseded."
                )
              : text(
                  "A denied change is dismissed with your reason; a later read raises it again only on other evidence."
                )}
          </DialogDescription>
        </DialogHeader>
        <form
          id={adminId("decide-proposals")}
          className="grid gap-1.5"
          onSubmit={(event) => {
            event.preventDefault()
            void submit()
          }}
        >
          <Label htmlFor={adminId("decide-proposals-reason")}>
            <AdminMessage id="Reason (required)" />
          </Label>
          <Textarea
            id={adminId("decide-proposals-reason")}
            value={reason}
            maxLength={1024}
            onChange={(event) => setReason(event.target.value)}
          />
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
            disabled={!trimmed || decide.isPending}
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
