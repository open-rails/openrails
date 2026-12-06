import * as React from "react"
import { cn } from "cn"

import type { BillingAppearance } from "#orck/appearance"
import type { CreditBalance, CreditTransaction } from "#orck/client/types"
import { Button, buttonVariants } from "#orck/components/ui/button"
import { Input } from "#orck/components/ui/input"
import { Label } from "#orck/components/ui/label"
import { Spinner } from "#orck/components/ui/spinner"
import { useMessages } from "#orck/i18n/context"
import type { MessageKey } from "#orck/i18n/messages"
import {
  isAmount,
  isNegativeDecimal,
  isPositiveDecimal,
  isZeroDecimal,
  parseAmount,
} from "#orck/lib/money"
import { useCurrencyScales, useCustomerConfig } from "#orck/react/config"
import { useAccount, useCreditTransactions } from "#orck/react/hooks"
import { useUiSettings } from "#orck/scope-context"
import { formatDate, formatMoney } from "./format"
import { useNotice } from "./notice"
import { EmptyState, ErrorState, ListSkeleton, Section } from "./section"

export interface CreditBalancePanelProps {
  /** Initial currency or pricing unit code to display when multiple exist. */
  currency?: string
  /** Page size for credit transaction history. Default 20. */
  transactionLimit?: number
  /** Allow editing the customer's low-balance alert line. Default true. */
  allowLowBalanceEdit?: boolean
  /** Optional top-up action button callback, called with the active currency code. */
  onTopUp?: (currency: string) => void
  /** Optional link to the host's top-up page (uses `navigate` if set). */
  topUpHref?: string
  appearance?: BillingAppearance
  className?: string
}

function formatDateTime(
  value: string | null | undefined,
  locale?: string
): string | null {
  if (!value) return null
  const date = new Date(value)
  if (Number.isNaN(date.getTime())) return null
  try {
    return new Intl.DateTimeFormat(locale, {
      dateStyle: "medium",
      timeStyle: "short",
    }).format(date)
  } catch {
    return date.toISOString()
  }
}

function moneyOrFallback(
  amount: string,
  currency: string,
  scales: Readonly<Record<string, number>>,
  locale?: string
): string {
  return (
    formatMoney(amount, currency, scales, locale) ?? `${amount} ${currency}`
  )
}

function signedTransactionAmount(
  tx: CreditTransaction,
  scales: Readonly<Record<string, number>>,
  locale?: string
): string {
  const formatted = moneyOrFallback(tx.amount, tx.currency, scales, locale)
  return isPositiveDecimal(tx.amount) ? `+${formatted}` : formatted
}

export function CreditBalancePanel({
  currency: initialCurrency,
  transactionLimit = 20,
  allowLowBalanceEdit = true,
  onTopUp,
  topUpHref,
  appearance,
  className,
}: CreditBalancePanelProps) {
  const m = useMessages()
  const { t } = m
  const { locale, navigate } = useUiSettings()
  const accountState = useAccount()
  const scales = useCurrencyScales()
  const { config: customerConfig } = useCustomerConfig()
  const [selectedCurrency, setSelectedCurrency] = React.useState<string | null>(
    initialCurrency?.toUpperCase() ?? null
  )
  const [editingAlert, setEditingAlert] = React.useState(false)
  const [alertInput, setAlertInput] = React.useState("")
  const [alertError, setAlertError] = React.useState<string | null>(null)
  const [notice, announce] = useNotice()
  const alertInputId = React.useId()

  const balances = accountState.account?.credit_balances ?? null
  const activeBalance: CreditBalance | null = React.useMemo(() => {
    if (!balances || balances.length === 0) return null
    if (selectedCurrency) {
      const match = balances.find(
        (b) => b.currency.toUpperCase() === selectedCurrency.toUpperCase()
      )
      if (match) return match
    }
    return balances[0]
  }, [balances, selectedCurrency])

  const activeCurrency = activeBalance?.currency ?? ""
  const activeCurrencyRef = React.useRef(activeCurrency.toUpperCase())
  const savingAlertRef = React.useRef(false)
  React.useEffect(() => {
    activeCurrencyRef.current = activeCurrency.toUpperCase()
  }, [activeCurrency])

  const effectiveScales = React.useMemo(() => {
    const out: Record<string, number> = { ...scales }
    for (const bal of balances ?? []) {
      const code = bal.currency.toUpperCase()
      if (out[code] === undefined && bal.unit?.scale !== undefined) {
        out[code] = bal.unit.scale
      }
    }
    return out
  }, [scales, balances])

  const txState = useCreditTransactions({
    currency: activeCurrency,
    limit: transactionLimit,
  })

  const unitNames = React.useMemo(() => {
    const map = new Map<string, string>()
    for (const bal of balances ?? []) {
      if (bal.unit?.name) map.set(bal.currency.toUpperCase(), bal.unit.name)
    }
    for (const unit of customerConfig?.pricing_units ?? []) {
      map.set(unit.code.toUpperCase(), unit.name)
    }
    return map
  }, [balances, customerConfig])

  const lowBalanceLine = React.useMemo(() => {
    if (!activeCurrency || !accountState.account) return null
    return (
      accountState.account.low_balance_lines.find(
        (line) => line.currency.toUpperCase() === activeCurrency.toUpperCase()
      ) ?? null
    )
  }, [accountState.account, activeCurrency])

  const savingAlert = activeCurrency
    ? !!accountState.pending[activeCurrency.toUpperCase()]
    : false

  const openAlertEditor = () => {
    setAlertError(null)
    setAlertInput(
      lowBalanceLine && lowBalanceLine.source === "customer"
        ? lowBalanceLine.amount
        : ""
    )
    setEditingAlert(true)
  }

  const saveAlert = async (value: string | null) => {
    const targetCurrency = activeCurrency.toUpperCase()
    if (!targetCurrency || savingAlert || savingAlertRef.current) return
    setAlertError(null)
    let payload: string | null = value
    if (payload !== null) {
      const trimmed = payload.trim()
      const scale = effectiveScales[targetCurrency]
      const normalized =
        scale !== undefined
          ? parseAmount(trimmed, scale)
          : isAmount(trimmed)
            ? isZeroDecimal(trimmed)
              ? "0"
              : trimmed
            : null
      if (!normalized || isNegativeDecimal(normalized)) {
        setAlertError(t("creditBalance.lowBalanceInvalid"))
        return
      }
      payload = normalized
    }
    savingAlertRef.current = true
    try {
      const err = await accountState.setLowBalanceLine(targetCurrency, payload)
      if (err) {
        if (activeCurrencyRef.current === targetCurrency) {
          setAlertError(m.error(err))
        }
        return
      }
      if (activeCurrencyRef.current === targetCurrency) {
        setEditingAlert(false)
      }
      announce(t("creditBalance.lowBalanceSaved"))
    } finally {
      savingAlertRef.current = false
    }
  }

  const topUpAction =
    activeCurrency && onTopUp ? (
      <Button
        type="button"
        size="sm"
        onClick={() => onTopUp(activeCurrency)}
      >
        {t("creditBalance.topUp")}
      </Button>
    ) : activeCurrency && topUpHref ? (
      <a
        href={topUpHref}
        className={buttonVariants({ size: "sm" })}
        onClick={(event) => {
          if (!navigate) return
          event.preventDefault()
          navigate(topUpHref)
        }}
      >
        {t("creditBalance.topUp")}
      </a>
    ) : null

  let body: React.ReactNode
  if (balances === null && accountState.error) {
    body = (
      <ErrorState error={accountState.error} onRetry={accountState.refetch} />
    )
  } else if (balances === null) {
    body = <ListSkeleton rows={2} />
  } else if (!activeBalance) {
    body = (
      <EmptyState
        title={t("creditBalance.empty")}
        description={t("creditBalance.emptyDescription")}
      />
    )
  } else {
    const fmt = (val: string) =>
      moneyOrFallback(val, activeBalance.currency, effectiveScales, locale)
    const hasPending = !isZeroDecimal(activeBalance.pending_amount)
    const hasAccrued = !isZeroDecimal(activeBalance.accrued_amount)
    const hasOverdraft = !isZeroDecimal(activeBalance.overdraft_amount)
    const hasArrears =
      activeBalance.receivable !== null &&
      !isZeroDecimal(activeBalance.receivable.amount_due)
    const depletesAt = formatDateTime(activeBalance.depletes_at, locale)
    const burnRate = !isZeroDecimal(activeBalance.accrual_rate_per_hour)
      ? fmt(activeBalance.accrual_rate_per_hour)
      : null

    const alertSummary =
      !lowBalanceLine ||
      lowBalanceLine.source === "none" ||
      isZeroDecimal(lowBalanceLine.amount)
        ? t("creditBalance.lowBalanceOff")
        : lowBalanceLine.source === "merchant"
          ? t("creditBalance.lowBalanceMerchant", {
              amount: fmt(lowBalanceLine.amount),
            })
          : t("creditBalance.lowBalanceCustomer", {
              amount: fmt(lowBalanceLine.amount),
            })

    body = (
      <div className="grid gap-5">
        {balances.length > 1 ? (
          <div
            role="group"
            aria-label={t("creditBalance.title")}
            className="flex flex-wrap gap-2"
            data-testid="credit-balance-switcher"
          >
            {balances.map((bal) => {
              const code = bal.currency.toUpperCase()
              const active =
                code === activeBalance.currency.toUpperCase()
              const label = unitNames.get(code)
                ? `${unitNames.get(code)} (${code})`
                : code
              return (
                <Button
                  key={bal.currency}
                  type="button"
                  size="sm"
                  variant={active ? "default" : "outline"}
                  aria-pressed={active}
                  onClick={() => {
                    setSelectedCurrency(code)
                    setEditingAlert(false)
                    setAlertError(null)
                  }}
                >
                  {label}
                </Button>
              )
            })}
          </div>
        ) : null}

        <div
          data-testid="credit-balance-card"
          data-currency={activeBalance.currency}
          className="grid gap-4 rounded-lg border border-border bg-muted/20 p-4"
        >
          <div className="flex flex-wrap items-baseline justify-between gap-2">
            <div className="grid gap-0.5">
              <span className="text-xs font-medium text-muted-foreground">
                {t("creditBalance.available")}
              </span>
              <span
                data-testid="credit-balance-available"
                className="text-2xl font-semibold tabular-nums"
              >
                {fmt(activeBalance.available_amount)}
              </span>
            </div>
            {hasArrears && activeBalance.receivable ? (
              <span
                data-testid="credit-balance-arrears"
                className="rounded-md bg-destructive/10 px-2.5 py-1 text-xs font-medium text-destructive tabular-nums"
              >
                {t("creditBalance.amountDue", {
                  amount: fmt(activeBalance.receivable.amount_due),
                })}
              </span>
            ) : null}
          </div>

          <dl className="m-0 grid grid-cols-2 gap-3 text-sm @md:grid-cols-4">
            <div className="grid gap-0.5">
              <dt className="text-xs text-muted-foreground">
                {t("creditBalance.balance")}
              </dt>
              <dd className="m-0 font-medium tabular-nums">
                {fmt(activeBalance.balance)}
              </dd>
            </div>
            {hasPending ? (
              <div className="grid gap-0.5">
                <dt className="text-xs text-muted-foreground">
                  {t("creditBalance.pending")}
                </dt>
                <dd className="m-0 font-medium tabular-nums">
                  {fmt(activeBalance.pending_amount)}
                </dd>
              </div>
            ) : null}
            {hasAccrued ? (
              <div className="grid gap-0.5">
                <dt className="text-xs text-muted-foreground">
                  {t("creditBalance.accrued")}
                </dt>
                <dd className="m-0 font-medium tabular-nums">
                  {fmt(activeBalance.accrued_amount)}
                </dd>
              </div>
            ) : null}
            {hasOverdraft ? (
              <div className="grid gap-0.5">
                <dt className="text-xs text-destructive">
                  {t("creditBalance.overdraft")}
                </dt>
                <dd className="m-0 font-medium text-destructive tabular-nums">
                  {fmt(activeBalance.overdraft_amount)}
                </dd>
              </div>
            ) : null}
          </dl>

          {depletesAt ? (
            <p
              data-testid="credit-balance-depletion"
              className="text-xs text-muted-foreground tabular-nums"
            >
              {[
                t("creditBalance.depletesAt", { date: depletesAt }),
                burnRate && t("creditBalance.burnRate", { rate: burnRate }),
              ]
                .filter(Boolean)
                .join(" · ")}
            </p>
          ) : null}

          {allowLowBalanceEdit ? (
            <div className="border-t border-border/70 pt-3">
              {!editingAlert ? (
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <div className="text-xs">
                    <span className="font-medium">
                      {t("creditBalance.lowBalanceTitle")}:
                    </span>{" "}
                    <span className="text-muted-foreground tabular-nums">
                      {alertSummary}
                    </span>
                  </div>
                  <Button
                    type="button"
                    variant="ghost"
                    size="sm"
                    onClick={openAlertEditor}
                  >
                    {t("creditBalance.lowBalanceEdit")}
                  </Button>
                </div>
              ) : (
                <form
                  className="grid gap-2.5"
                  noValidate
                  onSubmit={(event) => {
                    event.preventDefault()
                    void saveAlert(alertInput)
                  }}
                >
                  <div className="grid gap-1">
                    <Label htmlFor={alertInputId} className="text-xs">
                      {t("creditBalance.lowBalanceLabel", {
                        currency: activeBalance.currency,
                      })}
                    </Label>
                    <Input
                      id={alertInputId}
                      type="text"
                      inputMode="decimal"
                      value={alertInput}
                      disabled={savingAlert}
                      placeholder={t("creditBalance.lowBalancePlaceholder")}
                      onChange={(event) => setAlertInput(event.target.value)}
                    />
                  </div>
                  {alertError ? (
                    <p role="alert" className="text-xs text-destructive">
                      {alertError}
                    </p>
                  ) : null}
                  <div className="flex flex-wrap gap-2">
                    <Button type="submit" size="sm" disabled={savingAlert}>
                      {savingAlert ? <Spinner /> : null}
                      {savingAlert ? t("common.saving") : t("common.save")}
                    </Button>
                    <Button
                      type="button"
                      variant="outline"
                      size="sm"
                      disabled={savingAlert}
                      onClick={() => void saveAlert("0")}
                    >
                      {t("creditBalance.lowBalanceDisable")}
                    </Button>
                    <Button
                      type="button"
                      variant="outline"
                      size="sm"
                      disabled={savingAlert}
                      onClick={() => void saveAlert(null)}
                    >
                      {t("creditBalance.lowBalanceReset")}
                    </Button>
                    <Button
                      type="button"
                      variant="ghost"
                      size="sm"
                      disabled={savingAlert}
                      onClick={() => {
                        setEditingAlert(false)
                        setAlertError(null)
                      }}
                    >
                      {t("common.cancel")}
                    </Button>
                  </div>
                </form>
              )}
            </div>
          ) : null}
        </div>

        <div className="grid gap-3">
          <h3 className="m-0 text-sm font-semibold">
            {t("creditBalance.transactionsTitle")}
          </h3>
          {txState.transactions === null && txState.error ? (
            <ErrorState error={txState.error} onRetry={txState.refetch} />
          ) : txState.transactions === null ? (
            <ListSkeleton rows={3} />
          ) : txState.transactions.length === 0 ? (
            <EmptyState
              title={t("creditBalance.transactionsEmpty")}
              description={t("creditBalance.transactionsEmptyDescription")}
            />
          ) : (
            <div className="-mx-1 overflow-x-auto px-1">
              <table
                className={cn(
                  "w-full border-collapse text-sm",
                  txState.loading && "opacity-60 transition-opacity"
                )}
                aria-busy={txState.loading || undefined}
              >
                <thead>
                  <tr className="border-b text-left text-xs text-muted-foreground">
                    <th scope="col" className="py-2 pr-3 font-medium">
                      {t("creditBalance.date")}
                    </th>
                    <th scope="col" className="py-2 pr-3 font-medium">
                      {t("creditBalance.type")}
                    </th>
                    <th
                      scope="col"
                      className="hidden py-2 pr-3 font-medium @md:table-cell"
                    >
                      {t("creditBalance.source")}
                    </th>
                    <th scope="col" className="py-2 pr-3 text-right font-medium">
                      {t("creditBalance.amount")}
                    </th>
                    <th scope="col" className="py-2 text-right font-medium">
                      {t("creditBalance.endingBalance")}
                    </th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-border">
                  {txState.transactions.map((tx) => {
                    const typeLabel =
                      tx.type in m.messages.creditBalance.types
                        ? t(`creditBalance.types.${tx.type}` as MessageKey)
                        : tx.type
                    const date =
                      formatDate(tx.created_at, locale) ??
                      t("common.notAvailable")
                    const signed = signedTransactionAmount(
                      tx,
                      effectiveScales,
                      locale
                    )
                    const ending = moneyOrFallback(
                      tx.ending_balance,
                      tx.currency,
                      effectiveScales,
                      locale
                    )
                    return (
                      <tr
                        key={tx.id}
                        data-testid="credit-transaction-row"
                        data-transaction-id={tx.id}
                      >
                        <td className="py-2.5 pr-3 whitespace-nowrap tabular-nums">
                          {date}
                        </td>
                        <td className="py-2.5 pr-3 font-medium">{typeLabel}</td>
                        <td className="hidden py-2.5 pr-3 text-muted-foreground @md:table-cell">
                          {tx.source || t("common.notAvailable")}
                        </td>
                        <td
                          className={cn(
                            "py-2.5 pr-3 text-right font-medium whitespace-nowrap tabular-nums",
                            isPositiveDecimal(tx.amount) &&
                              "text-[color:var(--orck-success)]"
                          )}
                        >
                          {signed}
                        </td>
                        <td className="py-2.5 text-right whitespace-nowrap text-muted-foreground tabular-nums">
                          {ending}
                        </td>
                      </tr>
                    )
                  })}
                </tbody>
              </table>
            </div>
          )}
          {txState.transactions !== null && txState.error ? (
            <ErrorState error={txState.error} onRetry={txState.refetch} />
          ) : null}
          {txState.hasMore ? (
            <div className="flex justify-center pt-1">
              <Button
                type="button"
                variant="outline"
                size="sm"
                disabled={txState.loadingMore || txState.loading}
                onClick={() => void txState.loadMore()}
              >
                {txState.loadingMore ? <Spinner /> : null}
                {txState.loadingMore
                  ? t("common.loadingMore")
                  : t("common.loadMore")}
              </Button>
            </div>
          ) : null}
        </div>
      </div>
    )
  }

  return (
    <Section
      title={t("creditBalance.title")}
      description={t("creditBalance.description")}
      action={topUpAction}
      appearance={appearance}
      className={className}
      data-testid="credit-balance-panel"
    >
      {body}
      {balances !== null && accountState.error ? (
        <div className="pt-3">
          <ErrorState
            error={accountState.error}
            onRetry={accountState.refetch}
          />
        </div>
      ) : null}
      {notice}
    </Section>
  )
}
