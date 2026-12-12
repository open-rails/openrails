import * as React from "react"

import { FormField } from "#orba/components/form-field"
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
import { DIALOG_FORM } from "#orba/lib/dialog-width"
import { useAdminUI } from "#orba/ui-context"

export const SELECT_CLASS = "h-9 rounded-md border bg-background px-2 text-sm"

export function DiscountDialogForm({
  title,
  description,
  submitLabel,
  pending,
  submitDisabled = false,
  error,
  onCancel,
  onSubmit,
  children,
}: {
  title: string
  description: string
  submitLabel: string
  pending: boolean
  submitDisabled?: boolean
  error: string | null
  onCancel: () => void
  onSubmit: (e: React.FormEvent) => void
  children: React.ReactNode
}) {
  return (
    <DialogContent className={DIALOG_FORM}>
      <DialogHeader>
        <DialogTitle>{title}</DialogTitle>
        <DialogDescription>{description}</DialogDescription>
      </DialogHeader>
      <form onSubmit={onSubmit} className="grid gap-4">
        {children}
        {error && (
          <p role="alert" className="text-sm text-destructive">
            {error}
          </p>
        )}
        <DialogFooter>
          <Button
            type="button"
            variant="outline"
            disabled={pending}
            onClick={onCancel}
          >
            Cancel
          </Button>
          <Button type="submit" disabled={pending || submitDisabled}>
            {pending ? "Saving…" : submitLabel}
          </Button>
        </DialogFooter>
      </form>
    </DialogContent>
  )
}

export function GuardedDialog({
  open,
  onClose,
  children,
}: {
  open: boolean
  onClose: () => void
  children: (setBusy: (busy: boolean) => void) => React.ReactNode
}) {
  const [busy, setBusy] = React.useState(false)
  return (
    <Dialog
      open={open}
      onOpenChange={(next) => {
        if (!next && !busy) onClose()
      }}
    >
      {open ? children(setBusy) : null}
    </Dialog>
  )
}

export function RedemptionCapFields({
  maxId,
  maxPerCustomerId,
  maxLabel,
  maxPerCustomerLabel,
  maxRedemptions,
  maxPerCustomer,
  onMaxRedemptionsChange,
  onMaxPerCustomerChange,
}: {
  maxId: string
  maxPerCustomerId: string
  maxLabel: string
  maxPerCustomerLabel: string
  maxRedemptions: string
  maxPerCustomer: string
  onMaxRedemptionsChange: (value: string) => void
  onMaxPerCustomerChange: (value: string) => void
}) {
  const { id: adminId } = useAdminUI()
  return (
    <div className="grid gap-3 sm:grid-cols-2">
      <FormField id={maxId} label={maxLabel}>
        <Input
          id={adminId(maxId)}
          type="number"
          min={1}
          step={1}
          value={maxRedemptions}
          onChange={(e) => onMaxRedemptionsChange(e.target.value)}
          placeholder="Unlimited"
        />
      </FormField>
      <FormField id={maxPerCustomerId} label={maxPerCustomerLabel}>
        <Input
          id={adminId(maxPerCustomerId)}
          type="number"
          min={1}
          step={1}
          value={maxPerCustomer}
          onChange={(e) => onMaxPerCustomerChange(e.target.value)}
          placeholder="Unlimited"
        />
      </FormField>
    </div>
  )
}

export function EditExpiryField({
  id,
  label,
  value,
  onChange,
  showNoClearHint,
}: {
  id: string
  label: string
  value: string
  onChange: (value: string) => void
  showNoClearHint: boolean
}) {
  const { id: adminId } = useAdminUI()
  return (
    <FormField id={id} label={label}>
      <Input
        id={adminId(id)}
        type="datetime-local"
        value={value}
        onChange={(e) => onChange(e.target.value)}
      />
      {showNoClearHint && (
        <p className="text-xs text-muted-foreground">
          Existing caps and expiration dates can be kept or raised, not cleared.
        </p>
      )}
    </FormField>
  )
}
