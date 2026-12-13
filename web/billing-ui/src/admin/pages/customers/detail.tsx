import { HugeiconsIcon } from "@hugeicons/react"
import { ArrowLeft01Icon } from "@hugeicons/core-free-icons"
import { useQuery } from "@tanstack/react-query"

import { DuplicateResolutionsCard } from "#orba/components/duplicate-resolutions-card"
import { MissingRecord } from "#orba/components/missing-record"
import { TotalSpent } from "#orba/components/total-spent"
import { Button } from "#orba/components/ui/button"
import {
  Card,
  CardContent,
  CardHeader,
  CardTitle,
} from "#orba/components/ui/card"
import { useAdminContext, useAdminServices } from "#orba/context"
import { useAdminUpdates, useCatalogSells } from "#orba/lib/capabilities"
import {
  customerLabel,
  formatBalanceAmount,
  formatDate,
  isPositiveDecimal,
  isZeroDecimal,
  unitScales,
} from "#orba/lib/format"
import { STAT_TILES_4 } from "#orba/lib/tile-grids"
import { Link, useNavigate, useParams } from "#orba/router"
import type { CustomerContact } from "#orck/wire"

import {
  CustomerPaymentMethods,
  CustomerPayments,
  CustomerSubscriptions,
} from "./billing-history"
import { CustomerCreditSupportSection } from "./credits"
import { CustomerDiscounts } from "./customer-discounts"
import { CustomerInvoiceProfileSection } from "./invoice-profile"
import {
  CustomerEntitlements,
  CustomerProductAccess,
  GrantProductAccessDialog,
} from "./product-access"
import { SharedCardNote } from "./shared-cards"
import { SpendingLimits } from "./spending-limits"

export { GrantProductAccessDialog } from "./product-access"

export function CustomerDetailPage() {
  const { host } = useAdminContext()
  const { adminQueries } = useAdminServices()

  const canUpdate = useAdminUpdates()
  const sells = useCatalogSells()
  const { customerId = "" } = useParams()
  const navigate = useNavigate()
  const {
    data: customer,
    isPending: loading,
    error,
  } = useQuery(adminQueries.customer(customerId))

  if (loading) return <p className="text-sm text-muted-foreground">Loading…</p>
  if (!customer)
    return (
      <MissingRecord
        title="Customer not found"
        error={error}
        back="/customers"
        backLabel="Customers"
      />
    )
  const firstPaid = customer.payment_summaries
    .flatMap((s) => (s.first_paid_at ? [s.first_paid_at] : []))
    .sort()[0]

  return (
    <div className="flex min-w-0 flex-col gap-4">
      <div className="flex flex-wrap items-center gap-3">
        <Button
          variant="ghost"
          size="icon"
          onClick={() => navigate(-1)}
          aria-label="Back"
        >
          <HugeiconsIcon icon={ArrowLeft01Icon} className="size-4" />
        </Button>
        <div className="min-w-0 flex-1">
          <h1 className="text-2xl font-semibold tracking-tight [overflow-wrap:anywhere]">
            {customerLabel(customer.contact) || "Customer"}
          </h1>
          {customer.contact?.username && customer.contact.email && (
            <p className="text-sm [overflow-wrap:anywhere] text-muted-foreground">
              {customer.contact.email}
            </p>
          )}
          <p className="text-xs [overflow-wrap:anywhere] text-muted-foreground">
            Customer since {formatDate(customer.created_at)}
            {" · "}
            <span className="font-mono">{customer.id}</span>
          </p>
        </div>
        {canUpdate && (
          <div className="flex gap-2 @max-[36rem]/page:w-full">
            <GrantProductAccessDialog customerId={customerId} />
          </div>
        )}
      </div>

      <SharedCardNote customerId={customer.id} />
      <CustomerContactCard contact={customer.contact} />
      {host.userHref && (
        <a className="underline" href={host.userHref(customer.id)}>
          View user account
        </a>
      )}
      {host.customerPanels?.(customer)}

      <div className={STAT_TILES_4}>
        <Card data-tile="total-spent">
          <CardHeader className="pb-1">
            <CardTitle className="text-xs font-normal text-muted-foreground uppercase">
              Total spent
            </CardTitle>
          </CardHeader>
          <CardContent>
            <p className="text-lg font-semibold">
              <TotalSpent customer={customer} />
            </p>
            {firstPaid && (
              <p className="text-xs text-muted-foreground">
                First paid {formatDate(firstPaid)}
              </p>
            )}
          </CardContent>
        </Card>
        {/* A wallet shows when it holds or owes anything, or the merchant
            sells credit. */}
        {customer.credit_balances
          .filter(
            (b) =>
              sells?.credit ||
              [
                b.balance,
                b.pending_amount,
                b.receivable?.amount_due ?? "0",
              ].some((a) => !isZeroDecimal(a))
          )
          .map((b) => (
            <Card key={b.currency}>
              <CardHeader className="pb-1">
                <CardTitle className="text-xs font-normal text-muted-foreground uppercase">
                  {b.currency} balance
                </CardTitle>
              </CardHeader>
              <CardContent>
                <p className="text-lg font-semibold">
                  {formatBalanceAmount(b.balance, b)}
                </p>
                <p className="text-xs text-muted-foreground">
                  pending {formatBalanceAmount(b.pending_amount, b)} · owed{" "}
                  {formatBalanceAmount(b.receivable?.amount_due ?? "0", b)}
                </p>
              </CardContent>
            </Card>
          ))}
      </div>

      <SpendingLimits customer={customer} />
      <DuplicateResolutionsCard customerId={customer.id} hideWhenEmpty />

      {customer.credit_balances.some((b) =>
        isPositiveDecimal(b.receivable?.amount_due ?? "0")
      ) && (
        <p className="text-sm">
          <Link
            className="underline-offset-2 hover:underline"
            to={`/invoices?customer_id=${customer.id}&origin=usage&overdue=true`}
          >
            Overdue usage invoices
          </Link>
        </p>
      )}

      {/* Credits serve credit and usage products, the invoice profile usage
          billing: a merchant selling neither sees neither. */}
      {sells?.credit && (
        <CustomerCreditSupportSection
          customerId={customerId}
          currencies={customer.credit_balances.map(
            (balance) => balance.currency
          )}
          units={unitScales(customer.credit_balances)}
        />
      )}
      {sells?.usage && (
        <CustomerInvoiceProfileSection customerId={customerId} />
      )}

      <div className="grid gap-4 @min-[56rem]/page:grid-cols-3 @min-[56rem]/page:items-start">
        <div className="grid gap-4 @min-[56rem]/page:col-span-2">
          <CustomerSubscriptions customerId={customerId} />
          <CustomerPayments customerId={customerId} />
          <CustomerPaymentMethods customerId={customerId} />
        </div>
        <div className="grid gap-4">
          <CustomerDiscounts customerId={customerId} />
          <CustomerEntitlements customerId={customerId} />
          <CustomerProductAccess customerId={customerId} />
        </div>
      </div>
    </div>
  )
}

// CustomerContactCard is who the customer is, from the merchant's directory:
// read live, or the copy OpenRails keeps.
function CustomerContactCard({ contact }: { contact: CustomerContact | null }) {
  return (
    <Card>
      <CardHeader className="pb-1">
        <CardTitle className="text-sm">Contact</CardTitle>
      </CardHeader>
      <CardContent className="text-sm">
        {!contact ? (
          <p className="text-muted-foreground">
            Your directory holds no contact for this customer.
          </p>
        ) : (
          <dl className="grid grid-cols-[auto_1fr] gap-x-4 gap-y-1">
            <dt className="text-muted-foreground">Email</dt>
            <dd className="truncate">{contact.email ?? "—"}</dd>
            <dt className="text-muted-foreground">Name</dt>
            <dd className="truncate">{contact.name ?? "—"}</dd>
            <dt className="text-muted-foreground">Username</dt>
            <dd className="truncate">{contact.username ?? "—"}</dd>
            <dt className="text-muted-foreground">Last updated</dt>
            <dd className="tabular-nums">
              {contact.synced_at
                ? formatDate(contact.synced_at)
                : "Current, read from your directory"}
            </dd>
          </dl>
        )}
      </CardContent>
    </Card>
  )
}
