import { AdminMessage, useAdminUI } from "#orba/ui-context"
import { useAdminServices } from "#orba/context"
import { useQuery } from "@tanstack/react-query"
import { Link } from "#orba/router"

import { CursorPager } from "#orba/components/cursor-pager"
import { CustomerName } from "#orba/components/customer-name"
import { Button } from "#orba/components/ui/button"
import {
  Card,
  CardContent,
  CardHeader,
  CardTitle,
} from "#orba/components/ui/card"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "#orba/components/ui/table"
import { useUrlCursor } from "#orba/lib/cursor-pages"
import { errorText } from "#orba/lib/error-text"
import {
  formatCard,
  formatCardExpiry,
  formatDay,
  formatNativeAmount,
} from "#orba/lib/format"
import type {
  SharedCard,
  SharedCardSubscription,
} from "@openrails/billing-ui/wire"

// SharedCardsPage lists the cards two or more customers hold, each with a
// live subscription: separate accounts that may be one person's.
export function SharedCardsPage() {
  const { adminQueries } = useAdminServices()
  const pages = useUrlCursor(25)
  const query = useQuery(
    adminQueries.sharedCards({}, pages.size, pages.cursor)
  )
  const groups = query.data?.data ?? []
  return (
    <div className="flex flex-col gap-4">
      <div className="grid gap-1">
        <h1 className="text-2xl font-semibold tracking-tight">
          <AdminMessage id={"Shared cards"} />
        </h1>
        <p className="text-sm text-muted-foreground">
          <AdminMessage
            id={
              "Cards that two or more customers with a live subscription hold. Separate accounts are allowed; one may also be a person paying twice without knowing it."
            }
          />
        </p>
      </div>
      {query.isPending ? (
        <p className="text-sm text-muted-foreground">
          <AdminMessage id={"Loading…"} />
        </p>
      ) : query.error ? (
        <div
          role="alert"
          className="flex flex-wrap items-center gap-3 text-sm text-destructive"
        >
          <span>{errorText(query.error).text}</span>
          <Button
            type="button"
            variant="outline"
            size="sm"
            disabled={query.isFetching}
            onClick={() => void query.refetch()}
          >
            <AdminMessage id={"Retry"} />
          </Button>
        </div>
      ) : !groups.length ? (
        <p className="text-sm text-muted-foreground">
          <AdminMessage id={"No card is shared by two subscribed customers."} />
        </p>
      ) : (
        groups.map((group, i) => (
          <SharedCardGroup key={`${pages.cursor}:${i}`} group={group} />
        ))
      )}
      {!query.error && (
        <CursorPager
          pages={pages}
          rows={groups.length}
          nextCursor={query.data?.next_cursor}
          busy={query.isFetching}
        />
      )}
    </div>
  )
}

function SharedCardGroup({ group }: { group: SharedCard }) {
  const { text } = useAdminUI()
  const more = group.customer_count - group.customers.length
  return (
    <Card data-shared-card={group.card.last4 ?? ""}>
      <CardHeader>
        <CardTitle className="flex flex-wrap items-baseline gap-x-2 text-sm">
          <span>{formatCard(group.card)}</span>
          <span className="font-normal text-muted-foreground">
            <AdminMessage id={"expires "} />
            {formatCardExpiry(group.card)}
            {" · "}
            {text(
              group.match === "fingerprint"
                ? "same card fingerprint"
                : "same brand, last four and expiry"
            )}
          </span>
        </CardTitle>
      </CardHeader>
      <CardContent className="overflow-x-auto">
        <Table>
          <TableHeader>
            <TableRow className="hover:bg-transparent">
              <TableHead className="text-muted-foreground">
                <AdminMessage id={"Customer"} />
              </TableHead>
              <TableHead className="text-muted-foreground">
                <AdminMessage id={"Live subscriptions"} />
              </TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {group.customers.map((customer) => (
              <TableRow key={customer.id} data-customer={customer.id}>
                <TableCell className="align-top">
                  <Link
                    className="underline-offset-2 hover:underline"
                    to={`/customers/${customer.id}`}
                  >
                    <CustomerName contact={customer.contact} detail />
                  </Link>
                </TableCell>
                <TableCell className="whitespace-normal">
                  <ul className="grid gap-1 text-xs">
                    {customer.subscriptions.map((s) => (
                      <li key={s.id}>
                        <SharedCardSubscriptionLine sub={s} />
                      </li>
                    ))}
                  </ul>
                </TableCell>
              </TableRow>
            ))}
          </TableBody>
        </Table>
        {more > 0 && (
          <p className="mt-2 text-xs text-muted-foreground">
            {text("and")} {more} {text("more customers")}
          </p>
        )}
      </CardContent>
    </Card>
  )
}

function SharedCardSubscriptionLine({ sub }: { sub: SharedCardSubscription }) {
  return (
    <Link
      className="underline-offset-2 hover:underline"
      to={`/subscriptions/${sub.id}`}
    >
      {sub.product_name}
      {" · "}
      {sub.amount && sub.currency
        ? formatNativeAmount(sub.amount, sub.currency)
        : "—"}
      {" · "}
      <AdminMessage id={"since "} />
      {formatDay(sub.started_at)}
    </Link>
  )
}

// SharedCardNote tells a customer's page that its card is also on another
// subscribed account, linking to each.
export function SharedCardNote({ customerId }: { customerId: string }) {
  const { text } = useAdminUI()
  const { adminQueries } = useAdminServices()
  const { data } = useQuery(
    adminQueries.sharedCards({ customer_id: customerId }, 25, "")
  )
  const groups = (data?.data ?? []).filter((group) =>
    group.customers.some((c) => c.id !== customerId)
  )
  if (!groups.length) return null
  return (
    <div
      role="note"
      className="border-held/40 bg-held-surface grid gap-1 rounded-md border p-3 text-sm"
      data-testid="shared-card-note"
    >
      {groups.map((group, i) => (
        <p key={i}>
          {text("This customer's card")} {formatCard(group.card)}{" "}
          {text("is also on another account:")}{" "}
          {group.customers
            .filter((c) => c.id !== customerId)
            .map((c, j) => (
              <span key={c.id}>
                {j > 0 && ", "}
                <Link
                  className="font-medium underline underline-offset-2"
                  to={`/customers/${c.id}`}
                >
                  <CustomerName contact={c.contact} />
                </Link>
              </span>
            ))}
          {group.customer_count > group.customers.length && (
            <span className="text-muted-foreground"> {text("and others")}</span>
          )}
          {". "}
          <Link
            className="underline underline-offset-2"
            to="/customers/shared-cards"
          >
            <AdminMessage id={"Shared cards"} />
          </Link>
        </p>
      ))}
    </div>
  )
}
