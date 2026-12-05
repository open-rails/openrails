import { AdminMessage, useAdminUI } from "#orck/admin/ui-context"
import { useAdminServices } from "#orck/admin/context"
import * as React from "react"

import { useForm } from "@tanstack/react-form"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"

import { FormFieldErrors } from "#orck/admin/components/form-field-errors"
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
import { Input } from "#orck/admin/components/ui/input"
import { Label } from "#orck/admin/components/ui/label"
import { DIALOG_FORM } from "#orck/admin/lib/dialog-width"
import type { Price } from "#orck/client/generated/wire"
import {
  formatNativeAmount,
  isPositiveDecimal,
  nativeAmountFromInput,
  nativeAmountToInput,
} from "#orck/admin/lib/format"

import { priceIntervalLabel } from "#orck/admin/pages/catalog/price-format"
import {
  buildReviewText,
  defaultEffectiveDate,
  defaultMigrationMode,
  DEFAULT_NOTICE_WINDOW_DAYS,
  detectDirection,
  isEffectiveDateValid,
  minEffectiveDate,
  serverOffset,
  type MigrationMode,
} from "#orck/admin/pages/catalog/price-wizard-logic"

// A date input's value is a UTC day.
const toDateInputValue = (d: Date) => d.toISOString().slice(0, 10)
const fromDateInputValue = (value: string) => new Date(`${value}T00:00:00Z`)

type WizardPrice = Price & {
  fixed: NonNullable<Price["fixed"]>
  currency: string
}

const priceChangeFormValues = (price: WizardPrice) => ({
  amountInput: nativeAmountToInput(price.fixed.unit_amount, price.currency),
  mode: "grandfather" as MigrationMode,
  effectiveAt: "",
})

// PriceChangeWizard is the #777 console price-change wizard — the ONLY
// amount-edit affordance on a price. Three steps: new amount -> migration
// plan (direction-aware defaults, live affected-count preview, notice-window
// gate on increase+migrate) -> review in words, then confirm applies the
// catalog price update followed (if migrating) by the price migration.
//
// The notice window is measured on the server's clock, read from a preview
// at Step 2 and again at confirm: neither a device clock that is off nor a
// wizard left open can schedule a date the server's check would skip.
type PriceChangeWizardProps = {
  price: Price
  productName: string
  productKey: string | undefined
  onDone?: () => void
}

export function PriceChangeWizard(props: PriceChangeWizardProps) {
  const { price } = props
  if (!price.fixed || !price.currency) return null
  return (
    <FixedPriceChangeWizard
      {...props}
      price={{ ...price, fixed: price.fixed, currency: price.currency }}
    />
  )
}

function FixedPriceChangeWizard({
  price,
  productName,
  productKey,
  onDone,
}: Omit<PriceChangeWizardProps, "price"> & { price: WizardPrice }) {
  const { toast, toastApiError, adminMutations, adminQueries } =
    useAdminServices()

  const { id: adminId } = useAdminUI()

  const queryClient = useQueryClient()
  const [open, setOpen] = React.useState(false)
  const [step, setStep] = React.useState<1 | 2 | 3>(1)
  const previewPriceChange = useMutation(adminMutations.previewPriceChange())
  const changePrice = useMutation(adminMutations.changePrice(queryClient))
  const affectedCount = previewPriceChange.data?.matched ?? null
  const { data: configuration } = useQuery({
    ...adminQueries.merchantConfiguration(),
    enabled: open,
  })
  const noticeWindowDays =
    configuration?.reprice_notice_window_days ?? DEFAULT_NOTICE_WINDOW_DAYS

  // offset is the server's clock less the device's; now is the server's
  // clock as of the last preview or step change.
  const [offset, setOffset] = React.useState(0)
  const [now, setNow] = React.useState(() => new Date())

  // readServerClock previews the key to read the server's now.
  const readServerClock = async (key: string) => {
    const sent = Date.now()
    const preview = await previewPriceChange.mutateAsync({
      productKey: key,
      priceKey: price.key,
    })
    const next = serverOffset(preview.effective_at, sent)
    const at = new Date(Date.now() + next)
    setOffset(next)
    setNow(at)
    return at
  }

  const form = useForm({
    defaultValues: priceChangeFormValues(price),
    onSubmit: async ({ value }) => {
      if (!productKey || price.fixed.customer_amount) return
      const newAmount = nativeAmountFromInput(value.amountInput, price.currency)
      if (newAmount === null || !isPositiveDecimal(newAmount)) return

      let effectiveAt: string | undefined
      if (value.mode === "migrate") {
        let at: Date
        try {
          at = await readServerClock(productKey)
        } catch (err) {
          toastApiError(err, "Change price")
          return
        }
        const effective = fromDateInputValue(value.effectiveAt)
        const direction = detectDirection(newAmount, price.fixed.unit_amount)
        if (!isEffectiveDateValid(direction, effective, at, noticeWindowDays)) {
          toast.error(
            "Change price: the effective date is inside the notice window"
          )
          setStep(2)
          return
        }
        effectiveAt = effective.toISOString()
      }

      try {
        await changePrice.mutateAsync({
          price: {
            product_id: price.product_id,
            kind: "fixed",
            currency: price.currency,
            fixed: { ...price.fixed, unit_amount: newAmount },
            key: price.key,
            expected_revision: price.revision,
          },
          migration: effectiveAt
            ? { productKey, priceKey: price.key, effectiveAt }
            : undefined,
        })
        toast.success(
          value.mode === "migrate"
            ? "Price updated and migration scheduled"
            : "Price updated"
        )
        handleOpenChange(false)
        onDone?.()
      } catch (err) {
        toastApiError(err, "Change price")
      }
    },
  })

  const reset = () => {
    setStep(1)
    form.reset(priceChangeFormValues(price))
    previewPriceChange.reset()
  }

  const handleOpenChange = (next: boolean) => {
    if (!next) {
      reset()
    }
    setOpen(next)
  }

  const enterStep2 = () => {
    if (!productKey || price.fixed.customer_amount) return
    const amount = nativeAmountFromInput(
      form.state.values.amountInput,
      price.currency
    )
    const direction = detectDirection(
      amount ?? price.fixed.unit_amount,
      price.fixed.unit_amount
    )
    const redefault = (at: Date) =>
      form.setFieldValue(
        "effectiveAt",
        toDateInputValue(defaultEffectiveDate(direction, at, noticeWindowDays))
      )
    const at = new Date(Date.now() + offset)
    setNow(at)
    form.setFieldValue("mode", defaultMigrationMode(direction))
    redefault(at)
    setStep(2)
    previewPriceChange.reset()
    readServerClock(productKey).then(
      (at) => {
        // A default the server's clock puts inside the window moves out.
        const chosen = fromDateInputValue(form.state.values.effectiveAt)
        if (!isEffectiveDateValid(direction, chosen, at, noticeWindowDays)) {
          redefault(at)
        }
      },
      (err) => toastApiError(err, "Preview affected subscribers")
    )
  }

  // Archived (prior-version) rows are history, not the editable current
  // price. Each product/key pair has exactly one live edit target.
  // Wait for the product before allowing previews or scheduling a migration.
  if (price.archived || !productKey || price.fixed.customer_amount) {
    return (
      <Button
        variant="outline"
        size="sm"
        disabled
        title={
          price.fixed.customer_amount
            ? "This price lets customers choose an amount. Change its limits through a catalog application or the client."
            : price.archived
              ? "This is an archived version. Change the current price for this key instead."
              : "Load the product before changing its price."
        }
      >
        <AdminMessage id={"Change price"} />
      </Button>
    )
  }

  return (
    <Dialog open={open} onOpenChange={handleOpenChange}>
      <DialogTrigger
        render={
          <Button variant="outline" size="sm">
            <AdminMessage id={"Change price"} />
          </Button>
        }
      />
      <DialogContent className={DIALOG_FORM}>
        <form
          className="grid gap-4"
          onSubmit={(event) => {
            event.preventDefault()
            event.stopPropagation()
            if (step !== 3) return
            void form.handleSubmit()
          }}
        >
          <form.Subscribe
            selector={(state) => [state.values, state.isSubmitting] as const}
          >
            {([values, isSubmitting]) => {
              const newAmount =
                nativeAmountFromInput(values.amountInput, price.currency) ??
                price.fixed.unit_amount
              const direction = detectDirection(
                newAmount,
                price.fixed.unit_amount
              )
              const minDate = minEffectiveDate(direction, now, noticeWindowDays)
              const dateValid =
                values.mode !== "migrate" ||
                (!!values.effectiveAt &&
                  isEffectiveDateValid(
                    direction,
                    fromDateInputValue(values.effectiveAt),
                    now,
                    noticeWindowDays
                  ))

              return (
                <>
                  <DialogHeader>
                    <DialogTitle className="flex items-center gap-2">
                      <AdminMessage id={"Change price for "} />
                      {productName}
                    </DialogTitle>
                    <DialogDescription>
                      <AdminMessage id={"Step "} />
                      {step}
                      <AdminMessage id={" of 3:"} />{" "}
                      {step === 1
                        ? "new amount"
                        : step === 2
                          ? "migration plan"
                          : "review"}
                    </DialogDescription>
                  </DialogHeader>

                  {step === 1 && (
                    <div className="grid gap-3">
                      <div className="grid grid-cols-2 gap-3 text-sm">
                        <div>
                          <p className="text-xs text-muted-foreground uppercase">
                            <AdminMessage id={"Current amount"} />
                          </p>
                          <p className="font-medium">
                            {formatNativeAmount(
                              price.fixed.unit_amount,
                              price.currency
                            )}
                          </p>
                        </div>
                        <div>
                          <p className="text-xs text-muted-foreground uppercase">
                            <AdminMessage id={"Currency · interval"} />
                          </p>
                          <p className="font-medium">
                            {price.currency.toUpperCase()} ·{" "}
                            {priceIntervalLabel(price)}
                          </p>
                        </div>
                      </div>
                      <form.Field
                        name="amountInput"
                        validators={{
                          onBlur: ({ value }) => {
                            const amount = nativeAmountFromInput(
                              value,
                              price.currency
                            )
                            if (amount === null || !isPositiveDecimal(amount)) {
                              return "Enter an amount greater than zero."
                            }
                            return undefined
                          },
                        }}
                      >
                        {(field) => (
                          <div className="grid gap-1.5">
                            <Label htmlFor={adminId("wiz-amount")}>
                              <AdminMessage id={"New amount (major units)"} />
                            </Label>
                            <Input
                              id={adminId("wiz-amount")}
                              type="number"
                              step="any"
                              min="0"
                              value={field.state.value}
                              onBlur={field.handleBlur}
                              onChange={(event) =>
                                field.handleChange(event.target.value)
                              }
                              autoFocus
                            />
                            <FormFieldErrors errors={field.state.meta.errors} />
                          </div>
                        )}
                      </form.Field>
                      {direction !== "unchanged" && (
                        <p className="text-sm text-muted-foreground">
                          <AdminMessage id={"This is a price"} />{" "}
                          <span className="font-medium text-foreground">
                            {direction === "increase" ? "increase" : "decrease"}
                          </span>
                          <AdminMessage
                            id={
                              ". Currency and interval stay locked to the current price."
                            }
                          />
                        </p>
                      )}
                    </div>
                  )}

                  {step === 2 && (
                    <div className="grid gap-3">
                      <p className="text-sm">
                        {affectedCount === null && previewPriceChange.isPending
                          ? "Checking affected subscribers…"
                          : `${(affectedCount ?? 0).toLocaleString()} active subscription${affectedCount === 1 ? "" : "s"} on prior versions of ${price.key}.`}
                      </p>
                      <form.Field name="mode">
                        {(field) => (
                          <div className="grid gap-2">
                            <label className="flex items-start gap-2 rounded-md border p-3 text-sm">
                              <input
                                type="radio"
                                name={field.name}
                                className="mt-1"
                                checked={field.state.value === "grandfather"}
                                onChange={() =>
                                  field.handleChange("grandfather")
                                }
                              />
                              <span>
                                <span className="font-medium">
                                  <AdminMessage id={"Grandfather."} />
                                </span>{" "}
                                <AdminMessage
                                  id={
                                    "Existing subscribers keep the current price."
                                  }
                                />
                                {direction === "increase" && (
                                  <Badge variant="secondary" className="ml-2">
                                    <AdminMessage id={"default"} />
                                  </Badge>
                                )}
                              </span>
                            </label>
                            <label className="flex items-start gap-2 rounded-md border p-3 text-sm">
                              <input
                                type="radio"
                                name={field.name}
                                className="mt-1"
                                checked={field.state.value === "migrate"}
                                onChange={() => field.handleChange("migrate")}
                              />
                              <span>
                                <span className="font-medium">
                                  <AdminMessage id={"Migrate."} />
                                </span>{" "}
                                <AdminMessage
                                  id={
                                    "Move everyone to the new price at their first renewal on or after a date you choose."
                                  }
                                />
                                {direction === "decrease" && (
                                  <Badge variant="secondary" className="ml-2">
                                    <AdminMessage id={"default"} />
                                  </Badge>
                                )}
                              </span>
                            </label>
                          </div>
                        )}
                      </form.Field>
                      {values.mode === "migrate" && (
                        <form.Field name="effectiveAt">
                          {(field) => (
                            <div className="grid gap-1.5">
                              <Label htmlFor={adminId("wiz-effective")}>
                                <AdminMessage id={"Effective date"} />
                              </Label>
                              <Input
                                id={adminId("wiz-effective")}
                                type="date"
                                value={field.state.value}
                                min={
                                  minDate
                                    ? toDateInputValue(minDate)
                                    : undefined
                                }
                                onBlur={field.handleBlur}
                                onChange={(event) =>
                                  field.handleChange(event.target.value)
                                }
                              />
                              {direction === "increase" ? (
                                <p className="text-xs text-muted-foreground">
                                  <AdminMessage id={"Must be at least "} />
                                  {noticeWindowDays}
                                  <AdminMessage
                                    id={
                                      " days away. Card networks require that much notice before a price goes up. You can change the number in Settings."
                                    }
                                  />
                                </p>
                              ) : (
                                <p className="text-xs text-muted-foreground">
                                  <AdminMessage
                                    id={
                                      "A price going down needs no notice, so today is fine."
                                    }
                                  />
                                </p>
                              )}
                              {!dateValid && (
                                <p
                                  className="text-xs text-destructive"
                                  role="alert"
                                >
                                  <AdminMessage id={"Pick a later date."} />
                                </p>
                              )}
                              <p className="text-xs text-muted-foreground">
                                <AdminMessage
                                  id={
                                    "A reprice_scheduled notice is queued for every affected subscriber as soon as you confirm."
                                  }
                                />
                              </p>
                            </div>
                          )}
                        </form.Field>
                      )}
                    </div>
                  )}

                  {step === 3 && (
                    <div className="grid gap-3">
                      <p className="rounded-md border bg-muted/40 p-3 text-sm">
                        {buildReviewText({
                          newAmount,
                          currentAmount: price.fixed.unit_amount,
                          currency: price.currency,
                          affectedCount: affectedCount ?? 0,
                          plan: {
                            mode: values.mode,
                            effectiveAt:
                              values.mode === "migrate"
                                ? fromDateInputValue(
                                    values.effectiveAt
                                  ).toISOString()
                                : "",
                          },
                          now,
                        })}
                      </p>
                    </div>
                  )}

                  <DialogFooter>
                    {step > 1 && (
                      <Button
                        type="button"
                        variant="outline"
                        disabled={isSubmitting}
                        onClick={() => setStep((value) => (value - 1) as 1 | 2)}
                      >
                        <AdminMessage id={"Back"} />
                      </Button>
                    )}
                    {step === 1 && (
                      <Button
                        type="button"
                        disabled={
                          !values.amountInput ||
                          direction === "unchanged" ||
                          !isPositiveDecimal(newAmount)
                        }
                        onClick={enterStep2}
                      >
                        <AdminMessage id={"Next"} />
                      </Button>
                    )}
                    {step === 2 && (
                      <Button
                        type="button"
                        disabled={!dateValid || previewPriceChange.isPending}
                        onClick={() => setStep(3)}
                      >
                        <AdminMessage id={"Next"} />
                      </Button>
                    )}
                    {step === 3 && (
                      <Button type="submit" disabled={isSubmitting}>
                        {isSubmitting ? "Working…" : "Confirm"}
                      </Button>
                    )}
                  </DialogFooter>
                </>
              )
            }}
          </form.Subscribe>
        </form>
      </DialogContent>
    </Dialog>
  )
}
