import type { Customer } from "@openrails/billing-ui/wire"
import {
  formatScaledAmount,
  totalSpent,
  unitScales,
} from "#orba/lib/format"

// TotalSpent is what a customer paid, one line per currency.
export function TotalSpent({ customer }: { customer: Customer }) {
  const spent = totalSpent(customer)
  if (!spent.length) return <span className="text-muted-foreground">—</span>
  const units = unitScales(customer.credit_balances)
  return (
    <span className="flex flex-col tabular-nums" data-total-spent="">
      {spent.map((s) => (
        <span key={s.currency}>
          {formatScaledAmount(s.amount, s.currency, units)}
        </span>
      ))}
    </span>
  )
}
