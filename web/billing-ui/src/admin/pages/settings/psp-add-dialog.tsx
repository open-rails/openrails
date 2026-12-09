import * as React from "react"
import { useForm } from "@tanstack/react-form"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import type { CardVault, PSP, RailDefinition } from "#orck/wire"
import { useAdminServices } from "#orba/context"
import { AdminMessage, useAdminUI } from "#orba/ui-context"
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
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "#orba/components/ui/select"
import { ApiError } from "#orba/lib/api/client"
import { DIALOG_FORM } from "#orba/lib/dialog-width"
import { credentialLabel } from "#orba/lib/psp-words"
import {
  PSPWebhookSetup,
  pspWebhookAccount,
  railSupportsWebhookSetup,
  type PSPWebhookAccount,
} from "./psp-webhook-setup"
import {
  ACCOUNT_FIELDS,
  ENVIRONMENT_LABELS,
  addCardVaultOptions,
  buildCreatePSPPayload,
  ccbillSubaccountsValid,
  emptyCCBillSubaccounts,
  pspSettingFieldKeys,
  railProviderLabel,
  railSupportsCardVaultSelection,
  splitPSPCredentialKeys,
  webhookOnboardingSuffix,
  webhookSaveButtonLabel,
  webhookSavedToastMessage,
} from "./psp-model"
import {
  CCBillSubaccountsEditor,
  CCBillWebhookTokenControl,
  PSPCardVaultSelectField,
  PSPCredentialInputs,
  PSPField,
  PSPSettingFields,
} from "./psp-fields"
import { usePSPWebhookSecretActions } from "./use-psp-webhook-secret-actions"

interface AddPSPWebhookState {
  psp: PSP
  account: PSPWebhookAccount
  webhookCredentialKeys: string[]
  credentials: Record<string, string>
  revealedCCBillToken?: string | null
}

function AddPSPWebhookStep({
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
  const creatingRef = React.useRef(false)
  const savingWebhookRef = React.useRef(false)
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

  const webhookActions = usePSPWebhookSecretActions({
    merchant,
    updatePSP,
    isBusyExternal: () => savingWebhookRef.current,
    getSession: () => openSessionRef.current,
    onTokenRotated: (updated, token) => {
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
    },
    onSecretRevoked: (updated) => {
      setWebhookStep((current) =>
        current
          ? {
              ...current,
              psp: updated,
              account: pspWebhookAccount(updated, current.account),
            }
          : current
      )
    },
    onRevisionMismatch: () => resetAndClose(),
  })

  const resetAndClose = () => {
    openSessionRef.current += 1
    form.reset(emptyFormValues())
    setWebhookStep(null)
    setSavingWebhook(false)
    creatingRef.current = false
    savingWebhookRef.current = false
    webhookActions.reset()
    createPSP.reset()
    updatePSP.reset()
    setOpen(false)
  }

  const handleOpenChange = (next: boolean) => {
    if (!next) {
      if (
        creatingRef.current ||
        savingWebhookRef.current ||
        webhookActions.isActionInFlight()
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

  const webhookTarget = webhookStep
    ? { psp: webhookStep.psp, expectedRevision: webhookStep.psp.revision }
    : null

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
                void webhookActions.generateOrRotateCCBillToken(webhookTarget)
              }
              onRevokeWebhookSecret={(secretId) =>
                void webhookActions.revokeWebhookSecret(webhookTarget, secretId)
              }
              revokingWebhookSecretId={webhookActions.revokingSecretId}
              publicUrl={publicUrl}
              publicUrlLoading={publicUrlLoading}
              saving={savingWebhook || webhookActions.rotatingToken}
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
                    <PSPField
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
                    </PSPField>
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
                          <PSPField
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
                          </PSPField>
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
                    <PSPField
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
                    </PSPField>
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
                                <PSPField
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
                                </PSPField>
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
