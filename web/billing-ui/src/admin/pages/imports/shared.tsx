import { useAdminUI } from "#orba/ui-context"
import { useAdminServices } from "#orba/context"
import * as React from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Link, useNavigate } from "#orba/router"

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
import { Label } from "#orba/components/ui/label"
import { Skeleton } from "#orba/components/ui/skeleton"
import { Textarea } from "#orba/components/ui/textarea"
import { DIALOG_FORM } from "#orba/lib/dialog-width"
import { errorText } from "#orba/lib/error-text"
import { formatDate, railLabel } from "#orba/lib/format"
import type {
  PSP,
  PSPImport,
  PSPImportRecord,
  PSPImportRule,
  ProviderCatalogTerms,
} from "#orck/wire"
import { importProgress, recordCount, successor } from "./progress"

export const selectClass = "h-8 w-full rounded-md border bg-background px-2"

type RecordState = PSPImportRecord["status"]

// RECORD_STATES are a record's states in review order, staged then landed,
// each with its label and what it means.
export const RECORD_STATES: Record<RecordState, [string, string]> = {
  unmatched: ["unmatched", "No rule or link names its customer."],
  conflict: [
    "conflict",
    "Its rules name different customers, or it contradicts what OpenRails holds.",
  ],
  linked: ["linked", "Linked to a customer: Apply lands it."],
  blocked: ["blocked", "Linked, but it did not land."],
  landed: ["landed", "Landed, with nothing to read."],
  awaiting_schedule: [
    "awaiting schedule",
    "A subscription named by one of its charges: a read of its provider is finding its schedule.",
  ],
  awaiting_read: [
    "awaiting read",
    "Landed, waiting for a read of its provider.",
  ],
  read: ["read", "A read of its provider settled it."],
  unresolved: [
    "unresolved",
    "A read could not settle it: an import.review incident says why.",
  ],
}

export const recordStates = Object.keys(RECORD_STATES) as RecordState[]

// staged: a record a link still decides; once landed, links leave it.
export const staged = (state: RecordState) =>
  state === "unmatched" ||
  state === "conflict" ||
  state === "linked" ||
  state === "blocked"

// The rails a PSP import reads.
export const IMPORT_RAILS = ["nmi", "stripe", "ccbill"]

// usePSPs is the merchant's PSPs, with a lookup by id and query state.
export function usePSPs() {
  const { adminQueries } = useAdminServices()
  const query = useQuery(adminQueries.psps())
  const list = React.useMemo(() => query.data?.data ?? [], [query.data])
  const byId = React.useMemo(() => new Map(list.map((p) => [p.id, p])), [list])
  return {
    list,
    byId,
    data: query.data,
    isPending: query.isPending,
    isLoading: query.isLoading,
    isFetching: query.isFetching,
    error: query.error,
  }
}

export function ruleText(rule: PSPImportRule) {
  return [
    rule.fact,
    rule.pattern ? `matching ${rule.pattern}` : "",
    "→",
    rule.via,
  ]
    .filter(Boolean)
    .join(" ")
}

export function termsText(terms: ProviderCatalogTerms | null, rail?: string) {
  if (!terms) return "—"
  const amount = terms.stated_amount
    ? `${terms.stated_amount} ${terms.currency ?? (rail === "nmi" ? "USD" : "")}`.trim()
    : "no fixed amount"
  const every = terms.billing_interval_months
    ? `${terms.billing_interval_months} mo`
    : terms.billing_interval_hours
      ? terms.billing_interval_hours % 24 === 0
        ? `${terms.billing_interval_hours / 24} d`
        : `${terms.billing_interval_hours} h`
      : ""
  return every ? `${amount} / ${every}` : amount
}

// importDisplayStatus resolves the status badge shown for an import run:
// landed book imports (or imports without applied_at) show "landed" or
// "catching_up" instead of repeating "Applied".
export function importDisplayStatus(imp: PSPImport): string {
  const raw = imp.status as string
  if (raw === "landed" || (raw === "applied" && !imp.applied_at)) {
    const waiting =
      recordCount(imp, "awaiting_read") + recordCount(imp, "awaiting_schedule")
    return waiting > 0 ? "catching_up" : "landed"
  }
  return imp.status
}

// ProgressText says where the import's job is.
export function ProgressText({ imp }: { imp: PSPImport }) {
  const display = importDisplayStatus(imp)
  if (display === "landed") return <>Landed</>
  if (display === "catching_up") return <>Catching up</>
  const p = importProgress(imp)
  switch (p.phase) {
    case "reading":
      return <>Reading roster</>
    case "history":
      return (
        <>
          {"History through "}
          {formatDate(p.through)}
          {p.percent !== undefined && ` (${p.percent}%)`}
        </>
      )
    case "linking":
      return <>Linking</>
    case "landing":
      return <>Landing</>
    case "pulled":
      return <>Pulled: ready to apply</>
    case "applied":
      return <>Applied</>
    case "failed":
      return <>{imp.error ?? "Failed"}</>
  }
}

const HISTORY = [
  { value: "30", label: "30 days" },
  { value: "90", label: "90 days" },
  { value: "date", label: "Since a date" },
  { value: "full", label: "Full history" },
]

// CHOSEN_READ_RAILS are the rails that support targeted subscription/customer
// reads via POST /v1/provider-reads (ReaderProvider or HistoryProvider).
export const CHOSEN_READ_RAILS = ["nmi", "ccbill"]

// WINDOW_READ_RAILS are the rails that support transaction date-window reads
// via POST /v1/provider-reads (TransactionsProvider).
export const WINDOW_READ_RAILS = ["nmi"]

export type ReadMode = "account" | "window" | "chosen"

// readModeUnsupportedReason reports why the selected PSP rail cannot run the
// chosen manual reconcile mode, or null when supported. Keeping the PSP
// selected and explaining unsupported modes prevents silently targeting a
// different PSP when switching modes.
export function readModeUnsupportedReason(
  mode: ReadMode,
  rail?: string
): string | null {
  if (!rail) return null
  const label = railLabel(rail)
  if (mode === "account" && !IMPORT_RAILS.includes(rail)) {
    return `Full account reconciliation is not supported for ${label} yet.`
  }
  if (mode === "window" && !WINDOW_READ_RAILS.includes(rail)) {
    return CHOSEN_READ_RAILS.includes(rail)
      ? `Transaction window reads are not supported for ${label} yet. Choose "The whole account" or "Chosen subscriptions or customers" instead.`
      : `Transaction window reads are not supported for ${label} yet. Choose "The whole account" instead.`
  }
  if (mode === "chosen" && !CHOSEN_READ_RAILS.includes(rail)) {
    return `Targeted subscription or customer reads are not supported for ${label} yet. Choose "The whole account" instead.`
  }
  return null
}

// ReadNowDialog is the console's one manual refresh of a provider, read-only:
// the whole account (a new import: it stages what OpenRails does not hold
// and nothing lands before Apply), a window of its transactions, or chosen
// subscriptions and customers.
function historySince(history: string, date: string): string | undefined {
  if (history === "full") return undefined
  if (history === "date") return new Date(`${date}T00:00:00Z`).toISOString()
  return new Date(Date.now() - Number(history) * 86_400_000).toISOString()
}

export function ReadNowDialog({
  psp: initial,
  onClose,
}: {
  psp?: string
  onClose: () => void
}) {
  return (
    <Dialog open onOpenChange={(open) => !open && onClose()}>
      <DialogContent className={DIALOG_FORM}>
        <DialogHeader>
          <DialogTitle>Reconcile now</DialogTitle>
          <DialogDescription>
            Pulls read-only truth from the provider, updates local records, and
            surfaces drift; any external provider writes wait in Provider
            Outbox.
          </DialogDescription>
        </DialogHeader>
        <ReadNowForm psp={initial} onClose={onClose} />
      </DialogContent>
    </Dialog>
  )
}

export function ReadNowForm({
  psp: initial,
  onClose,
}: {
  psp?: string
  onClose: () => void
}) {
  const { id: adminId } = useAdminUI()
  const { importQueries, importMutations, toast, toastApiError } =
    useAdminServices()
  const queryClient = useQueryClient()
  const navigate = useNavigate()
  const [mode, setMode] = React.useState<ReadMode>("account")
  const pspsQuery = usePSPs()
  const pspsLoading =
    pspsQuery.isPending ||
    pspsQuery.isLoading ||
    (!pspsQuery.data && pspsQuery.isFetching) ||
    (!pspsQuery.data && !pspsQuery.error)
  // Keep all non-archived importable PSPs in the dropdown regardless of mode
  // so switching modes never silently resets the selected PSP to another account.
  const psps = pspsQuery.list.filter(
    (p) => !p.archived && IMPORT_RAILS.includes(p.rail)
  )
  const [psp, setPSP] = React.useState(initial ?? "")
  const chosenPSP = psps.find((p) => p.id === psp || p.key === psp) ?? psps[0]
  const chosen = chosenPSP?.id ?? ""
  const modeUnsupportedReason = readModeUnsupportedReason(mode, chosenPSP?.rail)
  const [history, setHistory] = React.useState("90")
  const [date, setDate] = React.useState("")
  const [from, setFrom] = React.useState("")
  const [to, setTo] = React.useState("")
  const [ids, setIds] = React.useState("")
  const latest = useQuery(importQueries.latest(chosen)).data
  const create = useMutation(importMutations.create(queryClient))
  const read = useMutation(importMutations.createProviderRead(queryClient))
  // Subscription ids carry sub_; any other id names a customer.
  const named = ids
    .split(/[\s,]+/)
    .map((id) => id.trim())
    .filter(Boolean)
  const subscriptions = named.filter((id) => id.startsWith("sub_"))
  const customers = named.filter((id) => !id.startsWith("sub_"))
  const ready =
    !!chosen &&
    !modeUnsupportedReason &&
    (mode === "account"
      ? history !== "date" || !!date
      : mode === "window"
        ? !!from && !!to && from <= to
        : named.length > 0)
  const submit = async () => {
    try {
      if (mode === "account") {
        const imp = await create.mutateAsync({
          psp: { id: chosen },
          history_since: historySince(history, date),
        })
        toast.success("Pull started")
        onClose()
        navigate(`/ops/connections/imports/${imp.id}`)
        return
      }
      const queued = await read.mutateAsync(
        mode === "window"
          ? {
              psp: chosen,
              from: new Date(`${from}T00:00:00Z`).toISOString(),
              to: new Date(
                Date.parse(`${to}T00:00:00Z`) + 86_400_000
              ).toISOString(),
            }
          : { psp: chosen, subscriptions, customers }
      )
      toast.success(
        mode === "window"
          ? "Reading the window's transactions"
          : `${queued.subscriptions} subscriptions queued for a read`
      )
      onClose()
    } catch (err) {
      toastApiError(err, "Reconcile now")
    }
  }
  return (
    <>
      <div className="grid gap-1.5">
        <Label htmlFor={adminId("read-mode")}>What to read</Label>
        <select
          id={adminId("read-mode")}
          className={selectClass}
          value={mode}
          onChange={(e) => setMode(e.target.value as ReadMode)}
        >
          <option value="account">The whole account</option>
          <option value="window">A window of transactions</option>
          <option value="chosen">Chosen subscriptions or customers</option>
        </select>
      </div>
      <div className="grid gap-1.5">
        <Label htmlFor={adminId("pull-psp")}>PSP</Label>
        {pspsQuery.error ? (
          <p role="alert" className="text-sm text-destructive">
            {errorText(pspsQuery.error).text}
          </p>
        ) : pspsLoading ? (
          <div className="grid gap-1.5" role="status" data-skeleton="psps">
            <Skeleton className="h-8 w-full" />
            <p className="text-sm text-muted-foreground">Loading…</p>
          </div>
        ) : (
          <>
            <select
              id={adminId("pull-psp")}
              className={selectClass}
              value={chosen}
              onChange={(e) => setPSP(e.target.value)}
            >
              {psps.map((p) => (
                <option key={p.id} value={p.id}>
                  {p.key} ({p.rail})
                </option>
              ))}
            </select>
            {!psps.length && (
              <p className="text-sm text-muted-foreground">
                No PSP of this merchant is read this way yet.
              </p>
            )}
            {modeUnsupportedReason && (
              <p
                role="status"
                className="rounded-md border bg-muted/40 px-3 py-2 text-xs text-muted-foreground"
                data-testid="read-mode-unsupported"
              >
                {modeUnsupportedReason}
              </p>
            )}
          </>
        )}
      </div>
      {mode === "account" && !modeUnsupportedReason && (
        <>
          <div className="grid gap-1.5">
            <Label htmlFor={adminId("pull-history")}>History since</Label>
            <select
              id={adminId("pull-history")}
              className={selectClass}
              value={history}
              onChange={(e) => setHistory(e.target.value)}
            >
              {HISTORY.map((h) => (
                <option key={h.value} value={h.value}>
                  {h.label}
                </option>
              ))}
            </select>
            {history === "date" && (
              <Input
                type="date"
                aria-label="History start date"
                value={date}
                onChange={(e) => setDate(e.target.value)}
              />
            )}
          </div>
          <div className="text-sm">
            <p className="text-muted-foreground">
              Links by the rules of this PSP's latest import:
            </p>
            <ul className="list-disc pl-5">
              {(latest?.rules ?? [{ fact: "email", via: "directory" }]).map(
                (rule, i) => (
                  <li key={i}>{ruleText(rule)}</li>
                )
              )}
            </ul>
          </div>
        </>
      )}
      {mode === "window" && !modeUnsupportedReason && (
        <div className="grid grid-cols-2 gap-3">
          <div className="grid gap-1.5">
            <Label htmlFor={adminId("read-from")}>From</Label>
            <Input
              id={adminId("read-from")}
              type="date"
              value={from}
              onChange={(e) => setFrom(e.target.value)}
            />
          </div>
          <div className="grid gap-1.5">
            <Label htmlFor={adminId("read-to")}>Through</Label>
            <Input
              id={adminId("read-to")}
              type="date"
              value={to}
              onChange={(e) => setTo(e.target.value)}
            />
          </div>
          <p className="col-span-2 text-xs text-muted-foreground">
            At most 92 days; recording what was already recorded changes
            nothing.
          </p>
        </div>
      )}
      {mode === "chosen" && !modeUnsupportedReason && (
        <div className="grid gap-1.5">
          <Label htmlFor={adminId("read-ids")}>
            Subscription or customer ids
          </Label>
          <Textarea
            id={adminId("read-ids")}
            value={ids}
            placeholder="sub_…"
            onChange={(e) => setIds(e.target.value)}
          />
          <p className="text-xs text-muted-foreground">
            One per line, at most 100. A customer's subscriptions on this PSP
            are read.
          </p>
        </div>
      )}
      <DialogFooter>
        <Button variant="outline" onClick={onClose}>
          Cancel
        </Button>
        <Button
          disabled={!ready || create.isPending || read.isPending}
          onClick={() => void submit()}
        >
          Reconcile now
        </Button>
      </DialogFooter>
    </>
  )
}

// useSuccessor is the newer import of imp's PSP that supersedes it, if any.
// It does not poll: the page polls the import itself.
export function useSuccessor(imp?: PSPImport) {
  const { importQueries } = useAdminServices()
  const { data } = useQuery({
    ...importQueries.list({ psp: imp?.psp }, 100),
    enabled: Boolean(imp) && !isBookImport(imp),
    refetchInterval: false,
  })
  return imp && !isBookImport(imp) && data
    ? successor(imp, data.data)
    : undefined
}

// Superseded says a newer pull of the PSP replaces this import: only that
// one is linked and applied.
export function Superseded({ by }: { by: PSPImport }) {
  return (
    <p
      role="status"
      data-testid="superseded"
      className="border-held/40 bg-held-surface text-held rounded-md border p-3 text-sm"
    >
      A newer import of this PSP supersedes this one: link and apply{" "}
      <Link className="underline" to={`/ops/connections/imports/${by.id}`}>
        that import
      </Link>
      .
    </p>
  )
}

// pspOption names a PSP in a filter, saying when it is archived: a PSP a
// newer declaration superseded.
export function pspOption(p: PSP, withRail = false) {
  const notes = [withRail ? p.rail : "", p.archived ? "archived" : ""].filter(
    Boolean
  )
  return notes.length ? `${p.key} (${notes.join(", ")})` : p.key
}

export const ZERO_PSP_ID = "psp_00000000-0000-0000-0000-000000000000"

export function isBookImport(imp?: Pick<PSPImport, "psp">): boolean {
  return Boolean(imp && (!imp.psp || imp.psp === ZERO_PSP_ID))
}

export function pspKey(byId: Map<string, PSP>, id: string) {
  if (!id || id === ZERO_PSP_ID) return "Book import"
  return byId.get(id)?.key ?? id
}

export function importTitle(
  byId: Map<string, PSP>,
  imp: Pick<PSPImport, "psp">
) {
  return isBookImport(imp) ? "Book import" : `Import of ${pspKey(byId, imp.psp)}`
}
