import { useForm } from "@tanstack/react-form"
import { useQuery } from "@tanstack/react-query"
import type { MerchantConfigurationState } from "#orck/wire"
import { useAdminServices } from "#orba/context"
import { AdminMessage, useAdminUI } from "#orba/ui-context"
import { FormFieldErrors } from "#orba/components/form-field-errors"
import { Input } from "#orba/components/ui/input"
import { useMerchantConfigEdits } from "#orba/lib/capabilities"
import { useConfigurationEdit } from "./configuration-edit"
import {
  EditActions,
  ReadOnlyNotice,
  SettingDetail,
  SettingEditField,
} from "./setting-fields"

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

// Minimum advance notice (days) a subscription price increase must give
// existing subscribers. The price-change wizard reads the same value; the API
// enforces it regardless.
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
