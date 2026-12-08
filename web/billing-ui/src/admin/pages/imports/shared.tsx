import { AdminMessage, useAdminUI } from "#orba/ui-context"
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
import { formatDate } from "#orba/lib/format"
import type {
  PSP,
  PSPImport,
  PSPImportRecord,
  PSPImportRule,
  ProviderCatalogTerms,
} from "#orck/wire"
import { importProgress, successor } from "./progress"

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

// ProgressText says where the import's job is.
export function ProgressText({ imp }: { imp: PSPImport }) {
  const { text } = useAdminUI()
  const p = importProgress(imp)
  switch (p.phase) {
    case "reading":
      return <>{text("Reading roster")}</>
    case "history":
      return (
        <>
          {text("History through ")}
          {formatDate(p.through)}
          {p.percent !== undefined && ` (${p.percent}%)`}
        </>
      )
    case "linking":
      return <>{text("Linking")}</>
    case "landing":
      return <>{text("Landing")}</>
    case "pulled":
      return <>{text("Pulled: ready to apply")}</>
    case "applied":
      return <>{text("Applied")}</>
    case "failed":
      return <>{imp.error ?? text("Failed")}</>
  }
}

const HISTORY = [
  { value: "30", label: "30 days" },
  { value: "90", label: "90 days" },
  { value: "date", label: "Since a date" },
  { value: "full", label: "Full history" },
]

// READABLE_RAILS are the rails OpenRails reads subscriptions and
// transactions of at the provider.
const READABLE_RAILS = ["nmi"]

type ReadMode = "account" | "window" | "chosen"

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
          <DialogTitle>
            <AdminMessage id="Read now" />
          </DialogTitle>
          <DialogDescription>
            <AdminMessage id="Reads the provider read-only. Verified facts and local updates are recorded; any external provider writes wait in Provider Outbox." />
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
  const { text: adminText, id: adminId } = useAdminUI()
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
  const psps = pspsQuery.list.filter(
    (p) =>
      !p.archived &&
      (mode === "account"
        ? IMPORT_RAILS.includes(p.rail)
        : READABLE_RAILS.includes(p.rail))
  )
  const [psp, setPSP] = React.useState(initial ?? "")
  const chosen =
    psps.find((p) => p.id === psp || p.key === psp)?.id ?? psps[0]?.id ?? ""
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
        toast.success(adminText("Pull started"))
        onClose()
        navigate(`/data/provider-imports/${imp.id}`)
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
          ? adminText("Reading the window's transactions")
          : `${queued.subscriptions} ${adminText("subscriptions queued for a read")}`
      )
      onClose()
    } catch (err) {
      toastApiError(err, adminText("Read now"))
    }
  }
  return (
    <>
      <div className="grid gap-1.5">
        <Label htmlFor={adminId("read-mode")}>
          <AdminMessage id="What to read" />
        </Label>
        <select
          id={adminId("read-mode")}
          className={selectClass}
          value={mode}
          onChange={(e) => setMode(e.target.value as ReadMode)}
        >
          <option value="account">{adminText("The whole account")}</option>
          <option value="window">
            {adminText("A window of transactions")}
          </option>
          <option value="chosen">
            {adminText("Chosen subscriptions or customers")}
          </option>
        </select>
      </div>
      <div className="grid gap-1.5">
        <Label htmlFor={adminId("pull-psp")}>
          <AdminMessage id="PSP" />
        </Label>
        {pspsQuery.error ? (
          <p role="alert" className="text-sm text-destructive">
            {adminText(errorText(pspsQuery.error).text)}
          </p>
        ) : pspsLoading ? (
          <div className="grid gap-1.5" role="status" data-skeleton="psps">
            <Skeleton className="h-8 w-full" />
            <p className="text-sm text-muted-foreground">
              <AdminMessage id="Loading…" />
            </p>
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
                <AdminMessage id="No PSP of this merchant is read this way yet." />
              </p>
            )}
          </>
        )}
      </div>
      {mode === "account" && (
        <>
          <div className="grid gap-1.5">
            <Label htmlFor={adminId("pull-history")}>
              <AdminMessage id="History since" />
            </Label>
            <select
              id={adminId("pull-history")}
              className={selectClass}
              value={history}
              onChange={(e) => setHistory(e.target.value)}
            >
              {HISTORY.map((h) => (
                <option key={h.value} value={h.value}>
                  {adminText(h.label)}
                </option>
              ))}
            </select>
            {history === "date" && (
              <Input
                type="date"
                aria-label={adminText("History start date")}
                value={date}
                onChange={(e) => setDate(e.target.value)}
              />
            )}
          </div>
          <div className="text-sm">
            <p className="text-muted-foreground">
              <AdminMessage id="Links by the rules of this PSP's latest import:" />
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
      {mode === "window" && (
        <div className="grid grid-cols-2 gap-3">
          <div className="grid gap-1.5">
            <Label htmlFor={adminId("read-from")}>
              <AdminMessage id="From" />
            </Label>
            <Input
              id={adminId("read-from")}
              type="date"
              value={from}
              onChange={(e) => setFrom(e.target.value)}
            />
          </div>
          <div className="grid gap-1.5">
            <Label htmlFor={adminId("read-to")}>
              <AdminMessage id="Through" />
            </Label>
            <Input
              id={adminId("read-to")}
              type="date"
              value={to}
              onChange={(e) => setTo(e.target.value)}
            />
          </div>
          <p className="col-span-2 text-xs text-muted-foreground">
            <AdminMessage id="At most 92 days; recording what was already recorded changes nothing." />
          </p>
        </div>
      )}
      {mode === "chosen" && (
        <div className="grid gap-1.5">
          <Label htmlFor={adminId("read-ids")}>
            <AdminMessage id="Subscription or customer ids" />
          </Label>
          <Textarea
            id={adminId("read-ids")}
            value={ids}
            placeholder="sub_…"
            onChange={(e) => setIds(e.target.value)}
          />
          <p className="text-xs text-muted-foreground">
            <AdminMessage id="One per line, at most 100. A customer's subscriptions on this PSP are read." />
          </p>
        </div>
      )}
      <DialogFooter>
        <Button variant="outline" onClick={onClose}>
          <AdminMessage id="Cancel" />
        </Button>
        <Button
          disabled={!ready || create.isPending || read.isPending}
          onClick={() => void submit()}
        >
          <AdminMessage id="Read now" />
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
    enabled: Boolean(imp),
    refetchInterval: false,
  })
  return imp && data ? successor(imp, data.data) : undefined
}

// Superseded says a newer pull of the PSP replaces this import: only that
// one is linked and applied.
export function Superseded({ by }: { by: PSPImport }) {
  return (
    <p
      role="status"
      data-testid="superseded"
      className="rounded-md border border-held/40 bg-held-surface p-3 text-sm text-held"
    >
      <AdminMessage id="A newer import of this PSP supersedes this one: link and apply " />
      <Link className="underline" to={`/data/provider-imports/${by.id}`}>
        <AdminMessage id="that import" />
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

export function pspKey(byId: Map<string, PSP>, id: string) {
  return byId.get(id)?.key ?? id
}
