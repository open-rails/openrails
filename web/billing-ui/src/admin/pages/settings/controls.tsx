import { useAdminUI } from "#orba/ui-context"
import { useAdminServices } from "#orba/context"
import * as React from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"

import { Badge } from "#orba/components/ui/badge"
import { Button } from "#orba/components/ui/button"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  DialogTrigger,
} from "#orba/components/ui/dialog"
import { Label } from "#orba/components/ui/label"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "#orba/components/ui/select"
import { Textarea } from "#orba/components/ui/textarea"
import type { MerchantControls, UpdateMerchantControlsParams } from "#orck/wire"
import { formatDate } from "#orba/lib/format"
import { DIALOG_FORM } from "#orba/lib/dialog-width"
import { useMerchantConfigUpdates } from "#orba/lib/capabilities"

type Writes = MerchantControls["writes"]

const WRITES: { value: Writes; label: string }[] = [
  { value: "readonly", label: "Read-only: nothing reaches a provider" },
  {
    value: "limited",
    label:
      "Limited: customers can check out, pay, and cancel; automated renewals, retries, and provider cancels wait in Provider Outbox",
  },
  {
    value: "full",
    label:
      "Full: automated billing runs (renewals, retries, refunds, and cancellations)",
  },
]

// ControlsCard shows the merchant's operator controls, and lets a person
// who may change its configuration change them, with a reason.
export function ControlsCard() {
  const { adminQueries } = useAdminServices()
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
        <div className="grid min-w-0 flex-1 gap-1">
          <h2 className="text-base font-semibold">Provider access</h2>
          <p className="text-sm text-muted-foreground">
            What OpenRails may do at this merchant's payment providers, for
            every account below. A new merchant starts read-only with external
            provider cancels, deletes, and refunds requiring approval until
            turned on here.
          </p>
        </div>
        {updates && <ChangeControlsDialog controls={c} />}
      </div>
      <p className="text-sm font-medium" data-testid="provider-access-mode">
        {mode?.label ?? c.writes}
      </p>
      <div className="flex flex-wrap gap-2 text-sm">
        <Badge variant="secondary" data-testid="provider-access-destructive">
          {destructiveBadgeLabel(c)}
        </Badge>
      </div>
      {!c.book_armed && (
        <p className="text-sm text-muted-foreground">
          This database is a copy of the billing book: nothing reaches a
          provider whatever writes say, until an operator arms it.
        </p>
      )}
      {(c.held_mail_count ?? 0) > 0 && (
        <p
          className="rounded-md border bg-muted/50 p-3 text-sm text-muted-foreground"
          data-testid="provider-access-held-mail"
        >
          {c.held_mail_count}{" "}
          {c.held_mail_count === 1
            ? "customer email remains"
            : "customer emails remain"}{" "}
          held from read-only mode and{" "}
          {c.held_mail_count === 1 ? "was" : "were"} not sent automatically.
          Inspect, release, or discard with{" "}
          <code className="font-mono text-xs">
            openrails merchant held-mail
          </code>
          .
        </p>
      )}
      {c.changed_at && (
        <p className="text-xs text-muted-foreground">
          Last changed {formatDate(c.changed_at)}
          {c.changed_by ? ` · ${c.changed_by}` : ""}
          {c.reason ? `: ${c.reason}` : ""}
        </p>
      )}
    </section>
  )
}

function ChangeControlsDialog({ controls }: { controls: MerchantControls }) {
  const { toast, toastApiError, adminMutations } = useAdminServices()
  const { id: adminId } = useAdminUI()
  const queryClient = useQueryClient()
  const update = useMutation(adminMutations.updateMerchantControls(queryClient))
  const [open, setOpen] = React.useState(false)
  const [writes, setWrites] = React.useState<Writes>(controls.writes)
  const [armed, setArmed] = React.useState(controls.destructive_armed)
  const [reason, setReason] = React.useState("")
  const reset = (next: boolean) => {
    if (next) {
      setWrites(controls.writes)
      setArmed(controls.destructive_armed)
      setReason("")
    }
    setOpen(next)
  }
  const change: UpdateMerchantControlsParams = { reason: reason.trim() }
  if (writes !== controls.writes) change.writes = writes
  if (armed !== controls.destructive_armed) {
    change.destructive_armed = armed
  }
  const changed = Object.keys(change).length > 1
  const turnsOnFull = writes === "full" && controls.writes !== "full"
  const armsDestructive = armed && !controls.destructive_armed
  const dangerousChange = turnsOnFull || armsDestructive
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
            Change
          </Button>
        }
      />
      <DialogContent className={DIALOG_FORM}>
        <DialogHeader>
          <DialogTitle>Change provider writes</DialogTitle>
          <DialogDescription>
            Choose what OpenRails may send to this merchant&apos;s payment
            providers and provide a brief reason.
          </DialogDescription>
        </DialogHeader>
        <form onSubmit={(event) => void submit(event)} className="grid gap-4">
          <div className="grid gap-1.5">
            <Label htmlFor={adminId("controls-writes")}>Writes</Label>
            <Select
              items={WRITES.map((w) => ({
                value: w.value,
                label: w.label,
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
                    {w.label}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </div>
          <label className="flex items-start gap-2 text-sm">
            <input
              type="checkbox"
              className="mt-1"
              checked={!armed}
              onChange={(event) => setArmed(!event.target.checked)}
            />
            <span className="grid gap-0.5">
              Require approval for external provider cancels, deletes, and
              refunds
              <span className="text-xs text-muted-foreground">
                When checked, external provider cancels, deletes, and refunds
                (excluding active Stripe cancels) wait in Provider Outbox until
                armed or approved. Automated card renewals and dunning retries
                still run under Full writes, and verified local endings and
                revocations apply automatically.
              </span>
            </span>
          </label>
          {turnsOnFull && (
            <p
              role="alert"
              className="rounded-md border border-destructive/40 bg-destructive/5 p-3 text-sm text-destructive"
              data-testid="turns-on-full-warning"
            >
              Full immediately enables automated card renewals and dunning
              retries (even while external provider cancels, deletes, and
              refunds require approval), charging real money on a live account.
              Turn it on only on the one copy of this merchant that stays live.
            </p>
          )}
          {armsDestructive && (
            <p
              role="alert"
              className="rounded-md border border-destructive/40 bg-destructive/5 p-3 text-sm text-destructive"
              data-testid="arms-destructive-warning"
            >
              {writes === "full"
                ? "Unchecking this immediately arms destructive external provider writes: cancels, deletes, and refunds will execute directly against payment providers without waiting in Provider Outbox."
                : `Unchecking this arms destructive external provider writes (cancels, deletes, and refunds). While writes are ${writes === "readonly" ? "read-only" : "limited"} they stay held, and they will execute automatically against payment providers as soon as writes are raised to Full.`}
            </p>
          )}
          <div className="grid gap-1.5">
            <Label htmlFor={adminId("controls-reason")}>Reason</Label>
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
              type="button"
              variant="outline"
              disabled={update.isPending}
              onClick={() => reset(false)}
            >
              Cancel
            </Button>
            <Button
              type="submit"
              variant={dangerousChange ? "destructive" : "default"}
              disabled={!changed || !reason.trim() || update.isPending}
            >
              {turnsOnFull
                ? "Turn on full writes"
                : armsDestructive
                  ? "Arm destructive writes"
                  : "Save"}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}

function destructiveBadgeLabel(c: MerchantControls): string {
  if (!c.destructive_armed) {
    return "External provider cancels, deletes, and refunds require approval"
  }
  if (c.writes === "full") {
    return "External provider cancels, deletes, and refunds run"
  }
  if (c.writes === "limited") {
    return "External provider cancels, deletes, and refunds armed (held while limited)"
  }
  return "External provider cancels, deletes, and refunds armed (held while read-only)"
}
