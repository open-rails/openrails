import * as React from "react"
import { HugeiconsIcon } from "@hugeicons/react"
import { Delete02Icon } from "@hugeicons/core-free-icons"
import type {
  FormAsyncValidateOrFn,
  FormValidateOrFn,
  ReactFormExtendedApi,
} from "@tanstack/react-form"

import { Button } from "#orba/components/ui/button"
import { Input } from "#orba/components/ui/input"
import { Label } from "#orba/components/ui/label"
import { useDeclaredUnits } from "#orba/pages/dashboard/units"
import { useAdminUI } from "#orba/ui-context"

import {
  buildMeteredPriceRequest,
  meteredPriceFormValues,
  summarizeMeteredPrice,
} from "./metering-model"

export interface FormIssue {
  fieldId: string
  message: string
}

export const MeteredPriceIssueContext = React.createContext<FormIssue | null>(
  null
)

export type EditorValues = ReturnType<typeof meteredPriceFormValues>
type MeteredPriceValidator = FormValidateOrFn<EditorValues> | undefined
type MeteredPriceAsyncValidator =
  FormAsyncValidateOrFn<EditorValues> | undefined
export type MeteringForm = ReactFormExtendedApi<
  EditorValues,
  MeteredPriceValidator,
  MeteredPriceValidator,
  MeteredPriceAsyncValidator,
  MeteredPriceValidator,
  MeteredPriceAsyncValidator,
  MeteredPriceValidator,
  MeteredPriceAsyncValidator,
  MeteredPriceValidator,
  MeteredPriceAsyncValidator,
  MeteredPriceAsyncValidator,
  unknown
>

export function RateSummary({ values }: { values: EditorValues }) {
  const units = useDeclaredUnits()
  let summary = "Complete the required fields to preview this rate."
  try {
    const request = buildMeteredPriceRequest(values, units)
    summary = summarizeMeteredPrice(
      {
        currency: request.currency,
        metered: { meter: "", ...request.terms },
      },
      units
    )
  } catch {
    // Incomplete form state is expected while editing.
  }
  return (
    <section className="rounded-lg bg-muted/50 px-3 py-2.5" aria-live="polite">
      <p className="text-xs font-medium text-muted-foreground">Rate preview</p>
      <p className="mt-1 text-sm font-medium tabular-nums">{summary}</p>
    </section>
  )
}

export function TextField({
  id,
  label,
  value,
  onChange,
  placeholder,
  inputMode,
  labelClassName,
}: {
  id: string
  label: string
  value: string
  onChange: (value: string) => void
  placeholder?: string
  inputMode?: "numeric" | "decimal"
  labelClassName?: string
}) {
  const { id: adminId } = useAdminUI()

  const issue = useMeteredPriceIssue(id)
  return (
    <div className="grid gap-1.5">
      <Label htmlFor={adminId(id)} className={labelClassName}>
        {label}
      </Label>
      <Input
        id={adminId(id)}
        value={value}
        onChange={(event) => onChange(event.target.value)}
        placeholder={placeholder}
        inputMode={inputMode}
        autoComplete="off"
        {...fieldIssueProps(id, issue ? { fieldId: id, message: issue } : null)}
      />
      <FieldIssue fieldId={id} />
    </div>
  )
}

export function MoneyField(props: React.ComponentProps<typeof TextField>) {
  return <TextField {...props} inputMode="decimal" />
}

export function RowTextField(
  props: Omit<React.ComponentProps<typeof TextField>, "labelClassName">
) {
  return (
    <TextField
      {...props}
      labelClassName="text-xs text-muted-foreground sm:sr-only"
    />
  )
}

export function useMeteredPriceIssue(fieldId: string): string | undefined {
  const issue = React.useContext(MeteredPriceIssueContext)
  return issue?.fieldId === fieldId ? issue.message : undefined
}

export function fieldIssueProps(fieldId: string, issue: FormIssue | null) {
  const invalid = issue?.fieldId === fieldId
  return {
    "aria-invalid": invalid || undefined,
    "aria-describedby": invalid ? `${fieldId}-error` : undefined,
  }
}

export function FieldIssue({ fieldId }: { fieldId: string }) {
  const { id: adminId } = useAdminUI()

  const message = useMeteredPriceIssue(fieldId)
  if (!message) return null
  return (
    <p id={adminId(`${fieldId}-error`)} className="text-xs text-destructive">
      {message}
    </p>
  )
}

export function RemoveRowButton({
  label,
  onClick,
  disabled,
}: {
  label: string
  onClick: () => void
  disabled?: boolean
}) {
  return (
    <Button
      type="button"
      variant="ghost"
      size="icon"
      aria-label={label}
      onClick={onClick}
      disabled={disabled}
      className="self-end"
    >
      <HugeiconsIcon icon={Delete02Icon} className="size-4" />
    </Button>
  )
}
