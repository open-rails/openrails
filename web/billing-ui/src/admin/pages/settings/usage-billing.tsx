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
} from "#orck/admin/lib/format"
import type {
  MerchantConfigurationState,
  TrustTier,
  UsageBillingCurrency,
} from "#orck/client/generated/wire"
import { allows } from "#orck/admin/pages/customers/spending-limits"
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
// default credit limit per currency, and the trust tiers customers graduate
// to by what they paid, with what each tier may spend.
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
  const tiers = configuration.trust_tiers ?? []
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
      <section className="grid gap-3" data-section="trust-tiers">
        <div className="grid gap-1">
          <h2 className="text-base font-semibold">
            <AdminMessage id={"Trust tiers"} />
          </h2>
          <p className="text-sm text-muted-foreground">
            <AdminMessage
              id={
                "Customers reach a tier by what they paid; the billing policy bound to it sets what they may spend in each window."
              }
            />
          </p>
        </div>
        {!tiers.length ? (
          <p className="text-sm text-muted-foreground">
            <AdminMessage
              id={
                "No trust tiers: every customer spends under the merchant's default policy."
              }
            />
          </p>
        ) : (
          <Table>
            <TableHeader>
              <TableRow className="hover:bg-transparent">
                {["Tier", "Reached by", "It allows"].map((h) => (
                  <TableHead key={h} className="text-muted-foreground">
                    {text(h)}
                  </TableHead>
                ))}
              </TableRow>
            </TableHeader>
            <TableBody>
              {tiers.map((tier) => (
                <TableRow key={tier.name} data-tier={tier.name}>
                  <TableCell className="font-medium">{tier.name}</TableCell>
                  <TableCell className="whitespace-normal">
                    {requirementsText(tier, text)}
                  </TableCell>
                  <TableCell className="whitespace-normal">
                    {tierAllows(configuration, tier) || text("No limit")}
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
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

// requirementsText is "USD: paid $50.00, 30 days after the first payment".
function requirementsText(tier: TrustTier, text: (s: string) => string) {
  return tier.requirements
    .map((r) => {
      const code = r.currency.toUpperCase()
      const parts = [
        r.net_paid_amount
          ? `${text("paid")} ${formatSummaryAmount(r.net_paid_amount, code)}`
          : "",
        r.days_since_first_payment
          ? `${r.days_since_first_payment} ${text("days after the first payment")}`
          : "",
      ].filter(Boolean)
      return `${code}: ${parts.join(", ") || text("any payment")}`
    })
    .join(" · ")
}

// tierAllows is the spend windows of the policy bound to tier, in each
// currency it names.
function tierAllows(configuration: MerchantConfigurationState, tier: TrustTier) {
  const currencies = [
    ...new Set(tier.requirements.map((r) => r.currency.toUpperCase())),
  ]
  return [
    ...new Set(currencies.map((c) => allows(configuration, tier.name, c))),
  ]
    .filter(Boolean)
    .join(" · ")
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
  const valid = amount !== "" && parsed !== null && !parsed.startsWith("-")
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
