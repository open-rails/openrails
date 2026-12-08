import { AdminMessage, useAdminUI } from "#orba/ui-context"
// Product picker for the dashboard and its explorer: every product, or
// those picked. The choice lives in the URL beside the range, so a link
// shows the same products. Hidden while the merchant has no products.
import type { MetricsPageProduct } from "#orba/lib/api/metrics"
import {
  Select,
  SelectContent,
  SelectGroup,
  SelectItem,
  SelectLabel,
  SelectSeparator,
  SelectTrigger,
  SelectValue,
} from "#orba/components/ui/select"

import { chartColor } from "./lib"
import { useDashboardProducts } from "./use-range"

const ALL = "all"

export function ProductPicker({
  products,
}: {
  // products are those the page offers, on sale first.
  products?: MetricsPageProduct[]
}) {
  const { text: adminText } = useAdminUI()
  const [picked, setPicked] = useDashboardProducts()
  if (!products || products.length === 0) return null
  const colored = products.map((p, i) => ({ ...p, color: chartColor(i) }))
  const onSale = colored.filter((p) => !p.archived)
  const archived = colored.filter((p) => p.archived)
  const name = (id: string) => products.find((p) => p.id === id)?.name ?? id
  const value = picked.length ? picked : [ALL]
  const label = (ids: string[]) =>
    ids.length === 0 || ids[0] === ALL
      ? products.length === 1
        ? products[0].name
        : adminText("All products")
      : ids.length === 1
        ? name(ids[0])
        : `${ids.length} ${adminText("products")}`
  return (
    <Select
      multiple
      items={[
        { value: ALL, label: adminText("All products") },
        ...products.map((p) => ({ value: p.id, label: p.name })),
      ]}
      value={value}
      onValueChange={(next) => {
        // All clears the pick; a product picked leaves All; every product
        // picked is All.
        const ids =
          next.includes(ALL) && !value.includes(ALL)
            ? []
            : next.filter((id) => id !== ALL)
        setPicked(
          ids.length === products.length
            ? []
            : products.map((p) => p.id).filter((id) => ids.includes(id))
        )
      }}
    >
      <SelectTrigger
        size="sm"
        className="w-[170px]"
        aria-label={adminText("Products")}
        data-product-picker
      >
        <SelectValue>{(ids: string[]) => label(ids)}</SelectValue>
      </SelectTrigger>
      <SelectContent>
        <SelectItem value={ALL}>
          <AdminMessage id={"All products"} />
        </SelectItem>
        <SelectSeparator />
        {onSale.map((p) => (
          <SelectItem key={p.id} value={p.id} data-product={p.id}>
            <span className="flex min-w-0 items-center gap-2">
              <span
                aria-hidden
                className="size-2 shrink-0 rounded-full"
                style={{ background: p.color }}
              />
              <span className="truncate">{p.name}</span>
            </span>
          </SelectItem>
        ))}
        {archived.length ? (
          <SelectGroup>
            <SelectLabel>
              <AdminMessage id={"Archived"} />
            </SelectLabel>
            {archived.map((p) => (
              <SelectItem key={p.id} value={p.id} data-product={p.id}>
                <span className="flex min-w-0 items-center gap-2">
                  <span
                    aria-hidden
                    className="size-2 shrink-0 rounded-full"
                    style={{ background: p.color }}
                  />
                  <span className="truncate">{p.name}</span>
                </span>
              </SelectItem>
            ))}
          </SelectGroup>
        ) : null}
      </SelectContent>
    </Select>
  )
}
