import * as React from "react"
import { HugeiconsIcon } from "@hugeicons/react"
import { Edit02Icon, Money03Icon } from "@hugeicons/core-free-icons"
import { useForm } from "@tanstack/react-form"
import { useMutation, useQueryClient } from "@tanstack/react-query"

import { FormField } from "#orba/components/form-field"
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
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "#orba/components/ui/select"
import { useAdminServices } from "#orba/context"
import { useConfirm } from "#orba/lib/confirm"
import { DIALOG_WIDE } from "#orba/lib/dialog-width"
import { useDeclaredUnits } from "#orba/pages/dashboard/units"
import { Link } from "#orba/router"
import { useAdminUI } from "#orba/ui-context"
import type { Meter, Price, Product } from "#orck/wire"

import {
  FieldIssue,
  MeteredPriceIssueContext,
  RateSummary,
  fieldIssueProps,
  type FormIssue,
} from "./metered-price-fields"
import {
  FilterFields,
  PackageFields,
  PerUnitFields,
  PricingModelField,
  TieredFields,
} from "./metered-price-sections"
import {
  buildMeteredPriceRequest,
  MeteredPriceFormError,
  meteredPriceFormValues,
  type MeteredPriceDraft,
} from "./metering-model"

export function MeteredPriceEditor({
  meter,
  price,
  writesAllowed = false,
  products,
  productsPending = false,
  productsError = false,
  productsForbidden = false,
}: {
  meter: Meter
  price?: Price
  writesAllowed?: boolean
  products: Product[]
  productsPending?: boolean
  productsError?: boolean
  productsForbidden?: boolean
}) {
  const { toast, toastApiError, adminMutations } = useAdminServices()
  const { id: adminId } = useAdminUI()

  const [open, setOpen] = React.useState(false)
  const [submitError, setSubmitError] = React.useState<FormIssue | null>(null)
  const confirm = useConfirm()
  const queryClient = useQueryClient()
  const saveDefault = useMutation(adminMutations.createPrice(queryClient))
  // The meter's default lives on a product outside any tier group; a plan's
  // metered price is set on the plan.
  const activeProducts = products.filter(
    (product) =>
      !product.archived &&
      !product.tier_group &&
      (!price || price.product_id === product.id)
  )
  const existing = price
  const units = useDeclaredUnits()
  const savePending = saveDefault.isPending
  const form = useForm({
    defaultValues: meteredPriceFormValues(existing, units),
    onSubmit: async ({ value }) => {
      setSubmitError(null)
      try {
        const meteredPrice = buildMeteredPriceRequest(value, units)
        if (
          existing &&
          !(await confirm({
            title: "Replace the metered price?",
            description:
              "Amounts already charged do not change. New events use the new rate; admitted work keeps its pinned rate.",
            confirmLabel: "Replace price",
            cancelLabel: "Keep current price",
          }))
        )
          return
        await persist(meteredPrice)
      } catch (error) {
        if (error instanceof MeteredPriceFormError) {
          setSubmitError({
            fieldId: error.fieldId,
            message: error.message,
          })
          requestAnimationFrame(() => {
            document.getElementById(adminId(error.fieldId))?.focus()
          })
          return
        }
        toastApiError(error, "Save metered price")
      }
    },
  })

  const persist = async (draft: MeteredPriceDraft) => {
    try {
      await saveDefault.mutateAsync({
        kind: "metered",
        product_id: draft.product_id,
        key: existing?.key ?? meter.key,
        expected_revision: existing?.revision,
        currency: draft.currency,
        metered: { meter: meter.key, ...draft.terms },
      })
      toast.success(existing ? "Metered price revised" : "Metered price added")
      setOpen(false)
    } catch (error) {
      toastApiError(error, "Save metered price")
    }
  }

  if (!writesAllowed || !meter.billing_supported) {
    return null
  }

  return (
    <MeteredPriceIssueContext.Provider value={submitError}>
      <Dialog
        open={open}
        onOpenChange={(next) => {
          setOpen(next)
          setSubmitError(null)
          if (!next) form.reset()
        }}
      >
        <DialogTrigger
          render={
            <Button variant={existing ? "outline" : "default"} size="sm">
              <HugeiconsIcon
                icon={existing ? Edit02Icon : Money03Icon}
                className="size-4"
              />
              {existing ? "Edit metered price" : "Add metered price"}
            </Button>
          }
        />
        <DialogContent
          className={`${DIALOG_WIDE} max-h-[calc(100dvh-2rem)] overflow-y-auto`}
        >
          <form
            className="grid gap-6"
            onChange={() => setSubmitError(null)}
            onSubmit={(event) => {
              event.preventDefault()
              event.stopPropagation()
              void form.handleSubmit()
            }}
          >
            <DialogHeader>
              <DialogTitle>
                {existing ? "Edit metered price" : "Add metered price"}
              </DialogTitle>
              <DialogDescription>
                Set the price that charges every customer's usage as it is
                recorded. Money is entered in major currency units.
              </DialogDescription>
            </DialogHeader>

            <section className="grid gap-4">
              <h3 className="text-sm font-medium">Product and model</h3>
              {productsPending ? (
                <div className="rounded-lg bg-muted/50 p-3 text-sm text-muted-foreground">
                  Loading products…
                </div>
              ) : productsError ? (
                <div
                  role="alert"
                  className="rounded-lg bg-muted/50 p-3 text-sm text-destructive"
                >
                  {productsForbidden
                    ? "Your role cannot read products for this merchant."
                    : "Products could not be loaded. Close this form and try again."}
                </div>
              ) : activeProducts.length === 0 ? (
                <div className="rounded-lg bg-muted/50 p-3 text-sm">
                  <p>No active products are available.</p>
                  <Link
                    className="text-primary underline underline-offset-3"
                    to="/catalog"
                  >
                    Create or activate a product first
                  </Link>
                </div>
              ) : (
                <div className="grid gap-4 sm:grid-cols-3">
                  <form.Field name="productId">
                    {(field) => (
                      <FormField
                        label="Product"
                        id="rate-product"
                        className="sm:col-span-2"
                      >
                        <Select
                          value={field.state.value || null}
                          onValueChange={(value) =>
                            field.handleChange(value ?? "")
                          }
                        >
                          <SelectTrigger
                            id={adminId("rate-product")}
                            className="w-full"
                            {...fieldIssueProps("rate-product", submitError)}
                          >
                            <SelectValue placeholder="Select product" />
                          </SelectTrigger>
                          <SelectContent>
                            {activeProducts.map((product) => (
                              <SelectItem key={product.id} value={product.id}>
                                {product.display_name}
                              </SelectItem>
                            ))}
                          </SelectContent>
                        </Select>
                        <FieldIssue fieldId="rate-product" />
                      </FormField>
                    )}
                  </form.Field>
                  <form.Field name="currency">
                    {(field) => (
                      <FormField label="Currency" id="rate-currency">
                        <Input
                          id={adminId("rate-currency")}
                          value={field.state.value}
                          onChange={(event) =>
                            field.handleChange(event.target.value.toUpperCase())
                          }
                          maxLength={12}
                          placeholder="USD"
                          className="uppercase"
                          autoComplete="off"
                          {...fieldIssueProps("rate-currency", submitError)}
                        />
                        <p className="text-xs text-muted-foreground">
                          A dynamic price may leave it blank to charge each
                          event in its own currency. Enter amounts in major
                          units.
                        </p>
                        <FieldIssue fieldId="rate-currency" />
                      </FormField>
                    )}
                  </form.Field>
                  <PricingModelField form={form} meter={meter} />
                </div>
              )}
            </section>

            <form.Subscribe selector={(state) => state.values.model}>
              {(model) => (
                <section className="grid gap-4 border-t pt-5">
                  <h3 className="text-sm font-medium">Rate</h3>
                  {model === "per_unit" && (
                    <PerUnitFields form={form} meter={meter} />
                  )}
                  {model === "tiered" && <TieredFields form={form} />}
                  {model === "package" && <PackageFields form={form} />}
                  {model === "dynamic" && (
                    <p className="text-sm text-muted-foreground">
                      Charge each event’s stated amount when it reports positive
                      units. Missing amounts or zero units charge nothing.
                    </p>
                  )}
                </section>
              )}
            </form.Subscribe>

            <FilterFields form={form} meter={meter} />

            <form.Subscribe selector={(state) => state.values}>
              {(values) => <RateSummary values={values} />}
            </form.Subscribe>

            {submitError && (
              <p role="alert" className="text-sm text-destructive">
                {submitError.message}
              </p>
            )}
            <DialogFooter>
              <Button
                type="button"
                variant="outline"
                onClick={() => setOpen(false)}
              >
                Cancel
              </Button>
              <Button
                type="submit"
                disabled={
                  savePending ||
                  productsPending ||
                  productsError ||
                  activeProducts.length === 0
                }
              >
                {savePending
                  ? "Saving…"
                  : existing
                    ? "Review replacement"
                    : "Save metered price"}
              </Button>
            </DialogFooter>
          </form>
        </DialogContent>
      </Dialog>
    </MeteredPriceIssueContext.Provider>
  )
}
