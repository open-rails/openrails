import * as React from "react"
import { useForm } from "@tanstack/react-form"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import type { PSP, UpdatePSPParams } from "#orck/wire"
import { useAdminServices } from "#orba/context"
import { useAdminUI } from "#orba/ui-context"
import { FormField } from "#orba/components/form-field"
import { FormFieldErrors } from "#orba/components/form-field-errors"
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
import { useRevisionSafeError } from "#orba/lib/revision"
import { environmentLabel, railName } from "#orba/lib/psp-words"
import { PSPWebhookSetup, pspWebhookAccount } from "./psp-webhook-setup"
import {
  ACCOUNT_FIELDS,
  buildCCBillSubaccountParams,
  ccbillSubaccountDraftsFromPSP,
  ccbillSubaccountsDirty,
  ccbillSubaccountsValid,
  editPSPCardVaultOptions,
  pspSettingFieldKeys,
  readPSPSettingValue,
  type CCBillSubaccountDraft,
} from "./psp-model"
import {
  CCBillSubaccountsEditor,
  CCBillWebhookTokenControl,
  PSPCardVaultSelectField,
  PSPCredentialInputs,
  PSPSettingFields,
} from "./psp-fields"
import { usePSPWebhookSecretActions } from "./use-psp-webhook-secret-actions"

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
  const { toastSaved, adminMutations, selectedMerchant } = useAdminServices()
  const handleMutationError = useRevisionSafeError()

  const { id: adminId } = useAdminUI()

  const [open, setOpen] = React.useState(false)
  const [mutatedPsp, setMutatedPsp] = React.useState<PSP | null>(null)
  const [revealedCCBillToken, setRevealedCCBillToken] = React.useState<
    string | null
  >(null)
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
        toastSaved(
          await updatePSP.mutateAsync({ id: psp.id, psp: params }),
          `${psp.key} saved`
        )
        close(false)
      } catch (err) {
        handleMutationError(err, {
          subject: `PSP ${psp.key}`,
          action: "Edit PSP",
          onRevisionMismatch: () => close(false),
        })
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

  const webhookActions = usePSPWebhookSecretActions({
    merchant,
    updatePSP,
    isBusyExternal: () => updatePSP.isPending,
    onTokenRotated: (updated, token) => {
      revision.current = updated.revision
      setMutatedPsp(updated)
      setRevealedCCBillToken(token)
    },
    onSecretRevoked: (updated) => {
      revision.current = updated.revision
      setMutatedPsp(updated)
    },
    onRevisionMismatch: () => close(false),
  })

  const getWebhookTarget = () => ({
    psp: livePsp,
    expectedRevision: revision.current,
  })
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
        if (!next && webhookActions.isActionInFlight()) return
        close(next)
      }}
    >
      <DialogTrigger
        render={
          <Button variant="outline" size="sm">
            Edit
          </Button>
        }
      />
      <DialogContent className="flex max-h-[calc(100dvh-2rem)] flex-col overflow-hidden sm:max-w-xl">
        <DialogHeader className="shrink-0">
          <DialogTitle>Edit {psp.key}</DialogTitle>
          <DialogDescription>
            {editableCredentialKeys.length > 0
              ? "New credentials are checked with the provider before anything is saved; if the check fails, nothing changes."
              : isSolana
                ? "Update the Solana wallet address where customer payments are received."
                : "Update this PSP's settings."}
          </DialogDescription>
        </DialogHeader>
        <form
          id={adminId(`edit-psp-${psp.id}-form`)}
          onSubmit={(event) => {
            event.preventDefault()
            event.stopPropagation()
            void form.handleSubmit()
          }}
          className="grid min-h-0 flex-1 gap-5 overflow-y-auto pr-1"
        >
          <section className="grid gap-2" data-testid="psp-identity">
            <dl className="grid grid-cols-[auto_1fr] gap-x-4 gap-y-1 text-sm">
              {identity.map(([label, value]) => (
                <React.Fragment key={label}>
                  <dt className="text-muted-foreground">{label}</dt>
                  <dd className="font-mono break-all">{value}</dd>
                </React.Fragment>
              ))}
            </dl>
            {!isSolana && (
              <p className="text-xs text-muted-foreground">
                To use a different account, add a new PSP and archive this one.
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
                    : "Enter a Solana treasury wallet address",
              }}
            >
              {(field) => (
                <FormField
                  label={ACCOUNT_FIELDS.treasury.label}
                  hint={ACCOUNT_FIELDS.treasury.hint}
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
                    At the time of their creation, recurring subscriptions are
                    bound to your then-current treasury address, and funds will
                    continue to be sent there even if you change your treasury
                    address later. Solana provides no ability to migrate
                    existing subscriptions to new treasury addresses.
                  </p>
                </FormField>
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
                <PSPCardVaultSelectField
                  rail={psp.rail}
                  id={`edit-${psp.id}-storage`}
                  options={selectableVaultOptions}
                  value={field.state.value}
                  vaultKinds={vaultKinds}
                  onChange={field.handleChange}
                  hint="Changing this moves no saved card; existing cards and subscriptions keep where they are."
                  archivedCurrentVault={
                    hasArchivedCurrentVault ? storage : undefined
                  }
                  archivedOptionDisabled
                />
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
              busy={webhookActions.rotatingToken || updatePSP.isPending}
              revokingId={webhookActions.revokingSecretId}
              onGenerateOrRotate={() =>
                void webhookActions.generateOrRotateCCBillToken(
                  getWebhookTarget()
                )
              }
              onRevoke={(secretId) =>
                void webhookActions.revokeWebhookSecret(
                  getWebhookTarget(),
                  secretId
                )
              }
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
                    void webhookActions.revokeWebhookSecret(
                      getWebhookTarget(),
                      secretId
                    )
                  }
                  revokingWebhookSecretId={webhookActions.revokingSecretId}
                  disableWebhookActions={
                    webhookActions.rotatingToken || updatePSP.isPending
                  }
                  outboundIPs={outboundIPs}
                  outboundIPsSource={outboundIPsSource}
                  values={field.state.value}
                  onChange={field.handleChange}
                  showNeverShownNote
                />
              )}
            </form.Field>
          )}
        </form>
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
            const actionBusy =
              isSubmitting ||
              webhookActions.rotatingToken ||
              webhookActions.revokingSecretId !== null
            const saveDisabled =
              actionBusy || treasuryInvalid || subaccountsInvalid || !dirty
            return (
              <DialogFooter className="shrink-0">
                <Button
                  type="button"
                  variant="outline"
                  disabled={actionBusy}
                  onClick={() => close(false)}
                >
                  Cancel
                </Button>
                <Button
                  type="submit"
                  form={adminId(`edit-psp-${psp.id}-form`)}
                  disabled={saveDisabled}
                >
                  {isSubmitting
                    ? inputCredentialKeys.length > 0
                      ? "Checking…"
                      : "Saving…"
                    : "Save"}
                </Button>
              </DialogFooter>
            )
          }}
        </form.Subscribe>
      </DialogContent>
    </Dialog>
  )
}
