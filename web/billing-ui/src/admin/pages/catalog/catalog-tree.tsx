import * as React from "react"
import { HugeiconsIcon } from "@hugeicons/react"
import { ArrowRight01Icon } from "@hugeicons/core-free-icons"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"

import { Badge } from "#orba/components/ui/badge"
import { Button, buttonVariants } from "#orba/components/ui/button"
import { Skeleton } from "#orba/components/ui/skeleton"
import { useAdminServices } from "#orba/context"
import { useMerchantConfig } from "#orba/lib/capabilities"
import { formatHours } from "#orba/lib/duration"
import { formatNativeAmount, railLabel } from "#orba/lib/format"
import { cn } from "#orba/lib/utils"
import { MapPriceDialog } from "#orba/pages/catalog/map-dialog"
import {
  formatPriceSubscribers,
  formatSubscriberCount,
  priceAmountLabel,
  priceIntervalLabel,
  sumPriceSubscribers,
} from "#orba/pages/catalog/price-format"
import { PriceChangeWizard } from "#orba/pages/catalog/price-wizard"
import { Link } from "#orba/router"
import type { Price, Product } from "#orck/wire"

import { PriceDialog } from "./price-dialog"
import { ProductDialog } from "./product-dialog"

const CatalogWritesContext = React.createContext(false)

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

export function CatalogTree({ writesAllowed }: { writesAllowed: boolean }) {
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
        The catalog could not be loaded.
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
        No products yet.
      </p>
    )
  return (
    <CatalogWritesContext.Provider value={writesAllowed}>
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
    </CatalogWritesContext.Provider>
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

// MetaLine renders one human-readable metadata row beneath a tree node.
function MetaLine({
  label,
  dataKey,
  children,
}: {
  label?: string
  dataKey?: string
  children: React.ReactNode
}) {
  return (
    <li
      data-node="field"
      data-key={dataKey}
      className="flex min-h-7 flex-wrap items-center gap-x-2 gap-y-1 px-1 py-0.5 pl-6 text-xs text-muted-foreground"
    >
      {label && <span className="shrink-0">{label}</span>}
      <span className="flex min-w-0 flex-wrap items-center gap-1.5 text-foreground [overflow-wrap:anywhere]">
        {children}
      </span>
    </li>
  )
}

// ArchivedNode folds a level's archived items away, closed until opened.
function ArchivedNode({
  count,
  facts,
  children,
}: {
  count: number
  facts?: React.ReactNode
  children: () => React.ReactNode
}) {
  if (!count) return null
  return (
    <TreeNode
      kind="archived"
      archived
      label={
        <span>
          Archived <span className="tabular-nums">({count})</span>
        </span>
      }
      facts={facts}
    >
      {children}
    </TreeNode>
  )
}

function TierGroupNode({ group }: { group: TierGroupBranch }) {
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
          tier group · {count} {count === 1 ? "product" : "products"}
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
  const writesAllowed = React.useContext(CatalogWritesContext)
  const { product, live, archived } = branch
  const grant = product.credit_grant
  const archivedSubs = sumPriceSubscribers(archived)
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
          {product.tier_group && <span>Rank {product.tier_rank}</span>}
          <span>{live.length} on sale</span>
          {product.archived && <Badge variant="secondary">Archived</Badge>}
        </>
      }
      actions={writesAllowed && <ProductActions product={product} />}
    >
      {() => (
        <>
          {product.description && (
            <li
              data-node="field"
              data-key="description"
              className="px-1 py-0.5 pl-6 text-xs text-muted-foreground"
            >
              {product.description}
            </li>
          )}
          {product.entitlements.length > 0 && (
            <MetaLine label="Grants" dataKey="entitlements">
              {product.entitlements.map((key) => (
                <Badge
                  key={key}
                  variant="outline"
                  className="font-mono text-[11px] font-normal"
                >
                  {key}
                </Badge>
              ))}
            </MetaLine>
          )}
          {product.required_entitlements.length > 0 && (
            <MetaLine label="Requires" dataKey="required_entitlements">
              {product.required_entitlements.map((key) => (
                <Badge
                  key={key}
                  variant="outline"
                  className="font-mono text-[11px] font-normal"
                >
                  {key}
                </Badge>
              ))}
            </MetaLine>
          )}
          {product.ownership && (
            <MetaLine label="Ownership" dataKey="ownership">
              {product.ownership.charAt(0).toUpperCase() +
                product.ownership.slice(1)}
            </MetaLine>
          )}
          {grant && (
            <MetaLine label="Credit grant" dataKey="credit_grant">
              {grant.amount
                ? formatNativeAmount(grant.amount, grant.currency)
                : `${grant.currency} from the payment`}
              {grant.expires_after_days
                ? ` · expires after ${grant.expires_after_days} days`
                : ""}
            </MetaLine>
          )}
          {live.map((price) => (
            <PriceNode key={price.id} price={price} product={product} />
          ))}
          <ArchivedNode
            count={archived.length}
            facts={
              archivedSubs.total > 0 ? (
                <span className="tabular-nums">
                  {archivedSubs.active > 0 &&
                    `${formatSubscriberCount(archivedSubs.active)} active`}
                  {archivedSubs.active > 0 && archivedSubs.pastDue > 0 && " · "}
                  {archivedSubs.pastDue > 0 && (
                    <span className="text-held">
                      {formatSubscriberCount(archivedSubs.pastDue)} past due
                    </span>
                  )}
                </span>
              ) : undefined
            }
          >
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
          Map provider price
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
              product.archived ? "Product restored" : "Product archived"
            )
          } catch (err) {
            toastApiError(
              err,
              product.archived ? "Restore product" : "Archive product"
            )
          }
        }}
      >
        {product.archived ? "Restore" : "Archive"}
      </Button>
      {mapping && (
        <MapPriceDialog product={product} onClose={() => setMapping(false)} />
      )}
    </>
  )
}

function PriceNode({ price, product }: { price: Price; product: Product }) {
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
  const subs = formatPriceSubscribers(price)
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
          {recurring && ownAccess && <span>access {formatHours(access)}</span>}
          {provider && <Badge variant="secondary">{provider.psp}</Badge>}
          {price.archived && <span>v{price.version}</span>}
          {subs && (
            <span
              data-testid="price-subscribers"
              className="flex flex-wrap items-center gap-x-1.5 tabular-nums"
            >
              <span aria-hidden="true">·</span>
              {subs.total === 0 ? (
                <span className="text-muted-foreground/75">0 subscribers</span>
              ) : (
                <>
                  {subs.active > 0 && (
                    <span className="text-foreground">
                      {formatSubscriberCount(subs.active)} active
                    </span>
                  )}
                  {subs.active > 0 && subs.pastDue > 0 && (
                    <span aria-hidden="true">·</span>
                  )}
                  {subs.pastDue > 0 && (
                    <span className="text-held">
                      {formatSubscriberCount(subs.pastDue)} past due
                    </span>
                  )}
                  {subs.mrrText && (
                    <>
                      <span aria-hidden="true">·</span>
                      <span className="font-medium text-foreground">
                        {subs.mrrText}
                      </span>
                    </>
                  )}
                </>
              )}
            </span>
          )}
        </>
      }
      actions={
        <>
          <Link
            className={buttonVariants({ variant: "ghost", size: "xs" })}
            to={`/catalog/prices/${encodeURIComponent(price.id)}`}
          >
            Details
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
          <MetaLine label="Price ID" dataKey="id">
            <code className="font-mono text-xs">{price.id}</code>
          </MetaLine>
          {ownAccess && (
            <MetaLine label="Access" dataKey="access_duration">
              {formatHours(access)}
            </MetaLine>
          )}
          {price.fixed?.quantity && (
            <MetaLine label="Quantity" dataKey="quantity">
              {price.fixed?.quantity.min}–{price.fixed?.quantity.max}
            </MetaLine>
          )}
          {!provider && (
            <MetaLine label="Sold via" dataKey="sell_via">
              {price.fixed?.sell_via?.length
                ? price.fixed?.sell_via.join(", ")
                : "Every method"}
            </MetaLine>
          )}
          {provider && (
            <li
              data-node="provider"
              data-key={provider.psp}
              className="flex min-h-7 flex-wrap items-center gap-x-2 px-1 py-0.5 pl-6 text-xs"
            >
              <span className="text-muted-foreground">Provider</span>
              <span className="font-mono">{provider.psp}</span>
              <span className="text-muted-foreground">
                {railLabel(provider.rail)}
              </span>
              {Object.entries(provider.ids ?? {})
                .filter(([, value]) => value)
                .map(([name, value]) => (
                  <code
                    key={name}
                    className="font-mono text-xs [overflow-wrap:anywhere]"
                  >
                    {name}={value}
                  </code>
                ))}
              {provider.retired && <Badge variant="secondary">Retired</Badge>}
            </li>
          )}
        </>
      )}
    </TreeNode>
  )
}

function PriceActiveButton({ price }: { price: Price }) {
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
          toast.success(price.archived ? "Price restored" : "Price archived")
        } catch (err) {
          toastApiError(err, price.archived ? "Restore price" : "Archive price")
        }
      }}
    >
      {price.archived ? "Restore" : "Archive"}
    </Button>
  )
}
