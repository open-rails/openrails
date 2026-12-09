import * as React from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { useAdminServices } from "#orba/context"
import { AdminMessage, useAdminUI } from "#orba/ui-context"
import { useMerchantConfigEdits } from "#orba/lib/capabilities"
import { InfoPopover } from "#orba/components/info-popover"
import { Badge } from "#orba/components/ui/badge"
import { Button } from "#orba/components/ui/button"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "#orba/components/ui/dialog"
import { Input } from "#orba/components/ui/input"
import { SecretInput } from "#orba/components/secret-input"
import { Label } from "#orba/components/ui/label"
import { Skeleton } from "#orba/components/ui/skeleton"
import { Switch } from "#orba/components/ui/switch"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "#orba/components/ui/table"
import { DIALOG_FORM } from "#orba/lib/dialog-width"
import { ApiError } from "#orba/lib/api/client"
import { errorText } from "#orba/lib/error-text"
import { formatDate } from "#orba/lib/format"
import {
  credentialLabel,
  environmentLabel,
  hasBuiltInCardVault,
  pspAccount,
  pspStatus,
  railName,
  toneClass,
  vaultKindLabel,
  type Tone,
} from "#orba/lib/psp-words"
import type { CardVault, PSP } from "#orck/wire"

type VaultKind = CardVault["kind"]

interface ExtraStringSetting {
  key: string
  label: string
  required: boolean
  hint: string
  info: string
}

export interface CardVaultProviderMeta {
  kind: VaultKind
  displayName: string
  // True when the backend supports self-service PUT /v1/card-vaults/{key}
  // credential verification for this provider.
  selfServiceWritable: boolean
  supportedRails: readonly string[]
  environments: readonly ("test" | "live")[]
  accountLabel: string
  accountShortPrefix: string
  accountHint: string
  accountInfo: string
  publicKeyLabel: string
  publicKeyInfo: string
  privateKeyLabel: string
  privateKeyHint: string
  privateKeyInfo: string
  dialogDescription: string
  extraStringSettings: readonly ExtraStringSetting[]
  supportsNetworkTokens: boolean
  supportsAccountUpdater: boolean
}

// Provider metadata mirrors internal/custodians/registry.go for the
// merchant-declarable vault kinds. Add new backend-supported providers here.
export const CARD_VAULT_PROVIDERS: Record<VaultKind, CardVaultProviderMeta> = {
  basis_theory: {
    kind: "basis_theory",
    displayName: "Basis Theory",
    selfServiceWritable: true,
    supportedRails: ["nmi"],
    environments: ["test", "live"],
    accountLabel: "Basis Theory tenant ID",
    accountShortPrefix: "Tenant",
    accountHint: "The Tenant ID shown in your Basis Theory dashboard.",
    accountInfo:
      "Your Basis Theory tenant identifier. It scopes all stored card tokens and proxy calls to your Basis Theory account. To switch to a different tenant later, add a new vault.",
    publicKeyLabel: "Public collection key",
    publicKeyInfo:
      "Browser-side public API key used by the checkout form to tokenize card numbers directly into Basis Theory without raw card numbers ever touching your server.",
    privateKeyLabel: "Private API key",
    privateKeyHint:
      "Use a key that can read its application, manage the merchant's card tokens, and invoke the proxy. Saved values are never shown.",
    privateKeyInfo:
      "Server-side private API key used by OpenRails to manage stored card tokens and forward charges through Basis Theory's proxy. Stored write-only and never displayed again.",
    dialogDescription:
      "A new key is checked with Basis Theory before anything is saved; if the check fails, nothing changes.",
    extraStringSettings: [],
    supportsNetworkTokens: true,
    supportsAccountUpdater: true,
  },
  hyperswitch: {
    kind: "hyperswitch",
    displayName: "HyperSwitch",
    selfServiceWritable: false,
    supportedRails: ["nmi"],
    environments: ["test", "live"],
    accountLabel: "HyperSwitch merchant ID",
    accountShortPrefix: "Merchant",
    accountHint: "Your merchant ID in your HyperSwitch deployment.",
    accountInfo:
      "The merchant identifier in your HyperSwitch deployment that owns stored card tokens. To switch to a different HyperSwitch merchant later, add a new vault.",
    publicKeyLabel: "Publishable key",
    publicKeyInfo:
      "Browser-side publishable key used by the HyperSwitch capture session to collect and tokenize customer cards without raw card numbers ever touching your server.",
    privateKeyLabel: "Private API key",
    privateKeyHint:
      "Use an API key scoped to this merchant and business profile. Saved values are never shown.",
    privateKeyInfo:
      "Server-side API key used by OpenRails to open capture sessions, read masked card metadata, and invoke HyperSwitch's proxy. Stored write-only and never displayed again.",
    dialogDescription:
      "Configure your HyperSwitch merchant account, business profile, and credentials. Saved secret values are never shown.",
    extraStringSettings: [
      {
        key: "profile_id",
        label: "Business profile ID",
        required: true,
        hint: "Your HyperSwitch business profile ID.",
        info: "The HyperSwitch business profile that owns card storage sessions and allowed proxy routes for this merchant.",
      },
    ],
    supportsNetworkTokens: false,
    supportsAccountUpdater: false,
  },
}

export const CARD_VAULT_PROVIDER_LIST: readonly CardVaultProviderMeta[] = [
  CARD_VAULT_PROVIDERS.basis_theory,
  CARD_VAULT_PROVIDERS.hyperswitch,
]

export function cardVaultSupportsRail(kind: string, rail: string): boolean {
  const meta = CARD_VAULT_PROVIDERS[kind as VaultKind]
  return meta ? meta.supportedRails.includes(rail) : false
}

const VAULT_ENVIRONMENT_LABELS: Record<"test" | "live", string> = {
  test: "Test: no real money moves",
  live: "Live: real money",
}

// vaultStatus is what the vault's configuration lets it do.
function vaultStatus(vault: CardVault): { label: string; tone: Tone } {
  if (vault.archived) return { label: "Archived", tone: "muted" }
  const missing = Object.values(vault.credentials ?? {}).some(
    (c) => c.required && !c.configured
  )
  if (missing) return { label: "Not configured", tone: "held" }
  return { label: "Active", tone: "settled" }
}

// The merchant's card vaults: declared external vaults (Basis Theory or
// HyperSwitch) plus each direct-card PSP's built-in self-scoped vault (NMI or
// Stripe). Each card PSP chooses where it stores new cards in its Add and Edit
// dialogs.
export function CustodySettings({
  psps: pspsProp,
  pspsLoading: pspsLoadingProp,
}: {
  psps?: PSP[]
  pspsLoading?: boolean
} = {}) {
  const services = useAdminServices()
  const { text } = useAdminUI()
  const client = useQueryClient()
  const edits = useMerchantConfigEdits()
  const cardVaults = useQuery(services.adminQueries.cardVaults())
  const fetchPSPs = pspsProp === undefined && pspsLoadingProp === undefined
  const pspsQuery = useQuery({
    ...services.adminQueries.psps(),
    enabled: fetchPSPs,
  })
  const [editing, setEditing] = React.useState<CardVault | "new" | null>(null)
  const refresh = () =>
    client.invalidateQueries({ queryKey: services.queryKeys.settings() })
  const cardVaultsLoading =
    cardVaults.isPending ||
    cardVaults.isLoading ||
    (!cardVaults.data && cardVaults.isFetching) ||
    (!cardVaults.data && !cardVaults.error)
  const pspsLoading =
    pspsLoadingProp ??
    (fetchPSPs &&
      (pspsQuery.isPending ||
        pspsQuery.isLoading ||
        (!pspsQuery.data && pspsQuery.isFetching) ||
        (!pspsQuery.data && !pspsQuery.error)))
  const externalVaults = cardVaults.data?.data ?? []
  const builtInVaultPSPs = (pspsProp ?? pspsQuery.data?.data ?? []).filter(
    hasBuiltInCardVault
  )
  return (
    <section className="grid gap-5" aria-label={text("Card vaults")}>
      <div>
        <h2 className="text-base font-semibold">
          <AdminMessage id={"Card vaults"} />
        </h2>
        <p className="text-sm text-muted-foreground">
          <AdminMessage
            id={
              "External card vaults (Basis Theory or HyperSwitch) and each card PSP's built-in self-scoped vault. Choose where new cards are stored in the PSP dialog; existing cards and subscriptions stay where they are."
            }
          />
        </p>
      </div>
      {cardVaults.error ? (
        <div
          role="alert"
          className="flex flex-wrap items-center gap-3 text-sm text-destructive"
        >
          <span>{text(errorText(cardVaults.error).text)}</span>
          <Button
            type="button"
            variant="outline"
            size="sm"
            disabled={cardVaults.isFetching}
            onClick={() => void cardVaults.refetch()}
          >
            <AdminMessage id={"Retry"} />
          </Button>
        </div>
      ) : cardVaultsLoading || pspsLoading ? (
        <div className="grid gap-2" role="status" data-skeleton="card-vaults">
          <span className="sr-only">
            <AdminMessage id={"Loading…"} />
          </span>
          <Skeleton className="h-10 w-full" />
          <Skeleton className="h-10 w-full" />
        </div>
      ) : (
        (externalVaults.length > 0 || builtInVaultPSPs.length > 0) && (
          <Table>
            <TableHeader>
              <TableRow className="hover:bg-transparent">
                {["Vault", "Environment", "Credentials", "Status", ""].map(
                  (h, i) => (
                    <TableHead key={i} className="text-muted-foreground">
                      {h ? text(h) : ""}
                    </TableHead>
                  )
                )}
              </TableRow>
            </TableHeader>
            <TableBody>
              {externalVaults.map((vault) => {
                const status = vaultStatus(vault)
                const providerMeta = CARD_VAULT_PROVIDERS[vault.kind]
                const providerName = vaultKindLabel(vault.kind)
                const accountPrefix =
                  providerMeta?.accountShortPrefix ?? "Account"
                return (
                  <TableRow
                    key={vault.key}
                    className={vault.archived ? "opacity-60" : undefined}
                    data-vault={vault.key}
                  >
                    <TableCell className="py-3">
                      <span className="block font-medium">{vault.key}</span>
                      <span className="block text-xs text-muted-foreground">
                        {text(providerName)} · {text(accountPrefix)}{" "}
                        {vault.account_id}
                      </span>
                    </TableCell>
                    <TableCell className="py-3">
                      {environmentLabel(vault.environment)}
                    </TableCell>
                    <TableCell className="py-3">
                      <span className="flex flex-wrap gap-1">
                        {Object.entries(vault.credentials ?? {}).map(
                          ([name, c]) => (
                            <Badge
                              key={name}
                              variant="secondary"
                              className={
                                c.configured ? "" : "bg-held-surface text-held"
                              }
                            >
                              {text(credentialLabel(name))}:{" "}
                              {text(c.configured ? "Set" : "Not set")}
                            </Badge>
                          )
                        )}
                      </span>
                    </TableCell>
                    <TableCell className="py-3">
                      <Badge
                        variant="secondary"
                        className={toneClass[status.tone]}
                      >
                        {text(status.label)}
                      </Badge>
                    </TableCell>
                    <TableCell className="py-3 text-right">
                      {edits &&
                        !vault.archived &&
                        (providerMeta?.selfServiceWritable ? (
                          <Button
                            size="sm"
                            variant="outline"
                            onClick={() => setEditing(vault)}
                          >
                            <AdminMessage id={"Edit"} />
                          </Button>
                        ) : (
                          <span className="text-xs text-muted-foreground">
                            <AdminMessage id={"Managed in config"} />
                          </span>
                        ))}
                    </TableCell>
                  </TableRow>
                )
              })}
              {builtInVaultPSPs.map((psp) => {
                const status = pspStatus(psp)
                const account = pspAccount(psp)
                return (
                  <TableRow
                    key={`psp:${psp.id}`}
                    className={psp.archived ? "opacity-60" : undefined}
                    data-vault={`psp:${psp.key}`}
                    data-vault-builtin={psp.rail}
                  >
                    <TableCell className="py-3">
                      <span className="flex items-center gap-2 font-medium">
                        <span>{psp.key}</span>
                        <Badge variant="outline">
                          <AdminMessage id={"Built-in"} />
                        </Badge>
                      </span>
                      <span
                        className="block text-xs text-muted-foreground"
                        title={account.full}
                      >
                        {text(railName(psp.rail))} · {account.text}
                      </span>
                    </TableCell>
                    <TableCell className="py-3">
                      {environmentLabel(psp.environment)}
                    </TableCell>
                    <TableCell className="py-3">
                      <span className="text-xs text-muted-foreground">
                        <AdminMessage id={"Uses PSP credentials"} />
                      </span>
                    </TableCell>
                    <TableCell className="py-3">
                      <Badge
                        variant="secondary"
                        className={toneClass[status.tone]}
                      >
                        {text(status.label)}
                      </Badge>
                    </TableCell>
                    <TableCell className="py-3 text-right">
                      <span className="text-xs text-muted-foreground">
                        <AdminMessage id={"Managed on PSP"} />
                      </span>
                    </TableCell>
                  </TableRow>
                )
              })}
            </TableBody>
          </Table>
        )
      )}
      {edits && !cardVaults.error && !cardVaultsLoading && !pspsLoading && (
        <Button
          className="justify-self-start"
          variant="outline"
          onClick={() => setEditing("new")}
        >
          <AdminMessage id={"Add vault"} />
        </Button>
      )}
      {editing && (
        <CustodianDialog
          key={editing === "new" ? "new" : `${editing.key}:${editing.revision}`}
          current={editing === "new" ? undefined : editing}
          close={() => setEditing(null)}
          saved={refresh}
        />
      )}
    </section>
  )
}

function VaultField({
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

function readExtraSettings(
  kind: VaultKind,
  settings: Record<string, unknown> | null | undefined
): Record<string, string> {
  const meta = CARD_VAULT_PROVIDERS[kind]
  const out: Record<string, string> = {}
  for (const field of meta.extraStringSettings) {
    const raw = settings?.[field.key]
    out[field.key] = typeof raw === "string" ? raw : ""
  }
  return out
}

function parseBoolSetting(raw: unknown): boolean {
  return (
    raw === true ||
    (typeof raw === "string" && raw.trim().toLowerCase() === "true")
  )
}

function parseLookaheadDaysSetting(raw: unknown): string {
  if (typeof raw === "number" && Number.isInteger(raw) && raw > 0) {
    return String(raw)
  }
  if (typeof raw === "string") {
    const trimmed = raw.trim()
    if (trimmed !== "") {
      const parsed = Number(trimmed)
      if (Number.isInteger(parsed) && parsed > 0) return String(parsed)
    }
  }
  return ""
}

const DEFAULT_WRITABLE_VAULT_KIND: VaultKind =
  CARD_VAULT_PROVIDER_LIST.find((p) => p.selfServiceWritable)?.kind ??
  "basis_theory"

// CustodianDialog adds or edits a card vault: its provider, key, environment,
// and account identity are entered on add and fixed after; its public settings
// and optional add-ons are editable; its private API key is write-only.
function CustodianDialog({
  current,
  close,
  saved,
}: {
  current?: CardVault
  close: () => void
  saved: () => Promise<unknown>
}) {
  const services = useAdminServices()
  const { id: adminId, text } = useAdminUI()
  const [merchant] = React.useState(() => services.selectedMerchant())

  const [kind, setKind] = React.useState<VaultKind>(
    current?.kind ?? DEFAULT_WRITABLE_VAULT_KIND
  )
  const [vaultKey, setVaultKey] = React.useState(current?.key ?? "")
  const [environment, setEnvironment] = React.useState<"test" | "live">(
    current?.environment === "live" ? "live" : "test"
  )
  const [accountId, setAccountId] = React.useState(current?.account_id ?? "")
  const [publicKey, setPublicKey] = React.useState(
    typeof current?.settings?.public_api_key === "string"
      ? current.settings.public_api_key
      : ""
  )
  const [extraSettings, setExtraSettings] = React.useState<
    Record<string, string>
  >(() =>
    readExtraSettings(
      current?.kind ?? DEFAULT_WRITABLE_VAULT_KIND,
      current?.settings
    )
  )
  const [privateKey, setPrivateKey] = React.useState("")
  const [networkTokens, setNetworkTokens] = React.useState(() =>
    parseBoolSetting(current?.settings?.network_tokens)
  )
  const [accountUpdater, setAccountUpdater] = React.useState(() =>
    parseBoolSetting(current?.settings?.account_updater)
  )
  const [lookaheadDays, setLookaheadDays] = React.useState(() =>
    parseLookaheadDaysSetting(current?.settings?.account_updater_lookahead_days)
  )

  const meta = CARD_VAULT_PROVIDERS[kind]
  const providerName = vaultKindLabel(kind)
  const apiKey = current?.credentials?.api_key
  const hasOperatorManagedProviders = CARD_VAULT_PROVIDER_LIST.some(
    (p) => !p.selfServiceWritable
  )

  const handleKindChange = (nextKind: VaultKind) => {
    if (!CARD_VAULT_PROVIDERS[nextKind]?.selfServiceWritable) return
    setKind(nextKind)
    setExtraSettings(readExtraSettings(nextKind, undefined))
    if (!CARD_VAULT_PROVIDERS[nextKind].supportsNetworkTokens) {
      setNetworkTokens(false)
    }
    if (!CARD_VAULT_PROVIDERS[nextKind].supportsAccountUpdater) {
      setAccountUpdater(false)
      setLookaheadDays("")
    }
  }

  const mutation = useMutation({
    mutationFn: async () => {
      if (merchant !== services.selectedMerchant())
        throw new Error("Merchant changed; reopen this form")
      if (!meta.selfServiceWritable) {
        throw new Error(
          text("This vault provider is configured by your deployment operator.")
        )
      }
      const nextSettings: Record<string, unknown> = {
        public_api_key: publicKey.trim(),
      }
      for (const field of meta.extraStringSettings) {
        nextSettings[field.key] = (extraSettings[field.key] ?? "").trim()
      }
      if (meta.supportsNetworkTokens) {
        if (networkTokens) {
          nextSettings.network_tokens = true
        } else if (current?.settings?.network_tokens !== undefined) {
          nextSettings.network_tokens = false
        }
      }
      if (meta.supportsAccountUpdater) {
        if (accountUpdater) {
          nextSettings.account_updater = true
          const trimmedDays = lookaheadDays.trim()
          if (trimmedDays !== "") {
            const parsed = Number(trimmedDays)
            if (!Number.isInteger(parsed) || parsed < 1 || parsed > 120) {
              throw new Error(
                text(
                  "Account updater lookahead days must be a whole number between 1 and 120."
                )
              )
            }
            nextSettings.account_updater_lookahead_days = parsed
          }
        } else if (current?.settings?.account_updater !== undefined) {
          nextSettings.account_updater = false
        }
      }
      const secret = privateKey.trim()
      return services.putCardVault(
        current?.key ?? vaultKey.trim().toLowerCase(),
        {
          expected_revision: current?.revision ?? 0,
          kind: current?.kind ?? kind,
          environment: current?.environment ?? environment,
          account_id: current?.account_id ?? accountId.trim(),
          settings: nextSettings,
          ...(secret ? { credentials: { api_key: secret } } : {}),
        }
      )
    },
    onSuccess: async () => {
      services.toast.success(current ? `${current.key} saved` : "Vault added")
      await saved()
      close()
    },
    onError: (error) => {
      if (error instanceof ApiError && error.revisionMismatch) {
        services.toastStaleEdit(
          current ? `Card vault ${current.key}` : "Card vault"
        )
        close()
        return
      }
      services.toastApiError(error, "Save vault")
    },
  })

  return (
    <Dialog
      open
      onOpenChange={(open) => !open && !mutation.isPending && close()}
    >
      <DialogContent className={DIALOG_FORM}>
        <DialogHeader>
          <DialogTitle>
            {current ? (
              <>
                <AdminMessage id={"Edit "} />
                {current.key}
              </>
            ) : (
              <AdminMessage id={"Add a card vault"} />
            )}
          </DialogTitle>
          <DialogDescription>{text(meta.dialogDescription)}</DialogDescription>
        </DialogHeader>
        <form
          id={adminId("custodian-form")}
          className="grid gap-4"
          onSubmit={(e) => {
            e.preventDefault()
            mutation.mutate()
          }}
        >
          {current ? (
            <section className="grid gap-2" data-testid="vault-identity">
              <dl className="grid grid-cols-[auto_1fr] gap-x-4 gap-y-1 text-sm">
                <dt className="text-muted-foreground">
                  <AdminMessage id={"Provider"} />
                </dt>
                <dd>{text(providerName)}</dd>
                <dt className="text-muted-foreground">
                  <AdminMessage id={"Vault key"} />
                </dt>
                <dd className="font-mono">{current.key}</dd>
                <dt className="text-muted-foreground">
                  <AdminMessage id={"Environment"} />
                </dt>
                <dd>{environmentLabel(current.environment)}</dd>
                <dt className="text-muted-foreground">
                  {text(meta.accountLabel)}
                </dt>
                <dd className="font-mono break-all">{current.account_id}</dd>
              </dl>
              <p className="text-xs text-muted-foreground">
                <AdminMessage
                  id={
                    "To use a different provider, environment, or account, add a new vault."
                  }
                />
              </p>
            </section>
          ) : (
            <>
              <VaultField
                label={text("Vault provider")}
                id="vault-kind"
                info={
                  <p>
                    <AdminMessage
                      id={
                        "The external card vault vendor that stores tokenized customer cards outside your payment processor. Basis Theory vaults can be added directly here; HyperSwitch vaults are wired by your deployment operator."
                      }
                    />
                  </p>
                }
              >
                <select
                  id={adminId("vault-kind")}
                  name="kind"
                  className="w-full rounded-md border bg-background p-2 text-sm"
                  value={kind}
                  onChange={(e) =>
                    handleKindChange(e.target.value as VaultKind)
                  }
                >
                  {CARD_VAULT_PROVIDER_LIST.map((provider) => (
                    <option
                      key={provider.kind}
                      value={provider.kind}
                      disabled={!provider.selfServiceWritable}
                    >
                      {provider.selfServiceWritable
                        ? text(provider.displayName)
                        : `${text(provider.displayName)} (${text("configured by deployment operator")})`}
                    </option>
                  ))}
                </select>
                {hasOperatorManagedProviders && (
                  <p className="text-xs text-muted-foreground">
                    <AdminMessage
                      id={
                        "HyperSwitch vaults are configured at the deployment level and appear automatically once wired by your operator."
                      }
                    />
                  </p>
                )}
              </VaultField>
              <VaultField
                label={text("Vault key")}
                id="vault-key"
                hint={text(
                  "Lowercase letters, digits, - or _. Internal identifier; cannot be renamed later."
                )}
                info={
                  <p>
                    <AdminMessage
                      id={
                        "An internal identifier you choose for this card vault (for example bt-live). PSPs reference this key to store new cards here; it cannot be renamed after creation."
                      }
                    />
                  </p>
                }
              >
                <Input
                  id={adminId("vault-key")}
                  name="key"
                  required
                  autoComplete="off"
                  pattern="[a-z0-9][a-z0-9_-]{0,62}"
                  title={text(
                    "1 to 63 lowercase letters, digits, hyphens, or underscores"
                  )}
                  value={vaultKey}
                  onChange={(e) => setVaultKey(e.target.value.toLowerCase())}
                />
              </VaultField>
              <VaultField
                label={text("Environment")}
                id="vault-environment"
                info={
                  <p>
                    <AdminMessage
                      id={
                        "Live vaults store real cards for Live PSPs; Test vaults store test cards for Test and Sandbox PSPs. A PSP can only select a vault in the same environment."
                      }
                    />
                  </p>
                }
              >
                <select
                  id={adminId("vault-environment")}
                  name="environment"
                  className="w-full rounded-md border bg-background p-2 text-sm"
                  value={environment}
                  onChange={(e) =>
                    setEnvironment(e.target.value as "test" | "live")
                  }
                >
                  {meta.environments.map((env) => (
                    <option key={env} value={env}>
                      {text(VAULT_ENVIRONMENT_LABELS[env])}
                    </option>
                  ))}
                </select>
              </VaultField>
              <VaultField
                label={text(meta.accountLabel)}
                id="vault-account-id"
                hint={text(meta.accountHint)}
                info={<p>{text(meta.accountInfo)}</p>}
              >
                <Input
                  id={adminId("vault-account-id")}
                  name="account_id"
                  required
                  autoComplete="off"
                  value={accountId}
                  onChange={(e) => setAccountId(e.target.value)}
                />
              </VaultField>
            </>
          )}
          <VaultField
            label={text(meta.publicKeyLabel)}
            id="vault-public-key"
            info={<p>{text(meta.publicKeyInfo)}</p>}
          >
            <Input
              id={adminId("vault-public-key")}
              name="public_key"
              required
              autoComplete="off"
              value={publicKey}
              onChange={(e) => setPublicKey(e.target.value)}
            />
          </VaultField>
          {meta.extraStringSettings.map((setting) => (
            <VaultField
              key={setting.key}
              label={text(setting.label)}
              id={`vault-setting-${setting.key}`}
              hint={text(setting.hint)}
              info={<p>{text(setting.info)}</p>}
            >
              <Input
                id={adminId(`vault-setting-${setting.key}`)}
                name={setting.key}
                required={setting.required}
                autoComplete="off"
                value={extraSettings[setting.key] ?? ""}
                onChange={(e) =>
                  setExtraSettings((prev) => ({
                    ...prev,
                    [setting.key]: e.target.value,
                  }))
                }
              />
            </VaultField>
          ))}
          <VaultField
            label={text(meta.privateKeyLabel)}
            id="vault-private-key"
            info={<p>{text(meta.privateKeyInfo)}</p>}
          >
            {current && (
              <p className="text-xs text-muted-foreground">
                {text(apiKey?.configured ? "Set" : "Not set")}
                {apiKey?.validated_at &&
                  `; ${text(providerName)} ${text("last accepted it ")}${formatDate(apiKey.validated_at)}`}
              </p>
            )}
            <SecretInput
              id={adminId("vault-private-key")}
              name="private_key"
              placeholder={text(
                apiKey?.configured ? "Leave blank to keep" : ""
              )}
              required={!apiKey?.configured}
              value={privateKey}
              onChange={(e) => setPrivateKey(e.target.value)}
            />
            <p className="text-xs text-muted-foreground">
              {text(meta.privateKeyHint)}
            </p>
          </VaultField>
          {(meta.supportsNetworkTokens || meta.supportsAccountUpdater) && (
            <div className="grid gap-3 rounded-md border p-3">
              {meta.supportsNetworkTokens && (
                <div className="flex items-start justify-between gap-4">
                  <div className="grid gap-1">
                    <div className="flex items-center gap-1.5">
                      <Label htmlFor={adminId("vault-network-tokens")}>
                        <AdminMessage id={"Network tokens"} />
                      </Label>
                      <InfoPopover label={text("Network tokens")}>
                        <p>
                          <AdminMessage
                            id={
                              "Provisions Visa and Mastercard network tokens for saved cards to improve renewal approval rates and keep cards working when physical cards are reissued. Requires the Basis Theory Network Tokens add-on."
                            }
                          />
                        </p>
                      </InfoPopover>
                    </div>
                    <p className="text-xs text-muted-foreground">
                      <AdminMessage
                        id={
                          "Provision card-network tokens for new and renewing cards."
                        }
                      />
                    </p>
                  </div>
                  <Switch
                    id={adminId("vault-network-tokens")}
                    checked={networkTokens}
                    onCheckedChange={setNetworkTokens}
                  />
                </div>
              )}
              {meta.supportsAccountUpdater && (
                <>
                  <div className="flex items-start justify-between gap-4">
                    <div className="grid gap-1">
                      <div className="flex items-center gap-1.5">
                        <Label htmlFor={adminId("vault-account-updater")}>
                          <AdminMessage id={"Account updater"} />
                        </Label>
                        <InfoPopover label={text("Account updater")}>
                          <p>
                            <AdminMessage
                              id={
                                "Automatically checks card networks before upcoming subscription renewals to refresh expired or replaced cards, reducing involuntary churn. Requires the Basis Theory Account Updater add-on."
                              }
                            />
                          </p>
                        </InfoPopover>
                      </div>
                      <p className="text-xs text-muted-foreground">
                        <AdminMessage
                          id={
                            "Automatically refresh expired or replaced cards before renewal."
                          }
                        />
                      </p>
                    </div>
                    <Switch
                      id={adminId("vault-account-updater")}
                      checked={accountUpdater}
                      onCheckedChange={setAccountUpdater}
                    />
                  </div>
                  {accountUpdater && (
                    <VaultField
                      label={text("Account updater lookahead (days)")}
                      id="vault-updater-lookahead"
                      hint={text(
                        "Optional: 1–120 days before renewal. Leave blank for the default of 14 days."
                      )}
                      info={
                        <p>
                          <AdminMessage
                            id={
                              "How many days ahead of a scheduled renewal OpenRails queries the card network for updated card details (1–120 days; defaults to 14 days if left blank)."
                            }
                          />
                        </p>
                      }
                    >
                      <Input
                        id={adminId("vault-updater-lookahead")}
                        type="number"
                        min={1}
                        max={120}
                        step={1}
                        placeholder="14"
                        value={lookaheadDays}
                        onChange={(e) => setLookaheadDays(e.target.value)}
                      />
                    </VaultField>
                  )}
                </>
              )}
            </div>
          )}
        </form>
        <DialogFooter>
          <Button
            type="button"
            variant="outline"
            disabled={mutation.isPending}
            onClick={close}
          >
            <AdminMessage id={"Cancel"} />
          </Button>
          <Button
            type="submit"
            form={adminId("custodian-form")}
            disabled={mutation.isPending}
          >
            {mutation.isPending ? text("Checking…") : text("Save")}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
