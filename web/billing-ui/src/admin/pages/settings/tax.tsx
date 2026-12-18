import * as React from "react"
import { useQuery } from "@tanstack/react-query"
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
import { Skeleton } from "#orba/components/ui/skeleton"
import { useAdminServices } from "#orba/context"
import {
  useMerchantConfig,
  useMerchantConfigEdits,
} from "#orba/lib/capabilities"
import { errorText } from "#orba/lib/error-text"
import type { TaxProviderConfig } from "#orck/wire"

import { ReadOnlyNotice, RefusedRevisionNotice } from "./setting-fields"
import { MerchantTaxConfigCard } from "./tax-config-card"
import {
  providerConfiguration,
  providerCredentialsConfigured,
  providerKindLabel,
  providerStatus,
  type TaxMode,
} from "./tax-model"
import { TaxProviderDialog } from "./tax-provider-form"

export {
  buildTaxProviderRequest,
  environmentsForTaxProviderKind,
  normalizeNumeralIPResolution,
  providerConfiguration,
  providerEndpointSummary,
  providerKindLabel,
  validateTaxProviderDraft,
} from "./tax-model"
export { TaxProviderForm } from "./tax-provider-form"

export function TaxSettingsPage() {
  return useMerchantConfig() ? <TaxSettingsView /> : null
}

function TaxSettingsView() {
  const { adminQueries } = useAdminServices()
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
          <Badge variant="outline">Configured</Badge>
        ) : (
          <Badge variant="secondary">Not set</Badge>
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
                  Edit
                </Button>
              </div>
            ),
          } satisfies ColumnDef<TaxProviderConfig, unknown>,
        ]
      : []),
  ]

  return (
    <div className="grid gap-6">
      <h1 className="text-2xl font-semibold tracking-tight">Tax</h1>
      {!canEditConfig && <ReadOnlyNotice />}
      <RefusedRevisionNotice />

      {configQuery.error ? (
        <Card>
          <CardContent className="flex flex-wrap items-center justify-between gap-2 pt-6 text-sm text-destructive">
            <span>{errorText(configQuery.error).text}</span>
            <Button
              size="sm"
              variant="outline"
              disabled={configQuery.isFetching}
              onClick={() => void configQuery.refetch()}
            >
              Retry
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
          <div className="grid min-w-0 flex-1 gap-1">
            <CardTitle>External tax providers</CardTitle>
            <CardDescription>
              {configLoading ? (
                <Skeleton className="h-4 w-80" />
              ) : taxMode === "external" ? (
                "Per-merchant external tax providers stored in Vault. At most one non-archived provider may be active; archived keys remain available for historical commit and reversal jobs."
              ) : (
                "Configure an external tax remittance provider (such as Anrok, Sphere, Numeral, or Avalara AvaTax) and enable External provider mode above to calculate, commit, and reverse tax."
              )}
            </CardDescription>
          </div>
          {canEditConfig && (
            <Button type="button" size="sm" onClick={() => setCreateOpen(true)}>
              Add tax provider
            </Button>
          )}
        </CardHeader>
        <CardContent className="grid gap-4">
          {providersQuery.error ? (
            <div className="flex flex-wrap items-center justify-between gap-2 text-sm text-destructive">
              <span>{errorText(providersQuery.error).text}</span>
              <Button
                size="sm"
                variant="outline"
                disabled={providersQuery.isFetching}
                onClick={() => void providersQuery.refetch()}
              >
                Retry
              </Button>
            </div>
          ) : (
            <DataTable
              columns={columns}
              data={providers}
              loading={providersQuery.isPending}
              emptyMessage="No external tax providers configured yet."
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
