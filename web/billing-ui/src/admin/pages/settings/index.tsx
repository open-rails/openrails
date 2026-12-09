import { AdminMessage, useAdminUI } from "#orba/ui-context"
import { useAdminContext } from "#orba/context"
import { useAdminServices } from "#orba/context"
import * as React from "react"
import { Navigate, useSearchParams } from "#orba/router"

import { useForm } from "@tanstack/react-form"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"

import { Badge } from "#orba/components/ui/badge"
import { InfoPopover } from "#orba/components/info-popover"
import { TypedConfirmDialog } from "#orba/components/typed-confirm-dialog"
import { FormFieldErrors } from "#orba/components/form-field-errors"
import { useConfirm } from "#orba/lib/confirm"
import { Button } from "#orba/components/ui/button"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  DialogTrigger,
} from "#orba/components/ui/dialog"
import { Input } from "#orba/components/ui/input"
import { SecretInput } from "#orba/components/secret-input"
import { Label } from "#orba/components/ui/label"
import { Skeleton } from "#orba/components/ui/skeleton"
import { Switch } from "#orba/components/ui/switch"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "#orba/components/ui/select"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "#orba/components/ui/table"
import {
  Tabs,
  TabsContent,
  TabsList,
  TabsTrigger,
} from "#orba/components/ui/tabs"
import type {
  CCBillSubaccount,
  CCBillSubaccountParams,
  CardVault,
  CreatePSPParams,
  MerchantConfigurationState,
  PSP,
  PSPCredential,
  RailDefinition,
  SecretRing,
  UpdatePSPParams,
} from "#orck/wire"
import { formatDate } from "#orba/lib/format"
import { errorText } from "#orba/lib/error-text"
import { DIALOG_FORM } from "#orba/lib/dialog-width"

import { ApiError } from "#orba/lib/api/client"

import {
  settingsTab,
  useMerchantConfig,
  useMerchantConfigEdits,
  useSolanaRebillingArmed,
} from "#orba/lib/capabilities"
import { useConfigurationEdit } from "./configuration-edit"
import {
  RAIL_NAMES,
  cardStorageLabel,
  credentialLabel,
  environmentLabel,
  nmiTokenizationHint,
  pspAccount,
  pspStatus,
  pspSubtitle,
  railName,
  solanaPspCapabilityHint,
  takesNewPaymentsBlockedReason,
  toneClass,
  vaultEnvironmentClass,
} from "#orba/lib/psp-words"
import {
  RotatingSecretList,
  activeRetiringSecrets,
  earliestRetiringExpiry,
} from "#orba/components/rotating-secret-list"
import {
  EditActions,
  ReadOnlyNotice,
  SettingDetail,
  SettingEditField,
} from "./setting-fields"
import { CustodySettings, cardVaultSupportsRail } from "./custody"
import { UsageBillingTab, useUsageBillingShown } from "./usage-billing"
import { ControlsCard } from "./controls"
import {
  CCBILL_SUB_ACCOUNT_ADMIN_URL,
  CCBillDataLinkSetup,
  PSPWebhookSetup,
  generateWebhookToken,
  pspWebhookAccount,
  railSupportsWebhookSetup,
  type PSPWebhookAccount,
} from "./psp-webhook-setup"

// Base UI marks a tab's orientation with data-orientation, which tabs.tsx's
// data-horizontal indicator rules never match, so the indicator is placed here.
const LINE_TAB =
  "h-8 flex-none px-0 after:inset-x-0 after:bottom-0 after:h-0.5 after:bg-primary pointer-coarse:h-10"

export function SettingsPage() {
  const [params] = useSearchParams()
  if (params.get("tab") === "psps")
    return <Navigate to="/settings/psps" replace />
  return <SettingsPageView />
}

function SettingsPageView() {
  // The tab lives in the URL so a settings page can be linked to, and so the
  // back button steps through tabs the way it looks like it should.
  const [params, setParams] = useSearchParams()
  const config = useMerchantConfig()
  const hosted = useAdminContext().host.settingsTabs ?? []
  const usage = useUsageBillingShown()
  const values = [...(usage ? ["usage"] : []), ...hosted.map((h) => h.value)]
  const first = settingsTab(null, config, values)
  const tab = settingsTab(params.get("tab"), config, values)
  if (!config && !hosted.length)
    return (
      <p className="text-sm text-muted-foreground">
        <AdminMessage
          id={
            "Settings are the merchant's configuration; your role does not include it."
          }
        />
      </p>
    )

  const showTabs = usage || hosted.length > 0

  return (
    <Tabs
      value={tab}
      onValueChange={(next) => {
        const updated = new URLSearchParams(params)
        if (!next || next === first) updated.delete("tab")
        else updated.set("tab", next)
        setParams(updated)
      }}
      className="flex flex-col gap-4"
    >
      {showTabs && (
        <div className="overflow-x-auto">
          <TabsList
            variant="line"
            className="w-max min-w-full justify-start gap-6 rounded-none p-0"
          >
            {config && (
              <TabsTrigger value="merchant" className={LINE_TAB}>
                <AdminMessage id={"Merchant"} />
              </TabsTrigger>
            )}
            {usage && (
              <TabsTrigger value="usage" className={LINE_TAB}>
                <AdminMessage id={"Usage billing"} />
              </TabsTrigger>
            )}
            {hosted.map((h) => (
              <TabsTrigger key={h.value} value={h.value} className={LINE_TAB}>
                {h.title}
              </TabsTrigger>
            ))}
          </TabsList>
        </div>
      )}
      {config && (
        <TabsContent value="merchant">
          <MerchantSettingsTab />
        </TabsContent>
      )}
      {usage && (
        <TabsContent value="usage">
          <UsageBillingTab />
        </TabsContent>
      )}
      {hosted.map((h) => (
        <TabsContent key={h.value} value={h.value}>
          {h.element}
        </TabsContent>
      ))}
    </Tabs>
  )
}

export function PSPSettingsPage() {
  return useMerchantConfig() ? <PSPsTab /> : null
}

export function MerchantSettingsTab() {
  const { adminQueries } = useAdminServices()

  const { data } = useQuery(adminQueries.merchantConfiguration("Load settings"))
  const edits = useMerchantConfigEdits()
  if (!data)
    return (
      <p className="text-sm text-muted-foreground">
        <AdminMessage id={"Loading…"} />
      </p>
    )
  return (
    <div className="grid gap-10">
      <ReadOnlyNotice />
      <MerchantProfileForm configuration={data} edits={edits} />
      <RepriceNoticeWindowForm configuration={data} edits={edits} />
    </div>
  )
}

function MerchantProfileForm({
  configuration,
  edits,
}: {
  configuration: MerchantConfigurationState
  edits: boolean
}) {
  const { id: adminId, text: adminText } = useAdminUI()

  // The merchant's one name is the configuration's display_name.
  const profile = configuration.profile
  const current = () => ({
    displayName: configuration.display_name,
    fromEmail: profile?.from_email ?? "",
    supportURL: profile?.support_url ?? "",
    subscribeURL: profile?.subscribe_url ?? "",
    billingURL: profile?.billing_url ?? "",
    logoURL: profile?.logo_url ?? "",
  })
  const edit = useConfigurationEdit(configuration)
  const form = useForm({
    defaultValues: current(),
    onSubmit: ({ value }) =>
      edit.save(
        {
          display_name: value.displayName.trim(),
          profile: {
            from_email: value.fromEmail || undefined,
            support_url: value.supportURL || undefined,
            subscribe_url: value.subscribeURL || undefined,
            billing_url: value.billingURL || undefined,
            logo_url: value.logoURL || undefined,
          },
        },
        "Profile saved",
        "Save profile"
      ),
  })

  return (
    <section className="grid gap-5">
      <div className="flex flex-wrap items-start justify-between gap-4">
        <div className="grid gap-1">
          <h2 className="text-base font-semibold">
            <AdminMessage id={"Merchant profile"} />
          </h2>
          <p className="text-sm text-pretty text-muted-foreground">
            <AdminMessage
              id={
                "Customer-facing merchant details used on invoices and emails."
              }
            />
          </p>
        </div>
        <form.Subscribe
          selector={(state) => [state.canSubmit, state.isSubmitting]}
        >
          {([canSubmit, isSubmitting]) => (
            <EditActions
              edits={edits}
              editing={edit.editing}
              form={adminId("merchant-profile-form")}
              saving={isSubmitting}
              canSave={canSubmit}
              onEdit={() => {
                form.reset(current())
                edit.open()
              }}
              onCancel={edit.close}
            />
          )}
        </form.Subscribe>
      </div>

      {edit.editing ? (
        <form
          id={adminId("merchant-profile-form")}
          onSubmit={(event) => {
            event.preventDefault()
            event.stopPropagation()
            void form.handleSubmit()
          }}
          className="grid gap-4"
        >
          <form.Field
            name="displayName"
            validators={{
              onChange: ({ value }) =>
                value.trim() ? undefined : "Enter the merchant's name",
            }}
          >
            {(field) => (
              <SettingEditField label={adminText("Display name")} id={"s-name"}>
                <div className="grid gap-1.5">
                  <Input
                    id={adminId("s-name")}
                    value={field.state.value}
                    onBlur={field.handleBlur}
                    onChange={(event) => field.handleChange(event.target.value)}
                    autoComplete="organization"
                    aria-invalid={field.state.meta.errors.length > 0}
                  />
                  <FormFieldErrors errors={field.state.meta.errors} />
                </div>
              </SettingEditField>
            )}
          </form.Field>
          <form.Field name="fromEmail">
            {(field) => (
              <SettingEditField label={adminText("From email")} id={"s-email"}>
                <Input
                  id={adminId("s-email")}
                  type="email"
                  value={field.state.value}
                  onBlur={field.handleBlur}
                  onChange={(event) => field.handleChange(event.target.value)}
                  autoComplete="email"
                />
              </SettingEditField>
            )}
          </form.Field>
          <form.Field name="supportURL">
            {(field) => (
              <SettingEditField
                label={adminText("Support URL")}
                id={"s-support"}
              >
                <Input
                  id={adminId("s-support")}
                  type="url"
                  value={field.state.value}
                  onBlur={field.handleBlur}
                  onChange={(event) => field.handleChange(event.target.value)}
                  placeholder={adminText("https://example.com/support")}
                />
              </SettingEditField>
            )}
          </form.Field>
          <form.Field name="subscribeURL">
            {(field) => (
              <SettingEditField
                label={adminText("Subscribe URL")}
                id={"s-subscribe"}
              >
                <Input
                  id={adminId("s-subscribe")}
                  type="url"
                  value={field.state.value}
                  onBlur={field.handleBlur}
                  onChange={(event) => field.handleChange(event.target.value)}
                  placeholder={adminText("https://example.com/subscribe")}
                />
              </SettingEditField>
            )}
          </form.Field>
          <form.Field name="billingURL">
            {(field) => (
              <SettingEditField
                label={adminText("Billing URL")}
                id={"s-billing"}
              >
                <Input
                  id={adminId("s-billing")}
                  type="url"
                  value={field.state.value}
                  onBlur={field.handleBlur}
                  onChange={(event) => field.handleChange(event.target.value)}
                  placeholder={adminText("https://example.com/account")}
                />
              </SettingEditField>
            )}
          </form.Field>
          <form.Field name="logoURL">
            {(field) => (
              <SettingEditField label={adminText("Logo URL")} id={"s-logo"}>
                <Input
                  id={adminId("s-logo")}
                  type="url"
                  value={field.state.value}
                  onBlur={field.handleBlur}
                  onChange={(event) => field.handleChange(event.target.value)}
                  placeholder={adminText("https://example.com/logo.png")}
                />
              </SettingEditField>
            )}
          </form.Field>
        </form>
      ) : (
        <dl className="grid gap-4">
          <SettingDetail
            label={adminText("Display name")}
            value={configuration.display_name}
          />
          <SettingDetail
            label={adminText("From email")}
            value={profile?.from_email}
          />
          <SettingDetail
            label={adminText("Support URL")}
            value={profile?.support_url}
          />
          <SettingDetail
            label={adminText("Subscribe URL")}
            value={profile?.subscribe_url}
          />
          <SettingDetail
            label={adminText("Billing URL")}
            value={profile?.billing_url}
          />
          <SettingDetail
            label={adminText("Logo URL")}
            value={profile?.logo_url}
          />
        </dl>
      )}
    </section>
  )
}

// RepriceNoticeWindowForm (#781): the minimum advance notice (days) a
// subscription price increase must give existing subscribers. The price-change
// wizard reads the same value; the API enforces it regardless.
function RepriceNoticeWindowForm({
  configuration,
  edits,
}: {
  configuration: MerchantConfigurationState
  edits: boolean
}) {
  const { id: adminId, text: adminText } = useAdminUI()

  const days = configuration.reprice_notice_window_days ?? 30
  const edit = useConfigurationEdit(configuration)
  const form = useForm({
    defaultValues: { days: String(days) },
    onSubmit: ({ value }) =>
      edit.save(
        { reprice_notice_window_days: Number(value.days) },
        "Notice window saved",
        "Save notice window"
      ),
  })

  return (
    <section className="grid gap-5">
      <div className="flex flex-wrap items-start justify-between gap-4">
        <div className="grid max-w-2xl gap-1">
          <h2 className="text-base font-semibold">
            <AdminMessage id={"Pricing policies"} />
          </h2>
          <p className="text-sm text-pretty text-muted-foreground">
            <AdminMessage
              id={
                "Set how much notice customers receive before a price increase."
              }
            />
          </p>
        </div>
        <form.Subscribe
          selector={(state) => [state.canSubmit, state.isSubmitting]}
        >
          {([canSubmit, isSubmitting]) => (
            <EditActions
              edits={edits}
              editing={edit.editing}
              form={adminId("notice-window-form")}
              saving={isSubmitting}
              canSave={canSubmit}
              onEdit={() => {
                form.reset({ days: String(days) })
                edit.open()
              }}
              onCancel={edit.close}
            />
          )}
        </form.Subscribe>
      </div>

      {edit.editing ? (
        <form
          id={adminId("notice-window-form")}
          onSubmit={(event) => {
            event.preventDefault()
            event.stopPropagation()
            void form.handleSubmit()
          }}
        >
          <form.Field
            name="days"
            validators={{
              onChange: ({ value }) => {
                const days = Number(value)
                return value.trim() && Number.isInteger(days) && days >= 0
                  ? undefined
                  : "Enter a whole number of days"
              },
            }}
          >
            {(field) => (
              <SettingEditField
                label={adminText("Notice period (days)")}
                id={"s-notice-window"}
              >
                <div className="grid gap-1.5">
                  <Input
                    id={adminId("s-notice-window")}
                    type="number"
                    step="1"
                    min="0"
                    value={field.state.value}
                    onBlur={field.handleBlur}
                    onChange={(event) => field.handleChange(event.target.value)}
                    aria-invalid={field.state.meta.errors.length > 0}
                  />
                  <FormFieldErrors errors={field.state.meta.errors} />
                </div>
              </SettingEditField>
            )}
          </form.Field>
        </form>
      ) : (
        <dl>
          <SettingDetail
            label={adminText("Notice period")}
            value={`${days} ${days === 1 ? "day" : "days"}`}
          />
        </dl>
      )}
    </section>
  )
}

export function PSPsTab() {
  const { text: adminText } = useAdminUI()
  const { selectedMerchant, adminQueries } = useAdminServices()

  const psps = useQuery(adminQueries.psps())
  const rails = useQuery(adminQueries.rails())
  const vaults = useQuery(adminQueries.cardVaults())
  const publicConfig = useQuery(adminQueries.config())
  const merchantConfig = useQuery(adminQueries.merchantConfiguration())
  const publicUrl = publicConfig.data?.public_url
  const outboundIPs = merchantConfig.data?.outbound_ips
  const outboundIPsSource = merchantConfig.data?.outbound_ips_source
  const edits = useMerchantConfigEdits()
  const solanaRebillingArmed = useSolanaRebillingArmed()
  const error = psps.error ?? rails.error
  const pspsLoading =
    psps.isPending ||
    psps.isLoading ||
    (!psps.data && psps.isFetching) ||
    (!psps.data && !psps.error)
  const railsLoading =
    rails.isPending ||
    rails.isLoading ||
    (!rails.data && rails.isFetching) ||
    (!rails.data && !rails.error)
  if ((pspsLoading || railsLoading) && !error)
    return (
      <div className="grid gap-3" role="status" data-skeleton="psps">
        <span className="sr-only">
          <AdminMessage id={"Loading…"} />
        </span>
        <Skeleton className="h-6 w-32" />
        <Skeleton className="h-10 w-full" />
        <Skeleton className="h-10 w-full" />
      </div>
    )

  const railDefinitions = rails.data ?? []
  const cardVaultList = vaults.data?.data ?? []
  const vaultKinds: Record<string, string> = Object.fromEntries(
    cardVaultList.map((v) => [v.key, v.kind])
  )
  const platformVaultClasses = new Set<"live" | "test">(
    (psps.data?.data ?? [])
      .filter((p) => p.card_storage_options?.includes("platform"))
      .map((p) => vaultEnvironmentClass(p.environment))
  )

  return (
    <div className="grid gap-6">
      <ReadOnlyNotice />
      <ControlsCard />
      <section className="grid gap-5">
        <div className="flex flex-wrap items-start justify-between gap-4">
          <div className="grid gap-1">
            <h2 className="text-base font-semibold">
              <AdminMessage id={"PSPs"} />
            </h2>
            <p className="text-sm text-muted-foreground">
              <AdminMessage
                id={
                  "The accounts this merchant takes payments through, one or more per rail."
                }
              />
            </p>
          </div>
          {edits && !error && (
            <AddPSPDialog
              key={selectedMerchant() ?? ""}
              railDefinitions={railDefinitions}
              cardVaults={cardVaultList}
              vaultKinds={vaultKinds}
              platformVaultClasses={platformVaultClasses}
              publicUrl={publicUrl}
              publicUrlLoading={publicConfig.isPending}
              outboundIPs={outboundIPs}
              outboundIPsSource={outboundIPsSource}
            />
          )}
        </div>
        {error ? (
          <div
            role="alert"
            className="flex flex-wrap items-center gap-3 text-sm text-destructive"
          >
            <span>{errorText(error).text}</span>
            <Button
              type="button"
              variant="outline"
              size="sm"
              disabled={psps.isFetching || rails.isFetching}
              onClick={() => {
                if (psps.error) void psps.refetch()
                if (rails.error) void rails.refetch()
              }}
            >
              <AdminMessage id={"Retry"} />
            </Button>
          </div>
        ) : pspsLoading || !psps.data ? (
          <div className="grid gap-2" role="status" data-skeleton="psps">
            <span className="sr-only">
              <AdminMessage id={"Loading…"} />
            </span>
            <Skeleton className="h-10 w-full" />
            <Skeleton className="h-10 w-full" />
          </div>
        ) : !psps.data.data.length ? (
          <p className="py-2 text-sm text-muted-foreground">
            <AdminMessage id={"No PSPs configured."} />
          </p>
        ) : (
          <Table className="min-w-[44rem]">
            <TableHeader>
              <TableRow className="hover:bg-transparent">
                <TableHead className="text-muted-foreground">
                  <AdminMessage id={"Payment account"} />
                </TableHead>
                <TableHead className="text-muted-foreground">
                  <AdminMessage id={"Environment"} />
                </TableHead>
                <TableHead className="text-muted-foreground">
                  <AdminMessage id={"Credentials"} />
                </TableHead>
                <TableHead className="text-muted-foreground">
                  <AdminMessage id={"Status"} />
                </TableHead>
                <TableHead className="text-muted-foreground">
                  <span className="inline-flex items-center gap-1.5">
                    <AdminMessage id={"Takes new payments"} />
                    <InfoPopover label={adminText("Takes new payments")}>
                      <p>{adminText(NEW_PAYMENTS_OFF)}</p>
                    </InfoPopover>
                  </span>
                </TableHead>
                {edits && (
                  <TableHead className="text-right text-muted-foreground">
                    <AdminMessage id={"Action"} />
                  </TableHead>
                )}
              </TableRow>
            </TableHeader>
            <TableBody>
              {psps.data.data.map((psp) => (
                <PSPRow
                  key={psp.id}
                  psp={psp}
                  railDefinitions={railDefinitions}
                  vaultKinds={vaultKinds}
                  edits={edits}
                  publicUrl={publicUrl}
                  publicUrlLoading={publicConfig.isPending}
                  outboundIPs={outboundIPs}
                  outboundIPsSource={outboundIPsSource}
                  solanaRebillingArmed={solanaRebillingArmed}
                />
              ))}
            </TableBody>
          </Table>
        )}
      </section>
      <CustodySettings psps={psps.data?.data ?? []} pspsLoading={pspsLoading} />
    </div>
  )
}

// Credentials are write-only: a PSP shows whether each is set, never a value.
function credentialTitle(c: PSPCredential) {
  if (c.validated_at)
    return `Set; the provider last accepted it ${formatDate(c.validated_at)}`
  return c.configured ? "Set" : c.required ? "Not set: required" : "Not set"
}

export function buildUnarchivePSPRequest(
  psp: Pick<PSP, "id" | "key" | "revision">
): {
  confirm: { title: string; description: string; confirmLabel: string }
  mutation: { id: string; psp: UpdatePSPParams }
} {
  return {
    confirm: {
      title: `Unarchive ${psp.key}?`,
      description:
        psp.revision === 0
          ? "Creates this PSP's configuration in Vault so you can enter credentials and resume reads and writes. New payments stay off until you turn them on."
          : "Resumes reads and writes to this PSP and automatically catches up from its last known state. New payments stay off until you turn them on.",
      confirmLabel: "Unarchive PSP",
    },
    mutation: {
      id: psp.id,
      psp: {
        archived: false,
        expected_revision: psp.revision,
      },
    },
  }
}

export function buildDeletePSPRequest(psp: Pick<PSP, "id" | "key">): {
  confirm: { title: string; description: string; confirmLabel: string }
  id: string
} {
  return {
    confirm: {
      title: `Delete ${psp.key}?`,
      description:
        "This PSP has no subscriptions, payments, or history and will be permanently removed.",
      confirmLabel: "Delete PSP",
    },
    id: psp.id,
  }
}

export function PSPRow({
  psp,
  railDefinitions,
  vaultKinds,
  edits,
  publicUrl,
  publicUrlLoading,
  outboundIPs,
  outboundIPsSource,
  solanaRebillingArmed,
}: {
  psp: PSP
  railDefinitions: RailDefinition[]
  vaultKinds: Record<string, string>
  edits: boolean
  publicUrl?: string
  publicUrlLoading?: boolean
  outboundIPs?: string[]
  outboundIPsSource?: "configured" | "detected"
  solanaRebillingArmed: boolean | undefined
}) {
  const {
    toast,
    toastApiError,
    toastStaleEdit,
    adminMutations,
    selectedMerchant,
  } = useAdminServices()

  const { text: adminText } = useAdminUI()

  const queryClient = useQueryClient()
  const updatePSP = useMutation(adminMutations.updatePSP(queryClient))
  const deletePSP = useMutation(adminMutations.deletePSP(queryClient))
  const busy = updatePSP.isPending || deletePSP.isPending
  const [confirmLastOpen, setConfirmLastOpen] = React.useState(false)
  const confirm = useConfirm()
  const [now] = React.useState(() => Date.now())
  const definition = railDefinitions.find((d) => d.rail === psp.rail)
  const credentials = Object.entries(psp.credentials ?? {})
  const retiringSecrets = activeRetiringSecrets(psp.webhook_secret_ring, now)
  const nextRetiringExpiry = earliestRetiringExpiry(retiringSecrets)
  const status = pspStatus(psp)
  const account = pspAccount(psp)
  const solanaHint = solanaPspCapabilityHint(psp, solanaRebillingArmed)
  const tokenizationHint = nmiTokenizationHint(psp)
  const blockedNewPaymentsReason = !psp.takes_new_payments
    ? takesNewPaymentsBlockedReason(psp)
    : undefined
  const blockedNewPaymentsTooltip = blockedNewPaymentsReason
    ? adminText(blockedNewPaymentsReason)
    : undefined
  // New payments on or off: off, its subscriptions still renew, and refunds
  // and webhooks still work. Turning one off asks first.
  const setNewPayments = async (on: boolean) => {
    if (on && blockedNewPaymentsReason) return
    if (
      !on &&
      !(await confirm({
        title: `Stop new payments through ${psp.key}?`,
        description: adminText(NEW_PAYMENTS_OFF),
        confirmLabel: adminText("Stop new payments"),
      }))
    )
      return
    try {
      await updatePSP.mutateAsync({
        id: psp.id,
        psp: { takes_new_payments: on, expected_revision: psp.revision },
      })
      toast.success(
        on
          ? `${psp.key} takes new payments`
          : `${psp.key} takes no new payments`
      )
    } catch (err) {
      if (err instanceof ApiError && err.revisionMismatch) {
        toastStaleEdit(`PSP ${psp.key}`)
        return
      }
      toastApiError(err, "Change new payments")
    }
  }
  // Archive exactly this PSP: stops all reads and writes immediately while
  // keeping historical records. It never contacts the provider, so a
  // terminated account archives too. The rail's last active PSP needs an
  // explicit confirmation.
  const archive = async (allowLast: boolean) => {
    if (
      !allowLast &&
      !(await confirm({
        title: `Archive ${psp.key}?`,
        description: adminText(
          "Stops all reads and writes to this PSP immediately while keeping historical records. To stop only new checkouts while keeping existing subscriptions running, turn off Takes new payments instead."
        ),
        confirmLabel: adminText("Archive PSP"),
      }))
    )
      return
    try {
      await updatePSP.mutateAsync({
        id: psp.id,
        psp: {
          archived: true,
          expected_revision: psp.revision,
          ...(allowLast ? { allow_last: true } : {}),
        },
      })
      toast.success(adminText("PSP archived"))
    } catch (err) {
      if (err instanceof ApiError && err.code === "psp_last_active") {
        if (!allowLast) setConfirmLastOpen(true)
        else toastApiError(err, adminText("Archive PSP"))
        return
      }
      if (err instanceof ApiError && err.revisionMismatch) {
        toastStaleEdit(`PSP ${psp.key}`)
        return
      }
      toastApiError(err, adminText("Archive PSP"))
    }
  }
  const unarchive = async () => {
    const req = buildUnarchivePSPRequest(psp)
    if (
      !(await confirm({
        ...req.confirm,
        description: adminText(req.confirm.description),
        confirmLabel: adminText(req.confirm.confirmLabel),
      }))
    )
      return
    try {
      await updatePSP.mutateAsync(req.mutation)
      toast.success(adminText("PSP unarchived"))
    } catch (err) {
      if (err instanceof ApiError && err.revisionMismatch) {
        toastStaleEdit(`PSP ${psp.key}`)
        return
      }
      toastApiError(err, adminText("Unarchive PSP"))
    }
  }
  const remove = async () => {
    const req = buildDeletePSPRequest(psp)
    if (
      !(await confirm({
        ...req.confirm,
        description: adminText(req.confirm.description),
        confirmLabel: adminText(req.confirm.confirmLabel),
        tone: "destructive",
      }))
    )
      return
    try {
      await deletePSP.mutateAsync(req.id)
      toast.success(adminText("PSP deleted"))
    } catch (err) {
      toastApiError(err, adminText("Delete PSP"))
    }
  }
  return (
    <TableRow
      className={psp.archived ? "opacity-60" : undefined}
      data-psp={psp.key}
    >
      <TableCell className="py-3">
        <div className="grid min-w-0 leading-tight">
          <span className="font-medium">{psp.key}</span>
          <span
            className="truncate text-xs text-muted-foreground"
            title={account.full}
            data-testid="psp-account"
          >
            {pspSubtitle(psp)}
          </span>
          {(psp.card_storage_options?.length ?? 0) > 0 && (
            <span
              className="truncate text-xs text-muted-foreground"
              data-testid="psp-card-storage"
            >
              <AdminMessage id={"Card vault: "} />
              {adminText(
                cardStorageLabel(psp.rail, psp.card_vault, vaultKinds)
              )}
            </span>
          )}
          {solanaHint && (
            <span
              className="mt-0.5 block text-xs whitespace-normal text-muted-foreground"
              data-testid="psp-solana-capability"
            >
              <AdminMessage id={solanaHint} />
            </span>
          )}
        </div>
      </TableCell>
      <TableCell className="py-3">
        {environmentLabel(psp.environment)}
      </TableCell>
      <TableCell className="py-3">
        {credentials.length > 0 ||
        (psp.rail === "ccbill" && (psp.subaccounts?.length ?? 0) > 0) ? (
          <span className="flex flex-wrap gap-1">
            {psp.rail === "ccbill" &&
              (psp.subaccounts ?? []).map((sub) => (
                <Badge
                  key={`salt.${sub.subaccount}`}
                  variant="secondary"
                  className={
                    sub.salt_configured
                      ? ""
                      : sub.default
                        ? "bg-held-surface text-held"
                        : "text-muted-foreground"
                  }
                  title={adminText(
                    sub.salt_configured
                      ? "Set"
                      : sub.default
                        ? "Not set: required for new checkouts"
                        : "Not set"
                  )}
                >
                  {adminText("Salt")} ({sub.subaccount}):{" "}
                  {adminText(sub.salt_configured ? "Set" : "Not set")}
                </Badge>
              ))}
            {credentials.map(([name, credential]) => (
              <Badge
                key={name}
                variant="secondary"
                className={
                  credential.configured
                    ? ""
                    : credential.required
                      ? "bg-held-surface text-held"
                      : "text-muted-foreground"
                }
                title={adminText(credentialTitle(credential))}
              >
                {adminText(credentialLabel(name))}:{" "}
                {adminText(credential.configured ? "Set" : "Not set")}
              </Badge>
            ))}
          </span>
        ) : (
          <span className="text-sm text-muted-foreground">
            <AdminMessage id={"None required"} />
          </span>
        )}
        {tokenizationHint && (
          <p
            className="mt-1 text-xs whitespace-normal text-held"
            data-testid="psp-tokenization-hint"
          >
            <AdminMessage id={tokenizationHint} />
          </p>
        )}
        {retiringSecrets.length > 0 && (
          <p
            className="mt-1 text-xs text-muted-foreground"
            data-testid="psp-retiring-secrets-summary"
          >
            {retiringSecrets.length === 1 ? (
              <>
                <AdminMessage
                  id={
                    psp.rail === "ccbill"
                      ? "1 retiring webhook token accepted until "
                      : "1 retiring webhook secret accepted until "
                  }
                />
                {formatDate(nextRetiringExpiry)}
              </>
            ) : (
              <>
                {retiringSecrets.length}
                <AdminMessage
                  id={
                    psp.rail === "ccbill"
                      ? " retiring webhook tokens (next expires "
                      : " retiring webhook secrets (next expires "
                  }
                />
                {formatDate(nextRetiringExpiry)})
              </>
            )}
          </p>
        )}
      </TableCell>
      <TableCell className="py-3">
        <Badge
          variant="secondary"
          className={toneClass[status.tone]}
          data-testid="psp-status"
        >
          {adminText(status.label)}
        </Badge>
        {status.reason && (
          <p className="mt-1 max-w-64 text-xs whitespace-normal text-muted-foreground">
            {adminText(status.reason)}
          </p>
        )}
      </TableCell>
      <TableCell className="py-3" data-testid="psp-new-payments">
        {psp.archived ? (
          <span className="text-sm text-muted-foreground">
            <AdminMessage id={"Off"} />
          </span>
        ) : (
          <div
            className="inline-flex items-center gap-2"
            title={blockedNewPaymentsTooltip}
          >
            <Switch
              aria-label={`${psp.key} ${adminText("takes new payments")}`}
              checked={psp.takes_new_payments}
              disabled={!edits || busy || Boolean(blockedNewPaymentsTooltip)}
              title={blockedNewPaymentsTooltip}
              onCheckedChange={(on) => void setNewPayments(on)}
            />
            <span className="text-sm">
              {adminText(psp.takes_new_payments ? "On" : "Off")}
            </span>
          </div>
        )}
      </TableCell>
      {edits && (
        <TableCell className="py-3 text-right">
          {psp.archived ? (
            <div className="flex justify-end gap-2">
              <Button
                variant="outline"
                size="sm"
                disabled={busy}
                onClick={() => void unarchive()}
              >
                <AdminMessage id={"Unarchive"} />
              </Button>
              {psp.deletable && (
                <Button
                  variant="outline"
                  size="sm"
                  disabled={busy}
                  onClick={() => void remove()}
                >
                  <AdminMessage id={"Delete"} />
                </Button>
              )}
            </div>
          ) : (
            <div className="flex justify-end gap-2">
              <EditPSPDialog
                key={`${selectedMerchant() ?? ""}:${psp.id}`}
                psp={psp}
                vaultKinds={vaultKinds}
                settingFields={definition?.fields}
                credentialKeys={
                  definition?.credential_keys ??
                  Object.keys(psp.credentials ?? {})
                }
                publicUrl={publicUrl}
                publicUrlLoading={publicUrlLoading}
                outboundIPs={outboundIPs}
                outboundIPsSource={outboundIPsSource}
              />
              {psp.deletable ? (
                <Button
                  variant="outline"
                  size="sm"
                  disabled={busy}
                  onClick={() => void remove()}
                >
                  <AdminMessage id={"Delete"} />
                </Button>
              ) : (
                <>
                  <Button
                    variant="outline"
                    size="sm"
                    disabled={busy}
                    onClick={() => archive(false)}
                  >
                    <AdminMessage id={"Archive"} />
                  </Button>
                  <TypedConfirmDialog
                    open={confirmLastOpen}
                    onOpenChange={setConfirmLastOpen}
                    title={`Archive the last active ${railName(psp.rail)} PSP?`}
                    description={adminText(
                      "All reads and writes on this provider stop immediately and new payments are refused until another account is active. To stop only new checkouts while keeping existing subscriptions running, turn off Takes new payments instead."
                    )}
                    confirmationWord="ARCHIVE"
                    actionLabel={adminText("Archive PSP")}
                    onConfirm={() => archive(true)}
                  />
                </>
              )}
            </div>
          )}
        </TableCell>
      )}
    </TableRow>
  )
}

const NEW_PAYMENTS_OFF =
  "Off: existing subscriptions still renew, refunds and webhooks still work; no new checkout uses it."

// Public settings a PSP's rail takes, readable and editable in both Add and Edit.
export const PSP_SETTING_FIELDS: Record<
  string,
  {
    label: string
    hint: string
    info: string
  }
> = {
  tokenization_key: {
    label: "Tokenization key",
    hint: "NMI's public Collect.js key, for the card form.",
    info: "Browser-side public Collect.js key embedded in your checkout page so customer card numbers are tokenized directly with NMI without raw card numbers ever touching your server.",
  },
  publishable_key: {
    label: "Publishable key",
    hint: "Stripe's public key, for the card form. It starts with pk_.",
    info: "Browser-side public Stripe key (starts with pk_) used by Stripe Elements to tokenize cards safely in the customer's browser without raw card numbers touching your server.",
  },
}

const DEFAULT_RAIL_SETTING_FIELDS: Record<string, string[]> = {
  nmi: ["tokenization_key"],
  stripe: ["publishable_key"],
}

export function pspSettingFieldKeys(
  rail: string,
  definition?: Pick<RailDefinition, "fields">
): string[] {
  const fromDef = (definition?.fields ?? []).filter((key) => Boolean(key))
  const keys =
    fromDef.length > 0 ? fromDef : (DEFAULT_RAIL_SETTING_FIELDS[rail] ?? [])
  return Array.from(new Set(keys))
}

function readPSPSettingValue(psp: PSP, key: string): string {
  const value = (psp as Record<string, unknown>)[key]
  return typeof value === "string" ? value : ""
}

export function PSPSettingFields({
  idPrefix,
  fieldKeys,
  values,
  onChange,
}: {
  idPrefix: string
  fieldKeys: string[]
  values: Record<string, string>
  onChange: (next: Record<string, string>) => void
}) {
  const { id: adminId, text } = useAdminUI()
  if (fieldKeys.length === 0) return null
  return (
    <div className="grid gap-3" data-testid="psp-setting-fields">
      {fieldKeys.map((name) => {
        const meta = PSP_SETTING_FIELDS[name]
        const label = text(meta?.label ?? credentialLabel(name))
        const hint = meta?.hint ? text(meta.hint) : undefined
        const info = meta?.info ? <p>{text(meta.info)}</p> : undefined
        const fieldId = `${idPrefix}-${name}`
        return (
          <Field key={name} label={label} hint={hint} info={info} id={fieldId}>
            <Input
              id={adminId(fieldId)}
              name={name}
              autoComplete="off"
              value={values[name] ?? ""}
              onChange={(event) =>
                onChange({
                  ...values,
                  [name]: event.target.value,
                })
              }
            />
          </Field>
        )
      })}
    </div>
  )
}

export function isWebhookCredentialKey(key: string): boolean {
  return key.startsWith("webhook_")
}

export function splitPSPCredentialKeys(credentialKeys: string[]): {
  setupKeys: string[]
  webhookKeys: string[]
} {
  return {
    setupKeys: credentialKeys.filter((name) => !isWebhookCredentialKey(name)),
    webhookKeys: credentialKeys.filter((name) => isWebhookCredentialKey(name)),
  }
}

const CREDENTIAL_INFO: Record<string, string> = {
  security_key:
    "Your private NMI API Security Key used on the server to charge cards, issue refunds, and query transactions. Stored write-only and never displayed again.",
  secret_key:
    "Your private Stripe secret API key (sk_live_ or sk_test_) used on the server to process payments, subscriptions, and refunds. Stored write-only and never displayed again.",
  webhook_signing_secret:
    "Shared secret used to cryptographically verify that incoming webhook events actually came from this payment provider and were not forged. Updating it automatically keeps the previous secret accepted for 24 hours.",
  webhook_signing_secret_thin:
    "Separate Stripe signing secret used to cryptographically verify incoming Stripe thin webhook events.",
  salt: "CCBill dynamic pricing and webhook verification salt. In CCBill Admin Portal, go to Account Info › Sub Account Admin › select subaccount › Advanced › Upgrade Security Setup Information › Encryption Key.",
  datalink_username:
    "Username for CCBill's DataLink reporting service, used by OpenRails to reconcile transactions and subscription status.",
  datalink_password:
    "Password for CCBill's DataLink reporting service. Stored write-only and never displayed again.",
  webhook_token:
    "Shared token used to verify that incoming webhook notifications came from this provider. Updating it automatically keeps the previous token accepted for 24 hours.",
}

const CREDENTIAL_HINT: Record<string, string> = {
  salt: "In CCBill Admin: Account Info › Sub Account Admin › select subaccount › Advanced › Upgrade Security Setup Information › Encryption Key.",
}

const ROTATED_WEBHOOK_SLOTS = new Set([
  "webhook_signing_secret",
  "webhook_token",
])

const UNMASKED_CREDENTIAL_FIELDS = new Set(["datalink_username"])

export function CCBillWebhookTokenControl({
  configured,
  ring,
  busy = false,
  revokingId = null,
  onGenerateOrRotate,
  onRevoke,
}: {
  configured: boolean
  ring?: SecretRing
  busy?: boolean
  revokingId?: string | null
  onGenerateOrRotate: () => void | Promise<void>
  onRevoke?: (id: string) => void | Promise<void>
}) {
  const { text } = useAdminUI()
  const hasCurrent = configured || Boolean(ring?.current)
  const disabled = busy || revokingId !== null

  return (
    <div className="grid gap-2" data-testid="ccbill-webhook-token-section">
      <Field
        id="ccbill-webhook-token"
        label={text(credentialLabel("webhook_token"))}
        info={<p>{text(CREDENTIAL_INFO.webhook_token)}</p>}
      >
        {hasCurrent ? (
          <div className="grid gap-2">
            <RotatingSecretList
              ring={ring}
              kind="token"
              onRevoke={onRevoke}
              revokingId={revokingId}
              disabled={busy}
            />
            <div className="flex flex-wrap items-center gap-2">
              <Button
                type="button"
                size="sm"
                variant="outline"
                data-testid="ccbill-rotate-webhook-token"
                disabled={disabled}
                onClick={() => void onGenerateOrRotate()}
              >
                {busy ? text("Rotating…") : text("Rotate webhook token")}
              </Button>
            </div>
            <p className="text-xs text-muted-foreground">
              <AdminMessage
                id={
                  "Rotating generates a new token and keeps previous tokens accepted for 24 hours. You must update the Webhook URL in CCBill Admin before the old token expires, or webhooks will be rejected."
                }
              />
            </p>
          </div>
        ) : (
          <div className="grid gap-2">
            <p className="text-xs text-muted-foreground">
              <AdminMessage id={"Not set"} />
            </p>
            <div className="flex flex-wrap items-center gap-2">
              <Button
                type="button"
                size="sm"
                variant="outline"
                data-testid="ccbill-generate-webhook-token"
                disabled={disabled}
                onClick={() => void onGenerateOrRotate()}
              >
                {busy ? text("Generating…") : text("Generate webhook token")}
              </Button>
            </div>
          </div>
        )}
      </Field>
    </div>
  )
}

export type CCBillSubaccountDraft = {
  id: string
  subaccount: string
  originalSubaccount?: string
  isDefault: boolean
  saltConfigured: boolean
  salt: string
  clearSalt: boolean
}

export function ccbillDraftSaltConfigured(row: CCBillSubaccountDraft): boolean {
  return Boolean(
    row.saltConfigured &&
    row.originalSubaccount !== undefined &&
    row.subaccount.trim() === row.originalSubaccount
  )
}

let ccbillDraftSeq = 0
function nextCCBillDraftId(): string {
  ccbillDraftSeq += 1
  return `sub-${ccbillDraftSeq}`
}

export function emptyCCBillSubaccounts(): CCBillSubaccountDraft[] {
  return [
    {
      id: nextCCBillDraftId(),
      subaccount: "",
      isDefault: true,
      saltConfigured: false,
      salt: "",
      clearSalt: false,
    },
  ]
}

export function ccbillSubaccountDraftsFromPSP(
  subaccounts?: CCBillSubaccount[]
): CCBillSubaccountDraft[] {
  if (!subaccounts || subaccounts.length === 0) {
    return emptyCCBillSubaccounts()
  }
  return subaccounts.map((item, idx) => ({
    id: `existing-${item.subaccount}-${idx}`,
    subaccount: item.subaccount,
    originalSubaccount: item.subaccount,
    isDefault: Boolean(item.default),
    saltConfigured: Boolean(item.salt_configured),
    salt: "",
    clearSalt: false,
  }))
}

export function ccbillSubaccountsValid(rows: CCBillSubaccountDraft[]): boolean {
  if (rows.length === 0) return false
  const seen = new Set<string>()
  let defaultCount = 0
  for (const row of rows) {
    const num = row.subaccount.trim()
    if (!/^\d+$/.test(num) || seen.has(num)) return false
    seen.add(num)
    if (row.isDefault) defaultCount += 1
  }
  return defaultCount === 1
}

export function ccbillSubaccountsDirty(
  current: CCBillSubaccount[] | undefined,
  rows: CCBillSubaccountDraft[]
): boolean {
  const orig = current ?? []
  if (orig.length !== rows.length) return true
  for (let i = 0; i < rows.length; i++) {
    const r = rows[i]!
    const o = orig[i]!
    if (r.subaccount.trim() !== o.subaccount) return true
    if (r.isDefault !== Boolean(o.default)) return true
    if (r.salt.trim() !== "") return true
    if (r.clearSalt) return true
  }
  return false
}

export function buildCCBillSubaccountParams(
  rows: CCBillSubaccountDraft[]
): CCBillSubaccountParams[] {
  return rows.map((row) => {
    const trimmedSalt = row.salt.trim()
    const clearSalt = row.clearSalt && ccbillDraftSaltConfigured(row)
    return {
      subaccount: row.subaccount.trim(),
      ...(row.isDefault ? { default: true } : {}),
      ...(trimmedSalt
        ? { salt: trimmedSalt }
        : clearSalt
          ? { clear_salt: true }
          : {}),
    }
  })
}

export function CCBillSubaccountsEditor({
  idPrefix,
  mode,
  rows,
  onChange,
}: {
  idPrefix: string
  mode: "create" | "edit"
  rows: CCBillSubaccountDraft[]
  onChange: (next: CCBillSubaccountDraft[]) => void
}) {
  const { id: adminId, text } = useAdminUI()

  const updateRow = (rowId: string, patch: Partial<CCBillSubaccountDraft>) => {
    onChange(rows.map((r) => (r.id === rowId ? { ...r, ...patch } : r)))
  }

  const setDefault = (rowId: string) => {
    onChange(rows.map((r) => ({ ...r, isDefault: r.id === rowId })))
  }

  const removeRow = (rowId: string) => {
    if (rows.length <= 1) return
    const remaining = rows.filter((r) => r.id !== rowId)
    if (remaining.length > 0 && !remaining.some((r) => r.isDefault)) {
      remaining[0] = { ...remaining[0]!, isDefault: true }
    }
    onChange(remaining)
  }

  const addRow = () => {
    onChange([
      ...rows,
      {
        id: nextCCBillDraftId(),
        subaccount: "",
        isDefault: rows.length === 0,
        saltConfigured: false,
        salt: "",
        clearSalt: false,
      },
    ])
  }

  return (
    <section className="grid gap-3" data-testid="ccbill-subaccounts-editor">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex items-center gap-1.5">
          <Label>{text("Subaccounts")}</Label>
          <InfoPopover label={text("Subaccounts")}>
            <p>
              <AdminMessage
                id={
                  "CCBill subaccounts managed under this client account (for example 0000, 0001). Mark one subaccount as Default for new FlexForm checkouts. Salt is optional — only needed for subaccounts taking new checkouts."
                }
              />
            </p>
          </InfoPopover>
        </div>
        <a
          href={CCBILL_SUB_ACCOUNT_ADMIN_URL}
          target="_blank"
          rel="noreferrer"
          className="text-xs font-medium underline underline-offset-4 hover:text-foreground"
          data-testid="ccbill-salt-subaccount-admin-link"
        >
          <AdminMessage id={"Open CCBill Sub Account Admin"} />
        </a>
      </div>
      <p className="text-[13px] text-muted-foreground">
        <AdminMessage
          id={
            "Add one or more CCBill subaccount numbers (digits only). Salt is optional and only needed for subaccounts taking new FlexForm checkouts."
          }
        />
      </p>
      <div className="grid gap-2.5">
        {rows.map((row, idx) => {
          const rowPrefix = `${idPrefix}-sub-${idx}`
          const num = row.subaccount.trim()
          const invalidNum = num !== "" && !/^\d+$/.test(num)
          const effectiveSaltConfigured = ccbillDraftSaltConfigured(row)
          const effectiveClearSalt = row.clearSalt && effectiveSaltConfigured
          return (
            <div
              key={row.id}
              className="grid gap-2.5 rounded-lg border bg-muted/30 p-3"
              data-testid="ccbill-subaccount-row"
            >
              <div className="flex flex-wrap items-center gap-2">
                <div className="min-w-[8rem] flex-1">
                  <Label
                    htmlFor={adminId(`${rowPrefix}-num`)}
                    className="sr-only"
                  >
                    {text("Subaccount number")}
                  </Label>
                  <Input
                    id={adminId(`${rowPrefix}-num`)}
                    aria-label={text("Subaccount number")}
                    className="font-mono"
                    placeholder="0000"
                    autoComplete="off"
                    value={row.subaccount}
                    aria-invalid={invalidNum}
                    onChange={(event) => {
                      const nextValue = event.target.value
                      updateRow(row.id, {
                        subaccount: nextValue,
                        ...(row.originalSubaccount !== undefined &&
                        nextValue.trim() !== row.originalSubaccount
                          ? { clearSalt: false }
                          : {}),
                      })
                    }}
                  />
                </div>
                <Button
                  type="button"
                  size="sm"
                  variant={row.isDefault ? "default" : "outline"}
                  data-testid="ccbill-subaccount-default"
                  onClick={() => setDefault(row.id)}
                >
                  {row.isDefault ? text("Default") : text("Set as default")}
                </Button>
                <Button
                  type="button"
                  size="sm"
                  variant="outline"
                  disabled={rows.length <= 1}
                  data-testid="ccbill-subaccount-remove"
                  onClick={() => removeRow(row.id)}
                >
                  {text("Remove")}
                </Button>
              </div>
              {invalidNum && (
                <p className="text-xs text-destructive">
                  <AdminMessage id={"Subaccount must be digits only."} />
                </p>
              )}
              <div className="grid gap-1.5">
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <Label
                    htmlFor={adminId(`${rowPrefix}-salt`)}
                    className="text-xs"
                  >
                    {text("Salt")}
                  </Label>
                  {mode === "edit" && (
                    <div className="flex items-center gap-2">
                      <span className="text-xs text-muted-foreground">
                        {effectiveClearSalt
                          ? text("Will be cleared")
                          : effectiveSaltConfigured
                            ? text("Set")
                            : text("Not set")}
                      </span>
                      {effectiveSaltConfigured && !row.salt.trim() && (
                        <Button
                          type="button"
                          size="sm"
                          variant="ghost"
                          className="h-6 px-2 text-xs"
                          data-testid="ccbill-subaccount-clear-salt"
                          onClick={() =>
                            updateRow(row.id, { clearSalt: !row.clearSalt })
                          }
                        >
                          {effectiveClearSalt
                            ? text("Keep salt")
                            : text("Clear salt")}
                        </Button>
                      )}
                    </div>
                  )}
                </div>
                <SecretInput
                  id={adminId(`${rowPrefix}-salt`)}
                  name={`salt.${num || idx}`}
                  placeholder={
                    mode === "edit" &&
                    effectiveSaltConfigured &&
                    !effectiveClearSalt
                      ? text("Leave blank to keep")
                      : text("Optional — only needed for new checkouts")
                  }
                  value={row.salt}
                  onChange={(event) =>
                    updateRow(row.id, {
                      salt: event.target.value,
                      clearSalt: false,
                    })
                  }
                />
              </div>
            </div>
          )
        })}
      </div>
      <div>
        <Button
          type="button"
          size="sm"
          variant="outline"
          data-testid="ccbill-add-subaccount"
          onClick={addRow}
        >
          <AdminMessage id={"Add subaccount"} />
        </Button>
      </div>
    </section>
  )
}

export function PSPCredentialInputs({
  idPrefix,
  rail,
  credentialKeys,
  existing,
  webhookSecretRing,
  onRevokeWebhookSecret,
  revokingWebhookSecretId = null,
  disableWebhookActions = false,
  outboundIPs,
  outboundIPsSource,
  values,
  onChange,
  showNeverShownNote = false,
}: {
  idPrefix: string
  rail?: string
  credentialKeys: string[]
  existing?: Record<string, PSPCredential>
  webhookSecretRing?: SecretRing
  onRevokeWebhookSecret?: (id: string) => void | Promise<void>
  revokingWebhookSecretId?: string | null
  disableWebhookActions?: boolean
  outboundIPs?: string[]
  outboundIPsSource?: "configured" | "detected"
  values: Record<string, string>
  onChange: (next: Record<string, string>) => void
  showNeverShownNote?: boolean
}) {
  const { id: adminId, text } = useAdminUI()
  const editableKeys = credentialKeys
  const firstDataLinkKey = editableKeys.find(
    (name) => name === "datalink_username" || name === "datalink_password"
  )
  const showDataLinkSetup =
    (rail === undefined || rail === "ccbill") && Boolean(firstDataLinkKey)
  if (editableKeys.length === 0) return null
  return (
    <div className="grid gap-3" data-testid="psp-secrets">
      {editableKeys.map((name) => {
        const slot = existing?.[name]
        const set = !!slot?.configured
        const infoText = CREDENTIAL_INFO[name]
        const hintText = CREDENTIAL_HINT[name]
        const isRotatedWebhookSlot = ROTATED_WEBHOOK_SLOTS.has(name)
        return (
          <React.Fragment key={name}>
            {showDataLinkSetup && name === firstDataLinkKey && (
              <CCBillDataLinkSetup
                outboundIPs={outboundIPs}
                outboundIPsSource={outboundIPsSource}
              />
            )}
            <Field
              label={text(credentialLabel(name))}
              hint={hintText ? text(hintText) : undefined}
              info={infoText ? <p>{text(infoText)}</p> : undefined}
              id={`${idPrefix}-${name}`}
            >
              {existing && (
                <p className="text-xs text-muted-foreground">
                  {text(
                    set
                      ? "Set"
                      : slot?.required
                        ? "Not set: required"
                        : "Not set"
                  )}
                  {slot?.validated_at &&
                    `${text("; the provider last accepted it ")}${formatDate(slot.validated_at)}`}
                </p>
              )}
              {isRotatedWebhookSlot && webhookSecretRing && (
                <RotatingSecretList
                  ring={webhookSecretRing}
                  kind={name === "webhook_token" ? "token" : "secret"}
                  onRevoke={onRevokeWebhookSecret}
                  revokingId={revokingWebhookSecretId}
                  disabled={disableWebhookActions}
                />
              )}
              {UNMASKED_CREDENTIAL_FIELDS.has(name) ? (
                <Input
                  id={adminId(`${idPrefix}-${name}`)}
                  name={name}
                  type="text"
                  autoComplete="off"
                  autoCorrect="off"
                  autoCapitalize="off"
                  spellCheck={false}
                  placeholder={
                    existing
                      ? text(set ? "Leave blank to keep" : "")
                      : undefined
                  }
                  value={values[name] ?? ""}
                  onChange={(event) =>
                    onChange({
                      ...values,
                      [name]: event.target.value,
                    })
                  }
                />
              ) : (
                <SecretInput
                  id={adminId(`${idPrefix}-${name}`)}
                  name={name}
                  placeholder={
                    existing
                      ? text(set ? "Leave blank to keep" : "")
                      : undefined
                  }
                  value={values[name] ?? ""}
                  onChange={(event) =>
                    onChange({
                      ...values,
                      [name]: event.target.value,
                    })
                  }
                />
              )}
              {existing && isRotatedWebhookSlot && set && (
                <p className="text-xs text-muted-foreground">
                  <AdminMessage
                    id={
                      name === "webhook_token"
                        ? "Replacing this token automatically keeps the previous one accepted for 24 hours."
                        : "Replacing this secret automatically keeps the previous one accepted for 24 hours."
                    }
                  />
                </p>
              )}
            </Field>
          </React.Fragment>
        )
      })}
      {showNeverShownNote && (
        <p className="text-xs text-muted-foreground">
          <AdminMessage id={"Saved values are never shown."} />
        </p>
      )}
    </div>
  )
}

function CardVaultInfoContent() {
  return (
    <>
      <p>
        <AdminMessage
          id={
            "Controls where new customer cards captured through this PSP are stored. Self-vaulted cards stay inside this PSP account and can only be charged through it."
          }
        />
      </p>
      <p>
        <AdminMessage
          id={
            "An external card vault (such as Basis Theory or HyperSwitch) stores cards outside the PSP so you keep portable custody. Switching this setting only affects new cards; existing saved cards and subscriptions stay where they were saved."
          }
        />
      </p>
    </>
  )
}

function singleVaultOptionHint(rail: string): string {
  if (rail === "nmi") {
    return "Add a Basis Theory vault in Card vaults (or configure HyperSwitch in your deployment) to store cards outside this PSP."
  }
  return "Stripe stores saved cards in its own vault. External card vaults (Basis Theory, HyperSwitch) are currently supported on NMI."
}

export function railSupportsCardVaultSelection(rail: string): boolean {
  return rail === "nmi" || rail === "stripe"
}

export function editPSPCardVaultOptions(
  psp: Pick<PSP, "rail" | "card_storage_options">
): string[] {
  if (!railSupportsCardVaultSelection(psp.rail)) return []
  const storageOptions = psp.card_storage_options ?? []
  return storageOptions.length > 0 ? storageOptions : [""]
}

export function PSPCardVaultSelectField({
  rail,
  id,
  options,
  value,
  vaultKinds,
  onChange,
  hint,
  archivedCurrentVault,
}: {
  rail: string
  id: string
  options: string[]
  value: string
  vaultKinds: Record<string, string>
  onChange: (value: string) => void
  hint?: string
  archivedCurrentVault?: string
}) {
  const { text: adminText, id: adminId } = useAdminUI()
  if (!railSupportsCardVaultSelection(rail) || options.length === 0) return null
  return (
    <Field
      label={adminText("Card vault")}
      id={id}
      hint={hint}
      info={<CardVaultInfoContent />}
    >
      <select
        id={adminId(id)}
        className="w-full rounded-md border bg-background p-2 text-sm"
        value={archivedCurrentVault || options.includes(value) ? value : ""}
        onChange={(event) => onChange(event.target.value)}
      >
        {archivedCurrentVault && (
          <option value={archivedCurrentVault}>
            {adminText(
              cardStorageLabel(rail, archivedCurrentVault, vaultKinds)
            )}{" "}
            ({adminText("Archived")})
          </option>
        )}
        {options.map((option) => (
          <option key={option} value={option}>
            {adminText(cardStorageLabel(rail, option, vaultKinds))}
          </option>
        ))}
      </select>
      {options.length === 1 && !archivedCurrentVault && (
        <p className="text-xs text-muted-foreground">
          {adminText(singleVaultOptionHint(rail))}
        </p>
      )}
    </Field>
  )
}

function addCardVaultOptions(
  rail: string,
  environment: string,
  cardVaults: CardVault[],
  platformVaultClasses: Set<"live" | "test">
): string[] {
  const options = [""]
  if (!environment) return options
  const envClass = vaultEnvironmentClass(environment)
  const matching = cardVaults
    .filter(
      (v) =>
        !v.archived &&
        v.environment === envClass &&
        cardVaultSupportsRail(v.kind, rail)
    )
    .map((v) => v.key)
    .sort()
  options.push(...matching)
  if (rail === "nmi" && platformVaultClasses.has(envClass)) {
    options.push("platform")
  }
  return options
}

export function EditPSPDialogFooter({
  saveDisabled,
  saving,
  hasEditableCredentials,
}: {
  saveDisabled: boolean
  saving: boolean
  hasEditableCredentials: boolean
}) {
  const { text } = useAdminUI()
  return (
    <DialogFooter>
      <Button type="submit" disabled={saveDisabled}>
        {saving
          ? text(hasEditableCredentials ? "Checking…" : "Saving…")
          : text("Save")}
      </Button>
    </DialogFooter>
  )
}

// EditPSPDialog edits one PSP: on card rails its account is fixed, on Solana
// its treasury wallet address is editable, its public settings are shown and
// editable, and its secrets are write-only. The provider checks new
// credentials before anything is saved, so one it refuses changes nothing.
// The edit names the revision read when the dialog opened, and secret fields
// clear whenever it closes.
export function EditPSPDialog({
  psp,
  vaultKinds,
  settingFields,
  credentialKeys,
  publicUrl,
  publicUrlLoading,
  outboundIPs,
  outboundIPsSource,
}: {
  psp: PSP
  vaultKinds: Record<string, string>
  settingFields?: string[]
  credentialKeys: string[]
  publicUrl?: string
  publicUrlLoading?: boolean
  outboundIPs?: string[]
  outboundIPsSource?: "configured" | "detected"
}) {
  const {
    toast,
    toastApiError,
    toastStaleEdit,
    adminMutations,
    selectedMerchant,
  } = useAdminServices()

  const { id: adminId, text } = useAdminUI()

  const [open, setOpen] = React.useState(false)
  const [mutatedPsp, setMutatedPsp] = React.useState<PSP | null>(null)
  const [revealedCCBillToken, setRevealedCCBillToken] = React.useState<
    string | null
  >(null)
  const [rotatingToken, setRotatingToken] = React.useState(false)
  const [revokingSecretId, setRevokingSecretId] = React.useState<string | null>(
    null
  )
  const rotatingRef = React.useRef(false)
  const revokingRef = React.useRef(false)
  const [merchant] = React.useState(() => selectedMerchant() ?? "")
  const revision = React.useRef(psp.revision)
  const livePsp =
    mutatedPsp && mutatedPsp.revision >= psp.revision ? mutatedPsp : psp
  const queryClient = useQueryClient()
  const updatePSP = useMutation(adminMutations.updatePSP(queryClient))
  const credentials = livePsp.credentials ?? {}
  const editableCredentialKeys = credentialKeys
  const isSolana = livePsp.rail === "solana"
  const isCCBill = livePsp.rail === "ccbill"
  const inputCredentialKeys = isCCBill
    ? editableCredentialKeys.filter((name) => name !== "webhook_token")
    : editableCredentialKeys
  const ccbillTokenConfigured =
    isCCBill &&
    Boolean(
      credentials.webhook_token?.configured ||
      livePsp.webhook_secret_ring?.current
    )
  const currentTreasury = livePsp.treasury ?? ""
  const settingKeys = pspSettingFieldKeys(
    livePsp.rail,
    settingFields ? { fields: settingFields } : undefined
  )
  const currentSettings: Record<string, string> = Object.fromEntries(
    settingKeys.map((key) => [key, readPSPSettingValue(livePsp, key)])
  )
  const selectableVaultOptions = editPSPCardVaultOptions(livePsp)
  const storage = livePsp.card_vault ?? ""
  const hasArchivedCurrentVault =
    storage !== "" && !selectableVaultOptions.includes(storage)
  const currentValues = () => ({
    treasury: currentTreasury,
    settings: { ...currentSettings },
    subaccounts: isCCBill
      ? ccbillSubaccountDraftsFromPSP(livePsp.subaccounts)
      : ([] as CCBillSubaccountDraft[]),
    storage,
    credentials: {} as Record<string, string>,
  })
  const form = useForm({
    defaultValues: currentValues(),
    onSubmit: async ({ value }) => {
      const supplied = Object.fromEntries(
        Object.entries(value.credentials).filter(([, item]) => item.trim())
      )
      const settingUpdates: Record<string, string> = {}
      for (const key of settingKeys) {
        const nextVal = (value.settings[key] ?? "").trim()
        if (nextVal !== (currentSettings[key] ?? "")) {
          settingUpdates[key] = nextVal
        }
      }
      const nextTreasury = value.treasury.trim()
      const treasuryChanged =
        isSolana && nextTreasury !== "" && nextTreasury !== currentTreasury
      try {
        if ((selectedMerchant() ?? "") !== merchant)
          throw new Error("Merchant changed; reopen this form")
        const params: UpdatePSPParams = {
          expected_revision: revision.current,
          credentials: supplied,
          ...settingUpdates,
        }
        if (treasuryChanged) params.treasury = nextTreasury
        if (
          isCCBill &&
          ccbillSubaccountsDirty(livePsp.subaccounts, value.subaccounts)
        ) {
          params.subaccounts = buildCCBillSubaccountParams(value.subaccounts)
        }
        if (!isCCBill && value.storage !== storage)
          params.card_vault = value.storage
        await updatePSP.mutateAsync({ id: psp.id, psp: params })
        toast.success(`${psp.key} saved`)
        close(false)
      } catch (err) {
        if (err instanceof ApiError && err.revisionMismatch) {
          toastStaleEdit(`PSP ${psp.key}`)
          close(false)
          return
        }
        toastApiError(err, "Edit PSP")
      } finally {
        updatePSP.reset()
      }
    },
  })

  const close = (next: boolean) => {
    if (!next) {
      setRevealedCCBillToken(null)
    }
    setMutatedPsp(null)
    form.reset(currentValues())
    if (next) revision.current = psp.revision
    setOpen(next)
  }

  const handleGenerateOrRotateCCBillToken = async () => {
    if (
      rotatingRef.current ||
      revokingRef.current ||
      rotatingToken ||
      updatePSP.isPending
    )
      return
    const wasConfigured = ccbillTokenConfigured
    const token = generateWebhookToken()
    rotatingRef.current = true
    setRotatingToken(true)
    try {
      if ((selectedMerchant() ?? "") !== merchant)
        throw new Error("Merchant changed; reopen this form")
      const updated = await updatePSP.mutateAsync({
        id: livePsp.id,
        psp: {
          expected_revision: revision.current,
          credentials: { webhook_token: token },
        },
      })
      revision.current = updated.revision
      setMutatedPsp(updated)
      setRevealedCCBillToken(token)
      toast.success(
        wasConfigured
          ? text("Webhook token rotated")
          : text("Webhook token generated")
      )
    } catch (err) {
      if (err instanceof ApiError && err.revisionMismatch) {
        toastStaleEdit(`PSP ${livePsp.key}`)
        close(false)
        return
      }
      toastApiError(
        err,
        wasConfigured
          ? text("Rotate webhook token")
          : text("Generate webhook token")
      )
    } finally {
      rotatingRef.current = false
      setRotatingToken(false)
      updatePSP.reset()
    }
  }

  const handleRevokeWebhookSecret = async (secretId: string) => {
    if (
      revokingRef.current ||
      rotatingRef.current ||
      rotatingToken ||
      updatePSP.isPending
    )
      return
    revokingRef.current = true
    setRevokingSecretId(secretId)
    try {
      if ((selectedMerchant() ?? "") !== merchant)
        throw new Error("Merchant changed; reopen this form")
      const updated = await updatePSP.mutateAsync({
        id: livePsp.id,
        psp: {
          expected_revision: revision.current,
          revoke_webhook_secret_id: secretId,
        },
      })
      revision.current = updated.revision
      setMutatedPsp(updated)
      toast.success(
        isCCBill
          ? text("Retiring webhook token revoked")
          : text("Retiring webhook secret revoked")
      )
    } catch (err) {
      if (err instanceof ApiError && err.revisionMismatch) {
        toastStaleEdit(`PSP ${livePsp.key}`)
        close(false)
        return
      }
      toastApiError(err, text("Revoke"))
    } finally {
      revokingRef.current = false
      setRevokingSecretId(null)
      updatePSP.reset()
    }
  }
  const identity: [string, string][] = [
    ["Provider", railName(psp.rail)],
    ["Environment", environmentLabel(psp.environment)],
    ...Object.entries(ACCOUNT_FIELDS)
      .filter(
        ([name]) => !(isSolana && name === "treasury") && psp[name as keyof PSP]
      )
      .map(
        ([name, field]) =>
          [field.label, String(psp[name as keyof PSP])] as [string, string]
      ),
  ]

  return (
    <Dialog
      open={open}
      onOpenChange={(next) => {
        if (!next && (rotatingRef.current || revokingRef.current)) return
        close(next)
      }}
    >
      <DialogTrigger
        render={
          <Button variant="outline" size="sm">
            <AdminMessage id={"Edit"} />
          </Button>
        }
      />
      <DialogContent className={DIALOG_FORM}>
        <DialogHeader>
          <DialogTitle>
            <AdminMessage id={"Edit "} />
            {psp.key}
          </DialogTitle>
          <DialogDescription>
            <AdminMessage
              id={
                editableCredentialKeys.length > 0
                  ? "New credentials are checked with the provider before anything is saved; if the check fails, nothing changes."
                  : isSolana
                    ? "Update the Solana wallet address where customer payments are received."
                    : "Update this PSP's settings."
              }
            />
          </DialogDescription>
        </DialogHeader>
        <form
          onSubmit={(event) => {
            event.preventDefault()
            event.stopPropagation()
            void form.handleSubmit()
          }}
          className="grid gap-5"
        >
          <section className="grid gap-2" data-testid="psp-identity">
            <dl className="grid grid-cols-[auto_1fr] gap-x-4 gap-y-1 text-sm">
              {identity.map(([label, value]) => (
                <React.Fragment key={label}>
                  <dt className="text-muted-foreground">{text(label)}</dt>
                  <dd className="font-mono break-all">{value}</dd>
                </React.Fragment>
              ))}
            </dl>
            {!isSolana && (
              <p className="text-xs text-muted-foreground">
                <AdminMessage
                  id={
                    "To use a different account, add a new PSP and archive this one."
                  }
                />
              </p>
            )}
          </section>
          {isSolana && (
            <form.Field
              name="treasury"
              validators={{
                onChange: ({ value }) =>
                  value.trim()
                    ? undefined
                    : text("Enter a Solana treasury wallet address"),
              }}
            >
              {(field) => (
                <Field
                  label={text(ACCOUNT_FIELDS.treasury.label)}
                  hint={text(ACCOUNT_FIELDS.treasury.hint)}
                  id={`edit-${psp.id}-treasury`}
                >
                  <Input
                    id={adminId(`edit-${psp.id}-treasury`)}
                    className="font-mono"
                    autoComplete="off"
                    value={field.state.value}
                    onBlur={field.handleBlur}
                    onChange={(event) => field.handleChange(event.target.value)}
                    aria-invalid={field.state.meta.errors.length > 0}
                  />
                  <FormFieldErrors errors={field.state.meta.errors} />
                  <p className="text-xs text-muted-foreground">
                    <AdminMessage
                      id={
                        "At the time of their creation, recurring subscriptions are bound to your then-current treasury address, and funds will continue to be sent there even if you change your treasury address later. Solana provides no ability to migrate existing subscriptions to new treasury addresses."
                      }
                    />
                  </p>
                </Field>
              )}
            </form.Field>
          )}
          {settingKeys.length > 0 && (
            <form.Field name="settings">
              {(field) => (
                <PSPSettingFields
                  idPrefix={`edit-${psp.id}-setting`}
                  fieldKeys={settingKeys}
                  values={field.state.value}
                  onChange={field.handleChange}
                />
              )}
            </form.Field>
          )}
          {!isCCBill && selectableVaultOptions.length > 0 && (
            <form.Field name="storage">
              {(field) => (
                <Field
                  label={text("Card vault")}
                  hint={text(
                    "Changing this moves no saved card; existing cards and subscriptions keep where they are."
                  )}
                  info={<CardVaultInfoContent />}
                  id={`edit-${psp.id}-storage`}
                >
                  <select
                    id={adminId(`edit-${psp.id}-storage`)}
                    className="w-full rounded-md border bg-background p-2 text-sm"
                    value={field.state.value}
                    onChange={(event) => field.handleChange(event.target.value)}
                  >
                    {hasArchivedCurrentVault && (
                      <option value={storage} disabled>
                        {`${text(cardStorageLabel(psp.rail, storage, vaultKinds))} (${text("Archived")})`}
                      </option>
                    )}
                    {selectableVaultOptions.map((option) => (
                      <option key={option} value={option}>
                        {text(cardStorageLabel(psp.rail, option, vaultKinds))}
                      </option>
                    ))}
                  </select>
                  {storage === "" && selectableVaultOptions.length === 1 && (
                    <p className="text-xs text-muted-foreground">
                      {text(singleVaultOptionHint(psp.rail))}
                    </p>
                  )}
                </Field>
              )}
            </form.Field>
          )}
          <PSPWebhookSetup
            rail={livePsp.rail}
            publicUrl={publicUrl}
            publicUrlLoading={publicUrlLoading}
            account={pspWebhookAccount(livePsp)}
            ccbillToken={
              revealedCCBillToken ||
              livePsp.webhook_secret_ring?.current?.value ||
              undefined
            }
            ccbillTokenConfigured={ccbillTokenConfigured}
            ccbillTokenJustRotated={Boolean(revealedCCBillToken)}
          />
          {isCCBill && editableCredentialKeys.includes("webhook_token") && (
            <CCBillWebhookTokenControl
              configured={ccbillTokenConfigured}
              ring={livePsp.webhook_secret_ring}
              busy={rotatingToken || updatePSP.isPending}
              revokingId={revokingSecretId}
              onGenerateOrRotate={() =>
                void handleGenerateOrRotateCCBillToken()
              }
              onRevoke={(secretId) => void handleRevokeWebhookSecret(secretId)}
            />
          )}
          {isCCBill && (
            <form.Field name="subaccounts">
              {(field) => (
                <CCBillSubaccountsEditor
                  idPrefix={`edit-${livePsp.id}`}
                  mode="edit"
                  rows={field.state.value}
                  onChange={field.handleChange}
                />
              )}
            </form.Field>
          )}
          {inputCredentialKeys.length > 0 && (
            <form.Field name="credentials">
              {(field) => (
                <PSPCredentialInputs
                  idPrefix={`edit-${livePsp.id}`}
                  rail={livePsp.rail}
                  credentialKeys={inputCredentialKeys}
                  existing={credentials}
                  webhookSecretRing={livePsp.webhook_secret_ring}
                  onRevokeWebhookSecret={(secretId) =>
                    void handleRevokeWebhookSecret(secretId)
                  }
                  revokingWebhookSecretId={revokingSecretId}
                  disableWebhookActions={rotatingToken || updatePSP.isPending}
                  outboundIPs={outboundIPs}
                  outboundIPsSource={outboundIPsSource}
                  values={field.state.value}
                  onChange={field.handleChange}
                  showNeverShownNote
                />
              )}
            </form.Field>
          )}
          <form.Subscribe
            selector={(state) =>
              [
                state.values.treasury,
                state.values.credentials,
                state.values.settings,
                state.values.subaccounts,
                state.values.storage,
                state.isSubmitting,
              ] as const
            }
          >
            {([
              treasuryValue,
              values,
              settingsValues,
              subaccountsValue,
              storageValue,
              isSubmitting,
            ]) => {
              const treasuryTrimmed = treasuryValue.trim()
              const treasuryInvalid = isSolana && !treasuryTrimmed
              const treasuryDirty =
                isSolana && treasuryTrimmed !== currentTreasury
              const settingsDirty = settingKeys.some(
                (key) =>
                  (settingsValues[key] ?? "").trim() !==
                  (currentSettings[key] ?? "")
              )
              const subaccountsDirty =
                isCCBill &&
                ccbillSubaccountsDirty(livePsp.subaccounts, subaccountsValue)
              const subaccountsInvalid =
                isCCBill && !ccbillSubaccountsValid(subaccountsValue)
              const dirty =
                treasuryDirty ||
                Object.values(values).some((value) => value.trim()) ||
                settingsDirty ||
                subaccountsDirty ||
                (!isCCBill && storageValue !== storage)
              return (
                <EditPSPDialogFooter
                  saveDisabled={
                    isSubmitting ||
                    rotatingToken ||
                    revokingSecretId !== null ||
                    treasuryInvalid ||
                    subaccountsInvalid ||
                    !dirty
                  }
                  saving={isSubmitting}
                  hasEditableCredentials={inputCredentialKeys.length > 0}
                />
              )
            }}
          </form.Subscribe>
        </form>
      </DialogContent>
    </Dialog>
  )
}

// Each rail names its account in its own terms, read off its own dashboard.
// Naming where is the only way the field is answerable without a support
// ticket.
const ACCOUNT_FIELDS: Record<
  string,
  { label: string; hint: string; info?: string }
> = {
  gateway_id: {
    label: "Gateway ID",
    hint: "The Gateway ID shown in your NMI dashboard.",
    info: "Your NMI merchant Gateway ID from the NMI dashboard. Used to uniquely identify which NMI account this PSP connects to.",
  },
  account_id: {
    label: "Account ID",
    hint: "Your Stripe account ID. It starts with acct_.",
    info: "Your Stripe account identifier (starts with acct_). OpenRails checks that your API keys belong to this exact Stripe account.",
  },
  client_accnum: {
    label: "Client account number",
    hint: "Your CCBill account number, such as 945280.",
    info: "Your numeric CCBill client account number (for example 945280) that identifies your merchant account at CCBill.",
  },
  treasury: {
    label: "Treasury Address",
    hint: "Solana public key (wallet address) where customer payments are received.",
  },
}

// What each environment means for money, in the merchant's words.
const ENVIRONMENT_LABELS: Record<string, string> = {
  live: "Live: real money",
  test: "Test: the provider's own system, no money moves",
  sandbox: "Sandbox: the provider's separate sandbox",
  mainnet: "Mainnet: real money",
  devnet: "Devnet: Solana's development network",
  testnet: "Testnet: Solana's test network",
}

// Crisp provider names in the Add a PSP dropdown (NMI, CCBill, Stripe, Solana).
function railProviderLabel(rail: string, displayName: string): string {
  return RAIL_NAMES[rail] ?? (displayName || rail)
}

export function buildCreatePSPPayload({
  value,
  definition,
  eligibleVaults,
}: {
  value: {
    rail: string
    environment: string
    key: string
    card_vault: string
    account: Record<string, string>
    settings: Record<string, string>
    subaccounts?: CCBillSubaccountDraft[]
    credentials: Record<string, string>
  }
  definition?: Pick<
    RailDefinition,
    "account_fields" | "fields" | "credential_keys"
  >
  eligibleVaults: string[]
}): CreatePSPParams {
  const { setupKeys } = splitPSPCredentialKeys(
    definition?.credential_keys ?? []
  )
  const credentials = Object.fromEntries(
    setupKeys
      .map((name) => [name, (value.credentials[name] ?? "").trim()] as const)
      .filter(([, item]) => item !== "")
  )
  const settingKeys = pspSettingFieldKeys(value.rail, definition)
  const settings = Object.fromEntries(
    settingKeys
      .map((name) => [name, (value.settings[name] ?? "").trim()] as const)
      .filter(([, item]) => item !== "")
  )
  const cardVault =
    value.rail !== "ccbill" &&
    value.card_vault &&
    eligibleVaults.includes(value.card_vault)
      ? value.card_vault
      : ""
  return {
    key: value.key.trim().toLowerCase(),
    rail: value.rail as PSP["rail"],
    environment: value.environment as PSP["environment"],
    ...(cardVault ? { card_vault: cardVault } : {}),
    ...Object.fromEntries(
      (definition?.account_fields ?? []).map((name) => [
        name,
        (value.account[name] ?? "").trim(),
      ])
    ),
    ...settings,
    ...(value.rail === "ccbill" && (value.subaccounts?.length ?? 0) > 0
      ? { subaccounts: buildCCBillSubaccountParams(value.subaccounts!) }
      : {}),
    ...(Object.keys(credentials).length ? { credentials } : {}),
  }
}

export function webhookOnboardingSuffix(rail: string): string {
  switch (rail) {
    case "nmi":
      return " was created. Add this webhook URL in your provider's dashboard, then save the signing secret below — or skip for now and finish later from Edit."
    case "ccbill":
      return " was created. Copy this Webhook URL into CCBill Admin for each configured subaccount — or finish later from Edit."
    case "stripe":
      return " was created. If you manage this endpoint manually in Stripe, copy the URL below and save its signing secret — or finish later from Edit."
    default:
      return " was created. Configure this webhook URL in your provider's dashboard, or finish later from Edit."
  }
}

export function webhookSaveButtonLabel(rail: string): string {
  return rail === "ccbill" ? "Save webhook token" : "Save webhook secret"
}

export function webhookSavedToastMessage(rail: string): string {
  return rail === "ccbill" ? "Webhook token saved" : "Webhook secret saved"
}

export function AddPSPWebhookStep({
  psp,
  account,
  webhookCredentialKeys,
  credentials,
  onCredentialsChange,
  revealedCCBillToken,
  onGenerateOrRotateCCBillToken,
  onRevokeWebhookSecret,
  revokingWebhookSecretId = null,
  publicUrl,
  publicUrlLoading,
  saving,
  onSave,
  onSkip,
}: {
  psp: Pick<
    PSP,
    "id" | "key" | "rail" | "gateway_id" | "account_id" | "client_accnum"
  > & {
    credentials?: PSP["credentials"]
    webhook_secret_ring?: PSP["webhook_secret_ring"]
  }
  account: PSPWebhookAccount
  webhookCredentialKeys: string[]
  credentials: Record<string, string>
  onCredentialsChange: (next: Record<string, string>) => void
  revealedCCBillToken?: string | null
  onGenerateOrRotateCCBillToken?: () => void | Promise<void>
  onRevokeWebhookSecret?: (id: string) => void | Promise<void>
  revokingWebhookSecretId?: string | null
  publicUrl?: string
  publicUrlLoading?: boolean
  saving: boolean
  onSave: () => void
  onSkip: () => void
}) {
  const { text } = useAdminUI()
  const isCCBill = psp.rail === "ccbill"
  const hasWebhookCredentialInputs = webhookCredentialKeys.length > 0
  const hasEnteredSecret = webhookCredentialKeys.some(
    (name) => (credentials[name] ?? "").trim() !== ""
  )
  const existingCredentials = psp.credentials ?? undefined
  const hasAnyConfiguredWebhook = webhookCredentialKeys.some((name) =>
    Boolean(existingCredentials?.[name]?.configured)
  )
  const ccbillTokenConfigured =
    isCCBill &&
    Boolean(
      existingCredentials?.webhook_token?.configured ||
      psp.webhook_secret_ring?.current
    )
  const webhookCredentialsAlreadyConfigured =
    hasWebhookCredentialInputs &&
    (psp.rail === "stripe"
      ? Boolean(existingCredentials?.webhook_signing_secret?.configured)
      : isCCBill
        ? ccbillTokenConfigured
        : webhookCredentialKeys.every((name) =>
            Boolean(existingCredentials?.[name]?.configured)
          ))
  const saveLabel = webhookSaveButtonLabel(psp.rail)

  return (
    <form
      onSubmit={(event) => {
        event.preventDefault()
        event.stopPropagation()
        if (
          !isCCBill &&
          hasWebhookCredentialInputs &&
          hasEnteredSecret &&
          !saving
        ) {
          onSave()
        }
      }}
      className="grid gap-4"
      data-testid="psp-webhook-onboarding"
    >
      <div className="grid gap-3">
        <PSPWebhookSetup
          rail={psp.rail}
          publicUrl={publicUrl}
          publicUrlLoading={publicUrlLoading}
          account={account}
          ccbillToken={
            revealedCCBillToken ||
            psp.webhook_secret_ring?.current?.value ||
            undefined
          }
          ccbillTokenConfigured={ccbillTokenConfigured}
          ccbillTokenJustRotated={Boolean(revealedCCBillToken)}
        />
        {isCCBill && hasWebhookCredentialInputs ? (
          <CCBillWebhookTokenControl
            configured={ccbillTokenConfigured}
            ring={psp.webhook_secret_ring}
            busy={saving}
            revokingId={revokingWebhookSecretId}
            onGenerateOrRotate={onGenerateOrRotateCCBillToken ?? (() => {})}
            onRevoke={onRevokeWebhookSecret}
          />
        ) : (
          hasWebhookCredentialInputs && (
            <PSPCredentialInputs
              idPrefix={`pv-webhook-${psp.id}`}
              credentialKeys={webhookCredentialKeys}
              existing={
                hasAnyConfiguredWebhook ? existingCredentials : undefined
              }
              webhookSecretRing={psp.webhook_secret_ring}
              onRevokeWebhookSecret={onRevokeWebhookSecret}
              revokingWebhookSecretId={revokingWebhookSecretId}
              disableWebhookActions={saving}
              values={credentials}
              onChange={onCredentialsChange}
              showNeverShownNote
            />
          )
        )}
      </div>
      <DialogFooter>
        {isCCBill && hasWebhookCredentialInputs ? (
          <Button
            type="button"
            variant={ccbillTokenConfigured ? "default" : "outline"}
            disabled={saving || revokingWebhookSecretId !== null}
            onClick={onSkip}
          >
            <AdminMessage
              id={ccbillTokenConfigured ? "Done" : "Skip for now"}
            />
          </Button>
        ) : hasWebhookCredentialInputs ? (
          <>
            <Button
              type="button"
              variant="outline"
              disabled={saving}
              onClick={onSkip}
            >
              <AdminMessage
                id={
                  webhookCredentialsAlreadyConfigured ? "Done" : "Skip for now"
                }
              />
            </Button>
            <Button type="submit" disabled={saving || !hasEnteredSecret}>
              {saving ? text("Saving…") : text(saveLabel)}
            </Button>
          </>
        ) : (
          <Button type="button" onClick={onSkip}>
            <AdminMessage id={"Done"} />
          </Button>
        )}
      </DialogFooter>
    </form>
  )
}

interface AddPSPWebhookState {
  psp: PSP
  account: PSPWebhookAccount
  webhookCredentialKeys: string[]
  credentials: Record<string, string>
  revealedCCBillToken?: string | null
}

export function AddPSPDialog({
  railDefinitions,
  cardVaults,
  vaultKinds,
  platformVaultClasses,
  publicUrl,
  publicUrlLoading,
  outboundIPs,
  outboundIPsSource,
}: {
  railDefinitions: RailDefinition[]
  cardVaults: CardVault[]
  vaultKinds: Record<string, string>
  platformVaultClasses: Set<"live" | "test">
  publicUrl?: string
  publicUrlLoading?: boolean
  outboundIPs?: string[]
  outboundIPsSource?: "configured" | "detected"
}) {
  const {
    toast,
    toastApiError,
    toastStaleEdit,
    adminMutations,
    adminQueries,
    selectedMerchant,
  } = useAdminServices()

  const { text: adminText, id: adminId } = useAdminUI()

  const [open, setOpen] = React.useState(false)
  const [webhookStep, setWebhookStep] =
    React.useState<AddPSPWebhookState | null>(null)
  const [savingWebhook, setSavingWebhook] = React.useState(false)
  const [revokingWebhookSecretId, setRevokingWebhookSecretId] = React.useState<
    string | null
  >(null)
  const creatingRef = React.useRef(false)
  const savingWebhookRef = React.useRef(false)
  const revokingWebhookRef = React.useRef(false)
  const openSessionRef = React.useRef(0)
  const [merchant] = React.useState(() => selectedMerchant() ?? "")
  const queryClient = useQueryClient()
  const createPSP = useMutation(adminMutations.createPSP(queryClient))
  const updatePSP = useMutation(adminMutations.updatePSP(queryClient))

  const emptyFormValues = () => ({
    rail: "",
    environment: "",
    key: "",
    card_vault: "",
    account: {} as Record<string, string>,
    settings: {} as Record<string, string>,
    subaccounts: emptyCCBillSubaccounts(),
    credentials: {} as Record<string, string>,
  })

  const form = useForm({
    defaultValues: emptyFormValues(),
    onSubmit: async ({ value }) => {
      if (creatingRef.current) return
      const session = openSessionRef.current
      creatingRef.current = true
      try {
        if ((selectedMerchant() ?? "") !== merchant)
          throw new Error("Merchant changed; reopen this form")
        const definition = railDefinitions.find((d) => d.rail === value.rail)
        const eligibleVaults = addCardVaultOptions(
          value.rail,
          value.environment,
          cardVaults,
          platformVaultClasses
        )
        const payload = buildCreatePSPPayload({
          value,
          definition,
          eligibleVaults,
        })
        const created = await createPSP.mutateAsync(payload)
        if (openSessionRef.current !== session) return
        form.reset(emptyFormValues())
        toast.success(adminText("PSP added"))
        if (railSupportsWebhookSetup(created.rail)) {
          const { webhookKeys } = splitPSPCredentialKeys(
            definition?.credential_keys ??
              Object.keys(created.credentials ?? {})
          )
          setWebhookStep({
            psp: created,
            account: pspWebhookAccount(created, value.account),
            webhookCredentialKeys: webhookKeys,
            credentials: {},
          })
        } else {
          setOpen(false)
        }
      } catch (err) {
        if (openSessionRef.current !== session) return
        toastApiError(err, "Add PSP")
      } finally {
        creatingRef.current = false
        createPSP.reset()
      }
    },
  })

  const resetAndClose = () => {
    openSessionRef.current += 1
    form.reset(emptyFormValues())
    setWebhookStep(null)
    setSavingWebhook(false)
    setRevokingWebhookSecretId(null)
    creatingRef.current = false
    savingWebhookRef.current = false
    revokingWebhookRef.current = false
    createPSP.reset()
    updatePSP.reset()
    setOpen(false)
  }

  const handleOpenChange = (next: boolean) => {
    if (!next) {
      if (
        creatingRef.current ||
        savingWebhookRef.current ||
        revokingWebhookRef.current
      )
        return
      resetAndClose()
      return
    }
    openSessionRef.current += 1
    form.reset(emptyFormValues())
    setWebhookStep(null)
    setOpen(true)
  }

  const handleGenerateOrRotateOnboardingCCBillToken = async () => {
    if (!webhookStep || savingWebhookRef.current || revokingWebhookRef.current)
      return
    const session = openSessionRef.current
    const stepPsp = webhookStep.psp
    const wasConfigured = Boolean(
      stepPsp.credentials?.webhook_token?.configured ||
      stepPsp.webhook_secret_ring?.current
    )
    const token = generateWebhookToken()
    savingWebhookRef.current = true
    setSavingWebhook(true)
    try {
      if ((selectedMerchant() ?? "") !== merchant)
        throw new Error("Merchant changed; reopen this form")
      const updated = await updatePSP.mutateAsync({
        id: stepPsp.id,
        psp: {
          expected_revision: stepPsp.revision,
          credentials: { webhook_token: token },
        },
      })
      if (openSessionRef.current !== session) return
      setWebhookStep((current) =>
        current
          ? {
              ...current,
              psp: updated,
              account: pspWebhookAccount(updated, current.account),
              revealedCCBillToken: token,
            }
          : current
      )
      toast.success(
        wasConfigured
          ? adminText("Webhook token rotated")
          : adminText("Webhook token generated")
      )
    } catch (err) {
      if (openSessionRef.current !== session) return
      if (err instanceof ApiError && err.revisionMismatch) {
        toastStaleEdit(`PSP ${stepPsp.key}`)
        savingWebhookRef.current = false
        resetAndClose()
        return
      }
      toastApiError(
        err,
        wasConfigured
          ? adminText("Rotate webhook token")
          : adminText("Generate webhook token")
      )
    } finally {
      savingWebhookRef.current = false
      setSavingWebhook(false)
      updatePSP.reset()
    }
  }

  const handleRevokeOnboardingWebhookSecret = async (secretId: string) => {
    if (!webhookStep || revokingWebhookRef.current || savingWebhookRef.current)
      return
    const session = openSessionRef.current
    const stepPsp = webhookStep.psp
    revokingWebhookRef.current = true
    setRevokingWebhookSecretId(secretId)
    try {
      if ((selectedMerchant() ?? "") !== merchant)
        throw new Error("Merchant changed; reopen this form")
      const updated = await updatePSP.mutateAsync({
        id: stepPsp.id,
        psp: {
          expected_revision: stepPsp.revision,
          revoke_webhook_secret_id: secretId,
        },
      })
      if (openSessionRef.current !== session) return
      setWebhookStep((current) =>
        current
          ? {
              ...current,
              psp: updated,
              account: pspWebhookAccount(updated, current.account),
            }
          : current
      )
      toast.success(
        stepPsp.rail === "ccbill"
          ? adminText("Retiring webhook token revoked")
          : adminText("Retiring webhook secret revoked")
      )
    } catch (err) {
      if (openSessionRef.current !== session) return
      if (err instanceof ApiError && err.revisionMismatch) {
        toastStaleEdit(`PSP ${stepPsp.key}`)
        revokingWebhookRef.current = false
        resetAndClose()
        return
      }
      toastApiError(err, adminText("Revoke"))
    } finally {
      revokingWebhookRef.current = false
      setRevokingWebhookSecretId(null)
      updatePSP.reset()
    }
  }

  const handleSaveWebhookSecret = async () => {
    if (!webhookStep || savingWebhookRef.current) return
    const supplied = Object.fromEntries(
      webhookStep.webhookCredentialKeys
        .map(
          (name) =>
            [name, (webhookStep.credentials[name] ?? "").trim()] as const
        )
        .filter(([, item]) => item !== "")
    )
    if (Object.keys(supplied).length === 0) return
    const session = openSessionRef.current
    const stepPsp = webhookStep.psp
    const saveActionLabel = adminText(webhookSaveButtonLabel(stepPsp.rail))
    savingWebhookRef.current = true
    setSavingWebhook(true)
    try {
      if ((selectedMerchant() ?? "") !== merchant)
        throw new Error("Merchant changed; reopen this form")
      await updatePSP.mutateAsync({
        id: stepPsp.id,
        psp: {
          expected_revision: stepPsp.revision,
          credentials: supplied,
        },
      })
      if (openSessionRef.current !== session) return
      toast.success(adminText(webhookSavedToastMessage(stepPsp.rail)))
      savingWebhookRef.current = false
      resetAndClose()
    } catch (err) {
      if (openSessionRef.current !== session) return
      if (err instanceof ApiError && err.revisionMismatch) {
        const nextRevision = err.metadata?.revision
        if (typeof nextRevision === "number") {
          void queryClient.invalidateQueries({
            queryKey: adminQueries.psps().queryKey,
          })
          toastStaleEdit(`PSP ${stepPsp.key}`)
          setWebhookStep((current) =>
            current
              ? {
                  ...current,
                  psp: { ...current.psp, revision: nextRevision },
                }
              : current
          )
          return
        }
        try {
          const page = await queryClient.fetchQuery({
            ...adminQueries.psps(),
            staleTime: 0,
          })
          if (openSessionRef.current !== session) return
          const fresh = page.data.find((item) => item.id === stepPsp.id)
          toastStaleEdit(`PSP ${stepPsp.key}`)
          if (fresh && !fresh.archived) {
            setWebhookStep((current) =>
              current
                ? {
                    ...current,
                    psp: fresh,
                    account: pspWebhookAccount(fresh, current.account),
                  }
                : current
            )
            return
          }
        } catch {
          if (openSessionRef.current !== session) return
          toastStaleEdit(`PSP ${stepPsp.key}`)
        }
        savingWebhookRef.current = false
        resetAndClose()
        return
      }
      toastApiError(err, saveActionLabel)
    } finally {
      savingWebhookRef.current = false
      setSavingWebhook(false)
      updatePSP.reset()
    }
  }

  return (
    <Dialog open={open} onOpenChange={handleOpenChange}>
      <DialogTrigger
        render={
          <Button size="sm">
            <AdminMessage id={"Add PSP"} />
          </Button>
        }
      />
      <DialogContent className={DIALOG_FORM}>
        {webhookStep ? (
          <>
            <DialogHeader>
              <DialogTitle>
                <AdminMessage id={"Set up webhooks"} />
              </DialogTitle>
              <DialogDescription>
                <AdminMessage id={"PSP "} />
                <code className="font-mono">{webhookStep.psp.key}</code>
                <AdminMessage
                  id={webhookOnboardingSuffix(webhookStep.psp.rail)}
                />
              </DialogDescription>
            </DialogHeader>
            <AddPSPWebhookStep
              psp={webhookStep.psp}
              account={webhookStep.account}
              webhookCredentialKeys={webhookStep.webhookCredentialKeys}
              credentials={webhookStep.credentials}
              onCredentialsChange={(next) =>
                setWebhookStep((current) =>
                  current ? { ...current, credentials: next } : current
                )
              }
              revealedCCBillToken={webhookStep.revealedCCBillToken}
              onGenerateOrRotateCCBillToken={() =>
                void handleGenerateOrRotateOnboardingCCBillToken()
              }
              onRevokeWebhookSecret={(secretId) =>
                void handleRevokeOnboardingWebhookSecret(secretId)
              }
              revokingWebhookSecretId={revokingWebhookSecretId}
              publicUrl={publicUrl}
              publicUrlLoading={publicUrlLoading}
              saving={savingWebhook}
              onSave={() => void handleSaveWebhookSecret()}
              onSkip={() => handleOpenChange(false)}
            />
          </>
        ) : (
          <>
            <DialogHeader>
              <DialogTitle>
                <AdminMessage id={"Add a PSP"} />
              </DialogTitle>
              <DialogDescription>
                <AdminMessage
                  id={
                    "Connect the account that will take money for you. Credentials go straight into the secret store and are never shown again."
                  }
                />
              </DialogDescription>
            </DialogHeader>
            <form
              onSubmit={(event) => {
                event.preventDefault()
                event.stopPropagation()
                void form.handleSubmit()
              }}
              className="grid gap-4"
            >
              <div className="grid gap-3">
                <form.Field
                  name="rail"
                  validators={{
                    onChange: ({ value }) =>
                      value ? undefined : "Choose a payment rail",
                  }}
                >
                  {(field) => (
                    <Field
                      label={adminText("Payment rail")}
                      id={"pv-rail"}
                      info={
                        <p>
                          <AdminMessage
                            id={
                              "The payment processor or network this account runs on (such as NMI, Stripe, CCBill, or Solana). Cannot be changed after creation."
                            }
                          />
                        </p>
                      }
                    >
                      <Select
                        items={railDefinitions.map((definition) => ({
                          value: definition.rail,
                          label: railProviderLabel(
                            definition.rail,
                            definition.display_name
                          ),
                        }))}
                        value={field.state.value || null}
                        onValueChange={(value) => {
                          const nextRail = value ?? ""
                          field.handleChange(nextRail)
                          // Each rail names its account, asks for settings and
                          // credentials, and has environments of its own, so
                          // none carries over; its real-money environment is
                          // the default.
                          form.setFieldValue("account", {})
                          form.setFieldValue("settings", {})
                          form.setFieldValue(
                            "subaccounts",
                            emptyCCBillSubaccounts()
                          )
                          form.setFieldValue("credentials", {})
                          form.setFieldValue("card_vault", "")
                          form.setFieldValue(
                            "environment",
                            railDefinitions.find((d) => d.rail === nextRail)
                              ?.environments[0] ?? ""
                          )
                        }}
                      >
                        <SelectTrigger
                          id={adminId("pv-rail")}
                          className="w-full"
                          aria-invalid={field.state.meta.errors.length > 0}
                        >
                          <SelectValue
                            placeholder={adminText("Pick a rail…")}
                          />
                        </SelectTrigger>
                        <SelectContent>
                          {railDefinitions.map((definition) => (
                            <SelectItem
                              key={definition.rail}
                              value={definition.rail}
                            >
                              {railProviderLabel(
                                definition.rail,
                                definition.display_name
                              )}
                            </SelectItem>
                          ))}
                        </SelectContent>
                      </Select>
                      <FormFieldErrors errors={field.state.meta.errors} />
                    </Field>
                  )}
                </form.Field>
                <form.Subscribe selector={(state) => state.values.rail}>
                  {(rail) => {
                    const environments =
                      railDefinitions.find(
                        (definition) => definition.rail === rail
                      )?.environments ?? []
                    return (
                      <form.Field
                        name="environment"
                        validators={{
                          onChange: ({ value }) =>
                            value
                              ? undefined
                              : "Choose whether it moves real money",
                        }}
                      >
                        {(field) => (
                          <Field
                            label={adminText("Environment")}
                            id={"pv-environment"}
                            hint={adminText(
                              "Whether this PSP moves real money. It is checked with the provider before the PSP is used."
                            )}
                            info={
                              <p>
                                <AdminMessage
                                  id={
                                    "Live (or Mainnet) moves real customer money. Test, Sandbox, Devnet, and Testnet use the provider's test system where no real money moves. OpenRails verifies that your credentials match the chosen environment."
                                  }
                                />
                              </p>
                            }
                          >
                            <Select
                              items={environments.map((environment) => ({
                                value: environment,
                                label: adminText(
                                  ENVIRONMENT_LABELS[environment] ?? environment
                                ),
                              }))}
                              value={field.state.value || null}
                              onValueChange={(value) => {
                                const nextEnv = value ?? ""
                                field.handleChange(nextEnv)
                                const eligible = addCardVaultOptions(
                                  rail,
                                  nextEnv,
                                  cardVaults,
                                  platformVaultClasses
                                )
                                if (
                                  !eligible.includes(
                                    form.getFieldValue("card_vault")
                                  )
                                ) {
                                  form.setFieldValue("card_vault", "")
                                }
                              }}
                            >
                              <SelectTrigger
                                id={adminId("pv-environment")}
                                className="w-full"
                                disabled={!rail}
                                aria-invalid={
                                  field.state.meta.errors.length > 0
                                }
                              >
                                <SelectValue
                                  placeholder={adminText(
                                    "Pick an environment…"
                                  )}
                                />
                              </SelectTrigger>
                              <SelectContent>
                                {environments.map((environment) => (
                                  <SelectItem
                                    key={environment}
                                    value={environment}
                                  >
                                    {adminText(
                                      ENVIRONMENT_LABELS[environment] ??
                                        environment
                                    )}
                                  </SelectItem>
                                ))}
                              </SelectContent>
                            </Select>
                            <FormFieldErrors errors={field.state.meta.errors} />
                          </Field>
                        )}
                      </form.Field>
                    )
                  }}
                </form.Subscribe>
                <form.Field
                  name="key"
                  validators={{
                    onChange: ({ value }) =>
                      /^[a-z0-9][a-z0-9_-]{0,62}$/.test(
                        value.trim().toLowerCase()
                      )
                        ? undefined
                        : "Lowercase letters, digits, - or _",
                  }}
                >
                  {(field) => (
                    <Field
                      label={adminText("Name")}
                      id={"pv-key"}
                      hint={adminText(
                        "Your name for this PSP. Internal only; not displayed to customers."
                      )}
                      info={
                        <p>
                          <AdminMessage
                            id={
                              "An internal identifier you choose for this PSP account in OpenRails (for example nmi-main or stripe-live). Customers never see it, and it cannot be renamed later."
                            }
                          />
                        </p>
                      }
                    >
                      <Input
                        id={adminId("pv-key")}
                        value={field.state.value}
                        onBlur={field.handleBlur}
                        onChange={(event) =>
                          field.handleChange(event.target.value)
                        }
                        aria-invalid={field.state.meta.errors.length > 0}
                      />
                      <FormFieldErrors errors={field.state.meta.errors} />
                    </Field>
                  )}
                </form.Field>
                <form.Subscribe selector={(state) => state.values.rail}>
                  {(rail) => (
                    <form.Field name="account">
                      {(field) => (
                        <>
                          {railDefinitions
                            .find((d) => d.rail === rail)
                            ?.account_fields.map((name) => {
                              const infoText = ACCOUNT_FIELDS[name]?.info
                              return (
                                <Field
                                  key={name}
                                  label={adminText(
                                    ACCOUNT_FIELDS[name]?.label ??
                                      credentialLabel(name)
                                  )}
                                  id={`pv-account-${name}`}
                                  hint={
                                    ACCOUNT_FIELDS[name]?.hint
                                      ? adminText(ACCOUNT_FIELDS[name].hint)
                                      : undefined
                                  }
                                  info={
                                    infoText ? (
                                      <p>{adminText(infoText)}</p>
                                    ) : undefined
                                  }
                                >
                                  <Input
                                    id={adminId(`pv-account-${name}`)}
                                    className={
                                      name === "treasury"
                                        ? "font-mono"
                                        : undefined
                                    }
                                    value={field.state.value[name] ?? ""}
                                    onBlur={field.handleBlur}
                                    onChange={(event) =>
                                      field.handleChange({
                                        ...field.state.value,
                                        [name]: event.target.value,
                                      })
                                    }
                                  />
                                  {name === "treasury" && (
                                    <p className="text-xs text-muted-foreground">
                                      <AdminMessage
                                        id={
                                          "Treasury addresses cannot be changed for existing subscriptions. A new treasury address applies only to new subscriptions as they are created (and one-time payments immediately)."
                                        }
                                      />
                                    </p>
                                  )}
                                </Field>
                              )
                            })}
                        </>
                      )}
                    </form.Field>
                  )}
                </form.Subscribe>
                <form.Subscribe selector={(state) => state.values.rail}>
                  {(rail) => {
                    const selectedProvider = railDefinitions.find(
                      (definition) => definition.rail === rail
                    )
                    const settingKeys = rail
                      ? pspSettingFieldKeys(rail, selectedProvider)
                      : []
                    if (settingKeys.length === 0) return null
                    return (
                      <form.Field name="settings">
                        {(field) => (
                          <PSPSettingFields
                            idPrefix="pv-setting"
                            fieldKeys={settingKeys}
                            values={field.state.value}
                            onChange={field.handleChange}
                          />
                        )}
                      </form.Field>
                    )
                  }}
                </form.Subscribe>
                <form.Subscribe
                  selector={(state) =>
                    [state.values.rail, state.values.environment] as const
                  }
                >
                  {([rail, environment]) => {
                    if (!railSupportsCardVaultSelection(rail)) return null
                    const options = addCardVaultOptions(
                      rail,
                      environment,
                      cardVaults,
                      platformVaultClasses
                    )
                    return (
                      <form.Field name="card_vault">
                        {(field) => (
                          <PSPCardVaultSelectField
                            rail={rail}
                            id="pv-card-vault"
                            options={options}
                            value={field.state.value}
                            vaultKinds={vaultKinds}
                            onChange={(next) => field.handleChange(next)}
                          />
                        )}
                      </form.Field>
                    )
                  }}
                </form.Subscribe>
                <form.Subscribe selector={(state) => state.values.rail}>
                  {(rail) => {
                    if (rail !== "ccbill") return null
                    return (
                      <form.Field name="subaccounts">
                        {(field) => (
                          <CCBillSubaccountsEditor
                            idPrefix="pv-subaccount"
                            mode="create"
                            rows={field.state.value}
                            onChange={field.handleChange}
                          />
                        )}
                      </form.Field>
                    )
                  }}
                </form.Subscribe>
                <form.Subscribe selector={(state) => state.values.rail}>
                  {(rail) => {
                    const selectedProvider = railDefinitions.find(
                      (definition) => definition.rail === rail
                    )
                    const { setupKeys } = splitPSPCredentialKeys(
                      selectedProvider?.credential_keys ?? []
                    )
                    return (
                      <form.Field name="credentials">
                        {(field) => (
                          <PSPCredentialInputs
                            idPrefix="pv-credential"
                            rail={rail}
                            credentialKeys={setupKeys}
                            outboundIPs={outboundIPs}
                            outboundIPsSource={outboundIPsSource}
                            values={field.state.value}
                            onChange={field.handleChange}
                          />
                        )}
                      </form.Field>
                    )
                  }}
                </form.Subscribe>
              </div>
              <DialogFooter>
                <form.Subscribe
                  selector={(state) =>
                    [
                      state.values.rail,
                      state.values.environment,
                      state.values.key,
                      state.values.account,
                      state.values.subaccounts,
                      state.canSubmit,
                      state.isSubmitting,
                    ] as const
                  }
                >
                  {([
                    rail,
                    environment,
                    key,
                    account,
                    subaccounts,
                    canSubmit,
                    isSubmitting,
                  ]) => (
                    <>
                      <Button
                        type="button"
                        variant="outline"
                        disabled={isSubmitting}
                        onClick={() => handleOpenChange(false)}
                      >
                        <AdminMessage id={"Cancel"} />
                      </Button>
                      <Button
                        type="submit"
                        disabled={
                          !rail ||
                          !environment ||
                          !key.trim() ||
                          !railDefinitions
                            .find((d) => d.rail === rail)
                            ?.account_fields.every((name) =>
                              (account[name] ?? "").trim()
                            ) ||
                          (rail === "ccbill" &&
                            !ccbillSubaccountsValid(subaccounts)) ||
                          !canSubmit ||
                          isSubmitting
                        }
                      >
                        {isSubmitting
                          ? adminText("Saving…")
                          : adminText("Add PSP")}
                      </Button>
                    </>
                  )}
                </form.Subscribe>
              </DialogFooter>
            </form>
          </>
        )}
      </DialogContent>
    </Dialog>
  )
}

// hint carries the invisible constraint: where a value comes from, or what
// happens if it is left empty. Anything the control already says is left out.
function Field({
  label,
  id,
  hint,
  info,
  children,
}: {
  label: string
  id: string
  hint?: string
  info?: React.ReactNode
  children: React.ReactNode
}) {
  const { id: adminId } = useAdminUI()

  return (
    <div className="grid gap-1.5">
      <div className="flex items-center gap-1.5">
        <Label htmlFor={adminId(id)}>{label}</Label>
        {info ? <InfoPopover label={label}>{info}</InfoPopover> : null}
      </div>
      {hint ? (
        <p className="text-[13px] text-muted-foreground">{hint}</p>
      ) : null}
      {children}
    </div>
  )
}
