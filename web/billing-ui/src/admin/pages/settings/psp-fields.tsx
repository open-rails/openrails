import * as React from "react"
import type { PSPCredential, SecretRing } from "#orck/wire"
import { AdminMessage, useAdminUI } from "#orba/ui-context"
import { InfoPopover } from "#orba/components/info-popover"
import { RotatingSecretList } from "#orba/components/rotating-secret-list"
import { SecretInput } from "#orba/components/secret-input"
import { Button } from "#orba/components/ui/button"
import { Input } from "#orba/components/ui/input"
import { Label } from "#orba/components/ui/label"
import { formatDate } from "#orba/lib/format"
import { cardStorageLabel, credentialLabel } from "#orba/lib/psp-words"
import {
  CCBILL_SUB_ACCOUNT_ADMIN_URL,
  CCBillDataLinkSetup,
} from "./psp-webhook-setup"
import {
  CREDENTIAL_HINT,
  CREDENTIAL_INFO,
  PSP_SETTING_FIELDS,
  ROTATED_WEBHOOK_SLOTS,
  UNMASKED_CREDENTIAL_FIELDS,
  ccbillDraftSaltConfigured,
  nextCCBillDraftId,
  railSupportsCardVaultSelection,
  singleVaultOptionHint,
  type CCBillSubaccountDraft,
} from "./psp-model"

// hint carries the invisible constraint: where a value comes from, or what
// happens if it is left empty. Anything the control already says is left out.
export function PSPField({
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
          <PSPField
            key={name}
            label={label}
            hint={hint}
            info={info}
            id={fieldId}
          >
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
          </PSPField>
        )
      })}
    </div>
  )
}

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
      <PSPField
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
      </PSPField>
    </div>
  )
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
            <PSPField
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
            </PSPField>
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

export function PSPCardVaultSelectField({
  rail,
  id,
  options,
  value,
  vaultKinds,
  onChange,
  hint,
  archivedCurrentVault,
  archivedOptionDisabled = false,
}: {
  rail: string
  id: string
  options: string[]
  value: string
  vaultKinds: Record<string, string>
  onChange: (value: string) => void
  hint?: string
  archivedCurrentVault?: string
  archivedOptionDisabled?: boolean
}) {
  const { text: adminText, id: adminId } = useAdminUI()
  if (!railSupportsCardVaultSelection(rail) || options.length === 0) return null
  return (
    <PSPField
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
          <option
            value={archivedCurrentVault}
            disabled={archivedOptionDisabled}
          >
            {`${adminText(cardStorageLabel(rail, archivedCurrentVault, vaultKinds))} (${adminText("Archived")})`}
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
    </PSPField>
  )
}
