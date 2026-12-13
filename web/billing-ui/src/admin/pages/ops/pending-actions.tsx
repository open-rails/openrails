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
import {
  PAGE_SIZES,
  useCursorPages,
  type CursorPages,
} from "#orba/lib/cursor-pages"
import { errorText } from "#orba/lib/error-text"
import {
  customerLabel,
  formatCard,
  formatDate,
  formatNativeAmount,
  shortId,
} from "#orba/lib/format"
import { MAX_BATCH_ITEMS } from "#orck/wire"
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

const PRIMARY_CATEGORIES: Category[] = ["charge", "provider_write"]

const CATEGORY_ORDER: Category[] = ["charge", "provider_write", "reconcile"]

const CATEGORIES: Record<Category, string> = {
  charge: "Charges",
  reconcile: "Reconcile",
  provider_write: "Provider writes",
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
    return "No outbound PSP write sends under readonly writes. Pre-approvals stay parked until writes are raised to limited or full. Discard works now."
  }
  return "Every queued outbound write re-checks live provider and billing state before sending and self-cancels if state moved."
}

// outboxStatusBanner produces status-accurate operator copy distinguishing
// queued/unsent rows from in-flight, outcome-uncertain, and retrying actions.
export function outboxStatusBanner(
  items: Pick<PendingActionItem, "status">[]
): { summary: string; warning: string | null } {
  let inFlight = 0
  let needsVerify = 0
  let retryable = 0
  for (const it of items) {
    if (it.status === "in_flight") inFlight++
    else if (it.status === "unknown_needs_verify") needsVerify++
    else if (it.status === "failed_retryable") retryable++
  }

  const warningParts: string[] = []
  if (inFlight > 0) {
    warningParts.push(
      `${inFlight.toLocaleString()} ${inFlight === 1 ? "action is" : "actions are"} currently in flight`
    )
  }
  if (needsVerify > 0) {
    warningParts.push(
      `${needsVerify.toLocaleString()} ${needsVerify === 1 ? "action has" : "actions have"} an uncertain outcome (needs verification)`
    )
  }

  const warning =
    warningParts.length > 0
      ? `Some actions on this page may already have reached a provider: ${warningParts.join(" and ")}. They cannot be discarded until settled.`
      : null

  if (warning) {
    return {
      summary:
        "Queued (pending) actions have not been sent to a provider yet; in-flight, needs-verification, and retryable actions have already been attempted.",
      warning,
    }
  }
  if (retryable > 0) {
    return {
      summary:
        "Queued (pending) actions have not been sent to a provider yet; failed-retryable actions already had a prior attempt and are waiting to retry.",
      warning: null,
    }
  }
  return {
    summary:
      "Queued (pending) actions have not been sent to a provider yet. Actions that are in flight, awaiting verification, or retrying will be flagged here.",
    warning: null,
  }
}

// categoryCountsFromTotals computes merchant-wide category tab counts from
// server-computed totals independently of the active page or category filter.
export function categoryCountsFromTotals(
  totals: PendingActions["totals"] | undefined,
  fallbackItems: Pick<PendingActionItem, "category">[]
): Record<string, number> {
  const map: Record<string, number> = { all: 0 }
  for (const c of CATEGORY_ORDER) map[c] = 0
  if (totals && totals.length > 0) {
    for (const t of totals) {
      map[t.category] = (map[t.category] ?? 0) + t.count
      map.all += t.count
    }
    return map
  }
  map.all = fallbackItems.length
  for (const it of fallbackItems) {
    map[it.category] = (map[it.category] ?? 0) + 1
  }
  return map
}

export function PendingActionsPage() {
  return usePendingActions() ? <PendingActionsView /> : null
}

function PendingActionsView() {
  const { adminQueries } = useAdminServices()
  const config = useMerchantConfig()
  const canReadSupport = useAdminArea()
  const canManage = usePendingActionsUpdates()
  const [category, setCategory] = React.useState<"all" | Category>("all")
  const pages = useCursorPages(category, 25)
  const { data: psps } = useQuery({ ...adminQueries.psps(), enabled: config })
  const pending = useQuery(
    adminQueries.pendingActions({
      category: category === "all" ? undefined : category,
      limit: pages.size,
      cursor: pages.cursor || undefined,
    })
  )
  const psp = (id: string | null) =>
    id ? (psps?.data.find((p) => p.id === id)?.key ?? shortId(id, 12)) : "—"

  return (
    <div className="flex flex-col gap-4">
      <div>
        <h1 className="text-2xl font-semibold tracking-tight">
          Provider Outbox
        </h1>
        <p className="text-sm text-muted-foreground">
          Outbound PSP writes waiting on writes mode or approval required for
          cancels, deletes, and refunds. Future dunning retries live under{" "}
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
        fetching={pending.isFetching}
        error={pending.error}
        canManage={canManage}
        category={category}
        onCategoryChange={setCategory}
        pages={pages}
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
            No outbound PSP write sends under readonly writes. Pre-approvals
            stay parked until writes are raised to limited or full in{" "}
            {providerAccessLink}. Discard works now.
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
  fetching,
  error,
  canManage,
  category,
  onCategoryChange,
  pages,
  psp,
}: {
  pending?: PendingActions
  loading: boolean
  fetching: boolean
  error: Error | null
  canManage: boolean
  category: "all" | Category
  onCategoryChange: (next: "all" | Category) => void
  pages: CursorPages
  psp: (id: string | null) => string
}) {
  const { id: adminId } = useAdminUI()
  const { adminMutations } = useAdminServices()
  const queryClient = useQueryClient()

  const [search, setSearch] = React.useState("")
  const [selected, setSelected] = React.useState<
    Map<string, PendingActionItem>
  >(() => new Map())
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

  const pageItems = React.useMemo<PendingActionRow[]>(
    () => pending?.items ?? [],
    [pending?.items]
  )
  const totals = React.useMemo(() => pending?.totals ?? [], [pending?.totals])
  const hasMore = Boolean(pending?.has_more || pending?.next_cursor)
  const nextCursor = pending?.next_cursor ?? null

  const counts = React.useMemo(
    () => categoryCountsFromTotals(totals, pageItems),
    [totals, pageItems]
  )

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

  const trimmedSearch = search.trim().toLowerCase()
  const items = React.useMemo<PendingActionRow[]>(() => {
    if (!trimmedSearch) return pageItems
    return pageItems.filter((it) => {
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
  }, [pageItems, trimmedSearch, psp])

  const statusBanner = React.useMemo(
    () => outboxStatusBanner(pageItems),
    [pageItems]
  )

  // Keep selected items fresh when the current page reloads, dropping any
  // refreshed rows that are no longer selectable without mutating state in an effect.
  const effectiveSelected = React.useMemo(() => {
    if (selected.size === 0 || pageItems.length === 0) return selected
    let changed = false
    const next = new Map(selected)
    for (const it of pageItems) {
      const key = itemKey(it)
      if (!next.has(key)) continue
      if (!it.can_approve && !it.can_discard) {
        next.delete(key)
        changed = true
      } else if (next.get(key) !== it) {
        next.set(key, it)
        changed = true
      }
    }
    return changed ? next : selected
  }, [selected, pageItems])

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

  const selectedItems = React.useMemo(
    () => Array.from(effectiveSelected.values()),
    [effectiveSelected]
  )
  const selectedCount = selectedItems.length
  const remainingCapacity = Math.max(0, MAX_BATCH_ITEMS - selectedCount)
  const batchLimitReached = remainingCapacity === 0

  const approvableSelected = selectedItems.filter(
    (it) => it.source === "action" && it.can_approve
  )
  const discardableSelected = selectedItems.filter((it) => it.can_discard)
  const needsDestructiveConfirm = approvableSelected.some(
    (it) => it.requires_destructive_confirm
  )

  const visibleSelectable = items.filter(
    (it) => it.can_approve || it.can_discard
  )
  const allVisibleSelected =
    visibleSelectable.length > 0 &&
    visibleSelectable.every((it) => effectiveSelected.has(itemKey(it)))
  const someVisibleSelected = visibleSelectable.some((it) =>
    effectiveSelected.has(itemKey(it))
  )

  const toggleItem = (it: PendingActionItem) => {
    const key = itemKey(it)
    setSelected(() => {
      const next = new Map(effectiveSelected)
      if (next.has(key)) next.delete(key)
      else if (next.size < MAX_BATCH_ITEMS) next.set(key, it)
      return next
    })
  }

  const toggleAllVisible = () => {
    setSelected(() => {
      const next = new Map(effectiveSelected)
      if (
        allVisibleSelected ||
        (next.size >= MAX_BATCH_ITEMS && someVisibleSelected)
      ) {
        for (const it of visibleSelectable) next.delete(itemKey(it))
      } else {
        for (const it of visibleSelectable) {
          if (next.size >= MAX_BATCH_ITEMS) break
          next.set(itemKey(it), it)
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
      setSelected(new Map())
      setModal(null)
      pages.first()
    } catch (err) {
      setActionError(errorText(err).text)
    }
  }

  const submitting = approveMutation.isPending || discardMutation.isPending
  const modalSelectionEmpty =
    (modal === "approve" && approvableSelected.length === 0) ||
    (modal === "discard" && discardableSelected.length === 0)

  const pageStart = pages.page * pages.size
  const activeTotal = counts[category] ?? 0
  const showPagination = pages.page > 0 || hasMore

  return (
    <section className="flex flex-col gap-3">
      {pending && (
        <div className="flex flex-col gap-1.5">
          <p
            className="text-xs text-muted-foreground"
            data-testid="outbox-status-banner"
          >
            {statusBanner.summary} As of {formatDate(pending.at)}.
          </p>
          {statusBanner.warning && (
            <p
              role="alert"
              data-testid="outbox-in-flight-warning"
              className="rounded-md border border-held/40 bg-held-surface px-3 py-2 text-xs text-held"
            >
              {statusBanner.warning}
            </p>
          )}
        </div>
      )}

      {pending && totals.length > 0 && (
        <div className={STAT_TILES_4}>
          {totals.map((t) => (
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
            onCategoryChange(v as "all" | Category)
            setSelected(new Map())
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

        {canManage && selectedCount > 0 && (
          <div className="flex flex-wrap items-center gap-2">
            <span
              data-testid="outbox-batch-capacity"
              className={`text-xs tabular-nums ${batchLimitReached ? "font-medium text-held" : "text-muted-foreground"}`}
            >
              {selectedCount.toLocaleString()} /{" "}
              {MAX_BATCH_ITEMS.toLocaleString()} selected (
              {batchLimitReached
                ? "batch limit reached"
                : `${remainingCapacity.toLocaleString()} remaining`}
              )
            </span>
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
              onClick={() => setSelected(new Map())}
            >
              Clear selection
            </Button>
          </div>
        )}
      </div>

      {(pageItems.length > 0 || trimmedSearch.length > 0 || counts.all > 0) && (
        <div className="flex flex-wrap items-center justify-between gap-2">
          <Input
            type="search"
            aria-label="Filter outbox items"
            className="h-8 w-full max-w-sm"
            value={search}
            placeholder={
              showPagination
                ? "Filter this page by customer, subscription, kind, PSP, or reason..."
                : "Filter by customer, subscription, kind, PSP, or reason..."
            }
            onChange={(e) => {
              setSearch(e.target.value)
            }}
          />
          <div className="flex items-center gap-2 text-xs text-muted-foreground">
            <label htmlFor={adminId("outbox-page-size")}>Per page</label>
            <select
              id={adminId("outbox-page-size")}
              className="h-8 rounded-md border bg-background px-2 text-xs text-foreground"
              value={pages.size}
              onChange={(e) => {
                const next = Number(e.target.value)
                pages.setSize(PAGE_SIZES.includes(next) ? next : 25)
              }}
            >
              {PAGE_SIZES.map((n) => (
                <option key={n} value={n}>
                  {n}
                </option>
              ))}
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
            ? "No items on this page match this filter."
            : category === "all"
              ? "No outbound provider writes are queued."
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
                        disabled={
                          visibleSelectable.length === 0 ||
                          (batchLimitReached && !someVisibleSelected)
                        }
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
                {items.map((it) => {
                  const key = itemKey(it)
                  const selectable = it.can_approve || it.can_discard
                  const isSelected = effectiveSelected.has(key)
                  const disabled =
                    !selectable || (!isSelected && batchLimitReached)
                  return (
                    <TableRow key={key} data-category={it.category}>
                      {canManage && (
                        <TableCell className="w-8">
                          <input
                            type="checkbox"
                            aria-label="Select item"
                            checked={isSelected}
                            disabled={disabled}
                            title={
                              !isSelected && batchLimitReached
                                ? `Batch limit of ${MAX_BATCH_ITEMS} items reached`
                                : undefined
                            }
                            onChange={() => toggleItem(it)}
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
          {showPagination && (
            <div
              className="flex flex-wrap items-center justify-between gap-2 text-xs text-muted-foreground"
              data-testid="outbox-pagination"
            >
              <span className="tabular-nums">
                {trimmedSearch
                  ? `Showing ${items.length.toLocaleString()} matching on page ${pages.page + 1}`
                  : `Showing ${(pageStart + 1).toLocaleString()}–${(pageStart + items.length).toLocaleString()}${activeTotal >= pageStart + items.length ? ` of ${activeTotal.toLocaleString()}` : ""}`}
              </span>
              <div className="flex items-center gap-2">
                {pages.page > 0 && (
                  <Button
                    size="sm"
                    variant="outline"
                    disabled={fetching}
                    onClick={pages.first}
                  >
                    First
                  </Button>
                )}
                <Button
                  size="sm"
                  variant="outline"
                  disabled={pages.page === 0 || fetching}
                  onClick={pages.previous}
                >
                  Previous
                </Button>
                <span className="tabular-nums">Page {pages.page + 1}</span>
                <Button
                  size="sm"
                  variant="outline"
                  disabled={!hasMore || !nextCursor || fetching}
                  onClick={() => nextCursor && pages.next(nextCursor)}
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
                : "Discarding permanently cancels unsent queued provider writes and prevents them from re-queuing. In-flight or outcome-uncertain actions cannot be discarded."}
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
