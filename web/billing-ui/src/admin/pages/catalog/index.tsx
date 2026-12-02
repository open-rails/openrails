import { AdminMessage, useAdminUI } from "#orck/admin/ui-context"
import { useAdminServices } from "#orck/admin/context"
import { HugeiconsIcon } from "@hugeicons/react"
import { Add01Icon, ArrowRight01Icon } from "@hugeicons/core-free-icons"
import * as React from "react"
import { Link, useSearchParams } from "#orck/admin/router"

import { useForm } from "@tanstack/react-form"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"

import { FormFieldErrors } from "#orck/admin/components/form-field-errors"
import { Badge } from "#orck/admin/components/ui/badge"
import { Button, buttonVariants } from "#orck/admin/components/ui/button"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  DialogTrigger,
} from "#orck/admin/components/ui/dialog"
import { Input } from "#orck/admin/components/ui/input"
import { Label } from "#orck/admin/components/ui/label"
import { Skeleton } from "#orck/admin/components/ui/skeleton"
import { Switch } from "#orck/admin/components/ui/switch"
import {
  Tabs,
  TabsContent,
  TabsList,
  TabsTrigger,
} from "#orck/admin/components/ui/tabs"
import { DIALOG_FORM } from "#orck/admin/lib/dialog-width"
import type {
  Application,
  ApplyProduct,
  Price,
  Product,
} from "#orck/client/generated/wire"
import {
  currencyScale,
  formatNativeAmount,
  nativeAmountFromInput,
  supportedCurrencies,
} from "#orck/admin/lib/format"
import {
  formatHours,
  parseHours,
  parseBillingInterval,
} from "#orck/admin/lib/duration"
import { cn } from "#orck/admin/lib/utils"
import { toYAML } from "#orck/admin/lib/yaml"

import { CatalogApplicationDialog } from "#orck/admin/pages/catalog/application-dialog"
import { MapPriceDialog } from "#orck/admin/pages/catalog/map-dialog"
import {
  priceAmountLabel,
  priceIntervalLabel,
} from "#orck/admin/pages/catalog/price-format"
import { PriceChangeWizard } from "#orck/admin/pages/catalog/price-wizard"
import {
  useCatalogWrites,
  useMerchantConfig,
} from "#orck/admin/lib/capabilities"

// The catalog is one page shaped like its document: tier groups, their
// products, each product's prices and under each price its provider. Every
// level lists what is live first; archived products and prices fold away
// below it. Edits happen on the node they change. The YAML tab is the
// document itself, read-only.
const CatalogWritesContext = React.createContext(false)

export function CatalogPage() {
  const { text } = useAdminUI()
  const writesAllowed = useCatalogWrites()
  const [params, setParams] = useSearchParams()
  const view = params.get("view") === "yaml" ? "yaml" : "tree"
  const mapRef = params.get("map")
  const without = (...keys: string[]) => {
    const next = new URLSearchParams(params)
    for (const key of keys) next.delete(key)
    return next
  }
  return (
    <CatalogWritesContext.Provider value={writesAllowed}>
      <Tabs
        value={view}
        onValueChange={(next) => {
          const updated = without("view")
          if (next === "yaml") updated.set("view", "yaml")
          setParams(updated)
        }}
        className="flex flex-col gap-4"
      >
        <div className="flex flex-wrap items-center gap-3">
          <h1 className="text-2xl font-semibold tracking-tight">
            <AdminMessage id={"Catalog"} />
          </h1>
          <TabsList>
            <TabsTrigger value="tree">
              <AdminMessage id={"Tree"} />
            </TabsTrigger>
            <TabsTrigger value="yaml">
              <AdminMessage id={"YAML"} />
            </TabsTrigger>
          </TabsList>
          {writesAllowed && (
            <div className="ml-auto flex gap-2">
              <CatalogApplicationDialog />
              <ProductDialog />
            </div>
          )}
        </div>
        {!writesAllowed && (
          <p className="text-sm text-muted-foreground">
            {text(
              "Catalog updates are unavailable. You can still browse products and prices."
            )}
          </p>
        )}
        <TabsContent value="tree">
          <CatalogTree />
        </TabsContent>
        <TabsContent value="yaml">
          <CatalogYAML />
        </TabsContent>
      </Tabs>
      {writesAllowed && mapRef && (
        <MapFromLink
          priceRef={mapRef}
          pspId={params.get("psp")}
          onClose={() => setParams(without("map", "psp"))}
        />
      )}
    </CatalogWritesContext.Provider>
  )
}

// MapFromLink is the Map dialog an unmapped price's finding links to.
function MapFromLink({
  priceRef,
  pspId,
  onClose,
}: {
  priceRef: string
  pspId: string | null
  onClose: () => void
}) {
  const { adminQueries } = useAdminServices()
  const { data } = useQuery(adminQueries.psps())
  if (!data) return null
  return (
    <MapPriceDialog
      psp={data.data.find((p) => p.id === pspId)}
      priceRef={priceRef}
      onClose={onClose}
    />
  )
}

// --- Tree ---

interface ProductBranch {
  product: Product
  live: Price[]
  archived: Price[]
}

interface TierGroupBranch {
  name: string
  live: ProductBranch[]
  archived: ProductBranch[]
}

interface Catalog {
  groups: TierGroupBranch[]
  products: ProductBranch[]
  archivedGroups: TierGroupBranch[]
  archivedProducts: ProductBranch[]
}

const byName = (a: string, b: string) => a.localeCompare(b)

// catalogTree groups prices under their products and products under their
// tier groups (by rank), live before archived at every level. A tier group
// with no live product is archived whole.
function catalogTree(products: Product[], prices: Price[]): Catalog {
  const priced = new Map<string, Price[]>()
  for (const price of prices)
    priced.set(price.product_id, [
      ...(priced.get(price.product_id) ?? []),
      price,
    ])
  const branches = products
    .map((product): ProductBranch => {
      const all = [...(priced.get(product.id) ?? [])].sort(
        (a, b) => byName(a.key, b.key) || b.version - a.version
      )
      return {
        product,
        live: all.filter((p) => !p.archived),
        archived: all.filter((p) => p.archived),
      }
    })
    .sort(
      (a, b) =>
        a.product.tier_rank - b.product.tier_rank ||
        byName(a.product.display_name, b.product.display_name)
    )
  const grouped = new Map<string, ProductBranch[]>()
  const standalone: ProductBranch[] = []
  for (const branch of branches) {
    const group = branch.product.tier_group
    if (group) grouped.set(group, [...(grouped.get(group) ?? []), branch])
    else standalone.push(branch)
  }
  const groups = [...grouped]
    .sort(([a], [b]) => byName(a, b))
    .map(([name, members]) => ({
      name,
      live: members.filter((m) => !m.product.archived),
      archived: members.filter((m) => m.product.archived),
    }))
  return {
    groups: groups.filter((g) => g.live.length > 0),
    products: standalone.filter((b) => !b.product.archived),
    archivedGroups: groups.filter((g) => g.live.length === 0),
    archivedProducts: standalone.filter((b) => b.product.archived),
  }
}

function CatalogTree() {
  const { adminQueries } = useAdminServices()
  const products = useQuery(
    adminQueries.allProducts({ errorAction: "Load products" })
  )
  const prices = useQuery(
    adminQueries.allPrices({ errorAction: "Load prices" })
  )
  const tree = React.useMemo(
    () =>
      products.data && prices.data
        ? catalogTree(products.data.data, prices.data.data)
        : undefined,
    [products.data, prices.data]
  )
  if (products.isError || prices.isError)
    return (
      <p role="alert" className="text-sm text-muted-foreground">
        <AdminMessage id={"The catalog could not be loaded."} />
      </p>
    )
  if (!tree)
    return (
      <div className="flex flex-col gap-3 py-2">
        {Array.from({ length: 4 }).map((_, i) => (
          <Skeleton key={i} className="h-6 w-full" />
        ))}
      </div>
    )
  const archived =
    tree.archivedProducts.length +
    tree.archivedGroups.reduce((n, g) => n + g.archived.length, 0)
  if (!tree.groups.length && !tree.products.length && !archived)
    return (
      <p className="py-8 text-center text-sm text-muted-foreground">
        <AdminMessage id={"No products yet."} />
      </p>
    )
  return (
    <ul data-tree="catalog" className="flex flex-col text-sm">
      {tree.groups.map((group) => (
        <TierGroupNode key={group.name} group={group} />
      ))}
      {tree.products.map((branch) => (
        <ProductNode key={branch.product.id} branch={branch} />
      ))}
      <ArchivedNode count={archived}>
        {() => (
          <>
            {tree.archivedGroups.map((group) => (
              <TierGroupNode key={group.name} group={group} />
            ))}
            {tree.archivedProducts.map((branch) => (
              <ProductNode key={branch.product.id} branch={branch} />
            ))}
          </>
        )}
      </ArchivedNode>
    </ul>
  )
}

// TreeNode is one line of the tree: its name, the key facts beside it and
// the actions that edit it. Its children render only while it is open.
function TreeNode({
  kind,
  nodeKey,
  id,
  archived = false,
  label,
  facts,
  actions,
  defaultOpen = false,
  children,
}: {
  kind: string
  nodeKey?: string
  id?: string
  archived?: boolean
  label: React.ReactNode
  facts?: React.ReactNode
  actions?: React.ReactNode
  defaultOpen?: boolean
  children?: () => React.ReactNode
}) {
  const [open, setOpen] = React.useState(defaultOpen)
  return (
    <li
      data-node={kind}
      data-key={nodeKey}
      data-id={id}
      data-state={archived ? "archived" : "live"}
    >
      <div
        className={cn(
          "flex min-h-8 flex-wrap items-center gap-x-2 gap-y-1 rounded-md px-1 py-0.5 hover:bg-muted/50",
          archived && "text-muted-foreground"
        )}
      >
        {children ? (
          <button
            type="button"
            aria-expanded={open}
            onClick={() => setOpen(!open)}
            className="flex min-w-0 items-center gap-1.5 rounded-sm text-left outline-none focus-visible:ring-2 focus-visible:ring-ring/50"
          >
            <HugeiconsIcon
              icon={ArrowRight01Icon}
              className={cn(
                "size-3.5 shrink-0 text-muted-foreground transition-transform",
                open && "rotate-90"
              )}
            />
            {label}
          </button>
        ) : (
          <span className="flex min-w-0 items-center gap-1.5 pl-5">
            {label}
          </span>
        )}
        {facts && (
          <span className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-0.5 text-xs text-muted-foreground">
            {facts}
          </span>
        )}
        {actions && (
          <span className="ml-auto flex shrink-0 flex-wrap items-center justify-end gap-1">
            {actions}
          </span>
        )}
      </div>
      {children && open && (
        <ul className="ml-[0.55rem] border-l pl-3">{children()}</ul>
      )}
    </li>
  )
}

// FieldLine is one field of a node, written as the document writes it.
function FieldLine({
  name,
  children,
}: {
  name: string
  children: React.ReactNode
}) {
  return (
    <li
      data-node="field"
      data-key={name}
      className="flex min-h-7 items-baseline gap-2 px-1 py-0.5 pl-6 font-mono text-xs"
    >
      <span className="shrink-0 text-muted-foreground">{name}:</span>
      <span className="min-w-0 [overflow-wrap:anywhere]">{children}</span>
    </li>
  )
}

// ArchivedNode folds a level's archived items away, closed until opened.
function ArchivedNode({
  count,
  children,
}: {
  count: number
  children: () => React.ReactNode
}) {
  const { text } = useAdminUI()
  if (!count) return null
  return (
    <TreeNode
      kind="archived"
      archived
      label={
        <span>
          {text("Archived")} <span className="tabular-nums">({count})</span>
        </span>
      }
    >
      {children}
    </TreeNode>
  )
}

function TierGroupNode({ group }: { group: TierGroupBranch }) {
  const { text } = useAdminUI()
  const archived = group.live.length === 0
  const count = group.live.length + group.archived.length
  return (
    <TreeNode
      kind="tier-group"
      nodeKey={group.name}
      archived={archived}
      defaultOpen={!archived}
      label={<span className="font-medium">{group.name}</span>}
      facts={
        <span>
          {text("tier group")} · {count}{" "}
          {count === 1 ? text("product") : text("products")}
        </span>
      }
    >
      {() =>
        archived ? (
          group.archived.map((branch) => (
            <ProductNode key={branch.product.id} branch={branch} />
          ))
        ) : (
          <>
            {group.live.map((branch) => (
              <ProductNode key={branch.product.id} branch={branch} />
            ))}
            <ArchivedNode count={group.archived.length}>
              {() =>
                group.archived.map((branch) => (
                  <ProductNode key={branch.product.id} branch={branch} />
                ))
              }
            </ArchivedNode>
          </>
        )
      }
    </TreeNode>
  )
}

function ProductNode({ branch }: { branch: ProductBranch }) {
  const { text } = useAdminUI()
  const writesAllowed = React.useContext(CatalogWritesContext)
  const { product, live, archived } = branch
  const grant = product.credit_grant
  return (
    <TreeNode
      kind="product"
      nodeKey={product.key}
      id={product.id}
      archived={product.archived}
      defaultOpen={!product.archived}
      label={
        <>
          <span className="font-medium text-foreground">
            {product.display_name}
          </span>
          <code className="text-xs text-muted-foreground">{product.key}</code>
        </>
      }
      facts={
        <>
          {product.tier_group && (
            <span>
              {text("rank")} {product.tier_rank}
            </span>
          )}
          <span>
            {live.length} {text("on sale")}
          </span>
          {product.archived && (
            <Badge variant="secondary">
              <AdminMessage id={"archived"} />
            </Badge>
          )}
        </>
      }
      actions={writesAllowed && <ProductActions product={product} />}
    >
      {() => (
        <>
          {product.description && (
            <FieldLine name="description">{product.description}</FieldLine>
          )}
          <FieldLine name="entitlements">
            {product.entitlements.length
              ? product.entitlements.join(", ")
              : "[]"}
          </FieldLine>
          {product.required_entitlements.length > 0 && (
            <FieldLine name="required_entitlements">
              {product.required_entitlements.join(", ")}
            </FieldLine>
          )}
          {product.ownership && (
            <FieldLine name="ownership">{product.ownership}</FieldLine>
          )}
          {grant && (
            <FieldLine name="credit_grant">
              {grant.amount
                ? formatNativeAmount(grant.amount, grant.currency)
                : `${grant.currency} ${text("from the payment")}`}
              {grant.expires_after_days
                ? ` · ${text("expires after")} ${grant.expires_after_days} ${text("days")}`
                : ""}
            </FieldLine>
          )}
          {live.map((price) => (
            <PriceNode key={price.id} price={price} product={product} />
          ))}
          <ArchivedNode count={archived.length}>
            {() =>
              archived.map((price) => (
                <PriceNode key={price.id} price={price} product={product} />
              ))
            }
          </ArchivedNode>
        </>
      )}
    </TreeNode>
  )
}

// ProductActions edit a product where it sits: its fields, archiving, a new
// price, and a provider's own price mapped to it.
function ProductActions({ product }: { product: Product }) {
  const { text } = useAdminUI()
  const { toast, toastApiError, adminMutations } = useAdminServices()
  const config = useMerchantConfig()
  const queryClient = useQueryClient()
  const setActive = useMutation(adminMutations.setProductActive(queryClient))
  const [mapping, setMapping] = React.useState(false)
  return (
    <>
      {!product.archived && <PriceDialog product={product} />}
      {!product.archived && config && (
        <Button variant="ghost" size="xs" onClick={() => setMapping(true)}>
          <AdminMessage id={"Map provider price"} />
        </Button>
      )}
      <ProductDialog product={product} />
      <Button
        variant="ghost"
        size="xs"
        disabled={setActive.isPending}
        onClick={async () => {
          try {
            await setActive.mutateAsync({
              id: product.id,
              active: product.archived,
              revision: product.revision,
            })
            toast.success(
              text(product.archived ? "Product restored" : "Product archived")
            )
          } catch (err) {
            toastApiError(
              err,
              text(product.archived ? "Restore product" : "Archive product")
            )
          }
        }}
      >
        {text(product.archived ? "Restore" : "Archive")}
      </Button>
      {mapping && (
        <MapPriceDialog product={product} onClose={() => setMapping(false)} />
      )}
    </>
  )
}

function PriceNode({ price, product }: { price: Price; product: Product }) {
  const { text } = useAdminUI()
  const writesAllowed = React.useContext(CatalogWritesContext)
  const provider = price.provider
  const recurring = Boolean(
    price.fixed?.billing_interval_hours || price.fixed?.billing_interval_months
  )
  const access = price.fixed?.access_duration_hours ?? 0
  // A recurring price's access follows its hourly billing interval unless it
  // states another.
  const ownAccess =
    access > 0 && (!recurring || access !== price.fixed?.billing_interval_hours)
  return (
    <TreeNode
      kind="price"
      nodeKey={price.key}
      id={price.id}
      archived={price.archived}
      label={<code className="text-xs text-foreground">{price.key}</code>}
      facts={
        <>
          <span className="text-foreground tabular-nums">
            {priceAmountLabel(price)}
          </span>
          <span>{priceIntervalLabel(price)}</span>
          {recurring && ownAccess && (
            <span>
              {text("access")} {formatHours(access)}
            </span>
          )}
          {price.fixed?.trial_duration_hours ? (
            <span>
              {text("trial")} {formatHours(price.fixed?.trial_duration_hours)}
            </span>
          ) : null}
          {provider && <Badge variant="secondary">{provider.psp}</Badge>}
          {price.archived && <span>v{price.version}</span>}
        </>
      }
      actions={
        <>
          <Link
            className={buttonVariants({ variant: "ghost", size: "xs" })}
            to={`/catalog/prices/${encodeURIComponent(price.id)}`}
          >
            <AdminMessage id={"Details"} />
          </Link>
          {writesAllowed &&
            !provider &&
            !price.archived &&
            !product.archived && (
              <PriceChangeWizard
                price={price}
                productName={product.display_name}
                productKey={product.key}
              />
            )}
          {writesAllowed && !(price.archived && product.archived) && (
            <PriceActiveButton price={price} />
          )}
        </>
      }
    >
      {() => (
        <>
          <FieldLine name="id">{price.id}</FieldLine>
          {ownAccess && (
            <FieldLine name="access_duration">{formatHours(access)}</FieldLine>
          )}
          {price.fixed?.trial_duration_hours ? (
            <FieldLine name="trial">
              {formatHours(price.fixed?.trial_duration_hours)}
              {price.fixed?.trial_unit_amount && price.currency
                ? ` · ${formatNativeAmount(price.fixed?.trial_unit_amount, price.currency)}`
                : ""}
            </FieldLine>
          ) : null}
          {price.fixed?.quantity && (
            <FieldLine name="quantity">
              {price.fixed?.quantity.min}–{price.fixed?.quantity.max}
            </FieldLine>
          )}
          {!provider && (
            <FieldLine name="sell_via">
              {price.fixed?.sell_via?.length
                ? price.fixed?.sell_via.join(", ")
                : text("every method")}
            </FieldLine>
          )}
          {provider && (
            <li
              data-node="provider"
              data-key={provider.psp}
              className="flex min-h-7 flex-wrap items-baseline gap-x-2 px-1 py-0.5 pl-6 font-mono text-xs"
            >
              <span className="text-muted-foreground">{text("provider")}:</span>
              <span>{provider.psp}</span>
              <span className="text-muted-foreground">{provider.rail}</span>
              {Object.entries(provider.ids ?? {})
                .filter(([, value]) => value)
                .map(([name, value]) => (
                  <span key={name} className="[overflow-wrap:anywhere]">
                    {name}={value}
                  </span>
                ))}
              {provider.retired && (
                <Badge variant="secondary">
                  <AdminMessage id={"retired"} />
                </Badge>
              )}
            </li>
          )}
          {price.solana_plan && (
            <li
              data-node="provider"
              data-key="solana"
              className="flex min-h-7 flex-wrap items-baseline gap-x-2 px-1 py-0.5 pl-6 font-mono text-xs"
            >
              <span className="text-muted-foreground">{text("provider")}:</span>
              <span>solana</span>
              <span className="[overflow-wrap:anywhere]">
                plan={price.solana_plan}
              </span>
            </li>
          )}
        </>
      )}
    </TreeNode>
  )
}

function PriceActiveButton({ price }: { price: Price }) {
  const { text } = useAdminUI()
  const { toast, toastApiError, adminMutations } = useAdminServices()
  const queryClient = useQueryClient()
  const setActive = useMutation(adminMutations.setPriceActive(queryClient))
  return (
    <Button
      variant="ghost"
      size="xs"
      disabled={setActive.isPending}
      onClick={async () => {
        try {
          await setActive.mutateAsync({
            id: price.id,
            active: price.archived,
            revision: price.revision,
          })
          toast.success(
            text(price.archived ? "Price restored" : "Price archived")
          )
        } catch (err) {
          toastApiError(
            err,
            text(price.archived ? "Restore price" : "Archive price")
          )
        }
      }}
    >
      {text(price.archived ? "Restore" : "Archive")}
    </Button>
  )
}

// --- YAML ---

type Archivable = { archived?: boolean | null }

// liveFirst lists a map's live entries before its archived ones, each in
// the document's order.
function liveFirst<T extends Archivable>(
  items?: Record<string, T>
): Record<string, T> | undefined {
  if (!items) return undefined
  const all = Object.entries(items)
  return Object.fromEntries([
    ...all.filter(([, item]) => !item.archived),
    ...all.filter(([, item]) => item.archived),
  ])
}

function documentLiveFirst(document: Application): Application {
  const products = liveFirst(document.products)
  return {
    ...document,
    products:
      products &&
      Object.fromEntries(
        Object.entries(products).map(
          ([key, product]): [string, ApplyProduct] => [
            key,
            {
              ...product,
              prices: liveFirst(product.prices),
              provider_prices: liveFirst(product.provider_prices),
            },
          ]
        )
      ),
  }
}

function CatalogYAML() {
  const { adminQueries } = useAdminServices()
  const { data, isError } = useQuery(adminQueries.catalogDocument())
  const yaml = React.useMemo(
    () => (data ? toYAML(documentLiveFirst(data)) : ""),
    [data]
  )
  if (isError)
    return (
      <p role="alert" className="text-sm text-muted-foreground">
        <AdminMessage id={"The catalog document could not be loaded."} />
      </p>
    )
  if (!data) return <Skeleton className="h-40 w-full" />
  return (
    <div className="flex flex-col gap-2">
      <p className="text-sm text-muted-foreground">
        <AdminMessage
          id={
            "The catalog as the document openrails catalog apply takes, live items first. Applying it changes nothing."
          }
        />
      </p>
      <pre
        data-testid="catalog-yaml"
        className="max-h-[70vh] overflow-auto rounded-md border bg-muted/30 p-3 font-mono text-xs leading-relaxed"
      >
        {yaml}
      </pre>
    </div>
  )
}

// --- Dialogs ---

function productFormValues(product?: Product) {
  return {
    key: product?.key ?? "",
    name: product?.display_name ?? "",
    description: product?.description ?? "",
    tierGroup: product?.tier_group ?? "",
    tierRank: String(product?.tier_rank ?? 0),
    entitlements: (product?.entitlements ?? []).join(","),
  }
}

function ProductDialog({ product }: { product?: Product }) {
  const { toast, toastApiError, adminMutations } = useAdminServices()

  const { text: adminText, id: adminId } = useAdminUI()

  const [open, setOpen] = React.useState(false)
  const queryClient = useQueryClient()
  const createProduct = useMutation(adminMutations.createProduct(queryClient))
  const updateProduct = useMutation(adminMutations.updateProduct(queryClient))
  const form = useForm({
    defaultValues: productFormValues(product),
    onSubmit: async ({ value }) => {
      const entitlements = value.entitlements
        .split(",")
        .map((item) => item.trim())
        .filter(Boolean)

      try {
        if (product) {
          await updateProduct.mutateAsync({
            id: product.id,
            product: {
              display_name: value.name,
              description: value.description,
              tier_group: value.tierGroup || null,
              tier_rank: Number(value.tierRank) || 0,
              entitlements,
              expected_revision: product.revision,
            },
          })
          toast.success("Product updated")
        } else {
          await createProduct.mutateAsync({
            key: value.key,
            display_name: value.name,
            description: value.description,
            tier_group: value.tierGroup || undefined,
            tier_rank: Number(value.tierRank) || 0,
            entitlements,
          })
          toast.success("Product created")
        }
        form.reset(value)
        setOpen(false)
      } catch (err) {
        toastApiError(err, product ? "Update product" : "Create product")
      }
    },
  })

  const handleOpenChange = (next: boolean) => {
    if (next) form.reset(productFormValues(product))
    setOpen(next)
  }

  return (
    <Dialog open={open} onOpenChange={handleOpenChange}>
      <DialogTrigger
        render={
          product ? (
            <Button variant="ghost" size="xs">
              <AdminMessage id={"Edit"} />
            </Button>
          ) : (
            <Button size="sm">
              <HugeiconsIcon icon={Add01Icon} className="size-4" />
              <AdminMessage id={" Product"} />
            </Button>
          )
        }
      />
      <DialogContent className={DIALOG_FORM}>
        <DialogHeader>
          <DialogTitle>{product ? "Edit product" : "New product"}</DialogTitle>
          <DialogDescription>
            <AdminMessage
              id={
                "A product is the thing a customer gets. You set what it costs afterwards, by adding a price to it."
              }
            />
          </DialogDescription>
        </DialogHeader>
        <form
          onSubmit={(event) => {
            event.preventDefault()
            event.stopPropagation()
            void form.handleSubmit()
          }}
          className="grid gap-4"
        >
          <div className="grid gap-3">
            {!product && (
              <form.Field
                name="key"
                validators={{
                  onBlur: ({ value }) =>
                    value.trim() ? undefined : "Enter a product key",
                }}
              >
                {(field) => (
                  <Field
                    label={adminText("Key")}
                    id={"p-key"}
                    hint="A short name you use in your own code. It cannot be changed later."
                  >
                    <Input
                      id={adminId("p-key")}
                      value={field.state.value}
                      onBlur={field.handleBlur}
                      onChange={(event) =>
                        field.handleChange(event.target.value)
                      }
                      placeholder={adminText("premium-monthly")}
                      aria-invalid={field.state.meta.errors.length > 0}
                    />
                    <FormFieldErrors errors={field.state.meta.errors} />
                  </Field>
                )}
              </form.Field>
            )}
            <form.Field
              name="name"
              validators={{
                onBlur: ({ value }) =>
                  value.trim() ? undefined : "Enter a display name",
              }}
            >
              {(field) => (
                <Field
                  label={adminText("Display name")}
                  id={"p-name"}
                  hint="What customers see on purchase and invoices."
                >
                  <Input
                    id={adminId("p-name")}
                    value={field.state.value}
                    onBlur={field.handleBlur}
                    onChange={(event) => field.handleChange(event.target.value)}
                    aria-invalid={field.state.meta.errors.length > 0}
                  />
                  <FormFieldErrors errors={field.state.meta.errors} />
                </Field>
              )}
            </form.Field>
            <form.Field name="description">
              {(field) => (
                <Field label={adminText("Description")} id={"p-desc"}>
                  <Input
                    id={adminId("p-desc")}
                    value={field.state.value}
                    onBlur={field.handleBlur}
                    onChange={(event) => field.handleChange(event.target.value)}
                  />
                </Field>
              )}
            </form.Field>
            <div className="grid grid-cols-2 gap-3">
              <form.Field name="tierGroup">
                {(field) => (
                  <Field
                    label={adminText("Tier group")}
                    id={"p-tg"}
                    hint="Products in one group are upgrades of each other. Leave empty if this stands alone."
                  >
                    <Input
                      id={adminId("p-tg")}
                      value={field.state.value}
                      onBlur={field.handleBlur}
                      onChange={(event) =>
                        field.handleChange(event.target.value)
                      }
                    />
                  </Field>
                )}
              </form.Field>
              <form.Field
                name="tierRank"
                validators={{ onChange: tierRankError }}
              >
                {(field) => (
                  <Field
                    label={adminText("Tier rank")}
                    id={"p-tr"}
                    hint="Higher rank means a higher tier in the group."
                  >
                    <Input
                      id={adminId("p-tr")}
                      type="number"
                      step={1}
                      value={field.state.value}
                      onBlur={field.handleBlur}
                      onChange={(event) =>
                        field.handleChange(event.target.value)
                      }
                      aria-invalid={field.state.meta.errors.length > 0}
                    />
                    <FormFieldErrors errors={field.state.meta.errors} />
                  </Field>
                )}
              </form.Field>
            </div>
            <form.Field name="entitlements">
              {(field) => (
                <Field
                  label={adminText("Entitlements")}
                  id={"p-ents"}
                  hint="The access names your product checks. Separate several with commas."
                >
                  <Input
                    id={adminId("p-ents")}
                    value={field.state.value}
                    onBlur={field.handleBlur}
                    onChange={(event) => field.handleChange(event.target.value)}
                    placeholder={adminText("premium, downloads")}
                  />
                </Field>
              )}
            </form.Field>
          </div>
          <DialogFooter>
            <form.Subscribe
              selector={(state) =>
                [
                  state.values.key,
                  state.values.name,
                  state.isSubmitting,
                ] as const
              }
            >
              {([key, name, isSubmitting]) => (
                <>
                  <Button
                    type="button"
                    variant="outline"
                    disabled={isSubmitting}
                    onClick={() => setOpen(false)}
                  >
                    <AdminMessage id={"Cancel"} />
                  </Button>
                  <Button
                    type="submit"
                    disabled={
                      isSubmitting || !name.trim() || (!product && !key.trim())
                    }
                  >
                    {isSubmitting ? "Saving…" : "Save product"}
                  </Button>
                </>
              )}
            </form.Subscribe>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}

const tierRankError = ({ value }: { value: string }) =>
  Number.isInteger(Number(value)) ? undefined : "Enter a whole number"

const durationError = ({ value }: { value: string }) =>
  !value || parseHours(value)
    ? undefined
    : "Use hours, days or weeks, such as 30 days"

const billingIntervalError = ({ value }: { value: string }) =>
  !value || parseBillingInterval(value)
    ? undefined
    : "Use a fixed interval, such as 30 days, or a calendar interval, such as 1 month"

const priceFormValues = {
  amount: "",
  currency: "USD",
  accessDuration: "",
  billingInterval: "",
}

// PriceDialog adds a price to the product whose node it opens from.
function PriceDialog({ product }: { product: Product }) {
  const { toast, toastApiError, adminMutations } = useAdminServices()

  const { text: adminText, id: adminId } = useAdminUI()

  const [open, setOpen] = React.useState(false)
  const queryClient = useQueryClient()
  const createPrice = useMutation(adminMutations.createPrice(queryClient))
  const form = useForm({
    defaultValues: priceFormValues,
    onSubmit: async ({ value }) => {
      const unitAmount = nativeAmountFromInput(value.amount, value.currency)
      if (unitAmount === null || BigInt(unitAmount) <= 0n) return
      const accessHours = parseHours(value.accessDuration)
      const billing = parseBillingInterval(value.billingInterval)
      if (
        (value.accessDuration && !accessHours) ||
        (value.billingInterval && !billing)
      )
        return
      try {
        await createPrice.mutateAsync({
          product_id: product.id,
          kind: "fixed",
          currency: value.currency,
          fixed: {
            unit_amount: unitAmount,
            access_duration_hours: accessHours ?? null,
            billing_interval_hours: null,
            billing_interval_months: null,
            trial_unit_amount: null,
            trial_duration_hours: null,
            quantity: null,
            sell_via: [],
            ...billing,
          },
        })
        form.reset()
        toast.success("Price created")
        setOpen(false)
      } catch (err) {
        toastApiError(err, "Create price")
      }
    },
  })

  const handleOpenChange = (next: boolean) => {
    if (next) form.reset()
    setOpen(next)
  }

  return (
    <Dialog open={open} onOpenChange={handleOpenChange}>
      <DialogTrigger
        render={
          <Button variant="ghost" size="xs">
            <HugeiconsIcon icon={Add01Icon} className="size-3" />
            <AdminMessage id={"Add price"} />
          </Button>
        }
      />
      <DialogContent className={DIALOG_FORM}>
        <DialogHeader>
          <DialogTitle>
            <AdminMessage id={"New price for "} />
            {product.display_name}
          </DialogTitle>
          <DialogDescription>
            <AdminMessage
              id={
                "These terms cannot be changed later. To charge a different amount, create another price and archive this one."
              }
            />
          </DialogDescription>
        </DialogHeader>
        <form
          onSubmit={(event) => {
            event.preventDefault()
            event.stopPropagation()
            void form.handleSubmit()
          }}
          className="grid gap-4"
        >
          <div className="grid gap-3">
            {/* Amount and currency are one money value, so they sit on one row
                under one label — two labelled columns pull apart whenever the
                hint wraps. */}
            <Field
              label={adminText("Amount")}
              id={"pr-amount"}
              hint="Enter it the way you would write it, such as 19.90."
            >
              <div className="flex gap-2">
                <form.Field
                  name="amount"
                  validators={{
                    onBlurListenTo: ["currency"],
                    onBlur: ({ value, fieldApi }) =>
                      BigInt(
                        nativeAmountFromInput(
                          value,
                          fieldApi.form.getFieldValue("currency")
                        ) ?? "0"
                      ) > 0n
                        ? undefined
                        : "Enter an amount greater than zero",
                  }}
                >
                  {(field) => (
                    <div className="flex-1">
                      <Input
                        id={adminId("pr-amount")}
                        type="number"
                        step="any"
                        min="0"
                        value={field.state.value}
                        onBlur={field.handleBlur}
                        onChange={(event) =>
                          field.handleChange(event.target.value)
                        }
                        aria-invalid={field.state.meta.errors.length > 0}
                      />
                      <FormFieldErrors errors={field.state.meta.errors} />
                    </div>
                  )}
                </form.Field>
                <form.Field
                  name="currency"
                  validators={{
                    onChange: ({ value }) =>
                      currencyScale(value) === undefined
                        ? `Use ${supportedCurrencies.join(", ")}`
                        : undefined,
                  }}
                >
                  {(field) => (
                    <Input
                      id={adminId("pr-cur")}
                      aria-label={adminText("Currency")}
                      className="w-24"
                      // Registered currency codes are normalized to uppercase.
                      value={field.state.value}
                      maxLength={Math.max(
                        ...supportedCurrencies.map((code) => code.length)
                      )}
                      autoCapitalize="characters"
                      spellCheck={false}
                      placeholder={adminText("USD")}
                      onBlur={field.handleBlur}
                      onChange={(event) =>
                        field.handleChange(event.target.value.toUpperCase())
                      }
                    />
                  )}
                </form.Field>
              </div>
            </Field>
            <form.Field
              name="accessDuration"
              validators={{ onBlur: durationError }}
            >
              {(field) => (
                <Field
                  label={adminText("Access duration")}
                  id={"pr-dur"}
                  hint="Such as 30 days, 1 week or 12 hours. Leave it empty for access that never expires."
                >
                  <Input
                    id={adminId("pr-dur")}
                    placeholder={adminText("Never expires")}
                    value={field.state.value}
                    onBlur={field.handleBlur}
                    onChange={(event) => field.handleChange(event.target.value)}
                    aria-invalid={field.state.meta.errors.length > 0}
                  />
                  <FormFieldErrors errors={field.state.meta.errors} />
                </Field>
              )}
            </form.Field>
            <form.Field
              name="billingInterval"
              validators={{ onBlur: billingIntervalError }}
            >
              {(field) => (
                <div className="grid gap-3 rounded-md border p-3">
                  <div className="flex items-center justify-between gap-4">
                    <Label htmlFor={adminId("pr-renew")}>
                      <AdminMessage id={"Recurring billing"} />
                    </Label>
                    <Switch
                      id={adminId("pr-renew")}
                      checked={!!field.state.value}
                      onCheckedChange={(checked) =>
                        field.handleChange(checked ? "30 days" : "")
                      }
                    />
                  </div>
                  {field.state.value ? (
                    <Field
                      label={adminText("Billing interval")}
                      id={"pr-billing"}
                      hint="Use 30 days for a fixed interval, or 1 month to keep the original billing day (UTC)."
                    >
                      <Input
                        id={adminId("pr-billing")}
                        required
                        value={field.state.value}
                        onBlur={field.handleBlur}
                        onChange={(event) =>
                          field.handleChange(event.target.value)
                        }
                        aria-invalid={field.state.meta.errors.length > 0}
                      />
                      <FormFieldErrors errors={field.state.meta.errors} />
                    </Field>
                  ) : (
                    <p className="text-xs text-muted-foreground">
                      <AdminMessage id={"One-time payment."} />
                    </p>
                  )}
                </div>
              )}
            </form.Field>
          </div>
          <DialogFooter>
            <Button
              type="button"
              variant="outline"
              onClick={() => handleOpenChange(false)}
            >
              <AdminMessage id={"Cancel"} />
            </Button>
            <form.Subscribe
              selector={(state) =>
                [
                  state.values.amount,
                  state.values.currency,
                  state.values.accessDuration,
                  state.values.billingInterval,
                  state.isSubmitting,
                ] as const
              }
            >
              {([
                amount,
                currency,
                accessDuration,
                billingInterval,
                isSubmitting,
              ]) => (
                <Button
                  type="submit"
                  disabled={
                    isSubmitting ||
                    BigInt(nativeAmountFromInput(amount, currency) ?? "0") <=
                      0n ||
                    durationError({ value: accessDuration }) !== undefined ||
                    billingIntervalError({ value: billingInterval }) !==
                      undefined
                  }
                >
                  {isSubmitting ? "Creating…" : "Create price"}
                </Button>
              )}
            </form.Subscribe>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}

// hint carries the invisible constraint: what a value is for, or what happens if
// it is left empty. Anything the control already says is left out.
function Field({
  label,
  id,
  hint,
  children,
}: {
  label: string
  id: string
  hint?: string
  children: React.ReactNode
}) {
  const { id: adminId } = useAdminUI()

  return (
    <div className="grid gap-1.5">
      <Label htmlFor={adminId(id)}>{label}</Label>
      {hint ? (
        <p className="text-[13px] text-muted-foreground">{hint}</p>
      ) : null}
      {children}
    </div>
  )
}
