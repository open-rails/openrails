import * as React from "react"
import { HugeiconsIcon } from "@hugeicons/react"
import { Add01Icon, Delete02Icon } from "@hugeicons/core-free-icons"
import { useForm } from "@tanstack/react-form"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"

import { CursorPager } from "#orba/components/cursor-pager"
import { FormField } from "#orba/components/form-field"
import { FormFieldErrors } from "#orba/components/form-field-errors"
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
  DialogTrigger,
} from "#orba/components/ui/dialog"
import { Input } from "#orba/components/ui/input"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "#orba/components/ui/select"
import { useAdminServices } from "#orba/context"
import { ApiError } from "#orba/lib/api/client"
import { useAdminUpdates } from "#orba/lib/capabilities"
import { useUrlCursor } from "#orba/lib/cursor-pages"
import { DIALOG_FORM } from "#orba/lib/dialog-width"
import { formatDate } from "#orba/lib/format"
import { useAdminUI } from "#orba/ui-context"

import {
  DEFAULT_GRANT_DURATION,
  GRANT_DURATIONS,
  grantTerm,
  type GrantDuration,
} from "./grant-duration"

export function CustomerEntitlements({ customerId }: { customerId: string }) {
  const { adminQueries } = useAdminServices()

  const pages = useUrlCursor(25, "entitlements")
  const { data, isFetching } = useQuery(
    adminQueries.customerEntitlements(customerId, pages.size, pages.cursor)
  )
  const keys = data?.data ?? []
  return (
    <Card>
      <CardHeader>
        <CardTitle className="text-sm">Entitlements</CardTitle>
      </CardHeader>
      <CardContent className="grid gap-3">
        <p className="text-xs text-muted-foreground">
          The keys of the products this customer holds now.
        </p>
        {keys.length === 0 ? (
          <p className="text-sm text-muted-foreground">No entitlements.</p>
        ) : (
          <div className="flex flex-wrap gap-2">
            {keys.map((e) => (
              <Badge key={e.entitlement} variant="secondary">
                {e.entitlement}
              </Badge>
            ))}
          </div>
        )}
        <CursorPager
          pages={pages}
          rows={data?.data?.length ?? 0}
          nextCursor={data?.next_cursor}
          busy={isFetching}
        />
      </CardContent>
    </Card>
  )
}

const GRANT_STATUS_RANK: Record<string, number> = {
  active: 0,
  scheduled: 1,
  expired: 2,
  revoked: 3,
}

// sortProductAccessGrants places active grants above expired and revoked rows
// while preserving each status tier's original order.
export function sortProductAccessGrants<T extends { status: string }>(
  grants: readonly T[]
): T[] {
  return [...grants].sort(
    (a, b) =>
      (GRANT_STATUS_RANK[a.status] ?? 4) - (GRANT_STATUS_RANK[b.status] ?? 4)
  )
}

// isNoisyGraceGrant identifies open-ended or inactive renewal grace rows that
// clutter Customer Detail Product access and belong behind a secondary toggle.
export function isNoisyGraceGrant(g: {
  source_type: string
  ends_at?: string | null
  status: string
}): boolean {
  return g.source_type === "grace" && (!g.ends_at || g.status !== "active")
}

export function CustomerProductAccess({ customerId }: { customerId: string }) {
  const { adminQueries } = useAdminServices()

  const canUpdate = useAdminUpdates()
  const pages = useUrlCursor(25, "access")
  const [showGrace, setShowGrace] = React.useState(false)
  const { data, isFetching } = useQuery(
    adminQueries.customerProductAccess(customerId, pages.size, pages.cursor)
  )
  const sorted = React.useMemo(
    () => sortProductAccessGrants(data?.data ?? []),
    [data?.data]
  )
  const primaryGrants = sorted.filter((g) => !isNoisyGraceGrant(g))
  const graceGrants = sorted.filter((g) => isNoisyGraceGrant(g))
  const visibleGrants = showGrace ? sorted : primaryGrants

  return (
    <Card>
      <CardHeader className="flex flex-row items-center justify-between gap-2">
        <CardTitle className="text-sm">Product access</CardTitle>
        {graceGrants.length > 0 && (
          <Button
            type="button"
            variant="ghost"
            size="sm"
            onClick={() => setShowGrace((prev) => !prev)}
          >
            {showGrace
              ? "Hide renewal grace"
              : `Show ${graceGrants.length} renewal grace ${graceGrants.length === 1 ? "entry" : "entries"}`}
          </Button>
        )}
      </CardHeader>
      <CardContent className="grid gap-3">
        {sorted.length === 0 ? (
          <p className="text-sm text-muted-foreground">No product access.</p>
        ) : visibleGrants.length === 0 ? (
          <p className="text-sm text-muted-foreground">
            No active or scheduled product grants. {graceGrants.length} renewal
            grace {graceGrants.length === 1 ? "entry is" : "entries are"}{" "}
            hidden.
          </p>
        ) : (
          <div className="grid gap-4">
            {visibleGrants.map((g) => {
              const revocable = g.status !== "expired" && g.status !== "revoked"
              return (
                <div key={g.id} className="flex min-w-0 items-start gap-3">
                  <div className="min-w-0 flex-1">
                    <div className="flex min-w-0 items-center gap-2">
                      <p className="truncate text-sm font-medium">
                        {g.product_name || "Unknown product"}
                      </p>
                      <StatusBadge status={g.status} />
                    </div>
                    <p className="mt-1 text-xs text-muted-foreground">
                      {accessSource(g)}
                    </p>
                    <p className="text-xs text-muted-foreground tabular-nums">
                      {`From ${formatDate(g.starts_at)}`}
                      {" · "}
                      {g.ends_at
                        ? `Ends ${formatDate(g.ends_at)}`
                        : "No end date"}
                    </p>
                  </div>
                  {canUpdate && revocable && (
                    <RevokeProductAccessButton
                      customerId={customerId}
                      grantId={g.id}
                      label="Revoke product access"
                    />
                  )}
                </div>
              )
            })}
          </div>
        )}
        <CursorPager
          pages={pages}
          rows={data?.data?.length ?? 0}
          nextCursor={data?.next_cursor}
          busy={isFetching}
        />
      </CardContent>
    </Card>
  )
}

// accessSource says in words what an access window comes from.
export function accessSource(g: {
  source_type: string
  grant_reason?: string | null
  note?: string | null
}): string {
  switch (g.source_type) {
    case "subscription":
      return "Subscription"
    case "grace":
      return "Renewal grace"
    case "purchase":
      return "Purchase"
    case "book_history":
      return g.note ? `Imported history: ${g.note}` : "Imported history"
    default: {
      const reasons: Record<string, string> = {
        comp: "Complimentary",
        staff: "Granted by staff",
        import: "Imported",
        book_history: "Imported history",
        migration: "Carried over",
      }
      const why = reasons[g.grant_reason ?? "staff"] ?? "Granted by staff"
      return g.note ? `${why}: ${g.note}` : why
    }
  }
}

function RevokeProductAccessButton({
  customerId,
  grantId,
  label,
}: {
  customerId: string
  grantId: string
  label: string
}) {
  const { toast, toastApiError, adminMutations } = useAdminServices()
  const { id: adminId } = useAdminUI()

  const queryClient = useQueryClient()
  const revoke = useMutation(
    adminMutations.revokeCustomerProductAccess(queryClient, customerId)
  )
  const [open, setOpen] = React.useState(false)
  const [reason, setReason] = React.useState("")

  return (
    <Dialog open={open} onOpenChange={setOpen}>
      <DialogTrigger
        render={
          <Button variant="ghost" size="icon" aria-label={label}>
            <HugeiconsIcon
              icon={Delete02Icon}
              className="size-4 text-destructive"
            />
          </Button>
        }
      />
      <DialogContent className={DIALOG_FORM}>
        <DialogHeader>
          <DialogTitle>Take the product back</DialogTitle>
          <DialogDescription>
            The customer loses its entitlements now. The grant stays on record
            with your reason.
          </DialogDescription>
        </DialogHeader>
        <FormField label="Reason" id="revoke-access-reason">
          <Input
            id={adminId("revoke-access-reason")}
            value={reason}
            onChange={(e) => setReason(e.target.value)}
            maxLength={500}
          />
        </FormField>
        <DialogFooter>
          <Button variant="outline" onClick={() => setOpen(false)}>
            Cancel
          </Button>
          <Button
            variant="destructive"
            disabled={!reason.trim() || revoke.isPending}
            onClick={async () => {
              try {
                await revoke.mutateAsync({ grantId, reason: reason.trim() })
                toast.success("Product access revoked")
                setOpen(false)
              } catch (err) {
                toastApiError(err, label)
              }
            }}
          >
            {revoke.isPending ? "Revoking…" : "Revoke"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

export function GrantProductAccessDialog({
  customerId,
}: {
  customerId: string
}) {
  const { toast, toastApiError, adminMutations, adminQueries, queryKeys } =
    useAdminServices()
  const { id: adminId } = useAdminUI()

  const [open, setOpen] = React.useState(false)
  // One grant keeps one key until billing answers it: a retry after a lost
  // answer replays the first grant instead of granting again.
  const pendingKey = React.useRef<string | null>(null)
  const queryClient = useQueryClient()
  const grant = useMutation(
    adminMutations.grantCustomerProductAccess(queryClient, customerId)
  )
  const { data: products } = useQuery({
    ...adminQueries.allProducts(),
    enabled: open,
  })
  const form = useForm({
    defaultValues: {
      productId: "",
      duration: DEFAULT_GRANT_DURATION as GrantDuration,
      until: "",
      note: "",
    },
    onSubmit: async ({ value }) => {
      const term = grantTerm(value.duration, value.until)
      if (!term) return
      const key = pendingKey.current ?? crypto.randomUUID()
      pendingKey.current = key
      try {
        await grant.mutateAsync({
          grant: {
            productId: value.productId,
            ...term,
            note: value.note.trim() || undefined,
          },
          idempotencyKey: key,
        })
        pendingKey.current = null
        toast.success("Product access granted")
        handleOpenChange(false)
      } catch (err) {
        if (err instanceof ApiError && err.code === "idempotency_key_reused") {
          pendingKey.current = null
          void queryClient.invalidateQueries({
            queryKey: queryKeys.customer(customerId),
          })
          toast.warning("This product was already granted", {
            description:
              "An earlier try went through with other terms. The customer's access is reloaded with it.",
          })
          return
        }
        // Only a definite refusal proves nothing was granted; a lost answer
        // (status 0) or a server error keeps the key for the retry.
        if (err instanceof ApiError && err.status >= 400 && err.status < 500)
          pendingKey.current = null
        toastApiError(err, "Grant product access")
      }
    },
  })

  const handleOpenChange = (next: boolean) => {
    setOpen(next)
    if (!next) {
      pendingKey.current = null
      form.reset()
      grant.reset()
    }
  }

  return (
    <Dialog open={open} onOpenChange={handleOpenChange}>
      <DialogTrigger
        render={
          <Button variant="outline" size="sm">
            <HugeiconsIcon icon={Add01Icon} className="size-4" /> Grant access
          </Button>
        }
      />
      <DialogContent className={DIALOG_FORM}>
        <DialogHeader>
          <DialogTitle>Grant product access</DialogTitle>
          <DialogDescription>
            Give this customer one of your products without a payment. They hold
            its keys while the grant lasts, including keys you add to the
            product later.
          </DialogDescription>
        </DialogHeader>
        <form
          onSubmit={(event) => {
            event.preventDefault()
            event.stopPropagation()
            void form.handleSubmit()
          }}
          className="grid gap-4"
        >
          <div className="grid gap-3">
            <form.Field
              name="productId"
              validators={{
                onChange: ({ value }) => (value ? undefined : "Pick a product"),
              }}
            >
              {(field) => (
                <FormField label="Product" id="pa-product">
                  <Select
                    value={field.state.value}
                    onValueChange={(value) => field.handleChange(value ?? "")}
                  >
                    <SelectTrigger
                      className="w-full"
                      id={adminId("pa-product")}
                      aria-invalid={field.state.meta.errors.length > 0}
                    >
                      <SelectValue placeholder="Pick a product" />
                    </SelectTrigger>
                    <SelectContent>
                      {(products?.data ?? []).map((p) => (
                        <SelectItem key={p.id} value={p.id}>
                          {p.display_name} ({p.key})
                        </SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                  <FormFieldErrors errors={field.state.meta.errors} />
                </FormField>
              )}
            </form.Field>
            <form.Field name="duration">
              {(field) => (
                <FormField
                  label="How long it lasts"
                  id="pa-duration"
                  hint="Days start after any access they already have and move past later paid renewals. A last day stays fixed."
                >
                  <Select
                    items={GRANT_DURATIONS.map((d) => ({
                      value: d.value,
                      label: d.label,
                    }))}
                    value={field.state.value}
                    onValueChange={(value) => {
                      if (value) field.handleChange(value as GrantDuration)
                    }}
                  >
                    <SelectTrigger
                      className="w-full"
                      id={adminId("pa-duration")}
                    >
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      {GRANT_DURATIONS.map((d) => (
                        <SelectItem key={d.value} value={d.value}>
                          {d.label}
                        </SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                </FormField>
              )}
            </form.Field>
            <form.Subscribe selector={(state) => state.values.duration}>
              {(duration) =>
                duration === "until" ? (
                  <form.Field
                    name="until"
                    validators={{
                      onChange: ({ value }) =>
                        grantTerm("until", value)
                          ? undefined
                          : "Pick today or a later date",
                    }}
                  >
                    {(field) => (
                      <FormField label="Last day (UTC)" id="pa-until">
                        <Input
                          id={adminId("pa-until")}
                          type="date"
                          min={new Date().toISOString().slice(0, 10)}
                          value={field.state.value}
                          onBlur={field.handleBlur}
                          onChange={(event) =>
                            field.handleChange(event.target.value)
                          }
                          aria-invalid={field.state.meta.errors.length > 0}
                        />
                        <FormFieldErrors errors={field.state.meta.errors} />
                      </FormField>
                    )}
                  </form.Field>
                ) : null
              }
            </form.Subscribe>
            <form.Field name="note">
              {(field) => (
                <FormField label="Note" id="pa-note">
                  <Input
                    id={adminId("pa-note")}
                    value={field.state.value}
                    onBlur={field.handleBlur}
                    onChange={(event) => field.handleChange(event.target.value)}
                    placeholder="Why it was granted"
                  />
                </FormField>
              )}
            </form.Field>
          </div>
          <DialogFooter>
            <form.Subscribe
              selector={(state) =>
                [
                  state.values.productId,
                  state.canSubmit,
                  state.isSubmitting,
                  grantTerm(state.values.duration, state.values.until) !== null,
                ] as const
              }
            >
              {([productId, canSubmit, isSubmitting, termValid]) => (
                <>
                  <Button
                    type="button"
                    variant="outline"
                    disabled={isSubmitting}
                    onClick={() => handleOpenChange(false)}
                  >
                    Cancel
                  </Button>
                  <Button
                    type="submit"
                    disabled={
                      !productId || !canSubmit || isSubmitting || !termValid
                    }
                  >
                    {isSubmitting ? "Granting…" : "Grant access"}
                  </Button>
                </>
              )}
            </form.Subscribe>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}
