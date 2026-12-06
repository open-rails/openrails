import { AdminMessage, useAdminUI } from "#orba/ui-context"
import { useAdminServices } from "#orba/context"
import * as React from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import type { ColumnDef } from "@tanstack/react-table"
import { useSearchParams } from "#orba/router"

import { CursorPager } from "#orba/components/cursor-pager"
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
import { Switch } from "#orba/components/ui/switch"
import {
  useMerchantConfig,
  useMerchantConfigEdits,
  useMerchantConfigUpdates,
} from "#orba/lib/capabilities"
import { useUrlCursor } from "#orba/lib/cursor-pages"
import { DIALOG_FORM } from "#orba/lib/dialog-width"
import { errorText } from "#orba/lib/error-text"
import { formatDate, shortId } from "#orba/lib/format"
import type {
  CreateTaxRateParams,
  MerchantConfigurationState,
  TaxRate,
  TaxSettings,
  UpdateTaxRateParams,
} from "@openrails/billing-ui/wire"
import { useConfigurationEdit } from "./configuration-edit"
import {
  EditActions,
  ReadOnlyNotice,
  SettingDetail,
  SettingEditField,
} from "./setting-fields"

type TaxType = TaxRate["tax_type"]
type TaxMode = NonNullable<TaxSettings["mode"]>
type TaxBehavior = NonNullable<TaxSettings["default_behavior"]>
type TaxFallback = NonNullable<TaxSettings["fallback_on_error"]>
type ActiveFilter = "" | "true" | "false"

const TAX_TYPES: { value: TaxType; label: string }[] = [
  { value: "sales_tax", label: "Sales tax" },
  { value: "vat", label: "VAT" },
  { value: "gst", label: "GST" },
  { value: "hst", label: "HST" },
  { value: "pst", label: "PST" },
  { value: "qst", label: "QST" },
  { value: "other", label: "Other" },
]

function taxTypeLabel(type: TaxType): string {
  return TAX_TYPES.find((t) => t.value === type)?.label ?? type
}

function taxModeLabel(mode: TaxMode): string {
  switch (mode) {
    case "manual":
      return "Manual rates"
    case "external":
      return "External calculator"
    default:
      return "Disabled (none)"
  }
}

// rate_ppm is parts per million (0..1_000_000): 88_750 -> "8.875%", 200_000 -> "20%".
function formatRatePpm(ppm: number): string {
  const whole = Math.floor(ppm / 10000)
  const frac = ppm % 10000
  if (frac === 0) return `${whole}%`
  return `${whole}.${String(frac).padStart(4, "0").replace(/0+$/, "")}%`
}

function parsePercentToPpm(input: string): number | null {
  const trimmed = input.trim()
  const match = /^(\d{1,3})(?:\.(\d{1,4}))?$/.exec(trimmed)
  if (!match) return null
  const ppm =
    Number(match[1]) * 10000 + Number((match[2] ?? "").padEnd(4, "0"))
  return ppm >= 0 && ppm <= 1000000 ? ppm : null
}

function formatScope(rate: TaxRate): string {
  const parts = [rate.country]
  if (rate.state) parts.push(rate.state)
  if (rate.postal_code_prefix) parts.push(`${rate.postal_code_prefix}*`)
  return parts.join(" · ")
}

export function TaxSettingsPage() {
  return useMerchantConfig() ? <TaxSettingsView /> : null
}

function TaxSettingsView() {
  const { adminQueries, adminMutations, toast, toastApiError } =
    useAdminServices()
  const { text } = useAdminUI()
  const canEditConfig = useMerchantConfigEdits()
  const canUpdateRates = useMerchantConfigUpdates()
  const queryClient = useQueryClient()

  const configQuery = useQuery(
    adminQueries.merchantConfiguration("Load tax settings")
  )

  const [params, setParams] = useSearchParams()
  const countryParam = (params.get("country") ?? "").toUpperCase()
  const rawActive = params.get("active") ?? ""
  const activeFilter: ActiveFilter =
    rawActive === "true" || rawActive === "false" ? rawActive : ""

  const paging = useUrlCursor(25)
  const ratesQuery = useQuery(
    adminQueries.taxRates(
      {
        country: countryParam || undefined,
        active:
          activeFilter === "true"
            ? true
            : activeFilter === "false"
              ? false
              : undefined,
      },
      paging.size,
      paging.cursor
    )
  )

  const [createOpen, setCreateOpen] = React.useState(false)
  const [editingRate, setEditingRate] = React.useState<TaxRate | null>(null)
  const updateRate = useMutation(adminMutations.updateTaxRate(queryClient))

  const handleToggleActive = async (rate: TaxRate, nextActive: boolean) => {
    try {
      await updateRate.mutateAsync({
        id: rate.id,
        body: { active: nextActive },
      })
      toast.success(
        nextActive
          ? `${rate.display_name} activated`
          : `${rate.display_name} deactivated`
      )
    } catch (err) {
      toastApiError(err, "Update tax rate")
    }
  }

  const taxMode: TaxMode = configQuery.data?.tax?.mode ?? "none"

  const columns: ColumnDef<TaxRate, unknown>[] = [
    {
      header: "Display name",
      cell: ({ row }) => (
        <div className="grid gap-0.5">
          <span className="font-medium">{row.original.display_name}</span>
          <span className="font-mono text-xs text-muted-foreground">
            {shortId(row.original.id, 16)}
          </span>
        </div>
      ),
    },
    {
      header: "Jurisdiction",
      cell: ({ row }) => row.original.jurisdiction || "—",
    },
    {
      header: "Scope",
      cell: ({ row }) => (
        <span className="font-mono text-xs">{formatScope(row.original)}</span>
      ),
    },
    {
      header: "Tax type",
      cell: ({ row }) => text(taxTypeLabel(row.original.tax_type)),
    },
    {
      header: "Rate",
      cell: ({ row }) => (
        <span className="font-medium tabular-nums">
          {formatRatePpm(row.original.rate_ppm)}
        </span>
      ),
    },
    {
      header: "Pricing",
      cell: ({ row }) => (
        <Badge variant="outline">
          <AdminMessage
            id={row.original.inclusive ? "Inclusive" : "Exclusive"}
          />
        </Badge>
      ),
    },
    {
      header: "Status",
      cell: ({ row }) => (
        <div className="flex items-center gap-2">
          <StatusBadge status={row.original.active ? "active" : "inactive"} />
          {canUpdateRates && (
            <Switch
              aria-label={`${row.original.display_name} active`}
              checked={row.original.active}
              disabled={updateRate.isPending}
              onCheckedChange={(checked) =>
                void handleToggleActive(row.original, checked)
              }
            />
          )}
        </div>
      ),
    },
    {
      header: "Updated",
      cell: ({ row }) => formatDate(row.original.updated_at),
    },
    ...(canUpdateRates
      ? [
          {
            header: "Actions",
            cell: ({ row }) => (
              <Button
                type="button"
                size="sm"
                variant="outline"
                onClick={() => setEditingRate(row.original)}
              >
                <AdminMessage id="Edit" />
              </Button>
            ),
          } satisfies ColumnDef<TaxRate, unknown>,
        ]
      : []),
  ]

  return (
    <div className="flex flex-col gap-6">
      <div>
        <h1 className="text-2xl font-semibold tracking-tight">
          <AdminMessage id="Tax" />
        </h1>
        <p className="text-sm text-muted-foreground">
          <AdminMessage id="Configure merchant tax calculation mode and manage manual jurisdiction tax rates." />
        </p>
      </div>

      <ReadOnlyNotice />

      {configQuery.error ? (
        <p role="alert" className="text-sm text-destructive">
          {errorText(configQuery.error).text}
        </p>
      ) : configQuery.data ? (
        <MerchantTaxConfigCard
          configuration={configQuery.data}
          edits={canEditConfig}
        />
      ) : (
        <p className="text-sm text-muted-foreground">
          <AdminMessage id="Loading…" />
        </p>
      )}

      <Card>
        <CardHeader className="flex flex-row flex-wrap items-start justify-between gap-4">
          <div className="grid gap-1">
            <CardTitle>
              <AdminMessage id="Manual tax rates" />
            </CardTitle>
            <CardDescription>
              <AdminMessage id="Evaluated by jurisdiction specificity (postal prefix, state, country) when tax mode is set to manual." />
            </CardDescription>
          </div>
          {canUpdateRates && (
            <Button type="button" onClick={() => setCreateOpen(true)}>
              <AdminMessage id="Create tax rate" />
            </Button>
          )}
        </CardHeader>
        <CardContent className="flex flex-col gap-4">
          {configQuery.data && taxMode !== "manual" && (
            <p className="rounded-md border bg-muted/40 px-3 py-2 text-xs text-muted-foreground">
              <AdminMessage id="Manual tax rates are currently inactive because merchant tax mode is " />
              <span className="font-medium text-foreground">
                {text(taxModeLabel(taxMode))}
              </span>
              .
            </p>
          )}

          <TaxRatesFilterForm
            key={countryParam}
            country={countryParam}
            activeFilter={activeFilter}
            onApplyCountry={(nextCountry) => {
              const p = new URLSearchParams(params)
              if (nextCountry) p.set("country", nextCountry)
              else p.delete("country")
              p.delete("cursor")
              setParams(p, { replace: true, state: { cursors: {} } })
            }}
            onChangeActive={(nextActive) => {
              const p = new URLSearchParams(params)
              if (nextActive) p.set("active", nextActive)
              else p.delete("active")
              p.delete("cursor")
              setParams(p, { replace: true, state: { cursors: {} } })
            }}
            onClear={() =>
              setParams(new URLSearchParams(), {
                replace: true,
                state: { cursors: {} },
              })
            }
          />

          {ratesQuery.error ? (
            <p role="alert" className="text-sm text-destructive">
              {errorText(ratesQuery.error).text}
            </p>
          ) : (
            <>
              <DataTable
                columns={columns}
                data={ratesQuery.data?.data ?? []}
                loading={ratesQuery.isPending}
                emptyMessage="No tax rates match these filters."
              />
              <CursorPager
                pages={paging}
                rows={ratesQuery.data?.data?.length ?? 0}
                nextCursor={ratesQuery.data?.next_cursor}
                busy={ratesQuery.isFetching}
              />
            </>
          )}
        </CardContent>
      </Card>

      {canUpdateRates && (
        <>
          <CreateTaxRateDialog
            open={createOpen}
            onOpenChange={setCreateOpen}
          />
          <EditTaxRateDialog
            rate={editingRate}
            onClose={() => setEditingRate(null)}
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
                <option value="manual">{text("Manual rates")}</option>
                <option value="external">{text("External calculator")}</option>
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

function CreateTaxRateDialog({
  open,
  onOpenChange,
}: {
  open: boolean
  onOpenChange: (open: boolean) => void
}) {
  const { adminMutations, toast } = useAdminServices()
  const { id: adminId, text } = useAdminUI()
  const queryClient = useQueryClient()
  const mutation = useMutation(adminMutations.createTaxRate(queryClient))

  const [displayName, setDisplayName] = React.useState("")
  const [jurisdiction, setJurisdiction] = React.useState("")
  const [country, setCountry] = React.useState("US")
  const [stateCode, setStateCode] = React.useState("")
  const [postalPrefix, setPostalPrefix] = React.useState("")
  const [taxType, setTaxType] = React.useState<TaxType>("sales_tax")
  const [ratePercent, setRatePercent] = React.useState("")
  const [inclusive, setInclusive] = React.useState(false)
  const [active, setActive] = React.useState(true)
  const [error, setError] = React.useState<string | null>(null)

  const submittingRef = React.useRef(false)
  const idempotencyRef = React.useRef<{ payload: string; key: string } | null>(
    null
  )

  const reset = () => {
    setDisplayName("")
    setJurisdiction("")
    setCountry("US")
    setStateCode("")
    setPostalPrefix("")
    setTaxType("sales_tax")
    setRatePercent("")
    setInclusive(false)
    setActive(true)
    setError(null)
    idempotencyRef.current = null
  }

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault()
    if (submittingRef.current || mutation.isPending) return
    setError(null)

    const trimmedName = displayName.trim()
    if (!trimmedName) {
      setError("Enter a display name.")
      return
    }
    const isoCountry = country.trim().toUpperCase()
    if (!/^[A-Z]{2}$/.test(isoCountry)) {
      setError("Enter a 2-letter ISO country code (e.g. US, DE).")
      return
    }
    const ppm = parsePercentToPpm(ratePercent)
    if (ppm === null) {
      setError("Enter a percentage between 0 and 100 (up to 4 decimals).")
      return
    }

    const body: CreateTaxRateParams = {
      display_name: trimmedName,
      country: isoCountry,
      tax_type: taxType,
      rate_ppm: ppm,
      inclusive,
      active,
      ...(jurisdiction.trim() ? { jurisdiction: jurisdiction.trim() } : {}),
      ...(stateCode.trim() ? { state: stateCode.trim().toUpperCase() } : {}),
      ...(postalPrefix.trim()
        ? { postal_code_prefix: postalPrefix.trim() }
        : {}),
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
      toast.success("Tax rate created")
      reset()
      onOpenChange(false)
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
        if (!next && !mutation.isPending) {
          reset()
          onOpenChange(false)
        }
      }}
    >
      <DialogContent className={DIALOG_FORM}>
        <DialogHeader>
          <DialogTitle>
            <AdminMessage id="Create tax rate" />
          </DialogTitle>
          <DialogDescription>
            <AdminMessage id="Jurisdiction, tax type, rate, and inclusive mode are immutable after creation." />
          </DialogDescription>
        </DialogHeader>
        <form onSubmit={handleSubmit} className="grid gap-4">
          <div className="grid gap-3 sm:grid-cols-2">
            <div className="grid gap-1.5">
              <Label htmlFor={adminId("create-tax-name")}>
                <AdminMessage id="Display name" />
              </Label>
              <Input
                id={adminId("create-tax-name")}
                value={displayName}
                onChange={(e) => setDisplayName(e.target.value)}
                placeholder="CA Sales Tax"
                required
              />
            </div>
            <div className="grid gap-1.5">
              <Label htmlFor={adminId("create-tax-jurisdiction")}>
                <AdminMessage id="Jurisdiction (optional)" />
              </Label>
              <Input
                id={adminId("create-tax-jurisdiction")}
                value={jurisdiction}
                onChange={(e) => setJurisdiction(e.target.value)}
                placeholder="California"
              />
            </div>
          </div>

          <div className="grid gap-3 sm:grid-cols-3">
            <div className="grid gap-1.5">
              <Label htmlFor={adminId("create-tax-country")}>
                <AdminMessage id="Country (ISO-2)" />
              </Label>
              <Input
                id={adminId("create-tax-country")}
                value={country}
                onChange={(e) => setCountry(e.target.value.toUpperCase())}
                maxLength={2}
                placeholder="US"
                className="font-mono uppercase"
                required
              />
            </div>
            <div className="grid gap-1.5">
              <Label htmlFor={adminId("create-tax-state")}>
                <AdminMessage id="State (optional)" />
              </Label>
              <Input
                id={adminId("create-tax-state")}
                value={stateCode}
                onChange={(e) => setStateCode(e.target.value.toUpperCase())}
                placeholder="CA"
                className="font-mono uppercase"
              />
            </div>
            <div className="grid gap-1.5">
              <Label htmlFor={adminId("create-tax-postal")}>
                <AdminMessage id="Postal prefix (opt.)" />
              </Label>
              <Input
                id={adminId("create-tax-postal")}
                value={postalPrefix}
                onChange={(e) => setPostalPrefix(e.target.value)}
                placeholder="941"
                className="font-mono"
              />
            </div>
          </div>

          <div className="grid gap-3 sm:grid-cols-2">
            <div className="grid gap-1.5">
              <Label htmlFor={adminId("create-tax-type")}>
                <AdminMessage id="Tax type" />
              </Label>
              <select
                id={adminId("create-tax-type")}
                className="h-9 rounded-md border bg-background px-2 text-sm"
                value={taxType}
                onChange={(e) => setTaxType(e.target.value as TaxType)}
              >
                {TAX_TYPES.map((t) => (
                  <option key={t.value} value={t.value}>
                    {text(t.label)}
                  </option>
                ))}
              </select>
            </div>
            <div className="grid gap-1.5">
              <Label htmlFor={adminId("create-tax-rate")}>
                <AdminMessage id="Rate (%)" />
              </Label>
              <Input
                id={adminId("create-tax-rate")}
                inputMode="decimal"
                value={ratePercent}
                onChange={(e) => setRatePercent(e.target.value)}
                placeholder="8.875"
                required
              />
            </div>
          </div>

          <div className="flex flex-wrap gap-5 text-sm">
            <label className="flex items-center gap-2">
              <input
                type="checkbox"
                checked={inclusive}
                onChange={(e) => setInclusive(e.target.checked)}
              />
              <AdminMessage id="Tax inclusive" />
            </label>
            <label className="flex items-center gap-2">
              <input
                type="checkbox"
                checked={active}
                onChange={(e) => setActive(e.target.checked)}
              />
              <AdminMessage id="Active" />
            </label>
          </div>

          {error && (
            <p role="alert" className="text-sm text-destructive">
              {error}
            </p>
          )}

          <DialogFooter>
            <Button
              type="button"
              variant="outline"
              disabled={mutation.isPending}
              onClick={() => {
                reset()
                onOpenChange(false)
              }}
            >
              <AdminMessage id="Cancel" />
            </Button>
            <Button type="submit" disabled={mutation.isPending}>
              {mutation.isPending ? text("Saving…") : text("Create tax rate")}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}

function TaxRatesFilterForm({
  country,
  activeFilter,
  onApplyCountry,
  onChangeActive,
  onClear,
}: {
  country: string
  activeFilter: ActiveFilter
  onApplyCountry: (nextCountry: string) => void
  onChangeActive: (nextActive: string) => void
  onClear: () => void
}) {
  const { id: adminId, text } = useAdminUI()
  const [countryDraft, setCountryDraft] = React.useState(country)

  return (
    <form
      className="flex flex-wrap items-end gap-3"
      onSubmit={(e) => {
        e.preventDefault()
        onApplyCountry(countryDraft.trim().toUpperCase())
      }}
    >
      <div className="grid gap-1.5">
        <Label htmlFor={adminId("tax-filter-country")}>
          <AdminMessage id="Country (ISO-2)" />
        </Label>
        <Input
          id={adminId("tax-filter-country")}
          value={countryDraft}
          onChange={(e) => setCountryDraft(e.target.value.toUpperCase())}
          placeholder="US"
          maxLength={2}
          className="w-28 font-mono uppercase"
        />
      </div>
      <div className="grid gap-1.5">
        <Label htmlFor={adminId("tax-filter-active")}>
          <AdminMessage id="Status" />
        </Label>
        <select
          id={adminId("tax-filter-active")}
          className="h-9 rounded-md border bg-background px-2 text-sm"
          value={activeFilter}
          onChange={(e) => onChangeActive(e.target.value)}
        >
          <option value="">{text("All statuses")}</option>
          <option value="true">{text("Active")}</option>
          <option value="false">{text("Inactive")}</option>
        </select>
      </div>
      <Button type="submit" size="sm" variant="outline">
        <AdminMessage id="Apply filters" />
      </Button>
      {(country || activeFilter) && (
        <Button type="button" size="sm" variant="ghost" onClick={onClear}>
          <AdminMessage id="Clear filters" />
        </Button>
      )}
    </form>
  )
}

function EditTaxRateDialog({
  rate,
  onClose,
}: {
  rate: TaxRate | null
  onClose: () => void
}) {
  const busyRef = React.useRef(false)
  return (
    <Dialog
      open={rate !== null}
      onOpenChange={(open) => {
        if (!open && !busyRef.current) onClose()
      }}
    >
      {rate && (
        <EditTaxRateDialogContent
          key={`${rate.id}:${rate.updated_at}`}
          rate={rate}
          busyRef={busyRef}
          onClose={onClose}
        />
      )}
    </Dialog>
  )
}

function EditTaxRateDialogContent({
  rate,
  busyRef,
  onClose,
}: {
  rate: TaxRate
  busyRef: React.MutableRefObject<boolean>
  onClose: () => void
}) {
  const { adminMutations, toast } = useAdminServices()
  const { id: adminId, text } = useAdminUI()
  const queryClient = useQueryClient()
  const mutation = useMutation(adminMutations.updateTaxRate(queryClient))

  const [displayName, setDisplayName] = React.useState(rate.display_name)
  const [active, setActive] = React.useState(rate.active)
  const [error, setError] = React.useState<string | null>(null)

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault()
    if (busyRef.current || mutation.isPending) return
    setError(null)

    const trimmed = displayName.trim()
    if (!trimmed) {
      setError("Enter a display name.")
      return
    }

    const body: UpdateTaxRateParams = {
      display_name: trimmed,
      active,
    }

    busyRef.current = true
    try {
      await mutation.mutateAsync({ id: rate.id, body })
      toast.success("Tax rate updated")
      onClose()
    } catch (err) {
      setError(errorText(err).text)
    } finally {
      busyRef.current = false
    }
  }

  return (
    <DialogContent className={DIALOG_FORM}>
      <DialogHeader>
        <DialogTitle>
          <AdminMessage id="Edit tax rate" />
        </DialogTitle>
        <DialogDescription>
          {`${formatScope(rate)} · ${taxTypeLabel(rate.tax_type)} · ${formatRatePpm(rate.rate_ppm)} (${rate.inclusive ? "inclusive" : "exclusive"})`}
        </DialogDescription>
      </DialogHeader>
      <form onSubmit={handleSubmit} className="grid gap-4">
        <div className="grid gap-1.5">
          <Label htmlFor={adminId("edit-tax-name")}>
            <AdminMessage id="Display name" />
          </Label>
          <Input
            id={adminId("edit-tax-name")}
            value={displayName}
            onChange={(e) => setDisplayName(e.target.value)}
            required
          />
        </div>
        <label className="flex items-center gap-2 text-sm">
          <input
            type="checkbox"
            checked={active}
            onChange={(e) => setActive(e.target.checked)}
          />
          <AdminMessage id="Active" />
        </label>
        {error && (
          <p role="alert" className="text-sm text-destructive">
            {error}
          </p>
        )}
        <DialogFooter>
          <Button
            type="button"
            variant="outline"
            disabled={mutation.isPending}
            onClick={onClose}
          >
            <AdminMessage id="Cancel" />
          </Button>
          <Button type="submit" disabled={mutation.isPending}>
            {mutation.isPending ? text("Saving…") : text("Save changes")}
          </Button>
        </DialogFooter>
      </form>
    </DialogContent>
  )
}
