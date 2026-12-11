import * as React from "react"

import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "#orba/components/ui/card"
import { Input } from "#orba/components/ui/input"
import { Switch } from "#orba/components/ui/switch"
import { useAdminUI } from "#orba/ui-context"
import type { MerchantConfigurationState } from "#orck/wire"

import { useConfigurationEdit } from "./configuration-edit"
import { EditActions, SettingDetail, SettingEditField } from "./setting-fields"
import {
  taxModeLabel,
  type TaxBehavior,
  type TaxFallback,
  type TaxMode,
} from "./tax-model"

export function MerchantTaxConfigCard({
  configuration,
  edits,
}: {
  configuration: MerchantConfigurationState
  edits: boolean
}) {
  const { id: adminId } = useAdminUI()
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
  const dirty =
    mode !== (tax?.mode ?? "none") ||
    behavior !== (tax?.default_behavior ?? "exclusive") ||
    requireAddress !== Boolean(tax?.require_address) ||
    fallback !== (tax?.fallback_on_error ?? "fail_closed") ||
    defaultTaxCode.trim() !== (tax?.default_tax_code ?? "")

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
          <CardTitle>Merchant tax settings</CardTitle>
          <CardDescription>
            Controls how checkouts, invoices, and renewals calculate tax.
          </CardDescription>
        </div>
        <EditActions
          edits={edits}
          editing={edit.editing}
          form={adminId("tax-settings-form")}
          saving={saving}
          canSave={dirty}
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
            <SettingEditField label="Tax mode" id="tax-mode">
              <select
                id={adminId("tax-mode")}
                className="h-9 w-full max-w-xs rounded-md border bg-background px-2 text-sm"
                value={mode}
                onChange={(e) => setMode(e.target.value as TaxMode)}
              >
                <option value="none">Disabled (none)</option>
                <option value="external">External provider</option>
              </select>
            </SettingEditField>

            <SettingEditField label="Default behavior" id="tax-behavior">
              <select
                id={adminId("tax-behavior")}
                className="h-9 w-full max-w-xs rounded-md border bg-background px-2 text-sm"
                value={behavior}
                onChange={(e) => setBehavior(e.target.value as TaxBehavior)}
              >
                <option value="exclusive">Exclusive</option>
                <option value="inclusive">Inclusive</option>
              </select>
            </SettingEditField>

            <SettingEditField label="Require address" id="tax-require-address">
              <div className="flex items-center gap-2">
                <Switch
                  id={adminId("tax-require-address")}
                  checked={requireAddress}
                  onCheckedChange={setRequireAddress}
                />
                <span className="text-xs text-muted-foreground">
                  Refuse checkout when no tax address is provided while tax mode
                  is active.
                </span>
              </div>
            </SettingEditField>

            {mode === "external" && (
              <SettingEditField label="Fallback on error" id="tax-fallback">
                <select
                  id={adminId("tax-fallback")}
                  className="h-9 w-full max-w-xs rounded-md border bg-background px-2 text-sm"
                  value={fallback}
                  onChange={(e) => setFallback(e.target.value as TaxFallback)}
                >
                  <option value="fail_closed">
                    Fail closed (refuse checkout)
                  </option>
                  <option value="zero">Zero tax fallback</option>
                </select>
              </SettingEditField>
            )}

            <SettingEditField label="Default tax code" id="tax-default-code">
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
              label="Tax mode"
              value={taxModeLabel(tax?.mode ?? "none")}
            />
            <SettingDetail
              label="Default behavior"
              value={
                (tax?.default_behavior ?? "exclusive") === "inclusive"
                  ? "Inclusive"
                  : "Exclusive"
              }
            />
            <SettingDetail
              label="Require address"
              value={tax?.require_address ? "Yes" : "No"}
            />
            {tax?.mode === "external" && (
              <SettingDetail
                label="Fallback on error"
                value={
                  tax.fallback_on_error === "zero"
                    ? "Zero tax fallback"
                    : "Fail closed"
                }
              />
            )}
            <SettingDetail
              label="Default tax code"
              value={tax?.default_tax_code || undefined}
            />
          </dl>
        )}
      </CardContent>
    </Card>
  )
}
