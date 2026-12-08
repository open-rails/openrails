import { AdminMessage, useAdminUI } from "#orba/ui-context"
import { STAT_TILES_4 } from "#orba/lib/tile-grids"
import { useAdminServices } from "#orba/context"
import * as React from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Link } from "#orba/router"

import { statusLabel } from "#orba/components/status-badge"
import { Badge } from "#orba/components/ui/badge"
import { Button } from "#orba/components/ui/button"
import {
  Card,
  CardContent,
  CardHeader,
  CardTitle,
} from "#orba/components/ui/card"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "#orba/components/ui/dialog"
import { Label } from "#orba/components/ui/label"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "#orba/components/ui/table"
import { Tabs, TabsList, TabsTrigger } from "#orba/components/ui/tabs"
import { Textarea } from "#orba/components/ui/textarea"
import {
  useAdminArea,
  useMerchantConfig,
  usePendingActions,
  usePendingActionsUpdates,
} from "#orba/lib/capabilities"
import { errorText } from "#orba/lib/error-text"
import {
  formatCard,
  formatDate,
  formatNativeAmount,
  shortId,
} from "#orba/lib/format"
import type {
  PendingActionControls,
  PendingActionItem,
  PendingActions,
} from "#orck/wire"

type Category = PendingActionItem["category"]
type Blocker = PendingActionItem["blockers"][number]

const PRIMARY_CATEGORIES: Category[] = ["charge", "provider_write", "message"]

const CATEGORY_ORDER: Category[] = [
  "charge",
  "provider_write",
  "message",
  "end",
  "reconcile",
]

const CATEGORIES: Record<Category, string> = {
  charge: "Charges",
  end: "Ends",
  reconcile: "Reconcile",
  provider_write: "Provider writes",
  message: "Messages",
}

const openTone = "bg-settled-surface text-settled"
const heldTone = "bg-held-surface text-held"

const money = (amount: string | null, currency: string | null) =>
  amount !== null && currency ? formatNativeAmount(amount, currency) : "—"

const itemKey = (it: Pick<PendingActionItem, "source" | "id">) =>
  `${it.source}:${it.id}`

export function PendingActionsPage() {
  return usePendingActions() ? <PendingActionsView /> : null
}

function PendingActionsView() {
  const { adminQueries } = useAdminServices()
  const config = useMerchantConfig()
  const canReadSupport = useAdminArea()
  const canManage = usePendingActionsUpdates()
  const { data: psps } = useQuery({ ...adminQueries.psps(), enabled: config })
  const pending = useQuery(adminQueries.pendingActions())
  const psp = (id: string | null) =>
    id ? (psps?.data.find((p) => p.id === id)?.key ?? shortId(id, 12)) : "—"

  return (
    <div className="flex flex-col gap-4">
      <div>
        <h1 className="text-2xl font-semibold tracking-tight">
          <AdminMessage id="Provider Outbox" />
        </h1>
        <p className="text-sm text-muted-foreground">
          <AdminMessage id="Queued outbound PSP writes (charges, provider cancels and deletes, refunds) and held customer notices waiting on writes posture, destructive_armed, or manual approval. Verified local state updates apply automatically; future-day dunning lives under " />
          {canReadSupport ? (
            <Link className="underline" to="/subscriptions/dunning">
              <AdminMessage id="Subscriptions › Dunning" />
            </Link>
          ) : (
            <AdminMessage id="Subscriptions › Dunning" />
          )}
          {"."}
        </p>
      </div>
      {pending.data && <Controls controls={pending.data.controls} />}
      <PendingActionsSection
        pending={pending.data}
        loading={pending.isPending}
        error={pending.error}
        canManage={canManage}
        psp={psp}
      />
    </div>
  )
}

function Controls({ controls }: { controls: PendingActionControls }) {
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
          <Badge
            variant="secondary"
            className={tone(controls.destructive_armed)}
          >
            {text("Destructive actions")}:{" "}
            {text(controls.destructive_armed ? "armed" : "disarmed")}
          </Badge>
          <Badge variant="secondary" className={tone(controls.book_armed)}>
            {text("Book")}: {text(controls.book_armed ? "armed" : "disarmed")}
          </Badge>
        </div>
        <p className="text-muted-foreground">
          <AdminMessage id="Every queued outbound write re-checks live provider and billing state before sending and self-cancels if state moved." />
        </p>
        {!controls.book_armed && (
          <p className="text-held">
            <AdminMessage id="This database is a disarmed copy of the billing book. No outbound write runs until the book is armed." />
          </p>
        )}
        {controls.writes === "readonly" && (
          <p className="text-held">
            <AdminMessage id="No outbound PSP write or customer notice sends under readonly writes. Pre-approvals stay parked until writes are raised to limited or full. Discard works now." />
          </p>
        )}
      </CardContent>
    </Card>
  )
}

type ModalMode = "approve" | "discard" | null

function PendingActionsSection({
  pending,
  loading,
  error,
  canManage,
  psp,
}: {
  pending?: PendingActions
  loading: boolean
  error: Error | null
  canManage: boolean
  psp: (id: string | null) => string
}) {
  const { text, id: adminId } = useAdminUI()
  const { adminMutations } = useAdminServices()
  const queryClient = useQueryClient()

  const [category, setCategory] = React.useState<"all" | Category>("all")
  const [selected, setSelected] = React.useState<Set<string>>(() => new Set())
  const [modal, setModal] = React.useState<ModalMode>(null)
  const [reason, setReason] = React.useState("")
  const [destructiveConfirmed, setDestructiveConfirmed] = React.useState(false)
  const [feedback, setFeedback] = React.useState<string | null>(null)
  const [actionError, setActionError] = React.useState<string | null>(null)

  const approveMutation = useMutation(
    adminMutations.approvePendingActions(queryClient)
  )
  const discardMutation = useMutation(
    adminMutations.discardPendingActions(queryClient)
  )

  const allItems = React.useMemo(() => pending?.items ?? [], [pending?.items])

  const counts = React.useMemo(() => {
    const map: Record<string, number> = { all: allItems.length }
    for (const c of CATEGORY_ORDER) map[c] = 0
    for (const it of allItems) map[it.category] = (map[it.category] ?? 0) + 1
    return map
  }, [allItems])

  const visibleCategories = React.useMemo(
    () =>
      CATEGORY_ORDER.filter(
        (c) =>
          PRIMARY_CATEGORIES.includes(c) || (counts[c] ?? 0) > 0 || category === c
      ),
    [counts, category]
  )

  const items = React.useMemo(
    () =>
      category === "all"
        ? allItems
        : allItems.filter((it) => it.category === category),
    [allItems, category]
  )

  const selectedItems = React.useMemo(
    () => allItems.filter((it) => selected.has(itemKey(it))),
    [allItems, selected]
  )
  const approvableSelected = selectedItems.filter(
    (it) => it.source === "action" && it.can_approve
  )
  const discardableSelected = selectedItems.filter((it) => it.can_discard)
  const needsDestructiveConfirm = approvableSelected.some(
    (it) => it.requires_destructive_confirm
  )

  const MAX_BATCH_ITEMS = 500
  const visibleSelectable = items.filter(
    (it) => it.can_approve || it.can_discard
  )
  const visibleBatch = visibleSelectable.slice(0, MAX_BATCH_ITEMS)
  const allVisibleSelected =
    visibleBatch.length > 0 &&
    visibleBatch.every((it) => selected.has(itemKey(it)))

  const toggleItem = (key: string) => {
    setSelected((prev) => {
      const next = new Set(prev)
      if (next.has(key)) next.delete(key)
      else if (next.size < MAX_BATCH_ITEMS) next.add(key)
      return next
    })
  }

  const toggleAllVisible = () => {
    setSelected((prev) => {
      const next = new Set(prev)
      if (allVisibleSelected) {
        for (const it of visibleBatch) next.delete(itemKey(it))
      } else {
        for (const it of visibleBatch) {
          if (next.size >= MAX_BATCH_ITEMS) break
          next.add(itemKey(it))
        }
      }
      return next
    })
  }

  const openModal = (mode: "approve" | "discard") => {
    setActionError(null)
    setFeedback(null)
    setReason("")
    setDestructiveConfirmed(false)
    setModal(mode)
  }

  const submitModal = async (e: React.FormEvent) => {
    e.preventDefault()
    const trimmed = reason.trim()
    if (!trimmed) return
    if (modal === "approve" && approvableSelected.length === 0) return
    if (modal === "discard" && discardableSelected.length === 0) return
    setActionError(null)
    try {
      if (modal === "approve") {
        const res = await approveMutation.mutateAsync({
          ids: approvableSelected.slice(0, MAX_BATCH_ITEMS).map((it) => it.id),
          reason: trimmed,
          destructive_confirmed: destructiveConfirmed,
        })
        setFeedback(
          `Approved ${res.approved.length}${res.skipped.length ? ` (skipped ${res.skipped.length})` : ""}.`
        )
      } else if (modal === "discard") {
        const res = await discardMutation.mutateAsync({
          items: discardableSelected
            .slice(0, MAX_BATCH_ITEMS)
            .map((it) => ({
              id: it.id,
              source: it.source,
            })),
          reason: trimmed,
        })
        setFeedback(
          `Discarded ${res.discarded.length}${res.skipped.length ? ` (skipped ${res.skipped.length})` : ""}.`
        )
      }
      setSelected(new Set())
      setModal(null)
    } catch (err) {
      setActionError(text(errorText(err).text))
    }
  }

  const submitting = approveMutation.isPending || discardMutation.isPending
  const readOnly =
    pending?.controls.writes === "readonly" || !pending?.controls.book_armed
  const modalSelectionEmpty =
    (modal === "approve" && approvableSelected.length === 0) ||
    (modal === "discard" && discardableSelected.length === 0)

  return (
    <section className="flex flex-col gap-3">
      {pending && (
        <p className="text-xs text-muted-foreground">
          <AdminMessage id="Nothing here has been sent to a provider. As of " />
          {formatDate(pending.at)}.
        </p>
      )}

      {pending && pending.totals.length > 0 && (
        <div className={STAT_TILES_4}>
          {pending.totals.map((t) => (
            <Card key={`${t.category}-${t.currency ?? ""}`}>
              <CardHeader className="pb-1">
                <CardTitle className="text-xs font-medium text-muted-foreground">
                  {text(CATEGORIES[t.category])}
                  {t.currency ? ` · ${t.currency}` : ""}
                </CardTitle>
              </CardHeader>
              <CardContent>
                <p className="text-2xl font-semibold tabular-nums">{t.count}</p>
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

      <div className="flex flex-wrap items-center justify-between gap-3">
        <Tabs
          value={category}
          onValueChange={(v) => setCategory(v as "all" | Category)}
        >
          <TabsList className="h-auto flex-wrap">
            <TabsTrigger value="all">
              {text("All categories")} ({counts.all})
            </TabsTrigger>
            {visibleCategories.map((c) => (
              <TabsTrigger key={c} value={c}>
                {text(CATEGORIES[c])} ({counts[c] ?? 0})
              </TabsTrigger>
            ))}
          </TabsList>
        </Tabs>

        {canManage && selectedItems.length > 0 && (
          <div className="flex flex-wrap items-center gap-2">
            <Button
              size="sm"
              variant="default"
              disabled={approvableSelected.length === 0 || submitting}
              onClick={() => openModal("approve")}
            >
              {text("Approve selected")} ({approvableSelected.length})
            </Button>
            <Button
              size="sm"
              variant="destructive"
              disabled={discardableSelected.length === 0 || submitting}
              onClick={() => openModal("discard")}
            >
              {text("Discard selected")} ({discardableSelected.length})
            </Button>
            <Button
              size="sm"
              variant="ghost"
              disabled={submitting}
              onClick={() => setSelected(new Set())}
            >
              <AdminMessage id="Clear selection" />
            </Button>
          </div>
        )}
      </div>

      {feedback && (
        <p role="status" className="text-sm text-settled">
          {feedback}
        </p>
      )}
      {actionError && !modal && (
        <p role="alert" className="text-sm text-destructive">
          {actionError}
        </p>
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
          {category === "all" ? (
            <AdminMessage id="No outbound provider writes or held notices are queued." />
          ) : (
            <AdminMessage id="No queued items in this category." />
          )}
        </p>
      ) : (
        <div className="overflow-x-auto rounded-md border">
          <Table>
            <TableHeader>
              <TableRow className="hover:bg-transparent">
                {canManage && (
                  <TableHead className="w-8">
                    <input
                      type="checkbox"
                      aria-label={text("Select all visible")}
                      checked={allVisibleSelected}
                      disabled={visibleSelectable.length === 0}
                      onChange={toggleAllVisible}
                    />
                  </TableHead>
                )}
                {[
                  "When",
                  "Kind",
                  "Status",
                  "Customer",
                  "Subscription",
                  "Amount",
                  "Method",
                  "PSP",
                  "Reason",
                  "Blockers",
                ].map((h) => (
                  <TableHead key={h} className="text-muted-foreground">
                    {text(h)}
                  </TableHead>
                ))}
              </TableRow>
            </TableHeader>
            <TableBody>
              {items.map((it) => {
                const key = itemKey(it)
                const selectable = it.can_approve || it.can_discard
                return (
                  <TableRow key={key} data-category={it.category}>
                    {canManage && (
                      <TableCell>
                        <input
                          type="checkbox"
                          aria-label={text("Select item")}
                          checked={selected.has(key)}
                          disabled={!selectable}
                          onChange={() => toggleItem(key)}
                        />
                      </TableCell>
                    )}
                    <TableCell className="whitespace-nowrap tabular-nums">
                      {formatDate(it.at)}
                    </TableCell>
                    <TableCell className="text-xs">
                      <span className="font-medium">{it.kind}</span>
                      <span className="block font-mono text-muted-foreground">
                        {shortId(it.id, 16)}
                      </span>
                    </TableCell>
                    <TableCell className="whitespace-nowrap">
                      <div className="flex flex-wrap gap-1">
                        <Badge variant="secondary">
                          {text(statusLabel(it.status))}
                        </Badge>
                        {it.approved && (
                          <Badge variant="secondary" className={openTone}>
                            {text("Preapproved")}
                          </Badge>
                        )}
                      </div>
                    </TableCell>
                    <TableCell className="font-mono text-xs">
                      <RecordLink kind="customers" id={it.customer_id} />
                    </TableCell>
                    <TableCell className="font-mono text-xs">
                      <RecordLink
                        kind="subscriptions"
                        id={it.subscription_id}
                      />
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
                    <TableCell>
                      <Blockers blockers={it.blockers} />
                    </TableCell>
                  </TableRow>
                )
              })}
            </TableBody>
          </Table>
        </div>
      )}

      <Dialog
        open={modal !== null}
        onOpenChange={(open) => {
          if (!open && !submitting) setModal(null)
        }}
      >
        <DialogContent>
          <DialogHeader>
            <DialogTitle>
              {modal === "approve" ? (
                <AdminMessage id="Approve outbox actions" />
              ) : (
                <AdminMessage id="Discard outbox items" />
              )}
            </DialogTitle>
            <DialogDescription>
              {modal === "approve" ? (
                readOnly ? (
                  <AdminMessage id="No outbound PSP write or customer notice sends under readonly writes. Pre-approvals stay parked until writes are raised to limited or full. Discard works now." />
                ) : (
                  <AdminMessage id="Every queued outbound write re-checks live provider and billing state before sending and self-cancels if state moved." />
                )
              ) : (
                <AdminMessage id="Discarding permanently cancels unsent queued writes or held customer notices and prevents them from re-queuing." />
              )}
            </DialogDescription>
          </DialogHeader>
          <form onSubmit={submitModal} className="grid gap-4">
            <div className="grid gap-2">
              <Label htmlFor={adminId("pending-actions-reason")}>
                <AdminMessage id="Reason" />
              </Label>
              <Textarea
                id={adminId("pending-actions-reason")}
                value={reason}
                onChange={(e) => setReason(e.target.value)}
                placeholder={text("Explain why you are taking this action")}
                required
                rows={3}
              />
            </div>

            {modal === "approve" && needsDestructiveConfirm && (
              <div className="grid gap-1 rounded-md border p-3 text-sm">
                <label className="flex items-start gap-2">
                  <input
                    type="checkbox"
                    checked={destructiveConfirmed}
                    onChange={(e) => setDestructiveConfirmed(e.target.checked)}
                    className="mt-0.5"
                  />
                  <span>
                    <AdminMessage id="Confirm single-action destructive admission for selected destructive items" />
                  </span>
                </label>
                <p className="text-xs text-muted-foreground">
                  <AdminMessage id="Destructive confirmation clears disarmed only for the approved actions you selected." />
                </p>
              </div>
            )}

            {actionError && (
              <p role="alert" className="text-sm text-destructive">
                {actionError}
              </p>
            )}

            <DialogFooter>
              <Button
                type="button"
                variant="outline"
                disabled={submitting}
                onClick={() => setModal(null)}
              >
                <AdminMessage id="Cancel" />
              </Button>
              <Button
                type="submit"
                variant={modal === "discard" ? "destructive" : "default"}
                disabled={
                  submitting ||
                  reason.trim().length === 0 ||
                  modalSelectionEmpty
                }
              >
                {modal === "approve"
                  ? `${text("Approve selected")} (${approvableSelected.length})`
                  : `${text("Discard selected")} (${discardableSelected.length})`}
              </Button>
            </DialogFooter>
          </form>
        </DialogContent>
      </Dialog>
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
