import * as React from "react"
import { HugeiconsIcon } from "@hugeicons/react"
import {
  Add01Icon,
  Cancel01Icon,
  Delete02Icon,
} from "@hugeicons/core-free-icons"
import { z } from "zod"

import type { BillingAppearance } from "#orck/appearance"
import type { BillingError } from "#orck/client/errors"
import type { PaymentMethodRemoval } from "#orck/client/generated/wire"
import type { PaymentMethod } from "#orck/client/types"
import { CardBrandPlate } from "#orck/components/card-brands"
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
import {
  Dialog,
  DialogClose,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from "#orck/components/ui/dialog"
import { Spinner } from "#orck/components/ui/spinner"
import { useMessages } from "#orck/i18n/context"
import type { Translator } from "#orck/i18n/messages"
import { useCustomerConfig } from "#orck/react/config"
import { usePaymentMethods } from "#orck/react/hooks"
import { useScopeProps } from "#orck/scope-props"
import {
  canSavePaymentMethod,
  cardRetryAfter,
  cardSetupDriver,
  routedPsps,
} from "#orck/psp"
import { visibleDelay } from "#orck/lib/visible"
import { cardText, RESET } from "./format"

const SavePaymentMethod = React.lazy(() =>
  import("#orck/save-payment-method").then((m) => ({
    default: m.SavePaymentMethod,
  }))
)
import { EmptyState, ErrorState, ListSkeleton, Section } from "./section"
import { useNotice } from "./notice"
import { BillingStatusBadge } from "./status-badge"

export interface PaymentMethodsPanelProps {
  /** Billing country to preselect when adding a card. */
  defaultCountry?: string
  /**
   * Offer a PSP whose `card_entry` is `server` for new cards: raw card numbers
   * in this page (PCI SAQ D / SAQ A-EP). Default `false`.
   */
  serverCardEntry?: boolean
  appearance?: BillingAppearance
  className?: string
}

function methodLabel(method: PaymentMethod, m: Translator): string {
  return cardText(method.card, m)
}

const removalStatusSchema: z.ZodType<PaymentMethodRemoval> = z.object({
  status: z.enum(["pending", "needs_support"]),
  reference: z.string().startsWith("pin_"),
})

function removeMessage(error: BillingError, m: Translator): string {
  if (error.status === 409 && error.code === "resource_conflict")
    return m.t("paymentMethods.inUse")
  if (
    error.status === 503 ||
    error.code === "invalid_response" ||
    error.code === "network_error"
  )
    return m.t("paymentMethods.removeFailed")
  return m.error(error)
}

/**
 * The customer's saved cards. "Add card" offers each PSP of the merchant's
 * payment setup (`GET /me/config`) that saves a card in the page; "Make
 * default" makes an eligible card the one that pays usage invoices and every
 * subscription without its own card.
 */
export function PaymentMethodsPanel({
  defaultCountry,
  serverCardEntry = false,
  appearance,
  className,
}: PaymentMethodsPanelProps) {
  const m = useMessages()
  const { t } = m
  const scope = useScopeProps(appearance)
  const state = usePaymentMethods()
  const [removing, setRemoving] = React.useState<PaymentMethod | null>(null)
  const [removeError, setRemoveError] = React.useState<BillingError | null>(
    null
  )
  const confirming = React.useRef(false)
  const [rowError, setRowError] = React.useState<{
    id: string
    message: string
  } | null>(null)
  const [adding, setAdding] = React.useState(false)
  const config = useCustomerConfig()
  const psps = routedPsps(config.config?.payment.psps ?? [])
  const savable = psps.filter((item) =>
    canSavePaymentMethod(item, { serverCardEntry })
  )
  const retryAfter =
    savable.length > 0 ? null : cardRetryAfter(psps, { serverCardEntry })
  const { refetch: refetchConfig } = config
  React.useEffect(() => {
    if (retryAfter === null) return
    const abort = new AbortController()
    visibleDelay(retryAfter * 1000, abort.signal).then(
      refetchConfig,
      () => undefined
    )
    return () => abort.abort()
  }, [retryAfter, refetchConfig, config.config])
  const [pspId, setPspId] = React.useState<string>()
  const psp = savable.find((item) => item.psp_id === pspId) ?? savable[0]
  const [notice, announce] = useNotice()
  const { data: removal } = removalStatusSchema.safeParse(
    removeError?.metadata.removal
  )
  const needsSupport = removal?.status === "needs_support"
  const supportUrl = config.config?.merchant.support_url

  const confirmRemove = async () => {
    if (!removing || confirming.current || needsSupport) return
    confirming.current = true
    setRemoveError(null)
    try {
      const result = await state.remove(removing.id)
      if (result) {
        setRemoveError(result)
        return
      }
      setRemoving(null)
      announce(t("paymentMethods.removed"))
    } finally {
      confirming.current = false
    }
  }

  const makeDefault = async (method: PaymentMethod) => {
    setRowError(null)
    const error = await state.setDefault(method.id)
    if (error) setRowError({ id: method.id, message: m.error(error) })
    else announce(t("paymentMethods.defaultUpdated"))
  }

  let body: React.ReactNode
  const methods = state.methods
  if (methods === null && state.error) {
    body = <ErrorState error={state.error} onRetry={state.refetch} />
  } else if (methods === null) {
    body = <ListSkeleton />
  } else if (methods.length === 0) {
    body = (
      <EmptyState
        title={t("paymentMethods.empty")}
        description={t("paymentMethods.emptyDescription")}
      />
    )
  } else {
    body = (
      <ul className="-my-1 divide-y divide-border">
        {methods.map((method) => {
          const label = methodLabel(method, m)
          const users = (method.subscriptions ?? [])
            .map((s) => s.display_name)
            .filter(Boolean)
          const health = method.health?.expiry_status
          const pending = state.pending[method.id]
          const meta = [
            users.length > 0 &&
              t("paymentMethods.usedBy", { names: users.join(", ") }),
          ].filter(Boolean)
          return (
            <li
              key={method.id}
              data-testid="payment-method-row"
              data-payment-method-id={method.id}
              className="flex flex-wrap items-center gap-x-3 gap-y-2 py-3.5"
            >
              <CardBrandPlate
                brand={method.card?.brand ?? undefined}
                fallback={(method.card?.brand ?? "card").slice(0, 4)}
              />
              <div className="grid min-w-40 flex-1 gap-0.5">
                <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
                  <span className="text-sm font-medium tabular-nums">
                    {label}
                  </span>
                  {health === "expired" || health === "expiring_soon" ? (
                    <BillingStatusBadge status={health} />
                  ) : method.health?.active === false ? (
                    <BillingStatusBadge status="needs_attention" />
                  ) : null}
                  {method.sync_status && method.sync_status !== "verified" ? (
                    <BillingStatusBadge status={method.sync_status} />
                  ) : null}
                  {method.default ? (
                    <BillingStatusBadge status="default" />
                  ) : null}
                </div>
                {meta.length > 0 ? (
                  <p className="text-sm text-muted-foreground tabular-nums">
                    {meta.join(" · ")}
                  </p>
                ) : null}
                {rowError?.id === method.id ? (
                  <p role="alert" className="text-sm text-destructive">
                    {rowError.message}
                  </p>
                ) : null}
              </div>
              <div className="ml-auto flex items-center gap-1">
                {!method.default && method.default_eligible ? (
                  <Button
                    variant="ghost"
                    size="sm"
                    className="text-muted-foreground"
                    disabled={!!pending}
                    onClick={() => void makeDefault(method)}
                  >
                    {pending === "default" ? <Spinner /> : null}
                    {t("paymentMethods.makeDefault")}
                  </Button>
                ) : null}
                <Button
                  variant="destructive"
                  size="icon-sm"
                  className="bg-red-600 text-white hover:bg-red-700"
                  aria-label={t("paymentMethods.removeLabel", { label })}
                  title={t("paymentMethods.remove")}
                  disabled={!!pending}
                  onClick={() => {
                    setRemoveError(null)
                    setRemoving(method)
                  }}
                >
                  {pending === "remove" ? (
                    <Spinner />
                  ) : (
                    <HugeiconsIcon icon={Delete02Icon} aria-hidden />
                  )}
                </Button>
              </div>
            </li>
          )
        })}
      </ul>
    )
  }

  const removingBusy = removing
    ? state.pending[removing.id] === "remove"
    : false
  const removingLabel = removing ? methodLabel(removing, m) : ""

  return (
    <Section
      title={t("paymentMethods.title")}
      description={t("paymentMethods.description")}
      appearance={appearance}
      className={className}
      data-testid="payment-methods-panel"
      action={
        psp ? (
          <Button variant="outline" size="sm" onClick={() => setAdding(true)}>
            <HugeiconsIcon
              icon={Add01Icon}
              aria-hidden
              data-icon="inline-start"
            />
            {t("paymentMethods.add")}
          </Button>
        ) : null
      }
    >
      {body}
      {methods !== null && state.error ? (
        <div className="pt-3">
          <ErrorState error={state.error} onRetry={state.refetch} />
        </div>
      ) : null}
      {config.error ? (
        <div className="pt-3">
          <ErrorState
            error={config.error}
            message={t("paymentMethods.addUnavailable")}
            onRetry={config.refetch}
          />
        </div>
      ) : retryAfter !== null ? (
        <p role="status" className="pt-3 text-sm text-muted-foreground">
          {t("paymentMethods.addUnavailable")}
        </p>
      ) : null}
      {notice}

      <AlertDialog
        open={removing !== null}
        onOpenChange={(open) => {
          if (!open && !removingBusy) setRemoving(null)
        }}
      >
        <AlertDialogContent
          className={`${scope.className} ${RESET} bg-popover text-popover-foreground`}
          data-orck-theme={scope["data-orck-theme"]}
          style={scope.style}
        >
          <AlertDialogHeader>
            <AlertDialogTitle>
              {t("paymentMethods.removeTitle", { label: removingLabel })}
            </AlertDialogTitle>
            <AlertDialogDescription>
              {t("paymentMethods.removeDescription")}
            </AlertDialogDescription>
          </AlertDialogHeader>
          {removeError ? (
            <p role="alert" className="break-words text-sm text-destructive">
              {needsSupport
                ? t("paymentMethods.removeNeedsSupport", {
                    reference: removal.reference,
                  })
                : removal
                  ? t("paymentMethods.removePending")
                  : removeMessage(removeError, m)}
            </p>
          ) : null}
          {needsSupport && supportUrl && /^https:\/\//i.test(supportUrl) && (
            <a
              className="text-sm underline"
              href={supportUrl}
              target="_blank"
              rel="noreferrer"
            >
              {t("paymentMethods.contactSupport")}
            </a>
          )}
          <AlertDialogFooter>
            <AlertDialogCancel disabled={removingBusy}>
              {t(needsSupport ? "common.close" : "common.cancel")}
            </AlertDialogCancel>
            {!needsSupport && (
              <Button
                variant="destructive"
                disabled={removingBusy}
                onClick={() => void confirmRemove()}
              >
                {removingBusy ? <Spinner /> : null}
                {t(
                  removeError
                    ? "paymentMethods.retryRemoval"
                    : "paymentMethods.removeConfirm"
                )}
              </Button>
            )}
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>

      {psp ? (
        <Dialog open={adding} onOpenChange={setAdding}>
          <DialogContent
            className={`${scope.className} ${RESET} max-h-[calc(100dvh-2rem)] overflow-y-auto bg-popover text-popover-foreground`}
            data-orck-theme={scope["data-orck-theme"]}
            style={scope.style}
            showCloseButton={false}
          >
            <DialogHeader>
              <DialogTitle>{t("paymentMethods.addTitle")}</DialogTitle>
              <DialogDescription>
                {t(
                  cardSetupDriver(psp) === "card"
                    ? "paymentMethods.addDescriptionServer"
                    : "paymentMethods.addDescription"
                )}
              </DialogDescription>
            </DialogHeader>
            {savable.length > 1 ? (
              <label className="grid gap-1.5 text-sm">
                {t("paymentMethods.provider")}
                <select
                  className="h-9 rounded-md border border-input bg-transparent px-2"
                  value={psp.psp_id}
                  onChange={(event) => setPspId(event.target.value)}
                >
                  {savable.map((item) => (
                    <option key={item.psp_id} value={item.psp_id}>
                      {item.display_name}
                    </option>
                  ))}
                </select>
              </label>
            ) : null}
            <React.Suspense
              fallback={
                <div className="flex justify-center py-6">
                  <Spinner />
                </div>
              }
            >
              <SavePaymentMethod
                key={psp.psp_id}
                psp={psp}
                serverCardEntry={serverCardEntry}
                defaultCountry={defaultCountry}
                appearance={appearance}
                onSaved={() => {
                  setAdding(false)
                  announce(t("paymentMethods.added"))
                }}
              />
            </React.Suspense>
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
              <span className="sr-only">{t("common.close")}</span>
            </DialogClose>
          </DialogContent>
        </Dialog>
      ) : null}
    </Section>
  )
}
