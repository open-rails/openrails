// Saved-address / shipping-address and shipping-option picker rendered inside
// CheckoutPayment ONLY when the checkout session requires or collects shipping.
// Digital-only checkouts never mount this component (zero clutter, zero extra requests).
import * as React from "react"

import type { BillingClient } from "#orck/client/client"
import type {
  CheckoutSession,
  CustomerAddress,
  ShippingAddress,
} from "#orck/client/types"
import { BillingTextField, CountryField } from "#orck/components/billing-fields"
import { Button } from "#orck/components/ui/button"
import { Label } from "#orck/components/ui/label"
import { RadioGroup, RadioGroupItem } from "#orck/components/ui/radio-group"
import { useMessages } from "#orck/i18n/context"
import { formatShippingOptionLabel } from "#orck/lib/shipping"
import { cn } from "cn"

const NEW_ADDRESS_VALUE = "__new__"

function addressSummary(addr: ShippingAddress): string {
  return [
    addr.recipient_name,
    addr.line1,
    addr.line2,
    [addr.city, addr.state, addr.postal_code].filter(Boolean).join(" "),
    addr.country,
  ]
    .filter(Boolean)
    .join(", ")
}

function savedMatchesShipping(saved: CustomerAddress, current?: ShippingAddress | null): boolean {
  if (!current) return false
  return (
    saved.address.line1 === current.line1 &&
    (saved.address.city ?? "") === current.city &&
    (saved.address.postal_code ?? "") === (current.postal_code ?? "") &&
    saved.address.country.toUpperCase() === current.country.toUpperCase()
  )
}

export interface ShippingPickerProps {
  client: BillingClient
  session: CheckoutSession
  formatMoney: (amount: string) => string
  disabled?: boolean
  onUpdated: (session: CheckoutSession) => void
  onBusyChange?: (busy: boolean) => void
}

export function ShippingPicker({
  client,
  session,
  formatMoney,
  disabled = false,
  onUpdated,
  onBusyChange,
}: ShippingPickerProps) {
  const m = useMessages()
  const [savedAddresses, setSavedAddresses] = React.useState<CustomerAddress[]>([])
  const [addressChoice, setAddressChoice] = React.useState<string>(NEW_ADDRESS_VALUE)
  const [editingAddress, setEditingAddress] = React.useState<boolean>(!session.shipping_address)
  const [busy, setBusy] = React.useState(false)
  const [shipError, setShipError] = React.useState<string>()

  const [recipientName, setRecipientName] = React.useState(
    session.shipping_address?.recipient_name ?? ""
  )
  const [line1, setLine1] = React.useState(session.shipping_address?.line1 ?? "")
  const [line2, setLine2] = React.useState(session.shipping_address?.line2 ?? "")
  const [city, setCity] = React.useState(session.shipping_address?.city ?? "")
  const [stateCode, setStateCode] = React.useState(session.shipping_address?.state ?? "")
  const [postalCode, setPostalCode] = React.useState(session.shipping_address?.postal_code ?? "")
  const [country, setCountry] = React.useState(session.shipping_address?.country ?? "US")
  const [phone, setPhone] = React.useState(session.shipping_address?.phone ?? "")

  React.useEffect(() => {
    onBusyChange?.(busy)
  }, [busy, onBusyChange])

  // Load saved addresses for signed-in customers; silently ignore on pre-login PayURLs.
  React.useEffect(() => {
    if (!session.customer_id) return
    const abort = new AbortController()
    client
      .listAddresses(abort.signal)
      .then((res) => {
        if (abort.signal.aborted) return
        setSavedAddresses(res.data)
        if (res.data.length > 0) {
          const matched =
            res.data.find((a) => savedMatchesShipping(a, session.shipping_address)) ??
            res.data.find((a) => a.default)
          if (matched) {
            setAddressChoice(matched.id)
            setEditingAddress(false)
          }
        }
      })
      .catch(() => undefined)
    return () => abort.abort()
  }, [client, session.customer_id, session.shipping_address])

  const patchSession = async (
    input: Parameters<BillingClient["updateCheckoutSession"]>[1]
  ) => {
    setBusy(true)
    setShipError(undefined)
    try {
      const updated = await client.updateCheckoutSession(session.id, input)
      onUpdated(updated)
      setEditingAddress(false)
    } catch (cause) {
      setShipError(m.error(cause))
    } finally {
      setBusy(false)
    }
  }

  const handleSavedAddressChange = (next: string) => {
    setAddressChoice(next)
    if (next === NEW_ADDRESS_VALUE) {
      setEditingAddress(true)
      return
    }
    setEditingAddress(false)
    void patchSession({ shipping_address_id: next })
  }

  const handleAddressSubmit = (event: React.FormEvent) => {
    event.preventDefault()
    const addr: ShippingAddress = {
      line1: line1.trim(),
      city: city.trim(),
      country: country.trim().toUpperCase(),
      ...(recipientName.trim() ? { recipient_name: recipientName.trim() } : {}),
      ...(line2.trim() ? { line2: line2.trim() } : {}),
      ...(stateCode.trim() ? { state: stateCode.trim() } : {}),
      ...(postalCode.trim() ? { postal_code: postalCode.trim() } : {}),
      ...(phone.trim() ? { phone: phone.trim() } : {}),
    }
    void patchSession({ shipping_address: addr })
  }

  const handleOptionChange = (optionId: string) => {
    if (!optionId || optionId === session.shipping_option?.option_id) return
    void patchSession({ shipping_option_id: optionId })
  }

  const shippingOptions = session.shipping_options ?? []
  const selectedOptionId = session.shipping_option?.option_id ?? ""
  const idPrefix = `orck-ship-${session.id}`
  const isDisabled = disabled || busy

  return (
    <div className="grid gap-4 rounded-xl border border-border p-4">
      <div className="grid gap-2.5">
        <div className="flex items-center justify-between gap-2">
          <h3 className="text-sm font-semibold text-foreground">
            {m.t("shipping.address")}
          </h3>
          {session.shipping_address && !editingAddress && savedAddresses.length === 0 ? (
            <button
              type="button"
              className="text-xs font-medium text-muted-foreground underline hover:text-foreground"
              disabled={isDisabled}
              onClick={() => setEditingAddress(true)}
            >
              {m.t("shipping.change")}
            </button>
          ) : null}
        </div>

        {savedAddresses.length > 0 ? (
          <RadioGroup
            value={addressChoice}
            onValueChange={(next) => {
              if (typeof next === "string" && next) handleSavedAddressChange(next)
            }}
            disabled={isDisabled}
            aria-label={m.t("shipping.savedAddresses")}
            className="grid gap-1.5"
          >
            {savedAddresses.map((saved) => {
              const id = `${idPrefix}-addr-${saved.id}`
              const active = addressChoice === saved.id
              const lineSummary = [
                saved.address.line1,
                saved.address.city,
                saved.address.state,
                saved.address.postal_code,
                saved.address.country,
              ]
                .filter(Boolean)
                .join(", ")
              return (
                <Label
                  key={saved.id}
                  htmlFor={id}
                  className={cn(
                    "flex cursor-pointer items-start gap-2.5 rounded-lg border border-transparent px-2.5 py-2 text-sm select-none",
                    active && "border-border bg-muted/40 font-medium text-foreground",
                    isDisabled && "cursor-default opacity-70"
                  )}
                >
                  <RadioGroupItem id={id} value={saved.id} className="mt-0.5" />
                  <span className="grid min-w-0 flex-1 gap-0.5">
                    <span className="truncate text-[13.5px] text-foreground">
                      {saved.label ? `${saved.label} · ` : ""}
                      {saved.recipient_name}
                    </span>
                    <span className="truncate text-xs font-normal text-muted-foreground">
                      {lineSummary}
                    </span>
                  </span>
                </Label>
              )
            })}
            <Label
              htmlFor={`${idPrefix}-addr-new`}
              className={cn(
                "flex cursor-pointer items-center gap-2.5 px-2.5 py-1.5 text-[13px] font-medium text-muted-foreground select-none",
                addressChoice === NEW_ADDRESS_VALUE && "text-foreground",
                isDisabled && "cursor-default opacity-70"
              )}
            >
              <RadioGroupItem id={`${idPrefix}-addr-new`} value={NEW_ADDRESS_VALUE} />
              {m.t("shipping.newAddress")}
            </Label>
          </RadioGroup>
        ) : session.shipping_address && !editingAddress ? (
          <p className="text-[13px] text-muted-foreground">
            {addressSummary(session.shipping_address)}
          </p>
        ) : null}

        {editingAddress ? (
          <form className="grid gap-3 pt-1" onSubmit={handleAddressSubmit}>
            <BillingTextField
              id={`${idPrefix}-recipient`}
              name="recipient_name"
              label={m.t("cardForm.fullNameLabel")}
              value={recipientName}
              onChange={setRecipientName}
              autoComplete="shipping name"
              disabled={isDisabled}
            />
            <BillingTextField
              id={`${idPrefix}-line1`}
              name="line1"
              label={m.t("shipping.addressLine1")}
              value={line1}
              onChange={setLine1}
              autoComplete="shipping address-line1"
              disabled={isDisabled}
              required
            />
            <BillingTextField
              id={`${idPrefix}-line2`}
              name="line2"
              label={m.t("cardForm.optionalField", {
                label: m.t("shipping.addressLine2"),
              })}
              value={line2}
              onChange={setLine2}
              autoComplete="shipping address-line2"
              disabled={isDisabled}
            />
            <div className="grid grid-cols-2 gap-3">
              <BillingTextField
                id={`${idPrefix}-city`}
                name="city"
                label={m.t("shipping.city")}
                value={city}
                onChange={setCity}
                autoComplete="shipping address-level2"
                disabled={isDisabled}
                required
              />
              <BillingTextField
                id={`${idPrefix}-state`}
                name="state"
                label={m.t("shipping.region")}
                value={stateCode}
                onChange={setStateCode}
                autoComplete="shipping address-level1"
                disabled={isDisabled}
              />
            </div>
            <div className="grid grid-cols-2 gap-3">
              <BillingTextField
                id={`${idPrefix}-postal`}
                name="postal_code"
                label={m.t("cardForm.postalCode")}
                value={postalCode}
                onChange={setPostalCode}
                autoComplete="shipping postal-code"
                disabled={isDisabled}
              />
              <CountryField
                id={`${idPrefix}-country`}
                value={country}
                onChange={setCountry}
                disabled={isDisabled}
                required
              />
            </div>
            <BillingTextField
              id={`${idPrefix}-phone`}
              name="phone"
              label={m.t("cardForm.optionalField", {
                label: m.t("shipping.phone"),
              })}
              value={phone}
              onChange={setPhone}
              autoComplete="shipping tel"
              type="tel"
              disabled={isDisabled}
            />
            <div className="flex items-center gap-2 pt-1">
              <Button type="submit" size="sm" disabled={isDisabled}>
                {busy
                  ? m.t("shipping.calculating")
                  : m.t("shipping.useAddress")}
              </Button>
              {session.shipping_address ? (
                <Button
                  type="button"
                  variant="ghost"
                  size="sm"
                  disabled={isDisabled}
                  onClick={() => setEditingAddress(false)}
                >
                  {m.t("common.cancel")}
                </Button>
              ) : null}
            </div>
          </form>
        ) : null}
      </div>

      {shippingOptions.length > 0 ? (
        <div className="grid gap-2 border-t border-border pt-3">
          <h3 className="text-sm font-semibold text-foreground">
            {m.t("shipping.method")}
          </h3>
          <RadioGroup
            value={selectedOptionId}
            onValueChange={(next) => {
              if (typeof next === "string" && next) handleOptionChange(next)
            }}
            disabled={isDisabled}
            aria-label={m.t("shipping.method")}
            className="grid gap-1.5"
          >
            {shippingOptions.map((opt) => {
              const id = `${idPrefix}-opt-${opt.option_id}`
              const active = selectedOptionId === opt.option_id
              const label = formatShippingOptionLabel(opt, formatMoney)
              const subtitle = [opt.carrier, opt.service, opt.description]
                .filter(Boolean)
                .join(" · ")
              return (
                <Label
                  key={opt.option_id}
                  htmlFor={id}
                  className={cn(
                    "flex cursor-pointer items-start gap-2.5 rounded-lg border border-transparent px-2.5 py-2 text-sm select-none",
                    active && "border-border bg-muted/40 font-semibold text-foreground",
                    isDisabled && "cursor-default opacity-70"
                  )}
                >
                  <RadioGroupItem id={id} value={opt.option_id} className="mt-0.5" />
                  <span className="grid min-w-0 flex-1 gap-0.5">
                    <span className="text-[13.5px] tabular-nums text-foreground">
                      {label}
                    </span>
                    {subtitle ? (
                      <span className="text-xs font-normal text-muted-foreground">
                        {subtitle}
                      </span>
                    ) : null}
                  </span>
                </Label>
              )
            })}
          </RadioGroup>
        </div>
      ) : null}

      {shipError ? (
        <p role="alert" className="text-sm text-destructive">
          {shipError}
        </p>
      ) : null}
    </div>
  )
}
