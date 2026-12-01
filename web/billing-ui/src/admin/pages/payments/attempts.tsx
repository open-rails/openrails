import { AdminMessage, useAdminUI } from "#orck/admin/ui-context"
import { FACT_TILES } from "#orck/admin/lib/tile-grids"
import { useAdminServices } from "#orck/admin/context"
// A charge that did not succeed: no payment holds it, so its page is its
// attempt's, the PSP's answer in full.
import { HugeiconsIcon } from "@hugeicons/react"
import { ArrowLeft01Icon } from "@hugeicons/core-free-icons"
import { Link, useNavigate, useParams } from "#orck/admin/router"
import { useQuery } from "@tanstack/react-query"

import { CustomerName } from "#orck/admin/components/customer-name"
import { Fact } from "#orck/admin/components/fact-card"
import { MissingRecord } from "#orck/admin/components/missing-record"
import { statusLabel } from "#orck/admin/components/status-badge"
import { Badge } from "#orck/admin/components/ui/badge"
import { Button } from "#orck/admin/components/ui/button"
import {
  Card,
  CardContent,
  CardHeader,
  CardTitle,
} from "#orck/admin/components/ui/card"
import {
  formatCard,
  formatDate,
  formatMoneyCode,
  railLabel,
} from "#orck/admin/lib/format"

import { kindLabel } from "./kinds"

const link = "text-xs underline-offset-2 hover:underline"

export function AttemptDetailPage() {
  const { text: adminText } = useAdminUI()
  const { adminQueries } = useAdminServices()
  const navigate = useNavigate()
  const { id = "" } = useParams()
  const { data: a, isPending, error } = useQuery(adminQueries.attempt(id))
  if (isPending)
    return (
      <p className="text-sm text-muted-foreground">
        <AdminMessage id={"Loading…"} />
      </p>
    )
  if (!a)
    return (
      <MissingRecord
        title="Payment not found"
        error={error}
        back="/payments"
        backLabel="Payments"
      />
    )
  const failed = a.outcome !== "approved"
  const answer = [
    ["Response", [a.response_code, a.response_text].filter(Boolean).join(" ")],
    ["Issuer", [a.issuer_code, a.issuer_text].filter(Boolean).join(" ")],
    ["AVS", a.avs_result],
    ["CVV", a.cvv_result],
    ["Advice", [a.advice_code, a.network_advice_code].filter(Boolean).join(" ")],
    ["BIN", a.card_bin],
    ["Transaction", a.transaction_id],
  ] as const
  return (
    <div className="flex flex-col gap-4">
      <div className="flex items-center gap-3">
        <Button
          variant="ghost"
          size="icon"
          onClick={() => navigate(-1)}
          aria-label={adminText("Back")}
        >
          <HugeiconsIcon icon={ArrowLeft01Icon} className="size-4" />
        </Button>
        <div className="min-w-0">
          <h1 className="flex flex-wrap items-center gap-2 text-2xl font-semibold tracking-tight">
            {formatMoneyCode(a.amount, a.currency)}
            <Badge
              variant="secondary"
              className={
                failed
                  ? "bg-failed-surface text-failed"
                  : "bg-settled-surface text-settled"
              }
            >
              {adminText(
                a.outcome === "refused"
                  ? "Blocked"
                  : failed
                    ? "Failed"
                    : "Succeeded"
              )}
            </Badge>
          </h1>
          <p className="text-xs text-muted-foreground">
            {adminText(kindLabel(a.kind))} · {railLabel(a.rail)} ·{" "}
            {formatDate(a.attempted_at)}
          </p>
        </div>
      </div>
      <div className={FACT_TILES}>
        <Fact label={adminText("Why")}>
          {failed
            ? [a.reason, a.decline_cause && `${a.decline_cause} decline`]
                .filter(Boolean)
                .map((v) => adminText(statusLabel(v as string)))
                .join(" · ") || "—"
            : "—"}
        </Fact>
        <Fact label={adminText("Customer")}>
          <Link className={link} to={`/customers/${a.customer_id}`}>
            <CustomerName contact={a.customer_contact} />
          </Link>
        </Fact>
        <Fact label={adminText("Card")}>
          {formatCard(a.card)}
          <span className="block text-xs text-muted-foreground">
            {adminText(a.card_entry === "new" ? "Entered now" : "Saved card")}
          </span>
        </Fact>
        <Fact label={adminText("Subscription")}>
          {a.subscription_id ? (
            <Link className={link} to={`/subscriptions/${a.subscription_id}`}>
              {adminText("Open its subscription")}
            </Link>
          ) : (
            "—"
          )}
        </Fact>
        <Fact label={adminText("Payment")}>
          {a.payment_id ? (
            <Link className={link} to={`/payments/${a.payment_id}`}>
              {adminText("Open its payment")}
            </Link>
          ) : (
            "—"
          )}
        </Fact>
        <Fact label={adminText("Invoice")}>
          {a.invoice_id ? (
            <Link className={link} to={`/invoices/${a.invoice_id}`}>
              {adminText("Open its invoice")}
            </Link>
          ) : (
            "—"
          )}
        </Fact>
      </div>
      <Card>
        <CardHeader>
          <CardTitle className="text-sm">
            <AdminMessage id={"The provider's answer"} />
          </CardTitle>
        </CardHeader>
        <CardContent>
          <dl className="grid gap-x-6 gap-y-2 text-sm @min-[32rem]/page:grid-cols-2">
            {answer.map(([label, value]) => (
              <div key={label} className="flex gap-2">
                <dt className="w-28 shrink-0 text-muted-foreground">
                  {adminText(label)}
                </dt>
                <dd className="font-mono text-xs break-all">{value || "—"}</dd>
              </div>
            ))}
          </dl>
        </CardContent>
      </Card>
    </div>
  )
}
