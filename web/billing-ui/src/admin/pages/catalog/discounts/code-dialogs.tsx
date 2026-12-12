import * as React from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"

import { FormField } from "#orba/components/form-field"
import { Input } from "#orba/components/ui/input"
import { useAdminServices } from "#orba/context"
import { errorText } from "#orba/lib/error-text"
import { useAdminUI } from "#orba/ui-context"
import type {
  CreateDiscountCodeParams,
  Discount,
  DiscountCode,
  UpdateDiscountCodeParams,
} from "#orck/wire"

import {
  formatDiscountTerms,
  fromDatetimeLocal,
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

export function CreateDiscountCodeDialog({
  open,
  onOpenChange,
  discounts,
  defaultDiscountId,
}: {
  open: boolean
  onOpenChange: (open: boolean) => void
  discounts: Discount[]
  defaultDiscountId: string
}) {
  const fallbackActive = React.useMemo(
    () => discounts.filter((d) => d.status === "active"),
    [discounts]
  )
  const initialDiscountId = defaultDiscountId || fallbackActive[0]?.id || ""
  const close = () => onOpenChange(false)
  return (
    <GuardedDialog open={open} onClose={close}>
      {(setBusy) => (
        <CreateDiscountCodeDialogContent
          key={initialDiscountId || "new-code"}
          fallbackActiveDiscounts={fallbackActive}
          initialDiscountId={initialDiscountId}
          setBusy={setBusy}
          onClose={close}
        />
      )}
    </GuardedDialog>
  )
}

function CreateDiscountCodeDialogContent({
  fallbackActiveDiscounts,
  initialDiscountId,
  setBusy,
  onClose,
}: {
  fallbackActiveDiscounts: Discount[]
  initialDiscountId: string
  setBusy: (busy: boolean) => void
  onClose: () => void
}) {
  const { adminQueries, adminMutations, toast } = useAdminServices()
  const { id: adminId } = useAdminUI()
  const queryClient = useQueryClient()
  const mutation = useMutation(adminMutations.createDiscountCode(queryClient))
  const submittingRef = React.useRef(false)

  // Fetch active discounts independently of the main table's status filter.
  const activeDiscountsQuery = useQuery(
    adminQueries.discounts({ status: "active" }, 100)
  )
  const activeDiscounts = React.useMemo(() => {
    const fetched = activeDiscountsQuery.data?.data
    return fetched !== undefined ? fetched : fallbackActiveDiscounts
  }, [activeDiscountsQuery.data?.data, fallbackActiveDiscounts])

  const [discountId, setDiscountId] = React.useState(initialDiscountId)
  const [manualEntry, setManualEntry] = React.useState(false)
  const effectiveDiscountId = discountId || activeDiscounts[0]?.id || ""
  const [code, setCode] = React.useState("")
  const [customerId, setCustomerId] = React.useState("")
  const [maxRedemptions, setMaxRedemptions] = React.useState("")
  const [maxPerCustomer, setMaxPerCustomer] = React.useState("")
  const [expiresAt, setExpiresAt] = React.useState("")
  const [error, setError] = React.useState<string | null>(null)

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault()
    if (submittingRef.current || mutation.isPending) return
    setError(null)

    if (!effectiveDiscountId.trim()) {
      setError("Select or enter an active discount.")
      return
    }
    const trimmedCode = code.trim()
    if (!trimmedCode) {
      setError("Enter a promo code.")
      return
    }

    const caps = parseRedemptionCaps(maxRedemptions, maxPerCustomer)
    if (!caps.ok) {
      setError(caps.error)
      return
    }

    const body: CreateDiscountCodeParams = {
      discount_id: effectiveDiscountId.trim(),
      code: trimmedCode,
      ...(customerId.trim() ? { customer_id: customerId.trim() } : {}),
      ...(caps.maxRedemptions !== undefined
        ? { max_redemptions: caps.maxRedemptions }
        : {}),
      ...(caps.maxPerCustomer !== undefined
        ? { max_redemptions_per_customer: caps.maxPerCustomer }
        : {}),
      ...(expiresAt.trim() ? { expires_at: fromDatetimeLocal(expiresAt) } : {}),
    }

    submittingRef.current = true
    setBusy(true)
    try {
      await mutation.mutateAsync({ body })
      toast.success(`Promo code ${trimmedCode} created`)
      onClose()
    } catch (err) {
      setError(errorText(err).text)
    } finally {
      submittingRef.current = false
      setBusy(false)
    }
  }

  const noActiveDiscounts =
    !activeDiscountsQuery.isPending && activeDiscounts.length === 0
  const submitDisabled =
    noActiveDiscounts && (!manualEntry || !effectiveDiscountId.trim())

  return (
    <DiscountDialogForm
      title="Create promo code"
      description="Create a customer-facing code pointing to an active discount."
      submitLabel="Create promo code"
      pending={mutation.isPending}
      submitDisabled={submitDisabled}
      error={error}
      onCancel={onClose}
      onSubmit={handleSubmit}
    >
      <FormField id="create-code-discount" label="Discount">
        {activeDiscounts.length > 0 ? (
          <select
            id={adminId("create-code-discount")}
            className={SELECT_CLASS}
            value={effectiveDiscountId}
            onChange={(e) => setDiscountId(e.target.value)}
            required
          >
            <option value="">Select a discount…</option>
            {activeDiscounts.map((d) => (
              <option key={d.id} value={d.id}>
                {d.name} ({formatDiscountTerms(d)})
              </option>
            ))}
          </select>
        ) : !activeDiscountsQuery.isPending && !manualEntry ? (
          <div className="grid gap-1.5 rounded-md border bg-muted/40 px-3 py-2 text-xs text-muted-foreground">
            <p>
              No active discounts exist yet. Create an active discount first
              using{" "}
              <span className="font-medium text-foreground">
                Create discount
              </span>{" "}
              before creating a promo code.
            </p>
            <button
              type="button"
              className="w-fit underline hover:text-foreground"
              onClick={() => setManualEntry(true)}
            >
              Enter discount ID manually
            </button>
          </div>
        ) : (
          <Input
            id={adminId("create-code-discount")}
            value={effectiveDiscountId}
            onChange={(e) => setDiscountId(e.target.value)}
            placeholder="dsc_..."
            required
          />
        )}
      </FormField>

      <FormField id="create-code-value" label="Code">
        <Input
          id={adminId("create-code-value")}
          value={code}
          onChange={(e) => setCode(e.target.value)}
          placeholder="SAVE20"
          required
        />
      </FormField>

      <FormField
        id="create-code-customer"
        label="Restrict to customer ID (optional)"
      >
        <Input
          id={adminId("create-code-customer")}
          value={customerId}
          onChange={(e) => setCustomerId(e.target.value)}
          placeholder="00000000-0000-0000-0000-000000000000"
        />
      </FormField>

      <RedemptionCapFields
        maxId="create-code-max"
        maxPerCustomerId="create-code-max-customer"
        maxLabel="Max redemptions (optional)"
        maxPerCustomerLabel="Max per customer (optional)"
        maxRedemptions={maxRedemptions}
        maxPerCustomer={maxPerCustomer}
        onMaxRedemptionsChange={setMaxRedemptions}
        onMaxPerCustomerChange={setMaxPerCustomer}
      />

      <FormField id="create-code-expires" label="Expires (optional)">
        <Input
          id={adminId("create-code-expires")}
          type="datetime-local"
          value={expiresAt}
          onChange={(e) => setExpiresAt(e.target.value)}
        />
      </FormField>
    </DiscountDialogForm>
  )
}

export function EditDiscountCodeDialog({
  code,
  onClose,
}: {
  code: DiscountCode | null
  onClose: () => void
}) {
  return (
    <GuardedDialog open={code !== null} onClose={onClose}>
      {(setBusy) =>
        code && (
          <EditDiscountCodeDialogContent
            key={`${code.id}:${code.updated_at}`}
            code={code}
            setBusy={setBusy}
            onClose={onClose}
          />
        )
      }
    </GuardedDialog>
  )
}

function EditDiscountCodeDialogContent({
  code,
  setBusy,
  onClose,
}: {
  code: DiscountCode
  setBusy: (busy: boolean) => void
  onClose: () => void
}) {
  const { adminMutations, toast } = useAdminServices()
  const { id: adminId } = useAdminUI()
  const queryClient = useQueryClient()
  const mutation = useMutation(adminMutations.updateDiscountCode(queryClient))
  const submittingRef = React.useRef(false)

  const initialMax =
    code.max_redemptions !== null ? String(code.max_redemptions) : ""
  const initialMaxPerCustomer =
    code.max_redemptions_per_customer !== null
      ? String(code.max_redemptions_per_customer)
      : ""
  const initialExpiresAt = React.useMemo(
    () => toDatetimeLocal(code.expires_at),
    [code.expires_at]
  )

  const [status, setStatus] = React.useState<"active" | "inactive">(code.status)
  const [maxRedemptions, setMaxRedemptions] = React.useState(initialMax)
  const [maxPerCustomer, setMaxPerCustomer] = React.useState(
    initialMaxPerCustomer
  )
  const [expiresAt, setExpiresAt] = React.useState(initialExpiresAt)
  const [error, setError] = React.useState<string | null>(null)

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault()
    if (submittingRef.current || mutation.isPending) return
    setError(null)

    const updated = validateUpdatedCapsAndExpiry({
      maxRedemptions,
      initialMax,
      maxPerCustomer,
      initialMaxPerCustomer,
      expiry: expiresAt,
      initialExpiry: initialExpiresAt,
      expiryLabel: "expiration",
    })
    if (!updated.ok) {
      setError(updated.error)
      return
    }

    const body: UpdateDiscountCodeParams = {
      ...(status !== code.status ? { status } : {}),
      ...(updated.maxRedemptions !== undefined
        ? { max_redemptions: updated.maxRedemptions }
        : {}),
      ...(updated.maxPerCustomer !== undefined
        ? { max_redemptions_per_customer: updated.maxPerCustomer }
        : {}),
      ...(updated.expiryIso ? { expires_at: updated.expiryIso } : {}),
    }

    if (Object.keys(body).length === 0) {
      onClose()
      return
    }

    submittingRef.current = true
    setBusy(true)
    try {
      await mutation.mutateAsync({ id: code.id, body })
      toast.success("Promo code updated")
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
      title={`Edit promo code · ${code.code}`}
      description="Update status, redemption caps, or expiration timestamp."
      submitLabel="Save changes"
      pending={mutation.isPending}
      error={error}
      onCancel={onClose}
      onSubmit={handleSubmit}
    >
      <FormField id="edit-code-status" label="Status">
        <select
          id={adminId("edit-code-status")}
          className={SELECT_CLASS}
          value={status}
          onChange={(e) => setStatus(e.target.value as "active" | "inactive")}
        >
          <option value="active">Active</option>
          <option value="inactive">Inactive</option>
        </select>
      </FormField>
      <RedemptionCapFields
        maxId="edit-code-max"
        maxPerCustomerId="edit-code-max-customer"
        maxLabel="Max redemptions"
        maxPerCustomerLabel="Max per customer"
        maxRedemptions={maxRedemptions}
        maxPerCustomer={maxPerCustomer}
        onMaxRedemptionsChange={setMaxRedemptions}
        onMaxPerCustomerChange={setMaxPerCustomer}
      />
      <EditExpiryField
        id="edit-code-expires"
        label="Expires"
        value={expiresAt}
        onChange={setExpiresAt}
        showNoClearHint={Boolean(
          initialMax || initialMaxPerCustomer || initialExpiresAt
        )}
      />
    </DiscountDialogForm>
  )
}
