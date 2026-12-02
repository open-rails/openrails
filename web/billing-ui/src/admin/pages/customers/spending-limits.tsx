import { AdminMessage, useAdminUI } from "#orck/admin/ui-context"
import { useAdminServices } from "#orck/admin/context"
import * as React from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"

import { Button } from "#orck/admin/components/ui/button"
import {
  Card,
  CardContent,
  CardHeader,
  CardTitle,
} from "#orck/admin/components/ui/card"
import { Input } from "#orck/admin/components/ui/input"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "#orck/admin/components/ui/select"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "#orck/admin/components/ui/table"
import {
  useAdminUpdates,
  useCatalogSells,
  useMerchantConfig,
} from "#orck/admin/lib/capabilities"
import {
  amountFromInput,
  currencyScale,
  formatDay,
  formatSummaryAmount,
} from "#orck/admin/lib/format"
import type { Customer } from "#orck/client/generated/wire"

// SpendingLimits is what a customer may run up unpaid and spend, per
// currency: its credit limit, its trust level, and what
// it paid. It shows only where those matter: a merchant selling usage or
// credit, or a customer holding a limit.
export function SpendingLimits({ customer }: { customer: Customer }) {
  const { adminQueries, adminMutations, queryKeys, toast, toastApiError } =
    useAdminServices()
  const { text } = useAdminUI()
  const sells = useCatalogSells()
  const config = useMerchantConfig()
  const canUpdate = useAdminUpdates()
  const queryClient = useQueryClient()
  const { data: configuration } = useQuery({
    ...adminQueries.merchantConfiguration(),
    enabled: config,
  })
  const setLimit = useMutation(adminMutations.setCreditLimit())
  const [currency, setCurrency] = React.useState("")
  const [amount, setAmount] = React.useState("")

  const limits = customer.settings.credit_limits
  const usage = (configuration?.usage_billing?.currencies ?? []).map((c) =>
    c.currency.toUpperCase()
  )
  const held = limits.some((l) => BigInt(l.amount) > 0n)
  if (!sells?.credit && !sells?.usage && usage.length === 0 && !held)
    return null
  const currencies = [
    ...new Set([
      ...usage,
      ...limits.map((l) => l.currency.toUpperCase()),
      ...customer.trust_levels.map((t) => t.currency.toUpperCase()),
    ]),
  ].sort()
  const chosen = currency || currencies[0] || "USD"
  const scale = currencyScale(chosen)
  const parsed = scale === undefined ? null : amountFromInput(amount, scale)
  const valid = amount !== "" && parsed !== null && !parsed.startsWith("-")

  const save = async (event: React.FormEvent) => {
    event.preventDefault()
    if (!valid || parsed === null) return
    try {
      await setLimit.mutateAsync({
        customerId: customer.id,
        currency: chosen,
        amount: parsed,
      })
      await queryClient.invalidateQueries({
        queryKey: queryKeys.customer(customer.id),
      })
      setAmount("")
      toast.success(text("Credit limit updated"))
    } catch (err) {
      toastApiError(err, "Set credit limit")
    }
  }

  return (
    <Card data-section="spending-limits">
      <CardHeader>
        <CardTitle className="text-sm">
          <AdminMessage id={"Spending limits"} />
        </CardTitle>
      </CardHeader>
      <CardContent className="grid gap-4">
        <p className="text-xs text-muted-foreground">
          <AdminMessage
            id={
              "The credit limit is how much unpaid usage the customer may run up. Products and trust tiers grant metered limits."
            }
          />
        </p>
        {currencies.length > 0 && (
          <Table>
            <TableHeader>
              <TableRow className="hover:bg-transparent">
                {[
                  "Currency",
                  "Credit limit",
                  "Trust level",
                  "Net paid",
                  "First paid",
                ].map((h) => (
                  <TableHead key={h} className="text-muted-foreground">
                    {text(h)}
                  </TableHead>
                ))}
              </TableRow>
            </TableHeader>
            <TableBody>
              {currencies.map((code) => {
                const limit = limits.find(
                  (l) => l.currency.toUpperCase() === code
                )
                const trust = customer.trust_levels.find(
                  (t) => t.currency.toUpperCase() === code
                )
                const level = trust?.trust_level ?? ""
                return (
                  <TableRow key={code} data-currency={code}>
                    <TableCell className="font-medium">{code}</TableCell>
                    <TableCell className="tabular-nums">
                      {limit && BigInt(limit.amount) > 0n
                        ? formatSummaryAmount(limit.amount, code)
                        : text("None")}
                    </TableCell>
                    <TableCell>
                      <span className="flex flex-col">
                        <span>{level || text("Default")}</span>
                        <span className="text-xs text-muted-foreground">
                          {text(
                            trust?.source === "explicit"
                              ? "Set by hand"
                              : trust?.source === "rule"
                                ? "By your trust tiers"
                                : "Default"
                          )}
                        </span>
                      </span>
                    </TableCell>
                    <TableCell className="tabular-nums">
                      {formatSummaryAmount(trust?.net_paid_amount ?? "0", code)}
                    </TableCell>
                    <TableCell className="tabular-nums">
                      {trust?.first_paid_at
                        ? formatDay(trust.first_paid_at)
                        : "—"}
                    </TableCell>
                  </TableRow>
                )
              })}
            </TableBody>
          </Table>
        )}
        {canUpdate && (
          <form
            className="flex flex-wrap items-end gap-2"
            onSubmit={(event) => void save(event)}
          >
            <Select
              items={(currencies.length ? currencies : [chosen]).map((c) => ({
                value: c,
                label: c,
              }))}
              value={chosen}
              onValueChange={(v) => setCurrency(v ?? "")}
            >
              <SelectTrigger
                className="w-28"
                aria-label={text("Credit limit currency")}
              >
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {(currencies.length ? currencies : [chosen]).map((c) => (
                  <SelectItem key={c} value={c}>
                    {c}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
            <Input
              className="w-36"
              type="number"
              step="any"
              min="0"
              placeholder="0.00"
              aria-label={text("New credit limit")}
              value={amount}
              onChange={(event) => setAmount(event.target.value)}
            />
            <Button
              type="submit"
              variant="outline"
              disabled={!valid || setLimit.isPending}
            >
              {text(setLimit.isPending ? "Saving…" : "Set credit limit")}
            </Button>
            <span className="text-xs text-muted-foreground">
              <AdminMessage id={"0 turns credit off."} />
            </span>
          </form>
        )}
      </CardContent>
    </Card>
  )
}
