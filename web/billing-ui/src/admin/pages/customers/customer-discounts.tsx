import * as React from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"

import { useAdminUI } from "#orba/ui-context"
import { useAdminServices } from "#orba/context"
import { CursorPager } from "#orba/components/cursor-pager"
import { StatusBadge } from "#orba/components/status-badge"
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
import { useAdminUpdates, useCatalogArea } from "#orba/lib/capabilities"
import { useConfirm } from "#orba/lib/confirm"
import { useUrlCursor } from "#orba/lib/cursor-pages"
import { DIALOG_FORM } from "#orba/lib/dialog-width"
import { errorText } from "#orba/lib/error-text"
import { formatDate, formatNativeAmount, shortId } from "#orba/lib/format"
import { Link } from "#orba/router"
import type {
  CreateCustomerDiscountParams,
  CustomerDiscount,
  Discount,
} from "#orck/wire"

function formatPercentBps(bps: number): string {
  const whole = Math.floor(bps / 100)
  const frac = bps % 100
  if (frac === 0) return `${whole}%`
  return `${whole}.${String(frac).padStart(2, "0").replace(/0+$/, "")}%`
}

function formatDiscountSummary(d: Discount | null | undefined): string {
  if (!d) return "—"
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

function fromDatetimeLocal(value: string): string | undefined {
  const trimmed = value.trim()
  if (!trimmed) return undefined
  const d = new Date(trimmed)
  return Number.isNaN(d.getTime()) ? undefined : d.toISOString()
}

export function CustomerDiscounts({ customerId }: { customerId: string }) {
  const { adminQueries, adminMutations, toast, toastApiError } =
    useAdminServices()
  const canUpdate = useAdminUpdates()
  const confirm = useConfirm()
  const queryClient = useQueryClient()

  const pages = useUrlCursor(25, "discounts")
  const { data, isFetching, error } = useQuery(
    adminQueries.customerDiscounts(customerId, {}, pages.size, pages.cursor)
  )
  const attachments = data?.data ?? []

  const [attachOpen, setAttachOpen] = React.useState(false)
  const revokeMutation = useMutation(
    adminMutations.revokeCustomerDiscount(queryClient)
  )

  const handleRevoke = async (item: CustomerDiscount) => {
    if (item.status !== "active") return
    const label = item.discount?.name ?? shortId(item.discount_id, 14)
    if (
      !(await confirm({
        title: `Revoke "${label}"?`,
        description:
          "The discount will no longer auto-apply on this customer's next checkout.",
        confirmLabel: "Revoke discount",
      }))
    ) {
      return
    }
    try {
      await revokeMutation.mutateAsync({
        customerId,
        attachmentId: item.id,
      })
      toast.success("Attached discount revoked")
    } catch (err) {
      toastApiError(err, "Revoke attached discount")
    }
  }

  return (
    <Card>
      <CardHeader className="flex flex-row items-center justify-between gap-2">
        <CardTitle className="text-sm">Attached discounts</CardTitle>
        {canUpdate && (
          <Button
            type="button"
            size="sm"
            variant="outline"
            onClick={() => setAttachOpen(true)}
          >
            Attach discount
          </Button>
        )}
      </CardHeader>
      <CardContent className="grid gap-3">
        {error ? (
          <p role="alert" className="text-sm text-destructive">
            {errorText(error).text}
          </p>
        ) : attachments.length === 0 ? (
          <p className="text-sm text-muted-foreground">
            No attached discounts.
          </p>
        ) : (
          <Table>
            <TableHeader>
              <TableRow className="hover:bg-transparent">
                <TableHead className="text-muted-foreground">
                  Discount
                </TableHead>
                <TableHead className="text-muted-foreground">Status</TableHead>
                <TableHead className="text-muted-foreground @max-[36rem]/page:hidden">
                  Source
                </TableHead>
                <TableHead className="text-muted-foreground @max-[36rem]/page:hidden">
                  Expires
                </TableHead>
                {canUpdate && (
                  <TableHead className="text-muted-foreground">
                    Actions
                  </TableHead>
                )}
              </TableRow>
            </TableHeader>
            <TableBody>
              {attachments.map((item) => (
                <TableRow key={item.id}>
                  <TableCell>
                    <div className="grid gap-0.5">
                      <span className="text-xs font-medium">
                        {item.discount?.name ?? shortId(item.discount_id, 14)}
                      </span>
                      <span className="text-xs text-muted-foreground tabular-nums">
                        {formatDiscountSummary(item.discount)}
                      </span>
                    </div>
                  </TableCell>
                  <TableCell>
                    <StatusBadge status={item.status} />
                  </TableCell>
                  <TableCell className="@max-[36rem]/page:hidden">
                    <div className="flex flex-wrap items-center gap-1">
                      <Badge variant="outline" className="text-[11px]">
                        {item.source === "claim_link" ? "Claim link" : "Staff"}
                      </Badge>
                      {item.claimed_via && (
                        <span className="font-mono text-xs text-muted-foreground">
                          {item.claimed_via}
                        </span>
                      )}
                    </div>
                  </TableCell>
                  <TableCell className="text-xs tabular-nums @max-[36rem]/page:hidden">
                    {item.expires_at ? formatDate(item.expires_at) : "—"}
                  </TableCell>
                  {canUpdate && (
                    <TableCell>
                      {item.status === "active" ? (
                        <Button
                          type="button"
                          size="sm"
                          variant="ghost"
                          disabled={revokeMutation.isPending}
                          onClick={() => void handleRevoke(item)}
                        >
                          Revoke
                        </Button>
                      ) : (
                        <span className="text-xs text-muted-foreground">—</span>
                      )}
                    </TableCell>
                  )}
                </TableRow>
              ))}
            </TableBody>
          </Table>
        )}
        <CursorPager
          pages={pages}
          rows={attachments.length}
          nextCursor={data?.next_cursor}
          busy={isFetching}
        />
      </CardContent>
      {canUpdate && (
        <AttachDiscountDialog
          customerId={customerId}
          open={attachOpen}
          onOpenChange={setAttachOpen}
        />
      )}
    </Card>
  )
}

function AttachDiscountDialog({
  customerId,
  open,
  onOpenChange,
}: {
  customerId: string
  open: boolean
  onOpenChange: (open: boolean) => void
}) {
  const { adminQueries, adminMutations, toast } = useAdminServices()
  const { id: adminId } = useAdminUI()
  const canReadCatalog = useCatalogArea()
  const queryClient = useQueryClient()
  const mutation = useMutation(
    adminMutations.createCustomerDiscount(queryClient)
  )

  const activeDiscountsQuery = useQuery({
    ...adminQueries.discounts({ status: "active" }, 100),
    enabled: open && canReadCatalog,
  })
  const activeDiscounts = activeDiscountsQuery.data?.data ?? []
  const hasMoreDiscounts = Boolean(activeDiscountsQuery.data?.has_more)

  const [discountId, setDiscountId] = React.useState("")
  const [manualEntry, setManualEntry] = React.useState(false)
  const [expiresAt, setExpiresAt] = React.useState("")
  const [error, setError] = React.useState<string | null>(null)

  const reset = () => {
    setDiscountId("")
    setManualEntry(false)
    setExpiresAt("")
    setError(null)
  }

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault()
    if (mutation.isPending) return
    setError(null)

    const targetId = discountId.trim()
    if (!targetId) {
      setError("Select or enter an active discount.")
      return
    }

    const body: CreateCustomerDiscountParams = {
      discount_id: targetId,
    }
    if (expiresAt.trim()) {
      const iso = fromDatetimeLocal(expiresAt)
      if (!iso) {
        setError("Enter a valid expiration date and time.")
        return
      }
      body.expires_at = iso
    }

    try {
      await mutation.mutateAsync({ customerId, body })
      toast.success("Discount attached to customer")
      reset()
      onOpenChange(false)
    } catch (err) {
      setError(errorText(err).text)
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
          <DialogTitle>Attach discount</DialogTitle>
          <DialogDescription>
            Automatically applies on this customer's next eligible checkout.
          </DialogDescription>
        </DialogHeader>
        <form onSubmit={handleSubmit} className="grid gap-4">
          <div className="grid gap-1.5">
            <div className="flex items-center justify-between gap-2">
              <Label htmlFor={adminId("attach-discount-id")}>Discount</Label>
              {((activeDiscounts.length > 0 &&
                (hasMoreDiscounts || manualEntry)) ||
                (canReadCatalog &&
                  !activeDiscountsQuery.isPending &&
                  activeDiscounts.length === 0)) && (
                <button
                  type="button"
                  className="text-xs text-muted-foreground underline hover:text-foreground"
                  onClick={() => {
                    setManualEntry((prev) => !prev)
                    setDiscountId("")
                  }}
                >
                  {manualEntry
                    ? activeDiscounts.length > 0
                      ? "Choose from list"
                      : "Back to catalog hint"
                    : "Enter discount ID manually"}
                </button>
              )}
            </div>
            {activeDiscounts.length > 0 && !manualEntry ? (
              <select
                id={adminId("attach-discount-id")}
                className="h-9 rounded-md border bg-background px-2 text-sm"
                value={discountId}
                onChange={(e) => setDiscountId(e.target.value)}
                required
              >
                <option value="">Select a discount…</option>
                {activeDiscounts.map((d) => (
                  <option key={d.id} value={d.id}>
                    {`${d.name} (${formatDiscountSummary(d)})`}
                  </option>
                ))}
              </select>
            ) : canReadCatalog &&
              !activeDiscountsQuery.isPending &&
              activeDiscounts.length === 0 &&
              !manualEntry ? (
              <p className="rounded-md border bg-muted/40 px-3 py-2 text-xs text-muted-foreground">
                No active discounts exist yet.{" "}
                <Link
                  to="/catalog/discounts"
                  className="font-medium text-foreground underline underline-offset-2"
                  onClick={() => onOpenChange(false)}
                >
                  Create a discount in Catalog › Discounts
                </Link>{" "}
                first.
              </p>
            ) : (
              <Input
                id={adminId("attach-discount-id")}
                value={discountId}
                onChange={(e) => setDiscountId(e.target.value)}
                placeholder="dsc_..."
                required
              />
            )}
          </div>

          <div className="grid gap-1.5">
            <Label htmlFor={adminId("attach-discount-expires")}>
              Expires at (optional)
            </Label>
            <Input
              id={adminId("attach-discount-expires")}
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
              onClick={() => {
                reset()
                onOpenChange(false)
              }}
            >
              Cancel
            </Button>
            <Button
              type="submit"
              disabled={
                mutation.isPending ||
                (canReadCatalog &&
                  !activeDiscountsQuery.isPending &&
                  activeDiscounts.length === 0 &&
                  !manualEntry)
              }
            >
              {mutation.isPending ? "Saving…" : "Attach discount"}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}
