import * as React from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import type { PSP, RailDefinition } from "#orck/wire"
import { useAdminServices } from "#orba/context"
import { InfoPopover } from "#orba/components/info-popover"
import {
  activeRetiringSecrets,
  earliestRetiringExpiry,
} from "#orba/components/rotating-secret-list"
import { TypedConfirmDialog } from "#orba/components/typed-confirm-dialog"
import { Badge } from "#orba/components/ui/badge"
import { Button } from "#orba/components/ui/button"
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
import { ApiError } from "#orba/lib/api/client"
import { useRevisionSafeError } from "#orba/lib/revision"
import {
  useMerchantConfigEdits,
  useSolanaRebillingArmed,
} from "#orba/lib/capabilities"
import { useConfirm } from "#orba/lib/confirm"
import { errorText } from "#orba/lib/error-text"
import { formatDate } from "#orba/lib/format"
import {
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
import { ControlsCard } from "./controls"
import { CustodySettings } from "./custody"
import { AddPSPDialog } from "./psp-add-dialog"
import { EditPSPDialog } from "./psp-edit-dialog"
import {
  NEW_PAYMENTS_OFF,
  buildDeletePSPRequest,
  buildUnarchivePSPRequest,
  credentialTitle,
} from "./psp-model"
import { ReadOnlyNotice } from "./setting-fields"

export function PSPsTab() {
  const { selectedMerchant, adminQueries } = useAdminServices()

  const psps = useQuery(adminQueries.psps())
  const rails = useQuery(adminQueries.rails())
  const vaults = useQuery(adminQueries.cardVaults())
  const publicConfig = useQuery(adminQueries.config())
  const merchantConfig = useQuery(adminQueries.merchantConfiguration())
  const controls = useQuery(adminQueries.merchantControls())
  const merchantReadOnly = controls.data?.writes === "readonly"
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
        <span className="sr-only">Loading…</span>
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
      <h1 className="text-2xl font-semibold tracking-tight">
        Payment providers
      </h1>
      <ReadOnlyNotice />
      <ControlsCard />
      <section className="grid gap-5">
        <div className="flex flex-wrap items-start justify-between gap-4">
          <div className="grid min-w-0 flex-1 gap-1">
            <h2 className="text-base font-semibold">PSPs</h2>
            <p className="text-sm text-muted-foreground">
              The accounts this merchant takes payments through, one or more per
              rail.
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
              Retry
            </Button>
          </div>
        ) : pspsLoading || !psps.data ? (
          <div className="grid gap-2" role="status" data-skeleton="psps">
            <span className="sr-only">Loading…</span>
            <Skeleton className="h-10 w-full" />
            <Skeleton className="h-10 w-full" />
          </div>
        ) : !psps.data.data.length ? (
          <p className="py-2 text-sm text-muted-foreground">
            No PSPs configured.
          </p>
        ) : (
          <Table className="min-w-[44rem]">
            <TableHeader>
              <TableRow className="hover:bg-transparent">
                <TableHead className="text-muted-foreground">
                  Payment account
                </TableHead>
                <TableHead className="text-muted-foreground">
                  Environment
                </TableHead>
                <TableHead className="text-muted-foreground">
                  Credentials
                </TableHead>
                <TableHead className="text-muted-foreground">Status</TableHead>
                <TableHead className="text-muted-foreground">
                  <span className="inline-flex items-center gap-1.5">
                    Takes new payments
                    <InfoPopover label="Takes new payments">
                      <p>{NEW_PAYMENTS_OFF}</p>
                    </InfoPopover>
                  </span>
                </TableHead>
                {edits && (
                  <TableHead className="text-right text-muted-foreground">
                    Action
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
                  merchantReadOnly={merchantReadOnly}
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
      <CustodySettings
        psps={psps.data?.data ?? []}
        pspsLoading={pspsLoading}
        merchantReadOnly={merchantReadOnly}
      />
    </div>
  )
}

function PSPRow({
  psp,
  railDefinitions,
  vaultKinds,
  edits,
  merchantReadOnly,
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
  merchantReadOnly: boolean
  publicUrl?: string
  publicUrlLoading?: boolean
  outboundIPs?: string[]
  outboundIPsSource?: "configured" | "detected"
  solanaRebillingArmed: boolean | undefined
}) {
  const { toast, toastApiError, toastSaved, adminMutations, selectedMerchant } =
    useAdminServices()
  const handleMutationError = useRevisionSafeError()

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
  const unarmedReason = takesNewPaymentsBlockedReason(psp)
  const blockedNewPaymentsReason = !psp.takes_new_payments
    ? unarmedReason
    : undefined
  const blockedNewPaymentsTooltip = blockedNewPaymentsReason
    ? blockedNewPaymentsReason
    : undefined
  const isUnarmed = psp.armed === false || psp.status !== "active"
  const unarmedNewPaymentsWarning =
    psp.takes_new_payments && (unarmedReason || isUnarmed)
      ? (unarmedReason ??
        "Not armed: new checkouts are blocked until credentials are configured.")
      : undefined
  const readOnlyPausedNote =
    psp.takes_new_payments && !unarmedNewPaymentsWarning && merchantReadOnly
      ? "Paused while Provider access is Read-only."
      : undefined
  const apiOnlyCheckoutNote =
    psp.takes_new_payments && !unarmedNewPaymentsWarning && tokenizationHint
      ? "API/recurring only — tokenization key needed for browser checkout."
      : undefined

  // New payments on or off: off, its subscriptions still renew, and refunds
  // and webhooks still work. Turning one off asks first.
  const setNewPayments = async (on: boolean) => {
    if (on && blockedNewPaymentsReason) return
    if (
      !on &&
      !(await confirm({
        title: `Stop new payments through ${psp.key}?`,
        description: NEW_PAYMENTS_OFF,
        confirmLabel: "Stop new payments",
      }))
    )
      return
    try {
      const updated = await updatePSP.mutateAsync({
        id: psp.id,
        psp: { takes_new_payments: on, expected_revision: psp.revision },
      })
      toastSaved(
        updated,
        on
          ? `${psp.key} takes new payments`
          : `${psp.key} takes no new payments`
      )
    } catch (err) {
      handleMutationError(err, {
        subject: `PSP ${psp.key}`,
        action: "Change new payments",
      })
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
        description:
          "Stops all reads and writes to this PSP immediately while keeping historical records. To stop only new checkouts while keeping existing subscriptions running, turn off Takes new payments instead.",
        confirmLabel: "Archive PSP",
      }))
    )
      return
    try {
      const updated = await updatePSP.mutateAsync({
        id: psp.id,
        psp: {
          archived: true,
          expected_revision: psp.revision,
          ...(allowLast ? { allow_last: true } : {}),
        },
      })
      toastSaved(updated, "PSP archived")
    } catch (err) {
      if (err instanceof ApiError && err.code === "psp_last_active") {
        if (!allowLast) setConfirmLastOpen(true)
        else toastApiError(err, "Archive PSP")
        return
      }
      handleMutationError(err, {
        subject: `PSP ${psp.key}`,
        action: "Archive PSP",
      })
    }
  }

  const unarchive = async () => {
    const req = buildUnarchivePSPRequest(psp)
    if (
      !(await confirm({
        ...req.confirm,
        description: req.confirm.description,
        confirmLabel: req.confirm.confirmLabel,
      }))
    )
      return
    try {
      toastSaved(await updatePSP.mutateAsync(req.mutation), "PSP unarchived")
    } catch (err) {
      handleMutationError(err, {
        subject: `PSP ${psp.key}`,
        action: "Unarchive PSP",
      })
    }
  }

  const remove = async () => {
    const req = buildDeletePSPRequest(psp)
    if (
      !(await confirm({
        ...req.confirm,
        description: req.confirm.description,
        confirmLabel: req.confirm.confirmLabel,
        tone: "destructive",
      }))
    )
      return
    try {
      await deletePSP.mutateAsync(req.id)
      toast.success("PSP deleted")
    } catch (err) {
      toastApiError(err, "Delete PSP")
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
              Card vault:{" "}
              {cardStorageLabel(psp.rail, psp.card_vault, vaultKinds)}
            </span>
          )}
          {solanaHint && (
            <span
              className="mt-0.5 block text-xs whitespace-normal text-muted-foreground"
              data-testid="psp-solana-capability"
            >
              {solanaHint}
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
                  title={
                    sub.salt_configured
                      ? "Set"
                      : sub.default
                        ? "Not set: required for new checkouts"
                        : "Not set"
                  }
                >
                  Salt ({sub.subaccount}):{" "}
                  {sub.salt_configured ? "Set" : "Not set"}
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
                title={credentialTitle(credential)}
              >
                {credentialLabel(name)}:{" "}
                {credential.configured ? "Set" : "Not set"}
              </Badge>
            ))}
          </span>
        ) : (
          <span className="text-sm text-muted-foreground">None required</span>
        )}
        {tokenizationHint && (
          <p
            className="text-held mt-1 text-xs whitespace-normal"
            data-testid="psp-tokenization-hint"
          >
            {tokenizationHint}
          </p>
        )}
        {retiringSecrets.length > 0 && (
          <p
            className="mt-1 text-xs text-muted-foreground"
            data-testid="psp-retiring-secrets-summary"
          >
            {retiringSecrets.length === 1 ? (
              <>
                {psp.rail === "ccbill"
                  ? "1 retiring webhook token accepted until "
                  : "1 retiring webhook secret accepted until "}
                {formatDate(nextRetiringExpiry)}
              </>
            ) : (
              <>
                {retiringSecrets.length}
                {psp.rail === "ccbill"
                  ? " retiring webhook tokens (next expires "
                  : " retiring webhook secrets (next expires "}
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
          {status.label}
        </Badge>
        {status.reason && (
          <p className="mt-1 max-w-64 text-xs whitespace-normal text-muted-foreground">
            {status.reason}
          </p>
        )}
      </TableCell>
      <TableCell className="py-3" data-testid="psp-new-payments">
        {psp.archived ? (
          <span className="text-sm text-muted-foreground">Off</span>
        ) : (
          <div className="grid gap-1">
            <div
              className="inline-flex items-center gap-2"
              title={
                blockedNewPaymentsTooltip ??
                unarmedNewPaymentsWarning ??
                apiOnlyCheckoutNote
              }
            >
              <Switch
                aria-label={`${psp.key} takes new payments`}
                checked={psp.takes_new_payments}
                disabled={!edits || busy || Boolean(blockedNewPaymentsTooltip)}
                title={
                  blockedNewPaymentsTooltip ??
                  unarmedNewPaymentsWarning ??
                  apiOnlyCheckoutNote
                }
                onCheckedChange={(on) => void setNewPayments(on)}
              />
              <span className="text-sm">
                {psp.takes_new_payments ? "On" : "Off"}
              </span>
              {unarmedNewPaymentsWarning && (
                <Badge
                  variant="secondary"
                  className="bg-held-surface text-held"
                  data-testid="psp-new-payments-blocked"
                >
                  Blocked
                </Badge>
              )}
              {readOnlyPausedNote && (
                <Badge
                  variant="secondary"
                  className="text-muted-foreground"
                  data-testid="psp-new-payments-paused"
                >
                  Paused
                </Badge>
              )}
            </div>
            {blockedNewPaymentsReason && (
              <p
                className="max-w-52 text-xs whitespace-normal text-muted-foreground"
                data-testid="psp-new-payments-disabled-reason"
              >
                {blockedNewPaymentsReason}
              </p>
            )}
            {unarmedNewPaymentsWarning && (
              <p
                className="text-held max-w-52 text-xs whitespace-normal"
                data-testid="psp-new-payments-warning"
              >
                {unarmedNewPaymentsWarning}
              </p>
            )}
            {readOnlyPausedNote && (
              <p
                className="max-w-52 text-xs whitespace-normal text-muted-foreground"
                data-testid="psp-new-payments-paused-note"
              >
                {readOnlyPausedNote}
              </p>
            )}
            {apiOnlyCheckoutNote && (
              <p
                className="max-w-52 text-xs whitespace-normal text-muted-foreground"
                data-testid="psp-new-payments-api-only"
              >
                {apiOnlyCheckoutNote}
              </p>
            )}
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
                Unarchive
              </Button>
              {psp.deletable && (
                <Button
                  variant="outline"
                  size="sm"
                  disabled={busy}
                  onClick={() => void remove()}
                >
                  Delete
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
                  Delete
                </Button>
              ) : (
                <>
                  <Button
                    variant="outline"
                    size="sm"
                    disabled={busy}
                    onClick={() => archive(false)}
                  >
                    Archive
                  </Button>
                  <TypedConfirmDialog
                    open={confirmLastOpen}
                    onOpenChange={setConfirmLastOpen}
                    title={`Archive the last active ${railName(psp.rail)} PSP?`}
                    description="All reads and writes on this provider stop immediately and new payments are refused until another account is active. To stop only new checkouts while keeping existing subscriptions running, turn off Takes new payments instead."
                    confirmationWord="ARCHIVE"
                    actionLabel="Archive PSP"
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
