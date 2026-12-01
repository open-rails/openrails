import { AdminMessage, useAdminUI } from "#orck/admin/ui-context"
import { useAdminServices } from "#orck/admin/context"
import * as React from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"

import { Badge } from "#orck/admin/components/ui/badge"
import { Button } from "#orck/admin/components/ui/button"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  DialogTrigger,
} from "#orck/admin/components/ui/dialog"
import { Label } from "#orck/admin/components/ui/label"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "#orck/admin/components/ui/select"
import { Textarea } from "#orck/admin/components/ui/textarea"
import type {
  MerchantControls,
  UpdateMerchantControlsParams,
} from "#orck/client/generated/wire"
import { formatDate } from "#orck/admin/lib/format"
import { DIALOG_FORM } from "#orck/admin/lib/dialog-width"
import { useMerchantConfigUpdates } from "#orck/admin/lib/capabilities"

type Writes = MerchantControls["writes"]

const WRITES: { value: Writes; label: string }[] = [
  { value: "readonly", label: "Read-only: nothing reaches a provider" },
  {
    value: "limited",
    label: "Limited: what a person asks for runs; renewals and retries wait",
  },
  { value: "full", label: "Full: OpenRails charges, refunds and cancels" },
]

// ControlsCard shows the merchant's operator controls, and lets a person
// who may change its configuration change them, with a reason.
export function ControlsCard() {
  const { adminQueries } = useAdminServices()
  const { text } = useAdminUI()
  const controls = useQuery(adminQueries.merchantControls())
  const updates = useMerchantConfigUpdates()
  if (!controls.data) return null
  const c = controls.data
  const mode = WRITES.find((w) => w.value === c.writes)
  return (
    <section
      id="provider-access"
      className="grid gap-3 rounded-md border p-4"
      data-controls={c.writes}
    >
      <div className="flex flex-wrap items-start justify-between gap-4">
        <div className="grid gap-1">
          <h2 className="text-base font-semibold">
            <AdminMessage id={"Provider access"} />
          </h2>
          <p className="text-sm text-muted-foreground">
            <AdminMessage
              id={
                "What OpenRails may do at this merchant's payment providers, for every account below. A new merchant starts read-only, its renewals held and its destructive actions off, until they are turned on here."
              }
            />
          </p>
        </div>
        {updates && <ChangeControlsDialog controls={c} />}
      </div>
      <p className="text-sm font-medium" data-testid="provider-access-mode">
        {text(mode?.label ?? c.writes)}
      </p>
      <div className="flex flex-wrap gap-2 text-sm">
        <Badge variant="secondary">
          {text(
            c.rebills_held
              ? "Renewals and retries wait"
              : "Renewals and retries run"
          )}
        </Badge>
        <Badge variant="secondary">
          {text(
            c.destructive_armed
              ? "Cancellations and access removals run"
              : "Cancellations and access removals are held"
          )}
        </Badge>
      </div>
      {!c.book_armed && (
        <p className="text-sm text-muted-foreground">
          <AdminMessage
            id={
              "This database is a copy of the billing book: nothing reaches a provider whatever writes say, until an operator arms it."
            }
          />
        </p>
      )}
      {c.changed_at && (
        <p className="text-xs text-muted-foreground">
          <AdminMessage id={"Last changed "} />
          {formatDate(c.changed_at)}
          {c.changed_by ? ` · ${c.changed_by}` : ""}
          {c.reason ? `: ${c.reason}` : ""}
        </p>
      )}
    </section>
  )
}

function ChangeControlsDialog({ controls }: { controls: MerchantControls }) {
  const { toast, toastApiError, adminMutations } = useAdminServices()
  const { id: adminId, text } = useAdminUI()
  const queryClient = useQueryClient()
  const update = useMutation(adminMutations.updateMerchantControls(queryClient))
  const [open, setOpen] = React.useState(false)
  const [writes, setWrites] = React.useState<Writes>(controls.writes)
  const [held, setHeld] = React.useState(controls.rebills_held)
  const [armed, setArmed] = React.useState(controls.destructive_armed)
  const [reason, setReason] = React.useState("")
  const reset = (next: boolean) => {
    if (next) {
      setWrites(controls.writes)
      setHeld(controls.rebills_held)
      setArmed(controls.destructive_armed)
      setReason("")
    }
    setOpen(next)
  }
  const change: UpdateMerchantControlsParams = { reason: reason.trim() }
  if (writes !== controls.writes) change.writes = writes
  if (held !== controls.rebills_held) change.rebills_held = held
  if (armed !== controls.destructive_armed) change.destructive_armed = armed
  const changed = Object.keys(change).length > 1
  const turnsOnFull = writes === "full" && controls.writes !== "full"
  const submit = async (event: React.FormEvent) => {
    event.preventDefault()
    try {
      await update.mutateAsync(change)
      toast.success("Controls changed")
      setOpen(false)
    } catch (err) {
      toastApiError(err, "Change controls")
    }
  }
  return (
    <Dialog open={open} onOpenChange={reset}>
      <DialogTrigger
        render={
          <Button variant="outline" size="sm">
            <AdminMessage id={"Change"} />
          </Button>
        }
      />
      <DialogContent className={DIALOG_FORM}>
        <DialogHeader>
          <DialogTitle>
            <AdminMessage id={"Change provider writes"} />
          </DialogTitle>
          <DialogDescription>
            <AdminMessage
              id={
                "Each change is recorded in the configuration history with who made it and why."
              }
            />
          </DialogDescription>
        </DialogHeader>
        <form onSubmit={(event) => void submit(event)} className="grid gap-4">
          <div className="grid gap-1.5">
            <Label htmlFor={adminId("controls-writes")}>
              <AdminMessage id={"Writes"} />
            </Label>
            <Select
              items={WRITES.map((w) => ({
                value: w.value,
                label: text(w.label),
              }))}
              value={writes}
              onValueChange={(value) => value && setWrites(value as Writes)}
            >
              <SelectTrigger id={adminId("controls-writes")} className="w-full">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {WRITES.map((w) => (
                  <SelectItem key={w.value} value={w.value}>
                    {text(w.label)}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </div>
          <label className="flex items-center gap-2 text-sm">
            <input
              type="checkbox"
              checked={!held}
              onChange={(event) => setHeld(!event.target.checked)}
            />
            <AdminMessage
              id={
                "Release renewals: renewals, retries and scheduled usage charges run"
              }
            />
          </label>
          <label className="flex items-center gap-2 text-sm">
            <input
              type="checkbox"
              checked={armed}
              onChange={(event) => setArmed(event.target.checked)}
            />
            <AdminMessage
              id={
                "Arm destructive actions: cancellations, revocations and provider deletes run"
              }
            />
          </label>
          {turnsOnFull && (
            <p
              role="alert"
              className="rounded-md border border-destructive/40 bg-destructive/5 p-3 text-sm"
            >
              <AdminMessage
                id={
                  "Full lets OpenRails charge, refund and cancel at this merchant's payment providers, with real money on a live account. Turn it on only on the one copy of this merchant that stays live."
                }
              />
            </p>
          )}
          <div className="grid gap-1.5">
            <Label htmlFor={adminId("controls-reason")}>
              <AdminMessage id={"Reason"} />
            </Label>
            <Textarea
              id={adminId("controls-reason")}
              required
              maxLength={2000}
              value={reason}
              onChange={(event) => setReason(event.target.value)}
            />
          </div>
          <DialogFooter>
            <Button
              type="submit"
              variant={turnsOnFull ? "destructive" : "default"}
              disabled={!changed || !reason.trim() || update.isPending}
            >
              {turnsOnFull ? (
                <AdminMessage id={"Turn on full writes"} />
              ) : (
                <AdminMessage id={"Save"} />
              )}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}
