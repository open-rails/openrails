import * as React from "react"
import { HugeiconsIcon } from "@hugeicons/react"
import { ArrowRight01Icon } from "@hugeicons/core-free-icons"
import { useQuery } from "@tanstack/react-query"

import { statusLabel } from "#orba/components/status-badge"
import { Badge } from "#orba/components/ui/badge"
import { Button } from "#orba/components/ui/button"
import {
  Card,
  CardAction,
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
import { useAdminServices } from "#orba/context"
import type { CausalExplanationNode } from "#orba/lib/api/types"
import { formatDate } from "#orba/lib/format"
import { cn } from "#orba/lib/utils"
import { copyTextToClipboard } from "#orba/pages/settings/psp-webhook-setup"

import { dunningStateLabel, primaryStatusLabel } from "./status"

const derivedStatusTones: Record<string, string> = {
  active: "bg-settled-surface text-settled",
  past_due: "bg-held-surface text-held",
  ended: "bg-inactive-surface text-inactive",
}

// SubscriptionExplain renders a collapsible, lazily fetched causal proof card
// explaining how a subscription's state derives from its primary facts.
export function SubscriptionExplain({
  subscriptionId,
}: {
  subscriptionId: string
}) {
  const { adminQueries } = useAdminServices()
  const [open, setOpen] = React.useState(false)
  const [copied, setCopied] = React.useState(false)
  const resetTimer = React.useRef<ReturnType<typeof setTimeout> | null>(null)

  React.useEffect(() => {
    return () => {
      if (resetTimer.current !== null) {
        clearTimeout(resetTimer.current)
      }
    }
  }, [])

  const { data, isPending, isFetching, error, refetch } = useQuery({
    ...adminQueries.subscriptionExplain(subscriptionId),
    enabled: open && Boolean(subscriptionId),
  })

  const handleCopyTree = async () => {
    if (!data?.formatted_tree) return
    const ok = await copyTextToClipboard(data.formatted_tree)
    if (resetTimer.current !== null) {
      clearTimeout(resetTimer.current)
      resetTimer.current = null
    }
    if (ok) {
      setCopied(true)
      resetTimer.current = setTimeout(() => {
        setCopied(false)
        resetTimer.current = null
      }, 2000)
    }
  }

  return (
    <Card data-section="explain">
      <CardHeader>
        <button
          type="button"
          aria-expanded={open}
          onClick={() => setOpen((v) => !v)}
          className="flex min-w-0 items-center gap-2 rounded-sm text-left outline-none focus-visible:ring-2 focus-visible:ring-ring/50"
        >
          <HugeiconsIcon
            icon={ArrowRight01Icon}
            className={cn(
              "size-4 shrink-0 text-muted-foreground transition-transform",
              open && "rotate-90"
            )}
          />
          <CardTitle className="text-sm">Causal proof</CardTitle>
          <span className="text-xs text-muted-foreground">Explain state</span>
        </button>
        {open && data && (
          <CardAction className="flex items-center gap-2">
            <Button
              variant="outline"
              size="sm"
              onClick={() => void handleCopyTree()}
            >
              {copied ? "Copied" : "Copy tree"}
            </Button>
          </CardAction>
        )}
      </CardHeader>

      {open && (
        <CardContent className="grid gap-4">
          {isPending && !data ? (
            <p className="text-sm text-muted-foreground">
              Evaluating causal proof…
            </p>
          ) : error && !data ? (
            <div className="flex flex-wrap items-center justify-between gap-2 rounded-md border border-failed/40 bg-failed-surface px-3 py-2 text-xs text-failed">
              <span>Could not evaluate causal proof for this subscription.</span>
              <Button
                variant="outline"
                size="sm"
                disabled={isFetching}
                onClick={() => void refetch()}
              >
                Retry
              </Button>
            </div>
          ) : data ? (
            <>
              <div
                className="flex flex-wrap items-center gap-x-3 gap-y-2 rounded-md border bg-muted/20 px-3 py-2.5 text-xs"
                data-explain-summary=""
              >
                <span className="flex items-center gap-1.5">
                  <span className="text-muted-foreground">Derived status</span>
                  <Badge
                    variant="secondary"
                    className={
                      derivedStatusTones[data.derived_status] ??
                      derivedStatusTones.ended
                    }
                  >
                    {primaryStatusLabel(data.derived_status)}
                    {data.dunning_state
                      ? ` · ${dunningStateLabel(data.dunning_state) ?? statusLabel(data.dunning_state)}`
                      : ""}
                  </Badge>
                </span>

                <Badge
                  variant="secondary"
                  className={
                    data.in_sync
                      ? "bg-settled-surface text-settled"
                      : "bg-held-surface text-held"
                  }
                  data-explain-sync={data.in_sync ? "in_sync" : "drift"}
                >
                  {data.in_sync ? "In sync" : "Drift detected"}
                </Badge>

                {!data.in_sync && data.stored_status !== data.derived_status && (
                  <span className="text-muted-foreground">
                    Stored: {primaryStatusLabel(data.stored_status)}
                  </span>
                )}

                <Badge
                  variant="secondary"
                  className={
                    data.invariant_error
                      ? "bg-failed-surface text-failed"
                      : "bg-settled-surface text-settled"
                  }
                  data-explain-invariants={
                    data.invariant_error ? "error" : "ok"
                  }
                >
                  {data.invariant_error
                    ? "Invariants: Failed"
                    : "Invariants: OK"}
                </Badge>

                {data.unverified_risk && (
                  <Badge
                    variant="secondary"
                    className="bg-held-surface text-held"
                  >
                    Unverified risk
                  </Badge>
                )}

                <span className="text-muted-foreground tabular-nums sm:ml-auto">
                  Evaluated {formatDate(data.evaluated_at)}
                </span>
              </div>

              {data.invariant_error && (
                <p
                  role="alert"
                  className="rounded-md border border-failed/40 bg-failed-surface px-3 py-2 font-mono text-xs text-failed"
                >
                  {data.invariant_error}
                </p>
              )}

              <div className="grid gap-2">
                <h3 className="text-xs font-medium text-muted-foreground">
                  Desired outbox intents
                </h3>
                {data.desired_intents.length === 0 ? (
                  <p className="text-xs text-muted-foreground">
                    No desired outbox intents.
                  </p>
                ) : (
                  <Table>
                    <TableHeader>
                      <TableRow className="hover:bg-transparent">
                        {["Kind", "Due", "Reason", "Idempotency key"].map(
                          (h) => (
                            <TableHead
                              key={h}
                              className="text-muted-foreground"
                            >
                              {h}
                            </TableHead>
                          )
                        )}
                      </TableRow>
                    </TableHeader>
                    <TableBody>
                      {data.desired_intents.map((intent) => (
                        <TableRow
                          key={`${intent.kind}:${intent.idempotency_key}`}
                        >
                          <TableCell>
                            <Badge variant="outline" className="font-mono">
                              {intent.kind}
                            </Badge>
                          </TableCell>
                          <TableCell className="tabular-nums">
                            {intent.due_at
                              ? formatDate(intent.due_at)
                              : "Immediate"}
                          </TableCell>
                          <TableCell className="text-muted-foreground">
                            {intent.reason || "—"}
                          </TableCell>
                          <TableCell className="font-mono text-xs text-muted-foreground">
                            {intent.idempotency_key}
                          </TableCell>
                        </TableRow>
                      ))}
                    </TableBody>
                  </Table>
                )}
              </div>

              <div className="grid gap-2" data-explain-tree="">
                <h3 className="text-xs font-medium text-muted-foreground">
                  Causal proof tree
                </h3>
                <ul className="grid gap-0.5 rounded-md border bg-background/60 p-2">
                  <CausalTreeNode node={data.explanation} depth={0} />
                </ul>
              </div>
            </>
          ) : null}
        </CardContent>
      )}
    </Card>
  )
}

function CausalTreeNode({
  node,
  depth,
}: {
  node: CausalExplanationNode
  depth: number
}) {
  const parents = node.parents ?? []
  const hasParents = parents.length > 0
  const [expanded, setExpanded] = React.useState(depth < 3)
  const isInput = node.kind === "input"

  const header = (
    <>
      <Badge
        variant="secondary"
        className={cn(
          "shrink-0 font-mono text-[11px]",
          isInput
            ? "bg-inactive-surface text-inactive"
            : "bg-settled-surface text-settled"
        )}
      >
        {node.kind}
      </Badge>
      <span className="font-mono text-xs font-medium text-foreground">
        {node.node}
      </span>
      <span className="text-[11px] text-muted-foreground tabular-nums">
        evals={node.eval_count}
      </span>
    </>
  )

  return (
    <li data-causal-node={node.node} data-causal-kind={node.kind}>
      <div className="flex min-h-7 flex-wrap items-baseline gap-x-2 gap-y-0.5 rounded-md px-1.5 py-1 hover:bg-muted/50">
        {hasParents ? (
          <button
            type="button"
            aria-expanded={expanded}
            onClick={() => setExpanded((v) => !v)}
            className="flex min-w-0 items-center gap-1.5 rounded-sm text-left outline-none focus-visible:ring-2 focus-visible:ring-ring/50"
          >
            <HugeiconsIcon
              icon={ArrowRight01Icon}
              className={cn(
                "size-3.5 shrink-0 text-muted-foreground transition-transform",
                expanded && "rotate-90"
              )}
            />
            {header}
          </button>
        ) : (
          <span className="flex min-w-0 items-center gap-1.5 pl-5">
            {header}
          </span>
        )}
        {node.summary && (
          <span className="min-w-0 [overflow-wrap:anywhere] font-mono text-xs text-muted-foreground">
            {node.summary}
          </span>
        )}
      </div>
      {hasParents && expanded && (
        <ul className="ml-[0.55rem] border-l pl-3">
          {parents.map((parent, idx) => (
            <CausalTreeNode
              key={`${parent.node}-${idx}`}
              node={parent}
              depth={depth + 1}
            />
          ))}
        </ul>
      )}
    </li>
  )
}
