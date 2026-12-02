import { AdminMessage, useAdminUI } from "#orck/admin/ui-context"
import { useAdminServices } from "#orck/admin/context"
import { HugeiconsIcon } from "@hugeicons/react"
import { ArrowLeft01Icon } from "@hugeicons/core-free-icons"
import * as React from "react"
import { Link, useLocation, useNavigate } from "#orck/admin/router"

import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"

import { Fact } from "#orck/admin/components/fact-card"
import { Badge } from "#orck/admin/components/ui/badge"
import { useConfirm } from "#orck/admin/lib/confirm"
import { Button } from "#orck/admin/components/ui/button"
import {
  Card,
  CardContent,
  CardHeader,
  CardTitle,
} from "#orck/admin/components/ui/card"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "#orck/admin/components/ui/table"
import { formatDate, shortId } from "#orck/admin/lib/format"

import {
  priceAmountLabel,
  priceIntervalLabel,
} from "#orck/admin/pages/catalog/price-format"
import { PriceChangeWizard } from "#orck/admin/pages/catalog/price-wizard"
import {
  PSPReadinessCard,
  PriceOwnerCard,
} from "#orck/admin/pages/catalog/psp-links"
import { useCatalogWrites } from "#orck/admin/lib/capabilities"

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
  const { text: adminText } = useAdminUI()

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
        <div>
          <h2 className="flex items-center gap-2 text-sm">
            {price.id}
            {price.archived && (
              <Badge variant="secondary">
                <AdminMessage id={"archived"} />
              </Badge>
            )}
          </h2>
          <p className="text-xs text-muted-foreground">
            {product?.display_name}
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

      <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
        <Fact label={adminText("Product")}>
          <Link className="underline-offset-2 hover:underline" to={`/catalog`}>
            {product?.display_name ?? shortId(price.product_id, 13)}
          </Link>
        </Fact>
        <Fact label={adminText("Amount")}>{priceAmountLabel(price)}</Fact>
        {price.metered ? (
          <Fact label={adminText("Meter")}>
            <Link
              className="underline-offset-2 hover:underline"
              to={`/catalog/metering/${encodeURIComponent(price.metered.meter)}`}
            >
              {price.metered.meter}
            </Link>
          </Fact>
        ) : (
          <Fact label={adminText("Renews")}>
            {price.currency?.toUpperCase()} · {priceIntervalLabel(price)}
          </Fact>
        )}
        <Fact label={adminText("Created")}>{formatDate(price.created_at)}</Fact>
      </div>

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
          <CardTitle className="text-sm">
            <AdminMessage id={"Price history"} />
          </CardTitle>
        </CardHeader>
        <CardContent>
          {!history?.data?.length ? (
            <p className="text-sm text-muted-foreground">
              <AdminMessage id={"No history yet."} />
            </p>
          ) : (
            <Table>
              <TableHeader>
                <TableRow className="hover:bg-transparent">
                  <TableHead className="text-muted-foreground">
                    <AdminMessage id={"Amount"} />
                  </TableHead>
                  <TableHead className="text-muted-foreground">
                    <AdminMessage id={"Since"} />
                  </TableHead>
                  <TableHead className="text-muted-foreground">
                    <AdminMessage id={"State"} />
                  </TableHead>
                  <TableHead className="text-muted-foreground">
                    <AdminMessage id={"Price"} />
                  </TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {history.data.map((entry) => (
                  <TableRow key={`${entry.price.id}-${entry.effective_at}`}>
                    <TableCell>{priceAmountLabel(entry.price)}</TableCell>
                    <TableCell>{formatDate(entry.effective_at)}</TableCell>
                    <TableCell>
                      {entry.archived ? (
                        <Badge variant="secondary">
                          <AdminMessage id={"retired"} />
                        </Badge>
                      ) : (
                        <Badge className="bg-settled-surface text-settled">
                          <AdminMessage id={"offered"} />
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
              {latestBatch.applied}
              <AdminMessage id={" of"} /> {latestBatch.matched}{" "}
              <AdminMessage id={"moved"} />
              {latestBatch.scheduled > 0 &&
                ` · ${latestBatch.scheduled} waiting for their renewal`}
              {latestBatch.pushed > 0 &&
                ` · ${latestBatch.pushed} switching at the provider`}
              {latestBatch.canceled > 0 &&
                ` · ${latestBatch.canceled} stopped`}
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
                {latestBatch.blocked}
                <AdminMessage id={" subscription"} />
                {latestBatch.blocked === 1 ? " keeps" : "s keep"}
                <AdminMessage
                  id={
                    " its price: its provider cannot be moved from OpenRails."
                  }
                />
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
