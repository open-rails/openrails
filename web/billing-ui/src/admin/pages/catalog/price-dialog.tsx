import * as React from "react"
import { HugeiconsIcon } from "@hugeicons/react"
import { Add01Icon } from "@hugeicons/core-free-icons"
import { useForm } from "@tanstack/react-form"
import { useMutation, useQueryClient } from "@tanstack/react-query"

import { FormField } from "#orba/components/form-field"
import { FormFieldErrors } from "#orba/components/form-field-errors"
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
import { Input } from "#orba/components/ui/input"
import { Label } from "#orba/components/ui/label"
import { Switch } from "#orba/components/ui/switch"
import { useAdminServices } from "#orba/context"
import { DIALOG_FORM } from "#orba/lib/dialog-width"
import { parseBillingInterval, parseHours } from "#orba/lib/duration"
import {
  currencyScale,
  isPositiveDecimal,
  nativeAmountFromInput,
  supportedCurrencies,
} from "#orba/lib/format"
import { useAdminUI } from "#orba/ui-context"
import type { Product } from "#orck/wire"

const durationError = ({ value }: { value: string }) =>
  !value || parseHours(value)
    ? undefined
    : "Use hours, days or weeks, such as 30 days"

const billingIntervalError = ({ value }: { value: string }) =>
  !value || parseBillingInterval(value)
    ? undefined
    : "Use a fixed interval, such as 30 days, or a calendar interval, such as 1 month"

const priceFormValues = {
  amount: "",
  currency: "USD",
  accessDuration: "",
  billingInterval: "",
}

// PriceDialog adds a price to the product whose node it opens from.
export function PriceDialog({ product }: { product: Product }) {
  const { toast, toastApiError, adminMutations } = useAdminServices()
  const { id: adminId } = useAdminUI()

  const [open, setOpen] = React.useState(false)
  const queryClient = useQueryClient()
  const createPrice = useMutation(adminMutations.createPrice(queryClient))
  const form = useForm({
    defaultValues: priceFormValues,
    onSubmit: async ({ value }) => {
      const unitAmount = nativeAmountFromInput(value.amount, value.currency)
      if (unitAmount === null || !isPositiveDecimal(unitAmount)) return
      const accessHours = parseHours(value.accessDuration)
      const billing = parseBillingInterval(value.billingInterval)
      if (
        (value.accessDuration && !accessHours) ||
        (value.billingInterval && !billing)
      )
        return
      try {
        await createPrice.mutateAsync({
          product_id: product.id,
          kind: "fixed",
          currency: value.currency,
          fixed: {
            unit_amount: unitAmount,
            access_duration_hours: accessHours ?? null,
            billing_interval_hours: null,
            billing_interval_months: null,
            quantity: null,
            sell_via: [],
            ...billing,
          },
        })
        form.reset()
        toast.success("Price created")
        setOpen(false)
      } catch (err) {
        toastApiError(err, "Create price")
      }
    },
  })

  const handleOpenChange = (next: boolean) => {
    if (next) form.reset()
    setOpen(next)
  }

  return (
    <Dialog open={open} onOpenChange={handleOpenChange}>
      <DialogTrigger
        render={
          <Button variant="ghost" size="xs">
            <HugeiconsIcon icon={Add01Icon} className="size-3" />
            Add price
          </Button>
        }
      />
      <DialogContent className={DIALOG_FORM}>
        <DialogHeader>
          <DialogTitle>New price for {product.display_name}</DialogTitle>
          <DialogDescription>
            These terms cannot be changed later. To charge a different amount,
            create another price and archive this one.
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
            {/* Amount and currency are one money value, so they sit on one row
                under one label — two labelled columns pull apart whenever the
                hint wraps. */}
            <FormField
              label="Amount"
              id="pr-amount"
              hint="Enter it the way you would write it, such as 19.90."
            >
              <div className="flex gap-2">
                <form.Field
                  name="amount"
                  validators={{
                    onBlurListenTo: ["currency"],
                    onBlur: ({ value, fieldApi }) =>
                      isPositiveDecimal(
                        nativeAmountFromInput(
                          value,
                          fieldApi.form.getFieldValue("currency")
                        )
                      )
                        ? undefined
                        : "Enter an amount greater than zero",
                  }}
                >
                  {(field) => (
                    <div className="flex-1">
                      <Input
                        id={adminId("pr-amount")}
                        type="number"
                        step="any"
                        min="0"
                        value={field.state.value}
                        onBlur={field.handleBlur}
                        onChange={(event) =>
                          field.handleChange(event.target.value)
                        }
                        aria-invalid={field.state.meta.errors.length > 0}
                      />
                      <FormFieldErrors errors={field.state.meta.errors} />
                    </div>
                  )}
                </form.Field>
                <form.Field
                  name="currency"
                  validators={{
                    onChange: ({ value }) =>
                      currencyScale(value) === undefined
                        ? `Use ${supportedCurrencies.join(", ")}`
                        : undefined,
                  }}
                >
                  {(field) => (
                    <Input
                      id={adminId("pr-cur")}
                      aria-label="Currency"
                      className="w-24"
                      // Registered currency codes are normalized to uppercase.
                      value={field.state.value}
                      maxLength={Math.max(
                        ...supportedCurrencies.map((code) => code.length)
                      )}
                      autoCapitalize="characters"
                      spellCheck={false}
                      placeholder="USD"
                      onBlur={field.handleBlur}
                      onChange={(event) =>
                        field.handleChange(event.target.value.toUpperCase())
                      }
                    />
                  )}
                </form.Field>
              </div>
            </FormField>
            <form.Field
              name="accessDuration"
              validators={{ onBlur: durationError }}
            >
              {(field) => (
                <FormField
                  label="Access duration"
                  id="pr-dur"
                  hint="Such as 30 days, 1 week or 12 hours. Leave it empty for access that never expires."
                >
                  <Input
                    id={adminId("pr-dur")}
                    placeholder="Never expires"
                    value={field.state.value}
                    onBlur={field.handleBlur}
                    onChange={(event) => field.handleChange(event.target.value)}
                    aria-invalid={field.state.meta.errors.length > 0}
                  />
                  <FormFieldErrors errors={field.state.meta.errors} />
                </FormField>
              )}
            </form.Field>
            <form.Field
              name="billingInterval"
              validators={{ onBlur: billingIntervalError }}
            >
              {(field) => (
                <div className="grid gap-3 rounded-md border p-3">
                  <div className="flex items-center justify-between gap-4">
                    <Label htmlFor={adminId("pr-renew")}>
                      Recurring billing
                    </Label>
                    <Switch
                      id={adminId("pr-renew")}
                      checked={!!field.state.value}
                      onCheckedChange={(checked) =>
                        field.handleChange(checked ? "30 days" : "")
                      }
                    />
                  </div>
                  {field.state.value ? (
                    <FormField
                      label="Billing interval"
                      id="pr-billing"
                      hint="Use 30 days for a fixed interval, or 1 month to keep the original billing day (UTC)."
                    >
                      <Input
                        id={adminId("pr-billing")}
                        required
                        value={field.state.value}
                        onBlur={field.handleBlur}
                        onChange={(event) =>
                          field.handleChange(event.target.value)
                        }
                        aria-invalid={field.state.meta.errors.length > 0}
                      />
                      <FormFieldErrors errors={field.state.meta.errors} />
                    </FormField>
                  ) : (
                    <p className="text-xs text-muted-foreground">
                      One-time payment.
                    </p>
                  )}
                </div>
              )}
            </form.Field>
          </div>
          <DialogFooter>
            <Button
              type="button"
              variant="outline"
              onClick={() => handleOpenChange(false)}
            >
              Cancel
            </Button>
            <form.Subscribe
              selector={(state) =>
                [
                  state.values.amount,
                  state.values.currency,
                  state.values.accessDuration,
                  state.values.billingInterval,
                  state.isSubmitting,
                ] as const
              }
            >
              {([
                amount,
                currency,
                accessDuration,
                billingInterval,
                isSubmitting,
              ]) => (
                <Button
                  type="submit"
                  disabled={
                    isSubmitting ||
                    !isPositiveDecimal(
                      nativeAmountFromInput(amount, currency)
                    ) ||
                    durationError({ value: accessDuration }) !== undefined ||
                    billingIntervalError({ value: billingInterval }) !==
                      undefined
                  }
                >
                  {isSubmitting ? "Creating…" : "Create price"}
                </Button>
              )}
            </form.Subscribe>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}
