import { useAdminUI } from "#orba/ui-context"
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
import { Input } from "#orba/components/ui/input"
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
  customerLabel,
  formatCard,
  formatDate,
  formatNativeAmount,
  shortId,
} from "#orba/lib/format"
import type {
  CustomerContact,
  PendingActionControls,
  PendingActionItem,
  PendingActions,
} from "#orck/wire"

type PendingActionRow = PendingActionItem & {
  customer_contact?: CustomerContact | null
}

type Category = PendingActionItem["category"]

const PRIMARY_CATEGORIES: Category[] = ["charge", "provider_write", "message"]

const CATEGORY_ORDER: Category[] = [
  "charge",
  "provider_write",
  "message",
  "reconcile",
]

const CATEGORIES: Record<Category, string> = {
  charge: "Charges",
  reconcile: "Reconcile",
  provider_write: "Provider writes",
  message: "Messages",
}

const KIND_LABELS: Record<string, string> = {
  provider_cancel: "Cancel at provider",
  manual_rebill: "Manual rebill",
  refund: "Refund",
  subscription_collection: "Charge renewal",
  invoice_collection: "Charge invoice",
  card_sale: "Card charge",
  tier_change: "Change tier",
  price_migration_push: "Push price migration",
  price_migration_release: "Release price migration",
  method_delete: "Delete payment method",
  nmi_schedule_pause: "Pause NMI schedule",
  nmi_card_vault: "Update NMI vault",
  nmi_vault_discard: "Discard NMI vault",
  nmi_payment_source_update: "Update NMI payment source",
  nmi_recurring_confirmation: "Confirm NMI schedule",
  stripe_resume_subscription: "Resume Stripe subscription",
  stripe_payment_method_domain: "Register Stripe domain",
  stripe_subscription_item: "Update Stripe item",
  customer_notice: "Customer notice",
}

export function kindLabel(kind: string): string {
  if (KIND_LABELS[kind]) return KIND_LABELS[kind]
  const cleaned = kind
    .replace(/^openrails\./, "")
    .replaceAll(/[._]/g, " ")
    .trim()
  return cleaned ? cleaned.charAt(0).toUpperCase() + cleaned.slice(1) : kind
}

// compactId keeps UUIDv7-prefixed identifiers distinguishable by showing both
// their prefix and trailing random characters (e.g. sub_01a2…9f02).
export function compactId(id: string): string {
  return id.length > 14 ? `${id.slice(0, 8)}…${id.slice(-4)}` : id
}

// humanizeOutboxReason turns internal worker/scheduler reason strings into
// concise operator-facing copy.
export function humanizeOutboxReason(
  reason: string | null | undefined,
  kind?: string
): string {
  const raw = (reason ?? "").trim()
  if (!raw) return "—"
  const resumed = raw.match(
    /^resumed recurring recovery,\s*budget day\s+(\d{4}-\d{2}-\d{2})$/i
  )
  if (resumed) return `Resumed dunning retry (${resumed[1]})`
  if (/^resumed recurring recovery\b/i.test(raw)) return "Resumed dunning retry"
  if (
    /^terminal lifecycle outcome;\s*the provider schedule must stop billing$/i.test(
      raw
    )
  ) {
    if (kind === "nmi_schedule_pause") {
      return "Waiting on new card — pause recurring billing at provider"
    }
    return "Subscription ended — stop recurring billing at provider"
  }
  if (
    /^user cancellation;\s*the provider schedule must stop billing$/i.test(raw)
  ) {
    return "Customer canceled — stop recurring billing at provider"
  }
  if (
    /^merchant cancellation;\s*the provider schedule must stop billing$/i.test(
      raw
    )
  ) {
    return "Merchant canceled — stop recurring billing at provider"
  }
  return raw
}

const openTone = "bg-settled-surface text-settled"
const heldTone = "bg-held-surface text-held"

const money = (amount: string | null, currency: string | null) =>
  amount !== null && currency ? formatNativeAmount(amount, currency) : "—"

const itemKey = (it: Pick<PendingActionItem, "source" | "id">) =>
  `${it.source}:${it.id}`

// approveModalDescription explains whether approved actions run immediately
// or stay parked, distinguishing a disarmed billing book from read-only writes.
export function approveModalDescription(
  controls?: PendingActionControls
): string {
  const bookDisarmed = controls?.book_armed === false
  const readOnlyWrites = controls?.writes === "readonly"
  if (bookDisarmed && readOnlyWrites) {
    return "This database is a disarmed copy of the billing book and writes are read-only. Pre-approvals stay parked until the book is armed and writes are raised to limited or full. Discard works now."
  }
  if (bookDisarmed) {
    return "This database is a disarmed copy of the billing book. Pre-approvals stay parked until the book is armed. Discard works now."
  }
  if (readOnlyWrites) {
    return "No outbound PSP write or customer notice sends under readonly writes. Pre-approvals stay parked until writes are raised to limited or full. Discard works now."
  }
  return "Every queued outbound write re-checks live provider and billing state before sending and self-cancels if state moved."
}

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
          Provider Outbox
        </h1>
        <p className="text-sm text-muted-foreground">
          Outbound PSP writes and held customer notices waiting on writes mode
          or approval required for cancels, deletes, and refunds. Future dunning
          retries live under{" "}
          {canReadSupport ? (
            <Link className="underline" to="/subscriptions/dunning">
              Subscriptions › Dunning
            </Link>
          ) : (
            "Subscriptions › Dunning"
          )}
          {"."}
        </p>
      </div>
      {pending.data && (
        <Controls controls={pending.data.controls} canReadConfig={config} />
      )}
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

function Controls({
  controls,
  canReadConfig,
}: {
  controls: PendingActionControls
  canReadConfig: boolean
}) {
  const tone = (ok: boolean) => (ok ? openTone : heldTone)
  const providerAccessLink = canReadConfig ? (
    <Link to="/settings/psps#provider-access" className="underline">
      Settings › Payment providers
    </Link>
  ) : (
    "Settings › Payment providers"
  )
  return (
    <Card>
      <CardHeader>
        <CardTitle className="text-sm">Controls now</CardTitle>
      </CardHeader>
      <CardContent className="grid gap-2 text-sm">
        <div className="flex flex-wrap gap-2">
          <Badge
            variant="secondary"
            className={tone(controls.writes === "full")}
          >
            Writes: {controls.writes}
          </Badge>
          <Badge
            variant="secondary"
            className={tone(controls.destructive_armed)}
          >
            Destructive actions:{" "}
            {controls.destructive_armed ? "armed" : "disarmed"}
          </Badge>
          <Badge variant="secondary" className={tone(controls.book_armed)}>
            Book: {controls.book_armed ? "armed" : "disarmed"}
          </Badge>
        </div>
        <p className="text-muted-foreground">
          Every queued outbound write re-checks live provider and billing state
          before sending and self-cancels if state moved.
        </p>
        {!controls.book_armed && (
          <p className="text-held">
            This database is a disarmed copy of the billing book. No outbound
            write runs until the book is armed.
          </p>
        )}
        {controls.writes === "readonly" && (
          <p className="text-held">
            No outbound PSP write or customer notice sends under readonly
            writes. Pre-approvals stay parked until writes are raised to limited
            or full in {providerAccessLink}. Discard works now.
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
  const { id: adminId } = useAdminUI()
  const { adminMutations } = useAdminServices()
  const queryClient = useQueryClient()

  const [category, setCategory] = React.useState<"all" | Category>("all")
  const [search, setSearch] = React.useState("")
  const [page, setPage] = React.useState(0)
  const [pageSize, setPageSize] = React.useState<25 | 50>(25)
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
          PRIMARY_CATEGORIES.includes(c) ||
          (counts[c] ?? 0) > 0 ||
          category === c
      ),
    [counts, category]
  )

  const categoryItems = React.useMemo<PendingActionRow[]>(
    () =>
      category === "all"
        ? allItems
        : allItems.filter((it) => it.category === category),
    [allItems, category]
  )
  const trimmedSearch = search.trim().toLowerCase()
  const items = React.useMemo<PendingActionRow[]>(() => {
    if (!trimmedSearch) return categoryItems
    return categoryItems.filter((it) => {
      const pspName = it.psp_id ? psp(it.psp_id) : (it.rail ?? "")
      const contact = it.customer_contact
      const haystack = [
        it.id,
        it.kind,
        kindLabel(it.kind),
        it.status,
        it.customer_id ?? "",
        contact?.name ?? "",
        contact?.username ?? "",
        contact?.email ?? "",
        it.subscription_id ?? "",
        pspName,
        it.reason ?? "",
        humanizeOutboxReason(it.reason, it.kind),
      ]
        .join(" ")
        .toLowerCase()
      return haystack.includes(trimmedSearch)
    })
  }, [categoryItems, trimmedSearch, psp])

  const pageCount = Math.max(1, Math.ceil(items.length / pageSize))
  const safePage = Math.min(page, pageCount - 1)
  const pageStart = safePage * pageSize
  const pagedItems = React.useMemo(
    () => items.slice(pageStart, pageStart + pageSize),
    [items, pageStart, pageSize]
  )

  const hasAnyAmount = React.useMemo(
    () => items.some((it) => it.amount !== null && Boolean(it.currency)),
    [items]
  )
  const hasAnyMethod = React.useMemo(
    () =>
      items.some((it) =>
        Boolean(it.payment_method?.last4 || it.payment_method?.wallet)
      ),
    [items]
  )

  // Scope selection strictly to currently visible items so switching tabs or
  // filtering never leaves stale out-of-category items selected.
  const selectedItems = React.useMemo(
    () => items.filter((it) => selected.has(itemKey(it))),
    [items, selected]
  )
  const approvableSelected = selectedItems.filter(
    (it) => it.source === "action" && it.can_approve
  )
  const discardableSelected = selectedItems.filter((it) => it.can_discard)
  const needsDestructiveConfirm = approvableSelected.some(
    (it) => it.requires_destructive_confirm
  )

  const MAX_BATCH_ITEMS = 500
  const visibleSelectable = pagedItems.filter(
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
          items: discardableSelected.slice(0, MAX_BATCH_ITEMS).map((it) => ({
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
      setActionError(errorText(err).text)
    }
  }

  const submitting = approveMutation.isPending || discardMutation.isPending
  const modalSelectionEmpty =
    (modal === "approve" && approvableSelected.length === 0) ||
    (modal === "discard" && discardableSelected.length === 0)

  return (
    <section className="flex flex-col gap-3">
      {pending && (
        <p className="text-xs text-muted-foreground">
          Nothing here has been sent to a provider. As of{" "}
          {formatDate(pending.at)}.
        </p>
      )}

      {pending && pending.totals.length > 0 && (
        <div className={STAT_TILES_4}>
          {pending.totals.map((t) => (
            <Card key={`${t.category}-${t.currency ?? ""}`}>
              <CardHeader className="pb-1">
                <CardTitle className="text-xs font-medium text-muted-foreground">
                  {CATEGORIES[t.category]}
                  {t.currency ? ` · ${t.currency}` : ""}
                </CardTitle>
              </CardHeader>
              <CardContent>
                <p className="text-2xl font-semibold tabular-nums">
                  {t.count.toLocaleString()}
                </p>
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
          onValueChange={(v) => {
            setCategory(v as "all" | Category)
            setSelected(new Set())
            setPage(0)
          }}
        >
          <TabsList className="h-auto flex-wrap">
            <TabsTrigger value="all">
              All categories ({counts.all.toLocaleString()})
            </TabsTrigger>
            {visibleCategories.map((c) => (
              <TabsTrigger key={c} value={c}>
                {CATEGORIES[c]} ({(counts[c] ?? 0).toLocaleString()})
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
              Approve selected ({approvableSelected.length})
            </Button>
            <Button
              size="sm"
              variant="destructive"
              disabled={discardableSelected.length === 0 || submitting}
              onClick={() => openModal("discard")}
            >
              Discard selected ({discardableSelected.length})
            </Button>
            <Button
              size="sm"
              variant="ghost"
              disabled={submitting}
              onClick={() => setSelected(new Set())}
            >
              Clear selection
            </Button>
          </div>
        )}
      </div>

      {allItems.length > 0 && (
        <div className="flex flex-wrap items-center justify-between gap-2">
          <Input
            type="search"
            aria-label="Filter outbox items"
            className="h-8 w-full max-w-sm"
            value={search}
            placeholder="Filter by customer, subscription, kind, PSP, or reason..."
            onChange={(e) => {
              setSearch(e.target.value)
              setSelected(new Set())
              setPage(0)
            }}
          />
          <div className="flex items-center gap-2 text-xs text-muted-foreground">
            <label htmlFor={adminId("outbox-page-size")}>Per page</label>
            <select
              id={adminId("outbox-page-size")}
              className="h-8 rounded-md border bg-background px-2 text-xs text-foreground"
              value={pageSize}
              onChange={(e) => {
                setPageSize(Number(e.target.value) === 50 ? 50 : 25)
                setPage(0)
              }}
            >
              <option value={25}>25</option>
              <option value={50}>50</option>
            </select>
          </div>
        </div>
      )}

      {feedback && (
        <p role="status" className="text-settled text-sm">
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
          {errorText(error).text}
        </p>
      ) : loading ? (
        <p role="status" className="text-sm text-muted-foreground">
          Loading…
        </p>
      ) : !items.length ? (
        <p className="text-sm text-muted-foreground">
          {trimmedSearch
            ? "No queued items match this filter."
            : category === "all"
              ? "No outbound provider writes or held notices are queued."
              : "No queued items in this category."}
        </p>
      ) : (
        <>
          <div className="overflow-x-auto rounded-md border">
            <Table>
              <TableHeader>
                <TableRow className="hover:bg-transparent">
                  {canManage && (
                    <TableHead className="w-8">
                      <input
                        type="checkbox"
                        aria-label="Select all visible"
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
                    ...(hasAnyAmount ? ["Amount"] : []),
                    ...(hasAnyMethod ? ["Method"] : []),
                    "PSP",
                    "Reason",
                  ].map((h) => (
                    <TableHead key={h} className="text-muted-foreground">
                      {h}
                    </TableHead>
                  ))}
                </TableRow>
              </TableHeader>
              <TableBody>
                {pagedItems.map((it) => {
                const key = itemKey(it)
                const selectable = it.can_approve || it.can_discard
                return (
                  <TableRow key={key} data-category={it.category}>
                    {canManage && (
                      <TableCell className="w-8">
                        <input
                          type="checkbox"
                          aria-label="Select item"
                          checked={selected.has(key)}
                          disabled={!selectable}
                          onChange={() => toggleItem(key)}
                        />
                      </TableCell>
                    )}
                    <TableCell className="text-xs whitespace-nowrap tabular-nums">
                      {formatDate(it.at)}
                    </TableCell>
                    <TableCell className="text-xs whitespace-nowrap">
                      <span className="font-medium" title={it.kind}>
                        {kindLabel(it.kind)}
                      </span>
                      <span
                        className="block font-mono text-muted-foreground"
                        title={it.id}
                      >
                        {compactId(it.id)}
                      </span>
                    </TableCell>
                    <TableCell className="max-w-52 whitespace-normal">
                      <div className="flex flex-wrap gap-1">
                        <Badge variant="secondary">
                          {statusLabel(it.status)}
                        </Badge>
                        {it.approved && (
                          <Badge variant="secondary" className={openTone}>
                            Preapproved
                          </Badge>
                        )}
                        {it.blockers.map((b) => (
                          <Badge
                            key={b}
                            variant="secondary"
                            className={heldTone}
                          >
                            {statusLabel(b)}
                          </Badge>
                        ))}
                      </div>
                    </TableCell>
                    <TableCell className="max-w-44 truncate text-xs">
                      <CustomerLink
                        id={it.customer_id}
                        contact={it.customer_contact}
                      />
                    </TableCell>
                    <TableCell className="font-mono text-xs whitespace-nowrap">
                      <RecordLink
                        kind="subscriptions"
                        id={it.subscription_id}
                      />
                    </TableCell>
                    {hasAnyAmount && (
                      <TableCell className="text-xs whitespace-nowrap tabular-nums">
                        {money(it.amount, it.currency)}
                      </TableCell>
                    )}
                    {hasAnyMethod && (
                      <TableCell className="text-xs whitespace-nowrap">
                        {it.payment_method?.last4
                          ? formatCard(it.payment_method)
                          : it.payment_method?.wallet
                            ? shortId(it.payment_method.wallet, 10)
                            : "—"}
                      </TableCell>
                    )}
                    <TableCell className="text-xs whitespace-nowrap">
                      {it.psp_id ? psp(it.psp_id) : (it.rail ?? "—")}
                    </TableCell>
                      <TableCell
                        className="min-w-44 text-xs [overflow-wrap:anywhere] whitespace-normal"
                        title={it.reason ?? undefined}
                      >
                        {humanizeOutboxReason(it.reason, it.kind)}
                      </TableCell>
                    </TableRow>
                  )
                })}
              </TableBody>
            </Table>
          </div>
          {items.length > pageSize && (
            <div
              className="flex flex-wrap items-center justify-between gap-2 text-xs text-muted-foreground"
              data-testid="outbox-pagination"
            >
              <span>
                Showing {(pageStart + 1).toLocaleString()}–
                {Math.min(pageStart + pageSize, items.length).toLocaleString()}{" "}
                of {items.length.toLocaleString()}
              </span>
              <div className="flex items-center gap-2">
                <Button
                  size="sm"
                  variant="outline"
                  disabled={safePage === 0}
                  onClick={() => setPage((p) => Math.max(0, p - 1))}
                >
                  Previous
                </Button>
                <span className="tabular-nums">
                  Page {safePage + 1} of {pageCount}
                </span>
                <Button
                  size="sm"
                  variant="outline"
                  disabled={safePage + 1 >= pageCount}
                  onClick={() => setPage((p) => Math.min(pageCount - 1, p + 1))}
                >
                  Next
                </Button>
              </div>
            </div>
          )}
        </>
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
              {modal === "approve"
                ? "Approve outbox actions"
                : "Discard outbox items"}
            </DialogTitle>
            <DialogDescription>
              {modal === "approve"
                ? approveModalDescription(pending?.controls)
                : "Discarding permanently cancels unsent queued writes or held customer notices and prevents them from re-queuing."}
            </DialogDescription>
          </DialogHeader>
          <form onSubmit={submitModal} className="grid gap-4">
            <div className="grid gap-2">
              <Label htmlFor={adminId("pending-actions-reason")}>Reason</Label>
              <Textarea
                id={adminId("pending-actions-reason")}
                value={reason}
                onChange={(e) => setReason(e.target.value)}
                placeholder="Explain why you are taking this action"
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
                    Confirm single-action destructive admission for selected
                    destructive items
                  </span>
                </label>
                <p className="text-xs text-muted-foreground">
                  Destructive confirmation clears disarmed only for the approved
                  actions you selected.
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
                Cancel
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
                  ? `Approve selected (${approvableSelected.length})`
                  : `Discard selected (${discardableSelected.length})`}
              </Button>
            </DialogFooter>
          </form>
        </DialogContent>
      </Dialog>
    </section>
  )
}

function CustomerLink({
  id,
  contact,
}: {
  id: string | null
  contact?: CustomerContact | null
}) {
  if (!id) return <>—</>
  const label = customerLabel(contact)
  const emailHint =
    contact?.username && contact.email ? contact.email : undefined
  if (label) {
    return (
      <Link
        className="font-medium underline"
        to={`/customers/${id}`}
        title={emailHint}
      >
        {label}
      </Link>
    )
  }
  return (
    <Link className="font-mono underline" to={`/customers/${id}`} title={id}>
      {compactId(id)}
    </Link>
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
    <Link className="underline" to={`/${kind}/${id}`} title={id}>
      {compactId(id)}
    </Link>
  )
}
