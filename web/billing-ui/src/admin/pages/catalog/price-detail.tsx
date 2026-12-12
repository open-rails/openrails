import { useAdminServices } from "#orba/context"
import { HugeiconsIcon } from "@hugeicons/react"
import { ArrowLeft01Icon } from "@hugeicons/core-free-icons"
import * as React from "react"
import { Link, useLocation, useNavigate } from "#orba/router"

import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"

import { Fact } from "#orba/components/fact-card"
import { Badge } from "#orba/components/ui/badge"
import { useConfirm } from "#orba/lib/confirm"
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
import { formatDate, formatSummaryAmount, shortId } from "#orba/lib/format"

import {
  formatSubscriberCount,
  priceAmountLabel,
  priceIntervalLabel,
} from "#orba/pages/catalog/price-format"
import { PriceChangeWizard } from "#orba/pages/catalog/price-wizard"
import { PSPReadinessCard, PriceOwnerCard } from "#orba/pages/catalog/psp-links"
import { CatalogReadOnlyBanner } from "#orba/pages/catalog/read-only-banner"
import { useCatalogWrites } from "#orba/lib/capabilities"

// A price ID can contain its own percent-encoded key bytes. Router params
// decode an inner %2F again; decode the original URL segment exactly once.
function priceIDFromPath(pathname: string): string {
  const segment = pathname.replace(/\/+$/, "").split("/").at(-1) ?? ""
  try {
    return decodeURIComponent(segment)
  } catch {
    return ""
  }
}

// PriceDetailPage (#777): the version chain (from the #774 pointer-movement
// log, with dates) and any pending scheduled migration (progress + cancel)
// for one price key — the wizard's Step 1 entry point ("Change price") also
// lives here alongside the catalog list row.
export function PriceDetailPage() {
  const { adminQueries } = useAdminServices()

  const id = priceIDFromPath(useLocation().pathname)
  const writesAllowed = useCatalogWrites()
  const navigate = useNavigate()
  // verify is opt-in: it reads the price's verification, which reads a
  // provider price's terms at its provider again, a network round trip.
  const [verify, setVerify] = React.useState(false)
  const {
    data: price,
    isPending: loading,
    isFetching,
    refetch: reload,
  } = useQuery(adminQueries.price(id, { verify, errorAction: "Load price" }))
  const { data: product } = useQuery(adminQueries.product(price?.product_id))
  const { data: history } = useQuery(adminQueries.priceHistory(price?.id))
  const { data: migrations } = useQuery(
    adminQueries.priceMigrations(
      price?.fixed ? product?.key : undefined,
      price?.fixed ? price?.key : undefined
    )
  )
  const latestBatch = migrations?.data?.[0]

  if (!id)
    return (
      <p role="alert" className="text-sm text-muted-foreground">
        Invalid price URL.
      </p>
    )

  // Only the FIRST load blanks the page; a verify refetch keeps the rendered
  // price in place so the button can show its own in-flight state.
  if (!price)
    return (
      <p className="text-sm text-muted-foreground">
        {loading ? "Loading…" : "Price not found."}
      </p>
    )

  const isPending =
    !!latestBatch &&
    !latestBatch.canceled_at &&
    latestBatch.scheduled + latestBatch.pushed > 0

  const isRecurring = Boolean(
    price.fixed?.billing_interval_months || price.fixed?.billing_interval_hours
  )
  const intervalText = priceIntervalLabel(price)
  const formattedInterval =
    !isRecurring && intervalText
      ? intervalText.charAt(0).toUpperCase() + intervalText.slice(1)
      : intervalText

  const subs = price.subscribers
  const headingTitle = product?.display_name
    ? `${product.display_name} · ${priceAmountLabel(price)}`
    : `${price.key} · ${priceAmountLabel(price)}`
  const mrrDisplay =
    subs?.mrr !== undefined && price.currency
      ? `${formatSummaryAmount(subs.mrr, price.currency)}/mo`
      : null

  return (
    <div className="flex flex-col gap-4">
      <div className="flex flex-wrap items-start gap-3">
        <Button
          variant="ghost"
          size="icon"
          onClick={() => navigate(-1)}
          aria-label="Back"
        >
          <HugeiconsIcon icon={ArrowLeft01Icon} className="size-4" />
        </Button>
        <div className="min-w-0 flex-1">
          <div className="flex flex-wrap items-center gap-2">
            <h1 className="text-2xl font-semibold tracking-tight">
              {headingTitle}
            </h1>
            {price.archived ? (
              <Badge variant="secondary">Archived</Badge>
            ) : (
              <Badge className="bg-settled-surface text-settled">Offered</Badge>
            )}
          </div>
          <p className="mt-0.5 flex flex-wrap items-center gap-x-2 text-xs text-muted-foreground">
            <code className="font-mono">{price.id}</code>
            {formattedInterval && (
              <>
                <span aria-hidden="true">·</span>
                <span>{formattedInterval}</span>
              </>
            )}
          </p>
        </div>
        <div className="ml-auto">
          {writesAllowed && price.fixed && !price.provider && (
            <PriceChangeWizard
              price={price}
              productName={product?.display_name ?? "…"}
              productKey={product?.key}
            />
          )}
        </div>
      </div>

      {!writesAllowed && <CatalogReadOnlyBanner />}

      <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
        <Fact label="Product">
          <Link className="underline-offset-2 hover:underline" to={`/catalog`}>
            {product?.display_name ?? shortId(price.product_id, 13)}
          </Link>
        </Fact>
        <Fact label="Amount">{priceAmountLabel(price)}</Fact>
        {price.metered ? (
          <Fact label="Meter">
            <Link
              className="underline-offset-2 hover:underline"
              to={`/catalog/metering/${encodeURIComponent(price.metered.meter)}`}
            >
              {price.metered.meter}
            </Link>
          </Fact>
        ) : (
          <Fact label={isRecurring ? "Renews" : "Billing"}>
            {price.currency?.toUpperCase()} · {formattedInterval}
          </Fact>
        )}
        <Fact label="Created">{formatDate(price.created_at)}</Fact>
      </div>

      {subs && (
        <div
          data-testid="price-subscribers-summary"
          className={`grid gap-3 sm:grid-cols-2 ${mrrDisplay ? "lg:grid-cols-3" : ""}`}
        >
          <Fact label="Active subscribers">
            {subs.active > 0 ? (
              <Link
                className="tabular-nums underline-offset-2 hover:underline"
                to={`/subscriptions?product_id=${encodeURIComponent(price.product_id)}&status=active`}
              >
                {formatSubscriberCount(subs.active)}
              </Link>
            ) : (
              <span className="tabular-nums">0</span>
            )}
          </Fact>
          <Fact label="Past-due subscribers">
            {subs.past_due > 0 ? (
              <Link
                className="text-held tabular-nums underline-offset-2 hover:underline"
                to={`/subscriptions?product_id=${encodeURIComponent(price.product_id)}&status=past_due`}
              >
                {formatSubscriberCount(subs.past_due)}
              </Link>
            ) : (
              <span className="tabular-nums">0</span>
            )}
          </Fact>
          {mrrDisplay && (
            <Fact label="MRR">
              <span className="tabular-nums">{mrrDisplay}</span>
            </Fact>
          )}
        </div>
      )}

      {price.fixed && (
        <>
          <PriceOwnerCard
            price={price}
            verifying={verify && isFetching}
            verified={verify}
            onVerify={() => (verify ? void reload() : setVerify(true))}
          />
          <PSPReadinessCard price={price} />
        </>
      )}

      <Card>
        <CardHeader>
          <CardTitle className="text-sm">Price history</CardTitle>
        </CardHeader>
        <CardContent>
          {!history?.data?.length ? (
            <p className="text-sm text-muted-foreground">No history yet.</p>
          ) : (
            <Table>
              <TableHeader>
                <TableRow className="hover:bg-transparent">
                  <TableHead className="text-muted-foreground">
                    Amount
                  </TableHead>
                  <TableHead className="text-muted-foreground">Since</TableHead>
                  <TableHead className="text-muted-foreground">State</TableHead>
                  <TableHead className="text-muted-foreground">Price</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {history.data.map((entry) => (
                  <TableRow key={`${entry.price.id}-${entry.effective_at}`}>
                    <TableCell>{priceAmountLabel(entry.price)}</TableCell>
                    <TableCell>{formatDate(entry.effective_at)}</TableCell>
                    <TableCell>
                      {entry.archived ? (
                        <Badge variant="secondary">Retired</Badge>
                      ) : (
                        <Badge className="bg-settled-surface text-settled">
                          Offered
                        </Badge>
                      )}
                    </TableCell>
                    <TableCell>
                      <Link
                        className="text-xs underline-offset-2 hover:underline"
                        to={`/catalog/prices/${encodeURIComponent(entry.price.id)}`}
                        title={entry.price.id}
                      >
                        {entry.price.id}
                      </Link>
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          )}
        </CardContent>
      </Card>

      {latestBatch && (
        <Card>
          <CardHeader className="flex flex-row items-center justify-between gap-2">
            <CardTitle className="text-sm">
              {isPending
                ? "Moving customers to the new price"
                : "Last move to a new price"}
            </CardTitle>
            {isPending && (
              <CancelMigrationButton migrationId={latestBatch.id} />
            )}
          </CardHeader>
          <CardContent className="flex flex-col gap-2 text-sm">
            <p>
              {latestBatch.applied} of {latestBatch.matched} moved
              {latestBatch.scheduled > 0 &&
                ` · ${latestBatch.scheduled} waiting for their renewal`}
              {latestBatch.pushed > 0 &&
                ` · ${latestBatch.pushed} switching at the provider`}
              {latestBatch.canceled > 0 && ` · ${latestBatch.canceled} stopped`}
              {" · effective "}
              {formatDate(
                latestBatch.notice_ends_at &&
                  latestBatch.notice_ends_at > latestBatch.effective_at
                  ? latestBatch.notice_ends_at
                  : latestBatch.effective_at
              )}
            </p>
            {latestBatch.blocked > 0 && (
              <p className="text-xs text-muted-foreground">
                {latestBatch.blocked} subscription
                {latestBatch.blocked === 1 ? " keeps" : "s keep"} its price: its
                provider cannot be moved from OpenRails.
              </p>
            )}
          </CardContent>
        </Card>
      )}
    </div>
  )
}

function CancelMigrationButton({ migrationId }: { migrationId: string }) {
  const { toast, toastApiError, adminMutations } = useAdminServices()

  const queryClient = useQueryClient()
  const cancelBatch = useMutation(
    adminMutations.cancelPriceMigration(queryClient)
  )
  const confirm = useConfirm()
  return (
    <Button
      variant="destructive"
      size="sm"
      disabled={cancelBatch.isPending}
      onClick={async () => {
        const canceling = await confirm({
          title: "Cancel this migration?",
          description:
            "Subscribers not yet moved stay on their current price. Those already moved stay moved.",
          confirmLabel: "Cancel migration",
          cancelLabel: "Keep migrating",
          tone: "destructive",
        })
        if (!canceling) return
        try {
          const result = await cancelBatch.mutateAsync(migrationId)
          toast.success(
            `Stopped ${result.canceled} pending move${result.canceled === 1 ? "" : "s"}. Already-migrated subscribers stay migrated.`
          )
          const release = result.rail_release_required.length
          if (release > 0)
            toast.warning(
              `${release} Stripe subscription${release === 1 ? " still carries" : "s still carry"} the move as a Stripe subscription schedule: release it in Stripe, or the price changes at period end.`
            )
        } catch (err) {
          toastApiError(err, "Cancel migration")
        }
      }}
    >
      {cancelBatch.isPending ? "Canceling…" : "Cancel migration"}
    </Button>
  )
}
