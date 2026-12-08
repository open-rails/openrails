import { AdminMessage, useAdminUI } from "#orba/ui-context"
import { useAdminServices } from "#orba/context"
import * as React from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import type { ColumnDef } from "@tanstack/react-table"
import { Link, useSearchParams } from "#orba/router"

import { CursorPager } from "#orba/components/cursor-pager"
import { DataTable } from "#orba/components/data-table"
import { StatusBadge } from "#orba/components/status-badge"
import { Badge } from "#orba/components/ui/badge"
import { Button } from "#orba/components/ui/button"
import {
  Card,
  CardContent,
  CardDescription,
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
import { useConfirm } from "#orba/lib/confirm"
import {
  useCatalogAdminUpdates,
  useCatalogArea,
} from "#orba/lib/capabilities"
import { useCursorPages, useUrlCursor } from "#orba/lib/cursor-pages"
import { DIALOG_FORM } from "#orba/lib/dialog-width"
import { errorText } from "#orba/lib/error-text"
import {
  formatDate,
  formatNativeAmount,
  isPositiveDecimal,
  nativeAmountFromInput,
  shortId,
  supportedCurrencies,
} from "#orba/lib/format"
import type {
  CreateDiscountCodeParams,
  CreateDiscountParams,
  Discount,
  DiscountCode,
  UpdateDiscountCodeParams,
  UpdateDiscountParams,
} from "#orck/wire"

type DiscountStatusFilter = "" | "active" | "archived"
type CodeStatusFilter = "" | "active" | "inactive"

function formatPercentBps(bps: number): string {
  const whole = Math.floor(bps / 100)
  const frac = bps % 100
  if (frac === 0) return `${whole}%`
  return `${whole}.${String(frac).padStart(2, "0").replace(/0+$/, "")}%`
}

function parsePercentToBps(input: string): number | null {
  const trimmed = input.trim()
  const match = /^(\d{1,3})(?:\.(\d{1,2}))?$/.exec(trimmed)
  if (!match) return null
  const bps =
    Number(match[1]) * 100 + Number((match[2] ?? "").padEnd(2, "0"))
  return bps >= 1 && bps <= 10000 ? bps : null
}

function parseOptionalPositiveInt(
  input: string
): { ok: true; value?: number } | { ok: false } {
  const trimmed = input.trim()
  if (!trimmed) return { ok: true, value: undefined }
  if (!/^\d+$/.test(trimmed)) return { ok: false }
  const n = Number(trimmed)
  if (!Number.isSafeInteger(n) || n <= 0) return { ok: false }
  return { ok: true, value: n }
}

function toDatetimeLocal(iso: string | null | undefined): string {
  if (!iso) return ""
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return ""
  const pad = (n: number) => String(n).padStart(2, "0")
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}T${pad(d.getHours())}:${pad(d.getMinutes())}`
}

function fromDatetimeLocal(value: string): string | undefined {
  const trimmed = value.trim()
  if (!trimmed) return undefined
  const d = new Date(trimmed)
  return Number.isNaN(d.getTime()) ? undefined : d.toISOString()
}

function formatDiscountTerms(d: Discount): string {
  if (d.kind === "percent" && d.percent_bps !== null) {
    return `${formatPercentBps(d.percent_bps)} off`
  }
  if (d.kind === "fixed" && d.amount !== null && d.currency) {
    return `${formatNativeAmount(d.amount, d.currency)} off`
  }
  if (d.kind === "free_shipping") {
    return "Free shipping"
  }
  return d.kind
}

function formatDuration(d: Discount): string {
  if (d.duration === "once") return "Once"
  if (d.duration === "forever") return "Forever"
  const cycles = d.duration_cycles ?? 0
  return `Repeating (${cycles} ${cycles === 1 ? "cycle" : "cycles"})`
}

function formatRedemptions(
  times: number,
  max: number | null,
  perCustomer: number | null
): string {
  const total = max !== null ? `${times} / ${max}` : `${times} / ∞`
  return perCustomer !== null ? `${total} (${perCustomer}/customer)` : total
}

export function DiscountsPage() {
  return useCatalogArea() ? <DiscountsView /> : null
}

function DiscountsView() {
  const { adminQueries, adminMutations, toast, toastApiError } =
    useAdminServices()
  const { text, id: adminId } = useAdminUI()
  const canUpdate = useCatalogAdminUpdates()
  const confirm = useConfirm()
  const queryClient = useQueryClient()

  const [params, setParams] = useSearchParams()
  const rawStatus = params.get("status") ?? ""
  const status: DiscountStatusFilter =
    rawStatus === "active" || rawStatus === "archived" ? rawStatus : ""

  const paging = useUrlCursor(25, "discounts")
  const discountsQuery = useQuery(
    adminQueries.discounts(
      status ? { status } : {},
      paging.size,
      paging.cursor
    )
  )

  const [selectedDiscount, setSelectedDiscount] =
    React.useState<Discount | null>(null)
  const [createOpen, setCreateOpen] = React.useState(false)
  const [editingDiscount, setEditingDiscount] =
    React.useState<Discount | null>(null)

  const updateDiscount = useMutation(adminMutations.updateDiscount(queryClient))

  const handleArchive = async (discount: Discount) => {
    if (discount.status !== "active") return
    if (
      !(await confirm({
        title: `Archive "${discount.name}"?`,
        description:
          "Archived discounts can no longer be redeemed on new checkouts and cannot be reactivated. Existing subscription discounts continue unchanged.",
        confirmLabel: "Archive discount",
      }))
    ) {
      return
    }
    try {
      await updateDiscount.mutateAsync({
        id: discount.id,
        body: { status: "archived" },
      })
      toast.success("Discount archived")
    } catch (err) {
      toastApiError(err, "Archive discount")
    }
  }

  const columns: ColumnDef<Discount, unknown>[] = [
    {
      header: "Discount",
      cell: ({ row }) => {
        const d = row.original
        const selected = selectedDiscount?.id === d.id
        return (
          <div className="grid gap-0.5">
            <div className="flex flex-wrap items-center gap-1.5">
              <span className="font-medium">{d.name}</span>
              {d.first_time_only && (
                <Badge variant="outline" className="text-[11px]">
                  <AdminMessage id="First-time only" />
                </Badge>
              )}
              {selected && (
                <Badge variant="secondary" className="text-[11px]">
                  <AdminMessage id="Selected" />
                </Badge>
              )}
            </div>
            <span className="font-mono text-xs text-muted-foreground">
              {shortId(d.id, 18)}
            </span>
          </div>
        )
      },
    },
    {
      header: "Terms",
      cell: ({ row }) => {
        const d = row.original
        return (
          <div className="grid gap-0.5">
            <span className="font-medium tabular-nums">
              {formatDiscountTerms(d)}
            </span>
            {d.min_subtotal && d.min_subtotal_currency && (
              <span className="text-xs text-muted-foreground">
                Min {formatNativeAmount(d.min_subtotal, d.min_subtotal_currency)}
              </span>
            )}
          </div>
        )
      },
    },
    {
      header: "Duration",
      cell: ({ row }) => formatDuration(row.original),
    },
    {
      header: "Redemptions",
      cell: ({ row }) => (
        <span className="tabular-nums">
          {formatRedemptions(
            row.original.times_redeemed,
            row.original.max_redemptions,
            row.original.max_redemptions_per_customer
          )}
        </span>
      ),
    },
    {
      header: "Redeem by",
      cell: ({ row }) =>
        row.original.redeem_by ? formatDate(row.original.redeem_by) : "—",
    },
    {
      header: "Status",
      cell: ({ row }) => <StatusBadge status={row.original.status} />,
    },
    {
      header: "Actions",
      cell: ({ row }) => {
        const d = row.original
        const isSelected = selectedDiscount?.id === d.id
        return (
          <div className="flex flex-wrap items-center gap-1.5">
            <Button
              type="button"
              size="sm"
              variant={isSelected ? "secondary" : "outline"}
              onClick={() => setSelectedDiscount(isSelected ? null : d)}
            >
              <AdminMessage id="Promo codes" />
            </Button>
            {canUpdate && (
              <>
                <Button
                  type="button"
                  size="sm"
                  variant="outline"
                  onClick={() => setEditingDiscount(d)}
                >
                  <AdminMessage id="Edit" />
                </Button>
                {d.status === "active" && (
                  <Button
                    type="button"
                    size="sm"
                    variant="ghost"
                    disabled={updateDiscount.isPending}
                    onClick={() => void handleArchive(d)}
                  >
                    <AdminMessage id="Archive" />
                  </Button>
                )}
              </>
            )}
          </div>
        )
      },
    },
  ]

  return (
    <div className="flex flex-col gap-6">
      <div className="flex flex-wrap items-start justify-between gap-4">
        <div>
          <h1 className="text-2xl font-semibold tracking-tight">
            <AdminMessage id="Discounts" />
          </h1>
          <p className="text-sm text-muted-foreground">
            <AdminMessage id="Reusable percentage, fixed-amount, and free-shipping discounts and campaign offer codes." />
          </p>
        </div>
        {canUpdate && (
          <Button type="button" onClick={() => setCreateOpen(true)}>
            <AdminMessage id="Create discount" />
          </Button>
        )}
      </div>

      <div className="flex flex-wrap items-end gap-3">
        <div className="grid gap-1.5">
          <Label htmlFor={adminId("discount-status-filter")}>
            <AdminMessage id="Status" />
          </Label>
          <select
            id={adminId("discount-status-filter")}
            className="h-9 rounded-md border bg-background px-2 text-sm"
            value={status}
            onChange={(e) => {
              const p = new URLSearchParams(params)
              if (e.target.value) p.set("status", e.target.value)
              else p.delete("status")
              p.delete("discounts_cursor")
              setParams(p, { replace: true, state: { cursors: {} } })
            }}
          >
            <option value="">{text("All statuses")}</option>
            <option value="active">{text("Active")}</option>
            <option value="archived">{text("Archived")}</option>
          </select>
        </div>
      </div>

      {discountsQuery.error ? (
        <p role="alert" className="text-sm text-destructive">
          {errorText(discountsQuery.error).text}
        </p>
      ) : (
        <>
          <DataTable
            columns={columns}
            data={discountsQuery.data?.data ?? []}
            loading={discountsQuery.isPending}
            emptyMessage="No discounts match these filters."
          />
          <CursorPager
            pages={paging}
            rows={discountsQuery.data?.data?.length ?? 0}
            nextCursor={discountsQuery.data?.next_cursor}
            busy={discountsQuery.isFetching}
          />
        </>
      )}

      <PromoCodesPanel
        discounts={discountsQuery.data?.data ?? []}
        selectedDiscount={selectedDiscount}
        onClearDiscount={() => setSelectedDiscount(null)}
        canUpdate={canUpdate}
      />

      {canUpdate && (
        <>
          <CreateDiscountDialog
            open={createOpen}
            onOpenChange={setCreateOpen}
          />
          <EditDiscountDialog
            discount={editingDiscount}
            onClose={() => setEditingDiscount(null)}
          />
        </>
      )}
    </div>
  )
}

function PromoCodesPanel({
  discounts,
  selectedDiscount,
  onClearDiscount,
  canUpdate,
}: {
  discounts: Discount[]
  selectedDiscount: Discount | null
  onClearDiscount: () => void
  canUpdate: boolean
}) {
  const { adminQueries, adminMutations, toast, toastApiError } =
    useAdminServices()
  const { text, id: adminId } = useAdminUI()
  const queryClient = useQueryClient()

  const [codeStatus, setCodeStatus] = React.useState<CodeStatusFilter>("")
  const [codeSearch, setCodeSearch] = React.useState("")
  const [appliedSearch, setAppliedSearch] = React.useState("")
  const [createCodeOpen, setCreateCodeOpen] = React.useState(false)
  const [editingCode, setEditingCode] = React.useState<DiscountCode | null>(
    null
  )

  const filterKey = `${selectedDiscount?.id ?? "all"}:${codeStatus}:${appliedSearch}`
  const paging = useCursorPages(filterKey, 25)

  const codesQuery = useQuery(
    adminQueries.discountCodes(
      {
        discount_id: selectedDiscount?.id,
        status: codeStatus || undefined,
        code: appliedSearch || undefined,
      },
      paging.size,
      paging.cursor
    )
  )

  const updateCode = useMutation(adminMutations.updateDiscountCode(queryClient))

  const discountNameById = React.useMemo(
    () => new Map(discounts.map((d) => [d.id, d.name])),
    [discounts]
  )

  const handleToggleCodeStatus = async (code: DiscountCode) => {
    const nextStatus = code.status === "active" ? "inactive" : "active"
    try {
      await updateCode.mutateAsync({
        id: code.id,
        body: { status: nextStatus },
      })
      toast.success(
        nextStatus === "active"
          ? `Promo code ${code.code} activated`
          : `Promo code ${code.code} deactivated`
      )
    } catch (err) {
      toastApiError(err, "Update promo code")
    }
  }

  const columns: ColumnDef<DiscountCode, unknown>[] = [
    {
      header: "Code",
      cell: ({ row }) => (
        <span className="rounded bg-muted px-2 py-0.5 font-mono text-xs font-semibold">
          {row.original.code}
        </span>
      ),
    },
    {
      header: "Discount",
      cell: ({ row }) =>
        discountNameById.get(row.original.discount_id) ?? (
          <span className="font-mono text-xs">
            {shortId(row.original.discount_id, 16)}
          </span>
        ),
    },
    {
      header: "Customer",
      cell: ({ row }) =>
        row.original.customer_id ? (
          <Link
            className="font-mono text-xs underline"
            to={`/customers/${row.original.customer_id}`}
          >
            {shortId(row.original.customer_id, 14)}
          </Link>
        ) : (
          <span className="text-muted-foreground">
            <AdminMessage id="Any customer" />
          </span>
        ),
    },
    {
      header: "Redemptions",
      cell: ({ row }) => (
        <span className="tabular-nums">
          {formatRedemptions(
            row.original.times_redeemed,
            row.original.max_redemptions,
            row.original.max_redemptions_per_customer
          )}
        </span>
      ),
    },
    {
      header: "Expires",
      cell: ({ row }) =>
        row.original.expires_at ? formatDate(row.original.expires_at) : "—",
    },
    {
      header: "Status",
      cell: ({ row }) => <StatusBadge status={row.original.status} />,
    },
    ...(canUpdate
      ? [
          {
            header: "Actions",
            cell: ({ row }) => {
              const code = row.original
              return (
                <div className="flex flex-wrap items-center gap-1.5">
                  <Button
                    type="button"
                    size="sm"
                    variant="outline"
                    onClick={() => setEditingCode(code)}
                  >
                    <AdminMessage id="Edit" />
                  </Button>
                  <Button
                    type="button"
                    size="sm"
                    variant="ghost"
                    disabled={updateCode.isPending}
                    onClick={() => void handleToggleCodeStatus(code)}
                  >
                    <AdminMessage
                      id={code.status === "active" ? "Deactivate" : "Activate"}
                    />
                  </Button>
                </div>
              )
            },
          } satisfies ColumnDef<DiscountCode, unknown>,
        ]
      : []),
  ]

  return (
    <Card>
      <CardHeader className="flex flex-row flex-wrap items-start justify-between gap-4">
        <div className="grid gap-1">
          <CardTitle>
            {selectedDiscount
              ? `${text("Promo codes")} · ${selectedDiscount.name}`
              : text("Promo codes")}
          </CardTitle>
          <CardDescription>
            <AdminMessage id="Customer-facing codes that apply a reusable discount at checkout." />
          </CardDescription>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          {selectedDiscount && (
            <Button
              type="button"
              size="sm"
              variant="outline"
              onClick={onClearDiscount}
            >
              <AdminMessage id="Show all promo codes" />
            </Button>
          )}
          {canUpdate && (
            <Button
              type="button"
              size="sm"
              onClick={() => setCreateCodeOpen(true)}
            >
              <AdminMessage id="Create promo code" />
            </Button>
          )}
        </div>
      </CardHeader>
      <CardContent className="flex flex-col gap-4">
        <form
          className="flex flex-wrap items-end gap-3"
          onSubmit={(e) => {
            e.preventDefault()
            setAppliedSearch(codeSearch.trim())
          }}
        >
          <div className="grid gap-1.5">
            <Label htmlFor={adminId("promo-code-status")}>
              <AdminMessage id="Status" />
            </Label>
            <select
              id={adminId("promo-code-status")}
              className="h-9 rounded-md border bg-background px-2 text-sm"
              value={codeStatus}
              onChange={(e) =>
                setCodeStatus(e.target.value as CodeStatusFilter)
              }
            >
              <option value="">{text("All statuses")}</option>
              <option value="active">{text("Active")}</option>
              <option value="inactive">{text("Inactive")}</option>
            </select>
          </div>
          <div className="grid gap-1.5">
            <Label htmlFor={adminId("promo-code-search")}>
              <AdminMessage id="Code" />
            </Label>
            <Input
              id={adminId("promo-code-search")}
              value={codeSearch}
              onChange={(e) => setCodeSearch(e.target.value)}
              placeholder={text("Filter by code…")}
              className="w-48"
            />
          </div>
          <Button type="submit" size="sm" variant="outline">
            <AdminMessage id="Apply filters" />
          </Button>
          {(codeStatus || appliedSearch) && (
            <Button
              type="button"
              size="sm"
              variant="ghost"
              onClick={() => {
                setCodeStatus("")
                setCodeSearch("")
                setAppliedSearch("")
              }}
            >
              <AdminMessage id="Clear filters" />
            </Button>
          )}
        </form>

        {codesQuery.error ? (
          <p role="alert" className="text-sm text-destructive">
            {errorText(codesQuery.error).text}
          </p>
        ) : (
          <>
            <DataTable
              columns={columns}
              data={codesQuery.data?.data ?? []}
              loading={codesQuery.isPending}
              emptyMessage="No promo codes found."
            />
            <CursorPager
              pages={paging}
              rows={codesQuery.data?.data?.length ?? 0}
              nextCursor={codesQuery.data?.next_cursor}
              busy={codesQuery.isFetching}
            />
          </>
        )}
      </CardContent>

      {canUpdate && (
        <>
          <CreateDiscountCodeDialog
            open={createCodeOpen}
            onOpenChange={setCreateCodeOpen}
            discounts={discounts}
            defaultDiscountId={
              selectedDiscount?.status === "active" ? selectedDiscount.id : ""
            }
          />
          <EditDiscountCodeDialog
            code={editingCode}
            onClose={() => setEditingCode(null)}
          />
        </>
      )}
    </Card>
  )
}

function CreateDiscountDialog({
  open,
  onOpenChange,
}: {
  open: boolean
  onOpenChange: (open: boolean) => void
}) {
  const { adminMutations, toast } = useAdminServices()
  const { id: adminId, text } = useAdminUI()
  const queryClient = useQueryClient()
  const mutation = useMutation(adminMutations.createDiscount(queryClient))

  const [name, setName] = React.useState("")
  const [kind, setKind] = React.useState<"percent" | "fixed" | "free_shipping">(
    "percent"
  )
  const [percent, setPercent] = React.useState("20")
  const [amount, setAmount] = React.useState("")
  const [currency, setCurrency] = React.useState("USD")
  const [duration, setDuration] = React.useState<
    "once" | "repeating" | "forever"
  >("once")
  const [durationCycles, setDurationCycles] = React.useState("3")
  const [minSubtotal, setMinSubtotal] = React.useState("")
  const [minSubtotalCurrency, setMinSubtotalCurrency] = React.useState("USD")
  const [firstTimeOnly, setFirstTimeOnly] = React.useState(false)
  const [maxRedemptions, setMaxRedemptions] = React.useState("")
  const [maxPerCustomer, setMaxPerCustomer] = React.useState("")
  const [redeemBy, setRedeemBy] = React.useState("")
  const [error, setError] = React.useState<string | null>(null)

  const submittingRef = React.useRef(false)
  const idempotencyRef = React.useRef<{ payload: string; key: string } | null>(
    null
  )

  const reset = () => {
    setName("")
    setKind("percent")
    setPercent("20")
    setAmount("")
    setCurrency("USD")
    setDuration("once")
    setDurationCycles("3")
    setMinSubtotal("")
    setMinSubtotalCurrency("USD")
    setFirstTimeOnly(false)
    setMaxRedemptions("")
    setMaxPerCustomer("")
    setRedeemBy("")
    setError(null)
    idempotencyRef.current = null
  }

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault()
    if (submittingRef.current || mutation.isPending) return
    setError(null)

    const trimmedName = name.trim()
    if (!trimmedName) {
      setError("Enter a discount name.")
      return
    }

    const effectiveDuration = kind === "free_shipping" ? "once" : duration
    const body: CreateDiscountParams = {
      name: trimmedName,
      kind,
      duration: effectiveDuration,
      ...(firstTimeOnly ? { first_time_only: true } : {}),
    }

    if (kind === "percent") {
      const bps = parsePercentToBps(percent)
      if (bps === null) {
        setError("Enter a percentage between 0.01 and 100 (up to 2 decimals).")
        return
      }
      body.percent_bps = bps
    } else if (kind === "fixed") {
      const parsedAmount = nativeAmountFromInput(amount, currency)
      if (!parsedAmount || !isPositiveDecimal(parsedAmount)) {
        setError(`Enter a positive ${currency} amount.`)
        return
      }
      body.amount = parsedAmount
      body.currency = currency
    }

    if (effectiveDuration === "repeating") {
      const cycles = parseOptionalPositiveInt(durationCycles)
      if (!cycles.ok || !cycles.value) {
        setError("Enter a positive whole number of cycles.")
        return
      }
      body.duration_cycles = cycles.value
    }

    if (minSubtotal.trim()) {
      const minCur = kind === "fixed" ? currency : minSubtotalCurrency
      const parsedMin = nativeAmountFromInput(minSubtotal, minCur)
      if (!parsedMin || !isPositiveDecimal(parsedMin)) {
        setError(`Enter a positive minimum subtotal in ${minCur}.`)
        return
      }
      body.min_subtotal = parsedMin
      body.min_subtotal_currency = minCur
    }

    const maxTotal = parseOptionalPositiveInt(maxRedemptions)
    if (!maxTotal.ok) {
      setError("Max redemptions must be a positive whole number.")
      return
    }
    if (maxTotal.value !== undefined) body.max_redemptions = maxTotal.value

    const maxCustomer = parseOptionalPositiveInt(maxPerCustomer)
    if (!maxCustomer.ok) {
      setError("Max redemptions per customer must be a positive whole number.")
      return
    }
    if (maxCustomer.value !== undefined)
      body.max_redemptions_per_customer = maxCustomer.value

    if (redeemBy.trim()) {
      const iso = fromDatetimeLocal(redeemBy)
      if (!iso) {
        setError("Enter a valid redeem-by date and time.")
        return
      }
      body.redeem_by = iso
    }

    const serialized = JSON.stringify(body)
    if (
      !idempotencyRef.current ||
      idempotencyRef.current.payload !== serialized
    ) {
      idempotencyRef.current = {
        payload: serialized,
        key: crypto.randomUUID(),
      }
    }

    submittingRef.current = true
    try {
      await mutation.mutateAsync({
        body,
        idempotencyKey: idempotencyRef.current.key,
      })
      toast.success("Discount created")
      reset()
      onOpenChange(false)
    } catch (err) {
      setError(errorText(err).text)
    } finally {
      submittingRef.current = false
    }
  }

  return (
    <Dialog
      open={open}
      onOpenChange={(next) => {
        if (!next && !mutation.isPending) {
          reset()
          onOpenChange(false)
        }
      }}
    >
      <DialogContent className={DIALOG_FORM}>
        <DialogHeader>
          <DialogTitle>
            <AdminMessage id="Create discount" />
          </DialogTitle>
          <DialogDescription>
            <AdminMessage id="Financial terms (kind, amount/percent, and duration) are immutable once created." />
          </DialogDescription>
        </DialogHeader>
        <form onSubmit={handleSubmit} className="grid gap-4">
          <div className="grid gap-1.5">
            <Label htmlFor={adminId("create-discount-name")}>
              <AdminMessage id="Name" />
            </Label>
            <Input
              id={adminId("create-discount-name")}
              value={name}
              onChange={(e) => setName(e.target.value)}
              placeholder={text("Launch 20% off")}
              required
            />
          </div>

          <div className="grid gap-3 sm:grid-cols-2">
            <div className="grid gap-1.5">
              <Label htmlFor={adminId("create-discount-kind")}>
                <AdminMessage id="Kind" />
              </Label>
              <select
                id={adminId("create-discount-kind")}
                className="h-9 rounded-md border bg-background px-2 text-sm"
                value={kind}
                onChange={(e) => {
                  const nextKind = e.target.value as
                    | "percent"
                    | "fixed"
                    | "free_shipping"
                  setKind(nextKind)
                  if (nextKind === "free_shipping") {
                    setDuration("once")
                  }
                }}
              >
                <option value="percent">{text("Percentage")}</option>
                <option value="fixed">{text("Fixed amount")}</option>
                <option value="free_shipping">{text("Free shipping")}</option>
              </select>
            </div>

            {kind === "percent" ? (
              <div className="grid gap-1.5">
                <Label htmlFor={adminId("create-discount-percent")}>
                  <AdminMessage id="Percent off (%)" />
                </Label>
                <Input
                  id={adminId("create-discount-percent")}
                  inputMode="decimal"
                  value={percent}
                  onChange={(e) => setPercent(e.target.value)}
                  placeholder="20"
                  required
                />
              </div>
            ) : kind === "fixed" ? (
              <div className="grid grid-cols-[1fr_6rem] gap-2">
                <div className="grid gap-1.5">
                  <Label htmlFor={adminId("create-discount-amount")}>
                    <AdminMessage id="Amount" />
                  </Label>
                  <Input
                    id={adminId("create-discount-amount")}
                    inputMode="decimal"
                    value={amount}
                    onChange={(e) => setAmount(e.target.value)}
                    placeholder="10.00"
                    required
                  />
                </div>
                <div className="grid gap-1.5">
                  <Label htmlFor={adminId("create-discount-currency")}>
                    <AdminMessage id="Currency" />
                  </Label>
                  <select
                    id={adminId("create-discount-currency")}
                    className="h-9 rounded-md border bg-background px-2 text-sm"
                    value={currency}
                    onChange={(e) => setCurrency(e.target.value)}
                  >
                    {supportedCurrencies.map((c) => (
                      <option key={c} value={c}>
                        {c}
                      </option>
                    ))}
                  </select>
                </div>
              </div>
            ) : (
              <div className="flex items-end pb-1.5 text-xs text-muted-foreground">
                <AdminMessage id="Waives shipping charges on eligible shippable checkouts." />
              </div>
            )}
          </div>

          <div className="grid gap-3 sm:grid-cols-2">
            <div className="grid gap-1.5">
              <Label htmlFor={adminId("create-discount-duration")}>
                <AdminMessage id="Duration" />
              </Label>
              <select
                id={adminId("create-discount-duration")}
                className="h-9 rounded-md border bg-background px-2 text-sm"
                value={kind === "free_shipping" ? "once" : duration}
                disabled={kind === "free_shipping"}
                onChange={(e) =>
                  setDuration(
                    e.target.value as "once" | "repeating" | "forever"
                  )
                }
              >
                <option value="once">{text("Once")}</option>
                {kind !== "free_shipping" && (
                  <>
                    <option value="repeating">{text("Repeating")}</option>
                    <option value="forever">{text("Forever")}</option>
                  </>
                )}
              </select>
            </div>
            {duration === "repeating" && (
              <div className="grid gap-1.5">
                <Label htmlFor={adminId("create-discount-cycles")}>
                  <AdminMessage id="Cycles" />
                </Label>
                <Input
                  id={adminId("create-discount-cycles")}
                  type="number"
                  min={1}
                  step={1}
                  value={durationCycles}
                  onChange={(e) => setDurationCycles(e.target.value)}
                  required
                />
              </div>
            )}
          </div>

          <div className="grid gap-3 sm:grid-cols-2">
            <div className="grid gap-1.5">
              <Label htmlFor={adminId("create-discount-max")}>
                <AdminMessage id="Max redemptions (optional)" />
              </Label>
              <Input
                id={adminId("create-discount-max")}
                type="number"
                min={1}
                step={1}
                value={maxRedemptions}
                onChange={(e) => setMaxRedemptions(e.target.value)}
                placeholder={text("Unlimited")}
              />
            </div>
            <div className="grid gap-1.5">
              <Label htmlFor={adminId("create-discount-max-per-customer")}>
                <AdminMessage id="Max per customer (optional)" />
              </Label>
              <Input
                id={adminId("create-discount-max-per-customer")}
                type="number"
                min={1}
                step={1}
                value={maxPerCustomer}
                onChange={(e) => setMaxPerCustomer(e.target.value)}
                placeholder={text("Unlimited")}
              />
            </div>
          </div>

          <div className="grid gap-3 sm:grid-cols-2">
            <div className="grid grid-cols-[1fr_6rem] gap-2">
              <div className="grid gap-1.5">
                <Label htmlFor={adminId("create-discount-min-subtotal")}>
                  <AdminMessage id="Min subtotal (optional)" />
                </Label>
                <Input
                  id={adminId("create-discount-min-subtotal")}
                  inputMode="decimal"
                  value={minSubtotal}
                  onChange={(e) => setMinSubtotal(e.target.value)}
                  placeholder="0.00"
                />
              </div>
              <div className="grid gap-1.5">
                <Label htmlFor={adminId("create-discount-min-currency")}>
                  <AdminMessage id="Currency" />
                </Label>
                <select
                  id={adminId("create-discount-min-currency")}
                  className="h-9 rounded-md border bg-background px-2 text-sm"
                  value={kind === "fixed" ? currency : minSubtotalCurrency}
                  disabled={kind === "fixed"}
                  onChange={(e) => setMinSubtotalCurrency(e.target.value)}
                >
                  {supportedCurrencies.map((c) => (
                    <option key={c} value={c}>
                      {c}
                    </option>
                  ))}
                </select>
              </div>
            </div>
            <div className="grid gap-1.5">
              <Label htmlFor={adminId("create-discount-redeem-by")}>
                <AdminMessage id="Redeem by (optional)" />
              </Label>
              <Input
                id={adminId("create-discount-redeem-by")}
                type="datetime-local"
                value={redeemBy}
                onChange={(e) => setRedeemBy(e.target.value)}
              />
            </div>
          </div>

          <label className="flex items-center gap-2 text-sm">
            <input
              type="checkbox"
              checked={firstTimeOnly}
              onChange={(e) => setFirstTimeOnly(e.target.checked)}
            />
            <AdminMessage id="First-time customers only" />
          </label>

          {error && (
            <p role="alert" className="text-sm text-destructive">
              {error}
            </p>
          )}

          <DialogFooter>
            <Button
              type="button"
              variant="outline"
              disabled={mutation.isPending}
              onClick={() => {
                reset()
                onOpenChange(false)
              }}
            >
              <AdminMessage id="Cancel" />
            </Button>
            <Button type="submit" disabled={mutation.isPending}>
              {mutation.isPending ? text("Saving…") : text("Create discount")}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}

function EditDiscountDialog({
  discount,
  onClose,
}: {
  discount: Discount | null
  onClose: () => void
}) {
  const busyRef = React.useRef(false)
  return (
    <Dialog
      open={discount !== null}
      onOpenChange={(open) => {
        if (!open && !busyRef.current) onClose()
      }}
    >
      {discount && (
        <EditDiscountDialogContent
          key={`${discount.id}:${discount.updated_at}`}
          discount={discount}
          busyRef={busyRef}
          onClose={onClose}
        />
      )}
    </Dialog>
  )
}

function EditDiscountDialogContent({
  discount,
  busyRef,
  onClose,
}: {
  discount: Discount
  busyRef: React.MutableRefObject<boolean>
  onClose: () => void
}) {
  const { adminMutations, toast } = useAdminServices()
  const { id: adminId, text } = useAdminUI()
  const queryClient = useQueryClient()
  const mutation = useMutation(adminMutations.updateDiscount(queryClient))

  const initialMax =
    discount.max_redemptions !== null ? String(discount.max_redemptions) : ""
  const initialMaxPerCustomer =
    discount.max_redemptions_per_customer !== null
      ? String(discount.max_redemptions_per_customer)
      : ""
  const initialRedeemBy = React.useMemo(
    () => toDatetimeLocal(discount.redeem_by),
    [discount.redeem_by]
  )

  const [name, setName] = React.useState(discount.name)
  const [status, setStatus] = React.useState<"active" | "archived">(
    discount.status
  )
  const [maxRedemptions, setMaxRedemptions] = React.useState(initialMax)
  const [maxPerCustomer, setMaxPerCustomer] = React.useState(
    initialMaxPerCustomer
  )
  const [redeemBy, setRedeemBy] = React.useState(initialRedeemBy)
  const [error, setError] = React.useState<string | null>(null)

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault()
    if (busyRef.current || mutation.isPending) return
    setError(null)

    const trimmedName = name.trim()
    if (!trimmedName) {
      setError("Enter a discount name.")
      return
    }

    const maxChanged = maxRedemptions.trim() !== initialMax
    if (maxChanged && initialMax && !maxRedemptions.trim()) {
      setError(
        "Existing max redemptions cannot be cleared; enter a positive whole number."
      )
      return
    }
    const maxTotal = parseOptionalPositiveInt(maxRedemptions)
    if (!maxTotal.ok) {
      setError("Max redemptions must be a positive whole number.")
      return
    }

    const maxCustomerChanged = maxPerCustomer.trim() !== initialMaxPerCustomer
    if (
      maxCustomerChanged &&
      initialMaxPerCustomer &&
      !maxPerCustomer.trim()
    ) {
      setError(
        "Existing per-customer cap cannot be cleared; enter a positive whole number."
      )
      return
    }
    const maxCustomer = parseOptionalPositiveInt(maxPerCustomer)
    if (!maxCustomer.ok) {
      setError("Max redemptions per customer must be a positive whole number.")
      return
    }

    const redeemByChanged = redeemBy.trim() !== initialRedeemBy
    if (redeemByChanged && initialRedeemBy && !redeemBy.trim()) {
      setError("Existing redeem-by date cannot be cleared; keep or extend it.")
      return
    }
    let nextRedeemBy: string | undefined
    if (redeemByChanged && redeemBy.trim()) {
      nextRedeemBy = fromDatetimeLocal(redeemBy)
      if (!nextRedeemBy) {
        setError("Enter a valid redeem-by date and time.")
        return
      }
    }

    const body: UpdateDiscountParams = {
      ...(trimmedName !== discount.name ? { name: trimmedName } : {}),
      ...(discount.status === "active" && status !== discount.status
        ? { status }
        : {}),
      ...(maxChanged && maxTotal.value !== undefined
        ? { max_redemptions: maxTotal.value }
        : {}),
      ...(maxCustomerChanged && maxCustomer.value !== undefined
        ? { max_redemptions_per_customer: maxCustomer.value }
        : {}),
      ...(nextRedeemBy ? { redeem_by: nextRedeemBy } : {}),
    }

    if (Object.keys(body).length === 0) {
      onClose()
      return
    }

    busyRef.current = true
    try {
      await mutation.mutateAsync({ id: discount.id, body })
      toast.success("Discount updated")
      onClose()
    } catch (err) {
      setError(errorText(err).text)
    } finally {
      busyRef.current = false
    }
  }

  return (
    <DialogContent className={DIALOG_FORM}>
      <DialogHeader>
        <DialogTitle>
          <AdminMessage id="Edit discount" />
        </DialogTitle>
        <DialogDescription>
          {`${formatDiscountTerms(discount)} · ${formatDuration(discount)}. ${text("Financial terms are immutable.")}`}
        </DialogDescription>
      </DialogHeader>
      <form onSubmit={handleSubmit} className="grid gap-4">
        <div className="grid gap-1.5">
          <Label htmlFor={adminId("edit-discount-name")}>
            <AdminMessage id="Name" />
          </Label>
          <Input
            id={adminId("edit-discount-name")}
            value={name}
            onChange={(e) => setName(e.target.value)}
            required
          />
        </div>
        <div className="grid gap-1.5">
          <Label htmlFor={adminId("edit-discount-status")}>
            <AdminMessage id="Status" />
          </Label>
          {discount.status === "archived" ? (
            <div className="flex items-center gap-2 text-sm">
              <StatusBadge status="archived" />
              <span className="text-xs text-muted-foreground">
                <AdminMessage id="Archived discounts cannot be reactivated." />
              </span>
            </div>
          ) : (
            <select
              id={adminId("edit-discount-status")}
              className="h-9 rounded-md border bg-background px-2 text-sm"
              value={status}
              onChange={(e) =>
                setStatus(e.target.value as "active" | "archived")
              }
            >
              <option value="active">{text("Active")}</option>
              <option value="archived">{text("Archived")}</option>
            </select>
          )}
        </div>
        <div className="grid gap-3 sm:grid-cols-2">
          <div className="grid gap-1.5">
            <Label htmlFor={adminId("edit-discount-max")}>
              <AdminMessage id="Max redemptions" />
            </Label>
            <Input
              id={adminId("edit-discount-max")}
              type="number"
              min={1}
              step={1}
              value={maxRedemptions}
              onChange={(e) => setMaxRedemptions(e.target.value)}
              placeholder={text("Unlimited")}
            />
          </div>
          <div className="grid gap-1.5">
            <Label htmlFor={adminId("edit-discount-max-customer")}>
              <AdminMessage id="Max per customer" />
            </Label>
            <Input
              id={adminId("edit-discount-max-customer")}
              type="number"
              min={1}
              step={1}
              value={maxPerCustomer}
              onChange={(e) => setMaxPerCustomer(e.target.value)}
              placeholder={text("Unlimited")}
            />
          </div>
        </div>
        <div className="grid gap-1.5">
          <Label htmlFor={adminId("edit-discount-redeem-by")}>
            <AdminMessage id="Redeem by" />
          </Label>
          <Input
            id={adminId("edit-discount-redeem-by")}
            type="datetime-local"
            value={redeemBy}
            onChange={(e) => setRedeemBy(e.target.value)}
          />
          {(initialMax || initialMaxPerCustomer || initialRedeemBy) && (
            <p className="text-xs text-muted-foreground">
              <AdminMessage id="Existing caps and expiration dates can be kept or raised, not cleared." />
            </p>
          )}
        </div>
        {error && (
          <p role="alert" className="text-sm text-destructive">
            {error}
          </p>
        )}
        <DialogFooter>
          <Button
            type="button"
            variant="outline"
            disabled={mutation.isPending}
            onClick={onClose}
          >
            <AdminMessage id="Cancel" />
          </Button>
          <Button type="submit" disabled={mutation.isPending}>
            {mutation.isPending ? text("Saving…") : text("Save changes")}
          </Button>
        </DialogFooter>
      </form>
    </DialogContent>
  )
}

function CreateDiscountCodeDialog({
  open,
  onOpenChange,
  discounts,
  defaultDiscountId,
}: {
  open: boolean
  onOpenChange: (open: boolean) => void
  discounts: Discount[]
  defaultDiscountId: string
}) {
  const busyRef = React.useRef(false)
  const fallbackActive = React.useMemo(
    () => discounts.filter((d) => d.status === "active"),
    [discounts]
  )
  const initialDiscountId = defaultDiscountId || fallbackActive[0]?.id || ""
  return (
    <Dialog
      open={open}
      onOpenChange={(next) => {
        if (!next && !busyRef.current) onOpenChange(false)
      }}
    >
      {open && (
        <CreateDiscountCodeDialogContent
          key={initialDiscountId || "new-code"}
          fallbackActiveDiscounts={fallbackActive}
          initialDiscountId={initialDiscountId}
          busyRef={busyRef}
          onClose={() => onOpenChange(false)}
        />
      )}
    </Dialog>
  )
}

function CreateDiscountCodeDialogContent({
  fallbackActiveDiscounts,
  initialDiscountId,
  busyRef,
  onClose,
}: {
  fallbackActiveDiscounts: Discount[]
  initialDiscountId: string
  busyRef: React.MutableRefObject<boolean>
  onClose: () => void
}) {
  const { adminQueries, adminMutations, toast } = useAdminServices()
  const { id: adminId, text } = useAdminUI()
  const queryClient = useQueryClient()
  const mutation = useMutation(adminMutations.createDiscountCode(queryClient))

  // Fetch active discounts independently of the main table's status filter.
  const activeDiscountsQuery = useQuery(
    adminQueries.discounts({ status: "active" }, 100)
  )
  const activeDiscounts = React.useMemo(() => {
    const fetched = activeDiscountsQuery.data?.data
    return fetched !== undefined ? fetched : fallbackActiveDiscounts
  }, [activeDiscountsQuery.data?.data, fallbackActiveDiscounts])

  const [discountId, setDiscountId] = React.useState(initialDiscountId)
  const effectiveDiscountId =
    discountId || activeDiscounts[0]?.id || ""
  const [code, setCode] = React.useState("")
  const [customerId, setCustomerId] = React.useState("")
  const [maxRedemptions, setMaxRedemptions] = React.useState("")
  const [maxPerCustomer, setMaxPerCustomer] = React.useState("")
  const [expiresAt, setExpiresAt] = React.useState("")
  const [error, setError] = React.useState<string | null>(null)

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault()
    if (busyRef.current || mutation.isPending) return
    setError(null)

    if (!effectiveDiscountId.trim()) {
      setError("Select or enter an active discount.")
      return
    }
    const trimmedCode = code.trim()
    if (!trimmedCode) {
      setError("Enter a promo code.")
      return
    }

    const maxTotal = parseOptionalPositiveInt(maxRedemptions)
    if (!maxTotal.ok) {
      setError("Max redemptions must be a positive whole number.")
      return
    }
    const maxCustomer = parseOptionalPositiveInt(maxPerCustomer)
    if (!maxCustomer.ok) {
      setError("Max redemptions per customer must be a positive whole number.")
      return
    }

    const body: CreateDiscountCodeParams = {
      discount_id: effectiveDiscountId.trim(),
      code: trimmedCode,
      ...(customerId.trim() ? { customer_id: customerId.trim() } : {}),
      ...(maxTotal.value !== undefined
        ? { max_redemptions: maxTotal.value }
        : {}),
      ...(maxCustomer.value !== undefined
        ? { max_redemptions_per_customer: maxCustomer.value }
        : {}),
      ...(expiresAt.trim() ? { expires_at: fromDatetimeLocal(expiresAt) } : {}),
    }

    busyRef.current = true
    try {
      await mutation.mutateAsync({ body })
      toast.success(`Promo code ${trimmedCode} created`)
      onClose()
    } catch (err) {
      setError(errorText(err).text)
    } finally {
      busyRef.current = false
    }
  }

  return (
    <DialogContent className={DIALOG_FORM}>
      <DialogHeader>
        <DialogTitle>
          <AdminMessage id="Create promo code" />
        </DialogTitle>
        <DialogDescription>
          <AdminMessage id="Create a customer-facing code pointing to an active discount." />
        </DialogDescription>
      </DialogHeader>
      <form onSubmit={handleSubmit} className="grid gap-4">
        <div className="grid gap-1.5">
          <Label htmlFor={adminId("create-code-discount")}>
            <AdminMessage id="Discount" />
          </Label>
          {activeDiscounts.length > 0 ? (
            <select
              id={adminId("create-code-discount")}
              className="h-9 rounded-md border bg-background px-2 text-sm"
              value={effectiveDiscountId}
              onChange={(e) => setDiscountId(e.target.value)}
              required
            >
              <option value="">{text("Select a discount…")}</option>
              {activeDiscounts.map((d) => (
                <option key={d.id} value={d.id}>
                  {d.name} ({formatDiscountTerms(d)})
                </option>
              ))}
            </select>
          ) : (
            <Input
              id={adminId("create-code-discount")}
              value={effectiveDiscountId}
              onChange={(e) => setDiscountId(e.target.value)}
              placeholder="dsc_..."
              required
            />
          )}
        </div>

        <div className="grid gap-1.5">
          <Label htmlFor={adminId("create-code-value")}>
            <AdminMessage id="Code" />
          </Label>
          <Input
            id={adminId("create-code-value")}
            value={code}
            onChange={(e) => setCode(e.target.value)}
            placeholder="SAVE20"
            required
          />
        </div>

        <div className="grid gap-1.5">
          <Label htmlFor={adminId("create-code-customer")}>
            <AdminMessage id="Restrict to customer ID (optional)" />
          </Label>
          <Input
            id={adminId("create-code-customer")}
            value={customerId}
            onChange={(e) => setCustomerId(e.target.value)}
            placeholder="cus_..."
          />
        </div>

        <div className="grid gap-3 sm:grid-cols-2">
          <div className="grid gap-1.5">
            <Label htmlFor={adminId("create-code-max")}>
              <AdminMessage id="Max redemptions (optional)" />
            </Label>
            <Input
              id={adminId("create-code-max")}
              type="number"
              min={1}
              step={1}
              value={maxRedemptions}
              onChange={(e) => setMaxRedemptions(e.target.value)}
              placeholder={text("Unlimited")}
            />
          </div>
          <div className="grid gap-1.5">
            <Label htmlFor={adminId("create-code-max-customer")}>
              <AdminMessage id="Max per customer (optional)" />
            </Label>
            <Input
              id={adminId("create-code-max-customer")}
              type="number"
              min={1}
              step={1}
              value={maxPerCustomer}
              onChange={(e) => setMaxPerCustomer(e.target.value)}
              placeholder={text("Unlimited")}
            />
          </div>
        </div>

        <div className="grid gap-1.5">
          <Label htmlFor={adminId("create-code-expires")}>
            <AdminMessage id="Expires (optional)" />
          </Label>
          <Input
            id={adminId("create-code-expires")}
            type="datetime-local"
            value={expiresAt}
            onChange={(e) => setExpiresAt(e.target.value)}
          />
        </div>

        {error && (
          <p role="alert" className="text-sm text-destructive">
            {error}
          </p>
        )}

        <DialogFooter>
          <Button
            type="button"
            variant="outline"
            disabled={mutation.isPending}
            onClick={onClose}
          >
            <AdminMessage id="Cancel" />
          </Button>
          <Button type="submit" disabled={mutation.isPending}>
            {mutation.isPending ? text("Saving…") : text("Create promo code")}
          </Button>
        </DialogFooter>
      </form>
    </DialogContent>
  )
}

function EditDiscountCodeDialog({
  code,
  onClose,
}: {
  code: DiscountCode | null
  onClose: () => void
}) {
  const busyRef = React.useRef(false)
  return (
    <Dialog
      open={code !== null}
      onOpenChange={(open) => {
        if (!open && !busyRef.current) onClose()
      }}
    >
      {code && (
        <EditDiscountCodeDialogContent
          key={`${code.id}:${code.updated_at}`}
          code={code}
          busyRef={busyRef}
          onClose={onClose}
        />
      )}
    </Dialog>
  )
}

function EditDiscountCodeDialogContent({
  code,
  busyRef,
  onClose,
}: {
  code: DiscountCode
  busyRef: React.MutableRefObject<boolean>
  onClose: () => void
}) {
  const { adminMutations, toast } = useAdminServices()
  const { id: adminId, text } = useAdminUI()
  const queryClient = useQueryClient()
  const mutation = useMutation(adminMutations.updateDiscountCode(queryClient))

  const initialMax =
    code.max_redemptions !== null ? String(code.max_redemptions) : ""
  const initialMaxPerCustomer =
    code.max_redemptions_per_customer !== null
      ? String(code.max_redemptions_per_customer)
      : ""
  const initialExpiresAt = React.useMemo(
    () => toDatetimeLocal(code.expires_at),
    [code.expires_at]
  )

  const [status, setStatus] = React.useState<"active" | "inactive">(code.status)
  const [maxRedemptions, setMaxRedemptions] = React.useState(initialMax)
  const [maxPerCustomer, setMaxPerCustomer] = React.useState(
    initialMaxPerCustomer
  )
  const [expiresAt, setExpiresAt] = React.useState(initialExpiresAt)
  const [error, setError] = React.useState<string | null>(null)

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault()
    if (busyRef.current || mutation.isPending) return
    setError(null)

    const maxChanged = maxRedemptions.trim() !== initialMax
    if (maxChanged && initialMax && !maxRedemptions.trim()) {
      setError(
        "Existing max redemptions cannot be cleared; enter a positive whole number."
      )
      return
    }
    const maxTotal = parseOptionalPositiveInt(maxRedemptions)
    if (!maxTotal.ok) {
      setError("Max redemptions must be a positive whole number.")
      return
    }

    const maxCustomerChanged = maxPerCustomer.trim() !== initialMaxPerCustomer
    if (
      maxCustomerChanged &&
      initialMaxPerCustomer &&
      !maxPerCustomer.trim()
    ) {
      setError(
        "Existing per-customer cap cannot be cleared; enter a positive whole number."
      )
      return
    }
    const maxCustomer = parseOptionalPositiveInt(maxPerCustomer)
    if (!maxCustomer.ok) {
      setError("Max redemptions per customer must be a positive whole number.")
      return
    }

    const expiresChanged = expiresAt.trim() !== initialExpiresAt
    if (expiresChanged && initialExpiresAt && !expiresAt.trim()) {
      setError("Existing expiration date cannot be cleared; keep or extend it.")
      return
    }
    let nextExpiresAt: string | undefined
    if (expiresChanged && expiresAt.trim()) {
      nextExpiresAt = fromDatetimeLocal(expiresAt)
      if (!nextExpiresAt) {
        setError("Enter a valid expiration date and time.")
        return
      }
    }

    const body: UpdateDiscountCodeParams = {
      ...(status !== code.status ? { status } : {}),
      ...(maxChanged && maxTotal.value !== undefined
        ? { max_redemptions: maxTotal.value }
        : {}),
      ...(maxCustomerChanged && maxCustomer.value !== undefined
        ? { max_redemptions_per_customer: maxCustomer.value }
        : {}),
      ...(nextExpiresAt ? { expires_at: nextExpiresAt } : {}),
    }

    if (Object.keys(body).length === 0) {
      onClose()
      return
    }

    busyRef.current = true
    try {
      await mutation.mutateAsync({ id: code.id, body })
      toast.success("Promo code updated")
      onClose()
    } catch (err) {
      setError(errorText(err).text)
    } finally {
      busyRef.current = false
    }
  }

  return (
    <DialogContent className={DIALOG_FORM}>
      <DialogHeader>
        <DialogTitle>
          {`${text("Edit promo code")} · ${code.code}`}
        </DialogTitle>
        <DialogDescription>
          <AdminMessage id="Update status, redemption caps, or expiration timestamp." />
        </DialogDescription>
      </DialogHeader>
      <form onSubmit={handleSubmit} className="grid gap-4">
        <div className="grid gap-1.5">
          <Label htmlFor={adminId("edit-code-status")}>
            <AdminMessage id="Status" />
          </Label>
          <select
            id={adminId("edit-code-status")}
            className="h-9 rounded-md border bg-background px-2 text-sm"
            value={status}
            onChange={(e) =>
              setStatus(e.target.value as "active" | "inactive")
            }
          >
            <option value="active">{text("Active")}</option>
            <option value="inactive">{text("Inactive")}</option>
          </select>
        </div>
        <div className="grid gap-3 sm:grid-cols-2">
          <div className="grid gap-1.5">
            <Label htmlFor={adminId("edit-code-max")}>
              <AdminMessage id="Max redemptions" />
            </Label>
            <Input
              id={adminId("edit-code-max")}
              type="number"
              min={1}
              step={1}
              value={maxRedemptions}
              onChange={(e) => setMaxRedemptions(e.target.value)}
              placeholder={text("Unlimited")}
            />
          </div>
          <div className="grid gap-1.5">
            <Label htmlFor={adminId("edit-code-max-customer")}>
              <AdminMessage id="Max per customer" />
            </Label>
            <Input
              id={adminId("edit-code-max-customer")}
              type="number"
              min={1}
              step={1}
              value={maxPerCustomer}
              onChange={(e) => setMaxPerCustomer(e.target.value)}
              placeholder={text("Unlimited")}
            />
          </div>
        </div>
        <div className="grid gap-1.5">
          <Label htmlFor={adminId("edit-code-expires")}>
            <AdminMessage id="Expires" />
          </Label>
          <Input
            id={adminId("edit-code-expires")}
            type="datetime-local"
            value={expiresAt}
            onChange={(e) => setExpiresAt(e.target.value)}
          />
          {(initialMax || initialMaxPerCustomer || initialExpiresAt) && (
            <p className="text-xs text-muted-foreground">
              <AdminMessage id="Existing caps and expiration dates can be kept or raised, not cleared." />
            </p>
          )}
        </div>
        {error && (
          <p role="alert" className="text-sm text-destructive">
            {error}
          </p>
        )}
        <DialogFooter>
          <Button
            type="button"
            variant="outline"
            disabled={mutation.isPending}
            onClick={onClose}
          >
            <AdminMessage id="Cancel" />
          </Button>
          <Button type="submit" disabled={mutation.isPending}>
            {mutation.isPending ? text("Saving…") : text("Save changes")}
          </Button>
        </DialogFooter>
      </form>
    </DialogContent>
  )
}
