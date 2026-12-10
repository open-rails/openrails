import * as React from "react"
import { useQuery } from "@tanstack/react-query"

import { Skeleton } from "#orba/components/ui/skeleton"
import {
  Tabs,
  TabsContent,
  TabsList,
  TabsTrigger,
} from "#orba/components/ui/tabs"
import { useAdminServices } from "#orba/context"
import { useCatalogFromFile, useCatalogWrites } from "#orba/lib/capabilities"
import { toYAML } from "#orba/lib/yaml"
import { MapPriceDialog } from "#orba/pages/catalog/map-dialog"
import { useSearchParams } from "#orba/router"
import type { Application, ApplyProduct } from "#orck/wire"

import { CatalogTree } from "./catalog-tree"
import { ProductDialog } from "./product-dialog"

// The catalog is one page shaped like its document: tier groups, their
// products, each product's prices and under each price its provider. Every
// level lists what is live first; archived products and prices fold away
// below it. Edits happen on the node they change. The YAML tab is the
// document itself, read-only.
export function CatalogPage() {
  const writesAllowed = useCatalogWrites()
  const fromFile = useCatalogFromFile()
  const [params, setParams] = useSearchParams()
  const view = params.get("view") === "yaml" ? "yaml" : "tree"
  const mapRef = params.get("map")
  const without = (...keys: string[]) => {
    const next = new URLSearchParams(params)
    for (const key of keys) next.delete(key)
    return next
  }
  return (
    <>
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
          <h1 className="text-2xl font-semibold tracking-tight">Catalog</h1>
          <TabsList>
            <TabsTrigger value="tree">Tree</TabsTrigger>
            <TabsTrigger value="yaml">YAML</TabsTrigger>
          </TabsList>
          {writesAllowed && (
            <div className="ml-auto flex gap-2">
              <ProductDialog />
            </div>
          )}
        </div>
        {!writesAllowed && (
          <p
            className="text-sm text-muted-foreground"
            data-testid="catalog-read-only"
          >
            {fromFile
              ? "This catalog comes from a file: change the file and apply it. You can still browse products and prices."
              : "Catalog updates are unavailable. You can still browse products and prices."}
          </p>
        )}
        <TabsContent value="tree">
          <CatalogTree writesAllowed={writesAllowed} />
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
    </>
  )
}

// MapFromLink is the Map dialog an unmapped price's incident links to.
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
        The catalog document could not be loaded.
      </p>
    )
  if (!data) return <Skeleton className="h-40 w-full" />
  return (
    <div className="flex flex-col gap-2">
      <p className="text-sm text-muted-foreground">
        The catalog as the document openrails catalog apply takes, live items
        first. Applying it changes nothing.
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
