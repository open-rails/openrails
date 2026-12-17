import * as React from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"

import { FormField } from "#orba/components/form-field"
import { Button } from "#orba/components/ui/button"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "#orba/components/ui/dialog"
import { Input } from "#orba/components/ui/input"
import { Textarea } from "#orba/components/ui/textarea"
import {
  Tooltip,
  TooltipContent,
  TooltipTrigger,
} from "#orba/components/ui/tooltip"
import { useAdminServices } from "#orba/context"
import {
  useAdminUpdates,
  useDeploymentIncidentUpdates,
  useMerchantConfigUpdates,
  usePendingActionsUpdates,
} from "#orba/lib/capabilities"
import { DIALOG_FORM } from "#orba/lib/dialog-width"
import { formatStoredAmount } from "#orba/lib/format"
import { useAdminUI } from "#orba/ui-context"
import type { Incident, IncidentActionDone, IncidentItem } from "#orck/wire"

import {
  actionDoes,
  actionGrant,
  actionLabel,
  actionSide,
  actionWritesProvider,
  holdAction,
  type ActionGrant,
} from "./model"
import {
  actionConfirmSummaryBullets,
  aggregateBlastRadius,
  extractFactsFromBody,
  formatBigIntTotals,
  formatBlastCreditAmount,
  formatBlastRefundAmount,
  formatZeroAmount,
  parsePositiveNativeBigInt,
  sanitizedRecord,
} from "./summary"

// REASON_BYTES is the longest reason the server takes, in UTF-8 bytes.
const REASON_BYTES = 1024

export type Asked =
  | {
      kind: "action"
      action: string
      item?: IncidentItem
      items?: IncidentItem[]
    }
  | { kind: "dismiss"; item?: IncidentItem }
  | { kind: "resolve" }

export function ActionButtonWithTooltip({
  hint,
  button,
}: {
  hint?: string
  button: React.ReactElement<React.ComponentProps<typeof Button>>
}) {
  if (!hint) return button
  const withTitle = React.cloneElement(button, { title: hint })
  return (
    <Tooltip>
      <TooltipTrigger render={withTitle} />
      <TooltipContent>{hint}</TooltipContent>
    </Tooltip>
  )
}

// useIncidentUpdates reports whether the caller acknowledges, snoozes,
// dismisses and resolves the incident: a merchant's with configuration's
// manage, the deployment's with its root: twin.
export function useIncidentUpdates(incident: Incident): boolean {
  const merchant = useMerchantConfigUpdates()
  const deployment = useDeploymentIncidentUpdates()
  return incident.deployment ? deployment : merchant
}

// useActionGrant reports whether the caller may approve an action: the
// incident route's configuration manage and the action's own permission.
export function useActionGrant(): (action: string) => boolean {
  const config = useMerchantConfigUpdates()
  const grants: Record<ActionGrant, boolean> = {
    customer: useAdminUpdates(),
    pending: usePendingActionsUpdates(),
  }
  return (action) => config && grants[actionGrant(action)]
}

export function CreditTakeoverBlastSummary({
  creditAmount,
  refundable180d,
  refundable180dCount,
  olderCreditOnly,
  currency,
}: {
  creditAmount: string | null
  refundable180d: string | null
  refundable180dCount: number
  olderCreditOnly: string | null
  currency?: string
}) {
  return (
    <>
      <p>
        <span className="text-muted-foreground">Credit to issue: </span>
        <span className="font-medium">
          {creditAmount ?? formatZeroAmount(currency)}
        </span>
      </p>
      <p>
        <span className="text-muted-foreground">
          180-day card-refundable:{" "}
        </span>
        <span className="font-medium">
          {refundable180d ?? formatZeroAmount(currency)}
          {refundable180dCount > 0
            ? ` (${refundable180dCount} ${refundable180dCount === 1 ? "charge" : "charges"})`
            : ""}
        </span>
      </p>
      {olderCreditOnly && (
        <p>
          <span className="text-muted-foreground">
            Older (&gt;180d, credit-only):{" "}
          </span>
          <span className="font-medium">{olderCreditOnly}</span>
        </p>
      )}
    </>
  )
}

// AskedDialog asks a person why before they approve an action, dismiss the
// incident or a record of it, or resolve it; an action first says what it
// does and shows the record (and blast radius) it acts on, a hold's release or
// discard how many operations it holds.
export function AskedDialog({
  incident: f,
  asked,
  onDone,
  onClose,
}: {
  incident: Incident
  asked: Asked
  onDone?: () => void
  onClose: () => void
}) {
  const { id: adminId } = useAdminUI()
  const { adminMutations, adminQueries, toast, toastApiError } =
    useAdminServices()
  const queryClient = useQueryClient()
  const acting = useMutation(adminMutations.actOnIncident(queryClient))
  const dismissal = useMutation(adminMutations.dismissIncident(queryClient))
  const resolution = useMutation(adminMutations.resolveIncident(queryClient))
  const provider = asked.kind === "action" && actionWritesProvider(asked.action)
  const destructiveProvider =
    asked.kind === "action" &&
    (asked.action === "cancel_and_refund" ||
      asked.action === "credit_and_takeover" ||
      asked.action === "refund_charge" ||
      asked.action === "cancel_provider_schedule")
  const { data: controls } = useQuery({
    ...adminQueries.merchantControls(),
    enabled: provider,
  })
  const [reason, setReason] = React.useState("")
  const trimmed = reason.trim()
  // Confirming an unresolved sale names the NMI transaction that charged it.
  const confirmingSale =
    asked.kind === "action" && asked.action === "confirm_sale"
  const [transaction, setTransaction] = React.useState("")
  const transactionId = transaction.trim()
  const busy = acting.isPending || dismissal.isPending || resolution.isPending
  // A hold's release or discard takes the count the person read.
  const holding = asked.kind === "action" && holdAction(asked.action)
  const count = Number(f.evidence?.operations ?? 0)
  const required = asked.kind !== "resolve" || Boolean(f.hold)
  const bulkItems = asked.kind === "action" ? (asked.items ?? []) : []
  const actionRecordBody =
    asked.kind === "action" && bulkItems.length === 0
      ? sanitizedRecord(asked.item?.body)
      : null
  const singleFacts = actionRecordBody
    ? extractFactsFromBody(actionRecordBody)
    : null
  const singleSummaryBullets =
    actionRecordBody && singleFacts
      ? actionConfirmSummaryBullets(singleFacts, actionRecordBody)
      : []
  const singleRefund = singleFacts ? formatBlastRefundAmount(singleFacts) : null
  const singleCredit = singleFacts ? formatBlastCreditAmount(singleFacts) : null
  const singleCurrency =
    singleFacts?.blastRadius?.currency ?? singleFacts?.currency
  const singleRefundable180d =
    singleFacts?.blastRadius?.refundable180dTotal && singleCurrency
      ? formatStoredAmount(
          singleFacts.blastRadius.refundable180dTotal,
          singleCurrency
        )
      : null
  const singleRefundable180dCount =
    singleFacts?.blastRadius?.refundable180dCount ?? 0
  const singleOlderCreditOnly =
    singleFacts?.blastRadius?.nonRefundableOlderTotal &&
    parsePositiveNativeBigInt(
      singleFacts.blastRadius.nonRefundableOlderTotal
    ) > 0n &&
    singleCurrency
      ? formatStoredAmount(
          singleFacts.blastRadius.nonRefundableOlderTotal,
          singleCurrency
        )
      : null
  const bulkBlast =
    bulkItems.length > 0
      ? aggregateBlastRadius(bulkItems.map((item) => item.body))
      : null
  const bulkTotalBilled = bulkBlast
    ? formatBigIntTotals(bulkBlast.totalBilledByCurrency)
    : null
  const bulkRefund = bulkBlast
    ? formatBigIntTotals(bulkBlast.recommendedRefundByCurrency)
    : null
  const bulkCredit = bulkBlast
    ? formatBigIntTotals(bulkBlast.overlapNetByCurrency)
    : null
  const bulkRefundable180d = bulkBlast
    ? formatBigIntTotals(bulkBlast.refundable180dByCurrency)
    : null
  const bulkOlderCreditOnly = bulkBlast
    ? formatBigIntTotals(bulkBlast.nonRefundableOlderByCurrency)
    : null

  const { title, description, confirm } =
    asked.kind === "action"
      ? {
          title: `${actionLabel(asked.action, f.type)}?`,
          description: actionDoes(asked.action, f.type),
          confirm:
            bulkItems.length > 0
              ? `${actionLabel(asked.action, f.type)} (${bulkItems.length})`
              : actionLabel(asked.action, f.type),
        }
      : asked.kind === "dismiss"
        ? {
            title: asked.item ? "Dismiss record" : "Dismiss incident",
            description: asked.item
              ? "It clears and is never raised again."
              : "It is told no more, and resolves when its records clear.",
            confirm: "Dismiss",
          }
        : {
            title: "Resolve incident",
            description: f.hold
              ? "Resolving it releases what it holds."
              : "Mark it resolved once you have handled its cause. If OpenRails sees it again, it opens anew.",
            confirm: "Mark resolved",
          }

  const submit = async () => {
    try {
      if (asked.kind === "action") {
        const targetItems =
          bulkItems.length > 0
            ? bulkItems.map((i) => i.key)
            : asked.item
              ? [asked.item.key]
              : undefined
        const result = await acting.mutateAsync({
          id: f.id,
          action: asked.action,
          reason: trimmed,
          items: targetItems,
          expect: holding ? count : undefined,
          transaction_id: confirmingSale ? transactionId : undefined,
        })
        const outcome = outcomeText(result.done)
        const heading = `${actionLabel(asked.action, f.type)}: ${outcome.title}`
        if (outcome.skipped)
          toast.warning(heading, { description: outcome.skipped })
        else toast.success(heading)
      } else if (asked.kind === "dismiss") {
        await dismissal.mutateAsync({
          id: f.id,
          reason: trimmed,
          item: asked.item?.key,
        })
        toast.success(asked.item ? "Record dismissed" : "Incident dismissed")
      } else {
        await resolution.mutateAsync({
          id: f.id,
          reason: trimmed || undefined,
        })
        toast.success("Incident resolved")
      }
      onDone?.()
      onClose()
    } catch (err) {
      toastApiError(err, title)
    }
  }

  const confirmVariant =
    asked.kind === "action"
      ? actionSide(asked.action) === "match_psp" ||
        asked.action === "credit_and_takeover" ||
        asked.action === "grant_access" ||
        confirmingSale
        ? "default"
        : "destructive"
      : "default"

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
          {bulkItems.length > 0 && (
            <p className="font-medium" data-testid="bulk-items-count">
              {"Applies to "}
              {bulkItems.length}
              {bulkItems.length === 1
                ? " selected record."
                : " selected records."}
            </p>
          )}
          {asked.kind === "action" && bulkBlast && bulkBlast.itemCount > 0 && (
            <div
              className="grid gap-1 rounded-md border bg-muted/30 p-2.5 text-xs"
              data-testid="bulk-blast-radius"
            >
              {bulkTotalBilled && (
                <p>
                  <span className="text-muted-foreground">Total billed: </span>
                  <span className="font-medium">{bulkTotalBilled}</span>
                </p>
              )}
              {asked.action === "credit_and_takeover" ? (
                <CreditTakeoverBlastSummary
                  creditAmount={bulkCredit}
                  refundable180d={bulkRefundable180d}
                  refundable180dCount={bulkBlast.refundable180dCount}
                  olderCreditOnly={bulkOlderCreditOnly}
                />
              ) : asked.action === "cancel_and_refund" ? (
                <p>
                  <span className="text-muted-foreground">
                    Estimated refund:{" "}
                  </span>
                  <span className="font-medium">
                    {bulkRefund ?? formatZeroAmount()}
                    {bulkBlast.refundableChargeCount > 0
                      ? ` (${bulkBlast.refundableChargeCount})`
                      : ""}
                  </span>
                </p>
              ) : asked.action === "cancel_provider_schedule" ||
                asked.action === "adopt_or_revive" ? (
                <p>
                  <span className="text-muted-foreground">Refund issued: </span>
                  <span className="font-medium">
                    {formatZeroAmount()} (no refund)
                  </span>
                </p>
              ) : null}
            </div>
          )}
          {asked.kind === "action" &&
            singleFacts &&
            (singleFacts.blastRadius || singleRefund || singleCredit) && (
              <div
                className="grid gap-1 rounded-md border bg-muted/30 px-2.5 py-2 text-xs"
                data-testid="action-blast-summary"
              >
                {asked.action === "credit_and_takeover" ? (
                  <CreditTakeoverBlastSummary
                    creditAmount={singleCredit}
                    refundable180d={singleRefundable180d}
                    refundable180dCount={singleRefundable180dCount}
                    olderCreditOnly={singleOlderCreditOnly}
                    currency={singleCurrency}
                  />
                ) : asked.action === "cancel_and_refund" ? (
                  <p>
                    <span className="text-muted-foreground">
                      Refund to issue:{" "}
                    </span>
                    <span className="font-medium">
                      {singleRefund ?? formatZeroAmount(singleCurrency)}
                    </span>
                  </p>
                ) : asked.action === "cancel_provider_schedule" ||
                  asked.action === "adopt_or_revive" ? (
                  <p>
                    <span className="text-muted-foreground">
                      Refund issued:{" "}
                    </span>
                    <span className="font-medium">
                      {formatZeroAmount(singleCurrency)} (no refund)
                    </span>
                  </p>
                ) : null}
              </div>
            )}
          {holding && (
            <p className="font-medium" data-testid="held-count">
              {"It holds "}
              {count}
              {count === 1 ? " operation." : " operations."}
            </p>
          )}
          {singleSummaryBullets.length > 0 && (
            <ul
              className="grid gap-1 rounded-md border bg-muted/20 px-3 py-2 text-xs"
              data-testid="action-record"
            >
              {singleSummaryBullets.map((bullet) => (
                <li
                  key={`${bullet.label}:${bullet.value}`}
                  className="flex flex-wrap items-baseline justify-between gap-x-3 gap-y-0.5"
                >
                  <span className="text-muted-foreground">{bullet.label}</span>
                  <span
                    className={
                      bullet.mono
                        ? "font-mono font-medium [overflow-wrap:anywhere]"
                        : "font-medium [overflow-wrap:anywhere]"
                    }
                  >
                    {bullet.value}
                  </span>
                </li>
              ))}
            </ul>
          )}
          {provider && controls?.writes === "readonly" && (
            <p className="font-medium" data-testid="writes-note">
              This merchant is read-only: its provider writes wait until writes
              are turned on.
            </p>
          )}
          {asked.kind === "action" && asked.action === "release_sale" && (
            <p
              className="rounded-md border border-amber-500/40 bg-amber-500/15 px-2.5 py-2 text-xs font-medium text-amber-950 dark:border-amber-400/30 dark:bg-amber-500/20 dark:text-amber-100"
              data-testid="release-sale-warning"
            >
              The customer can then pay for this purchase again. Release it only
              if NMI shows no charge: if this sale was charged after all, they
              will have paid twice.
            </p>
          )}
          {destructiveProvider && controls?.destructive_armed === false && (
            <p className="font-medium" data-testid="disarmed-note">
              Destructive actions are disarmed for this merchant: external
              provider cancels, deletes, and refunds wait in Provider Outbox
              until armed.
            </p>
          )}
        </div>
        {confirmingSale && (
          <FormField
            id="incident-transaction"
            label="NMI transaction id (required)"
          >
            <Input
              id={adminId("incident-transaction")}
              value={transaction}
              autoComplete="off"
              spellCheck={false}
              className="font-mono"
              onChange={(event) => setTransaction(event.target.value)}
            />
          </FormField>
        )}
        <FormField
          id="incident-reason"
          label={required ? "Reason (required)" : "Reason"}
        >
          <Textarea
            id={adminId("incident-reason")}
            value={reason}
            onChange={(event) => {
              const next = event.target.value
              if (new TextEncoder().encode(next).length <= REASON_BYTES)
                setReason(next)
            }}
          />
        </FormField>
        <DialogFooter>
          <Button variant="outline" disabled={busy} onClick={onClose}>
            Cancel
          </Button>
          <Button
            variant={confirmVariant}
            disabled={
              busy ||
              (required && !trimmed) ||
              (confirmingSale && !transactionId)
            }
            onClick={() => void submit()}
          >
            {busy ? "Working…" : confirm}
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
