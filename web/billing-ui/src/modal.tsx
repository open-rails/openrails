// The payment dialogs work with the local form or the checkout origin. An
// accepted payment settles on the server even if the dialog is closed.
import type { ReactNode } from "react"
import { HugeiconsIcon } from "@hugeicons/react"
import { Cancel01Icon } from "@hugeicons/core-free-icons"

import {
  appearanceStyle,
  appearanceTheme,
  type BillingAppearance,
} from "#orck/appearance"
import { Button } from "#orck/components/ui/button"
import {
  Dialog,
  DialogClose,
  DialogContent,
  DialogDescription,
  DialogTitle,
} from "#orck/components/ui/dialog"
import {
  EmbeddedPayment,
  type EmbeddedPaymentProps,
} from "#orck/embedded-payment"
import { useMessages } from "#orck/i18n/context"
import { CheckoutPayment, type CheckoutPaymentProps } from "#orck/invoice-payment"

interface DialogProps {
  open: boolean
  onOpenChange: (open: boolean) => void
}

function PayDialog({
  open,
  onOpenChange,
  appearance,
  children,
}: DialogProps & { appearance?: BillingAppearance; children: ReactNode }) {
  const m = useMessages()
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent
        className="orck max-h-[calc(100dvh-2rem)] w-[460px] max-w-[calc(100vw-2rem)] gap-0 overflow-hidden bg-background p-6 text-foreground ring-0 [&>[data-slot=dialog-close]]:top-5 [&>[data-slot=dialog-close]]:right-5 [&>[data-slot=dialog-close]]:text-foreground"
        data-orck-theme={appearanceTheme(appearance)}
        style={appearanceStyle(appearance)}
        showCloseButton={false}
      >
        <DialogTitle className="sr-only">
          {m.t("embeddedPayment.title")}
        </DialogTitle>
        <DialogDescription className="sr-only">
          {m.t("checkout.dialogDescription")}
        </DialogDescription>
        <div className="max-h-[calc(100dvh-5rem)] min-h-0 touch-pan-y [scrollbar-width:none] overflow-y-auto overscroll-contain pt-7 pr-6 [-webkit-overflow-scrolling:touch] [&::-webkit-scrollbar]:hidden">
          {children}
        </div>
        <DialogClose
          data-slot="dialog-close"
          render={
            <Button
              variant="ghost"
              className="absolute top-4 right-4"
              size="icon-sm"
            />
          }
        >
          <HugeiconsIcon icon={Cancel01Icon} strokeWidth={2} />
          <span className="sr-only">{m.t("common.close")}</span>
        </DialogClose>
      </DialogContent>
    </Dialog>
  )
}

export interface CheckoutModalProps extends CheckoutPaymentProps, DialogProps {}

export function CheckoutModal({ open, onOpenChange, ...payment }: CheckoutModalProps) {
  return (
    <PayDialog open={open} onOpenChange={onOpenChange} appearance={payment.appearance}>
      <CheckoutPayment {...payment} />
    </PayDialog>
  )
}

export interface EmbeddedModalProps extends EmbeddedPaymentProps, DialogProps {
  appearance?: BillingAppearance
  /** Shown under the payment page, e.g. while completion is confirmed. */
  status?: React.ReactNode
}

export function EmbeddedModal({
  open,
  onOpenChange,
  appearance,
  status,
  ...payment
}: EmbeddedModalProps) {
  return (
    <PayDialog open={open} onOpenChange={onOpenChange} appearance={appearance}>
      <EmbeddedPayment {...payment} />
      {status}
    </PayDialog>
  )
}
