import * as React from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import type { ColumnDef } from "@tanstack/react-table"

import { CursorPager } from "#orba/components/cursor-pager"
import { DataTable } from "#orba/components/data-table"
import { FormField } from "#orba/components/form-field"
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
import { Input } from "#orba/components/ui/input"
import { useAdminServices } from "#orba/context"
import { useCatalogAdminUpdates, useCatalogArea } from "#orba/lib/capabilities"
import { useConfirm } from "#orba/lib/confirm"
import { useCursorPages, useUrlCursor } from "#orba/lib/cursor-pages"
import { errorText } from "#orba/lib/error-text"
import { formatDate, formatNativeAmount, shortId } from "#orba/lib/format"
import { Link, useSearchParams } from "#orba/router"
import { useAdminUI } from "#orba/ui-context"
import type { Discount, DiscountCode } from "#orck/wire"

import {
  CreateDiscountCodeDialog,
  EditDiscountCodeDialog,
} from "./discounts/code-dialogs"
import {
  CreateDiscountDialog,
  EditDiscountDialog,
} from "./discounts/discount-dialogs"
import {
  formatDiscountTerms,
  formatDuration,
  formatRedemptions,
} from "./discounts/model"

type DiscountStatusFilter = "" | "active" | "archived"
type CodeStatusFilter = "" | "active" | "inactive"

export function DiscountsPage() {
  return useCatalogArea() ? <DiscountsView /> : null
}

function DiscountsView() {
  const { adminQueries, adminMutations, toast, toastApiError } =
    useAdminServices()
  const { id: adminId } = useAdminUI()
  const canUpdate = useCatalogAdminUpdates()
  const confirm = useConfirm()
  const queryClient = useQueryClient()

  const [params, setParams] = useSearchParams()
  const rawStatus = params.get("status") ?? ""
  const status: DiscountStatusFilter =
    rawStatus === "active" || rawStatus === "archived" ? rawStatus : ""

  const paging = useUrlCursor(25, "discounts")
  const discountsQuery = useQuery(
    adminQueries.discounts(status ? { status } : {}, paging.size, paging.cursor)
  )

  const [selectedDiscount, setSelectedDiscount] =
    React.useState<Discount | null>(null)
  const [createOpen, setCreateOpen] = React.useState(false)
  const [editingDiscount, setEditingDiscount] = React.useState<Discount | null>(
    null
  )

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
                  First-time only
                </Badge>
              )}
              {selected && (
                <Badge variant="secondary" className="text-[11px]">
                  Selected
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
                Min{" "}
                {formatNativeAmount(d.min_subtotal, d.min_subtotal_currency)}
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
              Promo codes
            </Button>
            {canUpdate && (
              <>
                <Button
                  type="button"
                  size="sm"
                  variant="outline"
                  onClick={() => setEditingDiscount(d)}
                >
                  Edit
                </Button>
                {d.status === "active" && (
                  <Button
                    type="button"
                    size="sm"
                    variant="ghost"
                    disabled={updateDiscount.isPending}
                    onClick={() => void handleArchive(d)}
                  >
                    Archive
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
          <h1 className="text-2xl font-semibold tracking-tight">Discounts</h1>
          <p className="text-sm text-muted-foreground">
            Reusable percentage, fixed-amount, and free-shipping discounts and
            campaign offer codes.
          </p>
        </div>
        {canUpdate && (
          <Button type="button" onClick={() => setCreateOpen(true)}>
            Create discount
          </Button>
        )}
      </div>

      <div className="flex flex-wrap items-end gap-3">
        <FormField id="discount-status-filter" label="Status">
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
            <option value="">All statuses</option>
            <option value="active">Active</option>
            <option value="archived">Archived</option>
          </select>
        </FormField>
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
            emptyMessage={
              status
                ? "No discounts match these filters."
                : "No discounts yet."
            }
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
  const { id: adminId } = useAdminUI()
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
          <span className="text-muted-foreground">Any customer</span>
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
                    Edit
                  </Button>
                  <Button
                    type="button"
                    size="sm"
                    variant="ghost"
                    disabled={updateCode.isPending}
                    onClick={() => void handleToggleCodeStatus(code)}
                  >
                    {code.status === "active" ? "Deactivate" : "Activate"}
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
              ? `Promo codes · ${selectedDiscount.name}`
              : "Promo codes"}
          </CardTitle>
          <CardDescription>
            Customer-facing codes that apply a reusable discount at checkout.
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
              Show all promo codes
            </Button>
          )}
          {canUpdate && (
            <Button
              type="button"
              size="sm"
              onClick={() => setCreateCodeOpen(true)}
            >
              Create promo code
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
          <FormField id="promo-code-status" label="Status">
            <select
              id={adminId("promo-code-status")}
              className="h-9 rounded-md border bg-background px-2 text-sm"
              value={codeStatus}
              onChange={(e) =>
                setCodeStatus(e.target.value as CodeStatusFilter)
              }
            >
              <option value="">All statuses</option>
              <option value="active">Active</option>
              <option value="inactive">Inactive</option>
            </select>
          </FormField>
          <FormField id="promo-code-search" label="Code">
            <Input
              id={adminId("promo-code-search")}
              value={codeSearch}
              onChange={(e) => setCodeSearch(e.target.value)}
              placeholder="Filter by code…"
              className="w-48"
            />
          </FormField>
          <Button type="submit" size="sm" variant="outline">
            Apply filters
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
              Clear filters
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
              emptyMessage={
                selectedDiscount || codeStatus || appliedSearch
                  ? "No promo codes match these filters."
                  : "No promo codes yet."
              }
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
