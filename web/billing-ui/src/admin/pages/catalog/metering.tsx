import { useAdminServices } from "#orba/context"
import { HugeiconsIcon } from "@hugeicons/react"
import {
  Activity01Icon,
  ArrowLeft01Icon,
  ArrowRight01Icon,
  Delete02Icon,
  InformationCircleIcon,
  Search01Icon,
} from "@hugeicons/core-free-icons"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import * as React from "react"
import { Link, useNavigate, useParams } from "#orba/router"

import { CursorPager } from "#orba/components/cursor-pager"
import { useConfirm } from "#orba/lib/confirm"
import { useCursorPages } from "#orba/lib/cursor-pages"
import { LinkedTableRow } from "#orba/components/linked-table-row"
import { Badge } from "#orba/components/ui/badge"
import { Button } from "#orba/components/ui/button"
import { Input } from "#orba/components/ui/input"
import { Skeleton } from "#orba/components/ui/skeleton"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "#orba/components/ui/table"
import { ApiError } from "#orba/lib/api/client"
import type { Meter, Price, Product } from "#orck/wire"
import { formatDate } from "#orba/lib/format"

import { useCatalogWrites } from "#orba/lib/capabilities"

import { MeterFormDialog } from "./meter-form"
import {
  meterCollectionState,
  meterDefinitionLocked,
  summarizeMeteredPrice,
} from "./metering-model"
import { MeteredPriceEditor } from "./metered-price-editor"
import { CatalogAllowances } from "./allowances"
import { CatalogReadOnlyBanner } from "./read-only-banner"

const PAGE_SIZE = 200

// meterProductName resolves the human-readable product display name for a
// meter's default (or first plan) metered price, avoiding raw price IDs in
// the Product column.
export function meterProductName(
  meter: Pick<Meter, "price_id" | "plan_price_ids">,
  priceById: Map<string, Pick<Price, "id" | "product_id">>,
  productById: Map<string, Pick<Product, "id" | "key" | "display_name">>,
  productByKey: Map<string, Pick<Product, "id" | "key" | "display_name">>
): string {
  const priceId = meter.price_id ?? meter.plan_price_ids[0]
  if (!priceId) return "—"
  const price = priceById.get(priceId)
  if (price) {
    const product = productById.get(price.product_id)
    if (product?.display_name) return product.display_name
  }
  const sep = priceId.indexOf(":")
  if (sep > 0) {
    const key = priceId.slice(0, sep)
    const product = productByKey.get(key)
    if (product?.display_name) return product.display_name
  }
  return "—"
}

export function CatalogMeteringPage() {
  const { adminQueries } = useAdminServices()

  const [search, setSearch] = React.useState("")
  const pages = useCursorPages("", PAGE_SIZE)
  const { data, isPending, error, refetch } = useQuery(
    adminQueries.usageMeters(pages.size, pages.cursor)
  )
  const { data: productsData } = useQuery(adminQueries.allProducts())
  const { data: pricesData } = useQuery(adminQueries.allPrices())
  const writesAllowed = useCatalogWrites()
  const meters = data?.data ?? []
  const priceById = React.useMemo(
    () => new Map((pricesData?.data ?? []).map((p) => [p.id, p])),
    [pricesData?.data]
  )
  const productById = React.useMemo(
    () => new Map((productsData?.data ?? []).map((p) => [p.id, p])),
    [productsData?.data]
  )
  const productByKey = React.useMemo(
    () => new Map((productsData?.data ?? []).map((p) => [p.key, p])),
    [productsData?.data]
  )
  const normalizedSearch = search.trim().toLowerCase()
  const filtered = normalizedSearch
    ? meters.filter((meter) =>
        [
          meter.key,
          meter.event_type,
          meter.aggregation,
          meter.unit,
          meter.price_id,
          meterProductName(meter, priceById, productById, productByKey),
        ].some((value) => value?.toLowerCase().includes(normalizedSearch))
      )
    : meters
  const state = meterCollectionState({
    pending: isPending,
    error: error instanceof ApiError ? error : error ? { status: 500 } : null,
    count: meters.length,
  })

  return (
    <div className="flex min-w-0 flex-col gap-5">
      <div className="flex flex-wrap items-start justify-between gap-4">
        <div className="max-w-2xl">
          <h1 className="text-2xl font-semibold tracking-tight text-balance">
            Metering
          </h1>
          <p className="mt-1 text-sm text-pretty text-muted-foreground">
            Define usage streams and the metered prices charged when usage is
            recorded. Applications report the events separately.
          </p>
        </div>
        {writesAllowed && state !== "permission" && (
          <MeterFormDialog writesAllowed />
        )}
      </div>

      {data && !writesAllowed && <CatalogReadOnlyBanner />}

      {state === "loading" ? (
        <MeteringSkeleton />
      ) : state === "permission" ? (
        <PageMessage
          title="Metering access is restricted"
          description="Your role does not have permission to read the merchant catalog."
        />
      ) : state === "error" ? (
        <PageMessage
          title="Metering could not be loaded"
          description="Try again. If the problem continues, check the OpenRails API logs."
          action={
            <Button variant="outline" size="sm" onClick={() => void refetch()}>
              Try again
            </Button>
          }
        />
      ) : state === "empty" ? (
        <PageMessage
          title="No usage meters yet"
          description="Create a meter to describe the events your application will report and bill."
          action={writesAllowed ? <MeterFormDialog writesAllowed /> : undefined}
        />
      ) : (
        <>
          <div className="relative w-full sm:max-w-xs">
            <HugeiconsIcon
              icon={Search01Icon}
              className="absolute top-1/2 left-2.5 size-4 -translate-y-1/2 text-muted-foreground"
            />
            <Input
              value={search}
              onChange={(event) => setSearch(event.target.value)}
              className="pl-8"
              placeholder="Filter this page…"
              aria-label="Filter meters on this page"
            />
          </div>
          <div className="max-w-full overflow-x-auto">
            <Table>
              <TableHeader>
                <TableRow className="hover:bg-transparent">
                  <TableHead className="text-muted-foreground">Meter</TableHead>
                  <TableHead className="text-muted-foreground">Event</TableHead>
                  <TableHead className="text-muted-foreground">
                    Aggregation
                  </TableHead>
                  <TableHead className="text-muted-foreground">
                    Default price
                  </TableHead>
                  <TableHead className="text-muted-foreground">
                    Product
                  </TableHead>
                  <TableHead className="text-muted-foreground">
                    Activity
                  </TableHead>
                  <TableHead className="text-muted-foreground">
                    Last event
                  </TableHead>
                  <TableHead>
                    <span className="sr-only">Open</span>
                  </TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {filtered.map((meter) => (
                  <MeterRow
                    key={meter.key}
                    meter={meter}
                    productName={meterProductName(
                      meter,
                      priceById,
                      productById,
                      productByKey
                    )}
                  />
                ))}
                {filtered.length === 0 && (
                  <TableRow>
                    <TableCell
                      colSpan={9}
                      className="h-24 text-center text-muted-foreground"
                    >
                      No meters on this page match “{search}”.
                    </TableCell>
                  </TableRow>
                )}
              </TableBody>
            </Table>
          </div>
          <CursorPager
            pages={pages}
            rows={data?.data?.length ?? 0}
            nextCursor={data?.next_cursor}
            busy={isPending}
            sizes={[100, 200, 500]}
          />
        </>
      )}
      {state !== "permission" && (
        <CatalogAllowances writesAllowed={writesAllowed} />
      )}
    </div>
  )
}

function MeterRow({
  meter,
  productName,
}: {
  meter: Meter
  productName: string
}) {
  return (
    <LinkedTableRow to={`/catalog/metering/${encodeURIComponent(meter.key)}`}>
      <TableCell>
        <Link
          className="font-medium underline-offset-3 hover:underline"
          to={`/catalog/metering/${encodeURIComponent(meter.key)}`}
        >
          {meter.key}
        </Link>
        {meter.unit && (
          <p className="text-xs text-muted-foreground">{meter.unit}</p>
        )}
      </TableCell>
      <TableCell>{meter.event_type}</TableCell>
      <TableCell>
        <Badge variant="secondary">{meter.aggregation}</Badge>
      </TableCell>
      <TableCell className="font-medium tabular-nums">
        {meter.price_id || meter.plan_price_ids.length > 0
          ? "Metered"
          : "Not priced"}
      </TableCell>
      <TableCell>{productName}</TableCell>
      <TableCell>
        <span className="inline-flex items-center gap-1.5 text-sm">
          <span
            className={`size-1.5 rounded-full ${meter.has_activity ? "bg-settled" : "bg-muted-foreground/50"}`}
          />
          {meter.has_activity ? "Active" : "No events"}
        </span>
      </TableCell>
      <TableCell className="text-muted-foreground tabular-nums">
        {formatDate(meter.last_event_at)}
      </TableCell>
      <TableCell className="text-right">
        <HugeiconsIcon
          icon={ArrowRight01Icon}
          className="ml-auto size-4 text-muted-foreground"
        />
      </TableCell>
    </LinkedTableRow>
  )
}

export function MeterDetailPage() {
  const { adminQueries } = useAdminServices()

  const { key = "" } = useParams()
  const meterKey = key
  const navigate = useNavigate()
  const meterQuery = useQuery(adminQueries.usageMeter(meterKey))
  const priceQuery = useQuery(
    adminQueries.price(meterQuery.data?.price_id ?? "")
  )
  const writesAllowed = useCatalogWrites()
  const productsQuery = useQuery(
    adminQueries.allProducts({ errorAction: "Load products for metering" })
  )

  if (meterQuery.isPending) return <MeterDetailSkeleton />
  if (meterQuery.error) {
    const notFound =
      meterQuery.error instanceof ApiError && meterQuery.error.status === 404
    const forbidden =
      meterQuery.error instanceof ApiError && meterQuery.error.status === 403
    return (
      <PageMessage
        title={
          forbidden
            ? "Metering access is restricted"
            : notFound
              ? "Meter not found"
              : "Meter could not be loaded"
        }
        description={
          forbidden
            ? "Your role does not have permission to read this meter."
            : notFound
              ? "This meter does not exist in the active merchant catalog."
              : "Try loading the meter again."
        }
        action={
          forbidden ? undefined : (
            <Button
              variant="outline"
              size="sm"
              onClick={() =>
                notFound
                  ? navigate("/catalog/metering")
                  : void meterQuery.refetch()
              }
            >
              {notFound ? "Back to metering" : "Try again"}
            </Button>
          )
        }
      />
    )
  }
  const meter = meterQuery.data
  if (!meter) return null
  const definitionLock = meterDefinitionLocked(meter, writesAllowed)
  const price =
    priceQuery.data?.id === meter.price_id ? priceQuery.data : undefined

  return (
    <div className="flex min-w-0 flex-col gap-8">
      <header className="flex flex-wrap items-start gap-3">
        <Button
          variant="ghost"
          size="icon"
          onClick={() => navigate("/catalog/metering")}
          aria-label="Back to metering"
        >
          <HugeiconsIcon icon={ArrowLeft01Icon} className="size-4" />
        </Button>
        <div className="min-w-0 flex-1">
          <div className="flex flex-wrap items-center gap-2">
            <h1 className="truncate text-xl font-semibold tracking-tight">
              {meter.key}
            </h1>
            {!writesAllowed && <Badge variant="secondary">Read-only</Badge>}
          </div>
          <p className="mt-1 text-sm text-muted-foreground">
            {meter.event_type} · {meter.aggregation}
            {meter.unit ? ` · ${meter.unit}` : ""}
          </p>
        </div>
        <div className="flex flex-wrap gap-2">
          <MeterFormDialog meter={meter} writesAllowed={writesAllowed} />
          <MeteredPriceEditor
            meter={meter}
            price={price}
            writesAllowed={writesAllowed && (!meter.price_id || Boolean(price))}
            products={productsQuery.data?.data ?? []}
            productsPending={productsQuery.isPending}
            productsError={Boolean(productsQuery.error)}
            productsForbidden={
              productsQuery.error instanceof ApiError &&
              productsQuery.error.status === 403
            }
          />
        </div>
      </header>

      {!writesAllowed && <CatalogReadOnlyBanner />}

      <section className="grid gap-4">
        <div>
          <h2 className="text-base font-semibold">Event contract</h2>
          <p className="mt-1 max-w-3xl text-sm text-pretty text-muted-foreground">
            Creating this meter does not send events. Your application reports
            idempotent usage events to{" "}
            <code className="text-foreground">POST /v1/usage/events</code> (or
            via gate <code className="text-foreground">/v1/usage/sync</code>):
          </p>
        </div>
        <pre
          data-testid="meter-event-example"
          className="overflow-x-auto rounded-md border bg-muted/30 p-3 font-mono text-xs leading-relaxed"
        >
          {JSON.stringify(
            {
              events: [
                {
                  id: "evt_01J...",
                  source: "app",
                  customer_id: "cus_...",
                  event_type: meter.event_type,
                  properties: {
                    ...(meter.aggregation === "sum" && meter.value_property
                      ? { [meter.value_property]: 1 }
                      : {}),
                    ...Object.fromEntries(
                      Object.values(meter.dimensions ?? {}).map((prop) => [
                        prop,
                        "value",
                      ])
                    ),
                  },
                },
              ],
            },
            null,
            2
          )}
        </pre>
        <dl className="grid gap-x-8 gap-y-4 border-y py-4 sm:grid-cols-2 lg:grid-cols-4">
          <ContractFact label="Event type" value={meter.event_type} />
          <ContractFact
            label="Aggregation"
            value={
              meter.aggregation === "sum"
                ? `Sum ${meter.value_property}`
                : "Count each event"
            }
          />
          <ContractFact label="Meter key" value={meter.key} />
          <ContractFact
            label="Billing support"
            value={meter.billing_supported ? "Supported" : "Read only"}
          />
          {Object.entries(meter.dimensions ?? {}).map(([name, property]) => (
            <ContractFact
              key={name}
              label={`Dimension: ${name}`}
              value={property}
            />
          ))}
        </dl>
        {definitionLock && writesAllowed && (
          <p className="flex items-center gap-2 text-xs text-muted-foreground">
            <HugeiconsIcon icon={Activity01Icon} className="size-4" />
            {definitionLock}
          </p>
        )}
      </section>

      <DefaultRateSection
        meter={meter}
        price={price}
        products={productsQuery.data?.data ?? []}
        writesAllowed={writesAllowed}
      />
    </div>
  )
}

function DefaultRateSection({
  meter,
  price,
  products,
  writesAllowed,
}: {
  meter: Meter
  price?: Price
  products: Product[]
  writesAllowed: boolean
}) {
  const { toast, toastApiError, adminMutations } = useAdminServices()

  const confirm = useConfirm()
  const queryClient = useQueryClient()
  const remove = useMutation(adminMutations.setPriceActive(queryClient))
  const card = price?.metered
  const handleDelete = async () => {
    const removing = await confirm({
      title: "Remove the metered price?",
      description:
        "New usage for this meter will stop being rated after removal. Billed usage invoices and accrued amounts remain unchanged.",
      confirmLabel: "Remove default",
      cancelLabel: "Keep rate",
      tone: "destructive",
    })
    if (!removing || !price) return
    try {
      await remove.mutateAsync({
        id: price.id,
        active: false,
        revision: price.revision,
      })
      toast.success("Metered price removed")
    } catch (error) {
      toastApiError(error, "Remove metered price")
    }
  }
  return (
    <section className="grid gap-4 border-t pt-7">
      <div className="flex flex-wrap items-start justify-between gap-4">
        <div>
          <h2 className="text-base font-semibold">Metered price</h2>
          {card && (
            <p className="mt-1 text-sm text-muted-foreground">
              Used for every customer.
            </p>
          )}
        </div>
        {card && writesAllowed && (
          <Button
            variant="outline"
            size="sm"
            disabled={remove.isPending}
            onClick={() => void handleDelete()}
          >
            <HugeiconsIcon icon={Delete02Icon} className="size-4" />
            {remove.isPending ? "Removing…" : "Remove default"}
          </Button>
        )}
      </div>
      {!meter.billing_supported ? (
        <ReadOnlyNotice>
          This meter uses an aggregation that the billing engine cannot rate.
        </ReadOnlyNotice>
      ) : !card ? (
        <p className="border-y py-6 text-sm text-muted-foreground">
          No metered price. Usage is recorded but is not billed by this meter.
        </p>
      ) : (
        <dl className="grid gap-x-8 gap-y-4 border-y py-4 sm:grid-cols-2 lg:grid-cols-4">
          <ContractFact label="Price" value={summarizeMeteredPrice(price)} />
          <ContractFact
            label="Product"
            value={
              (price?.product_id &&
                products.find((p) => p.id === price.product_id)
                  ?.display_name) ||
              "—"
            }
          />
          <ContractFact
            label="Model"
            value={card.pricing.model.replace("_", " ")}
          />
          <ContractFact
            label="Filter"
            value={
              Object.keys(card.filter ?? {}).length
                ? Object.entries(card.filter ?? {})
                    .map(([key, values]) => `${key}: ${values.join(", ")}`)
                    .join(" · ")
                : "All matching events"
            }
          />
          <ContractFact label="Updated" value={formatDate(price?.updated_at)} />
        </dl>
      )}
    </section>
  )
}

function ContractFact({ label, value }: { label: string; value: string }) {
  return (
    <div className="min-w-0">
      <dt className="text-xs text-muted-foreground">{label}</dt>
      <dd className="mt-1 text-sm font-medium break-words tabular-nums">
        {value || "—"}
      </dd>
    </div>
  )
}

function ReadOnlyNotice({ children }: { children: React.ReactNode }) {
  return (
    <div className="flex items-start gap-2 rounded-lg bg-muted/50 px-3 py-2.5 text-sm text-muted-foreground">
      <HugeiconsIcon
        icon={InformationCircleIcon}
        className="mt-0.5 size-4 shrink-0"
      />
      <p>{children}</p>
    </div>
  )
}

function PageMessage({
  title,
  description,
  action,
}: {
  title: string
  description: string
  action?: React.ReactNode
}) {
  return (
    <div className="flex flex-col items-start gap-3 border-y py-10">
      <div>
        <h2 className="text-sm font-medium">{title}</h2>
        <p className="mt-1 text-sm text-muted-foreground">{description}</p>
      </div>
      {action}
    </div>
  )
}

function MeteringSkeleton() {
  return (
    <div className="grid gap-3">
      <Skeleton className="h-8 w-64" />
      {Array.from({ length: 5 }).map((_, index) => (
        <Skeleton key={index} className="h-11 w-full" />
      ))}
    </div>
  )
}

function MeterDetailSkeleton() {
  return (
    <div className="grid gap-6">
      <Skeleton className="h-10 w-72" />
      <Skeleton className="h-28 w-full" />
      <Skeleton className="h-36 w-full" />
      <Skeleton className="h-40 w-full" />
    </div>
  )
}
