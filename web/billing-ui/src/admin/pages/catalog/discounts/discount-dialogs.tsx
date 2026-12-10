import * as React from "react"
import { useMutation, useQueryClient } from "@tanstack/react-query"

import { FormField } from "#orba/components/form-field"
import { StatusBadge } from "#orba/components/status-badge"
import { Dialog } from "#orba/components/ui/dialog"
import { Input } from "#orba/components/ui/input"
import { useAdminServices } from "#orba/context"
import { errorText } from "#orba/lib/error-text"
import {
  isPositiveDecimal,
  nativeAmountFromInput,
  supportedCurrencies,
} from "#orba/lib/format"
import { useAdminUI } from "#orba/ui-context"
import type {
  CreateDiscountParams,
  Discount,
  UpdateDiscountParams,
} from "#orck/wire"

import {
  formatDiscountTerms,
  formatDuration,
  fromDatetimeLocal,
  parseOptionalPositiveInt,
  parsePercentToBps,
  parseRedemptionCaps,
  toDatetimeLocal,
  validateUpdatedCapsAndExpiry,
} from "./model"
import {
  DiscountDialogForm,
  EditExpiryField,
  GuardedDialog,
  RedemptionCapFields,
  SELECT_CLASS,
} from "./shared"

export function CreateDiscountDialog({
  open,
  onOpenChange,
}: {
  open: boolean
  onOpenChange: (open: boolean) => void
}) {
  const { adminMutations, toast } = useAdminServices()
  const { id: adminId } = useAdminUI()
  const queryClient = useQueryClient()
  const mutation = useMutation(adminMutations.createDiscount(queryClient))

  const [name, setName] = React.useState("")
  const [kind, setKind] = React.useState<"percent" | "fixed" | "free_shipping">(
    "percent"
  )
  const [percent, setPercent] = React.useState("20")
  const [amount, setAmount] = React.useState("")
  const [currency, setCurrency] = React.useState("USD")
  const [duration, setDuration] = React.useState<
    "once" | "repeating" | "forever"
  >("once")
  const [durationCycles, setDurationCycles] = React.useState("3")
  const [minSubtotal, setMinSubtotal] = React.useState("")
  const [minSubtotalCurrency, setMinSubtotalCurrency] = React.useState("USD")
  const [firstTimeOnly, setFirstTimeOnly] = React.useState(false)
  const [maxRedemptions, setMaxRedemptions] = React.useState("")
  const [maxPerCustomer, setMaxPerCustomer] = React.useState("")
  const [redeemBy, setRedeemBy] = React.useState("")
  const [error, setError] = React.useState<string | null>(null)

  const submittingRef = React.useRef(false)
  const idempotencyRef = React.useRef<{ payload: string; key: string } | null>(
    null
  )

  const reset = () => {
    setName("")
    setKind("percent")
    setPercent("20")
    setAmount("")
    setCurrency("USD")
    setDuration("once")
    setDurationCycles("3")
    setMinSubtotal("")
    setMinSubtotalCurrency("USD")
    setFirstTimeOnly(false)
    setMaxRedemptions("")
    setMaxPerCustomer("")
    setRedeemBy("")
    setError(null)
    idempotencyRef.current = null
  }

  const close = () => {
    reset()
    onOpenChange(false)
  }

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault()
    if (submittingRef.current || mutation.isPending) return
    setError(null)

    const trimmedName = name.trim()
    if (!trimmedName) {
      setError("Enter a discount name.")
      return
    }

    const effectiveDuration = kind === "free_shipping" ? "once" : duration
    const body: CreateDiscountParams = {
      name: trimmedName,
      kind,
      duration: effectiveDuration,
      ...(firstTimeOnly ? { first_time_only: true } : {}),
    }

    if (kind === "percent") {
      const bps = parsePercentToBps(percent)
      if (bps === null) {
        setError("Enter a percentage between 0.01 and 100 (up to 2 decimals).")
        return
      }
      body.percent_bps = bps
    } else if (kind === "fixed") {
      const parsedAmount = nativeAmountFromInput(amount, currency)
      if (!parsedAmount || !isPositiveDecimal(parsedAmount)) {
        setError(`Enter a positive ${currency} amount.`)
        return
      }
      body.amount = parsedAmount
      body.currency = currency
    }

    if (effectiveDuration === "repeating") {
      const cycles = parseOptionalPositiveInt(durationCycles)
      if (!cycles.ok || !cycles.value) {
        setError("Enter a positive whole number of cycles.")
        return
      }
      body.duration_cycles = cycles.value
    }

    if (minSubtotal.trim()) {
      const minCur = kind === "fixed" ? currency : minSubtotalCurrency
      const parsedMin = nativeAmountFromInput(minSubtotal, minCur)
      if (!parsedMin || !isPositiveDecimal(parsedMin)) {
        setError(`Enter a positive minimum subtotal in ${minCur}.`)
        return
      }
      body.min_subtotal = parsedMin
      body.min_subtotal_currency = minCur
    }

    const caps = parseRedemptionCaps(maxRedemptions, maxPerCustomer)
    if (!caps.ok) {
      setError(caps.error)
      return
    }
    if (caps.maxRedemptions !== undefined)
      body.max_redemptions = caps.maxRedemptions
    if (caps.maxPerCustomer !== undefined)
      body.max_redemptions_per_customer = caps.maxPerCustomer

    if (redeemBy.trim()) {
      const iso = fromDatetimeLocal(redeemBy)
      if (!iso) {
        setError("Enter a valid redeem-by date and time.")
        return
      }
      body.redeem_by = iso
    }

    const serialized = JSON.stringify(body)
    if (
      !idempotencyRef.current ||
      idempotencyRef.current.payload !== serialized
    ) {
      idempotencyRef.current = {
        payload: serialized,
        key: crypto.randomUUID(),
      }
    }

    submittingRef.current = true
    try {
      await mutation.mutateAsync({
        body,
        idempotencyKey: idempotencyRef.current.key,
      })
      toast.success("Discount created")
      close()
    } catch (err) {
      setError(errorText(err).text)
    } finally {
      submittingRef.current = false
    }
  }

  return (
    <Dialog
      open={open}
      onOpenChange={(next) => {
        if (!next && !mutation.isPending) close()
      }}
    >
      <DiscountDialogForm
        title="Create discount"
        description="Financial terms (kind, amount/percent, and duration) are immutable once created."
        submitLabel="Create discount"
        pending={mutation.isPending}
        error={error}
        onCancel={close}
        onSubmit={handleSubmit}
      >
        <FormField id="create-discount-name" label="Name">
          <Input
            id={adminId("create-discount-name")}
            value={name}
            onChange={(e) => setName(e.target.value)}
            placeholder="Launch 20% off"
            required
          />
        </FormField>

        <div className="grid gap-3 sm:grid-cols-2">
          <FormField id="create-discount-kind" label="Kind">
            <select
              id={adminId("create-discount-kind")}
              className={SELECT_CLASS}
              value={kind}
              onChange={(e) => {
                const nextKind = e.target.value as
                  "percent" | "fixed" | "free_shipping"
                setKind(nextKind)
                if (nextKind === "free_shipping") {
                  setDuration("once")
                }
              }}
            >
              <option value="percent">Percentage</option>
              <option value="fixed">Fixed amount</option>
              <option value="free_shipping">Free shipping</option>
            </select>
          </FormField>

          {kind === "percent" ? (
            <FormField id="create-discount-percent" label="Percent off (%)">
              <Input
                id={adminId("create-discount-percent")}
                inputMode="decimal"
                value={percent}
                onChange={(e) => setPercent(e.target.value)}
                placeholder="20"
                required
              />
            </FormField>
          ) : kind === "fixed" ? (
            <div className="grid grid-cols-[1fr_6rem] gap-2">
              <FormField id="create-discount-amount" label="Amount">
                <Input
                  id={adminId("create-discount-amount")}
                  inputMode="decimal"
                  value={amount}
                  onChange={(e) => setAmount(e.target.value)}
                  placeholder="10.00"
                  required
                />
              </FormField>
              <FormField id="create-discount-currency" label="Currency">
                <select
                  id={adminId("create-discount-currency")}
                  className={SELECT_CLASS}
                  value={currency}
                  onChange={(e) => setCurrency(e.target.value)}
                >
                  {supportedCurrencies.map((c) => (
                    <option key={c} value={c}>
                      {c}
                    </option>
                  ))}
                </select>
              </FormField>
            </div>
          ) : (
            <div className="flex items-end pb-1.5 text-xs text-muted-foreground">
              Waives shipping charges on eligible shippable checkouts.
            </div>
          )}
        </div>

        <div className="grid gap-3 sm:grid-cols-2">
          <FormField id="create-discount-duration" label="Duration">
            <select
              id={adminId("create-discount-duration")}
              className={SELECT_CLASS}
              value={kind === "free_shipping" ? "once" : duration}
              disabled={kind === "free_shipping"}
              onChange={(e) =>
                setDuration(e.target.value as "once" | "repeating" | "forever")
              }
            >
              <option value="once">Once</option>
              {kind !== "free_shipping" && (
                <>
                  <option value="repeating">Repeating</option>
                  <option value="forever">Forever</option>
                </>
              )}
            </select>
          </FormField>
          {duration === "repeating" && (
            <FormField id="create-discount-cycles" label="Cycles">
              <Input
                id={adminId("create-discount-cycles")}
                type="number"
                min={1}
                step={1}
                value={durationCycles}
                onChange={(e) => setDurationCycles(e.target.value)}
                required
              />
            </FormField>
          )}
        </div>

        <RedemptionCapFields
          maxId="create-discount-max"
          maxPerCustomerId="create-discount-max-per-customer"
          maxLabel="Max redemptions (optional)"
          maxPerCustomerLabel="Max per customer (optional)"
          maxRedemptions={maxRedemptions}
          maxPerCustomer={maxPerCustomer}
          onMaxRedemptionsChange={setMaxRedemptions}
          onMaxPerCustomerChange={setMaxPerCustomer}
        />

        <div className="grid gap-3 sm:grid-cols-2">
          <div className="grid grid-cols-[1fr_6rem] gap-2">
            <FormField
              id="create-discount-min-subtotal"
              label="Min subtotal (optional)"
            >
              <Input
                id={adminId("create-discount-min-subtotal")}
                inputMode="decimal"
                value={minSubtotal}
                onChange={(e) => setMinSubtotal(e.target.value)}
                placeholder="0.00"
              />
            </FormField>
            <FormField id="create-discount-min-currency" label="Currency">
              <select
                id={adminId("create-discount-min-currency")}
                className={SELECT_CLASS}
                value={kind === "fixed" ? currency : minSubtotalCurrency}
                disabled={kind === "fixed"}
                onChange={(e) => setMinSubtotalCurrency(e.target.value)}
              >
                {supportedCurrencies.map((c) => (
                  <option key={c} value={c}>
                    {c}
                  </option>
                ))}
              </select>
            </FormField>
          </div>
          <FormField
            id="create-discount-redeem-by"
            label="Redeem by (optional)"
          >
            <Input
              id={adminId("create-discount-redeem-by")}
              type="datetime-local"
              value={redeemBy}
              onChange={(e) => setRedeemBy(e.target.value)}
            />
          </FormField>
        </div>

        <label className="flex items-center gap-2 text-sm">
          <input
            type="checkbox"
            checked={firstTimeOnly}
            onChange={(e) => setFirstTimeOnly(e.target.checked)}
          />
          First-time customers only
        </label>
      </DiscountDialogForm>
    </Dialog>
  )
}

export function EditDiscountDialog({
  discount,
  onClose,
}: {
  discount: Discount | null
  onClose: () => void
}) {
  return (
    <GuardedDialog open={discount !== null} onClose={onClose}>
      {(setBusy) =>
        discount && (
          <EditDiscountDialogContent
            key={`${discount.id}:${discount.updated_at}`}
            discount={discount}
            setBusy={setBusy}
            onClose={onClose}
          />
        )
      }
    </GuardedDialog>
  )
}

function EditDiscountDialogContent({
  discount,
  setBusy,
  onClose,
}: {
  discount: Discount
  setBusy: (busy: boolean) => void
  onClose: () => void
}) {
  const { adminMutations, toast } = useAdminServices()
  const { id: adminId } = useAdminUI()
  const queryClient = useQueryClient()
  const mutation = useMutation(adminMutations.updateDiscount(queryClient))
  const submittingRef = React.useRef(false)

  const initialMax =
    discount.max_redemptions !== null ? String(discount.max_redemptions) : ""
  const initialMaxPerCustomer =
    discount.max_redemptions_per_customer !== null
      ? String(discount.max_redemptions_per_customer)
      : ""
  const initialRedeemBy = React.useMemo(
    () => toDatetimeLocal(discount.redeem_by),
    [discount.redeem_by]
  )

  const [name, setName] = React.useState(discount.name)
  const [status, setStatus] = React.useState<"active" | "archived">(
    discount.status
  )
  const [maxRedemptions, setMaxRedemptions] = React.useState(initialMax)
  const [maxPerCustomer, setMaxPerCustomer] = React.useState(
    initialMaxPerCustomer
  )
  const [redeemBy, setRedeemBy] = React.useState(initialRedeemBy)
  const [error, setError] = React.useState<string | null>(null)

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault()
    if (submittingRef.current || mutation.isPending) return
    setError(null)

    const trimmedName = name.trim()
    if (!trimmedName) {
      setError("Enter a discount name.")
      return
    }

    const updated = validateUpdatedCapsAndExpiry({
      maxRedemptions,
      initialMax,
      maxPerCustomer,
      initialMaxPerCustomer,
      expiry: redeemBy,
      initialExpiry: initialRedeemBy,
      expiryLabel: "redeem-by",
    })
    if (!updated.ok) {
      setError(updated.error)
      return
    }

    const body: UpdateDiscountParams = {
      ...(trimmedName !== discount.name ? { name: trimmedName } : {}),
      ...(discount.status === "active" && status !== discount.status
        ? { status }
        : {}),
      ...(updated.maxRedemptions !== undefined
        ? { max_redemptions: updated.maxRedemptions }
        : {}),
      ...(updated.maxPerCustomer !== undefined
        ? { max_redemptions_per_customer: updated.maxPerCustomer }
        : {}),
      ...(updated.expiryIso ? { redeem_by: updated.expiryIso } : {}),
    }

    if (Object.keys(body).length === 0) {
      onClose()
      return
    }

    submittingRef.current = true
    setBusy(true)
    try {
      await mutation.mutateAsync({ id: discount.id, body })
      toast.success("Discount updated")
      onClose()
    } catch (err) {
      setError(errorText(err).text)
    } finally {
      submittingRef.current = false
      setBusy(false)
    }
  }

  return (
    <DiscountDialogForm
      title="Edit discount"
      description={`${formatDiscountTerms(discount)} · ${formatDuration(discount)}. Financial terms are immutable.`}
      submitLabel="Save changes"
      pending={mutation.isPending}
      error={error}
      onCancel={onClose}
      onSubmit={handleSubmit}
    >
      <FormField id="edit-discount-name" label="Name">
        <Input
          id={adminId("edit-discount-name")}
          value={name}
          onChange={(e) => setName(e.target.value)}
          required
        />
      </FormField>
      <FormField id="edit-discount-status" label="Status">
        {discount.status === "archived" ? (
          <div className="flex items-center gap-2 text-sm">
            <StatusBadge status="archived" />
            <span className="text-xs text-muted-foreground">
              Archived discounts cannot be reactivated.
            </span>
          </div>
        ) : (
          <select
            id={adminId("edit-discount-status")}
            className={SELECT_CLASS}
            value={status}
            onChange={(e) => setStatus(e.target.value as "active" | "archived")}
          >
            <option value="active">Active</option>
            <option value="archived">Archived</option>
          </select>
        )}
      </FormField>
      <RedemptionCapFields
        maxId="edit-discount-max"
        maxPerCustomerId="edit-discount-max-customer"
        maxLabel="Max redemptions"
        maxPerCustomerLabel="Max per customer"
        maxRedemptions={maxRedemptions}
        maxPerCustomer={maxPerCustomer}
        onMaxRedemptionsChange={setMaxRedemptions}
        onMaxPerCustomerChange={setMaxPerCustomer}
      />
      <EditExpiryField
        id="edit-discount-redeem-by"
        label="Redeem by"
        value={redeemBy}
        onChange={setRedeemBy}
        showNoClearHint={Boolean(
          initialMax || initialMaxPerCustomer || initialRedeemBy
        )}
      />
    </DiscountDialogForm>
  )
}
