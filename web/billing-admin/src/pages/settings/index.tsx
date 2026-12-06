import { AdminMessage, useAdminUI } from "#orba/ui-context"
import { useAdminContext } from "#orba/context"
import { useAdminServices } from "#orba/context"
import * as React from "react"
import { useSearchParams } from "#orba/router"

import { useForm } from "@tanstack/react-form"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"

import { Badge } from "#orba/components/ui/badge"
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
import { Label } from "#orba/components/ui/label"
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
  MerchantConfigurationState,
  PSP,
  PSPCredential,
  RailDefinition,
  UpdatePSPParams,
} from "@openrails/billing-ui/wire"
import { formatDate } from "#orba/lib/format"
import { DIALOG_FORM } from "#orba/lib/dialog-width"

import { ApiError } from "#orba/lib/api/client"

import {
  settingsTab,
  useMerchantConfig,
  useMerchantConfigEdits,
} from "#orba/lib/capabilities"
import { useConfigurationEdit } from "./configuration-edit"
import {
  RAIL_NAMES,
  cardStorageLabel,
  credentialLabel,
  environmentLabel,
  overlapSlot,
  pspAccount,
  pspStatus,
  pspSubtitle,
  railName,
  toneClass,
} from "#orba/lib/psp-words"
import {
  EditActions,
  ReadOnlyNotice,
  SettingDetail,
  SettingEditField,
} from "./setting-fields"
import { CustodySettings } from "./custody"
import { UsageBillingTab, useUsageBillingShown } from "./usage-billing"
import { ControlsCard } from "./controls"

// Base UI marks a tab's orientation with data-orientation, which tabs.tsx's
// data-horizontal indicator rules never match, so the indicator is placed here.
const LINE_TAB =
  "h-8 flex-none px-0 after:inset-x-0 after:bottom-0 after:h-0.5 after:bg-primary pointer-coarse:h-10"

export function SettingsPage() {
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
        <AdminMessage id={"Settings are the merchant's configuration; your role does not include it."} />
      </p>
    )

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
          {config && (
            <TabsTrigger value="psps" className={LINE_TAB}>
              <AdminMessage id={"PSPs"} />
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
      {config && (
        <TabsContent value="merchant">
          <MerchantSettingsTab />
        </TabsContent>
      )}
      {config && (
        <TabsContent value="psps">
          <PSPsTab />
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
              form="merchant-profile-form"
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
              form="notice-window-form"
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
  const { selectedMerchant, adminQueries } = useAdminServices()

  const psps = useQuery(adminQueries.psps())
  const rails = useQuery(adminQueries.rails())
  const vaults = useQuery(adminQueries.cardVaults())
  const edits = useMerchantConfigEdits()
  if (psps.isPending || rails.isPending)
    return (
      <p className="text-sm text-muted-foreground">
        <AdminMessage id={"Loading…"} />
      </p>
    )

  const railDefinitions = rails.data ?? []
  const vaultKinds: Record<string, string> = Object.fromEntries(
    (vaults.data?.data ?? []).map((v) => [v.key, v.kind])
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
          {edits && (
            <PSPDialog
              key={selectedMerchant() ?? ""}
              railDefinitions={railDefinitions}
            />
          )}
        </div>
        {!psps.data?.data?.length ? (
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
                  <AdminMessage id={"Takes new payments"} />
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
                />
              ))}
            </TableBody>
          </Table>
        )}
      </section>
      <CustodySettings />
    </div>
  )
}

// Credentials are write-only: a PSP shows whether each is set, never a value.
function credentialTitle(c: PSPCredential) {
  if (c.validated_at)
    return `Set; the provider last accepted it ${formatDate(c.validated_at)}`
  return c.configured ? "Set" : c.required ? "Not set: required" : "Not set"
}

function PSPRow({
  psp,
  railDefinitions,
  vaultKinds,
  edits,
}: {
  psp: PSP
  railDefinitions: RailDefinition[]
  vaultKinds: Record<string, string>
  edits: boolean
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
  const [confirmLastOpen, setConfirmLastOpen] = React.useState(false)
  const confirm = useConfirm()
  const [now] = React.useState(() => Date.now())
  const definition = railDefinitions.find((d) => d.rail === psp.rail)
  const credentials = Object.entries(psp.credentials ?? {}).filter(
    ([name]) => !overlapSlot(name)
  )
  const overlap =
    psp.webhook_overlap_expires_at &&
    new Date(psp.webhook_overlap_expires_at).getTime() > now
  const status = pspStatus(psp)
  const account = pspAccount(psp)
  // New payments on or off: off, its subscriptions still renew, and refunds
  // and webhooks still work. Turning one off asks first.
  const setNewPayments = async (on: boolean) => {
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
  // Archive exactly this PSP (#655). It never contacts the provider, so a
  // terminated account archives too. The rail's last active PSP needs an
  // explicit confirmation.
  const archive = async (allowLast: boolean) => {
    if (
      !allowLast &&
      !(await confirm({
        title: `Archive ${psp.key}?`,
        description:
          "New payments stop using it. Existing subscriptions, refunds and webhooks keep using it.",
        confirmLabel: "Archive PSP",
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
      toast.success("PSP archived")
    } catch (err) {
      if (err instanceof ApiError && err.code === "psp_last_active") {
        if (!allowLast) setConfirmLastOpen(true)
        else toastApiError(err, "Archive PSP")
        return
      }
      if (err instanceof ApiError && err.revisionMismatch) {
        toastStaleEdit(`PSP ${psp.key}`)
        return
      }
      toastApiError(err, "Archive PSP")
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
              <AdminMessage id={"Card storage: "} />
              {adminText(cardStorageLabel(psp.rail, psp.card_vault, vaultKinds))}
            </span>
          )}
        </div>
      </TableCell>
      <TableCell className="py-3">
        {environmentLabel(psp.environment)}
      </TableCell>
      <TableCell className="py-3">
        {credentials.length > 0 ? (
          <span className="flex flex-wrap gap-1">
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
        {overlap && (
          <p className="mt-1 text-xs text-muted-foreground">
            <AdminMessage id={"The previous webhook secret is still accepted until "} />
            {formatDate(psp.webhook_overlap_expires_at)}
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
          <div className="flex items-center gap-2">
            <Switch
              aria-label={`${psp.key} ${adminText("takes new payments")}`}
              checked={psp.takes_new_payments}
              disabled={!edits || updatePSP.isPending}
              onCheckedChange={(on) => void setNewPayments(on)}
            />
            <span className="text-sm">
              {adminText(psp.takes_new_payments ? "On" : "Off")}
            </span>
          </div>
        )}
        {!psp.archived && !psp.takes_new_payments && (
          <p className="mt-1 max-w-64 text-xs whitespace-normal text-muted-foreground">
            {adminText(NEW_PAYMENTS_OFF)}
          </p>
        )}
      </TableCell>
      {edits && (
        <TableCell className="py-3 text-right">
          {!psp.archived && (
            <div className="flex justify-end gap-2">
              <EditPSPDialog
                key={`${selectedMerchant() ?? ""}:${psp.id}`}
                psp={psp}
                vaultKinds={vaultKinds}
                credentialKeys={(
                  definition?.credential_keys ?? Object.keys(psp.credentials ?? {})
                ).filter((name) => !overlapSlot(name))}
              />
              <Button
                variant="outline"
                size="sm"
                disabled={updatePSP.isPending}
                onClick={() => archive(false)}
              >
                <AdminMessage id={"Archive"} />
              </Button>
              <TypedConfirmDialog
                open={confirmLastOpen}
                onOpenChange={setConfirmLastOpen}
                title={`Archive the last active ${railName(psp.rail)} PSP?`}
                description={adminText(
                  "New payments on this provider are refused until another of its accounts is active. Existing subscriptions, refunds and webhooks keep using this one."
                )}
                confirmationWord="ARCHIVE"
                actionLabel="Archive PSP"
                onConfirm={() => archive(true)}
              />
            </div>
          )}
        </TableCell>
      )}
    </TableRow>
  )
}

const NEW_PAYMENTS_OFF =
  "Off: existing subscriptions still renew, refunds and webhooks still work; no new checkout uses it."

// Public settings a PSP's rail takes, readable and editable.
const PUBLIC_SETTINGS: Record<
  string,
  { key: "tokenization_key" | "publishable_key"; label: string; hint: string }
> = {
  nmi: {
    key: "tokenization_key",
    label: "Tokenization key",
    hint: "NMI's public Collect.js key, for the card form.",
  },
  stripe: {
    key: "publishable_key",
    label: "Publishable key",
    hint: "Stripe's public key, for the card form. It starts with pk_.",
  },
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
  credentialKeys,
}: {
  psp: PSP
  vaultKinds: Record<string, string>
  credentialKeys: string[]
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
  const [merchant] = React.useState(() => selectedMerchant() ?? "")
  const revision = React.useRef(psp.revision)
  const queryClient = useQueryClient()
  const updatePSP = useMutation(adminMutations.updatePSP(queryClient))
  const credentials = psp.credentials ?? {}
  const isSolana = psp.rail === "solana"
  const currentTreasury = psp.treasury ?? ""
  const setting = PUBLIC_SETTINGS[psp.rail]
  const current = setting ? (psp[setting.key] ?? "") : ""
  const storageOptions = psp.card_storage_options ?? []
  const storage = psp.card_vault ?? ""
  const currentValues = () => ({
    treasury: currentTreasury,
    setting: current,
    storage,
    credentials: {} as Record<string, string>,
  })
  const form = useForm({
    defaultValues: currentValues(),
    onSubmit: async ({ value }) => {
      const supplied = Object.fromEntries(
        Object.entries(value.credentials).filter(([, item]) => item.trim())
      )
      const changed = setting && value.setting.trim() !== current
      const nextTreasury = value.treasury.trim()
      const treasuryChanged =
        isSolana && nextTreasury !== "" && nextTreasury !== currentTreasury
      try {
        if ((selectedMerchant() ?? "") !== merchant)
          throw new Error("Merchant changed; reopen this form")
        const params: UpdatePSPParams = {
          expected_revision: revision.current,
          credentials: supplied,
        }
        if (treasuryChanged) params.treasury = nextTreasury
        if (setting && changed) params[setting.key] = value.setting.trim()
        if (value.storage !== storage) params.card_vault = value.storage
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
    form.reset(currentValues())
    if (next) revision.current = psp.revision
    setOpen(next)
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
    <Dialog open={open} onOpenChange={close}>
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
                credentialKeys.length > 0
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
                        "One-time payments use the new wallet immediately. Existing subscriptions keep renewing on their published on-chain plans, and existing recurring Solana prices need new plans published for the new wallet."
                      }
                    />
                  </p>
                </Field>
              )}
            </form.Field>
          )}
          {setting && (
            <form.Field name="setting">
              {(field) => (
                <Field
                  label={setting.label}
                  hint={setting.hint}
                  id={`edit-${psp.id}-setting`}
                >
                  <Input
                    id={adminId(`edit-${psp.id}-setting`)}
                    autoComplete="off"
                    value={field.state.value}
                    onChange={(event) => field.handleChange(event.target.value)}
                  />
                </Field>
              )}
            </form.Field>
          )}
          {storageOptions.length > 0 && (
            <form.Field name="storage">
              {(field) => (
                <Field
                  label={text("Card storage")}
                  hint={text(
                    "Changing this moves no saved card; existing cards and subscriptions keep where they are."
                  )}
                  id={`edit-${psp.id}-storage`}
                >
                  {storageOptions.length > 1 ? (
                    <select
                      id={adminId(`edit-${psp.id}-storage`)}
                      className="rounded-md border bg-background p-2 text-sm"
                      value={field.state.value}
                      onChange={(event) => field.handleChange(event.target.value)}
                    >
                      {storageOptions.map((option) => (
                        <option key={option} value={option}>
                          {text(cardStorageLabel(psp.rail, option, vaultKinds))}
                        </option>
                      ))}
                    </select>
                  ) : (
                    <p className="text-sm" id={adminId(`edit-${psp.id}-storage`)}>
                      {text(cardStorageLabel(psp.rail, storage, vaultKinds))}
                    </p>
                  )}
                </Field>
              )}
            </form.Field>
          )}
          {credentialKeys.length > 0 && (
            <form.Field name="credentials">
              {(field) => (
                <div className="grid gap-3" data-testid="psp-secrets">
                  {credentialKeys.map((name) => {
                    const slot = credentials[name]
                    const set = !!slot?.configured
                    return (
                      <Field
                        key={name}
                        label={credentialLabel(name)}
                        id={`edit-${psp.id}-${name}`}
                      >
                        <p className="text-xs text-muted-foreground">
                          {text(set ? "Set" : slot?.required ? "Not set: required" : "Not set")}
                          {slot?.validated_at &&
                            `${text("; the provider last accepted it ")}${formatDate(slot.validated_at)}`}
                        </p>
                        <Input
                          id={adminId(`edit-${psp.id}-${name}`)}
                          type="password"
                          autoComplete="new-password"
                          placeholder={text(set ? "Leave blank to keep" : "")}
                          value={field.state.value[name] ?? ""}
                          onChange={(event) =>
                            field.handleChange({
                              ...field.state.value,
                              [name]: event.target.value,
                            })
                          }
                        />
                      </Field>
                    )
                  })}
                  <p className="text-xs text-muted-foreground">
                    <AdminMessage id={"Saved values are never shown."} />
                  </p>
                </div>
              )}
            </form.Field>
          )}
          <DialogFooter>
            <form.Subscribe
              selector={(state) =>
                [
                  state.values.treasury,
                  state.values.credentials,
                  state.values.setting,
                  state.values.storage,
                  state.isSubmitting,
                ] as const
              }
            >
              {([
                treasuryValue,
                values,
                settingValue,
                storageValue,
                isSubmitting,
              ]) => {
                const treasuryTrimmed = treasuryValue.trim()
                const treasuryInvalid = isSolana && !treasuryTrimmed
                const treasuryDirty =
                  isSolana && treasuryTrimmed !== currentTreasury
                const dirty =
                  treasuryDirty ||
                  Object.values(values).some((value) => value.trim()) ||
                  settingValue.trim() !== current ||
                  storageValue !== storage
                return (
                  <Button
                    type="submit"
                    disabled={isSubmitting || treasuryInvalid || !dirty}
                  >
                    {isSubmitting
                      ? text(
                          credentialKeys.length > 0 ? "Checking…" : "Saving…"
                        )
                      : text("Save")}
                  </Button>
                )
              }}
            </form.Subscribe>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}

// Each rail names its account in its own terms, read off its own dashboard.
// Naming where is the only way the field is answerable without a support
// ticket.
const ACCOUNT_FIELDS: Record<string, { label: string; hint: string }> = {
  gateway_id: {
    label: "Gateway ID",
    hint: "The Gateway ID shown in your NMI dashboard.",
  },
  account_id: {
    label: "Account ID",
    hint: "Your Stripe account ID. It starts with acct_.",
  },
  client_accnum: {
    label: "Client account number",
    hint: "Your CCBill account number, such as 945280.",
  },
  client_subacc: {
    label: "Client subaccount",
    hint: "Your CCBill subaccount number, such as 0000.",
  },
  treasury: {
    label: "Treasury wallet address",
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

function PSPDialog({ railDefinitions }: { railDefinitions: RailDefinition[] }) {
  const { toast, toastApiError, adminMutations, selectedMerchant } =
    useAdminServices()

  const { text: adminText, id: adminId } = useAdminUI()

  const [open, setOpen] = React.useState(false)
  const [merchant] = React.useState(() => selectedMerchant() ?? "")
  const queryClient = useQueryClient()
  const createPSP = useMutation(adminMutations.createPSP(queryClient))
  const form = useForm({
    defaultValues: {
      rail: "",
      environment: "",
      key: "",
      account: {} as Record<string, string>,
      credentials: {} as Record<string, string>,
    },
    onSubmit: async ({ value }) => {
      const credentials = Object.fromEntries(
        Object.entries(value.credentials).filter(([, item]) => item !== "")
      )
      try {
        if ((selectedMerchant() ?? "") !== merchant)
          throw new Error("Merchant changed; reopen this form")
        const definition = railDefinitions.find((d) => d.rail === value.rail)
        await createPSP.mutateAsync({
          key: value.key.trim().toLowerCase(),
          rail: value.rail as PSP["rail"],
          environment: value.environment as PSP["environment"],
          ...Object.fromEntries(
            (definition?.account_fields ?? []).map((name) => [
              name,
              (value.account[name] ?? "").trim(),
            ])
          ),
          ...(Object.keys(credentials).length ? { credentials } : {}),
        })
        form.reset()
        toast.success("PSP added")
        setOpen(false)
      } catch (err) {
        toastApiError(err, "Add PSP")
      } finally {
        createPSP.reset()
      }
    },
  })

  const handleOpenChange = (next: boolean) => {
    if (!next) form.reset()
    setOpen(next)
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
                <Field label={adminText("Payment rail")} id={"pv-rail"}>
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
                      field.handleChange(value ?? "")
                      // Each rail names its account, asks for credentials and
                      // has environments of its own, so none carries over; its
                      // real-money environment is the default.
                      form.setFieldValue("account", {})
                      form.setFieldValue("credentials", {})
                      form.setFieldValue(
                        "environment",
                        railDefinitions.find((d) => d.rail === value)
                          ?.environments[0] ?? ""
                      )
                    }}
                  >
                    <SelectTrigger
                      id={adminId("pv-rail")}
                      className="w-full"
                      aria-invalid={field.state.meta.errors.length > 0}
                    >
                      <SelectValue placeholder={adminText("Pick a rail…")} />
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
                  railDefinitions.find((definition) => definition.rail === rail)
                    ?.environments ?? []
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
                        hint="Whether this PSP moves real money. It is checked with the provider before the PSP is used."
                      >
                        <Select
                          items={environments.map((environment) => ({
                            value: environment,
                            label: adminText(
                              ENVIRONMENT_LABELS[environment] ?? environment
                            ),
                          }))}
                          value={field.state.value || null}
                          onValueChange={(value) =>
                            field.handleChange(value ?? "")
                          }
                        >
                          <SelectTrigger
                            id={adminId("pv-environment")}
                            className="w-full"
                            disabled={!rail}
                            aria-invalid={field.state.meta.errors.length > 0}
                          >
                            <SelectValue
                              placeholder={adminText("Pick an environment…")}
                            />
                          </SelectTrigger>
                          <SelectContent>
                            {environments.map((environment) => (
                              <SelectItem key={environment} value={environment}>
                                {adminText(
                                  ENVIRONMENT_LABELS[environment] ?? environment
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
                  /^[a-z0-9][a-z0-9_-]{0,62}$/.test(value.trim().toLowerCase())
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
                >
                  <Input
                    id={adminId("pv-key")}
                    value={field.state.value}
                    onBlur={field.handleBlur}
                    onChange={(event) => field.handleChange(event.target.value)}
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
                        ?.account_fields.map((name) => (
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
                          >
                            <Input
                              id={adminId(`pv-account-${name}`)}
                              className={
                                name === "treasury" ? "font-mono" : undefined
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
                          </Field>
                        ))}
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
                return (
                  <form.Field name="credentials">
                    {(field) => (
                      <>
                        {selectedProvider?.credential_keys.map((name) => (
                          <Field
                            key={name}
                            label={credentialLabel(name)}
                            id={`pv-credential-${name}`}
                          >
                            <Input
                              id={adminId(`pv-credential-${name}`)}
                              type="password"
                              autoComplete="new-password"
                              value={field.state.value[name] ?? ""}
                              onChange={(event) =>
                                field.handleChange({
                                  ...field.state.value,
                                  [name]: event.target.value,
                                })
                              }
                            />
                          </Field>
                        ))}
                      </>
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
                  state.canSubmit,
                  state.isSubmitting,
                ] as const
              }
            >
              {([rail, environment, key, account, canSubmit, isSubmitting]) => (
                <>
                  <Button
                    type="button"
                    variant="outline"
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
                      !canSubmit ||
                      isSubmitting
                    }
                  >
                    {isSubmitting ? "Saving…" : "Add PSP"}
                  </Button>
                </>
              )}
            </form.Subscribe>
          </DialogFooter>
        </form>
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
  children,
}: {
  label: string
  id: string
  hint?: string
  children: React.ReactNode
}) {
  const { id: adminId } = useAdminUI()

  return (
    <div className="grid gap-1.5">
      <Label htmlFor={adminId(id)}>{label}</Label>
      {hint ? (
        <p className="text-[13px] text-muted-foreground">{hint}</p>
      ) : null}
      {children}
    </div>
  )
}
