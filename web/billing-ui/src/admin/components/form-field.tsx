import * as React from "react"

import { InfoPopover } from "#orba/components/info-popover"
import { Label } from "#orba/components/ui/label"
import { cn } from "#orba/lib/utils"
import { useAdminUI } from "#orba/ui-context"

export interface FormFieldProps {
  label: string
  /** Unscoped control id; automatically prefixed via useAdminUI().id(id). */
  id?: string
  /** Already-scoped htmlFor passed directly to Label. */
  htmlFor?: string
  /** Invisible constraint or context shown below the label. */
  hint?: string
  /** Optional InfoPopover content rendered beside the label. */
  info?: React.ReactNode
  className?: string
  children: React.ReactNode
}

export function FormField({
  label,
  id,
  htmlFor,
  hint,
  info,
  className,
  children,
}: FormFieldProps) {
  const { id: adminId } = useAdminUI()
  const resolvedFor = htmlFor ?? (id ? adminId(id) : undefined)

  return (
    <div className={cn("grid gap-1.5", className)}>
      {info ? (
        <div className="flex items-center gap-1.5">
          <Label htmlFor={resolvedFor}>{label}</Label>
          <InfoPopover label={label}>{info}</InfoPopover>
        </div>
      ) : (
        <Label htmlFor={resolvedFor}>{label}</Label>
      )}
      {hint ? (
        <p className="text-[13px] text-muted-foreground">{hint}</p>
      ) : null}
      {children}
    </div>
  )
}
