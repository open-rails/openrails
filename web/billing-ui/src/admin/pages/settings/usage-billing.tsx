import { AdminMessage, useAdminUI } from "#orck/admin/ui-context"
import { useAdminServices } from "#orck/admin/context"
import * as React from "react"
import { useQuery } from "@tanstack/react-query"

import { Button } from "#orck/admin/components/ui/button"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "#orck/admin/components/ui/dialog"
import { Input } from "#orck/admin/components/ui/input"
import { Label } from "#orck/admin/components/ui/label"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "#orck/admin/components/ui/table"
import {
  useCatalogSells,
  useMerchantConfig,
  useMerchantConfigEdits,
} from "#orck/admin/lib/capabilities"
import { DIALOG_FORM } from "#orck/admin/lib/dialog-width"
import {
  amountFromInput,
  currencyScale,
  formatSummaryAmount,
  isNegativeDecimal,
} from "#orck/admin/lib/format"
import type {
  MerchantConfigurationState,
  UsageBillingCurrency,
} from "#orck/client/generated/wire"
import { useConfigurationEdit } from "./configuration-edit"

// useUsageBillingShown is whether the Usage billing tab shows: the merchant
// sells usage or credit, or its configuration bills usage in a currency.
export function useUsageBillingShown(): boolean {
  const { adminQueries } = useAdminServices()
  const config = useMerchantConfig()
  const sells = useCatalogSells()
  const { data } = useQuery({
    ...adminQueries.merchantConfiguration(),
    enabled: config,
  })
  return (
    config &&
    (!!sells?.credit ||
      !!sells?.usage ||
      (data?.usage_billing?.currencies?.length ?? 0) > 0)
  )
}

// UsageBillingTab is the merchant-wide terms of usage and credit: the
// default credit limit per currency.
export function UsageBillingTab() {
  const { adminQueries } = useAdminServices()
  const { text } = useAdminUI()
  const edits = useMerchantConfigEdits()
  const { data: configuration } = useQuery(
    adminQueries.merchantConfiguration()
  )
  const [editing, setEditing] = React.useState<UsageBillingCurrency>()
  if (!configuration) return null
  const currencies = configuration.usage_billing?.currencies ?? []
  return (
    <div className="grid gap-8">
      <section className="grid gap-3" data-section="default-credit-limit">
        <div className="grid gap-1">
          <h2 className="text-base font-semibold">
            <AdminMessage id={"Default credit limit"} />
          </h2>
          <p className="text-sm text-muted-foreground">
            <AdminMessage
              id={
                "The unpaid usage a customer may run up in each currency, unless its own limit is set on its page."
              }
            />
          </p>
        </div>
        {!currencies.length ? (
          <p className="text-sm text-muted-foreground">
            <AdminMessage id={"No currency is set for usage billing."} />
          </p>
        ) : (
          <Table>
            <TableHeader>
              <TableRow className="hover:bg-transparent">
                {[
                  "Currency",
                  "Credit limit",
                  "Minimum invoice",
                  "Invoiced at",
                  "Delinquent from",
                  "Grace days",
                  "",
                ].map((h, i) => (
                  <TableHead key={i} className="text-muted-foreground">
                    {h && text(h)}
                  </TableHead>
                ))}
              </TableRow>
            </TableHeader>
            <TableBody>
              {currencies.map((c) => {
                const code = c.currency.toUpperCase()
                return (
                  <TableRow key={code} data-currency={code}>
                    <TableCell className="font-medium">{code}</TableCell>
                    <TableCell className="tabular-nums">
                      {formatSummaryAmount(c.credit_limit, code)}
                    </TableCell>
                    <TableCell className="tabular-nums">
                      {formatSummaryAmount(c.minimum_invoice_amount, code)}
                    </TableCell>
                    <TableCell className="tabular-nums">
                      {c.collection_threshold != null
                        ? formatSummaryAmount(c.collection_threshold, code)
                        : text("The credit limit")}
                    </TableCell>
                    <TableCell className="tabular-nums">
                      {c.delinquency_floor != null
                        ? formatSummaryAmount(c.delinquency_floor, code)
                        : text("One unit")}
                    </TableCell>
                    <TableCell className="tabular-nums">
                      {c.delinquency_grace_days ?? 14}
                    </TableCell>
                    <TableCell className="text-right">
                      {edits && (
                        <Button
                          size="sm"
                          variant="outline"
                          onClick={() => setEditing(c)}
                        >
                          <AdminMessage id={"Edit"} />
                        </Button>
                      )}
                    </TableCell>
                  </TableRow>
                )
              })}
            </TableBody>
          </Table>
        )}
        {configuration.usage_billing && (
          <p className="text-sm text-muted-foreground">
            <AdminMessage id={"Usage is invoiced on day "} />
            {configuration.usage_billing.billing_day}
            <AdminMessage id={" of the month."} />
          </p>
        )}
      </section>
      {editing && (
        <CreditLimitDialog
          key={editing.currency}
          configuration={configuration}
          currency={editing}
          close={() => setEditing(undefined)}
        />
      )}
    </div>
  )
}

// CreditLimitDialog edits one currency's default credit limit: the rest of
// the usage billing terms are kept as they are.
function CreditLimitDialog({
  configuration,
  currency,
  close,
}: {
  configuration: MerchantConfigurationState
  currency: UsageBillingCurrency
  close: () => void
}) {
  const { text, id: adminId } = useAdminUI()
  const edit = useConfigurationEdit(configuration)
  const code = currency.currency.toUpperCase()
  const scale = currencyScale(code)
  const [amount, setAmount] = React.useState("")
  const parsed = scale === undefined ? null : amountFromInput(amount, scale)
  const valid = amount !== "" && parsed !== null && !isNegativeDecimal(parsed)
  React.useEffect(() => {
    edit.open()
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [])
  const save = async () => {
    const usage = configuration.usage_billing
    if (!usage || !valid || parsed === null) return
    await edit.save(
      {
        usage_billing: {
          ...usage,
          currencies: usage.currencies.map((c) =>
            c.currency === currency.currency ? { ...c, credit_limit: parsed } : c
          ),
        },
      },
      `${code} ${text("default credit limit saved")}`,
      "Edit default credit limit"
    )
    close()
  }
  return (
    <Dialog open onOpenChange={(open) => !open && close()}>
      <DialogContent className={DIALOG_FORM}>
        <DialogHeader>
          <DialogTitle>
            {code} <AdminMessage id={"default credit limit"} />
          </DialogTitle>
          <DialogDescription>
            <AdminMessage id={"Now "} />
            {formatSummaryAmount(currency.credit_limit, code)}
            <AdminMessage
              id={
                ". A customer whose own limit is set keeps it."
              }
            />
          </DialogDescription>
        </DialogHeader>
        <div className="grid gap-1.5">
          <Label htmlFor={adminId("default-credit-limit")}>
            <AdminMessage id={"Credit limit"} />
          </Label>
          <Input
            id={adminId("default-credit-limit")}
            inputMode="decimal"
            value={amount}
            onChange={(e) => setAmount(e.target.value)}
          />
        </div>
        <DialogFooter>
          <Button variant="outline" onClick={close}>
            <AdminMessage id={"Cancel"} />
          </Button>
          <Button disabled={!valid} onClick={() => void save()}>
            <AdminMessage id={"Save"} />
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
