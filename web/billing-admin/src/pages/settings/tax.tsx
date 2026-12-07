import { AdminMessage, useAdminUI } from "#orba/ui-context"
import { useAdminServices } from "#orba/context"
import * as React from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import type { ColumnDef } from "@tanstack/react-table"

import { DataTable } from "#orba/components/data-table"
import { StatusBadge } from "#orba/components/status-badge"
import { Badge } from "#orba/components/ui/badge"
import { Button } from "#orba/components/ui/button"
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "#orba/components/ui/card"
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
import { Skeleton } from "#orba/components/ui/skeleton"
import { Switch } from "#orba/components/ui/switch"
import { ApiError } from "#orba/lib/api/client"
import {
  useMerchantConfig,
  useMerchantConfigEdits,
} from "#orba/lib/capabilities"
import { DIALOG_FORM } from "#orba/lib/dialog-width"
import { errorText } from "#orba/lib/error-text"
import type {
  MerchantConfigurationState,
  SetTaxProviderParams,
  TaxProviderConfig,
  TaxSettings,
} from "@openrails/billing-ui/wire"
import { useConfigurationEdit } from "./configuration-edit"
import {
  EditActions,
  ReadOnlyNotice,
  SettingDetail,
  SettingEditField,
} from "./setting-fields"

type TaxMode = NonNullable<TaxSettings["mode"]>
type TaxBehavior = NonNullable<TaxSettings["default_behavior"]>
type TaxFallback = NonNullable<TaxSettings["fallback_on_error"]>
type TaxProviderKind = TaxProviderConfig["kind"]
type TaxProviderEnvironment = "live" | "test" | "sandbox"
type NumeralIPResolution = "off" | "lenient" | "strict"

function taxModeLabel(mode: TaxMode): string {
  switch (mode) {
    case "external":
      return "External provider"
    default:
      return "Disabled (none)"
  }
}

export function providerKindLabel(kind: TaxProviderKind): string {
  switch (kind) {
    case "anrok":
      return "Anrok"
    case "sphere":
      return "Sphere"
    case "numeral":
      return "Numeral"
    case "avalara":
      return "Avalara AvaTax"
    case "http":
      return "HTTP"
    default:
      return kind
  }
}

export function environmentsForTaxProviderKind(
  kind: TaxProviderKind
): Array<{ value: TaxProviderEnvironment; label: string }> {
  if (kind === "numeral" || kind === "avalara") {
    return [
      { value: "live", label: "Live" },
      { value: "sandbox", label: "Sandbox" },
    ]
  }
  return [
    { value: "live", label: "Live" },
    { value: "test", label: "Test" },
  ]
}

export function normalizeNumeralIPResolution(
  raw: unknown
): NumeralIPResolution {
  const normalized = typeof raw === "string" ? raw.trim().toLowerCase() : ""
  if (normalized === "lenient" || normalized === "strict") return normalized
  return "off"
}

function readOriginAddress(
  settings: Record<string, unknown> | null | undefined
): Record<string, string> {
  const raw = settings?.origin_address
  if (!raw || typeof raw !== "object" || Array.isArray(raw)) return {}
  const record = raw as Record<string, unknown>
  const out: Record<string, string> = {}
  for (const field of [
    "country",
    "state",
    "postal_code",
    "city",
    "line1",
    "line2",
  ]) {
    const val = record[field]
    if (typeof val === "string" && val.trim()) {
      out[field] = val.trim()
    }
  }
  return out
}

export function providerConfiguration(provider: TaxProviderConfig): string {
  if (provider.kind === "anrok") {
    const productId = provider.settings?.default_product_id
    if (typeof productId === "string" && productId.trim()) {
      return `api.anrok.com · ${productId.trim()}`
    }
    return "api.anrok.com"
  }
  if (provider.kind === "sphere") {
    const productId = provider.settings?.default_product_id
    if (typeof productId === "string" && productId.trim()) {
      return `default_product_id: ${productId.trim()}`
    }
    return "Sphere API"
  }
  if (provider.kind === "numeral") {
    const ipRes = normalizeNumeralIPResolution(provider.settings?.ip_resolution)
    return ipRes === "off"
      ? "api.numeralhq.com"
      : `api.numeralhq.com · IP: ${ipRes}`
  }
  if (provider.kind === "avalara") {
    const code = provider.settings?.company_code
    if (typeof code !== "string" || !code.trim()) return "—"
    const origin = readOriginAddress(provider.settings)
    const originTag = origin.country
      ? origin.state
        ? `${origin.country}-${origin.state}`
        : origin.country
      : ""
    return originTag ? `${code.trim()} (${originTag})` : code.trim()
  }
  const val = provider.settings?.endpoint_url
  return typeof val === "string" && val.trim() ? val.trim() : "—"
}

export const providerEndpointSummary = providerConfiguration

export function validateTaxProviderDraft(input: {
  isEdit: boolean
  providerKey: string
  kind: TaxProviderKind
  environment: TaxProviderEnvironment
  endpointUrl: string
  apiKey: string
  companyCode?: string
  accountId?: string
  licenseKey?: string
  originCountry?: string
  originState?: string
  originPostalCode?: string
  originCity?: string
  originLine1?: string
  originLine2?: string
}): string | null {
  const cleanKey = input.providerKey.trim().toLowerCase()
  if (!cleanKey || !/^[a-z0-9][a-z0-9_-]{0,62}$/.test(cleanKey)) {
    return "Provider key must be 1–63 characters using lowercase letters, digits, hyphens, or underscores."
  }
  if (input.kind === "avalara") {
    if (!(input.companyCode ?? "").trim()) {
      return "Company code is required for Avalara AvaTax."
    }
    if (
      !input.isEdit &&
      (!(input.accountId ?? "").trim() || !(input.licenseKey ?? "").trim())
    ) {
      return "Account ID and license key are required when adding Avalara AvaTax."
    }
    const cleanCountry = (input.originCountry ?? "").trim().toUpperCase()
    const hasOrigin = Boolean(
      cleanCountry ||
      (input.originState ?? "").trim() ||
      (input.originPostalCode ?? "").trim() ||
      (input.originCity ?? "").trim() ||
      (input.originLine1 ?? "").trim() ||
      (input.originLine2 ?? "").trim()
    )
    if (hasOrigin && !/^[A-Z]{2}$/.test(cleanCountry)) {
      return "Origin country must be a 2-letter ISO code when an origin address is provided."
    }
    return null
  }
  if (input.kind === "http") {
    const cleanEndpoint = input.endpointUrl.trim()
    if (!cleanEndpoint || !cleanEndpoint.startsWith("https://")) {
      return "Endpoint URL must start with https://."
    }
  }
  const cleanKeySecret = input.apiKey.trim()
  if (!input.isEdit && !cleanKeySecret) {
    return "API key is required when adding a tax provider."
  }
  if (input.kind === "numeral" && cleanKeySecret) {
    if (
      input.environment === "live" &&
      (!cleanKeySecret.startsWith("sk_prod_") ||
        cleanKeySecret.length <= "sk_prod_".length)
    ) {
      return "Numeral live environment requires an API key starting with sk_prod_."
    }
    if (
      input.environment === "sandbox" &&
      (!cleanKeySecret.startsWith("sk_test_") ||
        cleanKeySecret.length <= "sk_test_".length)
    ) {
      return "Numeral sandbox environment requires an API key starting with sk_test_."
    }
  }
  return null
}

function providerCredentialsConfigured(provider: TaxProviderConfig): boolean {
  if (provider.kind === "avalara") {
    return Boolean(
      provider.credentials?.account_id?.configured &&
      provider.credentials?.license_key?.configured
    )
  }
  return Boolean(provider.credentials?.api_key?.configured)
}

function providerStatus(
  provider: TaxProviderConfig
): "active" | "inactive" | "archived" {
  if (provider.archived) return "archived"
  if (provider.active) return "active"
  return "inactive"
}

export function TaxSettingsPage() {
  return useMerchantConfig() ? <TaxSettingsView /> : null
}

function TaxSettingsView() {
  const { adminQueries } = useAdminServices()
  const { text } = useAdminUI()
  const canEditConfig = useMerchantConfigEdits()

  const configQuery = useQuery(
    adminQueries.merchantConfiguration("Load tax settings")
  )
  const providersQuery = useQuery(adminQueries.taxProviders())

  const [createOpen, setCreateOpen] = React.useState(false)
  const [editingProvider, setEditingProvider] =
    React.useState<TaxProviderConfig | null>(null)

  const configLoading =
    configQuery.isPending ||
    configQuery.isLoading ||
    (!configQuery.data && configQuery.isFetching) ||
    (!configQuery.data && !configQuery.error)
  const taxMode: TaxMode | undefined = configQuery.data?.tax?.mode
  const providers = providersQuery.data?.data ?? []

  const columns: ColumnDef<TaxProviderConfig, unknown>[] = [
    {
      header: "Key",
      cell: ({ row }) => (
        <div className="grid gap-0.5">
          <span className="font-mono text-sm font-medium">
            {row.original.key}
          </span>
          <span className="text-xs text-muted-foreground">
            {providerKindLabel(row.original.kind)} · {row.original.environment}
          </span>
        </div>
      ),
    },
    {
      header: "Configuration",
      cell: ({ row }) => (
        <span className="font-mono text-xs break-all">
          {providerConfiguration(row.original)}
        </span>
      ),
    },
    {
      header: "Credentials",
      cell: ({ row }) =>
        providerCredentialsConfigured(row.original) ? (
          <Badge variant="outline">{text("Configured")}</Badge>
        ) : (
          <Badge variant="secondary">{text("Not set")}</Badge>
        ),
    },
    {
      header: "Status",
      cell: ({ row }) => <StatusBadge status={providerStatus(row.original)} />,
    },
    {
      header: "Revision",
      cell: ({ row }) => (
        <span className="font-mono text-xs tabular-nums">
          v{row.original.revision}
        </span>
      ),
    },
    ...(canEditConfig
      ? [
          {
            id: "actions",
            header: "",
            cell: ({ row }) => (
              <div className="flex justify-end">
                <Button
                  type="button"
                  size="sm"
                  variant="ghost"
                  onClick={() => setEditingProvider(row.original)}
                >
                  <AdminMessage id="Edit" />
                </Button>
              </div>
            ),
          } satisfies ColumnDef<TaxProviderConfig, unknown>,
        ]
      : []),
  ]

  return (
    <div className="grid gap-6">
      {!canEditConfig && <ReadOnlyNotice />}

      {configQuery.error ? (
        <Card>
          <CardContent className="flex flex-wrap items-center justify-between gap-2 pt-6 text-sm text-destructive">
            <span>{text(errorText(configQuery.error).text)}</span>
            <Button
              size="sm"
              variant="outline"
              disabled={configQuery.isFetching}
              onClick={() => void configQuery.refetch()}
            >
              <AdminMessage id="Retry" />
            </Button>
          </CardContent>
        </Card>
      ) : configLoading ? (
        <Card>
          <CardContent
            className="grid gap-3 pt-6"
            role="status"
            data-skeleton="tax-settings"
          >
            <Skeleton className="h-5 w-44" />
            <Skeleton className="h-4 w-72" />
            <Skeleton className="h-4 w-56" />
          </CardContent>
        </Card>
      ) : configQuery.data ? (
        <MerchantTaxConfigCard
          configuration={configQuery.data}
          edits={canEditConfig}
        />
      ) : null}

      <Card>
        <CardHeader className="flex flex-row flex-wrap items-start justify-between gap-4">
          <div className="grid gap-1">
            <CardTitle>
              <AdminMessage id="External tax providers" />
            </CardTitle>
            <CardDescription>
              {configLoading ? (
                <Skeleton className="h-4 w-80" />
              ) : taxMode === "external" ? (
                <AdminMessage id="Per-merchant external tax providers stored in Vault. At most one non-archived provider may be active; archived keys remain available for historical commit and reversal jobs." />
              ) : (
                <AdminMessage id="Configure an external tax remittance provider (such as Anrok, Sphere, Numeral, or Avalara AvaTax) and enable External provider mode above to calculate, commit, and reverse tax." />
              )}
            </CardDescription>
          </div>
          {canEditConfig && (
            <Button type="button" size="sm" onClick={() => setCreateOpen(true)}>
              <AdminMessage id="Add tax provider" />
            </Button>
          )}
        </CardHeader>
        <CardContent className="grid gap-4">
          {providersQuery.error ? (
            <div className="flex flex-wrap items-center justify-between gap-2 text-sm text-destructive">
              <span>{text(errorText(providersQuery.error).text)}</span>
              <Button
                size="sm"
                variant="outline"
                disabled={providersQuery.isFetching}
                onClick={() => void providersQuery.refetch()}
              >
                <AdminMessage id="Retry" />
              </Button>
            </div>
          ) : (
            <DataTable
              columns={columns}
              data={providers}
              loading={providersQuery.isPending}
              emptyMessage={text("No external tax providers configured yet.")}
            />
          )}
        </CardContent>
      </Card>

      {canEditConfig && (
        <>
          <TaxProviderDialog
            open={createOpen}
            onOpenChange={setCreateOpen}
            provider={null}
          />
          <TaxProviderDialog
            open={editingProvider !== null}
            onOpenChange={(open) => {
              if (!open) setEditingProvider(null)
            }}
            provider={editingProvider}
          />
        </>
      )}
    </div>
  )
}

function MerchantTaxConfigCard({
  configuration,
  edits,
}: {
  configuration: MerchantConfigurationState
  edits: boolean
}) {
  const { id: adminId, text } = useAdminUI()
  const edit = useConfigurationEdit(configuration)
  const tax = configuration.tax

  const [mode, setMode] = React.useState<TaxMode>(tax?.mode ?? "none")
  const [behavior, setBehavior] = React.useState<TaxBehavior>(
    tax?.default_behavior ?? "exclusive"
  )
  const [requireAddress, setRequireAddress] = React.useState<boolean>(
    Boolean(tax?.require_address)
  )
  const [fallback, setFallback] = React.useState<TaxFallback>(
    tax?.fallback_on_error ?? "fail_closed"
  )
  const [defaultTaxCode, setDefaultTaxCode] = React.useState<string>(
    tax?.default_tax_code ?? ""
  )
  const [saving, setSaving] = React.useState(false)

  const syncFromConfig = () => {
    setMode(tax?.mode ?? "none")
    setBehavior(tax?.default_behavior ?? "exclusive")
    setRequireAddress(Boolean(tax?.require_address))
    setFallback(tax?.fallback_on_error ?? "fail_closed")
    setDefaultTaxCode(tax?.default_tax_code ?? "")
  }

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault()
    if (saving) return
    setSaving(true)
    try {
      await edit.save(
        {
          tax: {
            mode,
            default_behavior: behavior,
            require_address: requireAddress,
            fallback_on_error: fallback,
            ...(defaultTaxCode.trim()
              ? { default_tax_code: defaultTaxCode.trim() }
              : {}),
          },
        },
        "Tax settings saved",
        "Save tax settings"
      )
    } finally {
      setSaving(false)
    }
  }

  return (
    <Card>
      <CardHeader className="flex flex-row flex-wrap items-start justify-between gap-4">
        <div className="grid gap-1">
          <CardTitle>
            <AdminMessage id="Merchant tax settings" />
          </CardTitle>
          <CardDescription>
            <AdminMessage id="Controls how checkouts, invoices, and renewals calculate tax." />
          </CardDescription>
        </div>
        <EditActions
          edits={edits}
          editing={edit.editing}
          form={adminId("tax-settings-form")}
          saving={saving}
          onEdit={() => {
            syncFromConfig()
            edit.open()
          }}
          onCancel={edit.close}
        />
      </CardHeader>
      <CardContent>
        {edit.editing ? (
          <form
            id={adminId("tax-settings-form")}
            onSubmit={handleSubmit}
            className="grid gap-4"
          >
            <SettingEditField label={text("Tax mode")} id="tax-mode">
              <select
                id={adminId("tax-mode")}
                className="h-9 w-full max-w-xs rounded-md border bg-background px-2 text-sm"
                value={mode}
                onChange={(e) => setMode(e.target.value as TaxMode)}
              >
                <option value="none">{text("Disabled (none)")}</option>
                <option value="external">{text("External provider")}</option>
              </select>
            </SettingEditField>

            <SettingEditField
              label={text("Default behavior")}
              id="tax-behavior"
            >
              <select
                id={adminId("tax-behavior")}
                className="h-9 w-full max-w-xs rounded-md border bg-background px-2 text-sm"
                value={behavior}
                onChange={(e) => setBehavior(e.target.value as TaxBehavior)}
              >
                <option value="exclusive">{text("Exclusive")}</option>
                <option value="inclusive">{text("Inclusive")}</option>
              </select>
            </SettingEditField>

            <SettingEditField
              label={text("Require address")}
              id="tax-require-address"
            >
              <div className="flex items-center gap-2">
                <Switch
                  id={adminId("tax-require-address")}
                  checked={requireAddress}
                  onCheckedChange={setRequireAddress}
                />
                <span className="text-xs text-muted-foreground">
                  <AdminMessage id="Refuse checkout when no tax address is provided while tax mode is active." />
                </span>
              </div>
            </SettingEditField>

            {mode === "external" && (
              <SettingEditField
                label={text("Fallback on error")}
                id="tax-fallback"
              >
                <select
                  id={adminId("tax-fallback")}
                  className="h-9 w-full max-w-xs rounded-md border bg-background px-2 text-sm"
                  value={fallback}
                  onChange={(e) => setFallback(e.target.value as TaxFallback)}
                >
                  <option value="fail_closed">
                    {text("Fail closed (refuse checkout)")}
                  </option>
                  <option value="zero">{text("Zero tax fallback")}</option>
                </select>
              </SettingEditField>
            )}

            <SettingEditField
              label={text("Default tax code")}
              id="tax-default-code"
            >
              <Input
                id={adminId("tax-default-code")}
                className="max-w-xs"
                value={defaultTaxCode}
                onChange={(e) => setDefaultTaxCode(e.target.value)}
                placeholder="txcd_10103001"
              />
            </SettingEditField>
          </form>
        ) : (
          <dl className="grid gap-4">
            <SettingDetail
              label={text("Tax mode")}
              value={text(taxModeLabel(tax?.mode ?? "none"))}
            />
            <SettingDetail
              label={text("Default behavior")}
              value={
                (tax?.default_behavior ?? "exclusive") === "inclusive"
                  ? text("Inclusive")
                  : text("Exclusive")
              }
            />
            <SettingDetail
              label={text("Require address")}
              value={tax?.require_address ? text("Yes") : text("No")}
            />
            {tax?.mode === "external" && (
              <SettingDetail
                label={text("Fallback on error")}
                value={
                  tax.fallback_on_error === "zero"
                    ? text("Zero tax fallback")
                    : text("Fail closed")
                }
              />
            )}
            <SettingDetail
              label={text("Default tax code")}
              value={tax?.default_tax_code || undefined}
            />
          </dl>
        )}
      </CardContent>
    </Card>
  )
}

function TaxProviderDialog({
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

export function buildTaxProviderRequest({
  provider,
  providerKey,
  kind,
  environment,
  endpointUrl,
  defaultProductId,
  ipResolution = "off",
  apiKey,
  companyCode = "",
  accountId = "",
  licenseKey = "",
  originCountry = "",
  originState = "",
  originPostalCode = "",
  originCity = "",
  originLine1 = "",
  originLine2 = "",
  active,
  archived,
}: {
  provider: TaxProviderConfig | null
  providerKey: string
  kind: TaxProviderKind
  environment: TaxProviderEnvironment
  endpointUrl: string
  defaultProductId: string
  ipResolution?: NumeralIPResolution
  apiKey: string
  companyCode?: string
  accountId?: string
  licenseKey?: string
  originCountry?: string
  originState?: string
  originPostalCode?: string
  originCity?: string
  originLine1?: string
  originLine2?: string
  active: boolean
  archived: boolean
}): { key: string; body: SetTaxProviderParams } | { error: string } {
  const isEdit = provider !== null
  const effectiveKind: TaxProviderKind = provider ? provider.kind : kind
  const validationError = validateTaxProviderDraft({
    isEdit,
    providerKey,
    kind: effectiveKind,
    environment,
    endpointUrl,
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
  })
  if (validationError) {
    return { error: validationError }
  }
  const cleanKey = providerKey.trim().toLowerCase()
  let settings: Record<string, unknown>
  let credentials: Record<string, string> | undefined
  if (effectiveKind === "avalara") {
    const cleanCountry = originCountry.trim().toUpperCase()
    const cleanState = originState.trim()
    const cleanPostal = originPostalCode.trim()
    const cleanCity = originCity.trim()
    const cleanLine1 = originLine1.trim()
    const cleanLine2 = originLine2.trim()
    const hasOrigin = Boolean(
      cleanCountry ||
      cleanState ||
      cleanPostal ||
      cleanCity ||
      cleanLine1 ||
      cleanLine2
    )
    settings = {
      ...(provider?.settings ?? {}),
      company_code: companyCode.trim(),
    }
    if (hasOrigin) {
      settings.origin_address = {
        country: cleanCountry,
        ...(cleanState ? { state: cleanState } : {}),
        ...(cleanPostal ? { postal_code: cleanPostal } : {}),
        ...(cleanCity ? { city: cleanCity } : {}),
        ...(cleanLine1 ? { line1: cleanLine1 } : {}),
        ...(cleanLine2 ? { line2: cleanLine2 } : {}),
      }
    } else {
      delete settings.origin_address
    }
    const nextCreds: Record<string, string> = {}
    if (accountId.trim()) nextCreds.account_id = accountId.trim()
    if (licenseKey.trim()) nextCreds.license_key = licenseKey.trim()
    if (Object.keys(nextCreds).length > 0) {
      credentials = nextCreds
    }
  } else if (effectiveKind === "anrok" || effectiveKind === "sphere") {
    const cleanProductId = defaultProductId.trim()
    settings = cleanProductId ? { default_product_id: cleanProductId } : {}
    if (apiKey.trim()) {
      credentials = { api_key: apiKey.trim() }
    }
  } else if (effectiveKind === "numeral") {
    settings = { ip_resolution: normalizeNumeralIPResolution(ipResolution) }
    if (apiKey.trim()) {
      credentials = { api_key: apiKey.trim() }
    }
  } else {
    settings = {
      ...(provider?.settings ?? {}),
      endpoint_url: endpointUrl.trim(),
    }
    if (apiKey.trim()) {
      credentials = { api_key: apiKey.trim() }
    }
  }
  return {
    key: cleanKey,
    body: {
      expected_revision: provider ? provider.revision : 0,
      kind: effectiveKind,
      environment,
      settings,
      active: archived ? false : active,
      archived,
      ...(credentials ? { credentials } : {}),
    },
  }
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
  const { adminMutations, toast, toastApiError, toastStaleEdit } =
    useAdminServices()
  const { id: adminId, text } = useAdminUI()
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
      setError(text(built.error))
      return
    }

    try {
      await mutation.mutateAsync(built)
      toast.success(
        isEdit ? text("Tax provider updated") : text("Tax provider configured")
      )
      onClose()
    } catch (err) {
      if (err instanceof ApiError && err.revisionMismatch) {
        toastStaleEdit(
          provider ? `Tax provider ${provider.key}` : "Tax provider"
        )
        onClose()
        return
      }
      toastApiError(err, isEdit ? "Update tax provider" : "Add tax provider")
    }
  }

  const envOptions = environmentsForTaxProviderKind(kind)
  const apiKeyPlaceholder =
    isEdit && provider?.credentials?.api_key?.configured
      ? text("Leave blank to keep stored API key")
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
      <div className="grid gap-1.5">
        <Label htmlFor={adminId("tp-kind")}>
          <AdminMessage id="Provider" />
        </Label>
        <select
          id={adminId("tp-kind")}
          className="h-9 w-full rounded-md border bg-background px-2 text-sm disabled:opacity-60"
          value={kind}
          disabled={isEdit}
          onChange={(e) => handleKindChange(e.target.value as TaxProviderKind)}
        >
          <option value="http">{text("External HTTP")}</option>
          <option value="anrok">{text("Anrok")}</option>
          <option value="sphere">{text("Sphere")}</option>
          <option value="numeral">{text("Numeral")}</option>
          <option value="avalara">{text("Avalara AvaTax")}</option>
        </select>
      </div>

      <div className="grid gap-1.5">
        <Label htmlFor={adminId("tp-key")}>
          <AdminMessage id="Provider key" />
        </Label>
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
      </div>

      <div className="grid gap-1.5">
        <Label htmlFor={adminId("tp-env")}>
          <AdminMessage id="Environment" />
        </Label>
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
              {text(opt.label)}
            </option>
          ))}
        </select>
      </div>

      {kind === "avalara" ? (
        <>
          <div className="grid gap-1.5">
            <Label htmlFor={adminId("tp-company-code")}>
              <AdminMessage id="Company code" />
            </Label>
            <Input
              id={adminId("tp-company-code")}
              value={companyCode}
              onChange={(e) => setCompanyCode(e.target.value)}
              placeholder="DEFAULT"
              required
            />
          </div>

          <div className="grid gap-1.5">
            <Label htmlFor={adminId("tp-account-id")}>
              <AdminMessage id="Account ID (write-only)" />
            </Label>
            <Input
              id={adminId("tp-account-id")}
              type="password"
              autoComplete="new-password"
              value={accountId}
              onChange={(e) => setAccountId(e.target.value)}
              required={!isEdit}
              placeholder={
                isEdit && provider?.credentials?.account_id?.configured
                  ? text("Leave blank to keep stored Account ID")
                  : "2000123456"
              }
            />
          </div>

          <div className="grid gap-1.5">
            <Label htmlFor={adminId("tp-license-key")}>
              <AdminMessage id="License key (write-only)" />
            </Label>
            <Input
              id={adminId("tp-license-key")}
              type="password"
              autoComplete="new-password"
              value={licenseKey}
              onChange={(e) => setLicenseKey(e.target.value)}
              required={!isEdit}
              placeholder={
                isEdit && provider?.credentials?.license_key?.configured
                  ? text("Leave blank to keep stored License key")
                  : "1A2B3C4D5E6F7G8H"
              }
            />
          </div>

          <fieldset className="grid gap-3 rounded-md border p-3">
            <legend className="px-1 text-xs font-medium text-muted-foreground">
              <AdminMessage id="Origin address (optional shipFrom)" />
            </legend>
            <div className="grid grid-cols-2 gap-3">
              <div className="grid gap-1.5">
                <Label htmlFor={adminId("tp-origin-country")}>
                  <AdminMessage id="Country (ISO-2)" />
                </Label>
                <Input
                  id={adminId("tp-origin-country")}
                  value={originCountry}
                  onChange={(e) => setOriginCountry(e.target.value)}
                  placeholder="US"
                  maxLength={2}
                />
              </div>
              <div className="grid gap-1.5">
                <Label htmlFor={adminId("tp-origin-state")}>
                  <AdminMessage id="State / region" />
                </Label>
                <Input
                  id={adminId("tp-origin-state")}
                  value={originState}
                  onChange={(e) => setOriginState(e.target.value)}
                  placeholder="CA"
                />
              </div>
            </div>
            <div className="grid grid-cols-2 gap-3">
              <div className="grid gap-1.5">
                <Label htmlFor={adminId("tp-origin-postal")}>
                  <AdminMessage id="Postal code" />
                </Label>
                <Input
                  id={adminId("tp-origin-postal")}
                  value={originPostalCode}
                  onChange={(e) => setOriginPostalCode(e.target.value)}
                  placeholder="94105"
                />
              </div>
              <div className="grid gap-1.5">
                <Label htmlFor={adminId("tp-origin-city")}>
                  <AdminMessage id="City" />
                </Label>
                <Input
                  id={adminId("tp-origin-city")}
                  value={originCity}
                  onChange={(e) => setOriginCity(e.target.value)}
                  placeholder="San Francisco"
                />
              </div>
            </div>
            <div className="grid gap-1.5">
              <Label htmlFor={adminId("tp-origin-line1")}>
                <AdminMessage id="Address line 1" />
              </Label>
              <Input
                id={adminId("tp-origin-line1")}
                value={originLine1}
                onChange={(e) => setOriginLine1(e.target.value)}
                placeholder="100 Market St"
              />
            </div>
            <div className="grid gap-1.5">
              <Label htmlFor={adminId("tp-origin-line2")}>
                <AdminMessage id="Address line 2" />
              </Label>
              <Input
                id={adminId("tp-origin-line2")}
                value={originLine2}
                onChange={(e) => setOriginLine2(e.target.value)}
                placeholder="Suite 400"
              />
            </div>
          </fieldset>
        </>
      ) : (
        <>
          {kind === "anrok" ? (
            <div className="grid gap-1.5">
              <Label htmlFor={adminId("tp-default-product-id")}>
                <AdminMessage id="Default product ID (optional)" />
              </Label>
              <Input
                id={adminId("tp-default-product-id")}
                value={defaultProductId}
                onChange={(e) => setDefaultProductId(e.target.value)}
                maxLength={128}
                placeholder="saas-default"
              />
              <span className="text-xs text-muted-foreground">
                <AdminMessage id="Optional Anrok productExternalId fallback when a product has no tax code or key." />
              </span>
            </div>
          ) : kind === "sphere" ? (
            <div className="grid gap-1.5">
              <Label htmlFor={adminId("tp-default-product-id")}>
                <AdminMessage id="Default product ID (optional)" />
              </Label>
              <Input
                id={adminId("tp-default-product-id")}
                value={defaultProductId}
                onChange={(e) => setDefaultProductId(e.target.value)}
                maxLength={255}
                placeholder="prod_..."
              />
              <span className="text-xs text-muted-foreground">
                <AdminMessage id="Fallback Sphere product ID used when a line has neither a tax code nor product key." />
              </span>
            </div>
          ) : kind === "numeral" ? (
            <div className="grid gap-1.5">
              <Label htmlFor={adminId("tp-ip-resolution")}>
                <AdminMessage id="IP resolution" />
              </Label>
              <select
                id={adminId("tp-ip-resolution")}
                className="h-9 w-full rounded-md border bg-background px-2 text-sm"
                value={ipResolution}
                onChange={(e) =>
                  setIPResolution(e.target.value as NumeralIPResolution)
                }
              >
                <option value="off">{text("Off (address only)")}</option>
                <option value="lenient">
                  {text("Lenient (fallback to IP)")}
                </option>
                <option value="strict">
                  {text("Strict (IP when incomplete)")}
                </option>
              </select>
            </div>
          ) : (
            <div className="grid gap-1.5">
              <Label htmlFor={adminId("tp-endpoint")}>
                <AdminMessage id="HTTPS endpoint URL" />
              </Label>
              <Input
                id={adminId("tp-endpoint")}
                value={endpointUrl}
                onChange={(e) => setEndpointUrl(e.target.value)}
                placeholder="https://tax-bridge.example.com"
                required
              />
            </div>
          )}

          <div className="grid gap-1.5">
            <Label htmlFor={adminId("tp-api-key")}>
              <AdminMessage id="API key (write-only)" />
            </Label>
            <Input
              id={adminId("tp-api-key")}
              type="password"
              autoComplete="new-password"
              value={apiKey}
              onChange={(e) => setApiKey(e.target.value)}
              required={!isEdit}
              placeholder={apiKeyPlaceholder}
            />
          </div>
        </>
      )}

      <div className="flex items-center justify-between gap-2">
        <Label htmlFor={adminId("tp-active")}>
          <AdminMessage id="Active for new tax calculations" />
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
            <Label htmlFor={adminId("tp-archived")}>
              <AdminMessage id="Archived" />
            </Label>
            <span className="text-xs text-muted-foreground">
              <AdminMessage id="Stops new calculations while keeping Vault credentials for historical commit and reversal jobs." />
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
          <AdminMessage
            id={isEdit ? "Edit tax provider" : "Add tax provider"}
          />
        </DialogTitle>
        <DialogDescription>
          <AdminMessage id="Credentials are stored write-only in Vault and never echoed back." />
        </DialogDescription>
      </DialogHeader>
      <TaxProviderForm
        provider={provider}
        onClose={onClose}
        onPendingChange={setPending}
      />
      <DialogFooter>
        <Button type="button" variant="outline" onClick={onClose}>
          <AdminMessage id="Cancel" />
        </Button>
        <Button
          type="submit"
          form={adminId("tax-provider-form")}
          disabled={pending}
        >
          <AdminMessage id={isEdit ? "Save" : "Add tax provider"} />
        </Button>
      </DialogFooter>
    </DialogContent>
  )
}
