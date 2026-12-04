import { AdminMessage, useAdminUI } from "#orck/admin/ui-context"
import { useAdminServices } from "#orck/admin/context"
import * as React from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"

import { Button } from "#orck/admin/components/ui/button"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "#orck/admin/components/ui/dialog"
import { Input } from "#orck/admin/components/ui/input"
import { Label } from "#orck/admin/components/ui/label"
import {
  useCatalogFromFile,
  useCatalogWrites,
} from "#orck/admin/lib/capabilities"
import { DIALOG_FORM } from "#orck/admin/lib/dialog-width"
import type { PSP, Product } from "#orck/client/generated/wire"
import {
  pspOption,
  selectClass,
  termsText,
} from "#orck/admin/pages/imports/shared"

export const CATALOG_MANAGE = "merchant:catalog:manage"

// The rails whose catalog OpenRails reads.
const CATALOG_RAILS = ["nmi", "stripe"]

// MapButton opens the Map dialog; without catalog manage, or with a catalog
// that comes from a file, it is disabled and says why.
export function MapButton({ onClick }: { onClick: () => void }) {
  const { text } = useAdminUI()
  const allowed = useCatalogWrites()
  const fromFile = useCatalogFromFile()
  return (
    <Button
      size="sm"
      variant="outline"
      disabled={!allowed}
      title={
        allowed
          ? undefined
          : fromFile
            ? text("The catalog comes from a file")
            : `${text("Needs ")}${CATALOG_MANAGE}`
      }
      onClick={onClick}
    >
      <AdminMessage id="Map to product" />
    </Button>
  )
}

// MapPriceDialog maps a provider's own price (an NMI plan, a Stripe price) to
// a product as a provider price. Its terms are the provider's; by default it
// is not a tier-change target (archived). Given a product (a catalog node),
// it chooses the PSP and one of its unmapped prices; given a price, the
// product.
export function MapPriceDialog({
  psp: fixedPSP,
  priceRef: fixedRef,
  product: fixedProduct,
  onClose,
}: {
  psp?: PSP
  priceRef?: string
  product?: Product
  onClose: () => void
}) {
  const { text, id: adminId } = useAdminUI()
  const { adminQueries, importQueries, importMutations, toast, toastApiError } =
    useAdminServices()
  const queryClient = useQueryClient()
  const psps = useQuery(adminQueries.psps())
  const observable = (psps.data?.data ?? []).filter(
    (p) => !p.archived && CATALOG_RAILS.includes(p.rail)
  )
  const [pspId, setPspId] = React.useState("")
  const psp =
    fixedPSP ?? observable.find((p) => p.id === pspId) ?? observable[0]
  const [chosenRef, setChosenRef] = React.useState("")
  const priceRef = fixedRef ?? chosenRef
  const unmapped = useQuery({
    ...importQueries.providerCatalog(
      { psp: psp?.id ?? "", mapped: false },
      500
    ),
    enabled: !fixedRef && Boolean(psp),
  })
  const listed = useQuery(importQueries.providerPrice(psp?.id ?? "", priceRef))
  const products = useQuery({
    ...adminQueries.allProducts(),
    enabled: !fixedProduct,
  }).data?.data.filter((p) => !p.archived)
  const [productId, setProductId] = React.useState("")
  // The key follows the price chosen until it is edited.
  const [editedKey, setEditedKey] = React.useState<string>()
  const key = editedKey ?? (psp && priceRef ? `${psp.key}-${priceRef}` : "")
  const [offer, setOffer] = React.useState(false)
  const map = useMutation(importMutations.mapPrice(queryClient))
  const product = fixedProduct ?? products?.find((p) => p.id === productId)
  const object = priceRef ? listed.data : undefined
  return (
    <Dialog open onOpenChange={(open) => !open && onClose()}>
      <DialogContent className={DIALOG_FORM}>
        <DialogHeader>
          <DialogTitle>
            <AdminMessage id="Map provider price" />
          </DialogTitle>
          <DialogDescription>
            {psp && priceRef
              ? `${psp.key} · ${priceRef}${object?.name ? ` · ${object.name}` : ""}`
              : text(
                  "A price the PSP owns and runs, sold under this product's entitlements."
                )}
          </DialogDescription>
        </DialogHeader>
        {!psp ? (
          <p className="text-sm text-muted-foreground">
            {psps.isPending
              ? text("Loading…")
              : text("No PSP here has a catalog OpenRails reads.")}
          </p>
        ) : (
          <>
            {!fixedPSP && (
              <div className="grid gap-1.5">
                <Label htmlFor={adminId("map-psp")}>
                  <AdminMessage id="PSP" />
                </Label>
                <select
                  id={adminId("map-psp")}
                  className={selectClass}
                  value={psp.id}
                  onChange={(e) => {
                    setPspId(e.target.value)
                    setChosenRef("")
                    setEditedKey(undefined)
                  }}
                >
                  {observable.map((p) => (
                    <option key={p.id} value={p.id}>
                      {pspOption(p, true)}
                    </option>
                  ))}
                </select>
              </div>
            )}
            {!fixedRef && (
              <div className="grid gap-1.5">
                <Label htmlFor={adminId("map-price")}>
                  <AdminMessage id="Provider price" />
                </Label>
                <select
                  id={adminId("map-price")}
                  className={selectClass}
                  value={chosenRef}
                  onChange={(e) => {
                    setChosenRef(e.target.value)
                    setEditedKey(undefined)
                  }}
                >
                  <option value="">
                    {unmapped.data
                      ? unmapped.data.data.length
                        ? text("Choose an unmapped price")
                        : text("Every price is mapped")
                      : text("Loading…")}
                  </option>
                  {unmapped.data?.data.map((o) => (
                    <option key={o.ref} value={o.ref}>
                      {[o.ref, o.name, termsText(o.terms, psp.rail)]
                        .filter(Boolean)
                        .join(" · ")}
                    </option>
                  ))}
                </select>
              </div>
            )}
            {priceRef && (
              <dl className="grid grid-cols-[8rem_1fr] gap-1 text-sm">
                <dt className="text-muted-foreground">
                  <AdminMessage id="Terms" />
                </dt>
                <dd data-testid="map-terms">
                  {listed.isPending
                    ? "…"
                    : object
                      ? termsText(object.terms, psp.rail)
                      : listed.isError
                        ? text(
                            "The provider did not answer: its terms are read when mapped"
                          )
                        : text("Not listed by the provider: read when mapped")}
                </dd>
                {object?.retired && (
                  <>
                    <dt className="text-muted-foreground">
                      <AdminMessage id="Retired" />
                    </dt>
                    <dd>
                      <AdminMessage id="The provider retired it: it keeps billing its subscriptions and is never sold." />
                    </dd>
                  </>
                )}
              </dl>
            )}
          </>
        )}
        <div className="grid gap-1.5">
          <Label htmlFor={adminId("map-product")}>
            <AdminMessage id="Product" />
          </Label>
          {fixedProduct ? (
            <p id={adminId("map-product")} className="text-sm">
              {fixedProduct.display_name} ({fixedProduct.key})
            </p>
          ) : (
            <select
              id={adminId("map-product")}
              className={selectClass}
              value={productId}
              onChange={(e) => setProductId(e.target.value)}
            >
              <option value="">{text("Choose a product")}</option>
              {products?.map((p) => (
                <option key={p.id} value={p.id}>
                  {p.display_name} ({p.key})
                </option>
              ))}
            </select>
          )}
          {product && (
            <p className="text-sm" data-testid="map-entitlements">
              <AdminMessage id="Grants: " />
              {product.entitlements.length
                ? product.entitlements.join(", ")
                : text("no entitlements")}
            </p>
          )}
        </div>
        <div className="grid gap-1.5">
          <Label htmlFor={adminId("map-key")}>
            <AdminMessage id="Price key" />
          </Label>
          <Input
            id={adminId("map-key")}
            value={key}
            onChange={(e) => setEditedKey(e.target.value)}
          />
        </div>
        <label className="flex items-center gap-2 text-sm">
          <input
            type="checkbox"
            checked={offer}
            onChange={(e) => setOffer(e.target.checked)}
          />
          <AdminMessage id="Offer as a tier-change target" />
        </label>
        <DialogFooter>
          <Button variant="outline" onClick={onClose}>
            <AdminMessage id="Cancel" />
          </Button>
          <Button
            disabled={
              !psp || !priceRef || !product || !key.trim() || map.isPending
            }
            onClick={async () => {
              if (!psp || !priceRef || !product) return
              try {
                await map.mutateAsync({
                  product_id: product.id,
                  key: key.trim(),
                  psp: psp.key,
                  ...(psp.rail === "nmi"
                    ? { plan_id: priceRef }
                    : { price_id: priceRef }),
                  archived: !offer,
                })
                toast.success(text("Price mapped"))
                onClose()
              } catch (err) {
                toastApiError(err, text("Map provider price"))
              }
            }}
          >
            <AdminMessage id="Map" />
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
