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
import type {
  CancellationFeedback,
  CancellationReasonOption,
} from "#orck/react/context"
import type { SubscriptionAction } from "#orck/react/hooks"
import { useScopeProps } from "#orck/scope-props"
import { RESET } from "./format"

export type { CancellationFeedback, CancellationReasonOption }

// Key it per subscription so each opening starts afresh. Without
// `cancellationReasons`, it asks no reason (hosts may ask on onChange).
export interface CancelSubscriptionDialogProps {
  open: boolean
  onOpenChange: (open: boolean) => void
  /** Subscription display name. */
  name: string
  /** Offers an optional on-chain cancellation when a wallet is available. */
  onChain?: boolean
  /** Optional list of cancellation reason choices shown as radios. */
  cancellationReasons?: readonly CancellationReasonOption[]
  /** In-flight stage, when canceling. */
  pending?: SubscriptionAction
  /** Resolves null on success; the dialog then closes. */
  onConfirm: (
    revokeOnChain: boolean,
    feedback?: CancellationFeedback
  ) => Promise<BillingError | null>
  appearance?: BillingAppearance
}

export function CancelSubscriptionDialog({
  open,
  onOpenChange,
  name,
  onChain = false,
  cancellationReasons,
  pending,
  onConfirm,
  appearance,
}: CancelSubscriptionDialogProps) {
  const m = useMessages()
  const { t } = m
  const scope = useScopeProps(appearance)
  const [revokeOnChain, setRevokeOnChain] = React.useState(false)
  const [selectedReason, setSelectedReason] = React.useState<string>("")
  const [comment, setComment] = React.useState("")
  const [error, setError] = React.useState<BillingError | null>(null)
  const commentId = React.useId()
  const reasonGroupName = React.useId()
  const submittingRef = React.useRef(false)
  const busy = pending !== undefined
  const reasons = cancellationReasons?.length ? cancellationReasons : undefined
  const selectedOption = reasons?.find((opt) => opt.value === selectedReason)

  const confirm = async () => {
    if (busy || submittingRef.current) return
    submittingRef.current = true
    setError(null)
    const trimmedComment = comment.trim()
    const feedback: CancellationFeedback | undefined = selectedOption
      ? {
          reason: selectedOption.value,
          ...(selectedOption.allowComment && trimmedComment
            ? { comment: trimmedComment }
            : {}),
        }
      : undefined
    try {
      const result = await onConfirm(revokeOnChain, feedback)
      if (!result) onOpenChange(false)
      else if (!isWalletRejection(result)) setError(result)
    } finally {
      submittingRef.current = false
    }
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
          {reasons ? (
            <fieldset className="m-0 grid gap-2 border-0 p-0">
              <legend className="mb-1 text-sm font-medium">
                {t("cancel.reasonPrompt")}
              </legend>
              <div className="grid gap-1.5">
                {reasons.map((option) => (
                  <label
                    key={option.value}
                    className="flex cursor-pointer items-center gap-2 rounded-md border border-border/70 px-3 py-2 text-sm hover:bg-muted/40"
                  >
                    <input
                      type="radio"
                      name={reasonGroupName}
                      value={option.value}
                      checked={selectedReason === option.value}
                      disabled={busy}
                      onChange={() => setSelectedReason(option.value)}
                    />
                    <span>{option.label}</span>
                  </label>
                ))}
              </div>
              {selectedOption?.allowComment ? (
                <div className="mt-1 grid gap-1.5">
                  <label htmlFor={commentId} className="text-xs font-medium">
                    {t("cancel.commentLabel")}
                  </label>
                  <textarea
                    id={commentId}
                    rows={3}
                    maxLength={500}
                    value={comment}
                    disabled={busy}
                    placeholder={t("cancel.commentPlaceholder")}
                    onChange={(event) => setComment(event.target.value)}
                    className="w-full rounded-md border border-input bg-background px-3 py-2 text-sm text-foreground placeholder:text-muted-foreground focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none disabled:opacity-50"
                  />
                </div>
              ) : null}
            </fieldset>
          ) : null}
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
