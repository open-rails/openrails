import * as React from "react"

import type { BillingAppearance } from "#orck/appearance"

import { isWalletRejection } from "#orck/client/client"
import type { BillingError } from "#orck/client/errors"
import {
  AlertDialog,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "#orck/components/ui/alert-dialog"
import { Button } from "#orck/components/ui/button"
import { Spinner } from "#orck/components/ui/spinner"
import { useMessages } from "#orck/i18n/context"
import type { SubscriptionAction } from "#orck/react/hooks"
import { useScopeProps } from "#orck/scope-props"
import { RESET } from "./format"

// Key it per subscription so each opening starts afresh. It asks no reason: a
// host that wants the customer's words asks for them itself, on
// BillingProvider's onChange.
export interface CancelSubscriptionDialogProps {
  open: boolean
  onOpenChange: (open: boolean) => void
  /** Subscription display name. */
  name: string
  /** Offers an optional on-chain cancellation when a wallet is available. */
  onChain?: boolean
  /** In-flight stage, when canceling. */
  pending?: SubscriptionAction
  /** Resolves null on success; the dialog then closes. */
  onConfirm: (revokeOnChain: boolean) => Promise<BillingError | null>
  appearance?: BillingAppearance
}

export function CancelSubscriptionDialog({
  open,
  onOpenChange,
  name,
  onChain = false,
  pending,
  onConfirm,
  appearance,
}: CancelSubscriptionDialogProps) {
  const m = useMessages()
  const { t } = m
  const scope = useScopeProps(appearance)
  const [revokeOnChain, setRevokeOnChain] = React.useState(false)
  const [error, setError] = React.useState<BillingError | null>(null)
  const busy = pending !== undefined

  const confirm = async () => {
    if (busy) return
    setError(null)
    const result = await onConfirm(revokeOnChain)
    if (!result) onOpenChange(false)
    else if (!isWalletRejection(result)) setError(result)
  }

  const stageLabel =
    pending === "cancel" && revokeOnChain
      ? t("cancel.preparing")
      : pending === "signing"
        ? t("cancel.signing")
        : pending === "confirming"
          ? t("cancel.confirming")
          : busy
            ? t("cancel.working")
            : revokeOnChain
              ? t("cancel.confirmWallet")
              : t("cancel.confirm")

  return (
    <AlertDialog
      open={open}
      onOpenChange={(next) => {
        if (!next && busy) return
        onOpenChange(next)
      }}
    >
      <AlertDialogContent
        className={`${scope.className} ${RESET} bg-popover text-popover-foreground`}
        data-orck-theme={scope["data-orck-theme"]}
        style={scope.style}
      >
        <form
          className="grid gap-5"
          noValidate
          onSubmit={(event) => {
            event.preventDefault()
            void confirm()
          }}
        >
          <AlertDialogHeader>
            <AlertDialogTitle>{t("cancel.title", { name })}</AlertDialogTitle>
            <AlertDialogDescription>
              {t("cancel.description")}
            </AlertDialogDescription>
          </AlertDialogHeader>
          {onChain ? (
            <label className="flex items-start gap-2 text-sm">
              <input
                type="checkbox"
                checked={revokeOnChain}
                disabled={busy}
                onChange={(event) => setRevokeOnChain(event.target.checked)}
              />
              <span>{t("cancel.revokeOnChain")}</span>
            </label>
          ) : null}
          {error ? (
            <p role="alert" className="text-sm text-destructive">
              {m.error(error)}
            </p>
          ) : null}
          <AlertDialogFooter>
            <AlertDialogCancel disabled={busy}>
              {t("cancel.keep")}
            </AlertDialogCancel>
            <Button type="submit" variant="destructive" disabled={busy}>
              {busy ? <Spinner /> : null}
              {stageLabel}
            </Button>
          </AlertDialogFooter>
        </form>
      </AlertDialogContent>
    </AlertDialog>
  )
}
