import * as React from "react"
import { useMutation, useQueryClient } from "@tanstack/react-query"

import { FormField } from "#orba/components/form-field"
import { SecretInput } from "#orba/components/secret-input"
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
import { Label } from "#orba/components/ui/label"
import { Switch } from "#orba/components/ui/switch"
import { useAdminServices } from "#orba/context"
import { DIALOG_FORM } from "#orba/lib/dialog-width"
import { useRevisionSafeError } from "#orba/lib/revision"
import { useAdminUI } from "#orba/ui-context"
import type { TaxProviderConfig } from "#orck/wire"

import {
  buildTaxProviderRequest,
  environmentsForTaxProviderKind,
  normalizeNumeralIPResolution,
  readOriginAddress,
  type NumeralIPResolution,
  type TaxProviderEnvironment,
  type TaxProviderKind,
} from "./tax-model"

export function TaxProviderDialog({
  open,
  onOpenChange,
  provider,
}: {
  open: boolean
  onOpenChange: (open: boolean) => void
  provider: TaxProviderConfig | null
}) {
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      {open && (
        <TaxProviderDialogContent
          key={provider ? `${provider.key}:${provider.revision}` : "new"}
          provider={provider}
          onClose={() => onOpenChange(false)}
        />
      )}
    </Dialog>
  )
}

export function TaxProviderForm({
  provider,
  initialKind,
  onClose,
  onPendingChange,
}: {
  provider: TaxProviderConfig | null
  initialKind?: TaxProviderKind
  onClose: () => void
  onPendingChange?: (pending: boolean) => void
}) {
  const { adminMutations, toastSaved } = useAdminServices()
  const handleMutationError = useRevisionSafeError()
  const { id: adminId } = useAdminUI()
  const queryClient = useQueryClient()
  const mutation = useMutation(adminMutations.setTaxProvider(queryClient))

  React.useEffect(() => {
    onPendingChange?.(mutation.isPending)
  }, [mutation.isPending, onPendingChange])

  const isEdit = provider !== null
  const initialOrigin = readOriginAddress(provider?.settings)
  const [providerKey, setProviderKey] = React.useState(provider?.key ?? "")
  const [kind, setKind] = React.useState<TaxProviderKind>(
    provider?.kind ?? initialKind ?? "http"
  )
  const [environment, setEnvironment] = React.useState<TaxProviderEnvironment>(
    () => {
      if (provider?.environment === "sandbox") return "sandbox"
      if (provider?.environment === "test") return "test"
      return "live"
    }
  )
  const [endpointUrl, setEndpointUrl] = React.useState(
    typeof provider?.settings?.endpoint_url === "string"
      ? provider.settings.endpoint_url
      : ""
  )
  const [defaultProductId, setDefaultProductId] = React.useState(
    typeof provider?.settings?.default_product_id === "string"
      ? provider.settings.default_product_id
      : ""
  )
  const [ipResolution, setIPResolution] = React.useState<NumeralIPResolution>(
    normalizeNumeralIPResolution(provider?.settings?.ip_resolution)
  )
  const [apiKey, setApiKey] = React.useState("")
  const [companyCode, setCompanyCode] = React.useState(
    typeof provider?.settings?.company_code === "string"
      ? provider.settings.company_code
      : ""
  )
  const [accountId, setAccountId] = React.useState("")
  const [licenseKey, setLicenseKey] = React.useState("")
  const [originCountry, setOriginCountry] = React.useState(
    initialOrigin.country ?? ""
  )
  const [originState, setOriginState] = React.useState(
    initialOrigin.state ?? ""
  )
  const [originPostalCode, setOriginPostalCode] = React.useState(
    initialOrigin.postal_code ?? ""
  )
  const [originCity, setOriginCity] = React.useState(initialOrigin.city ?? "")
  const [originLine1, setOriginLine1] = React.useState(
    initialOrigin.line1 ?? ""
  )
  const [originLine2, setOriginLine2] = React.useState(
    initialOrigin.line2 ?? ""
  )
  const [active, setActive] = React.useState(provider ? provider.active : true)
  const [archived, setArchived] = React.useState(provider?.archived ?? false)
  const [error, setError] = React.useState<string | null>(null)

  const handleKindChange = (nextKind: TaxProviderKind) => {
    setKind(nextKind)
    const usesSandbox = nextKind === "numeral" || nextKind === "avalara"
    if (usesSandbox && environment === "test") {
      setEnvironment("sandbox")
    } else if (!usesSandbox && environment === "sandbox") {
      setEnvironment("test")
    }
    setError(null)
  }

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault()
    if (mutation.isPending) return
    setError(null)

    const built = buildTaxProviderRequest({
      provider,
      providerKey,
      kind,
      environment,
      endpointUrl,
      defaultProductId,
      ipResolution,
      apiKey,
      companyCode,
      accountId,
      licenseKey,
      originCountry,
      originState,
      originPostalCode,
      originCity,
      originLine1,
      originLine2,
      active,
      archived,
    })
    if ("error" in built) {
      setError(built.error)
      return
    }

    try {
      toastSaved(
        await mutation.mutateAsync(built),
        isEdit ? "Tax provider updated" : "Tax provider configured"
      )
      onClose()
    } catch (err) {
      handleMutationError(err, {
        subject: provider ? `Tax provider ${provider.key}` : "Tax provider",
        action: isEdit ? "Update tax provider" : "Add tax provider",
        onRevisionMismatch: onClose,
      })
    }
  }

  const envOptions = environmentsForTaxProviderKind(kind)
  const apiKeyPlaceholder =
    isEdit && provider?.credentials?.api_key?.configured
      ? "Leave blank to keep stored API key"
      : kind === "numeral"
        ? environment === "sandbox"
          ? "sk_test_..."
          : "sk_prod_..."
        : kind === "sphere"
          ? "sph_..."
          : "sk_..."

  return (
    <form
      id={adminId("tax-provider-form")}
      onSubmit={handleSubmit}
      className="grid gap-4"
    >
      <FormField label="Provider" id="tp-kind">
        <select
          id={adminId("tp-kind")}
          className="h-9 w-full rounded-md border bg-background px-2 text-sm disabled:opacity-60"
          value={kind}
          disabled={isEdit}
          onChange={(e) => handleKindChange(e.target.value as TaxProviderKind)}
        >
          <option value="http">External HTTP</option>
          <option value="anrok">Anrok</option>
          <option value="sphere">Sphere</option>
          <option value="numeral">Numeral</option>
          <option value="avalara">Avalara AvaTax</option>
        </select>
      </FormField>

      <FormField label="Provider key" id="tp-key">
        <Input
          id={adminId("tp-key")}
          value={providerKey}
          onChange={(e) => setProviderKey(e.target.value)}
          disabled={isEdit}
          placeholder={
            kind === "avalara"
              ? "avalara-prod"
              : kind === "numeral"
                ? "numeral-prod"
                : kind === "sphere"
                  ? "sphere-prod"
                  : kind === "anrok"
                    ? "anrok-prod"
                    : "tax-http-prod"
          }
          required
        />
      </FormField>

      <FormField label="Environment" id="tp-env">
        <select
          id={adminId("tp-env")}
          className="h-9 w-full rounded-md border bg-background px-2 text-sm disabled:opacity-60"
          value={environment}
          disabled={isEdit}
          onChange={(e) =>
            setEnvironment(e.target.value as TaxProviderEnvironment)
          }
        >
          {envOptions.map((opt) => (
            <option key={opt.value} value={opt.value}>
              {opt.label}
            </option>
          ))}
        </select>
      </FormField>

      {kind === "avalara" ? (
        <>
          <FormField label="Company code" id="tp-company-code">
            <Input
              id={adminId("tp-company-code")}
              value={companyCode}
              onChange={(e) => setCompanyCode(e.target.value)}
              placeholder="DEFAULT"
              required
            />
          </FormField>

          <FormField label="Account ID (write-only)" id="tp-account-id">
            <Input
              id={adminId("tp-account-id")}
              type="text"
              autoComplete="off"
              autoCorrect="off"
              autoCapitalize="off"
              spellCheck={false}
              value={accountId}
              onChange={(e) => setAccountId(e.target.value)}
              required={!isEdit}
              placeholder={
                isEdit && provider?.credentials?.account_id?.configured
                  ? "Leave blank to keep stored Account ID"
                  : "2000123456"
              }
            />
          </FormField>

          <FormField label="License key (write-only)" id="tp-license-key">
            <SecretInput
              id={adminId("tp-license-key")}
              value={licenseKey}
              onChange={(e) => setLicenseKey(e.target.value)}
              required={!isEdit}
              placeholder={
                isEdit && provider?.credentials?.license_key?.configured
                  ? "Leave blank to keep stored License key"
                  : "1A2B3C4D5E6F7G8H"
              }
            />
          </FormField>

          <fieldset className="grid gap-3 rounded-md border p-3">
            <legend className="px-1 text-xs font-medium text-muted-foreground">
              Origin address (optional shipFrom)
            </legend>
            <div className="grid grid-cols-2 gap-3">
              <FormField label="Country (ISO-2)" id="tp-origin-country">
                <Input
                  id={adminId("tp-origin-country")}
                  value={originCountry}
                  onChange={(e) => setOriginCountry(e.target.value)}
                  placeholder="US"
                  maxLength={2}
                />
              </FormField>
              <FormField label="State / region" id="tp-origin-state">
                <Input
                  id={adminId("tp-origin-state")}
                  value={originState}
                  onChange={(e) => setOriginState(e.target.value)}
                  placeholder="CA"
                />
              </FormField>
            </div>
            <div className="grid grid-cols-2 gap-3">
              <FormField label="Postal code" id="tp-origin-postal">
                <Input
                  id={adminId("tp-origin-postal")}
                  value={originPostalCode}
                  onChange={(e) => setOriginPostalCode(e.target.value)}
                  placeholder="94105"
                />
              </FormField>
              <FormField label="City" id="tp-origin-city">
                <Input
                  id={adminId("tp-origin-city")}
                  value={originCity}
                  onChange={(e) => setOriginCity(e.target.value)}
                  placeholder="San Francisco"
                />
              </FormField>
            </div>
            <FormField label="Address line 1" id="tp-origin-line1">
              <Input
                id={adminId("tp-origin-line1")}
                value={originLine1}
                onChange={(e) => setOriginLine1(e.target.value)}
                placeholder="100 Market St"
              />
            </FormField>
            <FormField label="Address line 2" id="tp-origin-line2">
              <Input
                id={adminId("tp-origin-line2")}
                value={originLine2}
                onChange={(e) => setOriginLine2(e.target.value)}
                placeholder="Suite 400"
              />
            </FormField>
          </fieldset>
        </>
      ) : (
        <>
          {kind === "anrok" ? (
            <FormField
              label="Default product ID (optional)"
              id="tp-default-product-id"
            >
              <Input
                id={adminId("tp-default-product-id")}
                value={defaultProductId}
                onChange={(e) => setDefaultProductId(e.target.value)}
                maxLength={128}
                placeholder="saas-default"
              />
              <span className="text-xs text-muted-foreground">
                Optional Anrok productExternalId fallback when a product has no
                tax code or key.
              </span>
            </FormField>
          ) : kind === "sphere" ? (
            <FormField
              label="Default product ID (optional)"
              id="tp-default-product-id"
            >
              <Input
                id={adminId("tp-default-product-id")}
                value={defaultProductId}
                onChange={(e) => setDefaultProductId(e.target.value)}
                maxLength={255}
                placeholder="prod_..."
              />
              <span className="text-xs text-muted-foreground">
                Fallback Sphere product ID used when a line has neither a tax
                code nor product key.
              </span>
            </FormField>
          ) : kind === "numeral" ? (
            <FormField label="IP resolution" id="tp-ip-resolution">
              <select
                id={adminId("tp-ip-resolution")}
                className="h-9 w-full rounded-md border bg-background px-2 text-sm"
                value={ipResolution}
                onChange={(e) =>
                  setIPResolution(e.target.value as NumeralIPResolution)
                }
              >
                <option value="off">Off (address only)</option>
                <option value="lenient">Lenient (fallback to IP)</option>
                <option value="strict">Strict (IP when incomplete)</option>
              </select>
            </FormField>
          ) : (
            <FormField label="HTTPS endpoint URL" id="tp-endpoint">
              <Input
                id={adminId("tp-endpoint")}
                value={endpointUrl}
                onChange={(e) => setEndpointUrl(e.target.value)}
                placeholder="https://tax-bridge.example.com"
                required
              />
            </FormField>
          )}

          <FormField label="API key (write-only)" id="tp-api-key">
            <SecretInput
              id={adminId("tp-api-key")}
              value={apiKey}
              onChange={(e) => setApiKey(e.target.value)}
              required={!isEdit}
              placeholder={apiKeyPlaceholder}
            />
          </FormField>
        </>
      )}

      <div className="flex items-center justify-between gap-2">
        <Label htmlFor={adminId("tp-active")}>
          Active for new tax calculations
        </Label>
        <Switch
          id={adminId("tp-active")}
          checked={archived ? false : active}
          disabled={archived}
          onCheckedChange={setActive}
        />
      </div>

      {isEdit && (
        <div className="flex items-center justify-between gap-2">
          <div className="grid gap-0.5">
            <Label htmlFor={adminId("tp-archived")}>Archived</Label>
            <span className="text-xs text-muted-foreground">
              Stops new calculations while keeping Vault credentials for
              historical commit and reversal jobs.
            </span>
          </div>
          <Switch
            id={adminId("tp-archived")}
            checked={archived}
            onCheckedChange={(next) => {
              setArchived(next)
              if (next) setActive(false)
            }}
          />
        </div>
      )}

      {error && <p className="text-sm text-destructive">{error}</p>}
    </form>
  )
}

function TaxProviderDialogContent({
  provider,
  onClose,
}: {
  provider: TaxProviderConfig | null
  onClose: () => void
}) {
  const { id: adminId } = useAdminUI()
  const [pending, setPending] = React.useState(false)
  const isEdit = provider !== null

  return (
    <DialogContent className={DIALOG_FORM}>
      <DialogHeader>
        <DialogTitle>
          {isEdit ? "Edit tax provider" : "Add tax provider"}
        </DialogTitle>
        <DialogDescription>
          Credentials are stored write-only in Vault and never echoed back.
        </DialogDescription>
      </DialogHeader>
      <TaxProviderForm
        provider={provider}
        onClose={onClose}
        onPendingChange={setPending}
      />
      <DialogFooter>
        <Button type="button" variant="outline" onClick={onClose}>
          Cancel
        </Button>
        <Button
          type="submit"
          form={adminId("tax-provider-form")}
          disabled={pending}
        >
          {isEdit ? "Save" : "Add tax provider"}
        </Button>
      </DialogFooter>
    </DialogContent>
  )
}
