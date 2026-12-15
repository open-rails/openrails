import * as React from "react"
import { HugeiconsIcon } from "@hugeicons/react"
import { Add01Icon } from "@hugeicons/core-free-icons"

import { FormField } from "#orba/components/form-field"
import { Button } from "#orba/components/ui/button"
import { Label } from "#orba/components/ui/label"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "#orba/components/ui/select"
import { Switch } from "#orba/components/ui/switch"
import { useAdminUI } from "#orba/ui-context"
import type { Meter } from "#orck/wire"

import {
  FieldIssue,
  MeteredPriceIssueContext,
  MoneyField,
  RemoveRowButton,
  RowTextField,
  TextField,
  fieldIssueProps,
  type MeteringForm,
} from "./metered-price-fields"

export function PricingModelField({
  form,
  meter,
}: {
  form: MeteringForm
  meter: Meter
}) {
  const { id: adminId } = useAdminUI()
  return (
    <form.Field name="model">
      {(field) => (
        <FormField
          label="Pricing model"
          id="rate-model"
          className="sm:col-span-3"
        >
          <Select
            value={field.state.value}
            onValueChange={(value) =>
              field.handleChange(
                value as "per_unit" | "tiered" | "package" | "dynamic"
              )
            }
          >
            <SelectTrigger id={adminId("rate-model")} className="w-full">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="per_unit">Per unit</SelectItem>
              <SelectItem value="tiered">Tiered</SelectItem>
              <SelectItem value="package">Package</SelectItem>
              <SelectItem
                value="dynamic"
                disabled={meter.aggregation !== "sum"}
              >
                Dynamic (event amount)
              </SelectItem>
            </SelectContent>
          </Select>
        </FormField>
      )}
    </form.Field>
  )
}

export function PerUnitFields({
  form,
  meter,
}: {
  form: MeteringForm
  meter: Meter
}) {
  const { id: adminId } = useAdminUI()

  return (
    <>
      <form.Field name="matrixEnabled">
        {(field) => (
          <div className="flex items-center justify-between gap-4 rounded-lg bg-muted/50 px-3 py-2.5">
            <div>
              <Label htmlFor={adminId("rate-matrix")}>Use matrix rates</Label>
              <p className="text-xs text-muted-foreground">
                Price each combination of registered dimensions separately.
              </p>
            </div>
            <Switch
              id={adminId("rate-matrix")}
              checked={field.state.value}
              onCheckedChange={field.handleChange}
              disabled={Object.keys(meter.dimensions ?? {}).length === 0}
            />
          </div>
        )}
      </form.Field>
      <form.Subscribe selector={(state) => state.values.matrixEnabled}>
        {(matrixEnabled) =>
          matrixEnabled ? (
            <MatrixFields form={form} meter={meter} />
          ) : (
            <form.Field name="unitAmount">
              {(field) => (
                <MoneyField
                  id="rate-unit-amount"
                  label="Price per divisor"
                  value={field.state.value}
                  onChange={field.handleChange}
                  placeholder="0.0025"
                />
              )}
            </form.Field>
          )
        }
      </form.Subscribe>
      <div className="grid gap-4 sm:grid-cols-3">
        <form.Field name="divideBy">
          {(field) => (
            <TextField
              id="rate-divide-by"
              label="Divisor"
              value={field.state.value}
              onChange={field.handleChange}
              inputMode="numeric"
              placeholder="1"
            />
          )}
        </form.Field>
        <form.Field name="round">
          {(field) => (
            <FormField label="Rounding" id="rate-round">
              <Select
                value={field.state.value}
                onValueChange={(value) =>
                  field.handleChange(value as "half_up" | "up" | "down")
                }
              >
                <SelectTrigger id={adminId("rate-round")} className="w-full">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="half_up">Nearest</SelectItem>
                  <SelectItem value="up">Up</SelectItem>
                  <SelectItem value="down">Down</SelectItem>
                </SelectContent>
              </Select>
            </FormField>
          )}
        </form.Field>
        <form.Field name="maximumAmount">
          {(field) => (
            <MoneyField
              id="rate-maximum"
              label="Period maximum"
              value={field.state.value}
              onChange={field.handleChange}
              placeholder="No maximum"
            />
          )}
        </form.Field>
      </div>
    </>
  )
}

function MatrixFields({ form, meter }: { form: MeteringForm; meter: Meter }) {
  const { id: adminId } = useAdminUI()
  const availableDimensions = Object.keys(meter.dimensions ?? {})
  const maxDimensions = Math.min(8, availableDimensions.length)

  const formIssue = React.useContext(MeteredPriceIssueContext)
  return (
    <>
      <form.Field name="matrixDimensions" mode="array">
        {(field) => (
          <div className="grid gap-2">
            <div className="flex items-center justify-between gap-3">
              <Label>Dimensions</Label>
              <Button
                id={adminId("matrix-add-dimension")}
                type="button"
                variant="outline"
                size="sm"
                disabled={field.state.value.length >= maxDimensions}
                onClick={() => field.pushValue("")}
              >
                <HugeiconsIcon icon={Add01Icon} className="size-4" />
                Add dimension
              </Button>
            </div>
            <FieldIssue fieldId="matrix-dimension" />
            {field.state.value.map((dim, index) => (
              <div key={index} className="grid gap-2 sm:grid-cols-[1fr_auto]">
                <div className="grid gap-1.5">
                  <Select
                    value={dim || null}
                    onValueChange={(value) =>
                      form.setFieldValue(
                        `matrixDimensions[${index}]`,
                        value ?? ""
                      )
                    }
                  >
                    <SelectTrigger
                      id={adminId(`matrix-dimension-${index}`)}
                      className="w-full"
                      {...fieldIssueProps(
                        `matrix-dimension-${index}`,
                        formIssue
                      )}
                    >
                      <SelectValue placeholder="Select dimension" />
                    </SelectTrigger>
                    <SelectContent>
                      {availableDimensions.map((key) => (
                        <SelectItem key={key} value={key}>
                          {key}
                        </SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                  <FieldIssue fieldId={`matrix-dimension-${index}`} />
                </div>
                <RemoveRowButton
                  label={`Remove matrix dimension ${index + 1}`}
                  onClick={() => field.removeValue(index)}
                  disabled={field.state.value.length === 1}
                />
              </div>
            ))}
          </div>
        )}
      </form.Field>
      <form.Subscribe
        selector={(state) => state.values.matrixDimensions.length}
      >
        {(dimCount) => (
          <form.Field name="matrixCells" mode="array">
            {(field) => (
              <div className="grid gap-2">
                <div className="flex items-center justify-between gap-3">
                  <Label>Matrix cells</Label>
                  <Button
                    id={adminId("matrix-add-cell")}
                    type="button"
                    variant="outline"
                    size="sm"
                    onClick={() =>
                      field.pushValue({
                        key: "",
                        unitAmount: "",
                        maximumAmount: "",
                      })
                    }
                  >
                    <HugeiconsIcon icon={Add01Icon} className="size-4" />
                    Add cell
                  </Button>
                </div>
                <FieldIssue fieldId="matrix-add-cell" />
                {field.state.value.length > 0 && (
                  <div className="hidden gap-2 px-0.5 text-xs text-muted-foreground sm:grid sm:grid-cols-[1fr_1fr_1fr_auto]">
                    <span>{dimCount > 1 ? "Values (| separated)" : "Value"}</span>
                    <span>Unit price</span>
                    <span>Maximum</span>
                    <span className="size-8" aria-hidden="true" />
                  </div>
                )}
                {field.state.value.map((row, index) => (
                  <div
                    key={index}
                    className="grid gap-2 sm:grid-cols-[1fr_1fr_1fr_auto]"
                  >
                    <RowTextField
                      id={`matrix-cell-${index}-value`}
                      label="Value"
                      value={row.key}
                      onChange={(value) =>
                        form.setFieldValue(`matrixCells[${index}].key`, value)
                      }
                      placeholder={dimCount > 1 ? "gpt-5|us-east" : "gpt-5"}
                    />
                    <RowTextField
                      id={`matrix-cell-${index}-unit-price`}
                      label="Unit price"
                      value={row.unitAmount}
                      onChange={(value) =>
                        form.setFieldValue(
                          `matrixCells[${index}].unitAmount`,
                          value
                        )
                      }
                      inputMode="decimal"
                      placeholder="Price"
                    />
                    <RowTextField
                      id={`matrix-cell-${index}-maximum`}
                      label="Maximum"
                      value={row.maximumAmount}
                      onChange={(value) =>
                        form.setFieldValue(
                          `matrixCells[${index}].maximumAmount`,
                          value
                        )
                      }
                      inputMode="decimal"
                      placeholder="Maximum"
                    />
                    <RemoveRowButton
                      label={`Remove matrix cell ${index + 1}`}
                      onClick={() => field.removeValue(index)}
                    />
                  </div>
                ))}
              </div>
            )}
          </form.Field>
        )}
      </form.Subscribe>
    </>
  )
}

export function TieredFields({ form }: { form: MeteringForm }) {
  const { id: adminId } = useAdminUI()

  return (
    <>
      <form.Field name="tierMode">
        {(field) => (
          <div className="grid gap-2">
            <Label htmlFor={adminId("tier-mode")}>Tier pricing</Label>
            <Select
              value={field.state.value}
              onValueChange={(value) =>
                field.handleChange(value === "volume" ? "volume" : "graduated")
              }
            >
              <SelectTrigger id={adminId("tier-mode")}>
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="graduated">Graduated</SelectItem>
                <SelectItem value="volume">Volume discount</SelectItem>
              </SelectContent>
            </Select>
          </div>
        )}
      </form.Field>
      <form.Field name="tiers" mode="array">
        {(field) => (
          <div className="grid gap-2">
            <div className="flex items-center justify-between gap-3">
              <div>
                <Label>Tiers</Label>
                <p className="text-xs text-muted-foreground">
                  Leave the final limit blank for the unbounded tier.
                </p>
              </div>
              <Button
                id={adminId("tier-add")}
                type="button"
                variant="outline"
                size="sm"
                onClick={() =>
                  field.pushValue({ upTo: "", unitAmount: "", flatAmount: "" })
                }
              >
                <HugeiconsIcon icon={Add01Icon} className="size-4" />
                Add tier
              </Button>
            </div>
            <FieldIssue fieldId="tier-add" />
            {field.state.value.length > 0 && (
              <div className="hidden gap-2 px-0.5 text-xs text-muted-foreground sm:grid sm:grid-cols-[1fr_1fr_1fr_auto]">
                <span>Upper limit</span>
                <span>Unit price</span>
                <span>Flat amount</span>
                <span className="size-8" aria-hidden="true" />
              </div>
            )}
            {field.state.value.map((row, index) => (
              <div
                key={index}
                className="grid gap-2 sm:grid-cols-[1fr_1fr_1fr_auto]"
              >
                <RowTextField
                  id={`tier-${index}-limit`}
                  label="Upper limit"
                  value={row.upTo}
                  onChange={(value) =>
                    form.setFieldValue(`tiers[${index}].upTo`, value)
                  }
                  inputMode="decimal"
                  placeholder={
                    index === field.state.value.length - 1
                      ? "No limit"
                      : "Up to"
                  }
                />
                <RowTextField
                  id={`tier-${index}-unit-price`}
                  label="Unit price"
                  value={row.unitAmount}
                  onChange={(value) =>
                    form.setFieldValue(`tiers[${index}].unitAmount`, value)
                  }
                  inputMode="decimal"
                  placeholder="Unit price"
                />
                <RowTextField
                  id={`tier-${index}-flat-amount`}
                  label="Flat amount"
                  value={row.flatAmount}
                  onChange={(value) =>
                    form.setFieldValue(`tiers[${index}].flatAmount`, value)
                  }
                  inputMode="decimal"
                  placeholder="Flat amount"
                />
                <RemoveRowButton
                  label={`Remove tier ${index + 1}`}
                  onClick={() => field.removeValue(index)}
                  disabled={field.state.value.length === 1}
                />
              </div>
            ))}
          </div>
        )}
      </form.Field>
    </>
  )
}

export function PackageFields({ form }: { form: MeteringForm }) {
  return (
    <div className="grid gap-4 sm:grid-cols-3">
      <form.Field name="packageAmount">
        {(field) => (
          <MoneyField
            id="package-amount"
            label="Package price"
            value={field.state.value}
            onChange={field.handleChange}
            placeholder="10.00"
          />
        )}
      </form.Field>
      <form.Field name="packageSize">
        {(field) => (
          <TextField
            id="package-size"
            label="Units per package"
            value={field.state.value}
            onChange={field.handleChange}
            inputMode="decimal"
            placeholder="1000"
          />
        )}
      </form.Field>
      <form.Field name="freeUnits">
        {(field) => (
          <TextField
            id="package-free"
            label="Free units"
            value={field.state.value}
            onChange={field.handleChange}
            inputMode="decimal"
            placeholder="0"
          />
        )}
      </form.Field>
    </div>
  )
}

export function FilterFields({
  form,
  meter,
}: {
  form: MeteringForm
  meter: Meter
}) {
  const { id: adminId } = useAdminUI()

  const formIssue = React.useContext(MeteredPriceIssueContext)
  return (
    <section className="grid gap-3 border-t pt-5">
      <div>
        <h3 className="text-sm font-medium">Event filters</h3>
        <p className="text-xs text-muted-foreground">
          Optional. Only events with one of the listed dimension values are
          rated.
        </p>
      </div>
      <form.Field name="filters" mode="array">
        {(field) => (
          <div className="grid gap-2">
            {field.state.value.length > 0 && (
              <div className="hidden gap-2 px-0.5 text-xs text-muted-foreground sm:grid sm:grid-cols-[1fr_2fr_auto]">
                <span>Dimension</span>
                <span>Values</span>
                <span className="size-8" aria-hidden="true" />
              </div>
            )}
            {field.state.value.map((row, index) => (
              <div
                key={index}
                className="grid gap-2 sm:grid-cols-[1fr_2fr_auto]"
              >
                <div className="grid gap-1.5">
                  <Label
                    htmlFor={adminId(`filter-${index}-dimension`)}
                    className="text-xs text-muted-foreground sm:sr-only"
                  >
                    Dimension
                  </Label>
                  <Select
                    value={row.key || null}
                    onValueChange={(value) =>
                      form.setFieldValue(`filters[${index}].key`, value ?? "")
                    }
                  >
                    <SelectTrigger
                      id={adminId(`filter-${index}-dimension`)}
                      className="w-full"
                      {...fieldIssueProps(
                        `filter-${index}-dimension`,
                        formIssue
                      )}
                    >
                      <SelectValue placeholder="Dimension" />
                    </SelectTrigger>
                    <SelectContent>
                      {Object.keys(meter.dimensions ?? {}).map((key) => (
                        <SelectItem key={key} value={key}>
                          {key}
                        </SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                  <FieldIssue fieldId={`filter-${index}-dimension`} />
                </div>
                <RowTextField
                  id={`filter-${index}-values`}
                  label="Values"
                  value={row.value}
                  onChange={(value) =>
                    form.setFieldValue(`filters[${index}].value`, value)
                  }
                  placeholder="eu, us"
                />
                <RemoveRowButton
                  label={`Remove filter ${index + 1}`}
                  onClick={() => field.removeValue(index)}
                />
              </div>
            ))}
            <Button
              type="button"
              variant="outline"
              size="sm"
              className="w-fit"
              disabled={Object.keys(meter.dimensions ?? {}).length === 0}
              onClick={() => field.pushValue({ key: "", value: "" })}
            >
              <HugeiconsIcon icon={Add01Icon} className="size-4" />
              Add filter
            </Button>
          </div>
        )}
      </form.Field>
    </section>
  )
}
