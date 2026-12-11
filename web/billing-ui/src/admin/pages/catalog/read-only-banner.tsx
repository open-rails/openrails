import { HugeiconsIcon } from "@hugeicons/react"
import { InformationCircleIcon } from "@hugeicons/core-free-icons"

import { useCatalogFromFile } from "#orba/lib/capabilities"

// CatalogReadOnlyBanner is the single consistent read-only notice used across
// all Catalog sub-pages (Products/Prices, Price detail, Metering, Allowances).
export function CatalogReadOnlyBanner() {
  const fromFile = useCatalogFromFile()
  return (
    <div
      role="status"
      data-testid="catalog-read-only"
      className="flex items-start gap-2 rounded-lg bg-muted/50 px-3 py-2.5 text-sm text-muted-foreground"
    >
      <HugeiconsIcon
        icon={InformationCircleIcon}
        className="mt-0.5 size-4 shrink-0"
      />
      <p>
        {fromFile
          ? "This catalog comes from a file: change the file and apply it to make updates. You can still browse everything here."
          : "Catalog updates are disabled here. You can still browse everything here."}
      </p>
    </div>
  )
}
